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

// TestPingAndWarmChannelPrimer_Prime_AcceptedServerErrors verifies that
// server-returned application errors proving transport reachability (NotFound
// on empty instances, FailedPrecondition while a table is being created, and
// PermissionDenied when credentials lack bigtable.instances.ping) are treated
// as primed without retries while still recording peer observations.
func TestPingAndWarmChannelPrimer_Prime_AcceptedServerErrors(t *testing.T) {
	tests := []struct {
		name    string
		pingErr error
	}{
		{
			name:    "not_found",
			pingErr: status.Error(codes.NotFound, "No tables found for instance projects/p/instances/i"),
		},
		{
			name:    "failed_precondition",
			pingErr: status.Error(codes.FailedPrecondition, "Table currently being created: projects/p/instances/i/tables/other"),
		},
		{
			name:    "permission_denied",
			pingErr: status.Error(codes.PermissionDenied, "caller lacks bigtable.instances.ping"),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeService{}
			fake.setPingErr(tc.pingErr)
			addr := setupTestServer(t, fake)
			conn, err := dialBigtableserver(addr)
			if err != nil {
				t.Fatalf("dialBigtableserver(%q) failed: %v", addr, err)
			}
			t.Cleanup(func() { conn.Close() })

			primer := newPingAndWarmChannelPrimer(testInstanceName, testAppProfile, nil)
			if err := primer.Prime(t.Context(), conn); err != nil {
				t.Fatalf("primer.Prime(%s) = %v, want nil", tc.name, err)
			}
			if got := fake.getPingCount(); got != 1 {
				t.Errorf("PingAndWarm call count for %s = %d, want 1", tc.name, got)
			}
			if got := conn.ipProtocol(); got == "unknown" {
				t.Errorf("conn.ipProtocol() after %s = %q, want ipv4 or ipv6", tc.name, got)
			}
		})
	}
}

// TestPingAndWarmChannelPrimer_Prime_PropagatesErrors verifies that transport,
// authentication, and server-health errors still propagate so the connection
// factory retries and DirectAccessChecker falls back.
func TestPingAndWarmChannelPrimer_Prime_PropagatesErrors(t *testing.T) {
	tests := []struct {
		name     string
		wantCode codes.Code
	}{
		{name: "unavailable", wantCode: codes.Unavailable},
		{name: "internal", wantCode: codes.Internal},
		{name: "deadline_exceeded", wantCode: codes.DeadlineExceeded},
		{name: "unauthenticated", wantCode: codes.Unauthenticated},
		{name: "invalid_argument", wantCode: codes.InvalidArgument},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeService{}
			fake.setPingErr(status.Error(tc.wantCode, "simulated prime failure"))
			addr := setupTestServer(t, fake)
			conn, err := dialBigtableserver(addr)
			if err != nil {
				t.Fatalf("dialBigtableserver(%q) failed: %v", addr, err)
			}
			t.Cleanup(func() { conn.Close() })

			primer := newPingAndWarmChannelPrimer(testInstanceName, testAppProfile, nil)
			err = primer.Prime(t.Context(), conn)
			if got := status.Code(err); got != tc.wantCode {
				t.Errorf("status.Code(primer.Prime(%s)) = %v (err=%v), want %v", tc.name, got, err, tc.wantCode)
			}
		})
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
