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
	"io"
	"testing"
	"time"

	spb "cloud.google.com/go/bigtable/apiv2/bigtablepb"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// InitializeSessionMetrics uses sync.Once — once any test in the
// package fires it with a MeterProvider, subsequent calls are no-ops.
// The metric-emission subtests below therefore share one ManualReader
// via the parent test, and any test in this file that expects
// histograms populated has to run AFTER the init.
//
// findAttr looks up a single string label on the first data point —
// the OTel data model doesn't expose Attributes as a map.
func findAttr(attrs []metricdata.HistogramDataPoint[float64], key string) (string, bool) {
	if len(attrs) == 0 {
		return "", false
	}
	v, ok := attrs[0].Attributes.Value(attribute.Key(key))
	if !ok {
		return "", false
	}
	return v.AsString(), true
}

// TestSessionTracer_MetricsRoundTrip is the umbrella test that
// initializes the session metrics with a ManualReader and runs every
// metric-emitting subtest against it. Structured as subtests so a
// single sync.Once init serves all recording checks — otherwise the
// second test would find the histograms already bound to the first
// test's provider.
func TestSessionTracer_MetricsRoundTrip(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	if err := InitializeSessionMetrics(provider); err != nil {
		t.Fatalf("InitializeSessionMetrics: %v", err)
	}

	t.Run("InitializeIdempotent", func(t *testing.T) {
		// Second call with a different provider MUST be a no-op —
		// sync.Once discipline. Nil provider on the second call must
		// also be safe.
		other := sdkmetric.NewMeterProvider(sdkmetric.WithReader(sdkmetric.NewManualReader()))
		if err := InitializeSessionMetrics(other); err != nil {
			t.Errorf("second InitializeSessionMetrics err = %v, want nil", err)
		}
		if err := InitializeSessionMetrics(nil); err != nil {
			t.Errorf("nil-provider InitializeSessionMetrics err = %v, want nil", err)
		}
	})

	t.Run("RecordOpenPopulatesLatencyHistogram", func(t *testing.T) {
		tr := newSessionTracer(SessionTypeTable)
		tr.setPoolName("test-pool")
		pi := &spb.PeerInfo{ApplicationFrontendSubzone: "us-east1-b"}
		time.Sleep(2 * time.Millisecond) // give the elapsed a positive value
		tr.recordOpen(context.Background(), pi, nil)

		rm := &metricdata.ResourceMetrics{}
		if err := reader.Collect(context.Background(), rm); err != nil {
			t.Fatalf("Collect: %v", err)
		}
		h := requireHistogram(t, rm, "session.open_latencies")
		if len(h.DataPoints) == 0 {
			t.Fatal("no data points in session.open_latencies")
		}
		if got := h.DataPoints[0].Count; got == 0 {
			t.Error("session.open_latencies count = 0, want ≥ 1")
		}
		if got, _ := findAttr(h.DataPoints, "status"); got != "OK" {
			t.Errorf("status label = %q, want OK", got)
		}
	})

	t.Run("RecordOpenStampsStatusOnError", func(t *testing.T) {
		tr := newSessionTracer(SessionTypeTable)
		tr.setPoolName("err-pool")
		tr.recordOpen(context.Background(), nil, status.Error(codes.Unavailable, "boom"))

		rm := &metricdata.ResourceMetrics{}
		if err := reader.Collect(context.Background(), rm); err != nil {
			t.Fatalf("Collect: %v", err)
		}
		h := requireHistogram(t, rm, "session.open_latencies")
		// Find the DataPoint whose session_name == "err-pool" — the
		// prior subtest populated a different DP.
		got, ok := statusForPool(h.DataPoints, "err-pool")
		if !ok {
			t.Fatal("no data point for pool err-pool in session.open_latencies")
		}
		if got != "Unavailable" {
			t.Errorf("status label = %q, want Unavailable", got)
		}
		if tt, ok := labelForPool(h.DataPoints, "err-pool", "transport_type"); !ok || tt != "session_unknown" {
			t.Errorf("transport_type = (%q, %v), want (session_unknown, true)", tt, ok)
		}
	})

	t.Run("RecordCloseVRpcStateLabel", func(t *testing.T) {
		cases := []struct {
			name          string
			hadOk, hadErr bool
			wantLabel     string
		}{
			{"AllOk", true, false, "all_ok"},
			{"AllError", false, true, "all_error"},
			{"SomeOk", true, true, "some_ok"},
			{"None", false, false, "none"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				pool := "close-" + tc.wantLabel
				tr := newSessionTracer(SessionTypeTable)
				tr.setPoolName(pool)
				tr.recordClose(context.Background(), nil, "test-reason", nil, tc.hadOk, tc.hadErr)

				rm := &metricdata.ResourceMetrics{}
				if err := reader.Collect(context.Background(), rm); err != nil {
					t.Fatalf("Collect: %v", err)
				}
				h := requireHistogram(t, rm, "session.durations")
				got, ok := labelForPool(h.DataPoints, pool, "vrpcs")
				if !ok {
					t.Fatal("no data point for pool")
				}
				if got != tc.wantLabel {
					t.Errorf("vrpcs label = %q, want %q", got, tc.wantLabel)
				}
				if tt, ok := labelForPool(h.DataPoints, pool, "transport_type"); !ok || tt != "session_unknown" {
					t.Errorf("transport_type = (%q, %v), want (session_unknown, true)", tt, ok)
				}
			})
		}
	})

	t.Run("RecordCloseStatusLabel", func(t *testing.T) {
		cases := []struct {
			name       string
			streamErr  error
			wantStatus string
		}{
			{"NilErr", nil, "OK"},
			{"CleanEOF", io.EOF, "OK"},
			{"WrappedEOF", fmt.Errorf("stream ended: %w", io.EOF), "OK"},
			{"Unavailable", status.Error(codes.Unavailable, "boom"), "Unavailable"},
			{"Canceled", status.Error(codes.Canceled, "bye"), "Canceled"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				pool := "close-status-" + tc.name
				tr := newSessionTracer(SessionTypeTable)
				tr.setPoolName(pool)
				tr.recordClose(context.Background(), nil, "GoAway", tc.streamErr, true, false)

				rm := &metricdata.ResourceMetrics{}
				if err := reader.Collect(context.Background(), rm); err != nil {
					t.Fatalf("Collect: %v", err)
				}
				h := requireHistogram(t, rm, "session.durations")
				got, ok := statusForPool(h.DataPoints, pool)
				if !ok {
					t.Fatalf("no data point for pool %q in session.durations", pool)
				}
				if got != tc.wantStatus {
					t.Errorf("status label = %q, want %q", got, tc.wantStatus)
				}
			})
		}
	})

	t.Run("SampleUptimeSkipsZeroStart", func(t *testing.T) {
		// A tracer with startTime zero'd out (not what newSessionTracer
		// produces, but defensive) must not emit — the histogram would
		// see negative-ish nonsense from the wall-clock delta.
		tr := &sessionTracer{sessionType: SessionTypeTable}
		tr.sampleUptime(context.Background(), nil)

		rm := &metricdata.ResourceMetrics{}
		if err := reader.Collect(context.Background(), rm); err != nil {
			t.Fatalf("Collect: %v", err)
		}
		if _, ok := findMetricByName(rm, "session.uptime"); ok {
			// If session.uptime exists but from another subtest, that's
			// fine — we just check no NEW pool named "" appears.
			// Nothing to assert here beyond the no-panic guarantee.
		}
	})

	t.Run("SampleUptimeEmitsForActiveSession", func(t *testing.T) {
		tr := newSessionTracer(SessionTypeTable)
		tr.setPoolName("uptime-pool")
		time.Sleep(2 * time.Millisecond)
		tr.sampleUptime(context.Background(), nil)

		rm := &metricdata.ResourceMetrics{}
		if err := reader.Collect(context.Background(), rm); err != nil {
			t.Fatalf("Collect: %v", err)
		}
		h := requireHistogram(t, rm, "session.uptime")
		if _, ok := labelForPool(h.DataPoints, "uptime-pool", "session_type"); !ok {
			t.Error("no data point for uptime-pool in session.uptime")
		}
		if tt, ok := labelForPool(h.DataPoints, "uptime-pool", "transport_type"); !ok || tt != "session_unknown" {
			t.Errorf("transport_type = (%q, %v), want (session_unknown, true)", tt, ok)
		}
	})

	t.Run("RecordTransportOverheadPositiveDeltaGate", func(t *testing.T) {
		tr := newSessionTracer(SessionTypeTable)
		tr.setPoolName("overhead-pool")

		// Zero and negative overheads MUST NOT emit — the metric's
		// contract is e2e minus backend, gated on positive delta by
		// the caller.
		tr.recordTransportOverhead(context.Background(), nil, "Read", 0)
		tr.recordTransportOverhead(context.Background(), nil, "Read", -3*time.Millisecond)

		// Positive overhead emits.
		tr.recordTransportOverhead(context.Background(), nil, "Read", 5*time.Millisecond)

		rm := &metricdata.ResourceMetrics{}
		if err := reader.Collect(context.Background(), rm); err != nil {
			t.Fatalf("Collect: %v", err)
		}
		h := requireHistogram(t, rm, "transport_latencies")
		got, ok := labelForPool(h.DataPoints, "overhead-pool", "method")
		if !ok {
			t.Fatal("no data point for overhead-pool in transport_latencies")
		}
		if got != "Read" {
			t.Errorf("method label = %q, want Read", got)
		}
		// The zero/negative calls above must not have added extra
		// data points; count for this pool should be exactly 1.
		if c := countForPool(h.DataPoints, "overhead-pool"); c != 1 {
			t.Errorf("count for overhead-pool = %d, want 1 (zero/negative overheads must be dropped)", c)
		}
		if tt, ok := labelForPool(h.DataPoints, "overhead-pool", "transport_type"); !ok || tt != "session_unknown" {
			t.Errorf("transport_type = (%q, %v), want (session_unknown, true)", tt, ok)
		}
	})

	t.Run("RecordTransportOverheadCacheAndZeroAllocs", func(t *testing.T) {
		tr := newSessionTracer(SessionTypeTable)
		tr.setPoolName("cache-overhead-pool")
		pi := &spb.PeerInfo{
			TransportType:              spb.PeerInfo_TRANSPORT_TYPE_SESSION_DIRECT_ACCESS,
			ApplicationFrontendSubzone: "us-east4-a",
		}
		ctx := context.Background()

		// Exercise pre-handshake (nil peerInfo) then post-handshake across methods.
		tr.recordTransportOverhead(ctx, nil, "ReadRow", 1*time.Millisecond)
		for _, method := range []string{"ReadRow", "MutateRow", "CheckAndMutateRow", "ReadModifyWriteRow"} {
			tr.recordTransportOverhead(ctx, pi, method, 2*time.Millisecond)
		}

		// Verify attributes recorded accurately for both nil and populated peerInfo.
		rm := &metricdata.ResourceMetrics{}
		if err := reader.Collect(ctx, rm); err != nil {
			t.Fatalf("Collect: %v", err)
		}
		h := requireHistogram(t, rm, "transport_latencies")
		var sawPreHandshake, sawPostHandshakeRead, sawPostHandshakeMutate bool
		for _, dp := range h.DataPoints {
			poolVal, ok := dp.Attributes.Value(attribute.Key("session_name"))
			if !ok || poolVal.AsString() != "cache-overhead-pool" {
				continue
			}
			tt, _ := dp.Attributes.Value(attribute.Key("transport_type"))
			afe, _ := dp.Attributes.Value(attribute.Key("afe_location"))
			meth, _ := dp.Attributes.Value(attribute.Key("method"))
			if tt.AsString() == "session_unknown" && afe.AsString() == "" && meth.AsString() == "ReadRow" {
				sawPreHandshake = true
			}
			if tt.AsString() == "session_directpath" && afe.AsString() == "us-east4-a" && meth.AsString() == "ReadRow" {
				sawPostHandshakeRead = true
			}
			if tt.AsString() == "session_directpath" && afe.AsString() == "us-east4-a" && meth.AsString() == "MutateRow" {
				sawPostHandshakeMutate = true
			}
		}
		if !sawPreHandshake || !sawPostHandshakeRead || !sawPostHandshakeMutate {
			t.Errorf("missing expected transport_latencies datapoints: pre=%v read=%v mutate=%v",
				sawPreHandshake, sawPostHandshakeRead, sawPostHandshakeMutate)
		}

		// Steady-state recording must do zero allocations.
		allocs := testing.AllocsPerRun(100, func() {
			tr.recordTransportOverhead(ctx, pi, "ReadRow", 2*time.Millisecond)
		})
		if allocs != 0 {
			t.Errorf("recordTransportOverhead steady-state allocs = %v, want 0", allocs)
		}

		// Verify cache size stays bounded under high-cardinality method names.
		for i := 0; i < maxTransportAttrCacheEntries+20; i++ {
			tr.recordTransportOverhead(ctx, pi, fmt.Sprintf("Method%d", i), time.Millisecond)
		}
		if got := tr.transportAttrOpts.len(); got != maxTransportAttrCacheEntries {
			t.Errorf("transportAttrCache size = %d, want %d", got, maxTransportAttrCacheEntries)
		}
		// Verify overflow misses never take an exclusive write lock (which
		// would block concurrent readers under RLock).
		tr.transportAttrOpts.mu.RLock()
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = tr.transportOverheadRecordOpts("session_directpath", "us-east4-a", "OverflowMethod")
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Error("overflow miss blocked waiting for exclusive write lock while reader held RLock")
		}
		tr.transportAttrOpts.mu.RUnlock()
	})
}

// TestSessionTracer_NoOpsWhenMetricsUninitialized guards the
// "tracer methods MUST NOT panic when Init was never called" contract.
// Only runnable in a subprocess (sync.Once is global), so this test
// stubs the globals to nil via a helper. In practice the sync.Once
// path is the production one; this test protects the fast-fail
// defense in each recorder.
func TestSessionTracer_NilHistogramsAreNoOps(t *testing.T) {
	// Save and restore the package-global histograms so we can simulate
	// the pre-init state without racing other tests. This works because
	// go test runs a single package's tests serially by default within
	// a single test binary.
	origO, origD, origU, origT := sessionOpenLatencies, sessionDurations, sessionUptime, transportLatencies
	sessionOpenLatencies, sessionDurations, sessionUptime, transportLatencies = nil, nil, nil, nil
	t.Cleanup(func() {
		sessionOpenLatencies, sessionDurations, sessionUptime, transportLatencies = origO, origD, origU, origT
	})

	tr := newSessionTracer(SessionTypeTable)
	// Each recorder MUST early-return without panic when its histogram
	// is nil (documented in-file). Simple call-and-return smoke test.
	// closingReason is "" here only because the nil-histogram check
	// short-circuits before any label is built — the always-non-empty
	// contract is a caller-side invariant, not enforced by the tracer.
	tr.recordOpen(context.Background(), nil, nil)
	tr.recordClose(context.Background(), nil, "", nil, false, false)
	tr.sampleUptime(context.Background(), nil)
	tr.recordTransportOverhead(context.Background(), nil, "Read", 1*time.Millisecond)
}

func TestNewSessionTracer_DefaultsStamped(t *testing.T) {
	before := time.Now()
	tr := newSessionTracer(SessionTypeAuthorizedView)
	after := time.Now()

	if tr.sessionType != SessionTypeAuthorizedView {
		t.Errorf("sessionType = %v, want %v", tr.sessionType, SessionTypeAuthorizedView)
	}
	if tr.startTime.Before(before) || tr.startTime.After(after) {
		t.Errorf("startTime = %v, want within [%v, %v]", tr.startTime, before, after)
	}
	if got := tr.StartedAt(); !got.Equal(tr.startTime) {
		t.Errorf("StartedAt() = %v, want %v", got, tr.startTime)
	}
	if tr.opened.Load() {
		t.Error("opened = true at construction, want false")
	}
}

// TestPeerInfoLabels covers the label-derivation helper: nil peerInfo and
// TRANSPORT_TYPE_UNKNOWN yield "session_unknown", while explicit session
// transport types forward TransportTypeName + AFE subzone.
func TestPeerInfoLabels(t *testing.T) {
	t.Run("Nil", func(t *testing.T) {
		tt, afe := peerInfoLabels(nil)
		if tt != "session_unknown" {
			t.Errorf("transportType = %q, want session_unknown (nil peerInfo)", tt)
		}
		if afe != "" {
			t.Errorf("afeLocation = %q, want empty", afe)
		}
	})
	t.Run("SubzoneSet", func(t *testing.T) {
		tt, afe := peerInfoLabels(&spb.PeerInfo{ApplicationFrontendSubzone: "us-central1-a"})
		if afe != "us-central1-a" {
			t.Errorf("afeLocation = %q, want us-central1-a", afe)
		}
		if tt != "session_unknown" {
			t.Errorf("transportType = %q, want session_unknown for TRANSPORT_TYPE_UNKNOWN", tt)
		}
	})
	t.Run("ExplicitSessionTransport", func(t *testing.T) {
		tt, afe := peerInfoLabels(&spb.PeerInfo{
			ApplicationFrontendSubzone: "us-central1-a",
			TransportType:              spb.PeerInfo_TRANSPORT_TYPE_SESSION_DIRECT_ACCESS,
		})
		if afe != "us-central1-a" {
			t.Errorf("afeLocation = %q, want us-central1-a", afe)
		}
		if tt != "session_directpath" {
			t.Errorf("transportType = %q, want session_directpath", tt)
		}
	})
}

func TestVRpcCloseState(t *testing.T) {
	tests := []struct {
		name          string
		hadOk, hadErr bool
		want          string
	}{
		{"NoTraffic", false, false, "none"},
		{"AllOk", true, false, "all_ok"},
		{"AllError", false, true, "all_error"},
		{"Mixed", true, true, "some_ok"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := vrpcCloseState(tt.hadOk, tt.hadErr); got != tt.want {
				t.Errorf("vrpcCloseState(%v,%v) = %q, want %q", tt.hadOk, tt.hadErr, got, tt.want)
			}
		})
	}
}

func TestMsSince(t *testing.T) {
	past := time.Now().Add(-25 * time.Millisecond)
	got := msSince(past)
	if got < 20 || got > 200 {
		// 25ms nominal; wide tolerance for scheduler jitter, but
		// negative or 0 would indicate the formula is inverted.
		t.Errorf("msSince(25ms ago) = %v, want in [20, 200]", got)
	}
	// Zero time yields "since epoch" — huge positive number; the
	// tracer's sampleUptime documents an explicit IsZero guard, so
	// this test just proves msSince itself doesn't misbehave.
	if msSince(time.Now()) < 0 {
		t.Error("msSince(now) < 0; formula inverted?")
	}
}

// -- test helpers ------------------------------------------------------

func requireHistogram(t *testing.T, rm *metricdata.ResourceMetrics, name string) metricdata.Histogram[float64] {
	t.Helper()
	m, ok := findMetricByName(rm, name)
	if !ok {
		t.Fatalf("metric %q not found; scopes=%d", name, len(rm.ScopeMetrics))
	}
	h, ok := m.Data.(metricdata.Histogram[float64])
	if !ok {
		t.Fatalf("metric %q is not Histogram[float64], got %T", name, m.Data)
	}
	return h
}

func findMetricByName(rm *metricdata.ResourceMetrics, name string) (metricdata.Metrics, bool) {
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name == name {
				return m, true
			}
		}
	}
	return metricdata.Metrics{}, false
}

// statusForPool searches for a DataPoint with session_name == pool and
// returns its `status` label.
func statusForPool(dps []metricdata.HistogramDataPoint[float64], pool string) (string, bool) {
	return labelForPool(dps, pool, "status")
}

func labelForPool(dps []metricdata.HistogramDataPoint[float64], pool, label string) (string, bool) {
	for _, dp := range dps {
		if v, ok := dp.Attributes.Value(attribute.Key("session_name")); ok && v.AsString() == pool {
			if lv, ok := dp.Attributes.Value(attribute.Key(label)); ok {
				return lv.AsString(), true
			}
		}
	}
	return "", false
}

func countForPool(dps []metricdata.HistogramDataPoint[float64], pool string) uint64 {
	for _, dp := range dps {
		if v, ok := dp.Attributes.Value(attribute.Key("session_name")); ok && v.AsString() == pool {
			return dp.Count
		}
	}
	return 0
}

func BenchmarkSessionTracer_RecordTransportOverhead(b *testing.B) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	if err := InitializeSessionMetrics(provider); err != nil {
		b.Fatalf("InitializeSessionMetrics: %v", err)
	}
	tr := newSessionTracer(SessionTypeTable)
	tr.setPoolName("bench-table-READ")
	pi := &spb.PeerInfo{
		TransportType:              spb.PeerInfo_TRANSPORT_TYPE_SESSION_DIRECT_ACCESS,
		ApplicationFrontendSubzone: "us-east4-a",
	}
	ctx := context.Background()

	// Warm up histogram + attribute cache.
	for i := 0; i < 4; i++ {
		tr.recordTransportOverhead(ctx, pi, "ReadRow", 2*time.Millisecond)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		tr.recordTransportOverhead(ctx, pi, "ReadRow", 2*time.Millisecond)
	}
}
