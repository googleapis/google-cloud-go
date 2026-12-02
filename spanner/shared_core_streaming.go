// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package spanner

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	sppb "cloud.google.com/go/spanner/apiv1/spannerpb"
	"cloud.google.com/go/spanner/internal/requestid"
	"cloud.google.com/go/spanner/internal/sharedcore"
	"cloud.google.com/go/spanner/internal/transport"
	"github.com/googleapis/gax-go/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/encoding"
	grpcproto "google.golang.org/grpc/encoding/proto"
	"google.golang.org/grpc/mem"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	proto3 "google.golang.org/protobuf/types/known/structpb"
)

const (
	requestParamsHeader = "x-goog-request-params"
	defaultBatchRowSize = 128
	maxSafeBackoff      = time.Duration(math.MaxInt64 / 4)
)

var (
	defaultProtoCodecV2     = encoding.GetCodecV2(grpcproto.Name)
	noopSharedCoreReqIDWrap requestIDWrap // non-nil no-op required by resumableStreamDecoder.reqIDInjectorOrNew
)

// init registers the streaming SQL executor without exporting symbols from spanner.
func init() {
	sharedcore.RegisterStreamExecutor(executeSharedCoreStreamingSQL)
}

type rawProtoCodec struct{ raw []byte }

// Name returns an empty string so the default protobuf content subtype is kept on the wire.
func (rawProtoCodec) Name() string { return "" }

func (c rawProtoCodec) Marshal(v any) (mem.BufferSlice, error) {
	if _, ok := v.(*sppb.ExecuteSqlRequest); ok {
		return mem.BufferSlice{mem.SliceBuffer(c.raw)}, nil
	}
	return defaultProtoCodecV2.Marshal(v)
}

func (rawProtoCodec) Unmarshal(data mem.BufferSlice, v any) error {
	return defaultProtoCodecV2.Unmarshal(data, v)
}

// extractSessionFromRequestBytes extracts field 1 (string session = 1) from an
// encoded ExecuteSqlRequest without full unmarshaling (protobuf last-wins semantics).
func extractSessionFromRequestBytes(b []byte, fallback string) string {
	var last []byte
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return fallback
		}
		b = b[n:]
		var m int
		if num == 1 && typ == protowire.BytesType {
			last, m = protowire.ConsumeBytes(b)
		} else {
			m = protowire.ConsumeFieldValue(num, typ, b)
		}
		if m < 0 {
			return fallback
		}
		b = b[m:]
	}
	if len(last) > 0 {
		return string(last)
	}
	return fallback
}

func applyStreamTimeout(ctx context.Context, retry sharedcore.RetrySettings) (context.Context, context.CancelFunc, error) {
	if err := ctx.Err(); err != nil {
		return ctx, nil, status.FromContextError(err).Err()
	}
	var timeout time.Duration
	if retry.HasTimeout {
		if retry.Timeout < 0 {
			return ctx, nil, status.Error(codes.DeadlineExceeded, "Deadline exceeded")
		}
		timeout = retry.Timeout
	} else if _, ok := ctx.Deadline(); !ok {
		timeout = sharedcore.DefaultStreamingTimeout
	}
	if timeout > 0 {
		outCtx, cancel := context.WithTimeout(ctx, timeout)
		return outCtx, cancel, nil
	}
	outCtx, cancel := context.WithCancel(ctx)
	return outCtx, cancel, nil
}

// applyOutgoingMD merges md into out (overwriting lower-precedence keys and stripping
// GAPIC's default session= x-goog-request-params entry) and returns any request-id value.
func applyOutgoingMD(out, md metadata.MD, defParams string) string {
	var reqID, reqKey string
	for k, vals := range md {
		lk := strings.ToLower(k)
		if lk == requestid.Header {
			for i := len(vals) - 1; i >= 0; i-- {
				if vals[i] != "" {
					if k == requestid.Header || (reqKey != requestid.Header && (reqKey == "" || k < reqKey)) {
						reqID, reqKey = vals[i], k
					}
					break
				}
			}
			continue
		}
		if len(vals) == 0 {
			continue
		}
		if lk == requestParamsHeader {
			for _, v := range vals {
				if (defParams == "" || v != defParams) && !slices.Contains(out[lk], v) {
					out[lk] = append(out[lk], v)
				}
			}
			continue
		}
		out[lk] = slices.Clone(vals)
	}
	return reqID
}

func buildOutgoingContext(ctx context.Context, sessionMD metadata.MD, req sharedcore.StreamRequest, sessionStr string) (context.Context, string) {
	existing, hasExisting := metadata.FromOutgoingContext(ctx)
	if !hasExisting && len(sessionMD) == 0 && len(req.OutgoingMD) == 0 {
		return ctx, req.RequestID
	}
	var defParams string
	if sessionStr != "" {
		defParams = "session=" + url.QueryEscape(sessionStr)
	}
	out := make(metadata.MD, len(existing)+len(sessionMD)+len(req.OutgoingMD))
	existingReqID := applyOutgoingMD(out, existing, defParams)
	sessionReqID := applyOutgoingMD(out, sessionMD, defParams)
	reqHeaderID := applyOutgoingMD(out, req.OutgoingMD, defParams)
	callerReqID := cmp.Or(req.RequestID, reqHeaderID, sessionReqID, existingReqID)
	if len(out) == 0 {
		if hasExisting {
			return metadata.NewOutgoingContext(ctx, nil), callerReqID
		}
		return ctx, callerReqID
	}
	return metadata.NewOutgoingContext(ctx, out), callerReqID
}

type retryBudget struct {
	limit      time.Duration
	firstErrAt time.Time
}

func (b *retryBudget) exceeded(now time.Time) bool {
	if b.limit <= 0 {
		return false
	}
	if b.firstErrAt.IsZero() {
		b.firstErrAt = now
		return false
	}
	return now.Sub(b.firstErrAt) >= b.limit
}

func (b *retryBudget) reset() { b.firstErrAt = time.Time{} }

func resolveStreamBackoff(base, override gax.Backoff) gax.Backoff {
	if override.Initial > 0 {
		base.Initial = min(override.Initial, maxSafeBackoff)
	}
	if override.Max > 0 {
		base.Max = min(override.Max, maxSafeBackoff)
	}
	if base.Initial > base.Max {
		if override.Max > 0 {
			base.Initial = base.Max
		} else {
			base.Max = base.Initial
		}
	}
	if m := override.Multiplier; m >= 1 && !math.IsInf(m, 0) && float64(base.Max)*m < float64(math.MaxInt64/2) {
		base.Multiplier = m
	}
	return base
}

// sharedCoreMaxRetriesError signals UntimedRetryBudget exhaustion; it omits
// Unwrap/GRPCStatus so resumableStreamDecoder stops and handleStreamError unwraps cause.
type sharedCoreMaxRetriesError struct{ cause error }

func (e *sharedCoreMaxRetriesError) Error() string { return e.cause.Error() }

// attemptTelemetry holds per-attempt diagnostics for StreamTelemetry.AttemptsJSON;
// pointer latencies distinguish explicit 0ms from absent headers.
type attemptTelemetry struct {
	Code         int32    `json:"code"`
	LatencyMs    float64  `json:"ms"`
	GFELatencyMs *float64 `json:"gfe,omitempty"`
	AFELatencyMs *float64 `json:"afe,omitempty"`
	ResumeToken  string   `json:"rt,omitempty"`
}

func optionalFloat64(v float64, ok bool) *float64 {
	if !ok {
		return nil
	}
	return &v
}

type sharedCoreExecState struct {
	wrapper                 sharedCoreStreamWrapper
	transport               *sharedcore.Transport
	streamd                 *resumableStreamDecoder
	onBatch                 func(batch sharedcore.RawBatch) error
	rowd                    partialResultSetDecoder
	baseReq                 *sppb.ExecuteSqlRequest
	abortedQueue            []receivedPartialResultSet
	requestBytes            []byte
	learnedTxID             []byte
	lastStream              sppb.Spanner_ExecuteStreamingSqlClient
	lastRecvErr             error
	client                  sharedcore.ChannelClient
	retryBudget             retryBudget
	attemptStart            time.Time
	failedAttempts          []attemptTelemetry
	pendingMetadata         *sppb.ResultSetMetadata
	pendingStats            *sppb.ResultSetStats
	pendingPrecommit        *sppb.MultiplexedSessionPrecommitToken
	pendingRows             [][]*proto3.Value
	attemptCount            int64
	maxPrecommitSeq         int32
	currentResumeToken      string
	callerReqID             string
	generatedReqKey         string
	sessionStr              string
	maxUncheckpointedChunks int
	skipTelemetry           bool
	seenMetadata            bool
	hasPrecommit            bool
}

func (s *sharedCoreExecState) attemptRequestID() string {
	if s.attemptCount <= 0 {
		return ""
	}
	if s.callerReqID != "" {
		return requestid.FormatAttemptRequestID(s.callerReqID, s.attemptCount)
	}
	if s.generatedReqKey != "" {
		return s.generatedReqKey + "." + strconv.FormatInt(s.attemptCount, 10)
	}
	return ""
}

func (s *sharedCoreExecState) hasPending() bool {
	return len(s.pendingRows) > 0 || s.pendingMetadata != nil || s.pendingStats != nil || s.pendingPrecommit != nil
}

func (s *sharedCoreExecState) failDecode(err error) (sharedcore.StreamTelemetry, error) {
	s.recordFailedAttempt(err, s.lastStream)
	return s.handleStreamError(err, false)
}

func (s *sharedCoreExecState) requestIDHeaderInjector(ctx context.Context) (*requestIDWrap, error) {
	if s.callerReqID != "" {
		return &noopSharedCoreReqIDWrap, nil
	}
	w, err := s.client.RequestIDHeaderInjector(ctx)
	if err != nil || w == nil {
		return &noopSharedCoreReqIDWrap, err
	}
	s.generatedReqKey = w.LogicalRequestKey()
	return &requestIDWrap{Wrap: w}, nil
}

func (s *sharedCoreExecState) onAttemptFailure(err error, captureQueue bool) error {
	if s.transport.IsClosed() {
		s.abortedQueue = nil
		s.lastStream = nil
		err = sharedcore.ErrTransportClosed
	} else if captureQueue && s.streamd != nil && !s.streamd.q.empty() {
		s.abortedQueue = s.streamd.q.dump()
	}
	s.lastRecvErr = err
	s.recordFailedAttempt(err, s.lastStream)
	if s.retryBudget.exceeded(time.Now()) {
		return &sharedCoreMaxRetriesError{cause: err}
	}
	return err
}

func (s *sharedCoreExecState) openAttemptStream(rpcCtx context.Context, resumeToken []byte, opts ...gax.CallOption) (streamingReceiver, error) {
	s.abortedQueue = nil
	s.lastStream = nil
	if s.transport.IsClosed() {
		return nil, sharedcore.ErrTransportClosed
	}
	s.attemptCount++
	s.currentResumeToken = ""
	if s.attemptCount > 1 {
		s.currentResumeToken = string(resumeToken)
	}
	s.attemptStart = time.Now()

	attemptOpts := append(make([]gax.CallOption, 0, len(opts)+2), opts...)
	if s.callerReqID != "" {
		attemptOpts = append(attemptOpts, requestid.WithRequestID(s.attemptRequestID()))
	}

	var req *sppb.ExecuteSqlRequest
	if len(resumeToken) == 0 && len(s.learnedTxID) == 0 {
		// Session populates GAPIC's x-goog-request-params header while rawProtoCodec sends requestBytes verbatim.
		req = &sppb.ExecuteSqlRequest{Session: s.sessionStr}
		if len(s.requestBytes) > 0 {
			attemptOpts = append(attemptOpts, transport.AppendGRPCCallOption(grpc.ForceCodecV2(rawProtoCodec{raw: s.requestBytes})))
		}
	} else {
		if s.baseReq == nil {
			base := &sppb.ExecuteSqlRequest{}
			if unmarshalErr := proto.Unmarshal(s.requestBytes, base); unmarshalErr != nil {
				err := spannerErrorf(codes.InvalidArgument, "failed to unmarshal ExecuteSqlRequest: %v", unmarshalErr)
				s.lastRecvErr = err
				s.recordFailedAttempt(err, nil)
				return nil, err
			}
			base.Session = cmp.Or(base.Session, s.sessionStr)
			s.baseReq = base
		}
		req = proto.CloneOf(s.baseReq)
		if len(resumeToken) > 0 {
			req.ResumeToken = resumeToken
		}
		if len(s.learnedTxID) > 0 && req.Transaction != nil && req.Transaction.GetBegin() != nil {
			req.Transaction = &sppb.TransactionSelector{Selector: &sppb.TransactionSelector_Id{Id: s.learnedTxID}}
		}
	}
	streamClient, rpcErr := s.client.ExecuteStreamingSql(rpcCtx, req, attemptOpts...)
	if rpcErr != nil {
		return nil, s.onAttemptFailure(rpcErr, false)
	}
	s.lastStream = streamClient
	s.wrapper = sharedCoreStreamWrapper{Spanner_ExecuteStreamingSqlClient: streamClient, state: s}
	return &s.wrapper, nil
}

func (s *sharedCoreExecState) serverTiming(st sppb.Spanner_ExecuteStreamingSqlClient) transport.ServerTiming {
	if !s.skipTelemetry && st != nil {
		if md, err := st.Header(); err == nil && md != nil {
			return transport.ParseServerTimingHeaders(md)
		}
	}
	return transport.ServerTiming{}
}

func (s *sharedCoreExecState) newAttemptTelemetry(code codes.Code, st transport.ServerTiming) attemptTelemetry {
	return attemptTelemetry{
		Code:         int32(code),
		LatencyMs:    float64(time.Since(s.attemptStart).Nanoseconds()) / 1e6,
		GFELatencyMs: optionalFloat64(st.GFELatencyMs, st.HasGFELatency),
		AFELatencyMs: optionalFloat64(st.AFELatencyMs, st.HasAFELatency),
		ResumeToken:  s.currentResumeToken,
	}
}

func (s *sharedCoreExecState) recordFailedAttempt(err error, st sppb.Spanner_ExecuteStreamingSqlClient) {
	s.failedAttempts = append(s.failedAttempts, s.newAttemptTelemetry(status.Code(err), s.serverTiming(st)))
}

func (s *sharedCoreExecState) buildTelemetry(finalSuccess bool) sharedcore.StreamTelemetry {
	st := s.serverTiming(s.lastStream)
	tel := sharedcore.StreamTelemetry{
		AttemptCount:  s.attemptCount,
		RequestID:     s.attemptRequestID(),
		GFELatencyMs:  st.GFELatencyMs,
		HasGFELatency: st.HasGFELatency,
		AFELatencyMs:  st.AFELatencyMs,
		HasAFELatency: st.HasAFELatency,
	}
	if !s.skipTelemetry && s.lastStream != nil {
		tel.DirectPathUsed = transport.IsDirectPathUsed(s.lastStream.Context())
	}
	if s.attemptCount > 1 && len(s.failedAttempts) > 0 {
		attempts := s.failedAttempts[:len(s.failedAttempts):len(s.failedAttempts)]
		if finalSuccess && s.attemptCount == int64(len(attempts)+1) {
			attempts = append(attempts, s.newAttemptTelemetry(codes.OK, st))
		}
		tel.AttemptsJSON, _ = json.Marshal(attempts)
	}
	return tel
}

func (s *sharedCoreExecState) flushBatch(isLast bool) (sharedcore.StreamTelemetry, error) {
	if !s.hasPending() && !isLast {
		return sharedcore.StreamTelemetry{}, nil
	}
	var tel sharedcore.StreamTelemetry
	var batchTel *sharedcore.StreamTelemetry
	if isLast {
		tel = s.buildTelemetry(true)
		batchTel = &tel
	}
	batch := sharedcore.RawBatch{
		Fields:         s.rowd.row.fields,
		Rows:           s.pendingRows,
		Metadata:       s.pendingMetadata,
		Stats:          s.pendingStats,
		PrecommitToken: s.pendingPrecommit,
		IsLast:         isLast,
		Telemetry:      batchTel,
	}
	s.pendingRows, s.pendingMetadata, s.pendingStats, s.pendingPrecommit = nil, nil, nil, nil
	if s.onBatch != nil {
		return tel, s.onBatch(batch)
	}
	return tel, nil
}

func (s *sharedCoreExecState) observeMetadataAndTokens(prs *sppb.PartialResultSet) {
	if prs.Metadata != nil {
		s.rowd.observeMetadata(prs.Metadata)
		if prs.Metadata.Transaction != nil && len(prs.Metadata.Transaction.Id) > 0 && len(s.learnedTxID) == 0 {
			s.learnedTxID = bytes.Clone(prs.Metadata.Transaction.Id)
		}
		if !s.seenMetadata {
			s.pendingMetadata = prs.Metadata
			s.seenMetadata = true
		}
	}
	if prs.PrecommitToken != nil {
		if seq := prs.PrecommitToken.GetSeqNum(); !s.hasPrecommit || seq > s.maxPrecommitSeq {
			s.pendingPrecommit = prs.PrecommitToken
			s.maxPrecommitSeq = seq
			s.hasPrecommit = true
		}
	}
	if prs.Stats != nil {
		s.pendingStats = prs.Stats
	}
}

func (s *sharedCoreExecState) decodePRS(prs *sppb.PartialResultSet) error {
	s.observeMetadataAndTokens(prs)
	numCols := len(s.rowd.row.fields)
	if s.rowd.done() && !prs.ChunkedValue && numCols > 0 && len(prs.Values)%numCols == 0 {
		s.pendingRows = slices.Grow(s.pendingRows, len(prs.Values)/numCols)
		for i := 0; i < len(prs.Values); i += numCols {
			s.pendingRows = append(s.pendingRows, prs.Values[i:i+numCols:i+numCols])
		}
		return nil
	}
	rows, _, addErr := s.rowd.add(prs)
	if addErr != nil {
		return addErr
	}
	s.pendingRows = slices.Grow(s.pendingRows, len(rows))
	for _, r := range rows {
		s.pendingRows = append(s.pendingRows, r.vals)
	}
	return nil
}

func (s *sharedCoreExecState) handleStreamError(err error, collectTrailers bool) (sharedcore.StreamTelemetry, error) {
	tel := s.buildTelemetry(false)
	var mre *sharedCoreMaxRetriesError
	if errors.As(err, &mre) {
		err = mre.cause
	}
	localCanceled := errors.Is(err, context.Canceled) ||
		(status.Code(err) == codes.Canceled && s.streamd != nil && errors.Is(s.streamd.ctx.Err(), context.Canceled))
	if !localCanceled {
		// Flush uncheckpointed items on terminal errors, still observing metadata/precommit tokens if row decoding fails.
		decodeFailed := false
		for _, item := range s.abortedQueue {
			prs, ok := item.(*sppb.PartialResultSet)
			if !ok || prs == nil {
				continue
			}
			if decodeFailed {
				s.observeMetadataAndTokens(prs)
			} else if s.decodePRS(prs) != nil {
				decodeFailed = true
			}
		}
		_, _ = s.flushBatch(false)
	}
	s.abortedQueue = nil
	spErr := ToSpannerError(err)
	var se *Error
	if errors.As(spErr, &se) {
		if se.RequestID == "" && !localCanceled {
			se.RequestID = s.attemptRequestID()
		}
		tel.RequestID = se.RequestID
	}
	if collectTrailers && s.lastStream != nil {
		if tr := s.lastStream.Trailer(); len(tr) > 0 {
			tel.ErrorTrailers = tr.Copy()
		}
	}
	return tel, spErr
}

type sharedCoreStreamWrapper struct {
	sppb.Spanner_ExecuteStreamingSqlClient
	state                *sharedCoreExecState
	uncheckpointedChunks int
}

func (w *sharedCoreStreamWrapper) Recv() (*sppb.PartialResultSet, error) {
	res, err := w.Spanner_ExecuteStreamingSqlClient.Recv()
	if err == nil && res != nil {
		if rt := res.GetResumeToken(); len(rt) > 0 && (w.state.streamd == nil || w.state.streamd.isNewResumeToken(rt)) {
			w.uncheckpointedChunks = 0
			w.state.retryBudget.reset()
		} else if !res.GetLast() {
			w.uncheckpointedChunks++
			if w.state.maxUncheckpointedChunks > 0 && w.uncheckpointedChunks > w.state.maxUncheckpointedChunks &&
				w.state.streamd.state == queueingRetryable {
				w.state.streamd.changeState(queueingUnretryable)
			}
		}
		return res, nil
	}
	if err != nil && err != io.EOF {
		return res, w.state.onAttemptFailure(err, true)
	}
	return res, err
}

func executeSharedCoreStreamingSQL(ctx context.Context, t *sharedcore.Transport, req sharedcore.StreamRequest, onBatch func(sharedcore.RawBatch) error) (sharedcore.StreamTelemetry, error) {
	ctx, cancelTimeout, timeoutErr := applyStreamTimeout(ctx, req.Retry)
	if timeoutErr != nil {
		return sharedcore.StreamTelemetry{}, timeoutErr
	}
	defer func() { cancelTimeout() }() // closure: reassigned on Last=true async drain

	client, err := t.PickClient(ctx)
	if err != nil {
		return sharedcore.StreamTelemetry{}, err
	}

	sessionStr := req.RoutingKey
	if !strings.Contains(sessionStr, "/sessions/") {
		sessionStr = extractSessionFromRequestBytes(req.RequestBytes, sessionStr)
	}
	ctx, callerReqID := buildOutgoingContext(ctx, t.SessionMD(), req, sessionStr)

	batchRowSize := req.Batch.BatchRowSize
	if batchRowSize <= 0 {
		batchRowSize = defaultBatchRowSize
	}

	execState := sharedCoreExecState{
		transport:               t,
		client:                  client,
		onBatch:                 onBatch,
		requestBytes:            req.RequestBytes,
		sessionStr:              sessionStr,
		callerReqID:             callerReqID,
		maxUncheckpointedChunks: req.Batch.MaxUncheckpointedChunks,
		skipTelemetry:           req.Options.SkipTelemetry,
	}
	if !req.Retry.HasTimeout || req.Retry.Timeout == 0 {
		execState.retryBudget = retryBudget{limit: req.Retry.UntimedRetryBudget}
	}

	// Pass nil cancel so resumableStreamDecoder neither races drainStream on wrapper nor
	// cancels before buildTelemetry reads headers; we drain unwrapped lastStream after flushBatch(true).
	streamd := newResumableStreamDecoder(ctx, nil, t.Logger(), execState.openAttemptStream, &execState, true, false)
	execState.streamd = streamd
	streamd.backoff = resolveStreamBackoff(streamd.backoff, req.Retry.Backoff)

	for streamd.next() {
		prs := streamd.get().(*sppb.PartialResultSet)
		if addErr := execState.decodePRS(prs); addErr != nil {
			return execState.failDecode(addErr)
		}

		isStreamLast := prs.GetLast() && streamd.q.empty() && execState.rowd.done()
		shouldFlushChunk := req.Batch.FlushOnChunkBoundary && execState.hasPending() && streamd.q.empty()
		if len(execState.pendingRows) >= batchRowSize || isStreamLast || shouldFlushChunk {
			tel, flushErr := execState.flushBatch(isStreamLast)
			if flushErr != nil {
				if isStreamLast {
					return tel, flushErr
				}
				execState.recordFailedAttempt(flushErr, execState.lastStream)
				return execState.buildTelemetry(false), flushErr
			}
			if isStreamLast {
				if st, drainCancel := execState.lastStream, cancelTimeout; st != nil {
					cancelTimeout = func() {}
					go func() {
						timer := time.AfterFunc(drainStreamTimeout, drainCancel)
						drainStream(nil, st)
						timer.Stop()
						drainCancel()
					}()
				}
				return tel, nil
			}
		}
	}

	if streamErr := streamd.lastErr(); streamErr != nil {
		if (errors.Is(streamErr, context.Canceled) || errors.Is(streamErr, context.DeadlineExceeded)) && streamErr != execState.lastRecvErr {
			execState.lastStream = nil
			execState.abortedQueue = nil
		}
		return execState.handleStreamError(streamErr, true)
	}
	if !execState.rowd.done() {
		return execState.failDecode(errEarlyReadEnd())
	}
	return execState.flushBatch(true)
}
