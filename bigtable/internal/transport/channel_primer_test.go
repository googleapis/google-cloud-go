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

// TestPingAndWarmChannelPrimer_Prime_ServerErrors verifies which PingAndWarm
// status codes are treated as primed vs. propagated, and confirms peer info is
// recorded in every case.
func TestPingAndWarmChannelPrimer_Prime_ServerErrors(t *testing.T) {
	tests := []struct {
		name     string
		pingCode codes.Code
		wantCode codes.Code
	}{
		{name: "not_found", pingCode: codes.NotFound, wantCode: codes.OK},
		{name: "failed_precondition", pingCode: codes.FailedPrecondition, wantCode: codes.OK},
		{name: "permission_denied", pingCode: codes.PermissionDenied, wantCode: codes.OK},
		{name: "unavailable", pingCode: codes.Unavailable, wantCode: codes.Unavailable},
		{name: "internal", pingCode: codes.Internal, wantCode: codes.Internal},
		{name: "deadline_exceeded", pingCode: codes.DeadlineExceeded, wantCode: codes.DeadlineExceeded},
		{name: "unauthenticated", pingCode: codes.Unauthenticated, wantCode: codes.Unauthenticated},
		{name: "invalid_argument", pingCode: codes.InvalidArgument, wantCode: codes.InvalidArgument},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeService{}
			fake.setPingErr(status.Error(tc.pingCode, "simulated prime error"))
			addr := setupTestServer(t, fake)
			conn, err := dialBigtableserver(addr)
			if err != nil {
				t.Fatalf("dialBigtableserver(%q) failed: %v", addr, err)
			}
			t.Cleanup(func() { conn.Close() })

			primer := newPingAndWarmChannelPrimer(testInstanceName, testAppProfile, nil)
			err = primer.Prime(t.Context(), conn)
			if got := status.Code(err); got != tc.wantCode {
				t.Fatalf("status.Code(primer.Prime(%s)) = %v (err=%v), want %v", tc.name, got, err, tc.wantCode)
			}
			if got := fake.getPingCount(); got != 1 {
				t.Errorf("PingAndWarm call count = %d, want 1", got)
			}
			if got := conn.ipProtocol(); got == "unknown" {
				t.Errorf("conn.ipProtocol() = %q, want ipv4 or ipv6", got)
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
