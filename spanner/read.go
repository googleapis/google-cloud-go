/*
Copyright 2017 Google LLC

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package spanner

import (
	"context"
	"log"
	"slices"
	"sync/atomic"
	"time"

	"cloud.google.com/go/internal/protostruct"
	"cloud.google.com/go/internal/trace"
	sppb "cloud.google.com/go/spanner/apiv1/spannerpb"
	internalstream "cloud.google.com/go/spanner/internal/stream"
	"github.com/googleapis/gax-go/v2"
	otcodes "go.opentelemetry.io/otel/codes"
	otrace "go.opentelemetry.io/otel/trace"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	proto3 "google.golang.org/protobuf/types/known/structpb"
)

// streamingReceiver is the interface for receiving data from a client side
// stream.
type streamingReceiver = internalstream.Receiver

// streamRPC starts a stream that resumes the results at resumeToken, if set.
type streamRPC = internalstream.RPCFunc

// receivedPartialResultSet is a PartialResultSet that was received from a
// stream. It is a *sppb.PartialResultSet, unless the client is built with the
// spanner_vtproto build tag. See vtproto_stream.go.
type receivedPartialResultSet = internalstream.ReceivedPartialResultSet

type streamingFinalizer interface {
	finish()
}

type requestIDHeaderProvider interface {
	requestIDHeaderInjector(context.Context) (*requestIDWrap, error)
}

func shouldRetryResourceExhaustedInStreaming(_ spannerClient) bool {
	return true
}

func shouldAllowRetryResourceExhaustedWithoutDelayInStreaming(client spannerClient) bool {
	_, ok := client.(*locationAwareSpannerClient)
	return ok
}

// errEarlyReadEnd returns error for read finishes when gRPC stream is still
// active.
func errEarlyReadEnd() error {
	return ToSpannerError(internalstream.ErrEarlyReadEnd)
}

// stream is the internal fault tolerant method for streaming data from Cloud
// Spanner.
func stream(
	ctx context.Context,
	logger *log.Logger,
	meterTracerFactory *builtinMetricsTracerFactory,
	rpc func(ct context.Context, resumeToken []byte, opts ...gax.CallOption) (streamingReceiver, error),
	setTimestamp func(time.Time),
	release func(error),
	reqIDProvider requestIDHeaderProvider,
) *RowIterator {
	return streamWithTransactionCallbacks(
		ctx,
		logger,
		meterTracerFactory,
		rpc,
		nil,
		func(err error) error {
			return err
		},
		nil,
		setTimestamp,
		release,
		reqIDProvider,
		true,
		false,
		false,
	)
}

// streamWithTransactionCallbacks creates a RowIterator for streaming results with
// transaction-specific callbacks for setting transaction ID, updating state, and precommit tokens.
// With borrowRows, a client built with the spanner_vtproto build tag decodes the
// results with vtprotobuf and reuses the rows. See vtproto_stream.go.
func streamWithTransactionCallbacks(
	ctx context.Context,
	logger *log.Logger,
	meterTracerFactory *builtinMetricsTracerFactory,
	rpc func(ct context.Context, resumeToken []byte, opts ...gax.CallOption) (streamingReceiver, error),
	setTransactionID func(transactionID),
	updateTxState func(err error) error,
	updatePrecommitToken func(token *sppb.MultiplexedSessionPrecommitToken),
	setTimestamp func(time.Time),
	release func(error),
	reqIDProvider requestIDHeaderProvider,
	retryResourceExhausted bool,
	allowRetryResourceExhaustedWithoutDelay bool,
	borrowRows bool,
) *RowIterator {
	ctx, cancelCause := context.WithCancelCause(ctx)
	cancel := func() { cancelCause(errStreamStoppedByReader) }
	ctx, _ = startSpan(ctx, "RowIterator")
	var vt *vtStream
	if borrowRows {
		vt = newVTStream()
	}
	if vt != nil {
		rpc = vt.withCodec(rpc)
	}
	streamd := newResumableStreamDecoder(ctx, cancel, logger, rpc, reqIDProvider, retryResourceExhausted, allowRetryResourceExhaustedWithoutDelay, meterTracerFactory, vt)
	return &RowIterator{
		streamd:              streamd,
		rowd:                 &partialResultSetDecoder{},
		setTransactionID:     setTransactionID,
		updatePrecommitToken: updatePrecommitToken,
		updateTxState:        updateTxState,
		setTimestamp:         setTimestamp,
		release:              release,
		cancel:               cancel,
	}
}

// rowIterator is an interface for iterating over Rows.
type rowIterator interface {
	Next() (*Row, error)
	Do(f func(r *Row) error) error
	Stop()
}

// RowIterator is an iterator over Rows.
type RowIterator struct {
	// The plan for the query. Available after RowIterator.Next returns
	// iterator.Done if QueryWithStats was called.
	QueryPlan *sppb.QueryPlan

	// Execution statistics for the query. Available after RowIterator.Next
	// returns iterator.Done if QueryWithStats was called.
	QueryStats map[string]interface{}

	// For a DML statement, the number of rows affected. For PDML, this is a
	// lower bound. Available for DML statements after RowIterator.Next returns
	// iterator.Done.
	RowCount int64

	// The metadata of the results of the query. The metadata are available
	// after the first call to RowIterator.Next(), unless the first call to
	// RowIterator.Next() returned an error that is not equal to iterator.Done.
	Metadata *sppb.ResultSetMetadata

	streamd              *resumableStreamDecoder
	rowd                 *partialResultSetDecoder
	setTransactionID     func(transactionID)
	updateTxState        func(err error) error
	updatePrecommitToken func(token *sppb.MultiplexedSessionPrecommitToken)
	setTimestamp         func(time.Time)
	release              func(error)
	cancel               func()
	err                  error
	rows                 []*Row
	sawStats             bool
}

// this is for safety from future changes to RowIterator making sure that it implements rowIterator interface.
var _ rowIterator = (*RowIterator)(nil)

// Next returns the next result. Its second return value is iterator.Done if
// there are no more results. Once Next returns Done, all subsequent calls
// will return Done.
func (r *RowIterator) Next() (*Row, error) {
	row, err := r.next()
	if err != nil && r.streamd != nil && r.streamd.mt != nil {
		// The built-in metrics operation of the result stream ends when Next
		// first returns an error or iterator.Done.
		code := codes.OK
		if err != iterator.Done {
			code, _ = convertToGrpcStatusErr(err)
		}
		r.streamd.finishOperation(code)
	}
	return row, err
}

func (r *RowIterator) next() (*Row, error) {
	if r.err != nil {
		return nil, r.err
	}
	if r.streamd.vt != nil {
		return r.streamd.vt.next(r)
	}
	for len(r.rows) == 0 && r.streamd.next() {
		prs := r.streamd.get().(*sppb.PartialResultSet)
		if err := r.handlePartialResultSet(prs.Metadata, prs.Stats, prs.GetPrecommitToken()); err != nil {
			return nil, err
		}
		var metadata *sppb.ResultSetMetadata
		r.rows, metadata, r.err = r.rowd.add(prs)
		if metadata != nil {
			r.Metadata = metadata
		}
		if r.err != nil {
			return nil, r.err
		}
		if !r.rowd.ts.IsZero() && r.setTimestamp != nil {
			r.setTimestamp(r.rowd.ts)
			r.setTimestamp = nil
		}
	}
	if len(r.rows) > 0 {
		row := r.rows[0]
		r.rows = r.rows[1:]
		return row, nil
	}
	return nil, r.endOfResults()
}

// handlePartialResultSet passes the metadata, stats and precommit token of a
// PartialResultSet to the iterator and its callbacks.
func (r *RowIterator) handlePartialResultSet(metadata *sppb.ResultSetMetadata, stats *sppb.ResultSetStats, precommitToken *sppb.MultiplexedSessionPrecommitToken) error {
	if r.setTransactionID != nil {
		// this is when Read/Query is executed using ReadWriteTransaction
		// and server returned the first stream response.
		if metadata != nil && metadata.Transaction != nil {
			r.setTransactionID(metadata.Transaction.GetId())
		} else {
			// This code block should never run ideally, server is expected to return a transactionID in response
			// if request contains TransactionSelector::Begin option, this is here as fallback to retry with
			// explicit transactionID after a retry.
			r.setTransactionID(nil)
			r.err = r.updateTxState(errInlineBeginTransactionFailed(nil))
			return r.err
		}
		r.setTransactionID = nil
	}
	if r.updatePrecommitToken != nil {
		r.updatePrecommitToken(precommitToken)
	}
	if stats != nil {
		r.sawStats = true
		r.QueryPlan = stats.QueryPlan
		r.QueryStats = protostruct.DecodeToMap(stats.QueryStats)
		if stats.RowCount != nil {
			rc, err := extractRowCount(stats)
			if err != nil {
				return err
			}
			r.RowCount = rc
		}
	}
	return nil
}

// endOfResults sets and returns the error of an iterator that has no more
// rows.
func (r *RowIterator) endOfResults() error {
	if err := r.streamd.lastErr(); err != nil {
		r.err = r.updateTxState(ToSpannerError(err))
	} else if !r.rowd.done() {
		r.err = errEarlyReadEnd()
	} else {
		r.cancel = nil
		r.err = iterator.Done
	}
	return r.err
}

func extractRowCount(stats *sppb.ResultSetStats) (int64, error) {
	if stats.RowCount == nil {
		return 0, spannerErrorf(codes.Internal, "missing RowCount")
	}
	switch rc := stats.RowCount.(type) {
	case *sppb.ResultSetStats_RowCountExact:
		return rc.RowCountExact, nil
	case *sppb.ResultSetStats_RowCountLowerBound:
		return rc.RowCountLowerBound, nil
	default:
		return 0, spannerErrorf(codes.Internal, "unknown RowCount type %T", stats.RowCount)
	}
}

// Do calls the provided function once in sequence for each row in the
// iteration. If the function returns a non-nil error, Do immediately returns
// that error.
//
// If there are no rows in the iterator, Do will return nil without calling the
// provided function.
//
// Do always calls Stop on the iterator.
func (r *RowIterator) Do(f func(r *Row) error) error {
	defer r.Stop()
	for {
		row, err := r.Next()
		switch err {
		case iterator.Done:
			return nil
		case nil:
			if err = f(row); err != nil {
				return err
			}
		default:
			return err
		}
	}
}

// detach returns row, or a copy of it if r reuses its rows, so that the result
// stays valid after the next call to Next or Stop.
func (r *RowIterator) detach(row *Row) *Row {
	if r.streamd == nil || r.streamd.vt == nil {
		return row
	}
	return detachRow(row)
}

// Stop terminates the iteration. It should be called after you finish using the
// iterator.
func (r *RowIterator) Stop() {
	if r.streamd != nil && r.err == nil {
		// Stop before Next returned an error or iterator.Done ends the built-in
		// metrics operation without an error, as the caller chose to stop
		// reading. Iterators that are neither stopped nor read to the end never
		// record their operation.
		r.streamd.finishOperation(codes.OK)
	}
	if r.streamd != nil {
		if r.err != nil && r.err != iterator.Done {
			defer trace.EndSpan(r.streamd.ctx, r.err)
		} else {
			defer trace.EndSpan(r.streamd.ctx, nil)
		}
	}
	if r.streamd != nil && r.streamd.vt != nil {
		r.streamd.vt.stop(r.streamd)
		r.streamd.d.ClearCurrent()
	}
	if r.cancel != nil {
		r.cancel()
	}
	if r.streamd != nil && r.streamd.d != nil {
		if finalizer, ok := r.streamd.d.Stream().(streamingFinalizer); ok {
			finalizer.finish()
		}
	}
	if r.release != nil {
		r.release(r.err)
		if r.err == nil {
			r.err = spannerErrorf(codes.FailedPrecondition, "Next called after Stop")
		}
		r.release = nil
	}
}

// partialResultQueue wraps internalstream.PartialResultQueue with package-local
// release semantics for vtprotobuf buffers.
type partialResultQueue struct {
	q *internalstream.PartialResultQueue
}

func (q *partialResultQueue) pop() receivedPartialResultSet {
	if q.q == nil {
		return nil
	}
	return q.q.Pop()
}

func (q *partialResultQueue) clear() {
	if q.q == nil {
		return
	}
	q.q.Clear(releasePartialResultSet)
}

func (q *partialResultQueue) dump() []receivedPartialResultSet {
	if q.q == nil {
		return nil
	}
	return q.q.Dump()
}

// resumableStreamDecoderState aliases internalstream.State for in-package tests.
type resumableStreamDecoderState = internalstream.State

const (
	unConnected         = internalstream.UnConnected
	queueingRetryable   = internalstream.QueueingRetryable
	queueingUnretryable = internalstream.QueueingUnretryable
	aborted             = internalstream.Aborted
	finished            = internalstream.Finished
)

var (
	// maxBytesBetweenResumeTokens is the maximum amount of bytes that
	// resumableStreamDecoder in queueingRetryable state can use to queue
	// PartialResultSets before getting into queueingUnretryable state.
	maxBytesBetweenResumeTokens = internalstream.DefaultMaxBytesBetweenResumeTokens
)

// drainStreamTimeout bounds how long the background goroutine spawned after
// PartialResultSet.Last=true waits for trailing EOF before canceling the stream
// context.
const drainStreamTimeout = internalstream.DrainStreamTimeout

// resumableStreamDecoder adapts internalstream.ResumableDecoder for RowIterator
// with built-in metrics, OpenTelemetry span termination, request-ID headers,
// and optional spanner_vtproto decoding.
type resumableStreamDecoder struct {
	d                        *internalstream.ResumableDecoder
	stateWitness             func(resumableStreamDecoderState)
	witnessWired             bool
	ctx                      context.Context
	cancel                   func()
	q                        partialResultQueue
	bytesBetweenResumeTokens int32
	np                       receivedPartialResultSet
	resumeToken              []byte
	backoff                  gax.Backoff
	reqIDProvider            requestIDHeaderProvider
	reqIDInjector            *requestIDWrap
	vt                       *vtStream
	streamOperationMetrics
}

func newResumableStreamDecoder(
	ctx context.Context,
	cancel func(),
	logger *log.Logger,
	rpc func(ct context.Context, restartToken []byte, opts ...gax.CallOption) (streamingReceiver, error),
	reqIDProvider requestIDHeaderProvider,
	retryResourceExhausted bool,
	allowRetryResourceExhaustedWithoutDelay bool,
	meterTracerFactory *builtinMetricsTracerFactory,
	vt *vtStream,
) *resumableStreamDecoder {
	r := &resumableStreamDecoder{
		ctx:                    ctx,
		cancel:                 cancel,
		backoff:                DefaultRetryBackoff,
		reqIDProvider:          reqIDProvider,
		vt:                     vt,
		streamOperationMetrics: streamOperationMetrics{meterTracerFactory: meterTracerFactory},
	}
	hooks := internalstream.Hooks{
		Logger:                                  logger,
		Backoff:                                 DefaultRetryBackoff,
		MaxBytesBetweenResumeTokens:             atomic.LoadInt32(&maxBytesBetweenResumeTokens),
		RetryResourceExhausted:                  retryResourceExhausted,
		AllowRetryResourceExhaustedWithoutDelay: allowRetryResourceExhaustedWithoutDelay,
		OnAttemptStart: func(attemptCtx context.Context, attempt uint32, _ []byte) (context.Context, []gax.CallOption, error) {
			riw, err := r.reqIDInjectorOrNew()
			if err != nil {
				return attemptCtx, nil, err
			}
			r.startAttempt(attemptCtx)
			return contextWithBuiltinMetricsTracer(attemptCtx, r.mt), []gax.CallOption{riw.withNextRetryAttempt(attempt)}, nil
		},
		OnLast: func(st streamingReceiver) {
			if span := otrace.SpanFromContext(st.Context()); span != nil && span.IsRecording() {
				span.SetStatus(otcodes.Ok, "Stream finished successfully")
				span.End()
			}
			if r.cancel != nil {
				// Remove the cancel function to prevent iter.Stop from also calling it.
				c := r.cancel
				r.cancel = nil
				go func() {
					// A server may keep the stream open after Last=true, and the parent
					// ctx may never end, so bound how long the drain waits for trailers.
					timer := time.AfterFunc(drainStreamTimeout, c)
					drainStream(vt, st)
					timer.Stop()
					c()
				}()
			}
			r.reqIDInjector = nil
		},
		OnEOF: func(streamingReceiver) {
			if r.cancel != nil {
				r.cancel()
			}
			r.reqIDInjector = nil
		},
	}
	if meterTracerFactory != nil && meterTracerFactory.enabled {
		hooks.OnAttemptEnd = func(_ streamingReceiver, err error) {
			if err == nil {
				r.endAttempt(codes.OK)
			} else if r.mt != nil {
				r.endAttempt(status.Code(err))
			}
		}
	}
	if vt != nil {
		hooks.Recv = func(st streamingReceiver) (receivedPartialResultSet, error) {
			return recvPartialResultSet(vt, st)
		}
		hooks.Size = partialResultSetSize
		hooks.Release = releasePartialResultSet
	}
	r.d = internalstream.NewResumableDecoder(ctx, rpc, hooks)
	r.q.q = r.d.Queue()
	return r
}

func (d *resumableStreamDecoder) syncState() {
	d.resumeToken = d.d.ResumeToken()
	d.bytesBetweenResumeTokens = d.d.BytesBetweenResumeTokens()
}

func (d *resumableStreamDecoder) reqIDInjectorOrNew() (*requestIDWrap, error) {
	if d.reqIDInjector == nil {
		if d.reqIDProvider == nil {
			return nil, spannerErrorf(codes.Internal, "request-id header provider is unavailable")
		}
		riw, err := d.reqIDProvider.requestIDHeaderInjector(d.ctx)
		if err != nil {
			return nil, err
		}
		if riw == nil {
			return nil, spannerErrorf(codes.Internal, "request-id header injector is unavailable")
		}
		d.reqIDInjector = riw
	}
	return d.reqIDInjector, nil
}

func (d *resumableStreamDecoder) next() bool {
	if d.stateWitness != nil {
		if !d.witnessWired {
			d.witnessWired = true
			d.d.SetStateWitness(func(s resumableStreamDecoderState) {
				d.syncState()
				d.stateWitness(s)
			})
		}
	} else if d.witnessWired {
		d.witnessWired = false
		d.d.SetStateWitness(nil)
	}
	d.d.SetBackoff(d.backoff)
	ok := d.d.Next()
	d.np = d.d.Get()
	d.syncState()
	return ok
}

func (d *resumableStreamDecoder) get() receivedPartialResultSet {
	return d.np
}

func (d *resumableStreamDecoder) lastErr() error {
	return d.d.LastErr()
}

// partialResultSetDecoder adapts internalstream.PartialResultSetDecoder to yield
// *Row values for RowIterator (and exposes chunk merging for vtproto_stream.go).
// Note: row and chunked are mutated directly by vtproto_stream.go under the
// spanner_vtproto build tag.
type partialResultSetDecoder struct {
	d       internalstream.PartialResultSetDecoder
	rawRows [][]*proto3.Value
	row     Row
	chunked bool
	ts      time.Time
}

func errChunkedEmptyRow() error {
	return ToSpannerError(internalstream.ErrChunkedEmptyRow)
}

func errMissingRowType() error {
	return ToSpannerError(internalstream.ErrMissingRowType)
}

func (p *partialResultSetDecoder) add(r *sppb.PartialResultSet) ([]*Row, *sppb.ResultSetMetadata, error) {
	rawRows, md, err := p.d.AppendRows(p.rawRows[:0], r)
	defer func() {
		clear(rawRows)
		p.rawRows = rawRows[:0]
	}()
	p.ts = p.d.Timestamp()
	fields := p.d.Fields()
	p.row.fields = fields
	if err != nil {
		return nil, md, ToSpannerError(err)
	}
	if len(rawRows) == 0 {
		return nil, md, nil
	}
	rows := make([]*Row, len(rawRows))
	for i, vals := range rawRows {
		// Clone vals so retaining a single *Row does not pin the entire
		// PartialResultSet.Values backing array in GC.
		rows[i] = &Row{fields: fields, vals: slices.Clone(vals)}
	}
	return rows, md, nil
}

func (p *partialResultSetDecoder) observeMetadata(metadata *sppb.ResultSetMetadata) {
	p.d.ObserveMetadata(metadata)
	p.row.fields = p.d.Fields()
	p.ts = p.d.Timestamp()
}

func (p *partialResultSetDecoder) merge(a, b *proto3.Value) (*proto3.Value, error) {
	merged, err := internalstream.MergeValues(a, b)
	if err != nil {
		return nil, ToSpannerError(err)
	}
	return merged, nil
}

func (p *partialResultSetDecoder) done() bool {
	return p.d.Done() && len(p.row.vals) == 0 && !p.chunked
}
