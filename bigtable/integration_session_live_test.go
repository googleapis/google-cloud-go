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

package bigtable

import (
	"context"
	"encoding/base64"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	btpb "cloud.google.com/go/bigtable/apiv2/bigtablepb"
	metrics "cloud.google.com/go/bigtable/internal/metrics"
	btransport "cloud.google.com/go/bigtable/internal/transport"
	"cloud.google.com/go/internal/uid"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
)

const (
	liveSessionTestFamily     = "fam1"
	liveSessionRoutingTimeout = 15 * time.Second
)

var (
	liveSessionRowSpace = uid.NewSpace("session-it-", &uid.Options{Short: true})
	classicDataMethods  = map[string]bool{
		"ReadRows":           true,
		"MutateRow":          true,
		"MutateRows":         true,
		"CheckAndMutateRow":  true,
		"ReadModifyWriteRow": true,
	}
)

// TestIntegration_Session_ReadAndMutateRow verifies against a live backend
// (when -it.expected-protocol=SESSION is set) that Apply and ReadRow execute as
// session VirtualRpcs with no classic fallback and a valid session PeerInfo.
func TestIntegration_Session_ReadAndMutateRow(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	cfg, _, tbl, rec := setupLiveSessionTest(ctx, t, btransport.ScopeMethodMutateRow, btransport.ScopeMethodReadRow)
	rowKey := liveSessionRowSpace.New()
	if err := tbl.Apply(ctx, rowKey, setCellMutation(1000, "value")); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	row, err := tbl.ReadRow(ctx, rowKey)
	if err != nil {
		t.Fatalf("ReadRow: %v", err)
	}
	assertSingleCellValue(t, "ReadRow", row, "value")
	rec.assertSessionOnly(t, cfg.AttemptDirectPath, "MutateRow", "ReadRow")
}

// TestIntegration_Session_CheckAndMutateRow verifies that matched and unmatched
// conditional Apply calls route through session CheckAndMutateRow VirtualRpcs.
func TestIntegration_Session_CheckAndMutateRow(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	cfg, seedTbl, tbl, rec := setupLiveSessionTest(ctx, t, btransport.ScopeMethodCheckAndMutateRow)
	rowKey := liveSessionRowSpace.New()
	if err := seedTbl.Apply(ctx, rowKey, setCellMutation(1000, "initial")); err != nil {
		t.Fatalf("seed Apply: %v", err)
	}

	var matched bool
	condMatch := NewCondMutation(ValueFilter("initial"), setCellMutation(2000, "updated"), nil)
	if err := tbl.Apply(ctx, rowKey, condMatch, GetCondMutationResult(&matched)); err != nil {
		t.Fatalf("conditional Apply (match): %v", err)
	}
	if !matched {
		t.Fatal("conditional Apply (match): predicateMatched = false, want true")
	}

	condMiss := NewCondMutation(ValueFilter("does-not-match"), nil, setCellMutation(3000, "fallback"))
	if err := tbl.Apply(ctx, rowKey, condMiss, GetCondMutationResult(&matched)); err != nil {
		t.Fatalf("conditional Apply (miss): %v", err)
	}
	if matched {
		t.Fatal("conditional Apply (miss): predicateMatched = true, want false")
	}

	row, err := seedTbl.ReadRow(ctx, rowKey, RowFilter(LatestNFilter(1)))
	if err != nil {
		t.Fatalf("verify ReadRow: %v", err)
	}
	assertSingleCellValue(t, "ReadRow after CheckAndMutateRow", row, "fallback")
	rec.assertSessionOnly(t, cfg.AttemptDirectPath, "CheckAndMutateRow", "CheckAndMutateRow")
}

// TestIntegration_Session_ReadModifyWriteRow verifies that ApplyReadModifyWrite
// routes through a session ReadModifyWriteRow VirtualRpc.
func TestIntegration_Session_ReadModifyWriteRow(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	cfg, seedTbl, tbl, rec := setupLiveSessionTest(ctx, t, btransport.ScopeMethodReadModifyWriteRow)
	rowKey := liveSessionRowSpace.New()
	if err := seedTbl.Apply(ctx, rowKey, setCellMutation(1000, "hello")); err != nil {
		t.Fatalf("seed Apply: %v", err)
	}

	rmw := NewReadModifyWrite()
	rmw.AppendValue(liveSessionTestFamily, "q", []byte("-world"))
	row, err := tbl.ApplyReadModifyWrite(ctx, rowKey, rmw)
	if err != nil {
		t.Fatalf("ApplyReadModifyWrite: %v", err)
	}
	assertSingleCellValue(t, "ApplyReadModifyWrite", row, "hello-world")
	rec.assertSessionOnly(t, cfg.AttemptDirectPath, "ReadModifyWriteRow")
}

func setCellMutation(ts Timestamp, val string) *Mutation {
	m := NewMutation()
	m.Set(liveSessionTestFamily, "q", ts, []byte(val))
	return m
}

func assertSingleCellValue(t *testing.T, op string, row Row, want string) {
	t.Helper()
	if cells := row[liveSessionTestFamily]; len(cells) != 1 || string(cells[0].Value) != want {
		t.Fatalf("%s got %+v, want single cell value %q", op, row, want)
	}
}

func setupLiveSessionTest(ctx context.Context, t *testing.T, scopes ...string) (IntegrationTestConfig, *Table, *Table, *sessionTrafficRecorder) {
	t.Helper()
	if !strings.EqualFold(strings.TrimSpace(integrationConfig.ExpectedProtocol), "SESSION") {
		t.Skip("skipping: requires -it.expected-protocol=SESSION")
	}
	baseEnv, _, _, sharedTbl, tableName, cleanup, err := setupIntegration(ctx, t)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)

	cfg := baseEnv.Config()
	if !cfg.UseProd {
		t.Skip("skipping: requires a live Bigtable environment, not the emulator")
	}
	rec := &sessionTrafficRecorder{}
	cfg.ClientOpts = append(slices.Clone(cfg.ClientOpts), rec.clientOptions()...)
	prodEnv, err := NewProdEnv(cfg)
	if err != nil {
		t.Fatalf("NewProdEnv: %v", err)
	}
	client, err := prodEnv.NewClient()
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() {
		if err := client.Close(); err != nil {
			t.Logf("client.Close: %v", err)
		}
	})
	waitForSessionScopes(t, client, rec, liveSessionRoutingTimeout, scopes...)
	return cfg, sharedTbl, client.Open(tableName), rec
}

func waitForSessionScopes(t *testing.T, client *Client, rec *sessionTrafficRecorder, timeout time.Duration, scopes ...string) {
	t.Helper()
	for deadline := time.Now().Add(timeout); time.Now().Before(deadline); time.Sleep(25 * time.Millisecond) {
		if !slices.ContainsFunc(scopes, func(s string) bool { return client.diverter.SessionLoadForMethod(s) < 1.0 }) {
			return
		}
	}
	t.Fatalf("timed out waiting for session load 1.0 on scopes %v (getClientConfigCalls=%d, scopeLoads=%v)",
		scopes, rec.clientConfigCalls.Load(), client.diverter.ScopeSessionLoads())
}

// sessionTrafficRecorder wraps gRPC dial interceptors to capture classic data
// RPCs, outbound OpenTable VirtualRpc request kinds, and PeerInfo headers.
type sessionTrafficRecorder struct {
	clientConfigCalls atomic.Int64
	mu                sync.Mutex
	classicRPCs       []string
	virtualRPCs       []string
	observedTypes     []btpb.PeerInfo_TransportType
}

func (r *sessionTrafficRecorder) clientOptions() []option.ClientOption {
	return []option.ClientOption{
		option.WithGRPCDialOption(grpc.WithChainUnaryInterceptor(r.unaryInterceptor)),
		option.WithGRPCDialOption(grpc.WithChainStreamInterceptor(r.streamInterceptor)),
	}
}

func (r *sessionTrafficRecorder) recordClassic(fullMethod string) string {
	name := fullMethod[strings.LastIndex(fullMethod, "/")+1:]
	if classicDataMethods[name] {
		r.mu.Lock()
		r.classicRPCs = append(r.classicRPCs, name)
		r.mu.Unlock()
	}
	return name
}

func (r *sessionTrafficRecorder) unaryInterceptor(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
	name := r.recordClassic(method)
	err := invoker(ctx, method, req, reply, cc, opts...)
	if err == nil && name == "GetClientConfiguration" {
		r.clientConfigCalls.Add(1)
	}
	return err
}

func (r *sessionTrafficRecorder) streamInterceptor(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
	name := r.recordClassic(method)
	cs, err := streamer(ctx, desc, cc, method, opts...)
	if err != nil || name != "OpenTable" {
		return cs, err
	}
	return &recordingClientStream{ClientStream: cs, rec: r}, nil
}

func (r *sessionTrafficRecorder) recordVirtualRPC(vrpc *btpb.VirtualRpcRequest) {
	kind := "unknown"
	var tr btpb.TableRequest
	if err := proto.Unmarshal(vrpc.GetPayload(), &tr); err == nil {
		switch {
		case tr.GetReadRow() != nil:
			kind = "ReadRow"
		case tr.GetMutateRow() != nil:
			kind = "MutateRow"
		case tr.GetCheckAndMutateRow() != nil:
			kind = "CheckAndMutateRow"
		case tr.GetReadModifyWriteRow() != nil:
			kind = "ReadModifyWriteRow"
		}
	}
	r.mu.Lock()
	r.virtualRPCs = append(r.virtualRPCs, kind)
	r.mu.Unlock()
}

func (r *sessionTrafficRecorder) recordPeerInfo(values []string) {
	for _, raw := range values {
		decoded, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(raw, "="))
		if err != nil || len(decoded) == 0 {
			continue
		}
		var info btpb.PeerInfo
		if proto.Unmarshal(decoded, &info) != nil {
			continue
		}
		r.mu.Lock()
		r.observedTypes = append(r.observedTypes, info.GetTransportType())
		r.mu.Unlock()
	}
}

func (r *sessionTrafficRecorder) assertSessionOnly(t *testing.T, expectDirectPath bool, wantVRPCs ...string) {
	t.Helper()
	r.mu.Lock()
	classic, vrpcs, types := slices.Clone(r.classicRPCs), slices.Clone(r.virtualRPCs), slices.Clone(r.observedTypes)
	r.mu.Unlock()

	if len(classic) > 0 {
		t.Errorf("expected no classic data RPC fallback, observed: %v", classic)
	}
	gotCounts, wantCounts := make(map[string]int), make(map[string]int)
	for _, k := range vrpcs {
		gotCounts[k]++
	}
	for _, k := range wantVRPCs {
		wantCounts[k]++
	}
	for k, want := range wantCounts {
		if gotCounts[k] < want {
			t.Errorf("session VirtualRpc %s count = %d, want >= %d (observed: %v)", k, gotCounts[k], want, vrpcs)
		}
	}
	if slices.Contains(types, btpb.PeerInfo_TRANSPORT_TYPE_SESSION_UNKNOWN) {
		t.Errorf("observed unexpected TRANSPORT_TYPE_SESSION_UNKNOWN: %v", types)
	}
	if expectDirectPath {
		if !slices.Contains(types, btpb.PeerInfo_TRANSPORT_TYPE_SESSION_DIRECT_ACCESS) {
			t.Errorf("expected TRANSPORT_TYPE_SESSION_DIRECT_ACCESS, observed: %v", types)
		}
		return
	}
	if !slices.ContainsFunc(types, func(tt btpb.PeerInfo_TransportType) bool {
		return strings.HasPrefix(tt.String(), "TRANSPORT_TYPE_SESSION_")
	}) {
		t.Errorf("expected a TRANSPORT_TYPE_SESSION_* peer info header on OpenTable, observed: %v", types)
	}
}

type recordingClientStream struct {
	grpc.ClientStream
	rec        *sessionTrafficRecorder
	headerOnce sync.Once
}

func (s *recordingClientStream) SendMsg(m any) error {
	if req, ok := m.(*btpb.SessionRequest); ok && req.GetVirtualRpc() != nil {
		s.rec.recordVirtualRPC(req.GetVirtualRpc())
	}
	return s.ClientStream.SendMsg(m)
}

func (s *recordingClientStream) Header() (metadata.MD, error) {
	md, err := s.ClientStream.Header()
	if err == nil {
		s.headerOnce.Do(func() { s.rec.recordPeerInfo(md.Get(metrics.PeerInfoMDKey)) })
	}
	return md, err
}

func TestSessionTrafficRecorder(t *testing.T) {
	lis := bufconn.Listen(1 << 20)
	grpcSrv := grpc.NewServer()
	fakeSrv := newFakeBigtableServer(t)
	fakeSrv.setSessionPoolSizing(1, 2)
	fakeSrv.setPeerInfoRotation([]int64{1})
	btpb.RegisterBigtableServer(grpcSrv, fakeSrv)
	go func() { _ = grpcSrv.Serve(lis) }()

	rec := &sessionTrafficRecorder{}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	opts := append([]option.ClientOption{
		option.WithEndpoint("passthrough:///bufnet"),
		option.WithGRPCDialOption(grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) })),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())),
		option.WithoutAuthentication(),
	}, rec.clientOptions()...)
	client, err := NewClientWithConfig(ctx, "test-project", "test-instance", ClientConfig{MetricsProvider: NoopMetricsProvider{}}, opts...)
	if err != nil {
		grpcSrv.Stop()
		t.Fatalf("NewClientWithConfig: %v", err)
	}
	t.Cleanup(func() {
		_ = client.Close()
		grpcSrv.Stop()
		_ = lis.Close()
	})

	waitForSessionScopes(t, client, rec, 5*time.Second,
		btransport.ScopeMethodMutateRow, btransport.ScopeMethodReadRow,
		btransport.ScopeMethodCheckAndMutateRow, btransport.ScopeMethodReadModifyWriteRow)
	tbl := client.Open("test-table")
	mut := setCellMutation(1000, "v")
	if err := tbl.Apply(ctx, "test-row", mut); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if _, err := tbl.ReadRow(ctx, "test-row"); err != nil {
		t.Fatalf("ReadRow: %v", err)
	}
	if err := tbl.Apply(ctx, "test-row", NewCondMutation(PassAllFilter(), mut, nil)); err != nil {
		t.Fatalf("conditional Apply: %v", err)
	}
	rmw := NewReadModifyWrite()
	rmw.AppendValue(liveSessionTestFamily, "q", []byte("-suffix"))
	if _, err := tbl.ApplyReadModifyWrite(ctx, "test-row", rmw); err != nil {
		t.Fatalf("ApplyReadModifyWrite: %v", err)
	}
	rec.assertSessionOnly(t, true, "MutateRow", "ReadRow", "CheckAndMutateRow", "ReadModifyWriteRow")
}
