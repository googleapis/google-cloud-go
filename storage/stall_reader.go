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

package storage

import (
	"context"
	"io"
	"math"
	"sync"
	"time"
)

const (
	defaultStallBlockSize int64 = 2 << 20 // 2 MiB.

	// defaultStallTimeoutMultiplier sets the per-block abort threshold to
	// 3 * p99Target, keeping (p99Target, 3*p99Target] as an early-warning band
	// that adapts dynamicDelay without aborting slow or bursty healthy reads.
	defaultStallTimeoutMultiplier = 3

	// maxDrainEOFZeroReads caps consecutive (0, nil) reads in drainEOF.
	maxDrainEOFZeroReads = 16
)

// cancelOnCloseReadCloser closes the wrapped body strictly before canceling its
// per-attempt context so net/http can return cleanly drained connections to the
// idle pool. cancel must be non-nil.
type cancelOnCloseReadCloser struct {
	io.ReadCloser
	cancel context.CancelCauseFunc
}

func (c *cancelOnCloseReadCloser) Close() error {
	err := c.ReadCloser.Close()
	c.cancel(nil)
	return err
}

// stallReader tracks active read time (excluding caller idle time between Read
// calls) per blockSize block against min(maxAbort, 3*p99Target) snapshotted
// once per block from delay; maxAbort <= 0 leaves the timeout uncapped
// (saturated at math.MaxInt64). It lazily arms and reuses one time.AfterFunc
// guarded by mu so healthy Read calls avoid Timer.Stop and Timer.Reset churn on
// the Go timer heap. On stall, it cancels the per-attempt request context with
// errReadStallTimeout instead of concurrently calling body.Close. Consistent
// with io.Reader, Read and drainEOF must not be called concurrently. ctx, body,
// cancel, and delay must be non-nil.
type stallReader struct {
	// ctx must be the parent caller context, not the per-attempt context
	// canceled by cancel (otherwise stalls classify as context.Canceled);
	// matches Reader.ctx because io.Reader.Read cannot take a context.
	ctx       context.Context
	body      io.ReadCloser
	cancel    context.CancelCauseFunc
	delay     *dynamicDelay
	maxAbort  time.Duration
	blockSize int64

	// Reader-goroutine-owned state.
	hasBlockTimeout  bool
	p99Target        time.Duration
	blockTimeout     time.Duration
	bytesInBlock     int64
	timeSpentInBlock time.Duration
	eof              bool
	stallReported    bool

	// mu guards activeDeadline, stalled, closed, and the lazy timer lifecycle.
	mu             sync.Mutex
	activeDeadline time.Time
	timer          *time.Timer
	timerFireAt    time.Time
	timerGen       uint64
	timerIsDrain   bool
	stalled        bool
	closed         bool

	closeOnce sync.Once
	closeErr  error
}

func newStallReader(ctx context.Context, body io.ReadCloser, cancel context.CancelCauseFunc, delay *dynamicDelay, maxAbort time.Duration) *stallReader {
	return &stallReader{
		ctx:       ctx,
		body:      body,
		cancel:    cancel,
		delay:     delay,
		maxAbort:  maxAbort,
		blockSize: defaultStallBlockSize,
	}
}

func (s *stallReader) abortTimeout(p99 time.Duration) time.Duration {
	abort := time.Duration(math.MaxInt64)
	if p99 <= math.MaxInt64/defaultStallTimeoutMultiplier {
		abort = p99 * defaultStallTimeoutMultiplier
	}
	if s.maxAbort > 0 && abort > s.maxAbort {
		return s.maxAbort
	}
	return abort
}

func (s *stallReader) armLocked(now, fireAt time.Time, isDrain bool) {
	if s.timer != nil && !s.timerFireAt.IsZero() && !s.timer.Stop() {
		// Prior callback is queued or waiting on mu; detaching and bumping
		// timerGen makes it a no-op.
		s.timer = nil
	}
	wait := max(fireAt.Sub(now), 0)
	s.timerIsDrain = isDrain
	s.timerFireAt = fireAt
	if s.timer == nil {
		s.timerGen++
		gen := s.timerGen
		s.timer = time.AfterFunc(wait, func() { s.onTimer(gen) })
		return
	}
	s.timer.Reset(wait)
}

func (s *stallReader) stopTimer() {
	s.mu.Lock()
	s.stopTimerLocked()
	s.mu.Unlock()
}

func (s *stallReader) stopTimerLocked() {
	wasArmed := !s.timerFireAt.IsZero()
	s.timerFireAt = time.Time{}
	s.timerIsDrain = false
	if s.timer != nil && wasArmed && !s.timer.Stop() {
		s.timerGen++
		s.timer = nil
	}
}

func (s *stallReader) closeTimer() {
	s.mu.Lock()
	s.closeTimerLocked()
	s.mu.Unlock()
}

func (s *stallReader) closeTimerLocked() {
	s.closed = true
	s.stopTimerLocked()
	if s.timer != nil {
		s.timerGen++
		s.timer = nil
	}
}

func (s *stallReader) onTimer(gen uint64) {
	s.mu.Lock()
	if s.closed || gen != s.timerGen || s.timerFireAt.IsZero() {
		s.mu.Unlock()
		return
	}
	if s.timerIsDrain {
		s.timerIsDrain = false
		s.timerFireAt = time.Time{}
		s.mu.Unlock()
		s.cancel(nil)
		return
	}
	dl := s.activeDeadline
	if dl.IsZero() {
		s.timerFireAt = time.Time{}
		s.mu.Unlock()
		return
	}
	now := time.Now()
	if now.Before(dl) {
		s.timerFireAt = dl
		s.timer.Reset(dl.Sub(now))
		s.mu.Unlock()
		return
	}
	s.timerFireAt = time.Time{}
	var cause error
	if s.ctx.Err() == nil {
		s.stalled = true
		cause = errReadStallTimeout
	}
	s.mu.Unlock()
	s.cancel(cause)
}

func (s *stallReader) reportStall() error {
	if ctxErr := s.ctx.Err(); ctxErr != nil {
		s.mu.Lock()
		s.stalled = false
		s.mu.Unlock()
		return ctxErr
	}
	s.stallReported = true
	s.cancel(errReadStallTimeout)
	s.delay.increase()
	return readStallTimeoutError{}
}

func (s *stallReader) resetBlock() {
	s.bytesInBlock = 0
	s.timeSpentInBlock = 0
	s.hasBlockTimeout = false
}

func (s *stallReader) recordBlockProgress(n int, d time.Duration) {
	s.timeSpentInBlock += d
	s.bytesInBlock += int64(n)
	if s.bytesInBlock >= s.blockSize {
		blockDur := s.timeSpentInBlock
		s.resetBlock()
		s.delay.update(blockDur)
	}
}

func (s *stallReader) maybeDecreaseShortBlock(extra time.Duration) {
	if !s.hasBlockTimeout || s.bytesInBlock <= 0 {
		return
	}
	if float64(s.timeSpentInBlock)+float64(extra) <= float64(s.p99Target)*float64(s.bytesInBlock)/float64(s.blockSize) {
		s.delay.decrease()
	}
}

func (s *stallReader) Read(p []byte) (int, error) {
	if s.eof {
		return 0, io.EOF
	}
	if s.stallReported {
		return 0, readStallTimeoutError{}
	}
	if len(p) == 0 {
		s.mu.Lock()
		closed := s.closed
		s.mu.Unlock()
		if closed {
			return 0, io.ErrClosedPipe
		}
		n, err := s.body.Read(p)
		if err == io.EOF {
			s.eof = true
			s.stopTimer()
		}
		return n, err
	}
	if err := s.ctx.Err(); err != nil {
		return 0, err
	}
	if !s.hasBlockTimeout {
		s.p99Target = s.delay.getValue()
		s.blockTimeout = s.abortTimeout(s.p99Target)
		s.hasBlockTimeout = true
	}
	if remBytes := s.blockSize - s.bytesInBlock; int64(len(p)) > remBytes {
		p = p[:remBytes]
	}

	start := time.Now()
	remTime := s.blockTimeout - s.timeSpentInBlock
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return 0, io.ErrClosedPipe
	}
	if remTime <= 0 {
		s.stalled = true
		s.stopTimerLocked()
		s.mu.Unlock()
		return 0, s.reportStall()
	}
	deadline := start.Add(remTime)
	s.activeDeadline = deadline
	if s.timerFireAt.IsZero() || s.timerFireAt.After(deadline) {
		s.armLocked(start, deadline, false)
	}
	s.mu.Unlock()

	n, err := s.body.Read(p)

	s.mu.Lock()
	s.activeDeadline = time.Time{}
	stalled, closed := s.stalled, s.closed
	s.mu.Unlock()

	readDuration := time.Since(start)
	if err != nil || stalled {
		return s.finishReadSlow(n, err, readDuration, stalled, closed)
	}
	s.recordBlockProgress(n, readDuration)
	return n, nil
}

func (s *stallReader) finishReadSlow(n int, err error, readDuration time.Duration, stalled, closed bool) (int, error) {
	// Match bare io.EOF only; wrapped io.EOF is a retryable transport error per ShouldRetry.
	if stalled {
		if err == io.EOF {
			s.mu.Lock()
			s.stalled = false
			s.stopTimerLocked()
			s.mu.Unlock()
			s.resetBlock()
			s.eof = true
			return n, io.EOF
		}
		return n, s.reportStall()
	}
	if closed {
		return n, err
	}
	if err == io.EOF {
		s.recordBlockProgress(n, readDuration)
		s.maybeDecreaseShortBlock(0)
		s.resetBlock()
		s.eof = true
		s.stopTimer()
		return n, io.EOF
	}
	s.stopTimer()
	if ctxErr := s.ctx.Err(); ctxErr != nil {
		return n, ctxErr
	}
	return n, err
}

// drainEOF must be called only after reading all expected bytes. It bounds
// draining by min(defaultStreamDrainTimeout, abortTimeout) and
// maxDrainEOFZeroReads, cancels with a nil cause on timeout (never increasing
// delay), reads and discards up to 1 unexpected trailing byte, and decays only
// short clean EOFs. It returns early without calling closeBody if s.eof is
// already set; otherwise it closes the reader and underlying body, latching
// s.eof only when a bare io.EOF is observed.
func (s *stallReader) drainEOF() {
	if s.eof {
		return
	}
	timeout := defaultStreamDrainTimeout
	if abort := s.abortTimeout(s.delay.getValue()); abort > 0 && abort < timeout {
		timeout = abort
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	if s.stalled || s.ctx.Err() != nil {
		s.closeTimerLocked()
		s.mu.Unlock()
		s.closeBody()
		return
	}
	now := time.Now()
	s.armLocked(now, now.Add(timeout), true)
	s.mu.Unlock()

	var buf [1]byte
	var gotEOF bool
	for range maxDrainEOFZeroReads {
		n, err := s.body.Read(buf[:])
		if err == io.EOF && n == 0 {
			gotEOF = true
			break
		}
		if err != nil || n > 0 {
			break
		}
	}
	drainDuration := time.Since(now)
	s.closeTimer()
	if gotEOF {
		s.maybeDecreaseShortBlock(drainDuration)
		s.eof = true
	}
	s.resetBlock()
	s.closeBody()
}

func (s *stallReader) Close() error {
	s.closeTimer()
	return s.closeBody()
}

func (s *stallReader) closeBody() error {
	s.closeOnce.Do(func() {
		s.closeErr = s.body.Close()
		s.cancel(nil)
	})
	return s.closeErr
}
