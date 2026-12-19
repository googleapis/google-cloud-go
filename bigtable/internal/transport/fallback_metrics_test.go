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

	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func TestChannelFallbackMetricListener_NilMeterProviderNoOp(t *testing.T) {
	l := NewChannelFallbackMetricListener(nil, nil)
	if l == nil {
		t.Fatal("NewChannelFallbackMetricListener(nil, nil) = nil, want non-nil no-op")
	}
	// Must not panic.
	l.OnFallback("session_directpath", "session_cloudpath", ChannelFallbackReasonErrorRate)
}

func TestChannelFallbackMetricListener_RecordsCounterAndAttributes(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })

	l := NewChannelFallbackMetricListener(mp, nil)
	l.OnFallback("session_directpath", "session_cloudpath", ChannelFallbackReasonErrorRate)
	l.OnFallback("session_cloudpath", "session_directpath", ChannelFallbackReasonFallbackDisable)
	l.OnFallback("session_directpath", "session_cloudpath", ChannelFallbackReasonErrorRate)

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}

	var found *metricdata.Metrics
	for _, sm := range rm.ScopeMetrics {
		if sm.Scope.Name != clientMeterName {
			continue
		}
		for i := range sm.Metrics {
			if sm.Metrics[i].Name == channelFallbackCountMetricName {
				found = &sm.Metrics[i]
				break
			}
		}
	}
	if found == nil {
		t.Fatalf("metric %q under scope %q not found in %+v", channelFallbackCountMetricName, clientMeterName, rm.ScopeMetrics)
	}
	if found.Unit != "1" {
		t.Errorf("Unit = %q, want %q", found.Unit, "1")
	}
	if found.Description != "Number of fallback occurrences." {
		t.Errorf("Description = %q, want %q", found.Description, "Number of fallback occurrences.")
	}

	sum, ok := found.Data.(metricdata.Sum[int64])
	if !ok {
		t.Fatalf("metric data type = %T, want metricdata.Sum[int64]", found.Data)
	}
	if !sum.IsMonotonic {
		t.Error("IsMonotonic = false, want true")
	}

	type attrKey struct {
		from, to, reason string
	}
	got := make(map[attrKey]int64, len(sum.DataPoints))
	for _, dp := range sum.DataPoints {
		from, _ := dp.Attributes.Value(attribute.Key("from"))
		to, _ := dp.Attributes.Value(attribute.Key("to"))
		reason, _ := dp.Attributes.Value(attribute.Key("reason"))
		got[attrKey{from: from.AsString(), to: to.AsString(), reason: reason.AsString()}] = dp.Value
	}

	wantErrRate := attrKey{from: "session_directpath", to: "session_cloudpath", reason: "ERROR_RATE"}
	if got[wantErrRate] != 2 {
		t.Errorf("count[%+v] = %d, want 2 (all=%+v)", wantErrRate, got[wantErrRate], got)
	}
	wantDisable := attrKey{from: "session_cloudpath", to: "session_directpath", reason: "FALLBACK_DISABLE"}
	if got[wantDisable] != 1 {
		t.Errorf("count[%+v] = %d, want 1 (all=%+v)", wantDisable, got[wantDisable], got)
	}
}
