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
	"testing"
	"time"

	spb "cloud.google.com/go/bigtable/apiv2/bigtablepb"
	btopt "cloud.google.com/go/bigtable/internal/option"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	gtransport "google.golang.org/api/transport/grpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
)

func collectMetricNames(t *testing.T, reader *sdkmetric.ManualReader) map[string]bool {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	names := make(map[string]bool)
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			names[m.Name] = true
		}
	}
	return names
}

type fakeCompatibleDirectAccessChecker struct {
	dial func() (*BigtableConn, error)
}

func (c *fakeCompatibleDirectAccessChecker) CheckCompatibility(context.Context) (*BigtableConn, bool) {
	conn, err := c.dial()
	if err != nil {
		return nil, false
	}
	return conn, true
}

func (c *fakeCompatibleDirectAccessChecker) Dialer() func() (*BigtableConn, error) {
	return c.dial
}

func (c *fakeCompatibleDirectAccessChecker) LastProbeConfig() *spb.ClientConfiguration {
	return nil
}

func TestNoOpDirectAccessChecker_DoesNotEmitMetric(t *testing.T) {
	fake := &fakeService{}
	addr := setupTestServer(t, fake)
	dialFunc := func() (*BigtableConn, error) { return dialBigtableserver(addr) }

	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })

	pool, err := NewBigtableChannelPool(
		context.Background(),
		1,
		btopt.RoundRobin,
		dialFunc,
		time.Now(),
		WithMeterProvider(mp),
		WithChannelPrimer(NoOpChannelPrimer{}),
		WithDirectAccessChecker(NewNoOpDirectAccessChecker()),
		WithSuppressStartupMetrics(),
	)
	if err != nil {
		t.Fatalf("NewBigtableChannelPool: %v", err)
	}
	t.Cleanup(func() { _ = pool.Close() })

	if pool.IsDirectAccess() {
		t.Error("IsDirectAccess() = true, want false")
	}

	names := collectMetricNames(t, reader)
	if names["direct_access/compatible"] {
		t.Errorf("NoOpDirectAccessChecker must not emit direct_access/compatible; got metrics %v", names)
	}
	if names["startup_time"] {
		t.Errorf("WithSuppressStartupMetrics must not emit startup_time; got metrics %v", names)
	}
	if names["pacemaker_delay"] {
		t.Errorf("WithSuppressStartupMetrics must not start Pacemaker; got metrics %v", names)
	}
}

func TestBigtableChannelPool_IsDirectAccess(t *testing.T) {
	fake := &fakeService{}
	addr := setupTestServer(t, fake)
	dialFunc := func() (*BigtableConn, error) { return dialBigtableserver(addr) }

	pool, err := NewBigtableChannelPool(
		context.Background(),
		1,
		btopt.RoundRobin,
		dialFunc,
		time.Now(),
		WithChannelPrimer(NoOpChannelPrimer{}),
		WithDirectAccessChecker(&fakeCompatibleDirectAccessChecker{dial: dialFunc}),
		WithSuppressStartupMetrics(),
	)
	if err != nil {
		t.Fatalf("NewBigtableChannelPool: %v", err)
	}
	t.Cleanup(func() { _ = pool.Close() })

	if !pool.IsDirectAccess() {
		t.Error("IsDirectAccess() = false, want true")
	}
}

func TestManagedSessionChannelPool_SessionAwareLifecycle(t *testing.T) {
	fake := &fakeService{}
	addr := setupTestServer(t, fake)
	dialFunc := func() (*BigtableConn, error) { return dialBigtableserver(addr) }

	rawPool, err := NewBigtableChannelPool(
		context.Background(),
		2,
		btopt.RoundRobin,
		dialFunc,
		time.Now(),
		WithChannelPrimer(NoOpChannelPrimer{}),
		WithDirectAccessChecker(NewNoOpDirectAccessChecker()),
		WithSuppressStartupMetrics(),
	)
	if err != nil {
		t.Fatalf("NewBigtableChannelPool: %v", err)
	}

	managed := NewManagedSessionChannelPool(rawPool, false)
	if managed.ChannelPool() != rawPool {
		t.Fatal("ChannelPool() did not return underlying BigtableChannelPool")
	}
	if managed.Num() != 2 {
		t.Errorf("Num() = %d, want 2", managed.Num())
	}
	if managed.Conn() == nil {
		t.Error("Conn() = nil, want non-nil")
	}

	managed.Start(context.Background())
	managed.Start(context.Background()) // idempotent

	managed.UpdateConfig(&spb.SessionClientConfiguration_ChannelPoolConfiguration{
		MinServerCount:        3,
		MaxServerCount:        10,
		PerServerSessionCount: 5,
	})
	snap := managed.sam.config.Load()
	if snap == nil || snap.minServerCount != 3 || snap.maxServerCount != 10 || snap.perServerSessionCount != 5 {
		t.Fatalf("SessionAwareScaleMonitor config = %+v, want {3, 10, 5}", snap)
	}

	// Invalid config must be ignored without overwriting valid snapshot.
	managed.UpdateConfig(&spb.SessionClientConfiguration_ChannelPoolConfiguration{
		MinServerCount: 10,
		MaxServerCount: 2,
	})
	snap = managed.sam.config.Load()
	if snap == nil || snap.minServerCount != 3 || snap.maxServerCount != 10 {
		t.Fatalf("invalid config mutated snapshot to %+v", snap)
	}

	if err := managed.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := managed.Close(); err != nil { // idempotent
		t.Fatalf("second Close: %v", err)
	}
	if rawPool.Num() != 0 {
		t.Errorf("rawPool.Num() after Close = %d, want 0", rawPool.Num())
	}
}

func TestManagedSessionChannelPool_DynamicFallbackModeAndCloseBeforeStart(t *testing.T) {
	fake := &fakeService{}
	addr := setupTestServer(t, fake)
	dialFunc := func() (*BigtableConn, error) { return dialBigtableserver(addr) }

	rawPool, err := NewBigtableChannelPool(
		context.Background(),
		2,
		btopt.RoundRobin,
		dialFunc,
		time.Now(),
		WithChannelPrimer(NoOpChannelPrimer{}),
		WithDirectAccessChecker(NewNoOpDirectAccessChecker()),
		WithSuppressStartupMetrics(),
	)
	if err != nil {
		t.Fatalf("NewBigtableChannelPool: %v", err)
	}

	managed := NewManagedSessionChannelPool(rawPool, true)
	if managed.sam != nil || managed.dsm == nil {
		t.Fatalf("disableSessionAware=true: sam=%v dsm=%v, want nil / non-nil", managed.sam, managed.dsm)
	}

	// UpdateConfig is a safe no-op when session-aware sizing is disabled.
	managed.UpdateConfig(&spb.SessionClientConfiguration_ChannelPoolConfiguration{MinServerCount: 4})

	if err := managed.Close(); err != nil {
		t.Fatalf("Close before Start: %v", err)
	}
	// Start after Close must be a safe no-op.
	managed.Start(context.Background())
}

func TestManagedSessionChannelPool_ComposedInFallbackChannelPool(t *testing.T) {
	fake := &fakeService{}
	addr := setupTestServer(t, fake)
	dialFunc := func() (*BigtableConn, error) { return dialBigtableserver(addr) }

	primaryRaw, err := NewBigtableChannelPool(
		context.Background(),
		2,
		btopt.RoundRobin,
		dialFunc,
		time.Now(),
		WithChannelPrimer(NoOpChannelPrimer{}),
		WithDirectAccessChecker(&fakeCompatibleDirectAccessChecker{dial: dialFunc}),
		WithSuppressStartupMetrics(),
	)
	if err != nil {
		t.Fatalf("primary NewBigtableChannelPool: %v", err)
	}
	primary := NewManagedSessionChannelPool(primaryRaw, false)

	var secondaryManaged *ManagedSessionChannelPool
	fb, err := newFallbackChannelPoolForTest(FallbackChannelPoolConfig{
		Enabled:       true,
		ErrorRate:     0.5,
		CheckInterval: 10 * time.Second,
		PrimaryName:   "session_directpath",
		FallbackName:  "session_cloudpath",
		Primary:       primary,
		FallbackFactory: func(ctx context.Context) (gtransport.ConnPool, error) {
			secRaw, err := NewBigtableChannelPool(
				ctx,
				1,
				btopt.RoundRobin,
				dialFunc,
				time.Now(),
				WithChannelPrimer(NoOpChannelPrimer{}),
				WithDirectAccessChecker(NewNoOpDirectAccessChecker()),
				WithSuppressStartupMetrics(),
			)
			if err != nil {
				return nil, err
			}
			secondaryManaged = NewManagedSessionChannelPool(secRaw, false)
			return secondaryManaged, nil
		},
	}, nil)
	if err != nil {
		t.Fatalf("newFallbackChannelPoolForTest: %v", err)
	}
	fb.Start(context.Background())

	// Push server config before fallback occurs.
	fb.UpdateConfig(&spb.SessionClientConfiguration_ChannelPoolConfiguration{
		MinServerCount:        4,
		MaxServerCount:        12,
		PerServerSessionCount: 6,
		Mode: &spb.SessionClientConfiguration_ChannelPoolConfiguration_DirectAccessWithFallback_{
			DirectAccessWithFallback: &spb.SessionClientConfiguration_ChannelPoolConfiguration_DirectAccessWithFallback{
				ErrorRateThreshold: 0.5,
				CheckInterval:      durationpb.New(10 * time.Second),
			},
		},
	})

	// Simulate stream failure against the fake server (unimplemented RPC fails RecvMsg).
	st, err := fb.NewStream(context.Background(), &grpc.StreamDesc{ServerStreams: true, ClientStreams: true}, "/google.bigtable.v2.Bigtable/OpenTable")
	if err != nil {
		t.Fatalf("NewStream: %v", err)
	}
	recvErr := st.RecvMsg(&spb.SessionResponse{})
	if status.Code(recvErr) == codes.OK {
		t.Fatalf("expected non-OK RecvMsg error from unimplemented fakeService, got %v", recvErr)
	}

	fb.CheckRatesForTest()
	if !fb.UsingFallback() || secondaryManaged == nil {
		t.Fatalf("expected fallback to lazily created ManagedSessionChannelPool; usingFallback=%v sec=%v", fb.UsingFallback(), secondaryManaged)
	}
	if snap := secondaryManaged.sam.config.Load(); snap == nil || snap.minServerCount != 4 || snap.maxServerCount != 12 {
		t.Fatalf("secondary SessionAwareScaleMonitor config = %+v, want {4, 12, 6}", snap)
	}
	if err := fb.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if primaryRaw.Num() != 0 || secondaryManaged.ChannelPool().Num() != 0 {
		t.Errorf("pools not closed: primary=%d secondary=%d", primaryRaw.Num(), secondaryManaged.ChannelPool().Num())
	}
}
