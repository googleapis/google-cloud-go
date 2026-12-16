// Copyright 2024 Google LLC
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

package storage

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"strings"
	"sync"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/resource"
)

func TestStorageMonitoredResource(t *testing.T) {
	ctx := context.Background()
	for _, test := range []struct {
		desc               string
		detectedAttributes []attribute.KeyValue
		wantAttributes     attribute.Set
	}{
		{
			desc: "default values set when GCP attributes are not detected",
			wantAttributes: attribute.NewSet(attribute.KeyValue{
				Key:   "location",
				Value: attribute.StringValue("global"),
			}, attribute.KeyValue{
				Key:   "cloud_platform",
				Value: attribute.StringValue("unknown"),
			}, attribute.KeyValue{
				Key:   "host_id",
				Value: attribute.StringValue("unknown"),
			}, attribute.KeyValue{
				Key:   "project_id",
				Value: attribute.StringValue("project-id"),
			}, attribute.KeyValue{
				Key:   "api",
				Value: attribute.StringValue("grpc"),
			}),
		},
		{
			desc: "use detected values when GCE attributes are detected",
			detectedAttributes: []attribute.KeyValue{
				{Key: "cloud.region",
					Value: attribute.StringValue("us-central1")},
				{Key: "cloud.platform",
					Value: attribute.StringValue("gce")},
				{Key: "host.id",
					Value: attribute.StringValue("gce-instance-id")},
			},
			wantAttributes: attribute.NewSet(attribute.KeyValue{
				Key:   "location",
				Value: attribute.StringValue("us-central1"),
			}, attribute.KeyValue{
				Key:   "cloud_platform",
				Value: attribute.StringValue("gce"),
			}, attribute.KeyValue{
				Key:   "host_id",
				Value: attribute.StringValue("gce-instance-id"),
			}, attribute.KeyValue{
				Key:   "project_id",
				Value: attribute.StringValue("project-id"),
			}, attribute.KeyValue{
				Key:   "api",
				Value: attribute.StringValue("grpc"),
			}),
		},
		{
			desc: "use detected values when FAAS attributes are detected",
			detectedAttributes: []attribute.KeyValue{
				{Key: "cloud.region",
					Value: attribute.StringValue("us-central1")},
				{Key: "cloud.platform",
					Value: attribute.StringValue("cloud-run")},
				{Key: "faas.id",
					Value: attribute.StringValue("run-instance-id")},
			},
			wantAttributes: attribute.NewSet(attribute.KeyValue{
				Key:   "location",
				Value: attribute.StringValue("us-central1"),
			}, attribute.KeyValue{
				Key:   "cloud_platform",
				Value: attribute.StringValue("cloud-run"),
			}, attribute.KeyValue{
				Key:   "host_id",
				Value: attribute.StringValue("run-instance-id"),
			}, attribute.KeyValue{
				Key:   "project_id",
				Value: attribute.StringValue("project-id"),
			}, attribute.KeyValue{
				Key:   "api",
				Value: attribute.StringValue("grpc"),
			}),
		},
	} {
		t.Run(test.desc, func(t *testing.T) {
			smr, err := newStorageMonitoredResource(ctx, "project-id", "grpc", resource.WithAttributes(test.detectedAttributes...))
			if err != nil {
				t.Errorf("newStorageMonitoredResource: %v", err)
			}
			resultSet := smr.resource.Set()
			for _, want := range test.wantAttributes.ToSlice() {
				got, exists := resultSet.Value(want.Key)
				if !exists {
					t.Errorf("resultSet[%v] not set", want.Key)
					continue
				}
				if got != want.Value {
					t.Errorf("want[%v] = %v, got: %v", want.Key, want.Value.AsString(), got.AsString())
					continue
				}
			}
		})
	}
}

func TestNewGRPCMetricContext(t *testing.T) {
	ctx := context.Background()
	mr := metric.NewManualReader()
	attrs := []attribute.KeyValue{
		{Key: "cloud.region",
			Value: attribute.StringValue("us-central1")},
		{Key: "cloud.platform",
			Value: attribute.StringValue("gcp")},
		{Key: "host.id",
			Value: attribute.StringValue("gce-instance-id")},
	}
	cfg := metricsConfig{
		project:         "project-id",
		manualReader:    mr,
		disableExporter: true, // disable since this is a unit test
		resourceOpts:    []resource.Option{resource.WithAttributes(attrs...)},
	}
	mc, err := newGRPCMetricContext(ctx, cfg)
	if err != nil {
		t.Errorf("newGRPCMetricContext: %v", err)
	}
	defer mc.close()
	rm := metricdata.ResourceMetrics{}
	if err := mr.Collect(ctx, &rm); err != nil {
		t.Errorf("ManualReader.Collect: %v", err)
	}
	monitoredResourceWant := map[string]string{
		"gcp.resource_type": "storage.googleapis.com/Client",
		"api":               "grpc",
		"cloud_platform":    "gcp",
		"host_id":           "gce-instance-id",
		"location":          "us-central1",
		"project_id":        "project-id",
		"instance_id":       "ignore",
	}
	for _, attr := range rm.Resource.Attributes() {
		want := monitoredResourceWant[string(attr.Key)]
		if want == "ignore" {
			continue
		}
		got := attr.Value.AsString()
		if want != got {
			t.Errorf("got: %v want: %v", got, want)
		}
	}
}

func TestNewExporterLogSuppressor(t *testing.T) {
	ctx := context.Background()

	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "permission denied", err: fmt.Errorf("PermissionDenied")},
		{name: "unavailable", err: fmt.Errorf("Unavailable: dial tcp: connection refused")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			prev := log.Writer()
			log.SetOutput(&buf)
			t.Cleanup(func() { log.SetOutput(prev) })

			s := &exporterLogSuppressor{Exporter: &failingExporter{err: tc.err}}
			var wg sync.WaitGroup
			for range 8 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					if err := s.Export(ctx, nil); err != nil {
						t.Errorf("Export() = %v, want nil (warning only)", err)
					}
				}()
			}
			wg.Wait()

			logs := buf.String()
			if got := strings.Count(logs, "storage: warning: failed to export client metrics"); got != 1 {
				t.Errorf("warning log count = %d, want 1; logs=%q", got, logs)
			}
			if !strings.Contains(logs, tc.err.Error()) {
				t.Errorf("warning log = %q, want substring %q", logs, tc.err.Error())
			}
		})
	}
}

type failingExporter struct {
	metric.Exporter
	err error
}

func (f *failingExporter) Export(ctx context.Context, rm *metricdata.ResourceMetrics) error {
	if f.err != nil {
		return f.err
	}
	return fmt.Errorf("PermissionDenied")
}

func TestNewGRPCMetricContextWithCustomProvider(t *testing.T) {
	// Create a manual reader for collecting metrics.
	mr := metric.NewManualReader()

	// Create a custom meter provider with the manual reader.
	customProvider := metric.NewMeterProvider(
		metric.WithReader(mr),
	)
	ctx := context.Background()

	cfg := metricsConfig{
		// Empty project and no resourceOpts verify the default GCM exporter
		// is skipped when a custom MeterProvider is supplied.
		project:       "",
		meterProvider: customProvider, // use custom provider
	}

	mc, err := newGRPCMetricContext(ctx, cfg)
	if err != nil {
		t.Errorf("newGRPCMetricContext: %v", err)
	}

	// Verify the provider in metricsContext is our custom provider.
	if mc.provider != customProvider {
		t.Errorf("metricsContext.provider = %v, want %v", mc.provider, customProvider)
	}

	// Closing metricsContext must not shut down a caller-owned MeterProvider.
	mc.close()
	rm := metricdata.ResourceMetrics{}
	if err := mr.Collect(ctx, &rm); err != nil {
		t.Errorf("ManualReader.Collect after mc.close(): %v", err)
	}

	// disableExporter with empty project must also succeed off-GCE for in-memory tests.
	mcNoProj, err := newGRPCMetricContext(ctx, metricsConfig{
		manualReader:    metric.NewManualReader(),
		disableExporter: true,
	})
	if err != nil {
		t.Errorf("newGRPCMetricContext(disableExporter, empty project): %v", err)
	} else {
		mcNoProj.close()
	}
}

func TestNewGRPCMetricContextWithCustomProviderExporter(t *testing.T) {
	// 1. Create a custom meter provider.
	mr := metric.NewManualReader()
	customProvider := metric.NewMeterProvider(
		metric.WithReader(mr),
	)
	// 2. Create a custom `failingExporter`.
	failingExp := &failingExporter{}
	customExporter := metric.Exporter(failingExp)

	// 3. Create the metrics context with both the custom provider and the custom exporter.
	// The custom provider should take precedence and prevent the failing exporter from being used.
	ctx := context.Background()
	cfg := metricsConfig{
		project:        "project-id",
		meterProvider:  customProvider,
		customExporter: &customExporter,
	}

	mc, err := newGRPCMetricContext(ctx, cfg)
	if err != nil {
		t.Errorf("newGRPCMetricContext: %v", err)
	}
	// 4. Verification: The `failingExporter` should not have been used.
	// We expect the close to succeed, which means the failing exporter was not registered.
	// If the failing exporter had been used, mc.close() would likely panic or return an error.
	mc.close()
}
