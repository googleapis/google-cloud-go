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

package sharedcore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	sppb "cloud.google.com/go/spanner/apiv1/spannerpb"
	"cloud.google.com/go/spanner/internal/requestid"
	"cloud.google.com/go/spanner/internal/stream"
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
)

const (
	requestParamsHeader = "x-goog-request-params"
	defaultBatchRowSize = 128
)

var defaultProtoCodecV2 = encoding.GetCodecV2(grpcproto.Name)

type rawProtoCodec struct{ raw []byte }

// Name returns an empty string so the default protobuf content subtype is kept on the wire.
func (rawProtoCodec) Name() string { return "" }

func (rawProtoCodec) Unmarshal(data mem.BufferSlice, v any) error {
	return defaultProtoCodecV2.Unmarshal(data, v)
}

func (c rawProtoCodec) Marshal(v any) (mem.BufferSlice, error) {
	if _, ok := v.(*sppb.ExecuteSqlRequest); ok {
		// Copy into a pooled ref-counted buffer because gRPC's transport writer may
		// read the returned buffer asynchronously after the stream is closed.
		return mem.BufferSlice{mem.Copy(c.raw, mem.DefaultBufferPool())}, nil
	}
	return defaultProtoCodecV2.Marshal(v)
}

// extractSessionFromRequestBytes extracts field 1 (string session = 1) from an
// encoded ExecuteSqlRequest without full unmarshaling (protobuf last-wins semantics).
func extractSessionFromRequestBytes(b []byte) string {
	var last []byte
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return ""
		}
		b = b[n:]
		var m int
		if num == 1 && typ == protowire.BytesType {
			last, m = protowire.ConsumeBytes(b)
		} else {
			m = protowire.ConsumeFieldValue(num, typ, b)
		}
		if m < 0 {
			return ""
		}
		b = b[m:]
	}
	return string(last)
}

// shallowCopyExecuteSqlRequest copies all top-level fields of base without
// deep-cloning nested query parameters, param types, or options.
func shallowCopyExecuteSqlRequest(base *sppb.ExecuteSqlRequest) *sppb.ExecuteSqlRequest {
	cp := &sppb.ExecuteSqlRequest{
		Session:             base.Session,
		Transaction:         base.Transaction,
		Sql:                 base.Sql,
		Params:              base.Params,
		ParamTypes:          base.ParamTypes,
		ResumeToken:         base.ResumeToken,
		QueryMode:           base.QueryMode,
		PartitionToken:      base.PartitionToken,
		Seqno:               base.Seqno,
		QueryOptions:        base.QueryOptions,
		RequestOptions:      base.RequestOptions,
		DirectedReadOptions: base.DirectedReadOptions,
		DataBoostEnabled:    base.DataBoostEnabled,
		LastStatement:       base.LastStatement,
		RoutingHint:         base.RoutingHint,
	}
	if unk := base.ProtoReflect().GetUnknown(); len(unk) > 0 {
		cp.ProtoReflect().SetUnknown(unk)
	}
	return cp
}

func applyStreamTimeout(ctx context.Context, retry RetrySettings) (context.Context, context.CancelFunc, error) {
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
		timeout = DefaultStreamingTimeout
	}
	if timeout > 0 {
		outCtx, cancel := context.WithTimeout(ctx, timeout)
		return outCtx, cancel, nil
	}
	outCtx, cancel := context.WithCancel(ctx)
	return outCtx, cancel, nil
}

// stripDefaultSessionParam removes any "session=<val>" segment from an
// x-goog-request-params header value matching sessionStr (either escaped or
// unescaped), so GAPIC does not duplicate it on the wire.
func stripDefaultSessionParam(headerVal, sessionStr string) string {
	if sessionStr == "" || headerVal == "" {
		return headerVal
	}
	if !strings.ContainsRune(headerVal, '&') {
		if isSessionParamMatch(headerVal, sessionStr) {
			return ""
		}
		return headerVal
	}
	parts := strings.Split(headerVal, "&")
	kept := parts[:0]
	for _, part := range parts {
		if !isSessionParamMatch(part, sessionStr) {
			kept = append(kept, part)
		}
	}
	return strings.Join(kept, "&")
}

func isSessionParamMatch(segment, sessionStr string) bool {
	val, ok := strings.CutPrefix(segment, "session=")
	if !ok {
		return false
	}
	if val == sessionStr {
		return true
	}
	unescaped, err := url.QueryUnescape(val)
	return err == nil && unescaped == sessionStr
}

// applyOutgoingMD merges md into out in deterministic sorted key order.
// Lower-precedence keys are overwritten (and cleared when len(vals) == 0), except
// x-goog-request-params whose non-empty values are deduplicated and appended across layers.
// requestid.Header entries are extracted and never written into out.
func applyOutgoingMD(out, md metadata.MD, sessionStr string) (string, bool) {
	if len(md) == 0 {
		return "", false
	}
	var reqID string
	var hasReqID bool
	for _, k := range slices.Sorted(maps.Keys(md)) {
		vals := md[k]
		lk := strings.ToLower(k)
		if lk == requestid.Header {
			hasReqID = true
			reqID = ""
			for i := len(vals) - 1; i >= 0; i-- {
				if vals[i] != "" {
					reqID = vals[i]
					break
				}
			}
			continue
		}
		if len(vals) == 0 {
			delete(out, lk)
			continue
		}
		if lk == requestParamsHeader {
			for _, v := range vals {
				filtered := stripDefaultSessionParam(v, sessionStr)
				if filtered != "" && !slices.Contains(out[lk], filtered) {
					out[lk] = append(out[lk], filtered)
				}
			}
			continue
		}
		out[lk] = slices.Clone(vals)
	}
	return reqID, hasReqID
}

func buildOutgoingContext(ctx context.Context, sessionMD metadata.MD, req StreamRequest, sessionStr string) (context.Context, string) {
	existing, hasExisting := metadata.FromOutgoingContext(ctx)
	if !hasExisting && len(sessionMD) == 0 && len(req.OutgoingMD) == 0 {
		return ctx, req.RequestID
	}
	out := make(metadata.MD, len(existing)+len(sessionMD)+len(req.OutgoingMD))
	callerReqID, _ := applyOutgoingMD(out, existing, sessionStr)
	if id, ok := applyOutgoingMD(out, sessionMD, sessionStr); ok {
		callerReqID = id
	}
	if id, ok := applyOutgoingMD(out, req.OutgoingMD, sessionStr); ok {
		callerReqID = id
	}
	if req.RequestID != "" {
		callerReqID = req.RequestID
	}
	if len(out) == 0 {
		if hasExisting {
			return metadata.NewOutgoingContext(ctx, nil), callerReqID
		}
		return ctx, callerReqID
	}
	return metadata.NewOutgoingContext(ctx, out), callerReqID
}

func normalizeGRPCError(err error) error {
	if _, ok := status.FromError(err); ok {
		return err
	}
	return status.FromContextError(err).Err()
}

// attemptTelemetry holds per-attempt diagnostics for StreamTelemetry.AttemptsJSON;
// pointer latencies distinguish explicit 0ms from absent headers, and ResumeToken is
// stored as []byte so encoding/json base64-encodes arbitrary binary tokens cleanly.
type attemptTelemetry struct {
	Code         int32    `json:"code"`
	LatencyMs    float64  `json:"ms"`
	GFELatencyMs *float64 `json:"gfe,omitempty"`
	AFELatencyMs *float64 `json:"afe,omitempty"`
	ResumeToken  []byte   `json:"rt,omitempty"`
}

func optionalFloat64(v float64, ok bool) *float64 {
	if !ok {
		return nil
	}
	return &v
}

// SQLStream reads a streaming SQL result on demand. Only Close may run
// concurrently with NextBatch. Callers must close a stream they stop reading.
type SQLStream struct {
	streamExecState
	decoder              *stream.ResumableDecoder
	rowd                 stream.PartialResultSetDecoder
	batchSize            int
	flushOnChunkBoundary bool
	pending              RawBatch
	sawEOF               bool
	seenMetadata         bool
	hasPrecommit         bool
	maxPrecommitSeq      int32

	cancel      context.CancelFunc
	closeOnce   sync.Once
	onDrainDone func()
	err         error
	telemetry   StreamTelemetry
}

// streamExecState tracks the logical request across RPC attempts.
type streamExecState struct {
	ctx                 context.Context
	transport           *Transport
	client              ChannelClient
	baseReq             *sppb.ExecuteSqlRequest
	requestBytes        []byte
	learnedTxID         []byte
	lastStream          sppb.Spanner_ExecuteStreamingSqlClient
	reqIDWrap           *requestid.Wrap
	attemptStart        time.Time
	attemptEnd          time.Time
	failedAttempts      []attemptTelemetry
	attemptCount        int64
	currentResumeToken  []byte
	callerReqID         string
	currentAttemptReqID string
	sessionStr          string
	skipTelemetry       bool
}

func (s *SQLStream) hasPending() bool {
	return len(s.pending.Rows) > 0 || s.pending.Metadata != nil || s.pending.Stats != nil || s.pending.PrecommitToken != nil
}

func (s *streamExecState) isLocalCanceled(err error) bool {
	return errors.Is(err, context.Canceled) ||
		(status.Code(err) == codes.Canceled && errors.Is(s.ctx.Err(), context.Canceled))
}

func (s *streamExecState) stopErr(ctx context.Context) error {
	if s.transport.isClosed() {
		return ErrTransportClosed
	}
	return ctx.Err()
}

func (s *streamExecState) onAttemptStart(attemptCtx context.Context, attempt uint32, resumeToken []byte) (context.Context, []gax.CallOption, error) {
	if err := s.stopErr(attemptCtx); err != nil {
		return attemptCtx, nil, err
	}

	// Unmarshal baseReq lazily before advancing attemptCount or minting a request ID
	// so malformed RequestBytes on a resumed attempt do not record an unsent RPC.
	if len(resumeToken) > 0 && s.baseReq == nil {
		base := &sppb.ExecuteSqlRequest{}
		if unmarshalErr := proto.Unmarshal(s.requestBytes, base); unmarshalErr != nil {
			return attemptCtx, nil, status.Errorf(codes.InvalidArgument, "failed to unmarshal ExecuteSqlRequest: %v", unmarshalErr)
		}
		s.baseReq = base
	}

	var reqID string
	var reqIDOpt gax.CallOption
	if s.callerReqID != "" {
		reqID = requestid.FormatAttemptRequestID(s.callerReqID, attempt)
		reqIDOpt = requestid.WithRequestID(reqID)
	} else {
		if s.reqIDWrap == nil {
			w, err := s.client.RequestIDHeaderInjector(attemptCtx)
			if err != nil {
				if s.transport.isClosed() {
					return attemptCtx, nil, ErrTransportClosed
				}
				return attemptCtx, nil, normalizeGRPCError(err)
			}
			if w == nil {
				return attemptCtx, nil, status.Error(codes.Internal, "sharedcore: request-id header injector is unavailable")
			}
			s.reqIDWrap = w
		}
		reqID, reqIDOpt = s.reqIDWrap.RequestIDForAttempt(attempt)
	}

	s.attemptCount = int64(attempt)
	s.currentAttemptReqID = reqID
	s.currentResumeToken = bytes.Clone(resumeToken)
	s.attemptStart = time.Now()
	return attemptCtx, []gax.CallOption{reqIDOpt}, nil
}

func (s *streamExecState) openAttemptStream(rpcCtx context.Context, resumeToken []byte, opts ...gax.CallOption) (stream.Receiver, error) {
	attemptOpts := opts

	var req *sppb.ExecuteSqlRequest
	if len(resumeToken) == 0 {
		// Session populates GAPIC's x-goog-request-params header while rawProtoCodec sends requestBytes verbatim.
		req = &sppb.ExecuteSqlRequest{Session: s.sessionStr}
		if len(s.requestBytes) > 0 {
			attemptOpts = append(slices.Clip(opts), transport.AppendGRPCCallOption(grpc.ForceCodecV2(rawProtoCodec{raw: s.requestBytes})))
		}
	} else {
		req = shallowCopyExecuteSqlRequest(s.baseReq)
		req.ResumeToken = resumeToken
		if len(s.learnedTxID) > 0 && req.Transaction != nil && req.Transaction.GetBegin() != nil {
			req.Transaction = &sppb.TransactionSelector{Selector: &sppb.TransactionSelector_Id{Id: s.learnedTxID}}
		}
	}

	streamClient, rpcErr := s.client.ExecuteStreamingSql(rpcCtx, req, attemptOpts...)
	if rpcErr != nil {
		if s.transport.isClosed() {
			return nil, ErrTransportClosed
		}
		return nil, normalizeGRPCError(rpcErr)
	}
	s.lastStream = streamClient
	return streamClient, nil
}

func (s *streamExecState) onAttemptEnd(recv stream.Receiver, err error) {
	if err == nil {
		// A consumer may pause between pulls after the last response arrived.
		if s.attemptCount > 1 {
			s.attemptEnd = time.Now()
		}
		return
	}
	if s.isLocalCanceled(err) || errors.Is(err, ErrTransportClosed) {
		return
	}
	streamClient, _ := recv.(sppb.Spanner_ExecuteStreamingSqlClient)
	s.recordFailedAttempt(err, streamClient)
}

func (s *streamExecState) serverTiming(streamClient sppb.Spanner_ExecuteStreamingSqlClient) transport.ServerTiming {
	if !s.skipTelemetry && streamClient != nil {
		if md, err := streamClient.Header(); err == nil && md != nil {
			return transport.ParseServerTimingHeaders(md)
		}
	}
	return transport.ServerTiming{}
}

func (s *streamExecState) newAttemptTelemetry(code codes.Code, timing transport.ServerTiming) attemptTelemetry {
	end := s.attemptEnd
	if end.IsZero() {
		end = time.Now()
	}
	return attemptTelemetry{
		Code:         int32(code),
		LatencyMs:    float64(end.Sub(s.attemptStart)) / float64(time.Millisecond),
		GFELatencyMs: optionalFloat64(timing.GFELatencyMs, timing.HasGFELatency),
		AFELatencyMs: optionalFloat64(timing.AFELatencyMs, timing.HasAFELatency),
		ResumeToken:  s.currentResumeToken,
	}
}

func (s *streamExecState) recordFailedAttempt(err error, streamClient sppb.Spanner_ExecuteStreamingSqlClient) {
	code := status.Code(err)
	if code == codes.Unknown {
		code = status.FromContextError(err).Code()
	}
	s.failedAttempts = append(s.failedAttempts, s.newAttemptTelemetry(code, s.serverTiming(streamClient)))
}

func (s *streamExecState) buildTelemetry() StreamTelemetry {
	timing := s.serverTiming(s.lastStream)
	tel := StreamTelemetry{
		AttemptCount:  s.attemptCount,
		RequestID:     s.currentAttemptReqID,
		GFELatencyMs:  timing.GFELatencyMs,
		HasGFELatency: timing.HasGFELatency,
		AFELatencyMs:  timing.AFELatencyMs,
		HasAFELatency: timing.HasAFELatency,
	}
	if !s.skipTelemetry && s.lastStream != nil {
		tel.DirectPathUsed = transport.IsDirectPathUsed(s.lastStream.Context())
	}
	if s.attemptCount > 1 && len(s.failedAttempts) > 0 {
		attempts := slices.Clip(s.failedAttempts)
		if !s.attemptEnd.IsZero() && s.attemptCount == int64(len(attempts)+1) {
			attempts = append(attempts, s.newAttemptTelemetry(codes.OK, timing))
		}
		encoded, err := json.Marshal(attempts)
		if err != nil {
			if s.transport != nil && s.transport.logger != nil {
				s.transport.logger.Printf("spanner sharedcore: failed to marshal attempt telemetry: %v", err)
			}
		} else {
			tel.AttemptsJSON = encoded
		}
	}
	return tel
}

func (s *SQLStream) observeMetadataAndTokens(prs *sppb.PartialResultSet) {
	if prs.Metadata != nil {
		s.rowd.ObserveMetadata(prs.Metadata)
		if prs.Metadata.Transaction != nil && len(prs.Metadata.Transaction.Id) > 0 && len(s.learnedTxID) == 0 {
			s.learnedTxID = bytes.Clone(prs.Metadata.Transaction.Id)
		}
		if !s.seenMetadata {
			s.pending.Metadata = prs.Metadata
			s.seenMetadata = true
		}
	}
	if prs.PrecommitToken != nil {
		if seq := prs.PrecommitToken.GetSeqNum(); !s.hasPrecommit || seq > s.maxPrecommitSeq {
			s.pending.PrecommitToken = prs.PrecommitToken
			s.maxPrecommitSeq = seq
			s.hasPrecommit = true
		}
	}
}

func (s *SQLStream) onAbort(items []stream.ReceivedPartialResultSet, err error) {
	if s.isLocalCanceled(err) || errors.Is(err, ErrTransportClosed) {
		return
	}
	// Observe inline transaction metadata and highest precommit token from
	// buffered uncheckpointed chunks without decoding or emitting uncheckpointed rows.
	for _, item := range items {
		s.observeMetadataAndTokens(item.(*sppb.PartialResultSet))
	}
}

// OpenStreamingSQL prepares a stream. The first NextBatch starts the RPC.
// The total timeout starts at OpenStreamingSQL, including time between pulls.
func (t *Transport) OpenStreamingSQL(ctx context.Context, req StreamRequest) (*SQLStream, error) {
	return t.openStreamingSQL(ctx, nil, req, nil)
}

func (t *Transport) openStreamingSQL(ctx context.Context, client ChannelClient, req StreamRequest, onDrainDone func()) (*SQLStream, error) {
	if t.isClosed() || (client == nil && t.pool == nil) {
		return nil, ErrTransportClosed
	}
	ctx, cancel, err := applyStreamTimeout(ctx, req.Retry)
	if err != nil {
		return nil, err
	}
	if client == nil {
		client, err = t.PickClient(ctx)
		if err != nil {
			cancel()
			return nil, normalizeGRPCError(err)
		}
	}
	session := extractSessionFromRequestBytes(req.RequestBytes)
	ctx, callerReqID := buildOutgoingContext(ctx, t.sessionMD, req, session)
	s := &SQLStream{
		streamExecState: streamExecState{
			ctx:           ctx,
			transport:     t,
			client:        client,
			requestBytes:  req.RequestBytes,
			sessionStr:    session,
			callerReqID:   callerReqID,
			skipTelemetry: req.Options.SkipTelemetry,
		},
		batchSize:            req.Batch.BatchRowSize,
		flushOnChunkBoundary: req.Batch.FlushOnChunkBoundary,
		cancel:               cancel,
		onDrainDone:          onDrainDone,
	}
	if s.batchSize <= 0 {
		s.batchSize = defaultBatchRowSize
	}
	hooks := stream.Hooks{
		Logger:                  t.logger,
		MaxUncheckpointedChunks: req.Batch.MaxUncheckpointedChunks,
		RetryResourceExhausted:  true,
		OnAttemptStart:          s.onAttemptStart,
		OnAttemptEnd:            s.onAttemptEnd,
		OnAbort:                 s.onAbort,
		RetrySleep:              s.retrySleep,
		Recv: func(recv stream.Receiver) (stream.ReceivedPartialResultSet, error) {
			prs, err := recv.Recv()
			if err != nil {
				if err == io.EOF {
					s.sawEOF = true
				} else if t.isClosed() {
					return nil, ErrTransportClosed
				}
				return nil, err
			}
			return prs, nil
		},
	}
	if !req.Retry.HasTimeout || req.Retry.Timeout == 0 {
		hooks.RetryBudget = req.Retry.UntimedRetryBudget
	}
	s.decoder = stream.NewResumableDecoder(ctx, s.openAttemptStream, hooks)
	return s, nil
}

// Pool shutdown interrupts active RPCs, but not a decoder sleeping between attempts.
func (s *streamExecState) retrySleep(ctx context.Context, delay time.Duration) error {
	// A canceled backoff or failed preparation of the next attempt must not
	// report headers, trailers or a request ID from the previous attempt.
	s.lastStream = nil
	s.currentAttemptReqID = ""
	if err := s.stopErr(ctx); err != nil {
		return err
	}
	if delay <= 0 {
		return nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-s.transport.closeSignal():
	case <-timer.C:
	}
	return s.stopErr(ctx)
}

// Close stops reading and cancels any in-flight RPC or retry. It is safe to
// call repeatedly, including while NextBatch is blocked.
func (s *SQLStream) Close() {
	s.closeOnce.Do(s.cancel)
}

// Telemetry returns a snapshot of the stream metrics. After an early Close,
// AttemptsJSON omits any unfinished attempt instead of recording an RPC failure.
func (s *SQLStream) Telemetry() StreamTelemetry {
	if s.err != nil {
		return s.telemetry
	}
	tel := s.buildTelemetry()
	if errors.Is(s.ctx.Err(), context.Canceled) || s.transport.isClosed() {
		tel.RequestID = ""
	}
	return tel
}

func (s *SQLStream) batchReady() bool {
	return len(s.pending.Rows) >= s.batchSize || s.pending.IsLast ||
		(s.flushOnChunkBoundary && s.hasPending() && s.decoder.Queue().Empty())
}

// NextBatch returns at most BatchRowSize complete rows. The last batch may be
// empty and has IsLast set; subsequent calls return io.EOF. Pending complete
// rows and transaction metadata precede an RPC or decode error. Closing or
// timing out between pulls discards the unread remainder.
func (s *SQLStream) NextBatch() (RawBatch, error) {
	if s.err != nil {
		return RawBatch{}, s.err
	}
	if s.transport.isClosed() {
		return s.fail(ErrTransportClosed, false)
	}
	if err := s.ctx.Err(); err != nil {
		// A deadline can expire while the consumer holds a split response.
		s.pending = RawBatch{}
		return s.fail(err, false)
	}
	// Fill a short remainder from the next chunk unless the caller requested
	// a flush at the checkpoint. A full slice needs no further reads.
	for !s.batchReady() {
		if !s.decoder.Next() {
			if err := s.decoder.LastErr(); err != nil {
				return s.fail(err, true)
			}
			if !s.rowd.Done() {
				s.recordFailedAttempt(stream.ErrEarlyReadEnd, s.lastStream)
				return s.fail(stream.ErrEarlyReadEnd, false)
			}
			s.pending.IsLast = true
			break
		}
		prs := s.decoder.Get().(*sppb.PartialResultSet)
		s.decoder.ClearCurrent()
		s.observeMetadataAndTokens(prs)
		var err error
		s.pending.Rows, _, err = s.rowd.AppendRows(s.pending.Rows, prs)
		if err != nil {
			s.recordFailedAttempt(err, s.lastStream)
			return s.fail(err, false)
		}
		if prs.Stats != nil {
			s.pending.Stats = prs.Stats
		}
		// The decoder can observe EOF before yielding its buffered chunks.
		s.pending.IsLast = (prs.GetLast() || s.sawEOF) && s.decoder.Queue().Empty() && s.rowd.Done()
	}
	return s.takeBatch(), nil
}

func (s *SQLStream) takeBatch() RawBatch {
	b := s.pending
	b.Fields = s.rowd.Fields()
	if len(b.Rows) > s.batchSize {
		// Deliver metadata and tokens once, and keep stats with the last slice.
		s.pending = RawBatch{Rows: slices.Clip(b.Rows[s.batchSize:]), Stats: b.Stats, IsLast: b.IsLast}
		b.Rows = b.Rows[:s.batchSize:s.batchSize]
		b.Stats = nil
		b.IsLast = false
		return b
	}
	s.pending = RawBatch{}
	if b.IsLast {
		s.err = io.EOF
		s.telemetry = s.buildTelemetry()
		if s.sawEOF {
			s.Close()
		} else {
			// With Last=true, transfer cancellation to the trailing EOF drain
			// so a deferred Close does not reset the successful HTTP/2 stream.
			s.closeOnce.Do(func() { go drainStream(s.lastStream, s.cancel, s.onDrainDone) })
		}
	}
	return b
}

func drainStream(recv stream.Receiver, cancel context.CancelFunc, done func()) {
	timer := time.AfterFunc(stream.DrainStreamTimeout, cancel)
	_, _ = recv.Recv()
	timer.Stop()
	cancel()
	if done != nil {
		done()
	}
}

func (s *SQLStream) fail(err error, collectTrailers bool) (RawBatch, error) {
	s.err = normalizeGRPCError(err)
	s.telemetry = s.buildTelemetry()
	if s.isLocalCanceled(err) || errors.Is(err, ErrTransportClosed) {
		s.telemetry.RequestID = ""
		s.pending = RawBatch{}
	} else if collectTrailers && s.lastStream != nil {
		if trailers := s.lastStream.Trailer(); len(trailers) != 0 {
			s.telemetry.ErrorTrailers = trailers.Copy()
		}
	}
	s.Close()
	s.decoder.Queue().Clear(nil)
	if s.hasPending() {
		return s.takeBatch(), nil
	}
	return RawBatch{}, s.err
}
