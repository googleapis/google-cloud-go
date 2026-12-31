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

package spanner

import (
	"context"
	"io"
	"log"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/grpc-gcp-go/grpcgcp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/sdk/instrumentation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// newTestDirectPathFallback returns a fallback state whose windows only the
// test closes.
func newTestDirectPathFallback(t *testing.T) *directPathFallback {
	t.Helper()
	return newTestDirectPathFallbackWithMetrics(t, nil)
}

func newTestDirectPathFallbackWithMetrics(t *testing.T, mp metric.MeterProvider) *directPathFallback {
	t.Helper()
	f := newDirectPathFallback(mp, log.New(io.Discard, "", 0), nil, time.Hour, directPathFallbackRecoveryConfig{})
	t.Cleanup(f.close)
	return f
}

func recordDirectPathOutcomes(f *directPathFallback, outcomes ...codes.Code) {
	for _, c := range outcomes {
		var err error
		if c != 0 {
			err = status.Error(c, c.String())
		}
		f.recordAttempt(context.Background(), f.current(), err)
	}
}

func repeatCode(c codes.Code, n int) []codes.Code {
	out := make([]codes.Code, n)
	for i := range out {
		out[i] = c
	}
	return out
}

func TestDirectPathFallbackSwitchRule(t *testing.T) {
	skipDialectRerun(t)
	tests := []struct {
		name     string
		outcomes []codes.Code
		want     bool
	}{
		{name: "empty window", want: false},
		{name: "single UNAVAILABLE", outcomes: []codes.Code{codes.Unavailable}, want: true},
		{name: "single DEADLINE_EXCEEDED", outcomes: []codes.Code{codes.DeadlineExceeded}, want: true},
		{name: "single UNAUTHENTICATED", outcomes: []codes.Code{codes.Unauthenticated}, want: true},
		{name: "every call failed", outcomes: repeatCode(codes.Unavailable, 50), want: true},
		{name: "one success among failures", outcomes: append(repeatCode(codes.Unavailable, 50), codes.OK), want: false},
		{name: "failure first then successes", outcomes: append([]codes.Code{codes.Unavailable}, repeatCode(codes.OK, 1000)...), want: false},
		{name: "successes then a failure", outcomes: append(repeatCode(codes.OK, 1000), codes.Unavailable), want: false},
		{name: "one channel of four failing", outcomes: []codes.Code{codes.OK, codes.OK, codes.OK, codes.Unavailable}, want: false},
		{name: "non-fallback errors count as successes", outcomes: []codes.Code{codes.Internal, codes.ResourceExhausted, codes.Canceled, codes.Aborted}, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newTestDirectPathFallback(t)
			recordDirectPathOutcomes(f, tt.outcomes...)
			if f.current().fallback {
				t.Fatal("pool fell back before the window closed")
			}
			res := f.closeWindow(time.Now())
			if res.switched != tt.want {
				t.Fatalf("switched mismatch for %d failures and %d successes\n Got: %v\nWant: %v", res.failures, res.successes, res.switched, tt.want)
			}
			if got := f.current().fallback; got != tt.want {
				t.Fatalf("current window fallback mismatch\n Got: %v\nWant: %v", got, tt.want)
			}
		})
	}
}

func TestDirectPathFallbackIsOneWay(t *testing.T) {
	skipDialectRerun(t)
	f := newTestDirectPathFallback(t)
	before := f.current()
	recordDirectPathOutcomes(f, codes.Unavailable)
	if res := f.closeWindow(time.Now()); !res.switched {
		t.Fatal("pool did not fall back after a window of failures")
	}
	after := f.current()
	if !after.fallback || after.generation != before.generation+1 {
		t.Fatalf("window after switch = {generation: %d, fallback: %v}, want {generation: %d, fallback: true}", after.generation, after.fallback, before.generation+1)
	}

	f.recordAttempt(context.Background(), before, nil)
	for i := 0; i < 3; i++ {
		f.recordAttempt(context.Background(), f.current(), nil)
		if res := f.closeWindow(time.Now()); res.switched {
			t.Fatal("closing a fallback window switched again")
		}
	}
	if got := f.current(); got != after {
		t.Fatalf("fallback window replaced: got generation %d, want the switch window", got.generation)
	}
}

func TestDirectPathFallbackIgnoresOutcomesOfOtherGenerations(t *testing.T) {
	skipDialectRerun(t)
	f := newTestDirectPathFallback(t)
	f.window.Store(&fallbackWindow{generation: 2, start: time.Now()})
	f.record(0, codes.Unavailable)
	f.record(1, codes.Unavailable)
	if res := f.closeWindow(time.Now()); res.failures != 0 || res.switched {
		t.Fatalf("stale outcomes counted: %+v", res)
	}
	f.record(2, codes.Unavailable)
	if res := f.closeWindow(time.Now()); res.failures != 1 || !res.switched {
		t.Fatalf("current-generation outcome not counted: %+v", res)
	}
}

func TestDirectPathFallbackInFlightAttemptFinishingAfterSwitch(t *testing.T) {
	skipDialectRerun(t)
	f := newTestDirectPathFallback(t)
	inFlight := f.current() // sent on DirectPath before the switch
	recordDirectPathOutcomes(f, codes.Unavailable)
	f.closeWindow(time.Now())
	f.recordAttempt(context.Background(), inFlight, status.Error(codes.Unavailable, "late"))
	if got := f.current().outcomes.Load(); got != 0 {
		t.Fatalf("fallback window outcomes = %#x, want 0", got)
	}
}

func TestDirectPathFallbackWindowCloseLosesNoOutcome(t *testing.T) {
	skipDialectRerun(t)
	f := newTestDirectPathFallback(t)
	const (
		writers   = 8
		perWriter = 20000
	)
	stop := make(chan struct{})
	var closed []fallbackWindowResult
	closerDone := make(chan struct{})
	go func() {
		defer close(closerDone)
		for {
			select {
			case <-stop:
				return
			default:
			}
			res := f.closeWindowForTest(time.Now())
			closed = append(closed, res)
		}
	}()
	gen := f.current().generation
	var wg sync.WaitGroup
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < perWriter; i++ {
				code := codes.OK
				if (i+w)%10 == 0 {
					code = codes.Unavailable
				}
				f.record(gen, code)
			}
		}(w)
	}
	wg.Wait()
	close(stop)
	<-closerDone
	closed = append(closed, f.closeWindowForTest(time.Now()))

	var failures, successes uint64
	for _, res := range closed {
		failures += res.failures
		successes += res.successes
	}
	const total = writers * perWriter
	if got := failures + successes; got != total {
		t.Fatalf("outcomes counted across %d windows = %d, want %d", len(closed), got, total)
	}
	if want := uint64(total / 10); failures != want {
		t.Fatalf("failures counted = %d, want %d", failures, want)
	}
}

// closeWindowForTest closes the current window like closeWindow but never
// switches, so counting can be observed over many windows.
func (f *directPathFallback) closeWindowForTest(now time.Time) fallbackWindowResult {
	f.closeMu.Lock()
	defer f.closeMu.Unlock()
	w := f.window.Load()
	failures, successes := unpackFallbackOutcomes(w.outcomes.Or(fallbackWindowSealed))
	f.window.Store(&fallbackWindow{generation: w.generation, start: now})
	return fallbackWindowResult{failures: failures, successes: successes}
}

func TestDirectPathFallbackLoopSwitchesAndStops(t *testing.T) {
	skipDialectRerun(t)
	f := newDirectPathFallback(nil, log.New(io.Discard, "", 0), nil, 5*time.Millisecond, directPathFallbackRecoveryConfig{})
	t.Cleanup(f.close)
	var hookCalls int
	var mu sync.Mutex
	f.addSwitchHook(func() {
		mu.Lock()
		hookCalls++
		mu.Unlock()
	})
	recordDirectPathOutcomes(f, codes.Unavailable)
	select {
	case <-f.done:
	case <-time.After(10 * time.Second):
		t.Fatal("window loop did not stop after switching")
	}
	if !f.current().fallback {
		t.Fatal("pool did not fall back")
	}
	mu.Lock()
	defer mu.Unlock()
	if hookCalls != 1 {
		t.Fatalf("switch hook calls = %d, want 1", hookCalls)
	}
}

func TestDirectPathFallbackClose(t *testing.T) {
	skipDialectRerun(t)
	f := newTestDirectPathFallback(t)
	f.close()
	f.close()
	if f.ctx.Err() == nil {
		t.Fatal("close did not cancel the fallback context")
	}
	var off *directPathFallback
	off.close()
}

func TestDirectPathFallbackMetrics(t *testing.T) {
	skipDialectRerun(t)
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { provider.Shutdown(context.Background()) })
	f := newTestDirectPathFallbackWithMetrics(t, provider)

	recordDirectPathOutcomes(f, codes.Unavailable, codes.Unavailable)
	f.closeWindow(time.Now())
	recordDirectPathOutcomes(f, codes.OK)

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	got := map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		if want := (instrumentation.Scope{Name: grpcGcpMetricMeterName, Version: grpcgcp.Version}); sm.Scope != want {
			t.Fatalf("meter scope = %+v, want grpc-gcp-go's %+v", sm.Scope, want)
		}
		for _, m := range sm.Metrics {
			sum, ok := m.Data.(metricdata.Sum[int64])
			if !ok {
				t.Fatalf("metric %q data type = %T, want metricdata.Sum[int64]", m.Name, m.Data)
			}
			for _, p := range sum.DataPoints {
				got[m.Name+"|"+attrString(p.Attributes)] += p.Value
			}
		}
	}
	want := map[string]int64{
		metricNameEEFFallbackCount + "|from_channel_name=primary,to_channel_name=fallback": 1,
		metricNameEEFCallStatus + "|channel_name=primary,status_code=Unavailable":          2,
		metricNameEEFCallStatus + "|channel_name=fallback,status_code=OK":                  1,
	}
	if len(got) != len(want) {
		t.Fatalf("metric points mismatch\n Got: %v\nWant: %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("metric points mismatch\n Got: %v\nWant: %v", got, want)
		}
	}
}

func TestDirectPathFallbackWithoutMetricsWhenACounterCannotBeCreated(t *testing.T) {
	skipDialectRerun(t)
	for _, counter := range []string{metricNameEEFFallbackCount, metricNameEEFCallStatus} {
		t.Run(counter, func(t *testing.T) {
			logger := &lockedBuffer{}
			mp := &failingDCPMeterProvider{meter: &failingDCPMeter{failCounterName: counter}}
			f := newDirectPathFallback(mp, log.New(logger, "", 0), nil, time.Hour, directPathFallbackRecoveryConfig{})
			t.Cleanup(f.close)
			if got, want := logger.String(), "spanner: DirectPath fallback metrics are disabled: test counter registration failure"; !strings.Contains(got, want) {
				t.Fatalf("log = %q, want it to contain %q", got, want)
			}
			recordDirectPathOutcomes(f, codes.OK, codes.Unavailable)
			if res := f.closeWindow(time.Now()); res.switched || res.failures != 1 || res.successes != 1 {
				t.Fatalf("window with a success = %+v, want 1 failure, 1 success and no switch", res)
			}
			recordDirectPathOutcomes(f, codes.Unavailable)
			if res := f.closeWindow(time.Now()); !res.switched {
				t.Fatalf("pool did not fall back: %+v", res)
			}
			recordDirectPathOutcomes(f, codes.OK)
		})
	}
}

func TestDirectPathFallbackMetricsWithCodeBeyondInt32(t *testing.T) {
	skipDialectRerun(t)
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { provider.Shutdown(context.Background()) })
	f := newTestDirectPathFallbackWithMetrics(t, provider)

	for _, code := range []codes.Code{1 << 31, math.MaxUint32} {
		f.metrics.recordCall(context.Background(), false, code)
	}
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	m, ok := findTestMetric(rm, metricNameEEFCallStatus)
	if !ok {
		t.Fatalf("no %s metric", metricNameEEFCallStatus)
	}
	if got, want := len(m.Data.(metricdata.Sum[int64]).DataPoints), 2; got != want {
		t.Fatalf("%s points = %d, want %d", metricNameEEFCallStatus, got, want)
	}
}

func attrString(set attribute.Set) string {
	var s string
	iter := set.Iter()
	for iter.Next() {
		kv := iter.Attribute()
		if s != "" {
			s += ","
		}
		s += string(kv.Key) + "=" + kv.Value.AsString()
	}
	return s
}

// TestDirectPathFallbackProductionCloseLosesNoOutcome repeats the conservation
// check through closeWindow itself, with outcomes that never switch the pool.
func TestDirectPathFallbackProductionCloseLosesNoOutcome(t *testing.T) {
	skipDialectRerun(t)
	f := newTestDirectPathFallback(t)
	const writers, perWriter = 8, 20000
	stop := make(chan struct{})
	closerDone := make(chan uint64)
	go func() {
		var counted uint64
		for {
			select {
			case <-stop:
				closerDone <- counted
				return
			default:
			}
			counted += f.closeWindow(time.Now()).successes
		}
	}()
	gen := f.current().generation
	var wg sync.WaitGroup
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < perWriter; i++ {
				f.record(gen, codes.OK)
			}
		}()
	}
	wg.Wait()
	close(stop)
	counted := <-closerDone + f.closeWindow(time.Now()).successes
	if counted != writers*perWriter {
		t.Fatalf("outcomes counted through closeWindow = %d, want %d", counted, writers*perWriter)
	}
}

func TestDirectPathFallbackIgnoresCallerCancellation(t *testing.T) {
	skipDialectRerun(t)
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { provider.Shutdown(context.Background()) })
	f := newTestDirectPathFallbackWithMetrics(t, provider)

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	f.recordAttempt(cancelled, f.current(), status.Error(codes.Canceled, "context canceled"))
	if res := f.closeWindow(time.Now()); res.failures != 0 || res.successes != 0 {
		t.Fatalf("caller cancellation counted: %+v", res)
	}
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	if _, ok := findTestMetric(rm, metricNameEEFCallStatus); ok {
		t.Fatal("caller cancellation reported in eef.call_status")
	}

	// A CANCELLED status the caller did not cause still counts as a success,
	// as it did with grpc-gcp-go.
	f.recordAttempt(context.Background(), f.current(), status.Error(codes.Canceled, "cancelled by the server"))
	if res := f.closeWindow(time.Now()); res.successes != 1 {
		t.Fatalf("server cancellation not counted as a success: %+v", res)
	}

	// Callers that give up on a blackholed DirectPath do not hide it.
	f.recordAttempt(cancelled, f.current(), status.Error(codes.Canceled, "context canceled"))
	f.recordAttempt(context.Background(), f.current(), status.Error(codes.DeadlineExceeded, "deadline exceeded"))
	if res := f.closeWindow(time.Now()); !res.switched {
		t.Fatalf("pool did not fall back: %+v", res)
	}
}

// TestDirectPathFallbackCountsHungAttemptInTheWindowItEnds covers an attempt
// sent in one window that times out in the next. Dropping it would drop
// exactly the hung calls of a blackhole.
func TestDirectPathFallbackCountsHungAttemptInTheWindowItEnds(t *testing.T) {
	skipDialectRerun(t)
	f := newTestDirectPathFallback(t)
	sent := f.current()
	if res := f.closeWindow(time.Now()); res.switched {
		t.Fatal("empty window switched")
	}
	f.recordAttempt(context.Background(), sent, status.Error(codes.DeadlineExceeded, "deadline exceeded"))
	if res := f.closeWindow(time.Now()); !res.switched {
		t.Fatalf("hung attempt did not count in the window it ended in: %+v", res)
	}
}

func (f *directPathFallback) recordAttempt(ctx context.Context, w *fallbackWindow, err error) {
	f.recordSlotAttempt(ctx, w, w.fallback, err)
}
