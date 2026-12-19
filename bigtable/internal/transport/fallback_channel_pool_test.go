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

package internal

import (
	"context"
	"errors"
	"io"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	spb "cloud.google.com/go/bigtable/apiv2/bigtablepb"
	gtransport "google.golang.org/api/transport/grpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
)

type fallbackEvent struct {
	from   string
	to     string
	reason ChannelFallbackReason
}

type recordingFallbackListener struct {
	mu     sync.Mutex
	events []fallbackEvent
	onCall func(from, to string, reason ChannelFallbackReason)
}

func (l *recordingFallbackListener) OnFallback(from, to string, reason ChannelFallbackReason) {
	l.mu.Lock()
	l.events = append(l.events, fallbackEvent{from: from, to: to, reason: reason})
	fn := l.onCall
	l.mu.Unlock()
	if fn != nil {
		fn(from, to, reason)
	}
}

func (l *recordingFallbackListener) snapshot() []fallbackEvent {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]fallbackEvent, len(l.events))
	copy(out, l.events)
	return out
}

type stubClientStream struct {
	grpc.ClientStream
	ctx       context.Context
	headerMD  metadata.MD
	headerErr error
	sendErr   error
	recvFn    func(m any) error
	sendCount atomic.Int32
	recvCount atomic.Int32
}

func (s *stubClientStream) Header() (metadata.MD, error) {
	return s.headerMD, s.headerErr
}

func (s *stubClientStream) Trailer() metadata.MD { return nil }
func (s *stubClientStream) CloseSend() error     { return nil }
func (s *stubClientStream) Context() context.Context {
	if s.ctx != nil {
		return s.ctx
	}
	return context.Background()
}

func (s *stubClientStream) SendMsg(any) error {
	s.sendCount.Add(1)
	return s.sendErr
}

func (s *stubClientStream) RecvMsg(m any) error {
	s.recvCount.Add(1)
	if s.recvFn != nil {
		return s.recvFn(m)
	}
	return nil
}

type stubConnPool struct {
	name         string
	num          int
	newStreamFn  func(ctx context.Context, desc *grpc.StreamDesc, method string, opts ...grpc.CallOption) (grpc.ClientStream, error)
	invokeFn     func(ctx context.Context, method string, args, reply any, opts ...grpc.CallOption) error
	newStreamCnt atomic.Int32
	invokeCnt    atomic.Int32
	startCnt     atomic.Int32
	closeCnt     atomic.Int32
	closeErr     error
	mu           sync.Mutex
	updatedCfgs  []*spb.SessionClientConfiguration_ChannelPoolConfiguration
}

var (
	_ gtransport.ConnPool      = (*stubConnPool)(nil)
	_ ChannelPoolConfigUpdater = (*stubConnPool)(nil)
	_ poolStarter              = (*stubConnPool)(nil)
)

func (p *stubConnPool) Start(context.Context) {
	p.startCnt.Add(1)
}

func (p *stubConnPool) UpdateConfig(cfg *spb.SessionClientConfiguration_ChannelPoolConfiguration) {
	p.mu.Lock()
	p.updatedCfgs = append(p.updatedCfgs, cfg)
	p.mu.Unlock()
}

func (p *stubConnPool) lastConfig() *spb.SessionClientConfiguration_ChannelPoolConfiguration {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.updatedCfgs) == 0 {
		return nil
	}
	return p.updatedCfgs[len(p.updatedCfgs)-1]
}

func (p *stubConnPool) Invoke(ctx context.Context, method string, args, reply any, opts ...grpc.CallOption) error {
	p.invokeCnt.Add(1)
	if p.invokeFn != nil {
		return p.invokeFn(ctx, method, args, reply, opts...)
	}
	return nil
}

func (p *stubConnPool) NewStream(ctx context.Context, desc *grpc.StreamDesc, method string, opts ...grpc.CallOption) (grpc.ClientStream, error) {
	p.newStreamCnt.Add(1)
	if p.newStreamFn != nil {
		return p.newStreamFn(ctx, desc, method, opts...)
	}
	return &stubClientStream{ctx: ctx}, nil
}

func (p *stubConnPool) Conn() *grpc.ClientConn { return nil }
func (p *stubConnPool) Num() int               { return p.num }
func (p *stubConnPool) Close() error {
	p.closeCnt.Add(1)
	return p.closeErr
}

func newTestFallbackPool(t *testing.T, enabled bool, errorRate float64, primary, secondary *stubConnPool, listener PoolFallbackListener) *FallbackChannelPool {
	t.Helper()
	pool, err := newFallbackChannelPoolForTest(FallbackChannelPoolConfig{
		Enabled:       enabled,
		ErrorRate:     errorRate,
		CheckInterval: 10 * time.Second,
		PrimaryName:   "session_directpath",
		FallbackName:  "session_cloudpath",
		Primary:       primary,
		FallbackFactory: func(context.Context) (gtransport.ConnPool, error) {
			return secondary, nil
		},
	}, listener)
	if err != nil {
		t.Fatalf("newFallbackChannelPoolForTest: %v", err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	return pool
}

func openStreamSuccess(t *testing.T, pool *FallbackChannelPool, primary *stubConnPool) grpc.ClientStream {
	t.Helper()
	primary.newStreamFn = func(ctx context.Context, _ *grpc.StreamDesc, _ string, _ ...grpc.CallOption) (grpc.ClientStream, error) {
		return &stubClientStream{ctx: ctx}, nil
	}
	st, err := pool.NewStream(context.Background(), &grpc.StreamDesc{}, "/google.bigtable.v2.Bigtable/OpenTable")
	if err != nil {
		t.Fatalf("NewStream: %v", err)
	}
	if err := st.RecvMsg(&spb.SessionResponse{}); err != nil {
		t.Fatalf("RecvMsg: %v", err)
	}
	return st
}

func openStreamError(t *testing.T, pool *FallbackChannelPool, primary *stubConnPool, recvErr error) {
	t.Helper()
	primary.newStreamFn = func(ctx context.Context, _ *grpc.StreamDesc, _ string, _ ...grpc.CallOption) (grpc.ClientStream, error) {
		return &stubClientStream{
			ctx:    ctx,
			recvFn: func(any) error { return recvErr },
		}, nil
	}
	st, err := pool.NewStream(context.Background(), &grpc.StreamDesc{}, "/google.bigtable.v2.Bigtable/OpenTable")
	if err != nil {
		t.Fatalf("NewStream: %v", err)
	}
	if err := st.RecvMsg(&spb.SessionResponse{}); err == nil {
		t.Fatal("RecvMsg = nil, want error")
	}
}

func TestFallbackChannelPool_Validation(t *testing.T) {
	primary := &stubConnPool{name: "primary"}
	secondary := &stubConnPool{name: "secondary"}
	factory := func(context.Context) (gtransport.ConnPool, error) { return secondary, nil }

	cases := []struct {
		name string
		cfg  FallbackChannelPoolConfig
	}{
		{
			name: "nil primary",
			cfg:  FallbackChannelPoolConfig{ErrorRate: 0.5, CheckInterval: time.Second, FallbackFactory: factory},
		},
		{
			name: "nil fallback factory",
			cfg:  FallbackChannelPoolConfig{Primary: primary, ErrorRate: 0.5, CheckInterval: time.Second},
		},
		{
			name: "negative error rate",
			cfg:  FallbackChannelPoolConfig{Primary: primary, FallbackFactory: factory, ErrorRate: -0.1, CheckInterval: time.Second},
		},
		{
			name: "error rate > 1",
			cfg:  FallbackChannelPoolConfig{Primary: primary, FallbackFactory: factory, ErrorRate: 1.1, CheckInterval: time.Second},
		},
		{
			name: "NaN error rate",
			cfg:  FallbackChannelPoolConfig{Primary: primary, FallbackFactory: factory, ErrorRate: math.NaN(), CheckInterval: time.Second},
		},
		{
			name: "zero check interval",
			cfg:  FallbackChannelPoolConfig{Primary: primary, FallbackFactory: factory, ErrorRate: 0.5, CheckInterval: 0},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewFallbackChannelPool(tc.cfg, nil); err == nil {
				t.Errorf("NewFallbackChannelPool(%s) = nil error, want error", tc.name)
			}
		})
	}
}

func TestFallbackChannelPool_Lifecycle(t *testing.T) {
	t.Run("close without fallback only starts and closes primary", func(t *testing.T) {
		primary := &stubConnPool{name: "primary", num: 3}
		secondary := &stubConnPool{name: "secondary", num: 2}
		pool := newTestFallbackPool(t, true, 0.5, primary, secondary, nil)

		pool.Start(context.Background())
		pool.Start(context.Background()) // idempotent
		if primary.startCnt.Load() != 1 || secondary.startCnt.Load() != 0 {
			t.Errorf("start counts = (%d, %d), want (1, 0)", primary.startCnt.Load(), secondary.startCnt.Load())
		}

		if err := pool.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if err := pool.Close(); err != nil { // idempotent
			t.Fatalf("second Close: %v", err)
		}
		if primary.closeCnt.Load() != 1 || secondary.closeCnt.Load() != 0 {
			t.Errorf("close counts = (%d, %d), want (1, 0)", primary.closeCnt.Load(), secondary.closeCnt.Load())
		}
	})

	t.Run("close after fallback closes both primary and lazily created secondary", func(t *testing.T) {
		primary := &stubConnPool{name: "primary", num: 3}
		secondary := &stubConnPool{name: "secondary", num: 2}
		pool := newTestFallbackPool(t, true, 0.5, primary, secondary, nil)

		pool.Start(context.Background())
		openStreamError(t, pool, primary, status.Error(codes.Unavailable, "dp down"))
		pool.CheckRatesForTest()
		if primary.startCnt.Load() != 1 || secondary.startCnt.Load() != 1 {
			t.Errorf("start counts = (%d, %d), want (1, 1)", primary.startCnt.Load(), secondary.startCnt.Load())
		}

		if err := pool.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if err := pool.Close(); err != nil { // idempotent
			t.Fatalf("second Close: %v", err)
		}
		if primary.closeCnt.Load() != 1 || secondary.closeCnt.Load() != 1 {
			t.Errorf("close counts = (%d, %d), want (1, 1)", primary.closeCnt.Load(), secondary.closeCnt.Load())
		}
	})
}

func TestFallbackChannelPool_CloseBeforeStart(t *testing.T) {
	primary := &stubConnPool{name: "primary"}
	secondary := &stubConnPool{name: "secondary"}
	pool := newTestFallbackPool(t, true, 0.5, primary, secondary, nil)

	if err := pool.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	pool.Start(context.Background()) // must be no-op after Close
	if primary.startCnt.Load() != 0 {
		t.Errorf("primary.Start called %d times after Close, want 0", primary.startCnt.Load())
	}
}

func TestFallbackChannelPool_RoutesToPrimaryByDefault(t *testing.T) {
	primary := &stubConnPool{name: "primary", num: 4}
	secondary := &stubConnPool{name: "secondary", num: 2}
	pool := newTestFallbackPool(t, true, 0.5, primary, secondary, nil)
	pool.Start(context.Background())

	if pool.Num() != 4 {
		t.Errorf("Num() = %d, want 4", pool.Num())
	}
	if pool.UsingFallback() {
		t.Error("UsingFallback() = true, want false")
	}

	if err := pool.Invoke(context.Background(), "/m", nil, nil); err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	st, err := pool.NewStream(context.Background(), &grpc.StreamDesc{}, "/m")
	if err != nil {
		t.Fatalf("NewStream: %v", err)
	}
	if err := st.SendMsg(&spb.SessionRequest{}); err != nil {
		t.Fatalf("SendMsg: %v", err)
	}

	if primary.invokeCnt.Load() != 1 || primary.newStreamCnt.Load() != 1 {
		t.Errorf("primary counts (invoke=%d, stream=%d), want (1, 1)", primary.invokeCnt.Load(), primary.newStreamCnt.Load())
	}
	if secondary.invokeCnt.Load() != 0 || secondary.newStreamCnt.Load() != 0 {
		t.Errorf("secondary counts (invoke=%d, stream=%d), want (0, 0)", secondary.invokeCnt.Load(), secondary.newStreamCnt.Load())
	}
}

func TestFallbackChannelPool_FallbackTrigger(t *testing.T) {
	primary := &stubConnPool{name: "primary", num: 4}
	secondary := &stubConnPool{name: "secondary", num: 2}
	listener := &recordingFallbackListener{}
	pool := newTestFallbackPool(t, true, 0.5, primary, secondary, listener)
	pool.Start(context.Background())

	// 1 success + 1 failure => rate 0.5 >= 0.5 -> triggers fallback.
	openStreamSuccess(t, pool, primary)
	openStreamError(t, pool, primary, status.Error(codes.Unavailable, "dp down"))

	pool.CheckRatesForTest()

	if !pool.UsingFallback() {
		t.Fatal("UsingFallback() = false, want true")
	}
	if pool.Num() != 2 {
		t.Errorf("Num() after fallback = %d, want 2", pool.Num())
	}

	events := listener.snapshot()
	if len(events) != 1 || events[0] != (fallbackEvent{"session_directpath", "session_cloudpath", ChannelFallbackReasonErrorRate}) {
		t.Errorf("fallback events = %+v, want single ERROR_RATE primary->fallback", events)
	}

	// Next stream & unary RPC must route to secondary.
	if err := pool.Invoke(context.Background(), "/m", nil, nil); err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if _, err := pool.NewStream(context.Background(), &grpc.StreamDesc{}, "/m"); err != nil {
		t.Fatalf("NewStream: %v", err)
	}
	if secondary.invokeCnt.Load() != 1 || secondary.newStreamCnt.Load() != 1 {
		t.Errorf("secondary counts (invoke=%d, stream=%d), want (1, 1)", secondary.invokeCnt.Load(), secondary.newStreamCnt.Load())
	}
}

func TestFallbackChannelPool_ClientCancelDoesNotCountAsFailure(t *testing.T) {
	primary := &stubConnPool{name: "primary"}
	secondary := &stubConnPool{name: "secondary"}
	pool := newTestFallbackPool(t, true, 0.5, primary, secondary, nil)
	pool.Start(context.Background())

	ctx, cancel := context.WithCancel(context.Background())
	primary.newStreamFn = func(c context.Context, _ *grpc.StreamDesc, _ string, _ ...grpc.CallOption) (grpc.ClientStream, error) {
		return &stubClientStream{
			ctx: c,
			recvFn: func(any) error {
				<-c.Done()
				return status.FromContextError(c.Err()).Err()
			},
		}, nil
	}

	st, err := pool.NewStream(ctx, &grpc.StreamDesc{}, "/m")
	if err != nil {
		t.Fatalf("NewStream: %v", err)
	}
	cancel() // Simulates Session.ForceClose / pool teardown.
	_ = st.RecvMsg(&spb.SessionResponse{})

	pool.CheckRatesForTest()
	if pool.UsingFallback() {
		t.Error("client cancellation must not trigger fallback")
	}
}

func TestFallbackChannelPool_DeadlineExceededCountsAsFailure(t *testing.T) {
	t.Run("NewStream deadline exceeded", func(t *testing.T) {
		primary := &stubConnPool{
			name: "primary",
			newStreamFn: func(c context.Context, _ *grpc.StreamDesc, _ string, _ ...grpc.CallOption) (grpc.ClientStream, error) {
				return nil, status.FromContextError(c.Err()).Err()
			},
		}
		secondary := &stubConnPool{name: "secondary"}
		pool := newTestFallbackPool(t, true, 0.5, primary, secondary, nil)
		pool.Start(context.Background())

		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		if _, err := pool.NewStream(ctx, &grpc.StreamDesc{}, "/m"); err == nil {
			t.Fatal("NewStream = nil error, want deadline exceeded")
		}
		pool.CheckRatesForTest()
		if !pool.UsingFallback() {
			t.Error("NewStream context.DeadlineExceeded must count as failure and trigger fallback")
		}
	})

	t.Run("SendMsg deadline exceeded", func(t *testing.T) {
		primary := &stubConnPool{
			name: "primary",
			newStreamFn: func(c context.Context, _ *grpc.StreamDesc, _ string, _ ...grpc.CallOption) (grpc.ClientStream, error) {
				return &stubClientStream{
					ctx:     c,
					sendErr: status.Error(codes.DeadlineExceeded, "send timed out"),
				}, nil
			},
		}
		secondary := &stubConnPool{name: "secondary"}
		pool := newTestFallbackPool(t, true, 0.5, primary, secondary, nil)
		pool.Start(context.Background())

		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		st, err := pool.NewStream(ctx, &grpc.StreamDesc{}, "/m")
		if err != nil {
			t.Fatalf("NewStream: %v", err)
		}
		_ = st.SendMsg(&spb.SessionRequest{})
		pool.CheckRatesForTest()
		if !pool.UsingFallback() {
			t.Error("SendMsg context.DeadlineExceeded must count as failure and trigger fallback")
		}
	})

	t.Run("RecvMsg deadline exceeded", func(t *testing.T) {
		primary := &stubConnPool{
			name: "primary",
			newStreamFn: func(c context.Context, _ *grpc.StreamDesc, _ string, _ ...grpc.CallOption) (grpc.ClientStream, error) {
				return &stubClientStream{
					ctx: c,
					recvFn: func(any) error {
						<-c.Done()
						return status.FromContextError(c.Err()).Err()
					},
				}, nil
			},
		}
		secondary := &stubConnPool{name: "secondary"}
		pool := newTestFallbackPool(t, true, 0.5, primary, secondary, nil)
		pool.Start(context.Background())

		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		st, err := pool.NewStream(ctx, &grpc.StreamDesc{}, "/m")
		if err != nil {
			t.Fatalf("NewStream: %v", err)
		}
		_ = st.RecvMsg(&spb.SessionResponse{})
		pool.CheckRatesForTest()
		if !pool.UsingFallback() {
			t.Error("RecvMsg context.DeadlineExceeded must count as failure and trigger fallback")
		}
	})
}

func TestFallbackChannelPool_PeerInfoHeaderIgnoresSubsequentErrors(t *testing.T) {
	primary := &stubConnPool{name: "primary"}
	secondary := &stubConnPool{name: "secondary"}
	pool := newTestFallbackPool(t, true, 0.5, primary, secondary, nil)
	pool.Start(context.Background())

	// Case 1: Server sent bigtable-peer-info header before RecvMsg returned Unavailable.
	primary.newStreamFn = func(ctx context.Context, _ *grpc.StreamDesc, _ string, _ ...grpc.CallOption) (grpc.ClientStream, error) {
		return &stubClientStream{
			ctx:      ctx,
			headerMD: metadata.Pairs(peerInfoHeaderKey, "Cg=="),
			recvFn:   func(any) error { return status.Error(codes.Unavailable, "rejected after headers") },
		}, nil
	}
	st, err := pool.NewStream(context.Background(), &grpc.StreamDesc{}, "/m")
	if err != nil {
		t.Fatalf("NewStream: %v", err)
	}
	_ = st.RecvMsg(&spb.SessionResponse{})

	// Case 2: Server sent bigtable-peer-info header and terminated stream early,
	// causing SendMsg to return io.EOF. Must count as success (not failure).
	primary.newStreamFn = func(ctx context.Context, _ *grpc.StreamDesc, _ string, _ ...grpc.CallOption) (grpc.ClientStream, error) {
		return &stubClientStream{
			ctx:      ctx,
			headerMD: metadata.Pairs(peerInfoHeaderKey, "Cg=="),
			sendErr:  io.EOF,
			recvFn:   func(any) error { return status.Error(codes.Unavailable, "closed after headers") },
		}, nil
	}
	st2, err := pool.NewStream(context.Background(), &grpc.StreamDesc{}, "/m")
	if err != nil {
		t.Fatalf("NewStream: %v", err)
	}
	_ = st2.SendMsg(&spb.SessionRequest{})
	_ = st2.RecvMsg(&spb.SessionResponse{})

	pool.CheckRatesForTest()
	if pool.UsingFallback() {
		t.Error("streams with bigtable-peer-info header must count as success and not trigger fallback")
	}
}

func TestFallbackChannelPool_EstablishedStreamLaterErrorIgnored(t *testing.T) {
	primary := &stubConnPool{name: "primary"}
	secondary := &stubConnPool{name: "secondary"}
	pool := newTestFallbackPool(t, true, 0.5, primary, secondary, nil)
	pool.Start(context.Background())

	var calls int
	primary.newStreamFn = func(ctx context.Context, _ *grpc.StreamDesc, _ string, _ ...grpc.CallOption) (grpc.ClientStream, error) {
		return &stubClientStream{
			ctx: ctx,
			recvFn: func(any) error {
				calls++
				if calls == 1 {
					return nil // OpenSessionResponse received
				}
				return status.Error(codes.Unavailable, "disconnect hours later")
			},
		}, nil
	}
	st, err := pool.NewStream(context.Background(), &grpc.StreamDesc{}, "/m")
	if err != nil {
		t.Fatalf("NewStream: %v", err)
	}
	if err := st.RecvMsg(&spb.SessionResponse{}); err != nil {
		t.Fatalf("first RecvMsg: %v", err)
	}
	if err := st.RecvMsg(&spb.SessionResponse{}); err == nil {
		t.Fatal("second RecvMsg = nil, want error")
	}

	pool.CheckRatesForTest()
	if pool.UsingFallback() {
		t.Error("post-establishment stream error must not trigger fallback")
	}
}

func TestFallbackChannelPool_CleanEOFIgnored(t *testing.T) {
	primary := &stubConnPool{name: "primary"}
	secondary := &stubConnPool{name: "secondary"}
	pool := newTestFallbackPool(t, true, 0.5, primary, secondary, nil)
	pool.Start(context.Background())

	openStreamError(t, pool, primary, io.EOF)
	pool.CheckRatesForTest()
	if pool.UsingFallback() {
		t.Error("clean io.EOF must not trigger fallback")
	}
}

func TestFallbackChannelPool_NewStreamAndSendErrorsCountAsFailure(t *testing.T) {
	t.Run("NewStream error", func(t *testing.T) {
		primary := &stubConnPool{
			name: "primary",
			newStreamFn: func(context.Context, *grpc.StreamDesc, string, ...grpc.CallOption) (grpc.ClientStream, error) {
				return nil, status.Error(codes.Unavailable, "dial failed")
			},
		}
		secondary := &stubConnPool{name: "secondary"}
		pool := newTestFallbackPool(t, true, 0.5, primary, secondary, nil)
		pool.Start(context.Background())

		if _, err := pool.NewStream(context.Background(), &grpc.StreamDesc{}, "/m"); err == nil {
			t.Fatal("NewStream = nil error, want error")
		}
		pool.CheckRatesForTest()
		if !pool.UsingFallback() {
			t.Error("NewStream error should trigger fallback")
		}
	})

	t.Run("SendMsg error before establishment", func(t *testing.T) {
		primary := &stubConnPool{
			name: "primary",
			newStreamFn: func(ctx context.Context, _ *grpc.StreamDesc, _ string, _ ...grpc.CallOption) (grpc.ClientStream, error) {
				return &stubClientStream{
					ctx:     ctx,
					sendErr: io.EOF,
				}, nil
			},
		}
		secondary := &stubConnPool{name: "secondary"}
		pool := newTestFallbackPool(t, true, 0.5, primary, secondary, nil)
		pool.Start(context.Background())

		st, err := pool.NewStream(context.Background(), &grpc.StreamDesc{}, "/m")
		if err != nil {
			t.Fatalf("NewStream: %v", err)
		}
		if err := st.SendMsg(&spb.SessionRequest{}); err == nil {
			t.Fatal("SendMsg = nil error, want error")
		}
		pool.CheckRatesForTest()
		if !pool.UsingFallback() {
			t.Error("pre-establishment SendMsg error should trigger fallback")
		}
	})
}

func TestFallbackChannelPool_UpdateConfigDisablesFallback(t *testing.T) {
	primary := &stubConnPool{name: "primary"}
	secondary := &stubConnPool{name: "secondary"}
	listener := &recordingFallbackListener{}
	pool := newTestFallbackPool(t, true, 0.5, primary, secondary, listener)
	pool.Start(context.Background())

	// Trigger fallback.
	openStreamError(t, pool, primary, status.Error(codes.Unavailable, "boom"))
	pool.CheckRatesForTest()
	if !pool.UsingFallback() {
		t.Fatal("expected fallback to secondary")
	}

	// Disable via proto DirectAccessOnly.
	pool.UpdateConfig(&spb.SessionClientConfiguration_ChannelPoolConfiguration{
		MinServerCount: 3,
		Mode: &spb.SessionClientConfiguration_ChannelPoolConfiguration_DirectAccessOnly_{
			DirectAccessOnly: &spb.SessionClientConfiguration_ChannelPoolConfiguration_DirectAccessOnly{},
		},
	})

	if pool.UsingFallback() {
		t.Fatal("expected switch back to primary on DirectAccessOnly")
	}

	events := listener.snapshot()
	if len(events) != 2 || events[1] != (fallbackEvent{"session_cloudpath", "session_directpath", ChannelFallbackReasonFallbackDisable}) {
		t.Errorf("events = %+v, want [ERROR_RATE, FALLBACK_DISABLE]", events)
	}

	// Subsequent primary failures must not trigger fallback while disabled.
	openStreamError(t, pool, primary, status.Error(codes.Unavailable, "boom"))
	pool.CheckRatesForTest()
	if pool.UsingFallback() {
		t.Error("should not fall back while disabled")
	}
}

func TestFallbackChannelPool_UpdateConfigChangesErrorRate(t *testing.T) {
	primary := &stubConnPool{name: "primary"}
	secondary := &stubConnPool{name: "secondary"}
	pool := newTestFallbackPool(t, true, 0.5, primary, secondary, nil)
	pool.Start(context.Background())

	// 1 failure, 1 success => 50%.
	openStreamError(t, pool, primary, status.Error(codes.Unavailable, "err"))
	openStreamSuccess(t, pool, primary)

	// Raise threshold to 0.6 -> 0.5 < 0.6, must not switch.
	if err := pool.UpdateFallbackConfig(true, 0.6, 10*time.Second); err != nil {
		t.Fatalf("UpdateFallbackConfig: %v", err)
	}
	pool.CheckRatesForTest()
	if pool.UsingFallback() {
		t.Fatal("0.5 < 0.6 should not trigger fallback")
	}

	// Lower threshold to 0.5 -> 0.5 >= 0.5, must switch.
	if err := pool.UpdateFallbackConfig(true, 0.5, 10*time.Second); err != nil {
		t.Fatalf("UpdateFallbackConfig: %v", err)
	}
	openStreamError(t, pool, primary, status.Error(codes.Unavailable, "err"))
	openStreamSuccess(t, pool, primary)
	pool.CheckRatesForTest()
	if !pool.UsingFallback() {
		t.Fatal("0.5 >= 0.5 should trigger fallback")
	}
}

func TestFallbackChannelPool_UpdateConfigEnablesFallback(t *testing.T) {
	primary := &stubConnPool{name: "primary"}
	secondary := &stubConnPool{name: "secondary"}
	pool := newTestFallbackPool(t, false, 0.5, primary, secondary, nil)
	pool.Start(context.Background())

	// Failure while disabled (with NO intervening checkRates tick).
	openStreamError(t, pool, primary, status.Error(codes.Unavailable, "err"))

	// Switching DirectAccessOnly -> DirectAccessWithFallback must reset the
	// accumulated counts, update checkInterval, and signal reconfigure.
	pool.UpdateConfig(&spb.SessionClientConfiguration_ChannelPoolConfiguration{
		MinServerCount:        2,
		MaxServerCount:        10,
		PerServerSessionCount: 5,
		Mode: &spb.SessionClientConfiguration_ChannelPoolConfiguration_DirectAccessWithFallback_{
			DirectAccessWithFallback: &spb.SessionClientConfiguration_ChannelPoolConfiguration_DirectAccessWithFallback{
				ErrorRateThreshold: 0.5,
				CheckInterval:      durationpb.New(5 * time.Second),
			},
		},
	})
	if got := pool.currentCheckInterval(); got != 5*time.Second {
		t.Fatalf("checkInterval after enable = %v, want 5s", got)
	}
	select {
	case <-pool.reconfigureCh:
	default:
		t.Fatal("expected reconfigure signal on DirectAccessOnly -> DirectAccessWithFallback switch")
	}

	pool.CheckRatesForTest()
	if pool.UsingFallback() {
		t.Fatal("stale failures accumulated while disabled must be reset on enable and not trigger fallback")
	}

	// Re-enabling with the SAME checkInterval must still signal reconfigure so
	// checkLoop starts a fresh measurement window.
	pool.UpdateConfig(&spb.SessionClientConfiguration_ChannelPoolConfiguration{
		Mode: &spb.SessionClientConfiguration_ChannelPoolConfiguration_DirectAccessOnly_{
			DirectAccessOnly: &spb.SessionClientConfiguration_ChannelPoolConfiguration_DirectAccessOnly{},
		},
	})
	openStreamError(t, pool, primary, status.Error(codes.Unavailable, "err while disabled again"))
	pool.UpdateConfig(&spb.SessionClientConfiguration_ChannelPoolConfiguration{
		Mode: &spb.SessionClientConfiguration_ChannelPoolConfiguration_DirectAccessWithFallback_{
			DirectAccessWithFallback: &spb.SessionClientConfiguration_ChannelPoolConfiguration_DirectAccessWithFallback{
				ErrorRateThreshold: 0.5,
				CheckInterval:      durationpb.New(5 * time.Second),
			},
		},
	})
	select {
	case <-pool.reconfigureCh:
	default:
		t.Fatal("expected reconfigure signal even when checkInterval value is unchanged on disabled->enabled switch")
	}
	pool.CheckRatesForTest()
	if pool.UsingFallback() {
		t.Fatal("stale failures from second disabled window must be reset on enable")
	}

	// New failure after enable triggers fallback.
	openStreamError(t, pool, primary, status.Error(codes.Unavailable, "err"))
	pool.CheckRatesForTest()
	if !pool.UsingFallback() {
		t.Fatal("failure after enabling should trigger fallback")
	}
}

func TestFallbackChannelPool_UpdateConfigFloorsCheckIntervalAndRejectsInvalidDuration(t *testing.T) {
	primary := &stubConnPool{name: "primary"}
	secondary := &stubConnPool{name: "secondary"}
	pool := newTestFallbackPool(t, true, 0.5, primary, secondary, nil)
	pool.Start(context.Background())

	_, defInterval := DefaultFallbackParams()

	// Tiny positive duration must be floored to minFallbackCheckInterval (1s).
	pool.UpdateConfig(&spb.SessionClientConfiguration_ChannelPoolConfiguration{
		Mode: &spb.SessionClientConfiguration_ChannelPoolConfiguration_DirectAccessWithFallback_{
			DirectAccessWithFallback: &spb.SessionClientConfiguration_ChannelPoolConfiguration_DirectAccessWithFallback{
				ErrorRateThreshold: 0.5,
				CheckInterval:      durationpb.New(time.Nanosecond),
			},
		},
	})
	if got := pool.currentCheckInterval(); got != minFallbackCheckInterval {
		t.Errorf("checkInterval for 1ns = %v, want floor %v", got, minFallbackCheckInterval)
	}

	// Invalid durationpb (nanos out of range) must fall back to default interval.
	pool.UpdateConfig(&spb.SessionClientConfiguration_ChannelPoolConfiguration{
		Mode: &spb.SessionClientConfiguration_ChannelPoolConfiguration_DirectAccessWithFallback_{
			DirectAccessWithFallback: &spb.SessionClientConfiguration_ChannelPoolConfiguration_DirectAccessWithFallback{
				ErrorRateThreshold: 0.5,
				CheckInterval:      &durationpb.Duration{Seconds: 1, Nanos: 2_000_000_000},
			},
		},
	})
	if got := pool.currentCheckInterval(); got != defInterval {
		t.Errorf("checkInterval for invalid duration = %v, want default %v", got, defInterval)
	}

	// Negative duration must fall back to default interval.
	pool.UpdateConfig(&spb.SessionClientConfiguration_ChannelPoolConfiguration{
		Mode: &spb.SessionClientConfiguration_ChannelPoolConfiguration_DirectAccessWithFallback_{
			DirectAccessWithFallback: &spb.SessionClientConfiguration_ChannelPoolConfiguration_DirectAccessWithFallback{
				ErrorRateThreshold: 0.5,
				CheckInterval:      durationpb.New(-5 * time.Second),
			},
		},
	})
	if got := pool.currentCheckInterval(); got != defInterval {
		t.Errorf("checkInterval for negative duration = %v, want default %v", got, defInterval)
	}
}

func TestFallbackChannelPool_UpdateConfigIgnoresCloudPathOnly(t *testing.T) {
	primary := &stubConnPool{name: "primary"}
	secondary := &stubConnPool{name: "secondary"}
	pool := newTestFallbackPool(t, true, 0.5, primary, secondary, nil)
	pool.Start(context.Background())

	pool.UpdateConfig(&spb.SessionClientConfiguration_ChannelPoolConfiguration{
		MinServerCount: 6,
		Mode: &spb.SessionClientConfiguration_ChannelPoolConfiguration_CloudPathOnly_{
			CloudPathOnly: &spb.SessionClientConfiguration_ChannelPoolConfiguration_CloudPathOnly{},
		},
	})

	if pool.UsingFallback() {
		t.Error("CloudPathOnly must be ignored by FallbackChannelPool and leave routing on primary")
	}
	if primary.lastConfig().GetMinServerCount() != 6 {
		t.Errorf("primary min_server_count = %d, want 6", primary.lastConfig().GetMinServerCount())
	}
	// Error-rate fallback remains active since CloudPathOnly did not disable it.
	openStreamError(t, pool, primary, status.Error(codes.Unavailable, "err"))
	pool.CheckRatesForTest()
	if !pool.UsingFallback() {
		t.Error("error-rate fallback should remain enabled after CloudPathOnly")
	}
}

func TestFallbackChannelPool_ZeroErrorRateThresholdWithZeroFailuresDoesNotTrigger(t *testing.T) {
	primary := &stubConnPool{name: "primary"}
	secondary := &stubConnPool{name: "secondary"}
	pool := newTestFallbackPool(t, true, 0.0, primary, secondary, nil)
	pool.Start(context.Background())

	openStreamSuccess(t, pool, primary)
	pool.CheckRatesForTest()
	if pool.UsingFallback() {
		t.Fatal("0 failures must never trigger fallback even when ErrorRate == 0")
	}
}

func TestFallbackChannelPool_ProtoUpdateDefaultsZeroFieldsAndPropagates(t *testing.T) {
	primary := &stubConnPool{name: "primary"}
	secondary := &stubConnPool{name: "secondary"}
	pool := newTestFallbackPool(t, true, 0.5, primary, secondary, nil)
	pool.Start(context.Background())

	// Empty DirectAccessWithFallback (0 threshold, nil interval) must fall back
	// to defaultClientConfig values instead of setting 0 / busy-looping.
	cfg := &spb.SessionClientConfiguration_ChannelPoolConfiguration{
		MinServerCount:        4,
		MaxServerCount:        20,
		PerServerSessionCount: 8,
		Mode: &spb.SessionClientConfiguration_ChannelPoolConfiguration_DirectAccessWithFallback_{
			DirectAccessWithFallback: &spb.SessionClientConfiguration_ChannelPoolConfiguration_DirectAccessWithFallback{},
		},
	}
	pool.UpdateConfig(cfg)

	defRate, defInterval := DefaultFallbackParams()
	pool.mu.Lock()
	gotRate := pool.params.errorRate
	gotInterval := pool.params.checkInterval
	pool.mu.Unlock()
	if gotRate != defRate || gotInterval != defInterval {
		t.Errorf("resolved params = (%v, %v), want defaults (%v, %v)", gotRate, gotInterval, defRate, defInterval)
	}
	if primary.lastConfig().GetMinServerCount() != 4 {
		t.Errorf("primary propagated min_server_count = %d, want 4", primary.lastConfig().GetMinServerCount())
	}
	if secondary.lastConfig() != nil {
		t.Errorf("uncreated secondary unexpectedly received config: %v", secondary.lastConfig())
	}

	// Trigger fallback -> secondary is created and replays cached config (MinServerCount=4).
	openStreamError(t, pool, primary, status.Error(codes.Unavailable, "err"))
	pool.CheckRatesForTest()
	if secondary.lastConfig().GetMinServerCount() != 4 {
		t.Errorf("secondary replayed min_server_count = %d, want 4", secondary.lastConfig().GetMinServerCount())
	}

	// Subsequent config update propagates to both primary and secondary.
	cfg2 := &spb.SessionClientConfiguration_ChannelPoolConfiguration{
		MinServerCount:        7,
		MaxServerCount:        25,
		PerServerSessionCount: 10,
	}
	pool.UpdateConfig(cfg2)
	if primary.lastConfig().GetMinServerCount() != 7 || secondary.lastConfig().GetMinServerCount() != 7 {
		t.Errorf("propagated min_server_count = (%d, %d), want (7, 7)",
			primary.lastConfig().GetMinServerCount(), secondary.lastConfig().GetMinServerCount())
	}
}

func TestFallbackChannelPool_LazyFactory_LifecycleAndPropagation(t *testing.T) {
	primary := &stubConnPool{name: "primary", num: 5}
	secondary := &stubConnPool{name: "secondary", num: 2}
	var factoryCalls atomic.Int32
	listener := &recordingFallbackListener{}

	pool, err := newFallbackChannelPoolForTest(FallbackChannelPoolConfig{
		Enabled:       true,
		ErrorRate:     0.5,
		CheckInterval: 10 * time.Second,
		PrimaryName:   "session_directpath",
		FallbackName:  "session_cloudpath",
		Primary:       primary,
		FallbackFactory: func(context.Context) (gtransport.ConnPool, error) {
			factoryCalls.Add(1)
			return secondary, nil
		},
	}, listener)
	if err != nil {
		t.Fatalf("newFallbackChannelPoolForTest: %v", err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	pool.Start(context.Background())

	// Config update arrives BEFORE fallback exists; must be replayed onto secondary
	// once lazily created.
	pool.UpdateConfig(&spb.SessionClientConfiguration_ChannelPoolConfiguration{
		MinServerCount:        3,
		MaxServerCount:        15,
		PerServerSessionCount: 7,
		Mode: &spb.SessionClientConfiguration_ChannelPoolConfiguration_DirectAccessWithFallback_{
			DirectAccessWithFallback: &spb.SessionClientConfiguration_ChannelPoolConfiguration_DirectAccessWithFallback{
				ErrorRateThreshold: 0.5,
				CheckInterval:      durationpb.New(10 * time.Second),
			},
		},
	})

	// Healthy traffic: secondary factory must NOT be called.
	openStreamSuccess(t, pool, primary)
	pool.CheckRatesForTest()
	if factoryCalls.Load() != 0 || pool.FallbackPool() != nil {
		t.Fatalf("lazy factory called while primary healthy: calls=%d pool=%v", factoryCalls.Load(), pool.FallbackPool())
	}

	// Failure triggers lazy creation, Start, config replay, and switch.
	openStreamError(t, pool, primary, status.Error(codes.Unavailable, "dp broken"))
	pool.CheckRatesForTest()

	if factoryCalls.Load() != 1 {
		t.Fatalf("factoryCalls = %d, want 1", factoryCalls.Load())
	}
	if !pool.UsingFallback() || pool.FallbackPool() != secondary {
		t.Fatalf("expected active fallback pool secondary; usingFallback=%v", pool.UsingFallback())
	}
	if secondary.startCnt.Load() != 1 {
		t.Errorf("secondary.Start count = %d, want 1", secondary.startCnt.Load())
	}
	if secondary.lastConfig().GetMinServerCount() != 3 {
		t.Errorf("secondary replayed min_server_count = %d, want 3", secondary.lastConfig().GetMinServerCount())
	}

	// Disable -> back to primary, re-enable -> fail again: must reuse existing
	// secondary instead of invoking factory a second time.
	if err := pool.UpdateFallbackConfig(false, 0.5, 10*time.Second); err != nil {
		t.Fatalf("disable: %v", err)
	}
	if err := pool.UpdateFallbackConfig(true, 0.5, 10*time.Second); err != nil {
		t.Fatalf("re-enable: %v", err)
	}
	openStreamError(t, pool, primary, status.Error(codes.Unavailable, "dp broken again"))
	pool.CheckRatesForTest()
	if factoryCalls.Load() != 1 {
		t.Errorf("factoryCalls after reuse = %d, want 1", factoryCalls.Load())
	}
	if !pool.UsingFallback() {
		t.Error("expected fallback to secondary on second trigger")
	}

	if err := pool.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if secondary.closeCnt.Load() != 1 {
		t.Errorf("secondary.Close count = %d, want 1", secondary.closeCnt.Load())
	}
}

func TestFallbackChannelPool_LazyFactory_ErrorStaysOnPrimaryAndRetries(t *testing.T) {
	primary := &stubConnPool{name: "primary"}
	secondary := &stubConnPool{name: "secondary"}
	var factoryCalls atomic.Int32
	listener := &recordingFallbackListener{}

	pool, err := newFallbackChannelPoolForTest(FallbackChannelPoolConfig{
		Enabled:       true,
		ErrorRate:     0.5,
		CheckInterval: 10 * time.Second,
		PrimaryName:   "session_directpath",
		FallbackName:  "session_cloudpath",
		Primary:       primary,
		FallbackFactory: func(context.Context) (gtransport.ConnPool, error) {
			if factoryCalls.Add(1) == 1 {
				return nil, errors.New("transient dial error")
			}
			return secondary, nil
		},
	}, listener)
	if err != nil {
		t.Fatalf("newFallbackChannelPoolForTest: %v", err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	pool.Start(context.Background())

	openStreamError(t, pool, primary, status.Error(codes.Unavailable, "err"))
	pool.CheckRatesForTest()
	if pool.UsingFallback() || len(listener.snapshot()) != 0 {
		t.Fatalf("factory error should keep traffic on primary without emitting fallback event")
	}

	// Next check interval retries factory and succeeds.
	openStreamError(t, pool, primary, status.Error(codes.Unavailable, "err"))
	pool.CheckRatesForTest()
	if !pool.UsingFallback() || factoryCalls.Load() != 2 || len(listener.snapshot()) != 1 {
		t.Fatalf("second trigger should succeed: usingFallback=%v calls=%d events=%+v",
			pool.UsingFallback(), factoryCalls.Load(), listener.snapshot())
	}
}

func TestFallbackChannelPool_LazyFactory_RacesCloseAndDisableWithoutLeaking(t *testing.T) {
	t.Run("race with Close", func(t *testing.T) {
		primary := &stubConnPool{name: "primary"}
		secondary := &stubConnPool{name: "secondary"}
		inFactory := make(chan struct{})
		releaseFactory := make(chan struct{})

		pool, err := newFallbackChannelPoolForTest(FallbackChannelPoolConfig{
			Enabled:       true,
			ErrorRate:     0.5,
			CheckInterval: 10 * time.Second,
			Primary:       primary,
			FallbackFactory: func(context.Context) (gtransport.ConnPool, error) {
				close(inFactory)
				<-releaseFactory
				return secondary, nil
			},
		}, nil)
		if err != nil {
			t.Fatalf("newFallbackChannelPoolForTest: %v", err)
		}
		pool.Start(context.Background())
		openStreamError(t, pool, primary, status.Error(codes.Unavailable, "err"))

		checkDone := make(chan struct{})
		go func() {
			defer close(checkDone)
			pool.CheckRatesForTest()
		}()

		<-inFactory
		closeDone := make(chan error, 1)
		go func() {
			closeDone <- pool.Close()
		}()
		// Allow Close to set p.closed before releasing factory.
		deadline := time.Now().Add(2 * time.Second)
		for {
			pool.mu.Lock()
			closed := pool.closed
			pool.mu.Unlock()
			if closed {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("timed out waiting for Close to mark pool closed")
			}
			time.Sleep(time.Millisecond)
		}
		close(releaseFactory)
		<-checkDone
		if err := <-closeDone; err != nil {
			t.Fatalf("Close: %v", err)
		}
		if secondary.closeCnt.Load() != 1 {
			t.Errorf("secondary.Close count = %d, want 1 (must close created pool without double-close)", secondary.closeCnt.Load())
		}
	})

	t.Run("race with Disable", func(t *testing.T) {
		primary := &stubConnPool{name: "primary"}
		secondary := &stubConnPool{name: "secondary"}
		inFactory := make(chan struct{})
		releaseFactory := make(chan struct{})
		listener := &recordingFallbackListener{}

		pool, err := newFallbackChannelPoolForTest(FallbackChannelPoolConfig{
			Enabled:       true,
			ErrorRate:     0.5,
			CheckInterval: 10 * time.Second,
			Primary:       primary,
			FallbackFactory: func(context.Context) (gtransport.ConnPool, error) {
				close(inFactory)
				<-releaseFactory
				return secondary, nil
			},
		}, listener)
		if err != nil {
			t.Fatalf("newFallbackChannelPoolForTest: %v", err)
		}
		t.Cleanup(func() { _ = pool.Close() })
		pool.Start(context.Background())
		openStreamError(t, pool, primary, status.Error(codes.Unavailable, "err"))

		checkDone := make(chan struct{})
		go func() {
			defer close(checkDone)
			pool.CheckRatesForTest()
		}()

		<-inFactory
		if err := pool.UpdateFallbackConfig(false, 0.5, 10*time.Second); err != nil {
			t.Fatalf("disable: %v", err)
		}
		close(releaseFactory)
		<-checkDone

		if pool.UsingFallback() {
			t.Error("must stay on primary after concurrent disable")
		}
		if secondary.closeCnt.Load() != 1 {
			t.Errorf("secondary.Close count = %d, want 1", secondary.closeCnt.Load())
		}
		if len(listener.snapshot()) != 0 {
			t.Errorf("unexpected fallback events = %+v", listener.snapshot())
		}
	})
}

func TestFallbackChannelPool_ListenerCalledWithoutHoldingLocks(t *testing.T) {
	primary := &stubConnPool{name: "primary"}
	secondary := &stubConnPool{name: "secondary"}
	listener := &recordingFallbackListener{}
	pool := newTestFallbackPool(t, true, 0.5, primary, secondary, listener)

	// Re-entering pool read/config methods or acquiring internal locks inside
	// OnFallback must not deadlock (mirrors Java PR #13195).
	listener.onCall = func(_, _ string, reason ChannelFallbackReason) {
		if !pool.mu.TryLock() {
			t.Errorf("mu held during OnFallback(%s)", reason)
		} else {
			pool.mu.Unlock()
		}
		_ = pool.UsingFallback()
		_ = pool.ActivePool()
		_ = pool.FallbackPool()
		_ = pool.Num()
		if reason == ChannelFallbackReasonErrorRate {
			// Verify UpdateFallbackConfig can acquire pool.mu inside the listener.
			_ = pool.UpdateFallbackConfig(true, 0.7, 15*time.Second)
		}
	}

	pool.Start(context.Background())
	openStreamError(t, pool, primary, status.Error(codes.Unavailable, "err"))
	pool.CheckRatesForTest()
	if err := pool.UpdateFallbackConfig(false, 0.7, 15*time.Second); err != nil {
		t.Fatalf("UpdateFallbackConfig: %v", err)
	}
	if len(listener.snapshot()) != 2 {
		t.Errorf("events = %+v, want 2", listener.snapshot())
	}
}

func TestFallbackChannelPool_PeriodicLoopAndIntervalReconfigure(t *testing.T) {
	primary := &stubConnPool{name: "primary"}
	secondary := &stubConnPool{name: "secondary"}
	fallbackCh := make(chan fallbackEvent, 1)
	listener := PoolFallbackListenerFunc(func(from, to string, reason ChannelFallbackReason) {
		select {
		case fallbackCh <- fallbackEvent{from, to, reason}:
		default:
		}
	})

	// Start with a very long check interval, then shrink via UpdateFallbackConfig.
	pool, err := NewFallbackChannelPool(FallbackChannelPoolConfig{
		Enabled:       true,
		ErrorRate:     0.5,
		CheckInterval: 1 * time.Hour,
		PrimaryName:   "session_directpath",
		FallbackName:  "session_cloudpath",
		Primary:       primary,
		FallbackFactory: func(context.Context) (gtransport.ConnPool, error) {
			return secondary, nil
		},
	}, listener)
	if err != nil {
		t.Fatalf("NewFallbackChannelPool: %v", err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	pool.Start(context.Background())

	openStreamError(t, pool, primary, status.Error(codes.Unavailable, "err"))

	// Shorten interval; checkLoop should wake via reconfigureCh and trigger promptly.
	if err := pool.UpdateFallbackConfig(true, 0.5, 15*time.Millisecond); err != nil {
		t.Fatalf("UpdateFallbackConfig: %v", err)
	}

	select {
	case ev := <-fallbackCh:
		if ev != (fallbackEvent{"session_directpath", "session_cloudpath", ChannelFallbackReasonErrorRate}) {
			t.Errorf("event = %+v, want ERROR_RATE primary->fallback", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for periodic checkLoop to trigger fallback after interval shrink")
	}
}

func TestFallbackChannelPool_ConcurrentAccessRace(t *testing.T) {
	primary := &stubConnPool{
		name: "primary",
		num:  3,
		newStreamFn: func(ctx context.Context, _ *grpc.StreamDesc, _ string, _ ...grpc.CallOption) (grpc.ClientStream, error) {
			return &stubClientStream{
				ctx:    ctx,
				recvFn: func(any) error { return status.Error(codes.Unavailable, "fail") },
			}, nil
		},
	}
	secondary := &stubConnPool{name: "secondary", num: 2}
	pool, err := NewFallbackChannelPool(FallbackChannelPoolConfig{
		Enabled:       true,
		ErrorRate:     0.5,
		CheckInterval: 5 * time.Millisecond,
		PrimaryName:   "session_directpath",
		FallbackName:  "session_cloudpath",
		Primary:       primary,
		FallbackFactory: func(context.Context) (gtransport.ConnPool, error) {
			return secondary, nil
		},
	}, nil)
	if err != nil {
		t.Fatalf("NewFallbackChannelPool: %v", err)
	}
	pool.Start(context.Background())

	var wg sync.WaitGroup
	stop := make(chan struct{})
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					st, err := pool.NewStream(context.Background(), &grpc.StreamDesc{}, "/m")
					if err == nil {
						_ = st.SendMsg(&spb.SessionRequest{})
						_ = st.RecvMsg(&spb.SessionResponse{})
					}
					_ = pool.Invoke(context.Background(), "/m", nil, nil)
					_ = pool.Num()
				}
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			if i%2 == 0 {
				pool.UpdateConfig(&spb.SessionClientConfiguration_ChannelPoolConfiguration{
					MinServerCount: 2,
					Mode: &spb.SessionClientConfiguration_ChannelPoolConfiguration_DirectAccessWithFallback_{
						DirectAccessWithFallback: &spb.SessionClientConfiguration_ChannelPoolConfiguration_DirectAccessWithFallback{
							ErrorRateThreshold: 0.5,
							CheckInterval:      durationpb.New(time.Second),
						},
					},
				})
				_ = pool.UpdateFallbackConfig(true, 0.5, 5*time.Millisecond)
			} else {
				pool.UpdateConfig(&spb.SessionClientConfiguration_ChannelPoolConfiguration{
					MinServerCount: 2,
					Mode: &spb.SessionClientConfiguration_ChannelPoolConfiguration_DirectAccessOnly_{
						DirectAccessOnly: &spb.SessionClientConfiguration_ChannelPoolConfiguration_DirectAccessOnly{},
					},
				})
			}
			pool.CheckRatesForTest()
			time.Sleep(time.Millisecond)
		}
	}()

	time.Sleep(50 * time.Millisecond)
	close(stop)
	wg.Wait()
	if err := pool.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}
