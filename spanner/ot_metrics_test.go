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

package spanner

import (
	"context"
	"testing"

	"cloud.google.com/go/spanner/internal/transport"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"google.golang.org/grpc/metadata"
)

func TestRecordGFELatencyMetricsOT(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name               string
		md                 metadata.MD
		nilMissingCounter  bool
		wantLatencyCount   uint64
		wantLatencySum     int64
		wantMissingCounter int64
	}{
		{
			name:             "GFE duration recorded",
			md:               metadata.Pairs(transport.ServerTimingHeaderKey, "gfet4t7; dur=123.45"),
			wantLatencyCount: 1,
			wantLatencySum:   123,
		},
		{
			name:             "explicit zero GFE duration recorded",
			md:               metadata.Pairs(transport.ServerTimingHeaderKey, "gfet4t7; dur=0"),
			wantLatencyCount: 1,
			wantLatencySum:   0,
		},
		{
			name:               "missing server-timing increments missing GFE count",
			md:                 metadata.MD{},
			wantMissingCounter: 1,
		},
		{
			name: "AFE-only DirectPath header records neither GFE latency nor missing count",
			md:   metadata.Pairs(transport.ServerTimingHeaderKey, "afe; dur=12"),
		},
		{
			name:              "missing GFE with nil missing counter records nothing",
			md:                metadata.MD{},
			nilMissingCounter: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			reader, provider := newTestMeterProvider()
			defer provider.Shutdown(context.Background())

			cfg := &openTelemetryConfig{enabled: true}
			setOpenTelemetryMetricProvider(cfg, provider, nil)
			if tc.nilMissingCounter {
				cfg.gfeHeaderMissingCount = nil
			}

			if err := recordGFELatencyMetricsOT(context.Background(), tc.md, "query", cfg); err != nil {
				t.Fatalf("recordGFELatencyMetricsOT() error = %v", err)
			}
			rm := collectTestMetrics(t, reader)

			latMetric, hasLat := findTestMetric(rm, metricsPrefix+"gfe_latency")
			if tc.wantLatencyCount == 0 {
				if hasLat {
					t.Fatalf("unexpected gfe_latency recorded: %+v", latMetric)
				}
			} else {
				if !hasLat {
					t.Fatal("expected gfe_latency metric to be recorded")
				}
				hist := latMetric.Data.(metricdata.Histogram[int64])
				if len(hist.DataPoints) != 1 || hist.DataPoints[0].Count != tc.wantLatencyCount || hist.DataPoints[0].Sum != tc.wantLatencySum {
					t.Fatalf("gfe_latency = %+v, want count=%d sum=%d", hist.DataPoints, tc.wantLatencyCount, tc.wantLatencySum)
				}
			}

			missMetric, hasMiss := findTestMetric(rm, metricsPrefix+"gfe_header_missing_count")
			if tc.wantMissingCounter == 0 {
				if hasMiss {
					t.Fatalf("unexpected gfe_header_missing_count recorded: %+v", missMetric)
				}
			} else {
				if !hasMiss {
					t.Fatal("expected gfe_header_missing_count metric to be recorded")
				}
				sum := missMetric.Data.(metricdata.Sum[int64])
				if len(sum.DataPoints) != 1 || sum.DataPoints[0].Value != tc.wantMissingCounter {
					t.Fatalf("gfe_header_missing_count = %+v, want %d", sum.DataPoints, tc.wantMissingCounter)
				}
			}
		})
	}
}
