// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package stream

import (
	"bytes"
	"context"
	"io"
	"log"
	"time"

	"cloud.google.com/go/internal/trace"
	sppb "cloud.google.com/go/spanner/apiv1/spannerpb"
	"github.com/googleapis/gax-go/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"
)

// DefaultMaxBytesBetweenResumeTokens is the default byte limit buffered between
// resume tokens before switching from QueueingRetryable to QueueingUnretryable.
const DefaultMaxBytesBetweenResumeTokens = int32(128 * 1024 * 1024)

// DrainStreamTimeout bounds how long a background goroutine spawned after
// PartialResultSet.Last=true waits for trailing EOF before canceling the stream
// context.
const DrainStreamTimeout = 5 * time.Second

// Receiver is the interface for receiving PartialResultSets from a client-side
// gRPC stream.
type Receiver interface {
	Recv() (*sppb.PartialResultSet, error)
	Context() context.Context
}

// RPCFunc opens a streaming RPC starting at resumeToken (when non-empty).
type RPCFunc = func(ctx context.Context, resumeToken []byte, opts ...gax.CallOption) (Receiver, error)

// State encodes ResumableDecoder's state machine status.
type State int

const (
	// UnConnected means no active gRPC stream is open yet (initial or retrying).
	UnConnected State = iota
	// QueueingRetryable buffers messages until a new resume token arrives so
	// transient errors can discard buffered items and resume cleanly.
	QueueingRetryable
	// QueueingUnretryable yields uncheckpointed messages after buffer limits
	// are exceeded; errors in this state cannot be retried.
	QueueingUnretryable
	// Aborted means the stream terminated with a non-retryable error.
	Aborted
	// Finished means the stream completed via Last=true or io.EOF; remaining
	// buffered items are drained before Next returns false.
	Finished
)

// Hooks configures caller-specific callbacks and optional limits for
// ResumableDecoder. All fields are optional; zero values use defaults or
// disable the corresponding hook.
type Hooks struct {
	// Logger receives unexpected state warnings when non-nil.
	Logger *log.Logger
	// Backoff overrides DefaultRetryBackoff when non-zero.
	Backoff gax.Backoff
	// MaxBytesBetweenResumeTokens overrides DefaultMaxBytesBetweenResumeTokens
	// when > 0.
	MaxBytesBetweenResumeTokens int32
	// MaxUncheckpointedChunks optionally bounds how many chunks without a new
	// resume token remain retryable; exceeding this limit switches to
	// QueueingUnretryable and flushes buffered chunks. When <= 0, only
	// MaxBytesBetweenResumeTokens applies.
	MaxUncheckpointedChunks int
	// RetrySleep overrides gax.Sleep while backing off between RPC attempts.
	RetrySleep func(context.Context, time.Duration) error
	// RetryBudget optionally bounds consecutive retry elapsed time (measured
	// from the first error since the last new resume token) and prevents
	// backoff sleeps from exceeding the remaining budget. When <= 0, disabled.
	RetryBudget time.Duration
	// RetryResourceExhausted enables retrying codes.ResourceExhausted errors.
	RetryResourceExhausted bool
	// AllowRetryResourceExhaustedWithoutDelay retries ResourceExhausted
	// immediately without requiring server RetryInfo.
	AllowRetryResourceExhaustedWithoutDelay bool

	// OnAttemptStart runs before each RPC attempt. It returns the attempt
	// context and optional per-attempt CallOptions (e.g. request-ID header).
	// Returning an error aborts the decoder before opening a stream.
	OnAttemptStart func(ctx context.Context, attempt uint32, resumeToken []byte) (context.Context, []gax.CallOption, error)
	// OnAttemptEnd runs when an attempt completes (on open error, Recv error,
	// io.EOF, or Last=true). stream is nil when opening the stream failed.
	OnAttemptEnd func(stream Receiver, err error)
	// OnLast runs when a PartialResultSet with Last=true is received, after
	// OnAttemptEnd and before transitioning to Finished.
	OnLast func(stream Receiver)
	// OnEOF runs when Recv returns io.EOF, after OnAttemptEnd and before
	// transitioning to Finished.
	OnEOF func(stream Receiver)
	// OnAbort runs once right before the buffered queue is cleared on a
	// terminal error. items contains the buffered uncheckpointed results.
	OnAbort func(items []ReceivedPartialResultSet, err error)

	// Recv, Size, and Release optionally override standard *sppb.PartialResultSet
	// handling (used by spanner_vtproto builds).
	Recv    func(stream Receiver) (ReceivedPartialResultSet, error)
	Size    func(ReceivedPartialResultSet) int
	Release func(ReceivedPartialResultSet)

	// StateWitness optionally observes every state transition (used in tests).
	StateWitness func(State)
}

// ResumableDecoder provides a resumable stream over PartialResultSet responses
// returned by an RPCFunc.
type ResumableDecoder struct {
	ctx   context.Context
	rpc   RPCFunc
	hooks Hooks

	state                    State
	stream                   Receiver
	q                        PartialResultQueue
	bytesBetweenResumeTokens int32
	uncheckpointedChunks     int
	np                       ReceivedPartialResultSet
	resumeToken              []byte
	err                      error
	retryAttempt             uint32
	retryBudgetStart         time.Time
	abortedNotified          bool

	// Injectable clock for deterministic unit tests.
	now func() time.Time
}

// NewResumableDecoder creates a ResumableDecoder with the given context, RPC
// factory, and optional Hooks.
func NewResumableDecoder(ctx context.Context, rpc RPCFunc, hooks Hooks) *ResumableDecoder {
	if hooks.Backoff == (gax.Backoff{}) {
		hooks.Backoff = DefaultRetryBackoff
	}
	if hooks.MaxBytesBetweenResumeTokens <= 0 {
		hooks.MaxBytesBetweenResumeTokens = DefaultMaxBytesBetweenResumeTokens
	}
	if hooks.RetrySleep == nil {
		hooks.RetrySleep = gax.Sleep
	}
	return &ResumableDecoder{
		ctx:   ctx,
		rpc:   rpc,
		hooks: hooks,
		now:   time.Now,
	}
}

// Stream returns the active stream Receiver, if any.
func (d *ResumableDecoder) Stream() Receiver { return d.stream }

// Queue returns a pointer to the decoder's internal buffer queue.
// Callers must not mutate the queue outside stream shutdown or white-box tests,
// as direct mutations desynchronize byte and chunk accounting.
func (d *ResumableDecoder) Queue() *PartialResultQueue { return &d.q }

// BytesBetweenResumeTokens returns the currently buffered byte count in
// QueueingRetryable state.
func (d *ResumableDecoder) BytesBetweenResumeTokens() int32 {
	return d.bytesBetweenResumeTokens
}

// ResumeToken returns the last resume token revealed to the caller.
func (d *ResumableDecoder) ResumeToken() []byte { return d.resumeToken }

// Get returns the most recent PartialResultSet produced by Next.
func (d *ResumableDecoder) Get() ReceivedPartialResultSet { return d.np }

// ClearCurrent drops the reference to the last returned PartialResultSet.
func (d *ResumableDecoder) ClearCurrent() { d.np = nil }

// LastErr returns the last non-EOF error encountered.
func (d *ResumableDecoder) LastErr() error { return d.err }

// SetBackoff overrides the retry backoff used by subsequent Next calls.
func (d *ResumableDecoder) SetBackoff(bo gax.Backoff) { d.hooks.Backoff = bo }

// SetStateWitness sets the state transition observer (used in tests).
func (d *ResumableDecoder) SetStateWitness(fn func(State)) { d.hooks.StateWitness = fn }

func (d *ResumableDecoder) isNewResumeToken(rt []byte) bool {
	if len(rt) == 0 {
		return false
	}
	return !bytes.Equal(rt, d.resumeToken)
}

func (d *ResumableDecoder) changeState(target State) {
	if d.state == QueueingRetryable && d.state != target {
		// Reset buffering counters because they are only tracked while queueing
		// retryably.
		d.bytesBetweenResumeTokens = 0
		d.uncheckpointedChunks = 0
	}
	d.state = target
	if d.hooks.StateWitness != nil {
		d.hooks.StateWitness(target)
	}
}

func (d *ResumableDecoder) recv(stream Receiver) (ReceivedPartialResultSet, error) {
	if d.hooks.Recv != nil {
		return d.hooks.Recv(stream)
	}
	prs, err := stream.Recv()
	if err != nil {
		return nil, err
	}
	return prs, nil
}

func (d *ResumableDecoder) sizeOf(r ReceivedPartialResultSet) int {
	if d.hooks.Size != nil {
		return d.hooks.Size(r)
	}
	return proto.Size(r.(*sppb.PartialResultSet))
}

func (d *ResumableDecoder) allowRetryWithinBudget(delay time.Duration) bool {
	if d.hooks.RetryBudget <= 0 {
		return true
	}
	now := d.now()
	if d.retryBudgetStart.IsZero() {
		d.retryBudgetStart = now
	}
	remaining := d.hooks.RetryBudget - now.Sub(d.retryBudgetStart)
	return remaining > 0 && delay < remaining
}

func (d *ResumableDecoder) ensureRetryer(retryer *gax.Retryer) gax.Retryer {
	if *retryer == nil {
		retryCodes := []codes.Code{codes.Unavailable, codes.Internal}
		if d.hooks.RetryResourceExhausted {
			retryCodes = append(retryCodes, codes.ResourceExhausted)
		}
		*retryer = OnCodesWithResourceExhaustedRetryOption(
			d.hooks.Backoff,
			d.hooks.AllowRetryResourceExhaustedWithoutDelay,
			retryCodes...,
		)
	}
	return *retryer
}

func (d *ResumableDecoder) backoffAndRetry(retryer *gax.Retryer, allowRetry bool) bool {
	if !allowRetry {
		d.changeState(Aborted)
		return false
	}
	delay, shouldRetry := d.ensureRetryer(retryer).Retry(d.err)
	if !shouldRetry || !d.allowRetryWithinBudget(delay) {
		d.changeState(Aborted)
		return false
	}
	trace.TracePrintf(d.ctx, nil, "Backing off stream read for %s", delay)
	if err := d.hooks.RetrySleep(d.ctx, delay); err != nil {
		d.err = err
		d.changeState(Aborted)
		return false
	}
	return true
}

// Next advances to the next available PartialResultSet. It returns false when
// the stream finishes or aborts; call LastErr to inspect any terminal error.
func (d *ResumableDecoder) Next() bool {
	var retryer gax.Retryer

	for {
		switch d.state {
		case UnConnected:
			d.retryAttempt++
			rpcCtx := d.ctx
			var callOpts []gax.CallOption
			if d.hooks.OnAttemptStart != nil {
				var err error
				rpcCtx, callOpts, err = d.hooks.OnAttemptStart(d.ctx, d.retryAttempt, d.resumeToken)
				if err != nil {
					d.err = err
					d.changeState(Aborted)
					continue
				}
			}

			d.stream, d.err = d.rpc(rpcCtx, d.resumeToken, callOpts...)
			if d.err == nil {
				d.changeState(QueueingRetryable)
				continue
			}
			if d.hooks.OnAttemptEnd != nil {
				d.hooks.OnAttemptEnd(nil, d.err)
			}
			if d.backoffAndRetry(&retryer, true) {
				d.changeState(UnConnected)
			}
			continue

		case QueueingRetryable, QueueingUnretryable:
			last, ok := d.q.PeekLast()
			if !ok {
				d.tryRecv(&retryer)
				continue
			}
			if d.isNewResumeToken(last.GetResumeToken()) {
				d.np = d.q.Pop()
				if d.q.Empty() {
					d.bytesBetweenResumeTokens = 0
					d.uncheckpointedChunks = 0
					d.resumeToken = d.np.GetResumeToken()
					d.changeState(QueueingRetryable)
				}
				return true
			}
			if d.state == QueueingRetryable &&
				(d.bytesBetweenResumeTokens >= d.hooks.MaxBytesBetweenResumeTokens ||
					(d.hooks.MaxUncheckpointedChunks > 0 && d.uncheckpointedChunks > d.hooks.MaxUncheckpointedChunks)) {
				d.changeState(QueueingUnretryable)
				continue
			}
			if d.state == QueueingUnretryable {
				d.np = d.q.Pop()
				return true
			}
			d.tryRecv(&retryer)
			continue

		case Aborted:
			if !d.abortedNotified {
				d.abortedNotified = true
				if d.hooks.OnAbort != nil {
					d.hooks.OnAbort(d.q.Dump(), d.err)
				}
			}
			d.q.Clear(d.hooks.Release)
			return false

		case Finished:
			if d.q.Empty() {
				return false
			}
			d.np = d.q.Pop()
			return true

		default:
			if d.hooks.Logger != nil {
				d.hooks.Logger.Printf("Unexpected ResumableDecoder.state: %v", d.state)
			}
			return false
		}
	}
}

func (d *ResumableDecoder) tryRecv(retryer *gax.Retryer) {
	var res ReceivedPartialResultSet
	res, d.err = d.recv(d.stream)
	if d.err == nil {
		d.q.Push(res)
		if res.GetLast() {
			if d.hooks.OnAttemptEnd != nil {
				d.hooks.OnAttemptEnd(d.stream, nil)
			}
			if d.hooks.OnLast != nil {
				d.hooks.OnLast(d.stream)
			}
			d.changeState(Finished)
			return
		}
		if d.isNewResumeToken(res.GetResumeToken()) {
			d.uncheckpointedChunks = 0
			d.retryBudgetStart = time.Time{}
		} else if d.state == QueueingRetryable {
			d.bytesBetweenResumeTokens += int32(d.sizeOf(res))
			d.uncheckpointedChunks++
		}
		d.changeState(d.state)
		return
	}

	if d.err == io.EOF {
		d.err = nil
		if d.hooks.OnAttemptEnd != nil {
			d.hooks.OnAttemptEnd(d.stream, nil)
		}
		if d.hooks.OnEOF != nil {
			d.hooks.OnEOF(d.stream)
		}
		d.changeState(Finished)
		return
	}

	if d.hooks.OnAttemptEnd != nil {
		d.hooks.OnAttemptEnd(d.stream, d.err)
	}
	if !d.backoffAndRetry(retryer, d.state == QueueingRetryable) {
		return
	}
	// Clear error and buffered uncheckpointed items after backoff completes so
	// OnAbort still observes the current attempt's buffer if sleep is canceled.
	d.err = nil
	d.q.Clear(d.hooks.Release)
	d.stream = nil
	d.changeState(UnConnected)
}
