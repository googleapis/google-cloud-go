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

func newTestStallReader(ctx context.Context, body io.ReadCloser, initial, minDelay time.Duration) (*stallReader, context.Context, *dynamicDelay) {
	reqCtx, cancel := context.WithCancelCause(ctx)
	delay := newDynamicDelay(0.99, 1.5, initial, minDelay, max(initial, minDelay, 10*time.Second))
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

func timerState(sr *stallReader) (*time.Timer, time.Time, bool) {
	sr.mu.Lock()
	defer sr.mu.Unlock()
	return sr.timer, sr.timerFireAt, sr.stalled
}

func TestCancelOnCloseReadCloser(t *testing.T) {
	errClose := errors.New("close failed")
	rec := &closeCancelRecorder{closeErr: errClose}
	rc := &cancelOnCloseReadCloser{
		ReadCloser: &funcReadCloser{closeFn: rec.closeFn},
		cancel:     rec.wrapCancel(nil),
	}
	for range 2 {
		if err := rc.Close(); !errors.Is(err, errClose) {
			t.Fatalf("Close() err = %v, want %v", err, errClose)
		}
	}
	if !slices.Equal(rec.events, []string{"close", "cancel", "close", "cancel"}) {
		t.Errorf("events = %v, want [close cancel close cancel]", rec.events)
	}
	if !slices.Equal(rec.cancelCauses, []error{nil, nil}) {
		t.Errorf("cancelCauses = %v, want [nil nil]", rec.cancelCauses)
	}
}

func TestStallReaderLazyTimerAndAllocs(t *testing.T) {
	t.Run("reuse_and_idle_pause", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			sr, reqCtx, _ := newTestStallReader(t.Context(), noopReadCloser{}, 100*time.Millisecond, 100*time.Millisecond)
			defer sr.Close()

			buf := make([]byte, 16<<10)
			if _, err := sr.Read(buf); err != nil {
				t.Fatalf("initial Read() err = %v", err)
			}
			firstTimer, firstFireAt, _ := timerState(sr)
			if firstTimer == nil {
				t.Fatal("initial timer = nil, want non-nil")
			}
			for i := 1; i < 1024; i++ {
				// Advance fake time (about 102ms total, under the 300ms abort) so
				// an eager Timer.Reset in Read would move fireAt past firstFireAt.
				time.Sleep(100 * time.Microsecond)
				if _, err := sr.Read(buf); err != nil {
					t.Fatalf("Read(%d) err = %v", i, err)
				}
			}
			if tm, fireAt, _ := timerState(sr); tm != firstTimer || !fireAt.Equal(firstFireAt) {
				t.Errorf("after 1024 reads: same=%v fireAt=%v, want true, %v", tm == firstTimer, fireAt, firstFireAt)
			}

			// Idle pause past 2 * abort (600ms) must clear timer without stalling.
			time.Sleep(700 * time.Millisecond)
			synctest.Wait()
			if _, fireAt, stalled := timerState(sr); reqCtx.Err() != nil || stalled || !fireAt.IsZero() {
				t.Errorf("after idle: err=%v stalled=%v fireAt=%v, want nil, false, zero", reqCtx.Err(), stalled, fireAt)
			}
			if _, err := sr.Read(buf); err != nil {
				t.Fatalf("Read() after idle err = %v", err)
			}
			if tm, _, _ := timerState(sr); tm != firstTimer {
				t.Error("after idle re-arm: expected same timer instance")
			}
		})
	})

	t.Run("steady_state_zero_allocs", func(t *testing.T) {
		sr, _, _ := newTestStallReader(t.Context(), noopReadCloser{}, time.Minute, time.Minute)
		defer sr.Close()
		buf := make([]byte, 16<<10)
		if _, err := sr.Read(buf); err != nil {
			t.Fatalf("warmup Read() err = %v", err)
		}
		if allocs := testing.AllocsPerRun(200, func() {
			if _, err := sr.Read(buf); err != nil {
				t.Fatalf("Read() err = %v", err)
			}
		}); allocs != 0 {
			t.Errorf("AllocsPerRun(Read) = %v, want 0", allocs)
		}
	})
}

func TestStallReaderMultiplierAndBounds(t *testing.T) {
	t.Run("early_warning_band_then_stall", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := t.Context()
			reqCtx, cancel := context.WithCancelCause(ctx)
			delay := newDynamicDelay(0.99, 5.0, 100*time.Millisecond, 10*time.Millisecond, 10*time.Second)
			initial := delay.getValue()
			blockNext := false
			body := &funcReadCloser{readFn: func(p []byte) (int, error) {
				if blockNext {
					<-reqCtx.Done()
					return 0, reqCtx.Err()
				}
				time.Sleep(time.Duration(float64(delay.getValue()) * 1.6))
				return len(p), nil
			}}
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
				t.Fatalf("delay after slow blocks = %v, want > %v", adapted, initial)
			}

			blockNext = true
			start := time.Now()
			_, err := sr.Read(buf)
			if _, ok := err.(readStallTimeoutError); !ok {
				t.Fatalf("stalled Read() err = %T (%v), want readStallTimeoutError", err, err)
			}
			if got := context.Cause(reqCtx); !errors.Is(got, errReadStallTimeout) {
				t.Errorf("context.Cause(reqCtx) = %v, want %v", got, errReadStallTimeout)
			}
			if elapsed, want := time.Since(start), 3*adapted; elapsed != want {
				t.Errorf("stall elapsed = %v, want %v", elapsed, want)
			}
			afterStall := delay.getValue()
			if afterStall <= adapted {
				t.Errorf("delay after stall = %v, want > %v", afterStall, adapted)
			}
			if _, err := sr.Read(buf); !errors.Is(err, errReadStallTimeout) || delay.getValue() != afterStall {
				t.Errorf("repeat Read() = (%v, delay=%v), want (%v, %v)", err, delay.getValue(), errReadStallTimeout, afterStall)
			}
		})
	})

	t.Run("abort_timeout_clamping_and_overflow", func(t *testing.T) {
		for _, tc := range []struct {
			name          string
			maxAbort, p99 time.Duration
			want          time.Duration
		}{
			{name: "zero_p99", maxAbort: 0, p99: 0, want: 0},
			{name: "negative_p99", maxAbort: time.Second, p99: -time.Second, want: 0},
			{name: "uncapped", maxAbort: 0, p99: 100 * time.Millisecond, want: 300 * time.Millisecond},
			{name: "negative_uncapped", maxAbort: -time.Second, p99: 100 * time.Millisecond, want: 300 * time.Millisecond},
			{name: "below_max_abort", maxAbort: 10, p99: 3, want: 9},
			{name: "clamped_to_max_abort", maxAbort: 250 * time.Millisecond, p99: 100 * time.Millisecond, want: 250 * time.Millisecond},
			{name: "overflow_clamped", maxAbort: 5 * time.Second, p99: math.MaxInt64, want: 5 * time.Second},
			{name: "overflow_saturated", maxAbort: 0, p99: math.MaxInt64/3 + 1, want: math.MaxInt64},
		} {
			t.Run(tc.name, func(t *testing.T) {
				sr := newStallReader(t.Context(), noopReadCloser{}, func(error) {}, newDynamicDelay(0.99, 1.5, time.Second, time.Second, time.Minute), tc.maxAbort)
				if got := sr.abortTimeout(tc.p99); got != tc.want {
					t.Errorf("abortTimeout(%v) = %v, want %v", tc.p99, got, tc.want)
				}
			})
		}
	})

	t.Run("non_positive_p99_skips_stall_check", func(t *testing.T) {
		ctx := t.Context()
		_, cancel := context.WithCancelCause(ctx)
		delay := newDynamicDelay(0.99, 1.5, -time.Second, -time.Second, time.Second)
		calls := 0
		body := &funcReadCloser{readFn: func(p []byte) (int, error) { calls++; return len(p), nil }}
		sr := newStallReader(ctx, body, cancel, delay, 0)
		defer sr.Close()

		if n, err := sr.Read(make([]byte, 8)); err != nil || n != 8 {
			t.Fatalf("Read() = (%d, %v), want (8, nil)", n, err)
		}
		if tm, _, stalled := timerState(sr); calls != 1 || tm != nil || stalled {
			t.Errorf("calls=%d timer=%v stalled=%v, want 1, nil, false", calls, tm, stalled)
		}
	})
}

func TestStallReaderTimerLifecycleAndTrickle(t *testing.T) {
	t.Run("early_timer_rearms_to_later_deadline", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var (
				sr          *stallReader
				reqCtx      context.Context
				firstFireAt time.Time
				calls       int
			)
			body := &funcReadCloser{readFn: func(p []byte) (int, error) {
				calls++
				switch calls {
				case 1:
					return 1, nil
				case 2:
					// Confirm Read 2 kept firstFireAt so onTimer performs the re-arm.
					if _, fireAt, _ := timerState(sr); !fireAt.Equal(firstFireAt) {
						t.Errorf("Read 2 entry fireAt = %v, want unchanged %v", fireAt, firstFireAt)
					}
					// Active at t=300ms (initial fireAt), finishes at t=400ms (before t=500ms).
					time.Sleep(200 * time.Millisecond)
					return 1, nil
				default:
					<-reqCtx.Done()
					return 0, reqCtx.Err()
				}
			}}
			sr, reqCtx, _ = newTestStallReader(t.Context(), body, 100*time.Millisecond, 100*time.Millisecond)
			sr.blockSize = 64
			defer sr.Close()

			buf := make([]byte, 1)
			if _, err := sr.Read(buf); err != nil {
				t.Fatalf("Read 1 err = %v", err)
			}
			var firstTimer *time.Timer
			firstTimer, firstFireAt, _ = timerState(sr)
			time.Sleep(200 * time.Millisecond)
			read2Start := time.Now()
			if _, err := sr.Read(buf); err != nil {
				t.Fatalf("Read 2 err = %v", err)
			}
			wantFireAt := read2Start.Add(300 * time.Millisecond)
			if tm, fireAt, _ := timerState(sr); reqCtx.Err() != nil || tm != firstTimer || !fireAt.Equal(wantFireAt) {
				t.Fatalf("after Read 2: err=%v same=%v fireAt=%v, want nil, true, %v", reqCtx.Err(), tm == firstTimer, fireAt, wantFireAt)
			}

			read3Start := time.Now()
			if _, err := sr.Read(buf); !errors.Is(err, errReadStallTimeout) {
				t.Fatalf("Read 3 err = %v, want %v", err, errReadStallTimeout)
			}
			if elapsed := time.Since(read3Start); elapsed != 100*time.Millisecond {
				t.Errorf("Read 3 elapsed = %v, want 100ms", elapsed)
			}
		})
	})

	t.Run("shrinking_deadline_across_block", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := t.Context()
			reqCtx, cancel := context.WithCancelCause(ctx)
			delay := newDynamicDelay(0.5, 1.0, 200*time.Millisecond, 50*time.Millisecond, time.Second)
			calls := 0
			body := &funcReadCloser{readFn: func(p []byte) (int, error) {
				calls++
				if calls == 1 {
					return len(p), nil
				}
				<-reqCtx.Done()
				return 0, reqCtx.Err()
			}}
			sr := newStallReader(ctx, body, cancel, delay, 0)
			sr.blockSize = 64
			defer sr.Close()

			buf := make([]byte, 64)
			if _, err := sr.Read(buf); err != nil {
				t.Fatalf("Read 1 err = %v", err)
			}
			_, firstFireAt, _ := timerState(sr)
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

	t.Run("cumulative_trickle_and_block_cap", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var reqCtx context.Context
			var seenLens []int
			body := &funcReadCloser{readFn: func(p []byte) (int, error) {
				seenLens = append(seenLens, len(p))
				if len(seenLens) <= 2 {
					time.Sleep(100 * time.Millisecond)
					return 1, nil
				}
				<-reqCtx.Done()
				return 0, reqCtx.Err()
			}}
			sr, rc, delay := newTestStallReader(t.Context(), body, 100*time.Millisecond, 10*time.Millisecond)
			reqCtx = rc
			sr.blockSize = 10
			initial := delay.getValue()
			defer sr.Close()

			buf := make([]byte, 32)
			start := time.Now()
			if n, err := sr.Read(buf); err != nil || n != 1 {
				t.Fatalf("Read 1 = (%d, %v), want (1, nil)", n, err)
			}
			// Mutate delay mid-block; the active block must keep its snapshotted 300ms timeout.
			delay.increase()
			if n, err := sr.Read(buf); err != nil || n != 1 {
				t.Fatalf("Read 2 = (%d, %v), want (1, nil)", n, err)
			}
			if _, err := sr.Read(buf); !errors.Is(err, errReadStallTimeout) {
				t.Fatalf("Read 3 err = %v, want %v", err, errReadStallTimeout)
			}
			if elapsed := time.Since(start); elapsed != 300*time.Millisecond {
				t.Errorf("total elapsed = %v, want snapshotted 300ms", elapsed)
			}
			if !slices.Equal(seenLens, []int{10, 9, 8}) {
				t.Errorf("seen buffer lengths = %v, want [10 9 8]", seenLens)
			}
			if delay.getValue() <= initial {
				t.Errorf("delay = %v, want > %v", delay.getValue(), initial)
			}
		})
	})

	t.Run("exhausted_budget_stalls_without_body_read", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			calls := 0
			body := &funcReadCloser{readFn: func([]byte) (int, error) { calls++; return 1, nil }}
			sr, reqCtx, delay := newTestStallReader(t.Context(), body, 100*time.Millisecond, 10*time.Millisecond)
			initial := delay.getValue()
			defer sr.Close()

			now := time.Now()
			sr.blockTimeout, sr.timeSpentInBlock = 300*time.Millisecond, 300*time.Millisecond
			sr.mu.Lock()
			sr.armLocked(now, now.Add(time.Second))
			sr.mu.Unlock()
			if _, err := sr.Read(make([]byte, 8)); !errors.Is(err, errReadStallTimeout) {
				t.Fatalf("Read() err = %v, want %v", err, errReadStallTimeout)
			}
			if calls != 0 {
				t.Errorf("body.Read calls = %d, want 0", calls)
			}
			if _, fireAt, stalled := timerState(sr); !fireAt.IsZero() || !stalled {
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
			var reads int
			body := &funcReadCloser{readFn: func([]byte) (int, error) {
				reads++
				<-reqCtx.Done()
				return 3, io.EOF
			}}
			sr, rc, delay := newTestStallReader(t.Context(), body, 50*time.Millisecond, 10*time.Millisecond)
			reqCtx = rc
			initial := delay.getValue()
			defer sr.Close()

			if n, err := sr.Read(make([]byte, 8)); n != 3 || err != io.EOF {
				t.Fatalf("Read() = (%d, %v), want (3, io.EOF)", n, err)
			}
			if _, fireAt, stalled := timerState(sr); stalled || !fireAt.IsZero() || delay.getValue() != initial {
				t.Errorf("stalled=%v fireAt=%v delay=%v, want false, zero, %v", stalled, fireAt, delay.getValue(), initial)
			}
			if n, err := sr.Read(make([]byte, 8)); n != 0 || err != io.EOF || reads != 1 {
				t.Errorf("second Read() = (%d, %v, reads=%d), want (0, io.EOF, 1)", n, err, reads)
			}
		})
	})

	t.Run("closed_wins_over_stalled", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			readErr error
		}{
			{name: "eof", readErr: io.EOF},
			{name: "non_eof", readErr: context.Canceled},
		} {
			t.Run(tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					var reqCtx context.Context
					var sr *stallReader
					body := &funcReadCloser{readFn: func([]byte) (int, error) {
						<-reqCtx.Done()
						_ = sr.Close()
						return 0, tc.readErr
					}}
					var delay *dynamicDelay
					sr, reqCtx, delay = newTestStallReader(t.Context(), body, 50*time.Millisecond, 10*time.Millisecond)
					initial := delay.getValue()

					if n, err := sr.Read(make([]byte, 8)); n != 0 || err != tc.readErr {
						t.Fatalf("Read() = (%d, %v), want (0, %v)", n, err, tc.readErr)
					}
					if sr.eof || sr.stallReported || delay.getValue() != initial {
						t.Errorf("eof=%v stallReported=%v delay=%v, want false, false, %v", sr.eof, sr.stallReported, delay.getValue(), initial)
					}
					if n, err := sr.Read(make([]byte, 8)); n != 0 || !errors.Is(err, io.ErrClosedPipe) {
						t.Errorf("Read() after Close = (%d, %v), want (0, io.ErrClosedPipe)", n, err)
					}
				})
			})
		}
	})

	t.Run("on_timer_with_canceled_parent_ctx", func(t *testing.T) {
		ctx, cancelCaller := context.WithCancel(t.Context())
		rec := &closeCancelRecorder{}
		delay := newDynamicDelay(0.99, 1.5, 100*time.Millisecond, 100*time.Millisecond, time.Second)
		sr := newStallReader(ctx, noopReadCloser{}, rec.wrapCancel(nil), delay, 0)
		now := time.Now()
		sr.timerFireAt, sr.activeDeadline = now, now
		cancelCaller()

		sr.onTimer()
		if _, fireAt, stalled := timerState(sr); stalled || !fireAt.IsZero() {
			t.Errorf("after onTimer: stalled=%v fireAt=%v, want false, zero", stalled, fireAt)
		}
		if !slices.Equal(rec.cancelCauses, []error{nil}) {
			t.Errorf("cancelCauses = %v, want [nil]", rec.cancelCauses)
		}
	})

	t.Run("caller_cancel_wins_over_stall_and_mid_read", func(t *testing.T) {
		for _, tc := range []struct {
			name          string
			waitForStall  bool
			bodyReturnErr error
		}{
			{name: "after_stall_timer", waitForStall: true},
			{name: "before_stall_timer", bodyReturnErr: io.ErrUnexpectedEOF},
		} {
			t.Run(tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					ctx, cancelCaller := context.WithCancel(t.Context())
					var reqCtx context.Context
					body := &funcReadCloser{readFn: func([]byte) (int, error) {
						if tc.waitForStall {
							<-reqCtx.Done()
							cancelCaller()
							return 0, reqCtx.Err()
						}
						cancelCaller()
						return 0, tc.bodyReturnErr
					}}
					sr, rc, delay := newTestStallReader(ctx, body, 50*time.Millisecond, 10*time.Millisecond)
					reqCtx = rc
					initial := delay.getValue()
					defer sr.Close()

					if _, err := sr.Read(make([]byte, 8)); !errors.Is(err, context.Canceled) || errors.Is(err, errReadStallTimeout) {
						t.Fatalf("Read() err = %v, want context.Canceled", err)
					}
					if _, fireAt, stalled := timerState(sr); stalled || !fireAt.IsZero() || delay.getValue() != initial {
						t.Errorf("stalled=%v fireAt=%v delay=%v, want false, zero, %v", stalled, fireAt, delay.getValue(), initial)
					}
				})
			})
		}
	})

	t.Run("concurrent_close_during_read", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			started, unblock := make(chan struct{}), make(chan struct{})
			body := &funcReadCloser{
				readFn:  func([]byte) (int, error) { close(started); <-unblock; return 0, io.EOF },
				closeFn: func() error { close(unblock); return nil },
			}
			sr, _, delay := newTestStallReader(t.Context(), body, 100*time.Millisecond, 10*time.Millisecond)
			initial := delay.getValue()
			errCh := make(chan error, 1)
			go func() { _, err := sr.Read(make([]byte, 8)); errCh <- err }()
			<-started
			if err := sr.Close(); err != nil {
				t.Fatalf("Close() err = %v", err)
			}
			if err := <-errCh; err != io.EOF {
				t.Errorf("Read() err = %v, want io.EOF", err)
			}
			if _, err := sr.Read(make([]byte, 8)); !errors.Is(err, io.ErrClosedPipe) {
				t.Errorf("next Read() err = %v, want io.ErrClosedPipe", err)
			}
			if _, _, stalled := timerState(sr); stalled || delay.getValue() != initial {
				t.Errorf("stalled=%v delay=%v, want false and %v", stalled, delay.getValue(), initial)
			}
		})
	})

	t.Run("close_orders_cancel_caches_error_and_blocks_read", func(t *testing.T) {
		errClose := errors.New("close failed")
		rec := &closeCancelRecorder{closeErr: errClose}
		closeCalls := 0
		body := &funcReadCloser{
			readFn:  func([]byte) (int, error) { return 1, nil },
			closeFn: func() error { closeCalls++; return rec.closeFn() },
		}
		ctx := t.Context()
		_, cancelReq := context.WithCancelCause(ctx)
		delay := newDynamicDelay(0.99, 1.5, time.Minute, time.Minute, time.Hour)
		sr := newStallReader(ctx, body, rec.wrapCancel(cancelReq), delay, 0)
		initial := delay.getValue()
		if _, err := sr.Read(make([]byte, 1)); err != nil {
			t.Fatalf("Read() err = %v", err)
		}
		for range 2 {
			if err := sr.Close(); !errors.Is(err, errClose) {
				t.Fatalf("Close() err = %v, want %v", err, errClose)
			}
		}
		if closeCalls != 1 || !slices.Equal(rec.events, []string{"close", "cancel"}) || !slices.Equal(rec.cancelCauses, []error{nil}) {
			t.Errorf("closeCalls=%d events=%v causes=%v", closeCalls, rec.events, rec.cancelCauses)
		}
		if tm, fireAt, _ := timerState(sr); tm != nil || !fireAt.IsZero() {
			t.Errorf("timer after Close = (%v, %v), want (nil, zero)", tm, fireAt)
		}
		// Exhaust the block budget to prove s.closed takes precedence over remTime <= 0.
		sr.timeSpentInBlock = sr.blockTimeout
		if _, err := sr.Read(make([]byte, 1)); !errors.Is(err, io.ErrClosedPipe) {
			t.Errorf("Read() after Close err = %v, want io.ErrClosedPipe", err)
		}
		if got := delay.getValue(); got != initial {
			t.Errorf("delay after closed Read = %v, want unchanged %v", got, initial)
		}
	})

	t.Run("concurrent_close_and_on_timer", func(t *testing.T) {
		for i := range 50 {
			var closes atomic.Int32
			body := &funcReadCloser{
				readFn:  func([]byte) (int, error) { return 0, io.EOF },
				closeFn: func() error { closes.Add(1); return nil },
			}
			sr, _, _ := newTestStallReader(t.Context(), body, time.Millisecond, time.Millisecond)
			now := time.Now()
			sr.mu.Lock()
			if i%2 == 0 {
				sr.activeDeadline = now
			} else {
				sr.activeDeadline = now.Add(time.Hour)
			}
			sr.armLocked(now, now.Add(time.Hour))
			sr.mu.Unlock()

			var wg sync.WaitGroup
			wg.Add(2)
			go func() { defer wg.Done(); _ = sr.Close() }()
			go func() { defer wg.Done(); sr.onTimer() }()
			wg.Wait()
			if closes.Load() != 1 {
				t.Fatalf("body.Close calls = %d, want 1", closes.Load())
			}
		}
	})
}

func TestStallReaderEOFDelayAndWrapping(t *testing.T) {
	// blockSize=100, p99=200ms: abort stays 600ms and only p99Target scales (100ms for 50 bytes).
	for _, tc := range []struct {
		name    string
		bytes   int
		sleep   time.Duration
		wantCmp int
	}{
		{name: "fast_short_block_decays", bytes: 50, sleep: 80 * time.Millisecond, wantCmp: -1},
		{name: "threshold_short_block_decays", bytes: 12, sleep: 0, wantCmp: -1},
		{name: "tiny_short_block_unchanged", bytes: 11, sleep: 0, wantCmp: 0},
		{name: "slow_short_block_unchanged", bytes: 50, sleep: 150 * time.Millisecond, wantCmp: 0},
		{name: "zero_byte_eof_unchanged", bytes: 0, sleep: 0, wantCmp: 0},
		{name: "slow_full_block_increases", bytes: 100, sleep: 250 * time.Millisecond, wantCmp: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				_, cancel := context.WithCancelCause(ctx)
				delay := newDynamicDelay(0.5, 1.0, 200*time.Millisecond, 10*time.Millisecond, time.Second)
				initial := delay.getValue()
				body := &funcReadCloser{readFn: func([]byte) (int, error) { time.Sleep(tc.sleep); return tc.bytes, io.EOF }}
				sr := newStallReader(ctx, body, cancel, delay, 0)
				sr.blockSize = 100
				defer sr.Close()

				if _, err := sr.Read(make([]byte, 100)); err != io.EOF {
					t.Fatalf("Read() err = %v, want io.EOF", err)
				}
				if _, fireAt, _ := timerState(sr); !fireAt.IsZero() {
					t.Errorf("fireAt after clean EOF = %v, want zero", fireAt)
				}
				if got := cmp.Compare(delay.getValue(), initial); got != tc.wantCmp {
					t.Errorf("cmp(delay=%v, initial=%v) = %d, want %d", delay.getValue(), initial, got, tc.wantCmp)
				}
			})
		})
	}

	t.Run("wrapped_eof_is_not_clean_eof", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := t.Context()
			_, cancel := context.WithCancelCause(ctx)
			delay := newDynamicDelay(0.5, 1.0, 200*time.Millisecond, 10*time.Millisecond, time.Second)
			initial := delay.getValue()
			wrapped := &url.Error{Op: "Get", URL: "https://storage.googleapis.com/b/o", Err: io.EOF}
			calls := 0
			body := &funcReadCloser{readFn: func([]byte) (int, error) { calls++; return 50, wrapped }}
			sr := newStallReader(ctx, body, cancel, delay, 0)
			sr.blockSize = 100
			defer sr.Close()

			if _, err := sr.Read(make([]byte, 100)); err != wrapped || sr.eof || delay.getValue() != initial {
				t.Fatalf("Read 1: err=%v eof=%v delay=%v, want %v, false, %v", err, sr.eof, delay.getValue(), wrapped, initial)
			}
			if _, fireAt, _ := timerState(sr); !fireAt.IsZero() {
				t.Errorf("fireAt after non-EOF error = %v, want zero", fireAt)
			}
			if _, err := sr.Read(make([]byte, 100)); err != wrapped || calls != 2 {
				t.Errorf("Read 2 = (%v, calls=%d), want (%v, 2)", err, calls, wrapped)
			}
		})
	})
}

func TestStallReaderDrainEOF(t *testing.T) {
	// blockSize=100, p99=200ms -> 50-byte scaled target is 100ms.
	for _, tc := range []struct {
		name                  string
		readSleep, drainSleep time.Duration
		wantCmp               int
	}{
		{name: "clean_fast_drain_decays", wantCmp: -1},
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
				if !slices.Equal(rec.events, []string{"close", "cancel"}) || !slices.Equal(rec.cancelCauses, []error{nil}) {
					t.Errorf("events=%v causes=%v, want [close cancel] and [nil]", rec.events, rec.cancelCauses)
				}
				if _, err := sr.Read(make([]byte, 1)); err != io.EOF {
					t.Errorf("Read() after clean drainEOF err = %v, want io.EOF", err)
				}
			})
		})
	}

	for _, tc := range []struct {
		name             string
		p99, wantElapsed time.Duration
	}{
		{name: "stalled_uses_default_drain_timeout", p99: time.Second, wantElapsed: defaultStreamDrainTimeout},
		{name: "stalled_uses_smaller_abort_timeout", p99: 20 * time.Millisecond, wantElapsed: 60 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var reqCtx context.Context
				calls := 0
				body := &funcReadCloser{readFn: func([]byte) (int, error) {
					calls++
					if calls == 1 {
						return 1, nil
					}
					<-reqCtx.Done()
					return 0, reqCtx.Err()
				}}
				sr, rc, delay := newTestStallReader(t.Context(), body, tc.p99, 10*time.Millisecond)
				reqCtx = rc
				sr.blockSize = 100
				initial := delay.getValue()
				defer sr.Close()

				if _, err := sr.Read(make([]byte, 1)); err != nil {
					t.Fatalf("Read() err = %v", err)
				}
				start := time.Now()
				sr.drainEOF()
				if elapsed := time.Since(start); elapsed != tc.wantElapsed {
					t.Errorf("drainEOF elapsed = %v, want %v", elapsed, tc.wantElapsed)
				}
				if got := context.Cause(reqCtx); !errors.Is(got, errStreamDrainTimeout) || errors.Is(got, errReadStallTimeout) {
					t.Errorf("context.Cause(reqCtx) = %v, want %v (not errReadStallTimeout)", got, errStreamDrainTimeout)
				}
				if got := reqCtx.Err(); !errors.Is(got, context.Canceled) {
					t.Errorf("reqCtx.Err() = %v, want context.Canceled", got)
				}
				if delay.getValue() != initial {
					t.Errorf("delay = %v, want unchanged %v", delay.getValue(), initial)
				}
				if _, err := sr.Read(make([]byte, 1)); !errors.Is(err, io.ErrClosedPipe) {
					t.Errorf("Read() after timed-out drainEOF err = %v, want io.ErrClosedPipe", err)
				}
			})
		})
	}

	t.Run("early_exits", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			setup       func(*stallReader, context.CancelFunc)
			wantCloses  int
			wantReadErr error
		}{
			{name: "already_eof", setup: func(sr *stallReader, _ context.CancelFunc) { sr.eof = true }, wantCloses: 0, wantReadErr: io.EOF},
			{name: "already_closed", setup: func(sr *stallReader, _ context.CancelFunc) { _ = sr.Close() }, wantCloses: 1, wantReadErr: io.ErrClosedPipe},
			{name: "already_stalled", setup: func(sr *stallReader, _ context.CancelFunc) { sr.stalled, sr.stallReported = true, true }, wantCloses: 1, wantReadErr: errReadStallTimeout},
			{name: "canceled_ctx", setup: func(_ *stallReader, cancel context.CancelFunc) { cancel() }, wantCloses: 1, wantReadErr: context.Canceled},
		} {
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
					t.Errorf("Read() err = %v, want %v", err, tc.wantReadErr)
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
			{name: "trailing_byte_with_eof", n: 1, err: io.EOF, wantReads: 1},
			{name: "wrapped_eof", n: 0, err: &url.Error{Op: "Get", Err: io.EOF}, wantReads: 1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				readCalls := 0
				body := &funcReadCloser{readFn: func([]byte) (int, error) { readCalls++; return tc.n, tc.err }}
				sr, _, _ := newTestStallReader(t.Context(), body, time.Minute, time.Minute)
				sr.drainEOF()
				if readCalls != tc.wantReads {
					t.Errorf("readCalls = %d, want %d", readCalls, tc.wantReads)
				}
				if _, err := sr.Read(make([]byte, 1)); !errors.Is(err, io.ErrClosedPipe) {
					t.Errorf("Read() err = %v, want io.ErrClosedPipe", err)
				}
			})
		}
	})
}

func TestStallReaderEdgeCases(t *testing.T) {
	t.Run("zero_len_buffer_and_latched_eof", func(t *testing.T) {
		calls := 0
		var nextErr error
		body := &funcReadCloser{readFn: func(p []byte) (int, error) {
			calls++
			if len(p) > 0 {
				return 1, nil
			}
			return 0, nextErr
		}}
		sr, _, _ := newTestStallReader(t.Context(), body, time.Minute, time.Minute)
		defer sr.Close()

		if n, err := sr.Read(nil); n != 0 || err != nil {
			t.Errorf("Read(nil) = (%d, %v), want (0, nil)", n, err)
		}
		if tm, _, _ := timerState(sr); calls != 1 || tm != nil {
			t.Errorf("calls=%d timer=%v, want 1 and nil", calls, tm)
		}
		if _, err := sr.Read(make([]byte, 1)); err != nil {
			t.Fatalf("Read(1) err = %v", err)
		}
		nextErr = io.EOF
		if _, err := sr.Read(nil); err != io.EOF {
			t.Fatalf("Read(nil) EOF err = %v, want io.EOF", err)
		}
		if _, fireAt, _ := timerState(sr); !fireAt.IsZero() {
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
		sr, _, _ := newTestStallReader(ctx, &funcReadCloser{readFn: func([]byte) (int, error) { calls++; return 1, nil }}, 100*time.Millisecond, 10*time.Millisecond)
		if _, err := sr.Read(make([]byte, 8)); !errors.Is(err, context.Canceled) || calls != 0 {
			t.Errorf("Read() = (%v, calls=%d), want (context.Canceled, 0)", err, calls)
		}
	})

	t.Run("read_untimed_non_eof_error", func(t *testing.T) {
		for _, tc := range []struct {
			name         string
			cancelInRead bool
			wantErr      error
		}{
			{name: "live_ctx", wantErr: io.ErrUnexpectedEOF},
			{name: "canceled_ctx_in_read", cancelInRead: true, wantErr: context.Canceled},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ctx, cancelCaller := context.WithCancel(t.Context())
				defer cancelCaller()
				body := &funcReadCloser{readFn: func(p []byte) (int, error) {
					if len(p) > 0 {
						return 1, nil
					}
					if tc.cancelInRead {
						cancelCaller()
					}
					return 0, io.ErrUnexpectedEOF
				}}
				sr, _, _ := newTestStallReader(ctx, body, time.Minute, time.Minute)
				defer sr.Close()

				// Arm the timer first so readUntimed's stopTimer path is verified too.
				if _, err := sr.Read(make([]byte, 1)); err != nil {
					t.Fatalf("Read(1) err = %v", err)
				}
				if _, err := sr.Read(nil); !errors.Is(err, tc.wantErr) {
					t.Fatalf("Read(nil) err = %v, want %v", err, tc.wantErr)
				}
				if _, fireAt, _ := timerState(sr); !fireAt.IsZero() {
					t.Errorf("fireAt after readUntimed error = %v, want zero", fireAt)
				}
			})
		}
	})

	t.Run("on_stall_callback", func(t *testing.T) {
		t.Run("stall_fires_once", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var reqCtx context.Context
				body := &funcReadCloser{readFn: func([]byte) (int, error) {
					<-reqCtx.Done()
					return 0, reqCtx.Err()
				}}
				sr, rc, _ := newTestStallReader(t.Context(), body, 50*time.Millisecond, 10*time.Millisecond)
				reqCtx = rc
				defer sr.Close()

				var recorded []time.Duration
				sr.onStall = func(d time.Duration) { recorded = append(recorded, d) }

				if _, err := sr.Read(make([]byte, 8)); !errors.Is(err, errReadStallTimeout) {
					t.Fatalf("first Read() err = %v, want %v", err, errReadStallTimeout)
				}
				// Repeat Read after stallReported must not fire onStall again.
				if _, err := sr.Read(make([]byte, 8)); !errors.Is(err, errReadStallTimeout) {
					t.Fatalf("repeat Read() err = %v, want %v", err, errReadStallTimeout)
				}
				want := []time.Duration{50 * time.Millisecond * defaultStallTimeoutMultiplier}
				if !slices.Equal(recorded, want) {
					t.Errorf("onStall durations = %v, want %v", recorded, want)
				}
			})
		})

		t.Run("caller_cancel_skipped", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancelCaller := context.WithCancel(t.Context())
				var reqCtx context.Context
				body := &funcReadCloser{readFn: func([]byte) (int, error) {
					<-reqCtx.Done()
					cancelCaller()
					return 0, reqCtx.Err()
				}}
				sr, rc, _ := newTestStallReader(ctx, body, 50*time.Millisecond, 10*time.Millisecond)
				reqCtx = rc
				defer sr.Close()

				called := false
				sr.onStall = func(time.Duration) { called = true }
				if _, err := sr.Read(make([]byte, 8)); !errors.Is(err, context.Canceled) {
					t.Fatalf("Read() err = %v, want context.Canceled", err)
				}
				if called {
					t.Error("onStall called on caller cancellation, want false")
				}
			})
		})

		t.Run("drain_timeout_skipped", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var reqCtx context.Context
				calls := 0
				body := &funcReadCloser{readFn: func([]byte) (int, error) {
					calls++
					if calls == 1 {
						return 4, nil
					}
					<-reqCtx.Done()
					return 0, reqCtx.Err()
				}}
				sr, rc, _ := newTestStallReader(t.Context(), body, time.Second, 10*time.Millisecond)
				reqCtx = rc
				defer sr.Close()

				called := false
				sr.onStall = func(time.Duration) { called = true }
				if _, err := sr.Read(make([]byte, 4)); err != nil {
					t.Fatalf("Read() err = %v, want nil", err)
				}
				sr.drainEOF()
				if called {
					t.Error("onStall called on drainEOF timeout, want false")
				}
			})
		})
	})

	t.Run("complete_short_block", func(t *testing.T) {
		t.Run("fast_decays_once", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// Fast short read decays once, stops the lazy timer, and does not
				// double-decay when drainEOF later observes io.EOF.
				calls := 0
				body := &funcReadCloser{readFn: func([]byte) (int, error) {
					calls++
					if calls == 1 {
						return 50, nil
					}
					return 0, io.EOF
				}}
				sr, _, delay := newTestStallReader(t.Context(), body, 200*time.Millisecond, 10*time.Millisecond)
				sr.blockSize = 100
				defer sr.Close()

				initial := delay.getValue()
				if n, err := sr.Read(make([]byte, 50)); err != nil || n != 50 {
					t.Fatalf("Read() = (%d, %v), want (50, nil)", n, err)
				}
				sr.completeShortBlock()
				afterComplete := delay.getValue()
				if afterComplete >= initial {
					t.Fatalf("delay after completeShortBlock = %v, want < %v", afterComplete, initial)
				}
				if _, fireAt, _ := timerState(sr); !fireAt.IsZero() {
					t.Errorf("timerFireAt after completeShortBlock = %v, want zero", fireAt)
				}
				sr.drainEOF()
				if afterDrain := delay.getValue(); afterDrain != afterComplete {
					t.Errorf("delay after drainEOF = %v, want unchanged %v (no double-decay)", afterDrain, afterComplete)
				}
			})
		})

		t.Run("slow_unchanged", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// Slow short read (exceeding scaled p99 target) does not decay.
				body := &funcReadCloser{readFn: func([]byte) (int, error) {
					time.Sleep(150 * time.Millisecond)
					return 50, nil
				}}
				sr, _, delay := newTestStallReader(t.Context(), body, 200*time.Millisecond, 10*time.Millisecond)
				sr.blockSize = 100
				defer sr.Close()

				initial := delay.getValue()
				if n, err := sr.Read(make([]byte, 50)); err != nil || n != 50 {
					t.Fatalf("Read() = (%d, %v), want (50, nil)", n, err)
				}
				sr.completeShortBlock()
				if got := delay.getValue(); got != initial {
					t.Errorf("delay after slow completeShortBlock = %v, want unchanged %v", got, initial)
				}
			})
		})

		// Guard checks: completeShortBlock is a no-op once eof, stallReported,
		// closed, or stalled is set (including after drainEOF's early exit).
		for _, tc := range []struct {
			name          string
			eof           bool
			stallReported bool
			closed        bool
			stalled       bool
		}{
			{name: "already_eof", eof: true},
			{name: "already_stall_reported", stallReported: true},
			{name: "already_closed", closed: true},
			{name: "already_stalled", stalled: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				sr, _, delay := newTestStallReader(t.Context(), noopReadCloser{}, 200*time.Millisecond, 10*time.Millisecond)
				sr.blockSize = 100
				sr.blockTimeout = 600 * time.Millisecond
				sr.p99Target = 200 * time.Millisecond
				sr.bytesInBlock = 50
				sr.eof = tc.eof
				sr.stallReported = tc.stallReported
				sr.closed = tc.closed
				sr.stalled = tc.stalled
				defer sr.Close()

				initial := delay.getValue()
				sr.completeShortBlock()
				if got := delay.getValue(); got != initial {
					t.Errorf("delay = %v, want unchanged %v", got, initial)
				}
			})
		}

		t.Run("after_canceled_drain_early_exit_unchanged", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancelCaller := context.WithCancel(t.Context())
				body := &funcReadCloser{readFn: func([]byte) (int, error) { return 50, nil }}
				sr, _, delay := newTestStallReader(ctx, body, 200*time.Millisecond, 10*time.Millisecond)
				sr.blockSize = 100
				defer sr.Close()

				initial := delay.getValue()
				if n, err := sr.Read(make([]byte, 50)); err != nil || n != 50 {
					t.Fatalf("Read() = (%d, %v), want (50, nil)", n, err)
				}
				cancelCaller()
				sr.drainEOF()
				sr.completeShortBlock()
				if got := delay.getValue(); got != initial {
					t.Errorf("delay after canceled drainEOF + completeShortBlock = %v, want unchanged %v", got, initial)
				}
			})
		})
	})
}
