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

package session

import (
	"context"
	"encoding/base64"
	"io"
	"log"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	btpb "cloud.google.com/go/bigtable/apiv2/bigtablepb"
	metrics "cloud.google.com/go/bigtable/internal/metrics"
	btransport "cloud.google.com/go/bigtable/internal/transport"
	"go.opentelemetry.io/otel/attribute"
	otelmetric "go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
)

// fakeFallbackSessionServer serves GetClientConfiguration and OpenTable for
// end-to-end FallbackChannelPool wiring tests in package session.
type fakeFallbackSessionServer struct {
	btpb.UnimplementedBigtableServer

	transportType btpb.PeerInfo_TransportType
	afeID         int64
	rowKeyTag     string

	failOpenTable atomic.Bool
	openCount     atomic.Int32
	readCount     atomic.Int32

	mu  sync.Mutex
	cfg *btpb.ClientConfiguration
}

func (s *fakeFallbackSessionServer) setConfig(cfg *btpb.ClientConfiguration) {
	s.mu.Lock()
	s.cfg = cfg
	s.mu.Unlock()
}

func (s *fakeFallbackSessionServer) GetClientConfiguration(context.Context, *btpb.GetClientConfigurationRequest) (*btpb.ClientConfiguration, error) {
	s.mu.Lock()
	cfg := s.cfg
	s.mu.Unlock()
	if cfg == nil {
		return &btpb.ClientConfiguration{}, nil
	}
	return proto.Clone(cfg).(*btpb.ClientConfiguration), nil
}

func (s *fakeFallbackSessionServer) OpenTable(stream btpb.Bigtable_OpenTableServer) error {
	s.openCount.Add(1)
	if s.failOpenTable.Load() {
		return status.Error(codes.Unavailable, "simulated directpath open failure")
	}

	// Read OpenSessionRequest.
	if _, err := stream.Recv(); err != nil {
		return err
	}

	peerInfoBytes, err := proto.Marshal(&btpb.PeerInfo{
		ApplicationFrontendId: s.afeID,
		TransportType:         s.transportType,
	})
	if err != nil {
		return err
	}
	if err := stream.SendHeader(metadata.Pairs(
		"bigtable-peer-info",
		base64.URLEncoding.EncodeToString(peerInfoBytes),
	)); err != nil {
		return err
	}
	if err := stream.Send(&btpb.SessionResponse{
		Payload: &btpb.SessionResponse_OpenSession{
			OpenSession: &btpb.OpenSessionResponse{},
		},
	}); err != nil {
		return err
	}

	for {
		req, err := stream.Recv()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if req.GetCloseSession() != nil {
			return nil
		}
		vrpc := req.GetVirtualRpc()
		if vrpc == nil {
			continue
		}
		s.readCount.Add(1)
		tableRespBytes, err := proto.Marshal(&btpb.TableResponse{
			Payload: &btpb.TableResponse_ReadRow{
				ReadRow: &btpb.SessionReadRowResponse{
					Row: &btpb.Row{Key: []byte(s.rowKeyTag)},
				},
			},
		})
		if err != nil {
			return err
		}
		if err := stream.Send(&btpb.SessionResponse{
			Payload: &btpb.SessionResponse_VirtualRpc{
				VirtualRpc: &btpb.VirtualRpcResponse{
					RpcId:   vrpc.GetRpcId(),
					Payload: tableRespBytes,
				},
			},
		}); err != nil {
			return err
		}
	}
}

func startFakeFallbackServer(t *testing.T, srv *fakeFallbackSessionServer) string {
	t.Helper()
	lis, err := net.Listen("tcp", "localhost:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	grpcSrv := grpc.NewServer()
	btpb.RegisterBigtableServer(grpcSrv, srv)
	go func() { _ = grpcSrv.Serve(lis) }()
	t.Cleanup(func() {
		grpcSrv.Stop()
		_ = lis.Close()
	})
	return lis.Addr().String()
}

type fakePrimaryDirectAccessChecker struct {
	addr string
}

func (c *fakePrimaryDirectAccessChecker) dial() (*btransport.BigtableConn, error) {
	conn, err := grpc.NewClient(c.addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, err
	}
	return btransport.NewBigtableConn(conn), nil
}

func (c *fakePrimaryDirectAccessChecker) CheckCompatibility(context.Context) (*btransport.BigtableConn, bool) {
	conn, err := c.dial()
	if err != nil {
		return nil, false
	}
	return conn, true
}

func (c *fakePrimaryDirectAccessChecker) Dialer() func() (*btransport.BigtableConn, error) {
	return c.dial
}

func (c *fakePrimaryDirectAccessChecker) LastProbeConfig() *btpb.ClientConfiguration {
	return nil
}

func collectSessionMetrics(t *testing.T, reader *sdkmetric.ManualReader) metricdata.ResourceMetrics {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	return rm
}

func TestSessionClient_DirectAccessLazyFallbackAndDisableEndToEnd(t *testing.T) {
	primarySrv := &fakeFallbackSessionServer{
		transportType: btpb.PeerInfo_TRANSPORT_TYPE_SESSION_DIRECT_ACCESS,
		afeID:         101,
		rowKeyTag:     "from-primary",
	}
	fallbackSrv := &fakeFallbackSessionServer{
		transportType: btpb.PeerInfo_TRANSPORT_TYPE_SESSION_CLOUD_PATH,
		afeID:         202,
		rowKeyTag:     "from-fallback",
	}

	serverCfg := &btpb.ClientConfiguration{
		Polling: &btpb.ClientConfiguration_PollingConfiguration_{
			PollingConfiguration: &btpb.ClientConfiguration_PollingConfiguration{
				PollingInterval:  durationpb.New(5 * time.Minute),
				ValidityDuration: durationpb.New(10 * time.Minute),
			},
		},
		SessionConfiguration: &btpb.SessionClientConfiguration{
			ChannelConfiguration: &btpb.SessionClientConfiguration_ChannelPoolConfiguration{
				MinServerCount:        3,
				MaxServerCount:        10,
				PerServerSessionCount: 5,
				Mode: &btpb.SessionClientConfiguration_ChannelPoolConfiguration_DirectAccessWithFallback_{
					DirectAccessWithFallback: &btpb.SessionClientConfiguration_ChannelPoolConfiguration_DirectAccessWithFallback{
						ErrorRateThreshold: 0.5,
						CheckInterval:      durationpb.New(time.Second),
					},
				},
			},
			SessionPoolConfiguration: &btpb.SessionClientConfiguration_SessionPoolConfiguration{
				MinSessionCount:           1,
				MaxSessionCount:           4,
				NewSessionCreationBudget:  50,
				NewSessionCreationPenalty: durationpb.New(50 * time.Millisecond),
			},
		},
	}
	primarySrv.setConfig(serverCfg)
	fallbackSrv.setConfig(serverCfg)

	primaryAddr := startFakeFallbackServer(t, primarySrv)
	fallbackAddr := startFakeFallbackServer(t, fallbackSrv)

	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })

	origMetricsFactory := newMetricsFactory
	newMetricsFactory = func(_ context.Context, project, instance, appProfile, _ string, _ metrics.MetricsProvider, _ ...option.ClientOption) (*metrics.Factory, error) {
		return metrics.NewFactoryForTest(project, instance, appProfile, mp)
	}
	t.Cleanup(func() { newMetricsFactory = origMetricsFactory })

	origDAChecker := newDirectAccessChecker
	newDirectAccessChecker = func(func() (*btransport.BigtableConn, error), string, string, metadata.MD, otelmetric.MeterProvider, *log.Logger) btransport.DirectAccessChecker {
		return &fakePrimaryDirectAccessChecker{addr: primaryAddr}
	}
	t.Cleanup(func() { newDirectAccessChecker = origDAChecker })

	ff := btransport.NewFeatureFlagsProto(btransport.FeatureFlagsInput{
		ClientSideMetricsEnabled: true,
		EnableDirectAccess:       true,
	})
	client, err := NewClient(
		context.Background(),
		"test-project",
		"test-instance",
		"test-profile",
		"",
		metrics.NoopMetricsProvider{},
		ff,
		nil,
		option.WithEndpoint(fallbackAddr),
		option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())),
	)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	sc := client.(*sessionClient)
	t.Cleanup(func() { _ = sc.Close() })

	fbPool, ok := sc.channelPool.(*btransport.FallbackChannelPool)
	if !ok {
		t.Fatalf("sc.channelPool type = %T, want *btransport.FallbackChannelPool", sc.channelPool)
	}

	// 1. Healthy primary: ReadRow succeeds on primarySrv and fallback pool stays uncreated (lazy).
	tbl1 := sc.OpenTable("t-primary")
	readCtx, readCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer readCancel()
	resp, err := tbl1.ReadRow(readCtx, &btpb.SessionReadRowRequest{Key: []byte("k1")})
	if err != nil {
		t.Fatalf("ReadRow on healthy primary: %v", err)
	}
	if string(resp.GetRow().GetKey()) != "from-primary" {
		t.Fatalf("ReadRow key = %q, want %q", resp.GetRow().GetKey(), "from-primary")
	}
	if fbPool.UsingFallback() || fbPool.FallbackPool() != nil {
		t.Fatalf("expected lazy fallback pool to stay nil while primary healthy: using=%v pool=%v",
			fbPool.UsingFallback(), fbPool.FallbackPool())
	}
	if fallbackSrv.openCount.Load() != 0 {
		t.Fatalf("fallbackSrv.openCount = %d, want 0 while primary healthy", fallbackSrv.openCount.Load())
	}

	// ChannelDebug before fallback reports the single primary session pool.
	debugBefore := sc.ChannelDebug().Snapshot()
	if len(debugBefore) != 1 || debugBefore[0].Role != "session" {
		t.Fatalf("ChannelDebug before fallback = %+v, want 1 entry with Role='session'", debugBefore)
	}

	// 2. Break primary OpenTable; open a new table so its session pool attempts
	// OpenTable on primarySrv, driving FallbackChannelPool to lazily construct
	// the CloudPath fallback pool (sized to server MinServerCount=3) and switch.
	primarySrv.failOpenTable.Store(true)
	tbl2 := sc.OpenTable("t-fallback")

	deadline := time.Now().Add(5 * time.Second)
	var fallbackResp *btpb.SessionReadRowResponse
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		r, rerr := tbl2.ReadRow(ctx, &btpb.SessionReadRowRequest{Key: []byte("k2")})
		cancel()
		if rerr == nil && string(r.GetRow().GetKey()) == "from-fallback" {
			fallbackResp = r
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if fallbackResp == nil {
		t.Fatalf("timed out waiting for FallbackChannelPool to fall back and serve ReadRow from fallbackSrv (usingFallback=%v, primaryOpens=%d, fallbackOpens=%d)",
			fbPool.UsingFallback(), primarySrv.openCount.Load(), fallbackSrv.openCount.Load())
	}

	if !fbPool.UsingFallback() {
		t.Fatal("UsingFallback() = false, want true")
	}
	if got := sc.ChannelPool().Num(); got != 3 {
		t.Errorf("lazy fallback pool initial Num() = %d, want 3 (server MinServerCount)", got)
	}

	// ChannelDebug after fallback exposes both pools with active/inactive roles.
	debugAfter := sc.ChannelDebug().Snapshot()
	if len(debugAfter) != 2 || debugAfter[0].Role != "session (fallback, active)" || debugAfter[1].Role != "session (primary, inactive)" {
		t.Fatalf("ChannelDebug after fallback = %+v, want [fallback active, primary inactive]", debugAfter)
	}

	// Verify OTel metrics: channel_fallback_count recorded ERROR_RATE, and lazy
	// fallback pool did not emit duplicate startup_time or direct_access/compatible=0.
	rm := collectSessionMetrics(t, reader)
	var (
		errRateCount    int64
		startupCount    uint64
		hasDACompatZero bool
	)
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			switch m.Name {
			case "channel_fallback_count":
				if sum, ok := m.Data.(metricdata.Sum[int64]); ok {
					for _, dp := range sum.DataPoints {
						from, _ := dp.Attributes.Value(attribute.Key("from"))
						to, _ := dp.Attributes.Value(attribute.Key("to"))
						reason, _ := dp.Attributes.Value(attribute.Key("reason"))
						if from.AsString() == "session_directpath" && to.AsString() == "session_cloudpath" && reason.AsString() == "ERROR_RATE" {
							errRateCount += dp.Value
						}
					}
				}
			case "startup_time":
				if hist, ok := m.Data.(metricdata.Histogram[float64]); ok {
					for _, dp := range hist.DataPoints {
						startupCount += dp.Count
					}
				}
			case "direct_access/compatible":
				if g, ok := m.Data.(metricdata.Gauge[int64]); ok {
					for _, dp := range g.DataPoints {
						if dp.Value == 0 {
							hasDACompatZero = true
						}
					}
				}
			}
		}
	}
	if errRateCount != 1 {
		t.Errorf("channel_fallback_count(ERROR_RATE) = %d, want 1", errRateCount)
	}
	if startupCount != 1 {
		t.Errorf("startup_time sample count = %d, want 1 (lazy fallback pool must not duplicate startup_time)", startupCount)
	}
	if hasDACompatZero {
		t.Error("lazy fallback pool emitted spurious direct_access/compatible=0")
	}

	// 3. Server disables fallback (DirectAccessOnly): switch back to primarySrv
	// and emit FALLBACK_DISABLE.
	primarySrv.failOpenTable.Store(false)
	fbPool.UpdateConfig(&btpb.SessionClientConfiguration_ChannelPoolConfiguration{
		MinServerCount:        3,
		MaxServerCount:        10,
		PerServerSessionCount: 5,
		Mode: &btpb.SessionClientConfiguration_ChannelPoolConfiguration_DirectAccessOnly_{
			DirectAccessOnly: &btpb.SessionClientConfiguration_ChannelPoolConfiguration_DirectAccessOnly{},
		},
	})
	if fbPool.UsingFallback() {
		t.Fatal("UsingFallback() = true after DirectAccessOnly, want false")
	}

	debugRecovered := sc.ChannelDebug().Snapshot()
	if len(debugRecovered) != 2 || debugRecovered[0].Role != "session (primary, active)" || debugRecovered[1].Role != "session (fallback, inactive)" {
		t.Fatalf("ChannelDebug after disable = %+v, want [primary active, fallback inactive]", debugRecovered)
	}

	tbl3 := sc.OpenTable("t-recovered")
	recCtx, recCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer recCancel()
	recResp, err := tbl3.ReadRow(recCtx, &btpb.SessionReadRowRequest{Key: []byte("k3")})
	if err != nil {
		t.Fatalf("ReadRow after switching back to primary: %v", err)
	}
	if string(recResp.GetRow().GetKey()) != "from-primary" {
		t.Fatalf("recovered ReadRow key = %q, want %q", recResp.GetRow().GetKey(), "from-primary")
	}

	rm2 := collectSessionMetrics(t, reader)
	var disableCount int64
	for _, sm := range rm2.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "channel_fallback_count" {
				continue
			}
			if sum, ok := m.Data.(metricdata.Sum[int64]); ok {
				for _, dp := range sum.DataPoints {
					from, _ := dp.Attributes.Value(attribute.Key("from"))
					to, _ := dp.Attributes.Value(attribute.Key("to"))
					reason, _ := dp.Attributes.Value(attribute.Key("reason"))
					if from.AsString() == "session_cloudpath" && to.AsString() == "session_directpath" && reason.AsString() == "FALLBACK_DISABLE" {
						disableCount += dp.Value
					}
				}
			}
		}
	}
	if disableCount != 1 {
		t.Errorf("channel_fallback_count(FALLBACK_DISABLE) = %d, want 1", disableCount)
	}

	// Verify Close tears down both primary and lazily-created fallback pools.
	primaryRaw := unwrapBigtableChannelPool(fbPool.PrimaryPool())
	fallbackRaw := unwrapBigtableChannelPool(fbPool.FallbackPool())
	if err := sc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if primaryRaw.Num() != 0 || fallbackRaw.Num() != 0 {
		t.Errorf("pools still open after Close: primary=%d fallback=%d", primaryRaw.Num(), fallbackRaw.Num())
	}
}

func TestSessionClient_NonDirectAccessSkipsFallbackChannelPool(t *testing.T) {
	srv := &fakeFallbackSessionServer{
		transportType: btpb.PeerInfo_TRANSPORT_TYPE_SESSION_CLOUD_PATH,
		afeID:         303,
		rowKeyTag:     "cloudpath",
	}
	addr := startFakeFallbackServer(t, srv)

	ff := btransport.NewFeatureFlagsProto(btransport.FeatureFlagsInput{
		EnableDirectAccess: false,
	})
	client, err := NewClient(
		context.Background(),
		"test-project",
		"test-instance",
		"test-profile",
		"",
		metrics.NoopMetricsProvider{},
		ff,
		nil,
		option.WithEndpoint(addr),
		option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())),
	)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	sc := client.(*sessionClient)
	t.Cleanup(func() { _ = sc.Close() })

	if _, isFB := sc.channelPool.(*btransport.FallbackChannelPool); isFB {
		t.Fatalf("non-DirectAccess sessionClient unexpectedly wrapped pool in FallbackChannelPool")
	}
	managed, ok := sc.channelPool.(*btransport.ManagedSessionChannelPool)
	if !ok {
		t.Fatalf("sc.channelPool type = %T, want *btransport.ManagedSessionChannelPool", sc.channelPool)
	}
	if managed.IsDirectAccess() {
		t.Error("IsDirectAccess() = true, want false")
	}
	if bp := sc.ChannelPool(); bp == nil || bp.Num() != defaultSessionChannelPoolSize {
		t.Errorf("ChannelPool() = %v, want non-nil pool with %d conns", bp, defaultSessionChannelPoolSize)
	}
	if err := sc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}
