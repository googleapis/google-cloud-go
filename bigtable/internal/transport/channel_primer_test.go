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
	"fmt"
	"net"
	"net/url"
	"sync"
	"testing"

	btpb "cloud.google.com/go/bigtable/apiv2/bigtablepb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// TestPingAndWarmChannelPrimer_Prime verifies the primer delegates to
// BigtableConn.Prime carrying the configured instance name, app profile,
// and feature-flag metadata — i.e. that the primer is a thin wrapper that
// keeps the (instance, profile, flags) tuple in one place.
func TestPingAndWarmChannelPrimer_Prime(t *testing.T) {
	fake := &fakeService{}
	addr := setupTestServer(t, fake)
	conn, err := dialBigtableserver(addr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { conn.Close() })

	flagsMD := metadata.Pairs("bigtable-features", "primer-test")
	primer := newPingAndWarmChannelPrimer(testInstanceName, testAppProfile, flagsMD)

	if err := primer.Prime(context.Background(), conn); err != nil {
		t.Fatalf("Prime returned error: %v", err)
	}

	if got := fake.getPingCount(); got != 1 {
		t.Errorf("PingAndWarm call count = %d, want 1", got)
	}

	gotMD := fake.getPrimeMetadata()
	if got := gotMD.Get("bigtable-features"); len(got) != 1 || got[0] != "primer-test" {
		t.Errorf("feature-flag metadata on PingAndWarm = %v, want [primer-test]", got)
	}
	if got := gotMD.Get("x-goog-request-params"); len(got) != 1 {
		t.Errorf("x-goog-request-params on PingAndWarm = %v, want one entry derived from instance/profile", got)
	}
}

// TestPingAndWarmChannelPrimer_Prime_NotFoundIsBenign verifies that a
// PingAndWarm NotFound response (server's answer for a valid instance
// with zero tables) is swallowed so client creation succeeds — see
// Prime's docstring for the rationale.
func TestPingAndWarmChannelPrimer_Prime_NotFoundIsBenign(t *testing.T) {
	fake := &fakeService{}
	fake.setPingErr(status.Error(codes.NotFound, "No tables found for instance projects/p/instances/i"))
	addr := setupTestServer(t, fake)
	conn, err := dialBigtableserver(addr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { conn.Close() })

	primer := newPingAndWarmChannelPrimer(testInstanceName, testAppProfile, nil)
	if err := primer.Prime(context.Background(), conn); err != nil {
		t.Fatalf("Prime returned error on NotFound; want nil: %v", err)
	}
	if got := fake.getPingCount(); got != 1 {
		t.Errorf("PingAndWarm call count = %d, want 1", got)
	}
}

// TestNoOpChannelPrimer_Prime verifies the primer returns nil without
// dialing or touching the connection — a nil BigtableConn is safe to
// pass because Prime never dereferences it.
func TestNoOpChannelPrimer_Prime(t *testing.T) {
	var p NoOpChannelPrimer
	if err := p.Prime(context.Background(), nil); err != nil {
		t.Errorf("Prime returned err = %v, want nil", err)
	}
}

// TestNoOpChannelPrimer_ImplementsChannelPrimer is a compile-time guard:
// NoOpChannelPrimer must satisfy the ChannelPrimer interface so
// construction sites can pass it wherever a ChannelPrimer is expected.
func TestNoOpChannelPrimer_ImplementsChannelPrimer(t *testing.T) {
	var _ ChannelPrimer = NoOpChannelPrimer{}
}

// TestConnectionFactory_NoPrimingVariants verifies both no-prime primer
// shapes turn PingAndWarm off: an untyped nil primer AND the explicit
// NoOpChannelPrimer sentinel. newEntry dials the channel and returns
// it without issuing PingAndWarm in either case.
func TestConnectionFactory_NoPrimingVariants(t *testing.T) {
	cases := []struct {
		name   string
		primer ChannelPrimer
	}{
		{"nil-primer", nil},
		{"no-op-primer", NoOpChannelPrimer{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeService{}
			addr := setupTestServer(t, fake)
			factory := &connectionFactory{
				dial:   func() (*BigtableConn, error) { return dialBigtableserver(addr) },
				primer: tc.primer,
			}

			entry, err := factory.newEntry(context.Background())
			if err != nil {
				t.Fatalf("newEntry returned error: %v", err)
			}
			t.Cleanup(func() { entry.conn.Close() })

			if got := fake.getPingCount(); got != 0 {
				t.Errorf("PingAndWarm call count = %d, want 0", got)
			}
		})
	}
}

type fakeGetClientConfigServer struct {
	btpb.UnimplementedBigtableServer
	mu      sync.Mutex
	calls   int
	lastReq *btpb.GetClientConfigurationRequest
	lastMD  metadata.MD
	errs    []error
}

func (s *fakeGetClientConfigServer) GetClientConfiguration(ctx context.Context, req *btpb.GetClientConfigurationRequest) (*btpb.ClientConfiguration, error) {
	s.mu.Lock()
	idx := s.calls
	s.calls++
	s.lastReq = req
	md, _ := metadata.FromIncomingContext(ctx)
	s.lastMD = md.Copy()
	var err error
	if len(s.errs) > 0 {
		if idx < len(s.errs) {
			err = s.errs[idx]
		} else {
			err = s.errs[len(s.errs)-1]
		}
	}
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return &btpb.ClientConfiguration{}, nil
}

func setupGetClientConfigTestServer(t *testing.T, srvImpl *fakeGetClientConfigServer) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	grpcSrv := grpc.NewServer()
	btpb.RegisterBigtableServer(grpcSrv, srvImpl)
	go func() { _ = grpcSrv.Serve(lis) }()
	t.Cleanup(func() {
		grpcSrv.Stop()
		_ = lis.Close()
	})
	return lis.Addr().String()
}

func TestGetClientConfigChannelPrimer_Prime(t *testing.T) {
	srv := &fakeGetClientConfigServer{}
	addr := setupGetClientConfigTestServer(t, srv)
	conn, err := dialBigtableserver(addr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { conn.Close() })

	flagsMD := metadata.Pairs(FeatureFlagsHeader, "primer-test")
	primer := NewGetClientConfigChannelPrimer(testInstanceName, testAppProfile, flagsMD)

	if err := primer.Prime(context.Background(), conn); err != nil {
		t.Fatalf("Prime returned error: %v", err)
	}

	srv.mu.Lock()
	calls := srv.calls
	req := srv.lastReq
	gotMD := srv.lastMD
	srv.mu.Unlock()

	if calls != 1 {
		t.Errorf("GetClientConfiguration call count = %d, want 1", calls)
	}
	if req.GetInstanceName() != testInstanceName || req.GetAppProfileId() != testAppProfile {
		t.Errorf("request = (%q, %q), want (%q, %q)", req.GetInstanceName(), req.GetAppProfileId(), testInstanceName, testAppProfile)
	}
	if got := gotMD.Get(FeatureFlagsHeader); len(got) != 1 || got[0] != "primer-test" {
		t.Errorf("feature-flag metadata = %v, want [primer-test]", got)
	}
	if got := gotMD.Get(ResourcePrefixHeader); len(got) != 1 || got[0] != testInstanceName {
		t.Errorf("%s = %v, want [%s]", ResourcePrefixHeader, got, testInstanceName)
	}
	wantParams := fmt.Sprintf("instance_name=%s&app_profile_id=%s", url.QueryEscape(testInstanceName), url.QueryEscape(testAppProfile))
	if got := gotMD.Get(RequestParamsHeader); len(got) != 1 || got[0] != wantParams {
		t.Errorf("%s = %v, want [%s]", RequestParamsHeader, got, wantParams)
	}
	if got := conn.ipProtocol(); got != "ipv4" {
		t.Errorf("conn.ipProtocol() after Prime = %q, want ipv4 (recordProbePeer not called)", got)
	}
}

func TestGetClientConfigChannelPrimer_PrebuiltRoutingMetadataNotDuplicated(t *testing.T) {
	srv := &fakeGetClientConfigServer{}
	addr := setupGetClientConfigTestServer(t, srv)
	conn, err := dialBigtableserver(addr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { conn.Close() })

	wantParams := fmt.Sprintf("instance_name=%s&app_profile_id=%s", url.QueryEscape(testInstanceName), url.QueryEscape(testAppProfile))
	configMD := metadata.Pairs(
		ResourcePrefixHeader, testInstanceName,
		RequestParamsHeader, wantParams,
		FeatureFlagsHeader, "flags-val",
	)
	primer := NewGetClientConfigChannelPrimer(testInstanceName, testAppProfile, configMD)

	if err := primer.Prime(context.Background(), conn); err != nil {
		t.Fatalf("Prime returned error: %v", err)
	}

	srv.mu.Lock()
	gotMD := srv.lastMD
	srv.mu.Unlock()

	if got := gotMD.Get(ResourcePrefixHeader); len(got) != 1 || got[0] != testInstanceName {
		t.Errorf("%s = %v, want single [%s]", ResourcePrefixHeader, got, testInstanceName)
	}
	if got := gotMD.Get(RequestParamsHeader); len(got) != 1 || got[0] != wantParams {
		t.Errorf("%s = %v, want single [%s]", RequestParamsHeader, got, wantParams)
	}
	if got := gotMD.Get(FeatureFlagsHeader); len(got) != 1 || got[0] != "flags-val" {
		t.Errorf("%s = %v, want single [flags-val]", FeatureFlagsHeader, got)
	}
}

func TestGetClientConfigChannelPrimer_BenignStatusCodesArePrimed(t *testing.T) {
	benign := []codes.Code{
		codes.PermissionDenied,
		codes.Unimplemented,
		codes.NotFound,
	}
	for _, code := range benign {
		t.Run(code.String(), func(t *testing.T) {
			srv := &fakeGetClientConfigServer{
				errs: []error{status.Error(code, "benign error")},
			}
			addr := setupGetClientConfigTestServer(t, srv)
			conn, err := dialBigtableserver(addr)
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			t.Cleanup(func() { conn.Close() })

			primer := NewGetClientConfigChannelPrimer(testInstanceName, testAppProfile, nil)
			if err := primer.Prime(context.Background(), conn); err != nil {
				t.Fatalf("Prime returned error on %v; want nil: %v", code, err)
			}
			if got := conn.ipProtocol(); got != "ipv4" {
				t.Errorf("conn.ipProtocol() after %v = %q, want ipv4", code, got)
			}
		})
	}
}

func TestGetClientConfigChannelPrimer_PropagatesErrorsAndFactoryRetries(t *testing.T) {
	srv := &fakeGetClientConfigServer{
		errs: []error{
			status.Error(codes.Unavailable, "transient"),
			nil,
		},
	}
	addr := setupGetClientConfigTestServer(t, srv)
	factory := &connectionFactory{
		dial:   func() (*BigtableConn, error) { return dialBigtableserver(addr) },
		primer: NewGetClientConfigChannelPrimer(testInstanceName, testAppProfile, nil),
	}

	entry, err := factory.newEntry(context.Background())
	if err != nil {
		t.Fatalf("newEntry after transient Unavailable failed: %v", err)
	}
	t.Cleanup(func() { entry.conn.Close() })

	srv.mu.Lock()
	calls := srv.calls
	srv.mu.Unlock()
	if calls != 2 {
		t.Errorf("GetClientConfiguration call count = %d, want 2 (1 retry after Unavailable)", calls)
	}
}
