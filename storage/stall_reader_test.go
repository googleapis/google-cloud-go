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
	"cmp"
	"context"
	"errors"
	"io"
	"math"
	"net/url"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"
)

type funcReadCloser struct {
	readFn  func([]byte) (int, error)
	closeFn func() error
}

func (f *funcReadCloser) Read(p []byte) (int, error) { return f.readFn(p) }

func (f *funcReadCloser) Close() error {
	if f.closeFn != nil {
		return f.closeFn()
	}
	return nil
}

type noopReadCloser struct{}

func (noopReadCloser) Read(p []byte) (int, error) { return len(p), nil }
func (noopReadCloser) Close() error               { return nil }

func newTestStallReader(ctx context.Context, body io.ReadCloser, initial, min time.Duration) (*stallReader, context.Context, *dynamicDelay) {
	reqCtx, cancel := context.WithCancelCause(ctx)
	delay := newDynamicDelay(0.99, 1.5, initial, min, max(initial, min, 10*time.Second))
	return newStallReader(ctx, body, cancel, delay, 0), reqCtx, delay
}

type closeCancelRecorder struct {
	mu           sync.Mutex
	events       []string
	cancelCauses []error
	closeErr     error
}

func (r *closeCancelRecorder) closeFn() error {
	r.mu.Lock()
	r.events = append(r.events, "close")
	r.mu.Unlock()
	return r.closeErr
}

func (r *closeCancelRecorder) wrapCancel(cancel context.CancelCauseFunc) context.CancelCauseFunc {
	return func(cause error) {
		r.mu.Lock()
		r.events = append(r.events, "cancel")
		r.cancelCauses = append(r.cancelCauses, cause)
		r.mu.Unlock()
		if cancel != nil {
			cancel(cause)
		}
	}
}

func timerState(sr *stallReader) (*time.Timer, time.Time, uint64, bool) {
	sr.mu.Lock()
	defer sr.mu.Unlock()
	return sr.timer, sr.timerFireAt, sr.timerGen, sr.stalled
}

func firedTimer() *time.Timer {
	fired := make(chan struct{})
	tm := time.AfterFunc(10*time.Millisecond, func() { close(fired) })
	time.Sleep(10 * time.Millisecond)
	<-fired
	return tm
}

func TestCancelOnCloseReadCloser(t *testing.T) {
	errClose := errors.New("close failed")
	rec := &closeCancelRecorder{closeErr: errClose}
	rc := &cancelOnCloseReadCloser{
		ReadCloser: &funcReadCloser{closeFn: rec.closeFn},
		cancel:     rec.wrapCancel(nil),
	}

	if err := rc.Close(); !errors.Is(err, errClose) {
		t.Fatalf("Close() err = %v, want %v", err, errClose)
	}
	if !slices.Equal(rec.events, []string{"close", "cancel"}) {
		t.Errorf("Close() events = %v, want [close cancel]", rec.events)
	}
	if !slices.Equal(rec.cancelCauses, []error{nil}) {
		t.Errorf("cancelCauses = %v, want [nil]", rec.cancelCauses)
	}
	if err := rc.Close(); !errors.Is(err, errClose) {
		t.Errorf("second Close() err = %v, want %v", err, errClose)
	}
}

func TestStallReaderLazyTimerReuse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sr, reqCtx, _ := newTestStallReader(t.Context(), noopReadCloser{}, 100*time.Millisecond, 100*time.Millisecond)
		defer sr.Close()

		buf := make([]byte, 16<<10)
		if _, err := sr.Read(buf); err != nil {
			t.Fatalf("initial Read() err = %v, want nil", err)
		}
		firstTimer, firstFireAt, gen, _ := timerState(sr)
		if firstTimer == nil || gen != 1 {
			t.Fatalf("after initial Read: timer=%v gen=%d, want non-nil and 1", firstTimer, gen)
		}

		for i := 1; i < 1024; i++ {
			if _, err := sr.Read(buf); err != nil {
				t.Fatalf("Read(%d) err = %v, want nil", i, err)
			}
		}
		gotTimer, gotFireAt, gen, _ := timerState(sr)
		if gotTimer != firstTimer || gen != 1 || !gotFireAt.Equal(firstFireAt) {
			t.Errorf("after 1024 reads: same=%v gen=%d fireAt=%v, want true, 1, %v", gotTimer == firstTimer, gen, gotFireAt, firstFireAt)
		}

		// Idle pause longer than 2 * abort (600 ms) must not stall or cancel.
		time.Sleep(700 * time.Millisecond)
		synctest.Wait()

		_, gotFireAt, _, stalled := timerState(sr)
		if reqCtx.Err() != nil || stalled || !gotFireAt.IsZero() {
			t.Errorf("after idle: err=%v stalled=%v fireAt=%v, want nil, false, zero", reqCtx.Err(), stalled, gotFireAt)
		}

		if _, err := sr.Read(buf); err != nil {
			t.Fatalf("Read() after idle err = %v, want nil", err)
		}
		gotTimer, _, gen, _ = timerState(sr)
		if gotTimer != firstTimer || gen != 1 {
			t.Errorf("after idle re-arm: same=%v gen=%d, want true and 1", gotTimer == firstTimer, gen)
		}
	})
}

func TestStallReaderSteadyStateAllocs(t *testing.T) {
	ctx := t.Context()
	_, cancel := context.WithCancelCause(ctx)
	delay := newDynamicDelay(0.99, 1.5, time.Minute, time.Minute, time.Hour)
	sr := newStallReader(ctx, noopReadCloser{}, cancel, delay, 0)
	defer sr.Close()

	buf := make([]byte, 16<<10)
	if _, err := sr.Read(buf); err != nil {
		t.Fatalf("warmup Read() err = %v, want nil", err)
	}
	allocs := testing.AllocsPerRun(200, func() {
		if _, err := sr.Read(buf); err != nil {
			t.Fatalf("Read() err = %v, want nil", err)
		}
	})
	if allocs != 0 {
		t.Errorf("AllocsPerRun(Read) = %v, want 0", allocs)
	}
}

func TestStallReaderMultiplierAndBounds(t *testing.T) {
	t.Run("early_warning_band_then_stall", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := t.Context()
			reqCtx, cancel := context.WithCancelCause(ctx)
			delay := newDynamicDelay(0.99, 5.0, 100*time.Millisecond, 10*time.Millisecond, 10*time.Second)
			initial := delay.getValue()
			blockNext := false
			body := &funcReadCloser{
				readFn: func(p []byte) (int, error) {
					if blockNext {
						<-reqCtx.Done()
						return 0, reqCtx.Err()
					}
					time.Sleep(time.Duration(float64(delay.getValue()) * 1.6))
					return len(p), nil
				},
			}
			sr := newStallReader(ctx, body, cancel, delay, 0)
			sr.blockSize = 64
			defer sr.Close()

			buf := make([]byte, 64)
			for i := range 20 {
				if n, err := sr.Read(buf); err != nil || n != 64 {
					t.Fatalf("block %d Read() = (%d, %v), want (64, nil)", i, n, err)
				}
			}
			adapted := delay.getValue()
			if adapted <= initial {
				t.Fatalf("delay after 20 slow blocks = %v, want > %v", adapted, initial)
			}

			blockNext = true
			start := time.Now()
			_, err := sr.Read(buf)
			elapsed := time.Since(start)
			if _, ok := err.(readStallTimeoutError); !ok {
				t.Fatalf("stalled Read() err = %T (%v), want readStallTimeoutError", err, err)
			}
			if got := context.Cause(reqCtx); !errors.Is(got, errReadStallTimeout) {
				t.Errorf("context.Cause(reqCtx) = %v, want %v", got, errReadStallTimeout)
			}
			if want := 3 * adapted; elapsed != want {
				t.Errorf("stall elapsed = %v, want %v", elapsed, want)
			}
			afterStall := delay.getValue()
			if afterStall <= adapted {
				t.Errorf("delay after stall = %v, want > %v", afterStall, adapted)
			}

			if _, err := sr.Read(buf); !errors.Is(err, errReadStallTimeout) {
				t.Errorf("repeat Read() err = %v, want %v", err, errReadStallTimeout)
			}
			if got := delay.getValue(); got != afterStall {
				t.Errorf("delay after repeat Read = %v, want unchanged %v", got, afterStall)
			}
		})
	})

	t.Run("abort_timeout_clamping_and_overflow", func(t *testing.T) {
		tests := []struct {
			name     string
			maxAbort time.Duration
			p99      time.Duration
			want     time.Duration
		}{
			{name: "uncapped", maxAbort: 0, p99: 100 * time.Millisecond, want: 300 * time.Millisecond},
			{name: "negative_uncapped", maxAbort: -time.Second, p99: 100 * time.Millisecond, want: 300 * time.Millisecond},
			{name: "below_max_abort", maxAbort: 10, p99: 3, want: 9},
			{name: "clamped_to_max_abort", maxAbort: 250 * time.Millisecond, p99: 100 * time.Millisecond, want: 250 * time.Millisecond},
			{name: "overflow_clamped_to_max_abort", maxAbort: 5 * time.Second, p99: math.MaxInt64, want: 5 * time.Second},
			{name: "overflow_uncapped_to_max_int64", maxAbort: 0, p99: math.MaxInt64/3 + 1, want: math.MaxInt64},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				sr := &stallReader{maxAbort: tc.maxAbort}
				if got := sr.abortTimeout(tc.p99); got != tc.want {
					t.Errorf("abortTimeout(%v) = %v, want %v", tc.p99, got, tc.want)
				}
			})
		}
	})
}

func TestStallReaderTimerLifecycle(t *testing.T) {
	t.Run("early_timer_rearms_to_later_deadline", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var sr *stallReader
			var reqCtx context.Context
			var read2Start time.Time
			calls := 0
			body := &funcReadCloser{
				readFn: func([]byte) (int, error) {
					calls++
					switch calls {
					case 1:
						return 1, nil
					case 2:
						// Active at t=300ms (initial fireAt), finishes at t=400ms (before t=500ms).
						time.Sleep(200 * time.Millisecond)
						return 1, nil
					default:
						if _, fireAt, _, _ := timerState(sr); !fireAt.Equal(read2Start.Add(300 * time.Millisecond)) {
							t.Errorf("Read 3 fireAt = %v, want %v without re-arming", fireAt, read2Start.Add(300*time.Millisecond))
						}
						<-reqCtx.Done()
						return 0, reqCtx.Err()
					}
				},
			}
			sr, reqCtx, _ = newTestStallReader(t.Context(), body, 100*time.Millisecond, 100*time.Millisecond)
			sr.blockSize = 64
			defer sr.Close()

			buf := make([]byte, 1)
			if _, err := sr.Read(buf); err != nil {
				t.Fatalf("Read 1 err = %v", err)
			}
			firstTimer, _, _, _ := timerState(sr)
			time.Sleep(200 * time.Millisecond)
			read2Start = time.Now()
			if _, err := sr.Read(buf); err != nil {
				t.Fatalf("Read 2 err = %v, want nil", err)
			}
			wantFireAt := read2Start.Add(300 * time.Millisecond)
			gotTimer, fireAt, gen, _ := timerState(sr)
			if reqCtx.Err() != nil || gotTimer != firstTimer || gen != 1 || !fireAt.Equal(wantFireAt) {
				t.Fatalf("after Read 2: err=%v same=%v gen=%d fireAt=%v, want nil, true, 1, %v", reqCtx.Err(), gotTimer == firstTimer, gen, fireAt, wantFireAt)
			}

			read3Start := time.Now()
			if _, err := sr.Read(buf); !errors.Is(err, errReadStallTimeout) {
				t.Fatalf("Read 3 err = %v, want %v", err, errReadStallTimeout)
			}
			if elapsed := time.Since(read3Start); elapsed != 100*time.Millisecond {
				t.Errorf("Read 3 elapsed = %v, want 100ms", elapsed)
			}
			if gotTimer, _, gen, _ = timerState(sr); gotTimer != firstTimer || gen != 1 {
				t.Errorf("after Read 3: same=%v gen=%d, want true and 1", gotTimer == firstTimer, gen)
			}
		})
	})

	t.Run("shrinking_deadline_across_block", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := t.Context()
			reqCtx, cancel := context.WithCancelCause(ctx)
			delay := newDynamicDelay(0.5, 1.0, 200*time.Millisecond, 50*time.Millisecond, time.Second)
			calls := 0
			body := &funcReadCloser{
				readFn: func(p []byte) (int, error) {
					calls++
					if calls == 1 {
						return len(p), nil
					}
					<-reqCtx.Done()
					return 0, reqCtx.Err()
				},
			}
			sr := newStallReader(ctx, body, cancel, delay, 0)
			sr.blockSize = 64
			defer sr.Close()

			buf := make([]byte, 64)
			if _, err := sr.Read(buf); err != nil {
				t.Fatalf("Read 1 err = %v", err)
			}
			_, firstFireAt, _, _ := timerState(sr)
			wantAbort := 3 * delay.getValue()
			start := time.Now()
			if _, err := sr.Read(buf); !errors.Is(err, errReadStallTimeout) {
				t.Fatalf("Read 2 err = %v, want %v", err, errReadStallTimeout)
			}
			if elapsed := time.Since(start); elapsed != wantAbort || !start.Add(elapsed).Before(firstFireAt) {
				t.Errorf("elapsed = %v, want shortened %v (before %v)", elapsed, wantAbort, firstFireAt.Sub(start))
			}
		})
	})

	t.Run("queued_callback_race_detaches_timer", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			sr, reqCtx, _ := newTestStallReader(t.Context(), noopReadCloser{}, 100*time.Millisecond, 100*time.Millisecond)
			defer sr.Close()

			oldTimer := firedTimer()
			now := time.Now()
			sr.mu.Lock()
			sr.timer = oldTimer
			sr.timerGen = 1
			sr.timerFireAt = now.Add(500 * time.Millisecond)
			sr.armLocked(now, now.Add(50*time.Millisecond), false)
			// Keep activeDeadline <= now so a missing gen != timerGen check stalls immediately.
			sr.activeDeadline = now
			newTimer, newGen := sr.timer, sr.timerGen
			sr.mu.Unlock()

			if newTimer == oldTimer || newGen != 2 {
				t.Fatalf("armLocked did not detach fired timer: same=%v gen=%d", newTimer == oldTimer, newGen)
			}

			sr.onTimer(1)
			if _, _, _, stalled := timerState(sr); reqCtx.Err() != nil || stalled {
				t.Fatalf("stale onTimer(1) triggered stall: err=%v stalled=%v", reqCtx.Err(), stalled)
			}

			time.Sleep(50 * time.Millisecond)
			synctest.Wait()
			if got := context.Cause(reqCtx); !errors.Is(got, errReadStallTimeout) {
				t.Errorf("context.Cause(reqCtx) = %v, want %v", got, errReadStallTimeout)
			}
		})
	})

	t.Run("stop_timer_detaches_fired_armed_timer", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			sr, _, _ := newTestStallReader(t.Context(), noopReadCloser{}, 100*time.Millisecond, 100*time.Millisecond)
			sr.timer = firedTimer()
			sr.timerGen = 1
			sr.timerFireAt = time.Now().Add(time.Second)

			sr.stopTimer()
			if tm, fireAt, gen, _ := timerState(sr); tm != nil || !fireAt.IsZero() || gen != 2 {
				t.Errorf("after stopTimer: timer=%v fireAt=%v gen=%d, want nil, zero, 2", tm, fireAt, gen)
			}
		})
	})

	t.Run("on_timer_with_canceled_parent_ctx", func(t *testing.T) {
		ctx, cancelCaller := context.WithCancel(t.Context())
		rec := &closeCancelRecorder{}
		delay := newDynamicDelay(0.99, 1.5, 100*time.Millisecond, 100*time.Millisecond, time.Second)
		sr := newStallReader(ctx, noopReadCloser{}, rec.wrapCancel(nil), delay, 0)
		now := time.Now()
		sr.timerGen = 1
		sr.timerFireAt = now
		sr.activeDeadline = now
		cancelCaller()

		sr.onTimer(1)
		if _, fireAt, _, stalled := timerState(sr); stalled || !fireAt.IsZero() {
			t.Errorf("after onTimer: stalled=%v fireAt=%v, want false, zero", stalled, fireAt)
		}
		if !slices.Equal(rec.cancelCauses, []error{nil}) {
			t.Errorf("cancelCauses = %v, want [nil]", rec.cancelCauses)
		}
	})
}

func TestStallReaderTrickleAndBlockCap(t *testing.T) {
	t.Run("cumulative_trickle_stalls_on_third_read", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var reqCtx context.Context
			var seenLens []int
			body := &funcReadCloser{
				readFn: func(p []byte) (int, error) {
					seenLens = append(seenLens, len(p))
					if len(seenLens) <= 2 {
						time.Sleep(100 * time.Millisecond)
						return 1, nil
					}
					<-reqCtx.Done()
					return 0, reqCtx.Err()
				},
			}
			var sr *stallReader
			var delay *dynamicDelay
			sr, reqCtx, delay = newTestStallReader(t.Context(), body, 100*time.Millisecond, 10*time.Millisecond)
			sr.blockSize = 10
			initial := delay.getValue()
			defer sr.Close()

			buf := make([]byte, 32)
			start := time.Now()
			for i := 1; i <= 2; i++ {
				if n, err := sr.Read(buf); err != nil || n != 1 {
					t.Fatalf("Read %d = (%d, %v), want (1, nil)", i, n, err)
				}
			}
			if _, err := sr.Read(buf); !errors.Is(err, errReadStallTimeout) {
				t.Fatalf("Read 3 err = %v, want %v", err, errReadStallTimeout)
			}
			if elapsed := time.Since(start); elapsed != 300*time.Millisecond {
				t.Errorf("total elapsed = %v, want 300ms", elapsed)
			}
			if !slices.Equal(seenLens, []int{10, 9, 8}) {
				t.Errorf("seen buffer lengths = %v, want [10 9 8]", seenLens)
			}
			if got := context.Cause(reqCtx); !errors.Is(got, errReadStallTimeout) {
				t.Errorf("context.Cause(reqCtx) = %v, want %v", got, errReadStallTimeout)
			}
			if delay.getValue() <= initial {
				t.Errorf("delay = %v, want > %v", delay.getValue(), initial)
			}
		})
	})

	t.Run("exhausted_budget_stalls_without_reading_body", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			calls := 0
			body := &funcReadCloser{readFn: func([]byte) (int, error) { calls++; return 1, nil }}
			sr, reqCtx, delay := newTestStallReader(t.Context(), body, 100*time.Millisecond, 10*time.Millisecond)
			initial := delay.getValue()
			defer sr.Close()

			now := time.Now()
			sr.hasBlockTimeout = true
			sr.blockTimeout = 300 * time.Millisecond
			sr.timeSpentInBlock = 300 * time.Millisecond
			sr.mu.Lock()
			sr.armLocked(now, now.Add(time.Second), false)
			sr.mu.Unlock()

			if _, err := sr.Read(make([]byte, 8)); !errors.Is(err, errReadStallTimeout) {
				t.Fatalf("Read() err = %v, want %v", err, errReadStallTimeout)
			}
			if calls != 0 {
				t.Errorf("body.Read calls = %d, want 0", calls)
			}
			if _, fireAt, _, stalled := timerState(sr); !fireAt.IsZero() || !stalled {
				t.Errorf("timerState = (fireAt=%v, stalled=%v), want (zero, true)", fireAt, stalled)
			}
			if got := context.Cause(reqCtx); !errors.Is(got, errReadStallTimeout) {
				t.Errorf("context.Cause(reqCtx) = %v, want %v", got, errReadStallTimeout)
			}
			if delay.getValue() <= initial {
				t.Errorf("delay = %v, want > %v", delay.getValue(), initial)
			}
		})
	})
}

func TestStallReaderRacesAndClose(t *testing.T) {
	t.Run("eof_wins_over_stall", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var reqCtx context.Context
			body := &funcReadCloser{
				readFn: func([]byte) (int, error) {
					<-reqCtx.Done()
					return 3, io.EOF
				},
			}
			var sr *stallReader
			var delay *dynamicDelay
			sr, reqCtx, delay = newTestStallReader(t.Context(), body, 50*time.Millisecond, 10*time.Millisecond)
			initial := delay.getValue()
			defer sr.Close()

			if n, err := sr.Read(make([]byte, 8)); n != 3 || err != io.EOF {
				t.Fatalf("Read() = (%d, %v), want (3, io.EOF)", n, err)
			}
			if _, fireAt, _, stalled := timerState(sr); stalled || !fireAt.IsZero() {
				t.Errorf("timerState = (fireAt=%v, stalled=%v), want (zero, false)", fireAt, stalled)
			}
			if got := delay.getValue(); got != initial {
				t.Errorf("delay = %v, want unchanged %v", got, initial)
			}
		})
	})

	t.Run("caller_cancel_wins_over_stall", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancelCaller := context.WithCancel(t.Context())
			var reqCtx context.Context
			body := &funcReadCloser{
				readFn: func([]byte) (int, error) {
					<-reqCtx.Done()
					cancelCaller()
					return 0, reqCtx.Err()
				},
			}
			var sr *stallReader
			var delay *dynamicDelay
			sr, reqCtx, delay = newTestStallReader(ctx, body, 50*time.Millisecond, 10*time.Millisecond)
			initial := delay.getValue()
			defer sr.Close()

			if _, err := sr.Read(make([]byte, 8)); !errors.Is(err, context.Canceled) || errors.Is(err, errReadStallTimeout) {
				t.Fatalf("Read() err = %v, want context.Canceled", err)
			}
			if _, _, _, stalled := timerState(sr); stalled {
				t.Error("sr.stalled = true, want false")
			}
			if got := delay.getValue(); got != initial {
				t.Errorf("delay = %v, want unchanged %v", got, initial)
			}
		})
	})

	t.Run("caller_cancel_mid_read_before_stall", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancelCaller := context.WithCancel(t.Context())
			body := &funcReadCloser{
				readFn: func([]byte) (int, error) {
					cancelCaller()
					return 0, io.ErrUnexpectedEOF
				},
			}
			sr, _, delay := newTestStallReader(ctx, body, 100*time.Millisecond, 10*time.Millisecond)
			initial := delay.getValue()
			defer sr.Close()

			if _, err := sr.Read(make([]byte, 8)); !errors.Is(err, context.Canceled) {
				t.Fatalf("Read() err = %v, want context.Canceled", err)
			}
			if _, fireAt, _, _ := timerState(sr); !fireAt.IsZero() {
				t.Errorf("fireAt = %v, want zero", fireAt)
			}
			if got := delay.getValue(); got != initial {
				t.Errorf("delay = %v, want unchanged %v", got, initial)
			}
		})
	})

	t.Run("concurrent_close_during_read", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			started := make(chan struct{})
			unblock := make(chan struct{})
			body := &funcReadCloser{
				readFn: func([]byte) (int, error) {
					close(started)
					<-unblock
					return 0, io.ErrUnexpectedEOF
				},
				closeFn: func() error {
					close(unblock)
					return nil
				},
			}
			sr, _, delay := newTestStallReader(t.Context(), body, 100*time.Millisecond, 10*time.Millisecond)
			initial := delay.getValue()
			errCh := make(chan error, 1)
			go func() {
				_, err := sr.Read(make([]byte, 8))
				errCh <- err
			}()
			<-started
			if err := sr.Close(); err != nil {
				t.Fatalf("Close() err = %v", err)
			}
			if err := <-errCh; !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Errorf("Read() err = %v, want %v", err, io.ErrUnexpectedEOF)
			}
			if _, _, _, stalled := timerState(sr); stalled {
				t.Error("sr.stalled = true, want false")
			}
			if got := delay.getValue(); got != initial {
				t.Errorf("delay = %v, want unchanged %v", got, initial)
			}
		})
	})

	t.Run("close_orders_cancel_caches_error_and_blocks_read", func(t *testing.T) {
		errClose := errors.New("close failed")
		rec := &closeCancelRecorder{closeErr: errClose}
		closeCalls := 0
		body := &funcReadCloser{
			readFn: func([]byte) (int, error) { return 1, nil },
			closeFn: func() error {
				closeCalls++
				return rec.closeFn()
			},
		}
		ctx := t.Context()
		_, cancelReq := context.WithCancelCause(ctx)
		delay := newDynamicDelay(0.99, 1.5, time.Minute, time.Minute, time.Hour)
		sr := newStallReader(ctx, body, rec.wrapCancel(cancelReq), delay, 0)
		if _, err := sr.Read(make([]byte, 1)); err != nil {
			t.Fatalf("Read() err = %v", err)
		}
		if err := sr.Close(); !errors.Is(err, errClose) {
			t.Fatalf("Close() err = %v, want %v", err, errClose)
		}
		if err := sr.Close(); !errors.Is(err, errClose) {
			t.Errorf("second Close() err = %v, want %v", err, errClose)
		}
		if closeCalls != 1 {
			t.Errorf("body.Close calls = %d, want 1", closeCalls)
		}
		if !slices.Equal(rec.events, []string{"close", "cancel"}) {
			t.Errorf("events = %v, want [close cancel]", rec.events)
		}
		if !slices.Equal(rec.cancelCauses, []error{nil}) {
			t.Errorf("cancelCauses = %v, want [nil]", rec.cancelCauses)
		}
		if tm, fireAt, _, _ := timerState(sr); tm != nil || !fireAt.IsZero() {
			t.Errorf("timer after Close = (%v, %v), want (nil, zero)", tm, fireAt)
		}
		if _, err := sr.Read(make([]byte, 1)); !errors.Is(err, io.ErrClosedPipe) {
			t.Errorf("Read() after Close err = %v, want io.ErrClosedPipe", err)
		}
	})

	t.Run("read_after_close_with_exhausted_budget_does_not_increase_delay", func(t *testing.T) {
		sr, _, delay := newTestStallReader(t.Context(), noopReadCloser{}, 100*time.Millisecond, 10*time.Millisecond)
		initial := delay.getValue()
		sr.blockSize = 10
		sr.hasBlockTimeout = true
		sr.blockTimeout = 300 * time.Millisecond
		sr.timeSpentInBlock = 300 * time.Millisecond
		if err := sr.Close(); err != nil {
			t.Fatalf("Close() err = %v", err)
		}
		if _, err := sr.Read(make([]byte, 1)); !errors.Is(err, io.ErrClosedPipe) {
			t.Errorf("Read() err = %v, want io.ErrClosedPipe", err)
		}
		if got := delay.getValue(); got != initial {
			t.Errorf("delay = %v, want unchanged %v", got, initial)
		}
	})
}

func TestStallReaderEOFDelayAndWrapping(t *testing.T) {
	tests := []struct {
		name    string
		bytes   int
		sleep   time.Duration
		wantCmp int
	}{
		// blockSize=100, p99=200ms: abort stays 600ms and only p99Target scales (100ms for 50 bytes).
		{name: "fast_short_block_decays", bytes: 50, sleep: 80 * time.Millisecond, wantCmp: -1},
		{name: "slow_short_block_unchanged", bytes: 50, sleep: 150 * time.Millisecond, wantCmp: 0},
		{name: "zero_byte_eof_unchanged", bytes: 0, sleep: 0, wantCmp: 0},
		{name: "slow_full_block_increases", bytes: 100, sleep: 250 * time.Millisecond, wantCmp: 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				_, cancel := context.WithCancelCause(ctx)
				delay := newDynamicDelay(0.5, 1.0, 200*time.Millisecond, 10*time.Millisecond, time.Second)
				initial := delay.getValue()
				body := &funcReadCloser{
					readFn: func([]byte) (int, error) {
						time.Sleep(tc.sleep)
						return tc.bytes, io.EOF
					},
				}
				sr := newStallReader(ctx, body, cancel, delay, 0)
				sr.blockSize = 100
				defer sr.Close()

				if _, err := sr.Read(make([]byte, 100)); err != io.EOF {
					t.Fatalf("Read() err = %v, want io.EOF", err)
				}
				if got := cmp.Compare(delay.getValue(), initial); got != tc.wantCmp {
					t.Errorf("cmp(delay=%v, initial=%v) = %d, want %d", delay.getValue(), initial, got, tc.wantCmp)
				}
			})
		})
	}

	t.Run("wrapped_eof_is_not_clean_eof", func(t *testing.T) {
		ctx := t.Context()
		_, cancel := context.WithCancelCause(ctx)
		delay := newDynamicDelay(0.5, 1.0, 200*time.Millisecond, 10*time.Millisecond, time.Second)
		initial := delay.getValue()
		wrapped := &url.Error{Op: "Get", URL: "https://storage.googleapis.com/b/o", Err: io.EOF}
		calls := 0
		body := &funcReadCloser{
			readFn: func([]byte) (int, error) {
				calls++
				return 50, wrapped
			},
		}
		sr := newStallReader(ctx, body, cancel, delay, 0)
		sr.blockSize = 100
		defer sr.Close()

		if _, err := sr.Read(make([]byte, 100)); err != wrapped {
			t.Fatalf("Read() err = %v, want %v", err, wrapped)
		}
		if sr.eof {
			t.Error("sr.eof = true for wrapped io.EOF, want false")
		}
		if got := delay.getValue(); got != initial {
			t.Errorf("delay = %v, want unchanged %v", got, initial)
		}
		if _, err := sr.Read(make([]byte, 100)); err != wrapped || calls != 2 {
			t.Errorf("second Read() = (%v, calls=%d), want (%v, 2)", err, calls, wrapped)
		}
	})
}

func TestStallReaderDrainEOF(t *testing.T) {
	for _, tc := range []struct {
		name       string
		readSleep  time.Duration
		drainSleep time.Duration
		wantCmp    int
	}{
		// blockSize=100, p99=200ms -> 50-byte scaled target is 100ms; drain timeout is 200ms.
		{name: "clean_fast_drain_decays", readSleep: 0, drainSleep: 0, wantCmp: -1},
		{name: "clean_slow_drain_unchanged", readSleep: 50 * time.Millisecond, drainSleep: 80 * time.Millisecond, wantCmp: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				rec := &closeCancelRecorder{}
				calls := 0
				body := &funcReadCloser{
					readFn: func([]byte) (int, error) {
						calls++
						if calls == 1 {
							time.Sleep(tc.readSleep)
							return 50, nil
						}
						time.Sleep(tc.drainSleep)
						return 0, io.EOF
					},
					closeFn: rec.closeFn,
				}
				ctx := t.Context()
				_, cancelReq := context.WithCancelCause(ctx)
				delay := newDynamicDelay(0.5, 1.0, 200*time.Millisecond, 10*time.Millisecond, time.Second)
				initial := delay.getValue()
				sr := newStallReader(ctx, body, rec.wrapCancel(cancelReq), delay, 0)
				sr.blockSize = 100
				defer sr.Close()

				if n, err := sr.Read(make([]byte, 50)); err != nil || n != 50 {
					t.Fatalf("Read() = (%d, %v), want (50, nil)", n, err)
				}
				sr.drainEOF()
				if got := cmp.Compare(delay.getValue(), initial); got != tc.wantCmp {
					t.Errorf("cmp(delay=%v, initial=%v) = %d, want %d", delay.getValue(), initial, got, tc.wantCmp)
				}
				if !slices.Equal(rec.events, []string{"close", "cancel"}) {
					t.Errorf("events = %v, want [close cancel]", rec.events)
				}
				if !slices.Equal(rec.cancelCauses, []error{nil}) {
					t.Errorf("cancelCauses = %v, want [nil]", rec.cancelCauses)
				}
				if _, err := sr.Read(make([]byte, 1)); err != io.EOF {
					t.Errorf("Read() after clean drainEOF err = %v, want io.EOF", err)
				}
			})
		})
	}

	for _, tc := range []struct {
		name        string
		p99         time.Duration
		wantElapsed time.Duration
	}{
		{name: "stalled_uses_default_drain_timeout", p99: time.Second, wantElapsed: defaultStreamDrainTimeout},
		{name: "stalled_uses_smaller_abort_timeout", p99: 20 * time.Millisecond, wantElapsed: 60 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var reqCtx context.Context
				calls := 0
				body := &funcReadCloser{
					readFn: func([]byte) (int, error) {
						calls++
						if calls == 1 {
							return 1, nil
						}
						<-reqCtx.Done()
						return 0, reqCtx.Err()
					},
				}
				var sr *stallReader
				var delay *dynamicDelay
				sr, reqCtx, delay = newTestStallReader(t.Context(), body, tc.p99, 10*time.Millisecond)
				sr.blockSize = 100
				initial := delay.getValue()
				defer sr.Close()

				// Prime a Read timer first so drainEOF also exercises shortening it.
				if _, err := sr.Read(make([]byte, 1)); err != nil {
					t.Fatalf("Read() err = %v", err)
				}
				start := time.Now()
				sr.drainEOF()
				if elapsed := time.Since(start); elapsed != tc.wantElapsed {
					t.Errorf("drainEOF elapsed = %v, want %v", elapsed, tc.wantElapsed)
				}
				if got := context.Cause(reqCtx); !errors.Is(got, context.Canceled) || errors.Is(got, errReadStallTimeout) {
					t.Errorf("context.Cause(reqCtx) = %v, want context.Canceled (not errReadStallTimeout)", got)
				}
				if got := delay.getValue(); got != initial {
					t.Errorf("delay = %v, want unchanged %v", got, initial)
				}
				if _, err := sr.Read(make([]byte, 1)); !errors.Is(err, io.ErrClosedPipe) {
					t.Errorf("Read() after timed-out drainEOF err = %v, want io.ErrClosedPipe", err)
				}
			})
		})
	}

	t.Run("early_exits", func(t *testing.T) {
		tests := []struct {
			name        string
			setup       func(*stallReader, context.CancelFunc)
			wantCloses  int
			wantReadErr error
		}{
			{
				name:        "already_eof",
				setup:       func(sr *stallReader, _ context.CancelFunc) { sr.eof = true },
				wantCloses:  0,
				wantReadErr: io.EOF,
			},
			{
				name:        "already_closed",
				setup:       func(sr *stallReader, _ context.CancelFunc) { _ = sr.Close() },
				wantCloses:  1,
				wantReadErr: io.ErrClosedPipe,
			},
			{
				name: "already_stalled",
				setup: func(sr *stallReader, _ context.CancelFunc) {
					sr.stalled = true
					sr.stallReported = true
				},
				wantCloses:  1,
				wantReadErr: errReadStallTimeout,
			},
			{
				name:        "canceled_ctx",
				setup:       func(_ *stallReader, cancel context.CancelFunc) { cancel() },
				wantCloses:  1,
				wantReadErr: context.Canceled,
			},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				ctx, cancelCaller := context.WithCancel(t.Context())
				readCalls, closeCalls := 0, 0
				body := &funcReadCloser{
					readFn:  func([]byte) (int, error) { readCalls++; return 0, io.EOF },
					closeFn: func() error { closeCalls++; return nil },
				}
				sr, _, _ := newTestStallReader(ctx, body, 100*time.Millisecond, 10*time.Millisecond)
				tc.setup(sr, cancelCaller)

				sr.drainEOF()
				if readCalls != 0 || closeCalls != tc.wantCloses {
					t.Errorf("calls = (read=%d, close=%d), want (0, %d)", readCalls, closeCalls, tc.wantCloses)
				}
				if _, err := sr.Read(make([]byte, 1)); !errors.Is(err, tc.wantReadErr) {
					t.Errorf("Read() after drainEOF err = %v, want %v", err, tc.wantReadErr)
				}
			})
		}
	})

	t.Run("non_eof_body_outcomes_do_not_latch_eof", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			n         int
			err       error
			wantReads int
		}{
			{name: "caps_zero_byte_reads", n: 0, err: nil, wantReads: maxDrainEOFZeroReads},
			{name: "trailing_byte", n: 1, err: nil, wantReads: 1},
			{name: "wrapped_eof", n: 0, err: &url.Error{Op: "Get", Err: io.EOF}, wantReads: 1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				readCalls := 0
				body := &funcReadCloser{
					readFn: func([]byte) (int, error) {
						readCalls++
						return tc.n, tc.err
					},
				}
				sr, _, _ := newTestStallReader(t.Context(), body, time.Minute, time.Minute)
				sr.drainEOF()
				if readCalls != tc.wantReads {
					t.Errorf("readCalls = %d, want %d", readCalls, tc.wantReads)
				}
				if _, err := sr.Read(make([]byte, 1)); !errors.Is(err, io.ErrClosedPipe) {
					t.Errorf("Read() after drainEOF err = %v, want io.ErrClosedPipe", err)
				}
			})
		}
	})
}

func TestStallReaderEdgeCases(t *testing.T) {
	t.Run("zero_len_buffer", func(t *testing.T) {
		calls := 0
		var nextErr error
		body := &funcReadCloser{
			readFn: func(p []byte) (int, error) {
				calls++
				if len(p) > 0 {
					return 1, nil
				}
				return 0, nextErr
			},
		}
		sr, _, _ := newTestStallReader(t.Context(), body, time.Minute, time.Minute)
		defer sr.Close()

		if n, err := sr.Read(nil); n != 0 || err != nil {
			t.Errorf("Read(nil) = (%d, %v), want (0, nil)", n, err)
		}
		if tm, _, _, _ := timerState(sr); calls != 1 || tm != nil {
			t.Errorf("calls=%d timer=%v, want 1 and nil", calls, tm)
		}

		// Arm timer, then return io.EOF on Read(nil); timer stops and EOF latches.
		if _, err := sr.Read(make([]byte, 1)); err != nil {
			t.Fatalf("Read(1) err = %v", err)
		}
		nextErr = io.EOF
		if _, err := sr.Read(nil); err != io.EOF {
			t.Fatalf("Read(nil) EOF err = %v, want io.EOF", err)
		}
		if _, fireAt, _, _ := timerState(sr); !fireAt.IsZero() {
			t.Errorf("fireAt after Read(nil) EOF = %v, want zero", fireAt)
		}
		if _, err := sr.Read(make([]byte, 1)); err != io.EOF || calls != 3 {
			t.Errorf("Read after latched EOF = (%v, calls=%d), want (io.EOF, 3)", err, calls)
		}

		srClosed, _, _ := newTestStallReader(t.Context(), noopReadCloser{}, time.Minute, time.Minute)
		_ = srClosed.Close()
		if _, err := srClosed.Read(nil); !errors.Is(err, io.ErrClosedPipe) {
			t.Errorf("Read(nil) after Close err = %v, want io.ErrClosedPipe", err)
		}
	})

	t.Run("pre_canceled_ctx_skips_body", func(t *testing.T) {
		ctx, cancelCaller := context.WithCancel(t.Context())
		cancelCaller()
		calls := 0
		body := &funcReadCloser{readFn: func([]byte) (int, error) { calls++; return 1, nil }}
		sr, _, _ := newTestStallReader(ctx, body, 100*time.Millisecond, 10*time.Millisecond)
		if _, err := sr.Read(make([]byte, 8)); !errors.Is(err, context.Canceled) {
			t.Errorf("Read() err = %v, want context.Canceled", err)
		}
		if calls != 0 {
			t.Errorf("body.Read calls = %d, want 0", calls)
		}
	})

	t.Run("repeat_read_after_eof_skips_body", func(t *testing.T) {
		calls := 0
		body := &funcReadCloser{readFn: func([]byte) (int, error) { calls++; return 0, io.EOF }}
		sr, _, _ := newTestStallReader(t.Context(), body, time.Minute, time.Minute)
		defer sr.Close()

		buf := make([]byte, 8)
		if _, err := sr.Read(buf); err != io.EOF {
			t.Fatalf("first Read() err = %v, want io.EOF", err)
		}
		if _, err := sr.Read(buf); err != io.EOF || calls != 1 {
			t.Errorf("second Read() = (%v, calls=%d), want (io.EOF, 1)", err, calls)
		}
	})

	t.Run("non_eof_error_stops_timer", func(t *testing.T) {
		sr, _, _ := newTestStallReader(t.Context(), io.NopCloser(iotest.ErrReader(io.ErrUnexpectedEOF)), time.Minute, time.Minute)
		defer sr.Close()

		if _, err := sr.Read(make([]byte, 8)); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("Read() err = %v, want io.ErrUnexpectedEOF", err)
		}
		if _, fireAt, _, _ := timerState(sr); !fireAt.IsZero() {
			t.Errorf("sr.timerFireAt = %v, want zero", fireAt)
		}
	})

	t.Run("concurrent_close_and_on_timer", func(t *testing.T) {
		for range 50 {
			var closes atomic.Int32
			body := &funcReadCloser{
				readFn:  func([]byte) (int, error) { return 0, io.EOF },
				closeFn: func() error { closes.Add(1); return nil },
			}
			sr, _, _ := newTestStallReader(t.Context(), body, time.Millisecond, time.Millisecond)
			now := time.Now()
			sr.mu.Lock()
			sr.activeDeadline = now
			sr.armLocked(now, now, false)
			gen := sr.timerGen
			sr.mu.Unlock()

			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				_ = sr.Close()
			}()
			go func() {
				defer wg.Done()
				sr.onTimer(gen)
			}()
			wg.Wait()
			if closes.Load() != 1 {
				t.Fatalf("body.Close calls = %d, want 1", closes.Load())
			}
		}
	})
}
