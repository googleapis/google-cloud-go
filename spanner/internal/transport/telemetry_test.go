// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package transport

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/credentials/alts"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
)

func TestParseServerTimingHeaders(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		md      metadata.MD
		want    ServerTiming
		wantGFE time.Duration
		wantAFE time.Duration
	}{
		{
			name: "nil metadata",
			md:   nil,
		},
		{
			name: "empty metadata",
			md:   metadata.MD{},
		},
		{
			name: "unrelated header",
			md:   metadata.Pairs("other-header", "value"),
		},
		{
			name:    "single integer GFE",
			md:      metadata.Pairs(ServerTimingHeaderKey, "gfet4t7; dur=123"),
			want:    ServerTiming{GFELatencyMs: 123, HasGFELatency: true},
			wantGFE: 123 * time.Millisecond,
		},
		{
			// 1.005*1e6 = 1004999.9999999999 in float64, exercising math.Round.
			name:    "float GFE and AFE with sub-ms rounding",
			md:      metadata.Pairs(ServerTimingHeaderKey, "gfet4t7; dur=1.005, afe; dur=456.789"),
			want:    ServerTiming{GFELatencyMs: 1.005, HasGFELatency: true, AFELatencyMs: 456.789, HasAFELatency: true},
			wantGFE: time.Millisecond + 5*time.Microsecond,
			wantAFE: 456*time.Millisecond + 789*time.Microsecond,
		},
		{
			name: "explicit zero durations",
			md:   metadata.Pairs(ServerTimingHeaderKey, "gfet4t7; dur=0, afe; dur=0.0"),
			want: ServerTiming{HasGFELatency: true, HasAFELatency: true},
		},
		{
			name:    "leading dot decimal duration",
			md:      metadata.Pairs(ServerTimingHeaderKey, "gfet4t7; dur=.5"),
			want:    ServerTiming{GFELatencyMs: 0.5, HasGFELatency: true},
			wantGFE: 500 * time.Microsecond,
		},
		{
			name:    "quoted desc with commas semicolons and escaped quotes",
			md:      metadata.Pairs(ServerTimingHeaderKey, `other; desc="gfet4t7; dur=99", gfet4t7; desc="a,b;dur=88\"c"; DUR="2.5", afe; dur="1.25"`),
			want:    ServerTiming{GFELatencyMs: 2.5, HasGFELatency: true, AFELatencyMs: 1.25, HasAFELatency: true},
			wantGFE: 2500 * time.Microsecond,
			wantAFE: 1250 * time.Microsecond,
		},
		{
			name:    "first dur wins within entry and last valid entry wins across entries",
			md:      metadata.Pairs(ServerTimingHeaderKey, "gfet4t7; dur=1.5; dur=9.9, gfet4t7; dur=3.25; dur=8.8, gfet4t7; dur=bad; dur=7.7"),
			want:    ServerTiming{GFELatencyMs: 3.25, HasGFELatency: true},
			wantGFE: 3250 * time.Microsecond,
		},
		{
			name:    "multiple headers last valid wins",
			md:      metadata.Pairs(ServerTimingHeaderKey, "gfet4t7; dur=1.0", ServerTimingHeaderKey, "gfet4t7; dur=4.0, afe; dur=1.5"),
			want:    ServerTiming{GFELatencyMs: 4.0, HasGFELatency: true, AFELatencyMs: 1.5, HasAFELatency: true},
			wantGFE: 4 * time.Millisecond,
			wantAFE: 1500 * time.Microsecond,
		},
		{
			name: "malformed negative overflow and prefix collisions rejected",
			md:   metadata.Pairs(ServerTimingHeaderKey, "my_afe; dur=9.9, gfet4t7; dur=invalid, gfet4t7; dur=-1, gfet4t7; dur=1.2.3, afe; dur=., afe; dur=1e3, gfet4t7; dur="+strings.Repeat("9", 400)),
		},
		{
			name: "missing or empty params ignored",
			md:   metadata.Pairs(ServerTimingHeaderKey, "gfet4t7, gfet4t7;, gfet4t7; desc=only"),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := ParseServerTimingHeaders(tc.md)
			if got != tc.want {
				t.Fatalf("ParseServerTimingHeaders() mismatch:\n Want: %+v\n  Got: %+v", tc.want, got)
			}
			if gotGFE := got.GFELatency(); gotGFE != tc.wantGFE {
				t.Fatalf("GFELatency() = %v, want %v", gotGFE, tc.wantGFE)
			}
			if gotAFE := got.AFELatency(); gotAFE != tc.wantAFE {
				t.Fatalf("AFELatency() = %v, want %v", gotAFE, tc.wantAFE)
			}
		})
	}
}

func TestMillisToDurationBounds(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		ms   float64
		want time.Duration
	}{
		{name: "zero", ms: 0, want: 0},
		{name: "negative", ms: -5, want: 0},
		{name: "NaN", ms: math.NaN(), want: 0},
		{name: "overflow clamped", ms: math.MaxFloat64, want: math.MaxInt64},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := millisToDuration(tc.ms); got != tc.want {
				t.Fatalf("millisToDuration(%v) = %v, want %v", tc.ms, got, tc.want)
			}
		})
	}
}

func TestParseServerTimingHeaders_ZeroAllocs(t *testing.T) {
	tests := []struct {
		name string
		md   metadata.MD
	}{
		{
			name: "single header",
			md:   metadata.Pairs(ServerTimingHeaderKey, `gfet4t7; desc="a,b"; dur=12.5, afe; dur=1.25`),
		},
		{
			name: "multiple headers",
			md:   metadata.Pairs(ServerTimingHeaderKey, "gfet4t7; dur=12.5", ServerTimingHeaderKey, "afe; dur=1.25"),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			allocs := testing.AllocsPerRun(100, func() {
				st := ParseServerTimingHeaders(tc.md)
				if !st.HasGFELatency || !st.HasAFELatency {
					t.Fatal("expected both GFE and AFE latencies")
				}
			})
			if allocs != 0 {
				t.Fatalf("ParseServerTimingHeaders allocated %v times, want 0", allocs)
			}
		})
	}
}

type testALTSAuthInfo struct{ alts.AuthInfo }

func (testALTSAuthInfo) AuthType() string { return "alts" }

type testOtherAuthInfo struct{}

func (testOtherAuthInfo) AuthType() string { return "other" }

func TestIsDirectPathUsed(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		ctx  context.Context
		want bool
	}{
		{name: "nil context", ctx: nil, want: false},
		{name: "no peer", ctx: context.Background(), want: false},
		{name: "nil peer pointer", ctx: peer.NewContext(context.Background(), nil), want: false},
		{name: "nil auth info", ctx: peer.NewContext(context.Background(), &peer.Peer{}), want: false},
		{name: "non-ALTS auth info", ctx: peer.NewContext(context.Background(), &peer.Peer{AuthInfo: testOtherAuthInfo{}}), want: false},
		{name: "ALTS auth info", ctx: peer.NewContext(context.Background(), &peer.Peer{AuthInfo: testALTSAuthInfo{}}), want: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := IsDirectPathUsed(tc.ctx); got != tc.want {
				t.Fatalf("IsDirectPathUsed() = %v, want %v", got, tc.want)
			}
		})
	}
}
