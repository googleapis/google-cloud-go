/*
Copyright 2026 Google LLC

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package internal

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/stats"
	"google.golang.org/grpc/status"
)

func TestFromContextOrNil_ZeroAllocsAndBehavior(t *testing.T) {
	ctx := context.Background()
	if got := FromContextOrNil(ctx); got != nil {
		t.Fatalf("FromContextOrNil(empty ctx) = %v, want nil", got)
	}

	allocs := testing.AllocsPerRun(100, func() {
		if mt := FromContextOrNil(ctx); mt != nil {
			t.Fatal("expected nil tracer")
		}
	})
	if allocs != 0 {
		t.Errorf("FromContextOrNil(empty ctx) allocs = %v, want 0", allocs)
	}

	tr := &Tracer{BuiltInEnabled: true}
	ctxWithTracer := NewContext(ctx, tr)
	if got := FromContextOrNil(ctxWithTracer); got != tr {
		t.Fatalf("FromContextOrNil(ctxWithTracer) = %p, want %p", got, tr)
	}
}

func TestStatsHandler_NoTracerZeroAllocs(t *testing.T) {
	ctx := context.Background()
	tagInfo := &stats.RPCTagInfo{FullMethodName: "/google.bigtable.v2.Bigtable/OpenTable"}
	events := []stats.RPCStats{
		&stats.Begin{Client: true},
		&stats.OutHeader{Client: true},
		&stats.OutPayload{Client: true, SentTime: time.Now()},
		&stats.InHeader{Client: true},
		&stats.InPayload{Client: true},
		&stats.InTrailer{Client: true},
		&stats.End{Client: true},
	}

	allocs := testing.AllocsPerRun(100, func() {
		tagged := SharedStatsHandler.TagRPC(ctx, tagInfo)
		for _, ev := range events {
			SharedStatsHandler.HandleRPC(tagged, ev)
		}
	})
	if allocs != 0 {
		t.Errorf("SharedStatsHandler TagRPC+HandleRPC without tracer allocs = %v, want 0", allocs)
	}
}

func TestTracer_LazyCookiesAllocation(t *testing.T) {
	t.Run("CreateTracer disabled starts with nil cookies and lazily allocates on match", func(t *testing.T) {
		f := &Factory{Enabled: false}
		mt := f.CreateTracer(context.Background(), "t", false)
		if mt.Cookies() != nil {
			t.Fatalf("Cookies() = %v, want nil before any cookie is extracted", mt.Cookies())
		}

		// Non-matching metadata must not allocate the cookies map.
		nonCookieMD := metadata.Pairs("content-type", "application/grpc", "x-other", "val")
		allocs := testing.AllocsPerRun(50, func() {
			mt.ExtractCookiesFromMD(nonCookieMD, "x-goog-cbt-cookie-")
		})
		if allocs != 0 {
			t.Errorf("ExtractCookiesFromMD(non-matching) allocs = %v, want 0", allocs)
		}
		if mt.Cookies() != nil {
			t.Fatalf("Cookies() = %v after non-matching MD, want nil", mt.Cookies())
		}

		// Matching cookie allocates lazily and keeps the last value.
		cookieMD := metadata.Pairs("x-goog-cbt-cookie-routing", "v1", "x-goog-cbt-cookie-routing", "v2")
		mt.ExtractCookiesFromMD(cookieMD, "x-goog-cbt-cookie-")
		if got := mt.Cookies()["x-goog-cbt-cookie-routing"]; got != "v2" {
			t.Errorf("Cookies()[x-goog-cbt-cookie-routing] = %q, want %q", got, "v2")
		}
	})

	t.Run("FromContext fallback returns independent non-shared tracers with lazy cookies", func(t *testing.T) {
		mt1 := FromContext(context.Background())
		mt2 := FromContext(context.Background())
		if mt1 == mt2 {
			t.Fatal("FromContext returned the same fallback Tracer instance; classic retry cookies would race")
		}
		if mt1.Cookies() != nil {
			t.Fatalf("fallback Tracer Cookies() = %v, want nil", mt1.Cookies())
		}
		mt1.ExtractCookiesFromMD(metadata.Pairs("x-goog-cbt-cookie-a", "1"), "x-goog-cbt-cookie-")
		if mt2.Cookies() != nil {
			t.Fatalf("mt1 cookie leaked into mt2: %v", mt2.Cookies())
		}
		if got := mt1.Cookies()["x-goog-cbt-cookie-a"]; got != "1" {
			t.Errorf("mt1 cookie = %q, want 1", got)
		}
	})

	t.Run("DisabledTracer is read-only safe against SetMethod", func(t *testing.T) {
		dt := DisabledTracer()
		if dt.BuiltInEnabled {
			t.Fatal("DisabledTracer().BuiltInEnabled = true, want false")
		}
		dt.SetMethod("ReadRow")
		if dt.method != "" {
			t.Errorf("DisabledTracer().method = %q after SetMethod, want empty", dt.method)
		}
	})
}

func TestTracer_AttrCacheMatchesUncachedAndZeroAllocs(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	tf, err := NewFactoryForTest("proj-1", "inst-1", "app-1", mp)
	if err != nil {
		t.Fatalf("NewFactoryForTest: %v", err)
	}

	// Verify every metric in MetricsDetails produces identical attributes from
	// the cached path vs the uncached reference builder across varied states.
	scenarios := []struct {
		name        string
		table       string
		method      string
		isStreaming bool
		opStatus    codes.Code
		attStatus   string
		cluster     string
		zone        string
		lastCluster string
		lastZone    string
		transport   string
		region      string
		tZone       string
		subZone     string
	}{
		{
			name:        "session_read_ok",
			table:       "tbl-a",
			method:      "ReadRow",
			isStreaming: false,
			opStatus:    codes.OK,
			attStatus:   codes.OK.String(),
			cluster:     "c-1",
			zone:        "us-east4-a",
			lastCluster: "c-1",
			lastZone:    "us-east4-a",
			transport:   "session_directpath",
			region:      "us-east4",
			tZone:       "us-east4-a",
			subZone:     "us-east4-a-1",
		},
		{
			name:        "classic_readrows_retry_fallback",
			table:       "tbl-b",
			method:      "ReadRows",
			isStreaming: true,
			opStatus:    codes.Unavailable,
			attStatus:   codes.DeadlineExceeded.String(),
			cluster:     "",
			zone:        "",
			lastCluster: "c-prev",
			lastZone:    "us-central1-b",
			transport:   "cloudpath",
			region:      "us-central1",
			tZone:       "us-central1-b",
			subZone:     "",
		},
		{
			name:        "empty_table_and_location_sentinels",
			table:       "",
			method:      "ExecuteQuery",
			isStreaming: true,
			opStatus:    codes.Internal,
			attStatus:   codes.Internal.String(),
		},
	}

	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			mt := tf.CreateTracer(context.Background(), sc.table, sc.isStreaming)
			mt.SetMethod(sc.method)
			mt.SetCurrOpStatus(sc.opStatus)
			mt.currOp.lastClusterID = sc.lastCluster
			mt.currOp.lastZoneID = sc.lastZone
			att := mt.CurrAttempt()
			att.setStatus(sc.attStatus)
			att.SetClusterID(sc.cluster)
			att.SetZoneID(sc.zone)
			att.SetTransportType(sc.transport)
			att.SetTransportRegion(sc.region)
			att.SetTransportZone(sc.tZone)
			att.SetTransportSubZone(sc.subZone)

			for metricName := range MetricsDetails {
				wantSet, err := mt.toOtelMetricAttrs(metricName)
				if err != nil {
					t.Fatalf("toOtelMetricAttrs(%q): %v", metricName, err)
				}
				// Call 3 times: cold insert -> dirty hit/promote -> read fast path.
				for pass := 0; pass < 3; pass++ {
					gotOpt, err := mt.otelMetricAttrOpt(metricName)
					if err != nil {
						t.Fatalf("pass %d otelMetricAttrOpt(%q): %v", pass, metricName, err)
					}
					if !gotOpt.attrSet.Equals(&wantSet) {
						t.Errorf("pass %d metric %q attrSet mismatch:\ngot:  %v\nwant: %v",
							pass, metricName, gotOpt.attrSet.ToSlice(), wantSet.ToSlice())
					}
				}
			}
		})
	}

	// Verify steady-state full RecordAttemptCompletionWithMetadata + RecordOperationCompletion
	// allocates 0 bytes / 0 allocs!
	mt := tf.CreateTracer(context.Background(), "tbl-a", false)
	mt.SetMethod("ReadRow")
	runRecord := func() {
		mt.currOp.attemptCount = 0
		mt.RecordAttemptStart()
		att := mt.CurrAttempt()
		att.SetClusterID("c-1")
		att.SetZoneID("us-east4-a")
		att.SetTransportType("session_directpath")
		att.SetTransportRegion("us-east4")
		att.SetTransportZone("us-east4-a")
		att.SetTransportSubZone("us-east4-a-1")
		att.SetClientBlockingLatency(0.1)
		mt.RecordAttemptCompletionWithMetadata(nil, nil, nil)
		mt.SetCurrOpStatus(codes.OK)
		mt.RecordOperationCompletion()
	}
	for i := 0; i < 4; i++ {
		runRecord()
	}
	allocs := testing.AllocsPerRun(100, runRecord)
	if allocs != 0 {
		t.Errorf("steady-state RecordAttemptCompletionWithMetadata + RecordOperationCompletion allocs = %v, want 0", allocs)
	}

	// Verify guarded metrics were NOT emitted for non-ReadRows, single-attempt, no-server-latency.
	rm := metricdata.ResourceMetrics{}
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("reader.Collect: %v", err)
	}
	seen := make(map[string]bool)
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			seen[m.Name] = true
		}
	}
	for _, want := range []string{
		MetricNameAttemptLatencies,
		MetricNameAttemptLatencies2,
		MetricNameClientBlockingLatencies,
		MetricNameConnErrCount,
		MetricNameOperationLatencies,
		MetricNameAppBlockingLatencies,
	} {
		if !seen[want] {
			t.Errorf("expected metric %q to be recorded", want)
		}
	}
	for _, unwanted := range []string{
		MetricNameServerLatencies,
		MetricNameFirstRespLatencies,
		MetricNameRetryCount,
	} {
		if seen[unwanted] {
			t.Errorf("did not expect guarded metric %q to be recorded for single-attempt ReadRow without server latency", unwanted)
		}
	}

	// Verify those 3 metrics ARE recorded when their guard conditions hold.
	rr := tf.CreateTracer(context.Background(), "tbl-a", true)
	rr.SetMethod("ReadRows")
	rr.RecordAttemptStart()
	rr.RecordAttemptCompletion(status.Error(codes.Unavailable, "retry"))
	rr.RecordAttemptStart()
	rr.CurrAttempt().SetServerLatency(12.5)
	rr.SetFirstRespTime(time.Now())
	rr.RecordAttemptCompletion(nil)
	rr.SetCurrOpStatus(codes.OK)
	rr.RecordOperationCompletion()

	rm2 := metricdata.ResourceMetrics{}
	if err := reader.Collect(context.Background(), &rm2); err != nil {
		t.Fatalf("reader.Collect(2): %v", err)
	}
	seen2 := make(map[string]bool)
	for _, sm := range rm2.ScopeMetrics {
		for _, m := range sm.Metrics {
			seen2[m.Name] = true
		}
	}
	for _, want := range []string{
		MetricNameServerLatencies,
		MetricNameFirstRespLatencies,
		MetricNameRetryCount,
	} {
		if !seen2[want] {
			t.Errorf("expected metric %q to be recorded when condition holds", want)
		}
	}
}

func TestTracer_AttrCacheRespectsCapAndIsConcurrencySafe(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	tf, err := NewFactoryForTest("proj", "inst", "app", mp)
	if err != nil {
		t.Fatalf("NewFactoryForTest: %v", err)
	}
	const testCap = 64
	tf.attrCache.maxEntries = testCap

	// Hammer concurrently with > testCap distinct tables so both cap enforcement
	// and concurrent promotion/fallback are exercised under -race.
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(gid int) {
			defer wg.Done()
			for i := 0; i < testCap*2; i++ {
				table := fmt.Sprintf("tbl-%d-%d", gid, i)
				mt := tf.CreateTracer(context.Background(), table, false)
				mt.SetMethod("ReadRow")
				mt.SetCurrOpStatus(codes.OK)
				opt, err := mt.otelMetricAttrOpt(MetricNameOperationLatencies)
				if err != nil {
					t.Errorf("otelMetricAttrOpt: %v", err)
					return
				}
				v, ok := opt.attrSet.Value(attribute.Key(MetricLabelKeyTable))
				if !ok || v.AsString() != table {
					t.Errorf("table attr = %q (ok=%v), want %q", v.AsString(), ok, table)
					return
				}
			}
		}(g)
	}
	wg.Wait()

	if got := tf.attrCache.len(); got != testCap {
		t.Errorf("attrCache.len() = %d, want %d (capped)", got, testCap)
	}
	if !tf.attrCache.full.Load() {
		t.Error("attrCache.full = false after reaching cap, want true")
	}

	// Even when full, uncached entries still resolve accurately.
	mt := tf.CreateTracer(context.Background(), "overflow-table", false)
	mt.SetMethod("MutateRow")
	mt.SetCurrOpStatus(codes.OK)
	want, err := mt.toOtelMetricAttrs(MetricNameOperationLatencies)
	if err != nil {
		t.Fatalf("toOtelMetricAttrs: %v", err)
	}
	got, err := mt.otelMetricAttrOpt(MetricNameOperationLatencies)
	if err != nil {
		t.Fatalf("otelMetricAttrOpt(overflow): %v", err)
	}
	if !got.attrSet.Equals(&want) {
		t.Errorf("overflow attrSet mismatch: got %v, want %v", got.attrSet.ToSlice(), want.ToSlice())
	}
	if gotLen := tf.attrCache.len(); gotLen != testCap {
		t.Errorf("attrCache.len() grew past cap to %d, want %d", gotLen, testCap)
	}
}
