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
	"bytes"
	"context"
	"io"
	"log"
	"sync/atomic"
	"time"

	"cloud.google.com/go/internal/protostruct"
	"cloud.google.com/go/internal/trace"
	sppb "cloud.google.com/go/spanner/apiv1/spannerpb"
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
type streamingReceiver interface {
	Recv() (*sppb.PartialResultSet, error)
	Context() context.Context
}

// streamRPC starts a stream that resumes the results at resumeToken, if set.
type streamRPC = func(ctx context.Context, resumeToken []byte, opts ...gax.CallOption) (streamingReceiver, error)

// receivedPartialResultSet is a PartialResultSet that was received from a
// stream. It is a *sppb.PartialResultSet, unless the client is built with the
// spanner_vtproto build tag. See vtproto_stream.go.
type receivedPartialResultSet interface {
	GetResumeToken() []byte
	GetLast() bool
}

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
	return spannerErrorf(codes.FailedPrecondition, "read completed with active stream")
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
	streamd := newResumableStreamDecoder(ctx, cancel, logger, rpc, reqIDProvider, retryResourceExhausted, allowRetryResourceExhaustedWithoutDelay)
	streamd.meterTracerFactory = meterTracerFactory
	streamd.vt = vt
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
	}
	if r.cancel != nil {
		r.cancel()
	}
	if r.streamd != nil && r.streamd.stream != nil {
		if finalizer, ok := r.streamd.stream.(streamingFinalizer); ok {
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

// partialResultQueue implements a simple FIFO queue.  The zero value is a valid
// queue.
type partialResultQueue struct {
	q     []receivedPartialResultSet
	first int
	last  int
	n     int // number of elements in queue
}

// empty returns if the partialResultQueue is empty.
func (q *partialResultQueue) empty() bool {
	return q.n == 0
}

// errEmptyQueue returns error for dequeuing an empty queue.
func errEmptyQueue() error {
	return spannerErrorf(codes.OutOfRange, "empty partialResultQueue")
}

// peekLast returns the last item in partialResultQueue; if the queue
// is empty, it returns error.
func (q *partialResultQueue) peekLast() (receivedPartialResultSet, error) {
	if q.empty() {
		return nil, errEmptyQueue()
	}
	return q.q[(q.last+cap(q.q)-1)%cap(q.q)], nil
}

// push adds an item to the tail of partialResultQueue.
func (q *partialResultQueue) push(r receivedPartialResultSet) {
	if q.q == nil {
		q.q = make([]receivedPartialResultSet, 8 /* arbitrary */)
	}
	if q.n == cap(q.q) {
		buf := make([]receivedPartialResultSet, cap(q.q)*2)
		for i := 0; i < q.n; i++ {
			buf[i] = q.q[(q.first+i)%cap(q.q)]
		}
		q.q = buf
		q.first = 0
		q.last = q.n
	}
	q.q[q.last] = r
	q.last = (q.last + 1) % cap(q.q)
	q.n++
}

// pop removes an item from the head of partialResultQueue and returns it.
func (q *partialResultQueue) pop() receivedPartialResultSet {
	if q.n == 0 {
		return nil
	}
	r := q.q[q.first]
	q.q[q.first] = nil
	q.first = (q.first + 1) % cap(q.q)
	q.n--
	return r
}

// clear empties partialResultQueue and releases the PartialResultSets in it.
func (q *partialResultQueue) clear() {
	for !q.empty() {
		releasePartialResultSet(q.pop())
	}
	*q = partialResultQueue{}
}

// dump retrieves all items from partialResultQueue and return them in a slice.
// It is used only in tests.
func (q *partialResultQueue) dump() []receivedPartialResultSet {
	var dq []receivedPartialResultSet
	for i := q.first; len(dq) < q.n; i = (i + 1) % cap(q.q) {
		dq = append(dq, q.q[i])
	}
	return dq
}

// resumableStreamDecoderState encodes resumableStreamDecoder's status. See also
// the comments for resumableStreamDecoder.Next.
type resumableStreamDecoderState int

const (
	unConnected         resumableStreamDecoderState = iota // 0
	queueingRetryable                                      // 1
	queueingUnretryable                                    // 2
	aborted                                                // 3
	finished                                               // 4
)

// resumableStreamDecoder provides a resumable interface for receiving
// sppb.PartialResultSet(s) from a given query wrapped by
// resumableStreamDecoder.rpc().
type resumableStreamDecoder struct {
	// state is the current status of resumableStreamDecoder, see also
	// the comments for resumableStreamDecoder.Next.
	state resumableStreamDecoderState

	// stateWitness when non-nil is called to observe state change,
	// used for testing.
	stateWitness func(resumableStreamDecoderState)

	// ctx is the caller's context, used for cancel/timeout Next().
	ctx context.Context

	// cancel is the function to cancel the context
	cancel func()

	// rpc is a factory of streamingReceiver, which might resume
	// a previous stream from the point encoded in restartToken.
	// rpc is always a wrapper of a Cloud Spanner query which is
	// resumable.
	rpc func(ctx context.Context, restartToken []byte, opts ...gax.CallOption) (streamingReceiver, error)

	// logger is the logger to use.
	logger *log.Logger

	// stream is the current RPC streaming receiver.
	stream streamingReceiver

	// q buffers received yet undecoded partial results.
	q partialResultQueue

	// bytesBetweenResumeTokens is the proxy of the byte size of
	// PartialResultSets being queued between two resume tokens. Once
	// bytesBetweenResumeTokens is greater than maxBytesBetweenResumeTokens,
	// resumableStreamDecoder goes into queueingUnretryable state.
	bytesBetweenResumeTokens int32

	// maxBytesBetweenResumeTokens is the max number of bytes that can be
	// buffered between two resume tokens. It is always copied from the global
	// maxBytesBetweenResumeTokens atomically.
	maxBytesBetweenResumeTokens int32

	// np is the next sppb.PartialResultSet ready to be returned
	// to caller of resumableStreamDecoder.Get().
	np receivedPartialResultSet

	// resumeToken stores the resume token that resumableStreamDecoder has
	// last revealed to caller.
	resumeToken []byte

	// err is the last error resumableStreamDecoder has encountered so far.
	err error

	// backoff is used for the retry settings
	backoff gax.Backoff

	reqIDProvider requestIDHeaderProvider

	retryResourceExhausted                  bool
	allowRetryResourceExhaustedWithoutDelay bool

	// reqIDInjector is generated once per stream, unless the stream
	// gets broken and in that case a fresh one is generated.
	reqIDInjector *requestIDWrap
	// retryAttempt is is incremented whenever a retry happens, and it is
	// reset whenever a new reqIDInjector is created afresh.
	retryAttempt uint32

	// vt decodes the PartialResultSets with vtprotobuf. It is only set with
	// the spanner_vtproto build tag.
	vt *vtStream

	// streamOperationMetrics records the built-in metrics operation of the
	// result stream.
	streamOperationMetrics
}

// newResumableStreamDecoder creates a new resumeableStreamDecoder instance.
// Parameter rpc should be a function that creates a new stream beginning at the
// restartToken if non-nil.
func newResumableStreamDecoder(ctx context.Context, cancel func(), logger *log.Logger, rpc func(ct context.Context, restartToken []byte, opts ...gax.CallOption) (streamingReceiver, error), reqIDProvider requestIDHeaderProvider, retryResourceExhausted bool, allowRetryResourceExhaustedWithoutDelay bool) *resumableStreamDecoder {
	return &resumableStreamDecoder{
		ctx:                                     ctx,
		cancel:                                  cancel,
		logger:                                  logger,
		rpc:                                     rpc,
		maxBytesBetweenResumeTokens:             atomic.LoadInt32(&maxBytesBetweenResumeTokens),
		backoff:                                 DefaultRetryBackoff,
		reqIDProvider:                           reqIDProvider,
		retryResourceExhausted:                  retryResourceExhausted,
		allowRetryResourceExhaustedWithoutDelay: allowRetryResourceExhaustedWithoutDelay,
	}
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
		d.retryAttempt = 0
	}
	return d.reqIDInjector, nil
}

// changeState fulfills state transition for resumableStateDecoder.
func (d *resumableStreamDecoder) changeState(target resumableStreamDecoderState) {
	if d.state == queueingRetryable && d.state != target {
		// Reset bytesBetweenResumeTokens because it is only meaningful/changed
		// under queueingRetryable state.
		d.bytesBetweenResumeTokens = 0
	}
	d.state = target
	if d.stateWitness != nil {
		d.stateWitness(target)
	}
}

// isNewResumeToken returns if the observed resume token is different from
// the one returned from server last time.
func (d *resumableStreamDecoder) isNewResumeToken(rt []byte) bool {
	if rt == nil {
		return false
	}
	if bytes.Equal(rt, d.resumeToken) {
		return false
	}
	return true
}

// Next advances to the next available partial result set.  If error or no
// more, returns false, call Err to determine if an error was encountered.
// The following diagram illustrates the state machine of resumableStreamDecoder
// that Next() implements. Note that state transition can be only triggered by
// RPC activities.
/*
        rpc() fails retryable
      +---------+
      |         |    rpc() fails unretryable/ctx timeouts or cancelled
      |         |   +------------------------------------------------+
      |         |   |                                                |
      |         v   |                                                v
      |     +---+---+---+                       +--------+    +------+--+
      +-----+unConnected|                       |finished|    | aborted |<----+
            |           |                       ++-----+-+    +------+--+     |
            +---+----+--+                        ^     ^             ^        |
                |    ^                           |     |             |        |
                |    |                           |     |     recv() fails     |
                |    |                           |     |             |        |
                |    |recv() fails retryable     |     |             |        |
                |    |with valid ctx             |     |             |        |
                |    |                           |     |             |        |
      rpc() succeeds |   +-----------------------+     |             |        |
                |    |   |         recv EOF         recv EOF         |        |
                |    |   |                             |             |        |
                v    |   |     Queue size exceeds      |             |        |
            +---+----+---+----+threshold       +-------+-----------+ |        |
+---------->+                 +--------------->+                   +-+        |
|           |queueingRetryable|                |queueingUnretryable|          |
|           |                 +<---------------+                   |          |
|           +---+----------+--+ pop() returns  +--+----+-----------+          |
|               |          |    resume token      |    ^                      |
|               |          |                      |    |                      |
|               |          |                      |    |                      |
+---------------+          |                      |    |                      |
   recv() succeeds         |                      +----+                      |
                           |                      recv() succeeds             |
                           |                                                  |
                           |                                                  |
                           |                                                  |
                           |                                                  |
                           |                                                  |
                           +--------------------------------------------------+
                                               recv() fails unretryable

*/
var (
	// maxBytesBetweenResumeTokens is the maximum amount of bytes that
	// resumableStreamDecoder in queueingRetryable state can use to queue
	// PartialResultSets before getting into queueingUnretryable state.
	maxBytesBetweenResumeTokens = int32(128 * 1024 * 1024)
)

// drainStreamTimeout bounds how long the background goroutine spawned after
// PartialResultSet.Last=true waits for trailing EOF before canceling the stream
// context. HTTP/2 trailers follow Last=true in the same flight, so 5s is well
// above normal RTT while bounding goroutine and HTTP/2 stream leaks if a server
// never closes the stream.
const drainStreamTimeout = 5 * time.Second

func (d *resumableStreamDecoder) next() bool {
	retryCodes := []codes.Code{codes.Unavailable, codes.Internal}
	if d.retryResourceExhausted {
		retryCodes = append(retryCodes, codes.ResourceExhausted)
	}
	retryer := onCodesWithResourceExhaustedRetryOption(d.backoff, d.allowRetryResourceExhaustedWithoutDelay, retryCodes...)

	// Setup and track x-goog-request-id in the manual retries for ExecuteStreamingSql.
	riw, err := d.reqIDInjectorOrNew()
	if err != nil {
		d.err = err
		d.changeState(aborted)
		return false
	}

	for {
		switch d.state {
		case unConnected:
			d.retryAttempt++
			d.startAttempt(d.ctx)
			// If no gRPC stream is available, try to initiate one.
			d.stream, d.err = d.rpc(contextWithBuiltinMetricsTracer(d.ctx, d.mt), d.resumeToken, riw.withNextRetryAttempt(d.retryAttempt))
			if d.err == nil {
				d.changeState(queueingRetryable)
				continue
			}
			if d.mt != nil {
				d.endAttempt(status.Code(d.err))
			}

			delay, shouldRetry := retryer.Retry(d.err)
			if !shouldRetry {
				d.changeState(aborted)
				continue
			}
			trace.TracePrintf(d.ctx, nil, "Backing off stream read for %s", delay)
			if err := gax.Sleep(d.ctx, delay); err == nil {
				// Be explicit about state transition, although the
				// state doesn't actually change. State transition
				// will be triggered only by RPC activity, regardless of
				// whether there is an actual state change or not.
				d.changeState(unConnected)
			} else {
				d.err = err
				d.changeState(aborted)
			}
			continue

		case queueingRetryable:
			fallthrough
		case queueingUnretryable:
			// Receiving queue is not empty.
			last, err := d.q.peekLast()
			if err != nil {
				// Only the case that receiving queue is empty could cause
				// peekLast to return error and in such case, we should try to
				// receive from stream.
				d.tryRecv(retryer)
				continue
			}
			if d.isNewResumeToken(last.GetResumeToken()) {
				// Got new resume token, return buffered sppb.PartialResultSets
				// to caller.
				d.np = d.q.pop()
				if d.q.empty() {
					d.bytesBetweenResumeTokens = 0
					// The new resume token was just popped out from queue,
					// record it.
					d.resumeToken = d.np.GetResumeToken()
					d.changeState(queueingRetryable)
				}
				return true
			}
			if d.bytesBetweenResumeTokens >= d.maxBytesBetweenResumeTokens && d.state == queueingRetryable {
				d.changeState(queueingUnretryable)
				continue
			}
			if d.state == queueingUnretryable {
				// When there is no resume token observed, only yield
				// sppb.PartialResultSets to caller under queueingUnretryable
				// state.
				d.np = d.q.pop()
				return true
			}
			// Needs to receive more from gRPC stream till a new resume token
			// is observed.
			d.tryRecv(retryer)
			continue
		case aborted:
			// Discard all pending items because none of them should be yield
			// to caller.
			d.q.clear()
			return false
		case finished:
			// If query has finished, check if there are still buffered messages.
			d.reqIDInjector = nil
			if d.q.empty() {
				// No buffered PartialResultSet.
				return false
			}
			// Although query has finished, there are still buffered
			// PartialResultSets.
			d.np = d.q.pop()
			return true

		default:
			logf(d.logger, "Unexpected resumableStreamDecoder.state: %v", d.state)
			return false
		}
	}
}

// tryRecv attempts to receive a PartialResultSet from gRPC stream.
func (d *resumableStreamDecoder) tryRecv(retryer gax.Retryer) {
	var res receivedPartialResultSet
	res, d.err = recvPartialResultSet(d.vt, d.stream)
	if d.err == nil {
		d.q.push(res)
		if res.GetLast() {
			if span := otrace.SpanFromContext(d.stream.Context()); span != nil && span.IsRecording() {
				span.SetStatus(otcodes.Ok, "Stream finished successfully")
				span.End()
			}
			if d.cancel != nil {
				// Remove the cancel function to prevent iter.Stop from also calling it.
				cancel := d.cancel
				d.cancel = nil
				vt, stream := d.vt, d.stream
				go func() {
					// A server may keep the stream open after Last=true, and the parent
					// ctx may never end, so bound how long the drain waits for trailers.
					timer := time.AfterFunc(drainStreamTimeout, cancel)
					drainStream(vt, stream)
					timer.Stop()
					cancel()
				}()
			}
			d.endAttempt(codes.OK)
			d.changeState(finished)
			return
		}
		if d.state == queueingRetryable && !d.isNewResumeToken(res.GetResumeToken()) {
			d.bytesBetweenResumeTokens += int32(partialResultSetSize(res))
		}
		d.changeState(d.state)
		return
	}

	if d.err == io.EOF {
		d.err = nil
		// Cancel the context after receiving trailers
		if d.cancel != nil {
			d.cancel()
		}
		d.endAttempt(codes.OK)
		d.changeState(finished)
		return
	}

	if d.mt != nil {
		d.endAttempt(status.Code(d.err))
	}
	delay, shouldRetry := retryer.Retry(d.err)
	if !shouldRetry || d.state != queueingRetryable {
		d.changeState(aborted)
		return
	}
	if err := gax.Sleep(d.ctx, delay); err != nil {
		d.err = err
		d.changeState(aborted)
		return
	}
	// Clear error and retry the stream.
	d.err = nil
	// Discard all queue items (none have resume tokens).
	d.q.clear()
	d.stream = nil
	d.changeState(unConnected)
	return
}

// get returns the most recent PartialResultSet generated by a call to next.
func (d *resumableStreamDecoder) get() receivedPartialResultSet {
	return d.np
}

// lastErr returns the last non-EOF error encountered.
func (d *resumableStreamDecoder) lastErr() error {
	return d.err
}

// partialResultSetDecoder assembles PartialResultSet(s) into Cloud Spanner
// Rows.
type partialResultSetDecoder struct {
	row     Row
	tx      *sppb.Transaction
	chunked bool // if true, next value should be merged with last values
	// entry.
	ts time.Time // read timestamp
}

// yield checks we have a complete row, and if so returns it.  A row is not
// complete if it doesn't have enough columns, or if this is a chunked response
// and there are no further values to process.
func (p *partialResultSetDecoder) yield(chunked, last bool) *Row {
	if len(p.row.vals) == len(p.row.fields) && (!chunked || !last) {
		// When partialResultSetDecoder gets enough number of Column values.
		// There are two cases that a new Row should be yield:
		//
		//   1. The incoming PartialResultSet is not chunked;
		//   2. The incoming PartialResultSet is chunked, but the
		//      proto3.Value being merged is not the last one in
		//      the PartialResultSet.
		//
		// Use a fresh Row to simplify clients that want to use yielded results
		// after the next row is retrieved. Note that fields is never changed
		// so it doesn't need to be copied.
		fresh := Row{
			fields: p.row.fields,
			vals:   make([]*proto3.Value, len(p.row.vals)),
		}
		copy(fresh.vals, p.row.vals)
		p.row.vals = p.row.vals[:0] // empty and reuse slice
		return &fresh
	}
	return nil
}

// yieldTx returns transaction information via caller supplied callback.
func errChunkedEmptyRow() error {
	return spannerErrorf(codes.FailedPrecondition, "got invalid chunked PartialResultSet with empty Row")
}

func errMissingRowType() error {
	return spannerErrorf(codes.Internal, "missing row_type in PartialResultSet metadata")
}

// add tries to merge a new PartialResultSet into buffered Row. It returns any
// rows that have been completed as a result.
func (p *partialResultSetDecoder) add(r *sppb.PartialResultSet) ([]*Row, *sppb.ResultSetMetadata, error) {
	var rows []*Row
	p.observeMetadata(r.Metadata)
	if len(r.Values) == 0 {
		return nil, r.Metadata, nil
	}
	if len(p.row.fields) == 0 {
		return nil, r.Metadata, errMissingRowType()
	}
	if p.chunked {
		p.chunked = false
		// Try to merge first value in r.Values into uncompleted row.
		last := len(p.row.vals) - 1
		if last < 0 { // confidence check
			return nil, nil, errChunkedEmptyRow()
		}
		var err error
		// If p is chunked, then we should always try to merge p.last with
		// r.first.
		if p.row.vals[last], err = p.merge(p.row.vals[last], r.Values[0]); err != nil {
			return nil, r.Metadata, err
		}
		r.Values = r.Values[1:]
		// Merge is done, try to yield a complete Row.
		if row := p.yield(r.ChunkedValue, len(r.Values) == 0); row != nil {
			rows = append(rows, row)
		}
	}
	for i, v := range r.Values {
		// The rest values in r can be appened into p directly.
		p.row.vals = append(p.row.vals, v)
		// Again, check to see if a complete Row can be yielded because of the
		// newly added value.
		if row := p.yield(r.ChunkedValue, i == len(r.Values)-1); row != nil {
			rows = append(rows, row)
		}
	}
	if r.ChunkedValue {
		// After dealing with all values in r, if r is chunked then p must be
		// also chunked.
		p.chunked = true
	}
	return rows, r.Metadata, nil
}

// observeMetadata records the row type and the transaction of the metadata of
// a PartialResultSet.
func (p *partialResultSetDecoder) observeMetadata(metadata *sppb.ResultSetMetadata) {
	if metadata == nil {
		return
	}
	// Metadata should only be returned in the first result.
	if p.row.fields == nil && metadata.RowType != nil {
		p.row.fields = metadata.RowType.Fields
	}
	if p.tx == nil && metadata.Transaction != nil {
		p.tx = metadata.Transaction
		if p.tx.ReadTimestamp != nil {
			p.ts = time.Unix(p.tx.ReadTimestamp.Seconds, int64(p.tx.ReadTimestamp.Nanos))
		}
	}
}

const maxChunkedListMergeDepth = 64

// sameMergeableKind reports whether a and b are both non-nil protobuf Values of
// the same mergeable kind (StringValue or ListValue).
func sameMergeableKind(a, b *proto3.Value) bool {
	if a == nil || b == nil {
		return false
	}
	switch ka := a.Kind.(type) {
	case *proto3.Value_StringValue:
		kb, ok := b.Kind.(*proto3.Value_StringValue)
		return ka != nil && ok && kb != nil
	case *proto3.Value_ListValue:
		kb, ok := b.Kind.(*proto3.Value_ListValue)
		return ka != nil && ok && kb != nil
	default:
		return false
	}
}

// errIncompatibleMergeTypes returns error for incompatible protobuf types that
// cannot be merged by partialResultSetDecoder.
func errIncompatibleMergeTypes(a, b *proto3.Value) error {
	return spannerErrorf(codes.FailedPrecondition, "incompatible type in chunked PartialResultSet. expected (%T), got (%T)", a.Kind, b.Kind)
}

// errUnsupportedMergeType returns error for protobuf type that cannot be merged
// to other protobufs.
func errUnsupportedMergeType(a *proto3.Value) error {
	return spannerErrorf(codes.FailedPrecondition, "unsupported type merge (%T)", a.Kind)
}

// merge tries to combine two protobuf Values if possible.
func (p *partialResultSetDecoder) merge(a, b *proto3.Value) (*proto3.Value, error) {
	return p.mergeDepth(a, b, 0)
}

func (p *partialResultSetDecoder) mergeDepth(a, b *proto3.Value, depth int) (*proto3.Value, error) {
	if a == nil || b == nil {
		return nil, spannerErrorf(codes.FailedPrecondition, "nil value in chunked PartialResultSet")
	}
	switch t := a.Kind.(type) {
	case *proto3.Value_StringValue:
		if t == nil {
			return nil, errUnsupportedMergeType(a)
		}
		s, ok := b.Kind.(*proto3.Value_StringValue)
		if !ok || s == nil {
			return nil, errIncompatibleMergeTypes(a, b)
		}
		return &proto3.Value{
			Kind: &proto3.Value_StringValue{StringValue: t.StringValue + s.StringValue},
		}, nil
	case *proto3.Value_ListValue:
		if t == nil {
			return nil, errUnsupportedMergeType(a)
		}
		l, ok := b.Kind.(*proto3.Value_ListValue)
		if !ok || l == nil {
			return nil, errIncompatibleMergeTypes(a, b)
		}
		if depth >= maxChunkedListMergeDepth {
			return nil, spannerErrorf(codes.FailedPrecondition, "chunked list nesting depth exceeds limit %d", maxChunkedListMergeDepth)
		}
		if l.ListValue == nil || len(l.ListValue.Values) <= 0 {
			// b is an empty list, just return a.
			return a, nil
		}
		if t.ListValue == nil || len(t.ListValue.Values) <= 0 {
			// a is an empty list, just return b.
			return b, nil
		}
		bVals := l.ListValue.Values
		la := len(t.ListValue.Values) - 1
		if t.ListValue.Values[la] == nil || bVals[0] == nil {
			return nil, spannerErrorf(codes.FailedPrecondition, "nil value in chunked PartialResultSet")
		}
		if sameMergeableKind(t.ListValue.Values[la], bVals[0]) {
			// When the last item in a and the first item in b are the same
			// mergeable kind (String, List, or Struct encoded as List), merge
			// them before concatenating the remaining elements.
			merged, err := p.mergeDepth(t.ListValue.Values[la], bVals[0], depth+1)
			if err != nil {
				return nil, err
			}
			t.ListValue.Values[la] = merged
			bVals = bVals[1:]
		}
		return &proto3.Value{
			Kind: &proto3.Value_ListValue{
				ListValue: &proto3.ListValue{
					Values: append(t.ListValue.Values, bVals...),
				},
			},
		}, nil
	default:
		return nil, errUnsupportedMergeType(a)
	}
}

// Done returns if partialResultSetDecoder has already done with all buffered
// values.
func (p *partialResultSetDecoder) done() bool {
	// There is no explicit end of stream marker, but ending part way through a
	// row is obviously bad, or ending with the last column still awaiting
	// completion.
	return len(p.row.vals) == 0 && !p.chunked
}
