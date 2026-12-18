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
	"strconv"
	"strings"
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
	proto3 "google.golang.org/protobuf/types/known/structpb"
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
		// read the returned buffer asynchronously after ExecuteStreamingSQL exits.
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
	return ctx, func() {}, nil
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

type streamExecState struct {
	ctx                 context.Context
	transport           *Transport
	client              ChannelClient
	onBatch             func(RawBatch) error
	rowd                stream.PartialResultSetDecoder
	baseReq             *sppb.ExecuteSqlRequest
	requestBytes        []byte
	learnedTxID         []byte
	lastStream          sppb.Spanner_ExecuteStreamingSqlClient
	lastRecvErr         error
	reqIDWrap           *requestid.Wrap
	attemptStart        time.Time
	failedAttempts      []attemptTelemetry
	pendingMetadata     *sppb.ResultSetMetadata
	pendingStats        *sppb.ResultSetStats
	pendingPrecommit    *sppb.MultiplexedSessionPrecommitToken
	pendingRows         [][]*proto3.Value
	attemptCount        int64
	maxPrecommitSeq     int32
	currentResumeToken  []byte
	callerReqID         string
	currentAttemptReqID string
	sessionStr          string
	skipTelemetry       bool
	seenMetadata        bool
	hasPrecommit        bool
}

func (s *streamExecState) hasPending() bool {
	return len(s.pendingRows) > 0 || s.pendingMetadata != nil || s.pendingStats != nil || s.pendingPrecommit != nil
}

func (s *streamExecState) isLocalCanceled(err error) bool {
	return errors.Is(err, context.Canceled) ||
		(status.Code(err) == codes.Canceled && errors.Is(s.ctx.Err(), context.Canceled))
}

func (s *streamExecState) onAttemptStart(attemptCtx context.Context, attempt uint32, resumeToken []byte) (context.Context, []gax.CallOption, error) {
	// Clear prior-attempt state first so a local pre-attempt failure (e.g.
	// Transport.Close during retry backoff) never stamps a stale request ID.
	s.lastStream = nil
	s.currentAttemptReqID = ""
	if s.transport.isClosed() {
		return attemptCtx, nil, ErrTransportClosed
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
		if key := s.reqIDWrap.LogicalRequestKey(); key != "" {
			reqID = key + "." + strconv.FormatUint(uint64(attempt), 10)
		}
		reqIDOpt = s.reqIDWrap.WithNextRetryAttempt(attempt)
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
		return
	}
	s.lastRecvErr = err
	if errors.Is(err, ErrTransportClosed) {
		s.lastStream = nil
		s.recordFailedAttempt(ErrTransportClosed, nil)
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
	return attemptTelemetry{
		Code:         int32(code),
		LatencyMs:    float64(time.Since(s.attemptStart)) / float64(time.Millisecond),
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

func (s *streamExecState) buildTelemetry(finalSuccess bool) StreamTelemetry {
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
		if finalSuccess && s.attemptCount == int64(len(attempts)+1) {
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

func (s *streamExecState) flushBatch(isLast bool) (StreamTelemetry, error) {
	if !s.hasPending() && !isLast {
		return StreamTelemetry{}, nil
	}
	var tel StreamTelemetry
	var batchTel *StreamTelemetry
	if isLast {
		tel = s.buildTelemetry(true)
		if s.onBatch != nil {
			cp := tel
			batchTel = &cp
		}
	}
	batch := RawBatch{
		Fields:         s.rowd.Fields(),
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

func (s *streamExecState) observeMetadataAndTokens(prs *sppb.PartialResultSet) {
	if prs.Metadata != nil {
		s.rowd.ObserveMetadata(prs.Metadata)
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
}

func (s *streamExecState) flushPendingOnError() {
	if _, flushErr := s.flushBatch(false); flushErr != nil && s.transport != nil && s.transport.logger != nil {
		s.transport.logger.Printf("spanner sharedcore: onBatch error while flushing pending metadata: %v", flushErr)
	}
}

func (s *streamExecState) onAbort(items []stream.ReceivedPartialResultSet, err error) {
	if s.isLocalCanceled(err) || errors.Is(err, ErrTransportClosed) {
		return
	}
	// Observe inline transaction metadata and highest precommit token from
	// buffered uncheckpointed chunks without decoding or emitting uncheckpointed rows.
	for _, item := range items {
		s.observeMetadataAndTokens(item.(*sppb.PartialResultSet))
	}
	s.flushPendingOnError()
}

func (s *streamExecState) failDecode(err error) (StreamTelemetry, error) {
	s.flushPendingOnError()
	s.recordFailedAttempt(err, s.lastStream)
	return s.handleStreamError(err, false)
}

func (s *streamExecState) finishFlushErr(flushErr error) (StreamTelemetry, error) {
	s.recordFailedAttempt(flushErr, s.lastStream)
	tel := s.buildTelemetry(false)
	if s.isLocalCanceled(flushErr) || errors.Is(flushErr, ErrTransportClosed) {
		tel.RequestID = ""
	}
	return tel, flushErr
}

func (s *streamExecState) handleStreamError(err error, collectTrailers bool) (StreamTelemetry, error) {
	// Map transport-close cancellation before normalizeGRPCError converts raw
	// context.Canceled to a gRPC status error.
	if errors.Is(err, context.Canceled) && errors.Is(context.Cause(s.ctx), ErrTransportClosed) {
		err = ErrTransportClosed
	}
	err = normalizeGRPCError(err)
	tel := s.buildTelemetry(false)
	localCanceled := s.isLocalCanceled(err)
	if localCanceled || errors.Is(err, ErrTransportClosed) {
		tel.RequestID = ""
	}
	if collectTrailers && s.lastStream != nil && !localCanceled && !errors.Is(err, ErrTransportClosed) {
		if tr := s.lastStream.Trailer(); len(tr) > 0 {
			tel.ErrorTrailers = tr.Copy()
		}
	}
	return tel, err
}

// ExecuteStreamingSQL runs a streaming SQL query across the transport pool,
// assembling chunked PartialResultSets and delivering complete row batches to onBatch.
// onBatch may be nil; returning an error aborts the stream. StreamTelemetry is
// returned on both success and failure. All RPC and transport failures are returned
// as standard gRPC status errors; errors returned by onBatch are propagated unchanged
// (except secondary errors while flushing pending metadata on a prior failure, which
// are logged and suppressed).
func (t *Transport) ExecuteStreamingSQL(ctx context.Context, req StreamRequest, onBatch func(RawBatch) error) (StreamTelemetry, error) {
	return t.executeStreamingSQL(ctx, nil, req, onBatch, nil)
}

func (t *Transport) executeStreamingSQL(
	ctx context.Context,
	client ChannelClient,
	req StreamRequest,
	onBatch func(RawBatch) error,
	onDrainDone func(),
) (StreamTelemetry, error) {
	if t.isClosed() || (client == nil && t.pool == nil) {
		return StreamTelemetry{}, ErrTransportClosed
	}

	ctx, cancelTimeout, timeoutErr := applyStreamTimeout(ctx, req.Retry)
	if timeoutErr != nil {
		return StreamTelemetry{}, timeoutErr
	}
	ctx, cancelClose := context.WithCancelCause(ctx)
	stopCloseWatch := context.AfterFunc(t.closedContext(), func() {
		cancelClose(ErrTransportClosed)
	})
	cancelStream := func() {
		stopCloseWatch()
		cancelClose(nil)
		cancelTimeout()
	}
	defer func() { cancelStream() }() // closure: reassigned on Last=true async drain

	if client == nil {
		var err error
		if client, err = t.PickClient(ctx); err != nil {
			return StreamTelemetry{}, normalizeGRPCError(err)
		}
	}

	sessionStr := extractSessionFromRequestBytes(req.RequestBytes)
	ctx, callerReqID := buildOutgoingContext(ctx, t.sessionMD, req, sessionStr)

	batchRowSize := req.Batch.BatchRowSize
	if batchRowSize <= 0 {
		batchRowSize = defaultBatchRowSize
	}

	execState := streamExecState{
		ctx:           ctx,
		transport:     t,
		client:        client,
		onBatch:       onBatch,
		requestBytes:  req.RequestBytes,
		sessionStr:    sessionStr,
		callerReqID:   callerReqID,
		skipTelemetry: req.Options.SkipTelemetry,
	}

	hooks := stream.Hooks{
		Logger:                  t.logger,
		MaxUncheckpointedChunks: req.Batch.MaxUncheckpointedChunks,
		RetryResourceExhausted:  true,
		OnAttemptStart:          execState.onAttemptStart,
		OnAttemptEnd:            execState.onAttemptEnd,
		OnAbort:                 execState.onAbort,
		Recv: func(recv stream.Receiver) (stream.ReceivedPartialResultSet, error) {
			prs, err := recv.Recv()
			if err != nil {
				if err != io.EOF && t.isClosed() {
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

	streamd := stream.NewResumableDecoder(ctx, execState.openAttemptStream, hooks)

	for streamd.Next() {
		prs := streamd.Get().(*sppb.PartialResultSet)
		streamd.ClearCurrent()
		execState.observeMetadataAndTokens(prs)
		var addErr error
		execState.pendingRows, _, addErr = execState.rowd.AppendRows(execState.pendingRows, prs)
		if addErr != nil {
			return execState.failDecode(addErr)
		}
		if prs.Stats != nil {
			execState.pendingStats = prs.Stats
		}

		isStreamLast := prs.GetLast() && streamd.Queue().Empty() && execState.rowd.Done()
		shouldFlushChunk := req.Batch.FlushOnChunkBoundary && execState.hasPending() && streamd.Queue().Empty()
		if len(execState.pendingRows) >= batchRowSize || isStreamLast || shouldFlushChunk {
			tel, flushErr := execState.flushBatch(isStreamLast)
			if flushErr != nil {
				return execState.finishFlushErr(flushErr)
			}
			if isStreamLast {
				if streamClient, drainCancel := execState.lastStream, cancelStream; streamClient != nil {
					cancelStream = func() {}
					go func() {
						timer := time.AfterFunc(stream.DrainStreamTimeout, drainCancel)
						_, _ = streamClient.Recv()
						timer.Stop()
						drainCancel()
						if onDrainDone != nil {
							onDrainDone()
						}
					}()
				}
				return tel, nil
			}
		}
	}

	if streamErr := streamd.LastErr(); streamErr != nil {
		if (errors.Is(streamErr, context.Canceled) || errors.Is(streamErr, context.DeadlineExceeded)) && !errors.Is(streamErr, execState.lastRecvErr) {
			execState.lastStream = nil
			execState.currentAttemptReqID = ""
		}
		return execState.handleStreamError(streamErr, true)
	}
	if !execState.rowd.Done() {
		return execState.failDecode(stream.ErrEarlyReadEnd)
	}
	tel, flushErr := execState.flushBatch(true)
	if flushErr != nil {
		return execState.finishFlushErr(flushErr)
	}
	return tel, nil
}
