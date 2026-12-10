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
	"context"
	"errors"
	"io"
	"slices"
	"testing"
	"time"

	sppb "cloud.google.com/go/spanner/apiv1/spannerpb"
	"github.com/googleapis/gax-go/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
	proto3 "google.golang.org/protobuf/types/known/structpb"
)

type fakeRecvItem struct {
	prs *sppb.PartialResultSet
	err error
}

type fakeReceiver struct {
	ctx   context.Context
	items []fakeRecvItem
	idx   int
}

func (f *fakeReceiver) Context() context.Context { return f.ctx }

func (f *fakeReceiver) Recv() (*sppb.PartialResultSet, error) {
	if f.idx >= len(f.items) {
		return nil, io.EOF
	}
	item := f.items[f.idx]
	f.idx++
	return item.prs, item.err
}

func chunkPRS(val string, token string, last bool) *sppb.PartialResultSet {
	prs := &sppb.PartialResultSet{
		Values: []*proto3.Value{proto3.NewStringValue(val)},
		Last:   last,
	}
	if token != "" {
		prs.ResumeToken = []byte(token)
	}
	return prs
}

func TestResumableDecoderOnAttemptStartErrorSkipsOnAttemptEnd(t *testing.T) {
	t.Parallel()

	wantErr := status.Error(codes.FailedPrecondition, "closed")
	rpcCalled := false
	endCalled := false
	abortCalls := 0

	dec := NewResumableDecoder(context.Background(), func(context.Context, []byte, ...gax.CallOption) (Receiver, error) {
		rpcCalled = true
		return nil, nil
	}, Hooks{
		OnAttemptStart: func(ctx context.Context, _ uint32, _ []byte) (context.Context, []gax.CallOption, error) {
			return ctx, nil, wantErr
		},
		OnAttemptEnd: func(Receiver, error) { endCalled = true },
		OnAbort:      func([]ReceivedPartialResultSet, error) { abortCalls++ },
	})

	if dec.Next() {
		t.Fatalf("Next() unexpectedly returned true")
	}
	// Second Next() must remain idempotent and not invoke OnAbort twice.
	if dec.Next() {
		t.Fatalf("second Next() unexpectedly returned true")
	}
	if dec.LastErr() != wantErr {
		t.Fatalf("LastErr() mismatch\nGot:  %v\nWant: %v", dec.LastErr(), wantErr)
	}
	if rpcCalled {
		t.Fatalf("rpcCalled mismatch\nGot:  true\nWant: false")
	}
	if endCalled {
		t.Fatalf("OnAttemptEnd called mismatch\nGot:  true\nWant: false")
	}
	if abortCalls != 1 {
		t.Fatalf("OnAbort call count mismatch\nGot:  %d\nWant: 1", abortCalls)
	}
}

func TestResumableDecoderMaxUncheckpointedChunks(t *testing.T) {
	t.Parallel()

	t.Run("retries at limit and resets on new token", func(t *testing.T) {
		t.Parallel()

		attempts := 0
		var thirdAttemptToken []byte
		dec := NewResumableDecoder(context.Background(), func(ctx context.Context, rt []byte, _ ...gax.CallOption) (Receiver, error) {
			attempts++
			switch attempts {
			case 1:
				return &fakeReceiver{ctx: ctx, items: []fakeRecvItem{
					{prs: chunkPRS("a", "", false)},
					{prs: chunkPRS("b", "", false)},
					{err: status.Error(codes.Unavailable, "retryable at limit")},
				}}, nil
			case 2:
				return &fakeReceiver{ctx: ctx, items: []fakeRecvItem{
					{prs: chunkPRS("a", "", false)},
					{prs: chunkPRS("b", "tok1", false)},
					{prs: chunkPRS("c", "", false)},
					{prs: chunkPRS("d", "", false)},
					{err: status.Error(codes.Unavailable, "retryable after tok1 reset")},
				}}, nil
			default:
				thirdAttemptToken = append([]byte(nil), rt...)
				return &fakeReceiver{ctx: ctx, items: []fakeRecvItem{
					{prs: chunkPRS("c", "", false)},
					{prs: chunkPRS("d", "", false)},
					{prs: chunkPRS("e", "tok2", true)},
				}}, nil
			}
		}, Hooks{
			MaxUncheckpointedChunks: 2,
		})
		dec.sleep = func(context.Context, time.Duration) error { return nil }

		var got []string
		for dec.Next() {
			got = append(got, dec.Get().(*sppb.PartialResultSet).Values[0].GetStringValue())
		}
		if dec.LastErr() != nil {
			t.Fatalf("LastErr() unexpected error: %v", dec.LastErr())
		}
		if attempts != 3 {
			t.Fatalf("attempts mismatch\nGot:  %d\nWant: 3", attempts)
		}
		if string(thirdAttemptToken) != "tok1" {
			t.Fatalf("attempt 3 resume token mismatch\nGot:  %q\nWant: %q", string(thirdAttemptToken), "tok1")
		}
		want := []string{"a", "b", "c", "d", "e"}
		if !slices.Equal(got, want) {
			t.Fatalf("yielded items mismatch\nGot:  %v\nWant: %v", got, want)
		}
	})

	t.Run("stops retrying past limit", func(t *testing.T) {
		t.Parallel()

		attempts := 0
		dec := NewResumableDecoder(context.Background(), func(ctx context.Context, _ []byte, _ ...gax.CallOption) (Receiver, error) {
			attempts++
			return &fakeReceiver{ctx: ctx, items: []fakeRecvItem{
				{prs: chunkPRS("a", "", false)},
				{prs: chunkPRS("b", "", false)},
				{prs: chunkPRS("c", "", false)},
				{err: status.Error(codes.Unavailable, "too many uncheckpointed")},
			}}, nil
		}, Hooks{
			MaxUncheckpointedChunks: 2,
		})
		dec.sleep = func(context.Context, time.Duration) error { return nil }

		var got []string
		for dec.Next() {
			got = append(got, dec.Get().(*sppb.PartialResultSet).Values[0].GetStringValue())
		}
		if status.Code(dec.LastErr()) != codes.Unavailable {
			t.Fatalf("LastErr() code mismatch\nGot:  %v\nWant: %v", status.Code(dec.LastErr()), codes.Unavailable)
		}
		if attempts != 1 {
			t.Fatalf("attempts mismatch\nGot:  %d\nWant: 1", attempts)
		}
		want := []string{"a", "b", "c"}
		if !slices.Equal(got, want) {
			t.Fatalf("yielded items mismatch\nGot:  %v\nWant: %v", got, want)
		}
	})
}

func TestResumableDecoderRetryBudget(t *testing.T) {
	t.Parallel()

	t.Run("rejects server RetryInfo exceeding budget without sleeping", func(t *testing.T) {
		t.Parallel()

		retryErr := statusWithRetryDelay(t, codes.Unavailable, "overloaded", durationpb.New(30*time.Second))
		attempts := 0
		slept := false
		now := time.Unix(1000, 0)
		dec := NewResumableDecoder(context.Background(), func(context.Context, []byte, ...gax.CallOption) (Receiver, error) {
			attempts++
			return nil, retryErr
		}, Hooks{
			RetryBudget: time.Second,
		})
		dec.now = func() time.Time { return now }
		dec.sleep = func(context.Context, time.Duration) error {
			slept = true
			return nil
		}

		if dec.Next() {
			t.Fatalf("Next() unexpectedly returned true")
		}
		if attempts != 1 {
			t.Fatalf("attempts mismatch\nGot:  %d\nWant: 1", attempts)
		}
		if slept {
			t.Fatalf("slept mismatch\nGot:  true\nWant: false")
		}
		if status.Code(dec.LastErr()) != codes.Unavailable {
			t.Fatalf("LastErr() code mismatch\nGot:  %v\nWant: %v", status.Code(dec.LastErr()), codes.Unavailable)
		}
	})

	t.Run("stops retrying once elapsed budget is exhausted and resets on new token", func(t *testing.T) {
		t.Parallel()

		retryErr := statusWithRetryDelay(t, codes.Unavailable, "retry in 400ms", durationpb.New(400*time.Millisecond))
		now := time.Unix(1000, 0)
		attempts := 0
		var sleptTotal time.Duration
		dec := NewResumableDecoder(context.Background(), func(ctx context.Context, _ []byte, _ ...gax.CallOption) (Receiver, error) {
			attempts++
			switch attempts {
			case 1:
				return nil, retryErr
			case 2:
				// Succeed with a checkpointed chunk so the budget resets, then fail.
				return &fakeReceiver{ctx: ctx, items: []fakeRecvItem{
					{prs: chunkPRS("ok", "tok1", false)},
					{err: retryErr},
				}}, nil
			default:
				return nil, retryErr
			}
		}, Hooks{
			RetryBudget: 600 * time.Millisecond,
		})
		dec.now = func() time.Time { return now }
		dec.sleep = func(_ context.Context, d time.Duration) error {
			now = now.Add(d)
			sleptTotal += d
			return nil
		}

		var got []string
		for dec.Next() {
			got = append(got, dec.Get().(*sppb.PartialResultSet).Values[0].GetStringValue())
			// Advance clock after consuming checkpointed item before next failure.
			now = now.Add(time.Second)
		}
		if !slices.Equal(got, []string{"ok"}) {
			t.Fatalf("yielded items mismatch\nGot:  %v\nWant: [ok]", got)
		}
		if attempts != 3 {
			t.Fatalf("attempts mismatch\nGot:  %d\nWant: 3", attempts)
		}
		if sleptTotal != 800*time.Millisecond {
			t.Fatalf("sleptTotal mismatch\nGot:  %v\nWant: 800ms", sleptTotal)
		}
		if status.Code(dec.LastErr()) != codes.Unavailable {
			t.Fatalf("LastErr() code mismatch\nGot:  %v\nWant: %v", status.Code(dec.LastErr()), codes.Unavailable)
		}
	})
}

func TestResumableDecoderOnAbortDeliversOnlyCurrentAttemptBuffer(t *testing.T) {
	t.Parallel()

	attempts := 0
	var abortedItems []ReceivedPartialResultSet
	var abortedErr error
	wantErr := status.Error(codes.Aborted, "tx aborted")

	dec := NewResumableDecoder(context.Background(), func(ctx context.Context, _ []byte, _ ...gax.CallOption) (Receiver, error) {
		attempts++
		if attempts == 1 {
			return &fakeReceiver{ctx: ctx, items: []fakeRecvItem{
				{prs: chunkPRS("stale-from-attempt-1", "", false)},
				{err: status.Error(codes.Unavailable, "retryable")},
			}}, nil
		}
		return &fakeReceiver{ctx: ctx, items: []fakeRecvItem{
			{prs: chunkPRS("from-attempt-2", "", false)},
			{err: wantErr},
		}}, nil
	}, Hooks{
		OnAbort: func(items []ReceivedPartialResultSet, err error) {
			abortedItems = items
			abortedErr = err
		},
	})
	dec.sleep = func(context.Context, time.Duration) error { return nil }

	if dec.Next() {
		t.Fatalf("Next() unexpectedly returned true")
	}
	if !errors.Is(abortedErr, wantErr) || dec.LastErr() != wantErr {
		t.Fatalf("abort error mismatch\nGot:  (onAbort=%v, lastErr=%v)\nWant: %v", abortedErr, dec.LastErr(), wantErr)
	}
	if len(abortedItems) != 1 || abortedItems[0].(*sppb.PartialResultSet).Values[0].GetStringValue() != "from-attempt-2" {
		t.Fatalf("OnAbort items mismatch\nGot:  %v\nWant: [from-attempt-2]", abortedItems)
	}
	if !dec.Queue().Empty() {
		t.Fatalf("expected queue to be cleared after OnAbort")
	}
}

func TestResumableDecoderSleepCancellationAborts(t *testing.T) {
	t.Parallel()

	t.Run("during recv retry backoff delivers current attempt buffer to OnAbort", func(t *testing.T) {
		t.Parallel()

		abortCalls := 0
		var abortedItems []ReceivedPartialResultSet
		var abortedErr error

		dec := NewResumableDecoder(context.Background(), func(ctx context.Context, _ []byte, _ ...gax.CallOption) (Receiver, error) {
			return &fakeReceiver{ctx: ctx, items: []fakeRecvItem{
				{prs: chunkPRS("buffered-before-sleep", "", false)},
				{err: status.Error(codes.Unavailable, "transient")},
			}}, nil
		}, Hooks{
			OnAbort: func(items []ReceivedPartialResultSet, err error) {
				abortCalls++
				abortedItems = items
				abortedErr = err
			},
		})
		dec.sleep = func(context.Context, time.Duration) error { return context.DeadlineExceeded }

		if dec.Next() {
			t.Fatalf("Next() unexpectedly returned true")
		}
		if !errors.Is(dec.LastErr(), context.DeadlineExceeded) {
			t.Fatalf("LastErr() mismatch\nGot:  %v\nWant: %v", dec.LastErr(), context.DeadlineExceeded)
		}
		if abortCalls != 1 || !errors.Is(abortedErr, context.DeadlineExceeded) {
			t.Fatalf("OnAbort mismatch\nGot:  (calls=%d, err=%v)\nWant: (calls=1, err=%v)", abortCalls, abortedErr, context.DeadlineExceeded)
		}
		if len(abortedItems) != 1 || abortedItems[0].(*sppb.PartialResultSet).Values[0].GetStringValue() != "buffered-before-sleep" {
			t.Fatalf("OnAbort items mismatch\nGot:  %v\nWant: [buffered-before-sleep]", abortedItems)
		}
		if !dec.Queue().Empty() {
			t.Fatalf("expected queue to be cleared after OnAbort")
		}
	})

	t.Run("during open retry backoff aborts with context.Canceled", func(t *testing.T) {
		t.Parallel()

		abortCalls := 0
		dec := NewResumableDecoder(context.Background(), func(context.Context, []byte, ...gax.CallOption) (Receiver, error) {
			return nil, status.Error(codes.Unavailable, "transient open error")
		}, Hooks{
			OnAbort: func([]ReceivedPartialResultSet, error) { abortCalls++ },
		})
		dec.sleep = func(context.Context, time.Duration) error { return context.Canceled }

		if dec.Next() {
			t.Fatalf("Next() unexpectedly returned true")
		}
		if !errors.Is(dec.LastErr(), context.Canceled) {
			t.Fatalf("LastErr() mismatch\nGot:  %v\nWant: %v", dec.LastErr(), context.Canceled)
		}
		if abortCalls != 1 {
			t.Fatalf("OnAbort call count mismatch\nGot:  %d\nWant: 1", abortCalls)
		}
	})
}

func TestResumableDecoderOnLastAndOnEOFHooks(t *testing.T) {
	t.Parallel()

	t.Run("OnLast", func(t *testing.T) {
		t.Parallel()

		onLastCalled := false
		onEOFCalled := false
		endCalled := false
		var endErr error
		dec := NewResumableDecoder(context.Background(), func(ctx context.Context, _ []byte, _ ...gax.CallOption) (Receiver, error) {
			return &fakeReceiver{ctx: ctx, items: []fakeRecvItem{
				{prs: chunkPRS("v1", "", true)},
			}}, nil
		}, Hooks{
			OnLast:       func(Receiver) { onLastCalled = true },
			OnEOF:        func(Receiver) { onEOFCalled = true },
			OnAttemptEnd: func(_ Receiver, err error) { endCalled, endErr = true, err },
		})

		count := 0
		for dec.Next() {
			count++
		}
		if count != 1 {
			t.Fatalf("yielded count mismatch\nGot:  %d\nWant: 1", count)
		}
		if dec.LastErr() != nil {
			t.Fatalf("LastErr() unexpected error: %v", dec.LastErr())
		}
		if !onLastCalled || onEOFCalled {
			t.Fatalf("terminal hook mismatch\nGot:  (onLast=%v, onEOF=%v)\nWant: (onLast=true, onEOF=false)", onLastCalled, onEOFCalled)
		}
		if !endCalled || endErr != nil {
			t.Fatalf("OnAttemptEnd mismatch\nGot:  (called=%v, err=%v)\nWant: (called=true, err=nil)", endCalled, endErr)
		}
	})

	t.Run("OnEOF", func(t *testing.T) {
		t.Parallel()

		onLastCalled := false
		onEOFCalled := false
		endCalled := false
		var endErr error
		dec := NewResumableDecoder(context.Background(), func(ctx context.Context, _ []byte, _ ...gax.CallOption) (Receiver, error) {
			return &fakeReceiver{ctx: ctx, items: []fakeRecvItem{
				{prs: chunkPRS("v1", "", false)},
				{err: io.EOF},
			}}, nil
		}, Hooks{
			OnLast:       func(Receiver) { onLastCalled = true },
			OnEOF:        func(Receiver) { onEOFCalled = true },
			OnAttemptEnd: func(_ Receiver, err error) { endCalled, endErr = true, err },
		})

		count := 0
		for dec.Next() {
			count++
		}
		if count != 1 {
			t.Fatalf("yielded count mismatch\nGot:  %d\nWant: 1", count)
		}
		if dec.LastErr() != nil {
			t.Fatalf("LastErr() unexpected error: %v", dec.LastErr())
		}
		if onLastCalled || !onEOFCalled {
			t.Fatalf("terminal hook mismatch\nGot:  (onLast=%v, onEOF=%v)\nWant: (onLast=false, onEOF=true)", onLastCalled, onEOFCalled)
		}
		if !endCalled || endErr != nil {
			t.Fatalf("OnAttemptEnd mismatch\nGot:  (called=%v, err=%v)\nWant: (called=true, err=nil)", endCalled, endErr)
		}
	})
}
