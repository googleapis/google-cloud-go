//go:build !disable_grpc_modules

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

package storage

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/storage/experimental"
	"github.com/google/go-cmp/cmp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/resource"
	"google.golang.org/api/option"
	gtransport "google.golang.org/api/transport/grpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/experimental/stats"
	"google.golang.org/grpc/resolver"
	"google.golang.org/grpc/xds"
	"google.golang.org/protobuf/types/known/emptypb"
)

type xdsMetricSpec struct {
	name                    string
	metricName              string
	wantDescriptorType      stats.MetricType
	wantInstrumentKind      metric.InstrumentKind
	wantUnit                string
	wantLabels              []string
	wantCloudMonitoringType string
}

var wantGRPCXDSClientMetrics = []xdsMetricSpec{
	{
		name:                    "connected",
		metricName:              "grpc.xds_client.connected",
		wantDescriptorType:      stats.MetricTypeIntAsyncGauge,
		wantInstrumentKind:      metric.InstrumentKindObservableGauge,
		wantUnit:                "{bool}",
		wantLabels:              []string{"grpc.target", "grpc.xds.server"},
		wantCloudMonitoringType: "storage.googleapis.com/client/grpc/xds_client/connected",
	},
	{
		name:                    "server_failure",
		metricName:              "grpc.xds_client.server_failure",
		wantDescriptorType:      stats.MetricTypeIntCount,
		wantInstrumentKind:      metric.InstrumentKindCounter,
		wantUnit:                "{failure}",
		wantLabels:              []string{"grpc.target", "grpc.xds.server"},
		wantCloudMonitoringType: "storage.googleapis.com/client/grpc/xds_client/server_failure",
	},
	{
		name:                    "resource_updates_valid",
		metricName:              "grpc.xds_client.resource_updates_valid",
		wantDescriptorType:      stats.MetricTypeIntCount,
		wantInstrumentKind:      metric.InstrumentKindCounter,
		wantUnit:                "{resource}",
		wantLabels:              []string{"grpc.target", "grpc.xds.server", "grpc.xds.resource_type"},
		wantCloudMonitoringType: "storage.googleapis.com/client/grpc/xds_client/resource_updates_valid",
	},
	{
		name:                    "resource_updates_invalid",
		metricName:              "grpc.xds_client.resource_updates_invalid",
		wantDescriptorType:      stats.MetricTypeIntCount,
		wantInstrumentKind:      metric.InstrumentKindCounter,
		wantUnit:                "{resource}",
		wantLabels:              []string{"grpc.target", "grpc.xds.server", "grpc.xds.resource_type"},
		wantCloudMonitoringType: "storage.googleapis.com/client/grpc/xds_client/resource_updates_invalid",
	},
	{
		name:                    "resources",
		metricName:              "grpc.xds_client.resources",
		wantDescriptorType:      stats.MetricTypeIntAsyncGauge,
		wantInstrumentKind:      metric.InstrumentKindObservableGauge,
		wantUnit:                "{resource}",
		wantLabels:              []string{"grpc.target", "grpc.xds.authority", "grpc.xds.cache_state", "grpc.xds.resource_type"},
		wantCloudMonitoringType: "storage.googleapis.com/client/grpc/xds_client/resources",
	},
}

// TestGRPCXDSClientMetricDescriptors pins the grpc-go registry descriptors and
// Cloud Monitoring type formatting for the five enabled xDS client metrics so
// dependency upgrades that rename a metric or change its labels fail loudly.
func TestGRPCXDSClientMetricDescriptors(t *testing.T) {
	for _, tc := range wantGRPCXDSClientMetrics {
		t.Run(tc.name, func(t *testing.T) {
			desc := stats.DescriptorForMetric(tc.metricName)
			if desc == nil {
				t.Fatalf("stats.DescriptorForMetric(%q) = nil, want registered descriptor", tc.metricName)
			}
			if desc.Type != tc.wantDescriptorType {
				t.Errorf("stats.DescriptorForMetric(%q).Type = %v, want %v", tc.metricName, desc.Type, tc.wantDescriptorType)
			}
			if desc.Unit != tc.wantUnit {
				t.Errorf("stats.DescriptorForMetric(%q).Unit = %q, want %q", tc.metricName, desc.Unit, tc.wantUnit)
			}
			if diff := cmp.Diff(tc.wantLabels, desc.Labels); diff != "" {
				t.Errorf("stats.DescriptorForMetric(%q).Labels mismatch (-want +got):\n%s", tc.metricName, diff)
			}
			if len(desc.OptionalLabels) != 0 {
				t.Errorf("stats.DescriptorForMetric(%q).OptionalLabels = %v, want empty", tc.metricName, desc.OptionalLabels)
			}
			if got := formatMetricWithPrefix(metricdata.Metrics{Name: tc.metricName}, metricPrefix); got != tc.wantCloudMonitoringType {
				t.Errorf("formatMetricWithPrefix(%q, %q) = %q, want %q", tc.metricName, metricPrefix, got, tc.wantCloudMonitoringType)
			}
		})
	}
}

// TestNewGRPCMetricContext_SelectsXDSClientMetrics verifies that
// newGRPCMetricContext enables all five xDS client metrics in grpc-go's OTel
// stats handler across both custom-provider-only and dual-export modes.
func TestNewGRPCMetricContext_SelectsXDSClientMetrics(t *testing.T) {
	for _, tc := range []struct {
		name            string
		disableExporter bool
	}{
		{name: "custom_provider_only", disableExporter: true},
		{name: "dual_export", disableExporter: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			registered := make(map[string]metric.Instrument)
			view := func(inst metric.Instrument) (metric.Stream, bool) {
				if inst.Scope.Name == "grpc-go" {
					mu.Lock()
					registered[inst.Name] = inst
					mu.Unlock()
				}
				return metric.Stream{}, false
			}

			userMP := metric.NewMeterProvider(
				metric.WithReader(metric.NewManualReader()),
				metric.WithView(view),
			)
			t.Cleanup(func() { _ = userMP.Shutdown(context.Background()) })

			if !tc.disableExporter {
				stubGRPCGCMExporterFactory(t, func(*storageMonitoredResource, ...option.ClientOption) (metric.Exporter, error) {
					return &recordingMetricExporter{}, nil
				})
			}

			mc, err := newGRPCMetricContext(t.Context(), metricsConfig{
				project:         "test-project",
				meterProvider:   userMP,
				disableExporter: tc.disableExporter,
				resourceOpts:    []resource.Option{},
			})
			if err != nil {
				t.Fatalf("newGRPCMetricContext(%s) error = %v, want nil", tc.name, err)
			}
			defer mc.close()

			mu.Lock()
			defer mu.Unlock()
			for _, want := range wantGRPCXDSClientMetrics {
				inst, ok := registered[want.metricName]
				if !ok {
					t.Errorf("newGRPCMetricContext(%s) did not register %q on grpc-go meter", tc.name, want.metricName)
					continue
				}
				if inst.Kind != want.wantInstrumentKind {
					t.Errorf("newGRPCMetricContext(%s) registered %q kind = %v, want %v", tc.name, want.metricName, inst.Kind, want.wantInstrumentKind)
				}
				if inst.Unit != want.wantUnit {
					t.Errorf("newGRPCMetricContext(%s) registered %q unit = %q, want %q", tc.name, want.metricName, inst.Unit, want.wantUnit)
				}
			}
		})
	}
}

// TestNewGRPCMetricContext_XDSClientDualExport_MeterProvider verifies that a
// loopback xDS client wired through mc.clientOpts delivers both synchronous
// counters and asynchronous observable gauges through dualMeterProvider to the
// caller's MeterProvider and the built-in Cloud Monitoring exporter.
func TestNewGRPCMetricContext_XDSClientDualExport_MeterProvider(t *testing.T) {
	userMP, userReader := newTestManualMeterProvider(t)
	// Attach a manual reader after gcmReader on the owned provider so the test
	// waits for dualMeterProvider's secondary side before flushing gcmRec.
	gcmReader := metric.NewManualReader()
	gcmRec := &recordingMetricExporter{}
	stubGRPCGCMExporterFactory(t, func(*storageMonitoredResource, ...option.ClientOption) (metric.Exporter, error) {
		return gcmRec, nil
	})

	const target = "xds:///test-service"
	wantLiveSpecs := liveLoopbackXDSMetricSpecs()
	gotMetrics := collectLoopbackXDSMetrics(t, metricsConfig{
		project:       "test-project",
		meterProvider: userMP,
		manualReader:  gcmReader,
		resourceOpts:  []resource.Option{},
	}, target, wantLiveSpecs, userReader, gcmReader)

	gcmNames := exportedMetricNames(gcmRec)
	for _, spec := range wantLiveSpecs {
		m := gotMetrics[spec.metricName]
		attrs, ok := firstMetricAttrSet(m)
		if !ok {
			t.Errorf("newGRPCMetricContext(meterProvider) metric %q had no datapoints (data type %T)", spec.metricName, m.Data)
			continue
		}
		wantKeys := slices.Clone(spec.wantLabels)
		slices.Sort(wantKeys)
		if diff := cmp.Diff(wantKeys, sortedAttrKeys(attrs)); diff != "" {
			t.Errorf("newGRPCMetricContext(meterProvider) metric %q attribute keys mismatch (-want +got):\n%s", spec.metricName, diff)
		}
		if gotTarget, present := attrs.Value("grpc.target"); !present || gotTarget.AsString() != target {
			t.Errorf("newGRPCMetricContext(meterProvider) metric %q grpc.target = %q (present=%t), want %q", spec.metricName, gotTarget.AsString(), present, target)
		}
		if !gcmNames[spec.metricName] {
			t.Errorf("newGRPCMetricContext(meterProvider) GCM exporter missing %q; exported names = %v", spec.metricName, gcmNames)
		}
	}
}

// TestNewGRPCMetricContext_XDSClientDualExport_CustomExporter verifies that a
// loopback xDS client wired through mc.clientOpts on the owned MeterProvider
// path delivers both synchronous counters and asynchronous observable gauges to
// the custom exporter and the built-in Cloud Monitoring exporter.
func TestNewGRPCMetricContext_XDSClientDualExport_CustomExporter(t *testing.T) {
	reader := metric.NewManualReader()
	userRec := &recordingMetricExporter{}
	var userExp metric.Exporter = userRec
	gcmRec := &recordingMetricExporter{}
	stubGRPCGCMExporterFactory(t, func(*storageMonitoredResource, ...option.ClientOption) (metric.Exporter, error) {
		return gcmRec, nil
	})

	const target = "xds:///test-service"
	wantLiveSpecs := liveLoopbackXDSMetricSpecs()
	gotMetrics := collectLoopbackXDSMetrics(t, metricsConfig{
		project:        "test-project",
		interval:       time.Hour,
		customExporter: &userExp,
		manualReader:   reader,
		resourceOpts:   []resource.Option{},
	}, target, wantLiveSpecs, reader)

	userNames := exportedMetricNames(userRec)
	gcmNames := exportedMetricNames(gcmRec)
	for _, spec := range wantLiveSpecs {
		m := gotMetrics[spec.metricName]
		attrs, ok := firstMetricAttrSet(m)
		if !ok {
			t.Errorf("newGRPCMetricContext(customExporter) metric %q had no datapoints (data type %T)", spec.metricName, m.Data)
			continue
		}
		wantKeys := slices.Clone(spec.wantLabels)
		slices.Sort(wantKeys)
		if diff := cmp.Diff(wantKeys, sortedAttrKeys(attrs)); diff != "" {
			t.Errorf("newGRPCMetricContext(customExporter) metric %q attribute keys mismatch (-want +got):\n%s", spec.metricName, diff)
		}
		if gotTarget, present := attrs.Value("grpc.target"); !present || gotTarget.AsString() != target {
			t.Errorf("newGRPCMetricContext(customExporter) metric %q grpc.target = %q (present=%t), want %q", spec.metricName, gotTarget.AsString(), present, target)
		}
		if !userNames[spec.metricName] {
			t.Errorf("newGRPCMetricContext(customExporter) user exporter missing %q; exported names = %v", spec.metricName, userNames)
		}
		if !gcmNames[spec.metricName] {
			t.Errorf("newGRPCMetricContext(customExporter) GCM exporter missing %q; exported names = %v", spec.metricName, gcmNames)
		}
	}
}

// TestNewGRPCMetricContext_NonXDSChannelOmitsXDSMetrics verifies that enabling
// xDS client metrics does not emit xDS series on plain non-xDS gRPC channels.
func TestNewGRPCMetricContext_NonXDSChannelOmitsXDSMetrics(t *testing.T) {
	addr := startTestGRPCServer(t)
	userMP, userReader := newTestManualMeterProvider(t)
	gcmRec := &recordingMetricExporter{}
	stubGRPCGCMExporterFactory(t, func(*storageMonitoredResource, ...option.ClientOption) (metric.Exporter, error) {
		return gcmRec, nil
	})

	mc, err := newGRPCMetricContext(t.Context(), metricsConfig{
		project:       "test-project",
		meterProvider: userMP,
		resourceOpts:  []resource.Option{},
	})
	if err != nil {
		t.Fatalf("newGRPCMetricContext() error = %v, want nil", err)
	}
	closeMetrics := sync.OnceFunc(mc.close)
	t.Cleanup(closeMetrics)

	dialOpts := append([]option.ClientOption{
		option.WithEndpoint(addr),
		option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())),
	}, mc.clientOpts...)
	conn, err := gtransport.Dial(t.Context(), dialOpts...)
	if err != nil {
		t.Fatalf("gtransport.Dial(%q) error = %v, want nil", addr, err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.Invoke(t.Context(), "/test.Service/Ping", &emptypb.Empty{}, &emptypb.Empty{})

	userMetrics := collectMetrics(t, userReader)
	closeMetrics()
	gcmNames := exportedMetricNames(gcmRec)

	if _, ok := userMetrics["grpc.client.attempt.started"]; !ok {
		t.Errorf("gtransport.Dial(%q) user MeterProvider missing grpc.client.attempt.started; got %v", addr, slices.Sorted(maps.Keys(userMetrics)))
	}
	if !gcmNames["grpc.client.attempt.started"] {
		t.Errorf("gtransport.Dial(%q) GCM exporter missing grpc.client.attempt.started; exported names = %v", addr, gcmNames)
	}
	for _, spec := range wantGRPCXDSClientMetrics {
		if _, ok := userMetrics[spec.metricName]; ok {
			t.Errorf("gtransport.Dial(%q) user MeterProvider unexpectedly emitted %q on non-xDS channel", addr, spec.metricName)
		}
		if gcmNames[spec.metricName] {
			t.Errorf("gtransport.Dial(%q) GCM exporter unexpectedly emitted %q on non-xDS channel", addr, spec.metricName)
		}
	}
}

// TestNewGRPCStorageClient_DisabledMetricsOmitsXDSMetrics verifies that
// WithDisabledClientMetrics suppresses gRPC and xDS metric registration even
// when a caller-supplied MeterProvider is configured.
func TestNewGRPCStorageClient_DisabledMetricsOmitsXDSMetrics(t *testing.T) {
	clearInterconnectMetricsTestEnv(t)
	xdsResolver := newLoopbackXDSResolver(t)
	var mu sync.Mutex
	var registered []string
	view := func(inst metric.Instrument) (metric.Stream, bool) {
		if inst.Scope.Name == "grpc-go" {
			mu.Lock()
			registered = append(registered, inst.Name)
			mu.Unlock()
		}
		return metric.Stream{}, false
	}

	userReader := metric.NewManualReader()
	userMP := metric.NewMeterProvider(
		metric.WithReader(userReader),
		metric.WithView(view),
	)
	t.Cleanup(func() { _ = userMP.Shutdown(context.Background()) })

	c, err := newGRPCStorageClient(t.Context(), withClientOptions(
		WithDisabledClientMetrics(),
		experimental.WithMeterProvider(userMP),
		&withoutResourceDetection{},
		option.WithEndpoint("xds:///test-service"),
		option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())),
		option.WithGRPCDialOption(grpc.WithResolvers(xdsResolver)),
	))
	if err != nil {
		t.Fatalf("newGRPCStorageClient(WithDisabledClientMetrics) error = %v, want nil", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	c.raw.Connection().Connect()

	mu.Lock()
	gotRegistered := slices.Clone(registered)
	mu.Unlock()
	if len(gotRegistered) != 0 {
		t.Errorf("newGRPCStorageClient(WithDisabledClientMetrics) registered grpc-go instruments %v, want none", gotRegistered)
	}

	gotMetrics := collectMetrics(t, userReader)
	for _, spec := range wantGRPCXDSClientMetrics {
		if _, ok := gotMetrics[spec.metricName]; ok {
			t.Errorf("newGRPCStorageClient(WithDisabledClientMetrics) emitted %q, want none", spec.metricName)
		}
	}
}

func liveLoopbackXDSMetricSpecs() []xdsMetricSpec {
	return []xdsMetricSpec{
		wantGRPCXDSClientMetrics[0], // grpc.xds_client.connected
		wantGRPCXDSClientMetrics[1], // grpc.xds_client.server_failure
		wantGRPCXDSClientMetrics[4], // grpc.xds_client.resources
	}
}

// collectLoopbackXDSMetrics creates a metricsContext, dials target through a
// loopback xDS resolver, polls all readers until every reader reports all
// wantSpecs, and flushes the context while the xDS async callbacks are still
// registered. It returns the metrics collected from the first reader.
func collectLoopbackXDSMetrics(t *testing.T, cfg metricsConfig, target string, wantSpecs []xdsMetricSpec, readers ...*metric.ManualReader) map[string]metricdata.Metrics {
	t.Helper()
	if len(readers) == 0 {
		t.Fatal("collectLoopbackXDSMetrics requires at least one reader")
	}
	xdsResolver := newLoopbackXDSResolver(t)
	mc, err := newGRPCMetricContext(t.Context(), cfg)
	if err != nil {
		t.Fatalf("newGRPCMetricContext() error = %v, want nil", err)
	}

	dialOpts := append([]option.ClientOption{
		option.WithEndpoint(target),
		option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())),
		option.WithGRPCDialOption(grpc.WithResolvers(xdsResolver)),
	}, mc.clientOpts...)
	conn, err := gtransport.Dial(t.Context(), dialOpts...)
	if err != nil {
		mc.close()
		t.Fatalf("gtransport.Dial(%q) error = %v, want nil", target, err)
	}
	// Register conn.Close before mc.close so LIFO cleanup flushes the async
	// gauge callbacks before the xDS resolver unregisters them.
	closeMetrics := sync.OnceFunc(mc.close)
	t.Cleanup(func() { _ = conn.Close() })
	t.Cleanup(closeMetrics)
	conn.Connect()

	collected := make([]map[string]metricdata.Metrics, len(readers))
	pollCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for {
		allPresent := true
		for i, r := range readers {
			collected[i] = collectMetrics(t, r)
			for _, spec := range wantSpecs {
				if _, ok := collected[i][spec.metricName]; !ok {
					allPresent = false
				}
			}
		}
		if allPresent {
			break
		}
		select {
		case <-pollCtx.Done():
			gotByReader := make([][]string, len(collected))
			for i, gotMetrics := range collected {
				for name := range gotMetrics {
					if strings.HasPrefix(name, "grpc.xds_client.") {
						gotByReader[i] = append(gotByReader[i], name)
					}
				}
				slices.Sort(gotByReader[i])
			}
			t.Fatalf("collectLoopbackXDSMetrics(%q) timed out waiting for loopback xDS metrics; got per reader %v: %v", target, gotByReader, pollCtx.Err())
		case <-time.After(20 * time.Millisecond):
		}
	}

	// Flush ownedProvider while the xDS async callbacks are still active.
	closeMetrics()
	return collected[0]
}

// newLoopbackXDSResolver creates an isolated xDS resolver pointing at a
// loopback plaintext gRPC server so tests never touch external networks or
// global xDS bootstrap environment variables.
func newLoopbackXDSResolver(t *testing.T) resolver.Builder {
	t.Helper()
	xdsServerAddr := startTestGRPCServer(t)
	bootstrap := []byte(fmt.Sprintf(`{
		"xds_servers": [{
			"server_uri": %q,
			"channel_creds": [{"type": "insecure"}]
		}],
		"node": {"id": "storage-xds-metrics-test"}
	}`, xdsServerAddr))

	b, err := xds.NewXDSResolverWithConfigForTesting(bootstrap)
	if err != nil {
		t.Fatalf("xds.NewXDSResolverWithConfigForTesting() error = %v, want nil", err)
	}
	return b
}

func exportedMetricNames(rec *recordingMetricExporter) map[string]bool {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	return maps.Clone(rec.names)
}

func firstMetricAttrSet(m metricdata.Metrics) (attribute.Set, bool) {
	switch data := m.Data.(type) {
	case metricdata.Gauge[int64]:
		if len(data.DataPoints) == 0 {
			return attribute.Set{}, false
		}
		return data.DataPoints[0].Attributes, true
	case metricdata.Sum[int64]:
		if len(data.DataPoints) == 0 {
			return attribute.Set{}, false
		}
		return data.DataPoints[0].Attributes, true
	default:
		return attribute.Set{}, false
	}
}

func sortedAttrKeys(set attribute.Set) []string {
	var keys []string
	iter := set.Iter()
	for iter.Next() {
		keys = append(keys, string(iter.Attribute().Key))
	}
	slices.Sort(keys)
	return keys
}
