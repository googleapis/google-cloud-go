/*
Copyright 2025 Google LLC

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
	"testing"
	"time"

	"cloud.google.com/go/bigtable/internal/metricstest"
	"cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"
	"github.com/google/go-cmp/cmp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/instrumentation"
	"go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/resource"
	"google.golang.org/api/option"
	googlemetricpb "google.golang.org/genproto/googleapis/api/metric"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

func TestMetricFormatter(t *testing.T) {
	want := "bigtable.googleapis.com/internal/client/metric/name"
	s := metricdata.Metrics{Name: "metric.name"}
	got := metricFormatter(s)
	if want != got {
		t.Errorf("got: %v, want %v", got, want)
	}
}

func TestNewExporterLogSuppressor(t *testing.T) {
	ctx := context.Background()
	s := &exporterLogSuppressor{Exporter: &failingExporter{}}
	if err := s.Export(ctx, nil); err == nil {
		t.Errorf("exporterLogSuppressor: did not emit an error when one was expected")
	}
	if err := s.Export(ctx, nil); err != nil {
		t.Errorf("exporterLogSuppressor: emitted an error when it should have suppressed")
	}
}

type failingExporter struct {
	metric.Exporter
}

func (f *failingExporter) Export(ctx context.Context, rm *metricdata.ResourceMetrics) error {
	return fmt.Errorf("PermissionDenied")
}

func TestOtelMetricsContext(t *testing.T) {
	ctx := context.Background()
	mr := metric.NewManualReader()
	attrs := []attribute.KeyValue{
		{Key: "cloud.account.id",
			Value: attribute.StringValue("client-project-id")},
		{Key: "cloud.region",
			Value: attribute.StringValue("us-central1")},
		{Key: "cloud.platform",
			Value: attribute.StringValue("gcp")},
		{Key: "host.id",
			Value: attribute.StringValue("gce-instance-id")},
		{Key: "host.name",
			Value: attribute.StringValue("gce-instance-name")},
	}
	cfg := metricsConfig{
		project:         "project-id",
		instance:        "instance-id",
		appProfile:      "app-profile",
		clientName:      "client-name",
		clientUID:       "client-uid",
		manualReader:    mr,
		disableExporter: true, // disable since this is a unit test
		resourceOpts:    []resource.Option{resource.WithAttributes(attrs...)},
	}
	mc, err := newOtelMetricsContext(ctx, cfg)
	if err != nil {
		t.Errorf("newGRPCMetricContext: %v", err)
	}
	defer mc.close()
	rm := metricdata.ResourceMetrics{}
	if err := mr.Collect(ctx, &rm); err != nil {
		t.Errorf("ManualReader.Collect: %v", err)
	}
	monitoredResourceWant := map[string]string{
		"gcp.resource_type": bigtableClientMonitoredResourceName,
		"app_profile":       "app-profile",
		"client_name":       "client-name",
		"uuid":              "client-uid",
		"client_project":    "client-project-id",
		"cloud_platform":    "gcp",
		"host_id":           "gce-instance-id",
		"host_name":         "gce-instance-name",
		"location":          "us-central1",
		"project_id":        "project-id",
		"instance":          "instance-id",
		"region":            "us-central1",
	}
	for _, attr := range rm.Resource.Attributes() {
		attrKey := string(attr.Key)
		want := monitoredResourceWant[attrKey]
		got := attr.Value.AsString()
		if want != got {
			t.Errorf("attr.key: %v, got: %v want: %v", attrKey, got, want)
		}
	}
}

func TestOtelMetricsSchema(t *testing.T) {
	tests := []struct {
		name         string
		inputAttrs   []attribute.KeyValue
		wantRegion   string
		wantHostName string
	}{
		{
			name: "zone",
			inputAttrs: []attribute.KeyValue{
				{Key: "cloud.availability_zone", Value: attribute.StringValue("us-central1-a")},
				{Key: "cloud.platform", Value: attribute.StringValue("gcp_compute_engine")},
				{Key: "host.name", Value: attribute.StringValue("explicit-host")},
			},
			wantRegion:   "us-central1",
			wantHostName: "explicit-host",
		},
		{
			name: "Pod Name",
			inputAttrs: []attribute.KeyValue{
				{Key: "k8s.pod.name", Value: attribute.StringValue("pod-123")},
				{Key: "cloud.region", Value: attribute.StringValue("us-west1")},
			},
			wantRegion:   "us-west1",
			wantHostName: "pod-123",
		},
		{
			name: "K8s Node Name",
			inputAttrs: []attribute.KeyValue{
				{Key: "k8s.node.name", Value: attribute.StringValue("node-abc")},
				{Key: "cloud.region", Value: attribute.StringValue("us-west1")},
			},
			wantRegion:   "us-west1",
			wantHostName: "node-abc",
		},
		{
			name: "aws zone",
			inputAttrs: []attribute.KeyValue{
				{Key: "k8s.node.name", Value: attribute.StringValue("node-abc")},
				{Key: "cloud.availability_zone", Value: attribute.StringValue("us-west-1a")},
			},
			wantRegion:   "us-west",
			wantHostName: "node-abc",
		},
		{
			name: "Global Default",
			inputAttrs: []attribute.KeyValue{
				{Key: "cloud.platform", Value: attribute.StringValue("unknown")},
			},
			wantRegion:   "global",
			wantHostName: "unknown",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			mr := metric.NewManualReader()

			// Basic required attributes for the test setup
			baseAttrs := []attribute.KeyValue{
				{Key: "cloud.account.id", Value: attribute.StringValue("test-account")},
				{Key: "host.id", Value: attribute.StringValue("test-host-id")},
			}
			allAttrs := append(baseAttrs, tc.inputAttrs...)

			cfg := metricsConfig{
				project:         "test-project",
				instance:        "test-instance",
				appProfile:      "default",
				clientName:      "test-client",
				clientUID:       "test-uid",
				manualReader:    mr,
				disableExporter: true,
				resourceOpts:    []resource.Option{resource.WithAttributes(allAttrs...)},
			}

			mc, err := newOtelMetricsContext(ctx, cfg)
			if err != nil {
				t.Fatalf("newOtelMetricsContext failed: %v", err)
			}
			defer mc.close()

			rm := metricdata.ResourceMetrics{}
			if err := mr.Collect(ctx, &rm); err != nil {
				t.Fatalf("Collect failed: %v", err)
			}

			// Extract attributes into a map for easy lookup
			gotAttrs := make(map[string]string)
			for _, attr := range rm.Resource.Attributes() {
				gotAttrs[string(attr.Key)] = attr.Value.AsString()
			}

			if gotAttrs["region"] != tc.wantRegion {
				t.Errorf("region: got %q, want %q", gotAttrs["region"], tc.wantRegion)
			}
			if gotAttrs["host_name"] != tc.wantHostName {
				t.Errorf("host_name: got %q, want %q", gotAttrs["host_name"], tc.wantHostName)
			}
		})
	}
}

func TestOtelExporterForwardsMonitoringClientOptions(t *testing.T) {
	bmr := &bigtableClientMonitoredResource{project: "test-project"}

	// Conflicting auth options are rejected only if clientOpts are
	// forwarded to monitoring.NewMetricClient.
	if _, err := bmr.exporter(option.WithoutAuthentication(), option.WithAPIKey("k")); err == nil {
		t.Fatal("exporter() succeeded with conflicting auth options, want error")
	}

	// TPC options with WithoutAuthentication should construct the exporter cleanly.
	exp, err := bmr.exporter(
		option.WithUniverseDomain("tpc.example.test"),
		option.WithoutAuthentication(),
	)
	if err != nil {
		t.Fatalf("exporter() with TPC universe domain failed: %v", err)
	}
	_ = exp.Shutdown(context.Background())

	// Blank project IDs must be rejected.
	blank := &bigtableClientMonitoredResource{project: "   "}
	if _, err := blank.exporter(option.WithoutAuthentication()); err == nil {
		t.Fatal("exporter() succeeded with blank project ID, want error")
	}
}

func TestOtelExporterCreateServiceTimeSeries(t *testing.T) {
	ctx := context.Background()
	testServer, err := metricstest.NewServer()
	if err != nil {
		t.Fatalf("metricstest.NewServer: %v", err)
	}
	go testServer.Serve()
	t.Cleanup(testServer.Shutdown)

	bmr, err := newBigtableClientMonitoredResource(
		ctx,
		"test-project",
		"test-profile",
		"test-instance",
		"go-bigtable/1.58.3",
		"go-uuid@host",
		resource.WithAttributes(
			attribute.String("cloud.account.id", "client-proj"),
			attribute.String("cloud.platform", "gcp_compute_engine"),
			attribute.String("cloud.region", "us-central1"),
			attribute.String("host.id", "host-123"),
			attribute.String("host.name", "vm-1"),
		),
	)
	if err != nil {
		t.Fatalf("newBigtableClientMonitoredResource: %v", err)
	}

	exp, err := bmr.exporter(
		option.WithEndpoint(testServer.Endpoint),
		option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())),
	)
	if err != nil {
		t.Fatalf("bmr.exporter: %v", err)
	}
	t.Cleanup(func() { _ = exp.Shutdown(ctx) })

	now := time.Now().Truncate(time.Millisecond)
	start := now.Add(-time.Second)
	traceID := []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	spanID := []byte{1, 2, 3, 4, 5, 6, 7, 8}

	rm := &metricdata.ResourceMetrics{
		Resource: bmr.resource,
		ScopeMetrics: []metricdata.ScopeMetrics{
			{
				Scope: instrumentation.Scope{Name: "grpc-go"},
				Metrics: []metricdata.Metrics{
					{
						Name:        "grpc.client.attempt.duration",
						Description: "Attempt duration",
						Unit:        "s",
						Data: metricdata.Histogram[float64]{
							DataPoints: []metricdata.HistogramDataPoint[float64]{
								{
									Attributes:   attribute.NewSet(attribute.String("grpc.lb.locality", "us-central1-a"), attribute.String("0bad-key", "val\xff")),
									StartTime:    start,
									Time:         now,
									Count:        2,
									Bounds:       []float64{0.1, 1.0},
									BucketCounts: []uint64{1, 1, 0},
									Sum:          0.6,
									Exemplars: []metricdata.Exemplar[float64]{
										{
											Value:   0.5,
											Time:    now,
											TraceID: traceID,
											SpanID:  spanID,
											FilteredAttributes: []attribute.KeyValue{
												attribute.String("grpc.method", "ReadRows"),
											},
										},
										{Value: 0.1, Time: now},
									},
								},
							},
						},
					},
					{
						Name: "grpc.subchannel.open_connections",
						Unit: "{connection}",
						Data: metricdata.Sum[int64]{
							IsMonotonic: false,
							DataPoints: []metricdata.DataPoint[int64]{
								{
									Attributes: attribute.NewSet(attribute.String("grpc.target", "bigtable.googleapis.com")),
									StartTime:  start,
									Time:       now,
									Value:      4,
								},
							},
						},
					},
					{
						Name: "grpc.lb.rls.target_picks",
						Unit: "{pick}",
						Data: metricdata.Sum[int64]{
							IsMonotonic: true,
							DataPoints: []metricdata.DataPoint[int64]{
								{StartTime: start, Time: now, Value: 7},
							},
						},
					},
				},
			},
			{
				Scope: instrumentation.Scope{Name: "bigtable-transport"},
				Metrics: []metricdata.Metrics{
					{
						Name:        "direct_access.compatible",
						Description: "Direct access eligibility",
						Unit:        "1",
						Data: metricdata.Gauge[int64]{
							DataPoints: []metricdata.DataPoint[int64]{
								{
									Attributes: attribute.NewSet(attribute.String("reason", "ok")),
									Time:       now,
									Value:      1,
								},
							},
						},
					},
					{
						Name: "sample.float_gauge",
						Data: metricdata.Gauge[float64]{
							DataPoints: []metricdata.DataPoint[float64]{{Time: now, Value: 2.5}},
						},
					},
					{
						Name: "sample.float_sum",
						Data: metricdata.Sum[float64]{
							IsMonotonic: true,
							DataPoints:  []metricdata.DataPoint[float64]{{StartTime: start, Time: now, Value: 3.5}},
						},
					},
					{
						Name: "sample.int_hist",
						Data: metricdata.Histogram[int64]{
							DataPoints: []metricdata.HistogramDataPoint[int64]{
								{StartTime: start, Time: now, Count: 1, Bounds: []float64{10}, BucketCounts: []uint64{1, 0}, Sum: 5},
							},
						},
					},
				},
			},
		},
	}

	if err := exp.Export(ctx, rm); err != nil {
		t.Fatalf("Export: %v", err)
	}

	reqs := testServer.CreateServiceTimeSeriesRequests()
	if len(reqs) != 1 {
		t.Fatalf("CreateServiceTimeSeriesRequests() len = %d, want 1", len(reqs))
	}
	if got, want := reqs[0].GetName(), "projects/test-project"; got != want {
		t.Errorf("request Name = %q, want %q", got, want)
	}

	wantMRLabels := map[string]string{
		"project_id":     "test-project",
		"instance":       "test-instance",
		"app_profile":    "test-profile",
		"client_project": "client-proj",
		"cloud_platform": "gcp_compute_engine",
		"host_id":        "host-123",
		"host_name":      "vm-1",
		"client_name":    "go-bigtable/1.58.3",
		"uuid":           "go-uuid@host",
		"region":         "us-central1",
	}

	byType := make(map[string]*monitoringpb.TimeSeries, len(reqs[0].TimeSeries))
	for _, ts := range reqs[0].TimeSeries {
		if ts.Resource.GetType() != bigtableClientMonitoredResourceName {
			t.Errorf("Resource.Type = %q, want %q", ts.Resource.GetType(), bigtableClientMonitoredResourceName)
		}
		if diff := cmp.Diff(wantMRLabels, ts.Resource.GetLabels()); diff != "" {
			t.Errorf("Resource.Labels mismatch (-want +got):\n%s", diff)
		}
		byType[ts.Metric.GetType()] = ts
	}

	if len(byType) != 7 {
		t.Fatalf("exported %d time series, want 7", len(byType))
	}

	histTS := byType["bigtable.googleapis.com/internal/client/grpc/client/attempt/duration"]
	if histTS == nil {
		t.Fatal("missing grpc.client.attempt.duration time series")
	}
	if histTS.MetricKind != googlemetricpb.MetricDescriptor_CUMULATIVE || histTS.ValueType != googlemetricpb.MetricDescriptor_DISTRIBUTION {
		t.Errorf("hist kind/type = %v/%v, want CUMULATIVE/DISTRIBUTION", histTS.MetricKind, histTS.ValueType)
	}
	if histTS.Description != "Attempt duration" || histTS.Unit != "s" {
		t.Errorf("hist desc/unit = %q/%q, want Attempt duration/s", histTS.Description, histTS.Unit)
	}
	wantHistLabels := map[string]string{
		"grpc_lb_locality": "us-central1-a",
		"key_0bad_key":     "val\ufffd",
	}
	if diff := cmp.Diff(wantHistLabels, histTS.Metric.GetLabels()); diff != "" {
		t.Errorf("hist metric labels mismatch (-want +got):\n%s", diff)
	}
	dist := histTS.Points[0].Value.GetDistributionValue()
	if len(dist.Exemplars) != 2 || dist.Exemplars[0].Value != 0.1 || dist.Exemplars[1].Value != 0.5 {
		t.Fatalf("unexpected exemplars: %+v", dist.Exemplars)
	}
	if len(dist.Exemplars[1].Attachments) != 2 {
		t.Errorf("exemplar attachments len = %d, want 2 (SpanContext + DroppedLabels)", len(dist.Exemplars[1].Attachments))
	}

	openConnTS := byType["bigtable.googleapis.com/internal/client/grpc/subchannel/open_connections"]
	if openConnTS == nil || openConnTS.MetricKind != googlemetricpb.MetricDescriptor_GAUGE || openConnTS.Points[0].Value.GetInt64Value() != 4 {
		t.Errorf("open_connections TS = %+v, want GAUGE int64=4", openConnTS)
	}
	if openConnTS.Metric.Labels["grpc_target"] != "bigtable.googleapis.com" {
		t.Errorf("open_connections labels = %v, want normalized grpc_target", openConnTS.Metric.Labels)
	}

	picksTS := byType["bigtable.googleapis.com/internal/client/grpc/lb/rls/target_picks"]
	if picksTS == nil || picksTS.MetricKind != googlemetricpb.MetricDescriptor_CUMULATIVE || picksTS.Points[0].Value.GetInt64Value() != 7 {
		t.Errorf("target_picks TS = %+v, want CUMULATIVE int64=7", picksTS)
	}

	daTS := byType["bigtable.googleapis.com/internal/client/direct_access/compatible"]
	if daTS == nil || daTS.MetricKind != googlemetricpb.MetricDescriptor_GAUGE || daTS.Points[0].Value.GetInt64Value() != 1 {
		t.Errorf("direct_access.compatible TS = %+v, want GAUGE int64=1", daTS)
	}
	if daTS.Description != "Direct access eligibility" {
		t.Errorf("direct_access.compatible Description = %q, want Direct access eligibility", daTS.Description)
	}
}

func TestNormalizeLabelKey(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{in: "", want: ""},
		{in: "grpc.lb.locality", want: "grpc_lb_locality"},
		{in: "0bad-key", want: "key_0bad_key"},
		{in: "9", want: "key_9"},
		{in: "α.metric", want: "α_metric"},
	}
	for _, tc := range tests {
		if got := normalizeLabelKey(tc.in); got != tc.want {
			t.Errorf("normalizeLabelKey(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestNewFactory_DisablesMetricsOnEndpointWithoutUniverseDomain(t *testing.T) {
	t.Setenv("GOOGLE_CLOUD_UNIVERSE_DOMAIN", "")

	f, err := NewFactory(context.Background(), "proj", "inst", "prof", "", nil,
		option.WithEndpoint("bigtable.tpc.example.test:443"),
		option.WithoutAuthentication(),
	)
	if err != nil {
		t.Fatalf("NewFactory: %v", err)
	}
	if f.Enabled {
		f.Shutdown()
		t.Error("NewFactory enabled metrics with WithEndpoint and no universe domain; want disabled")
	}
}

func TestHasCustomTargetWithoutUniverseDomain(t *testing.T) {
	endpoint := option.WithEndpoint("bigtable.tpc.example.test:443")
	universe := option.WithUniverseDomain("tpc.example.test")
	tests := []struct {
		name   string
		envVar string
		opts   []option.ClientOption
		want   bool
	}{
		{name: "no custom target"},
		{name: "endpoint only", opts: []option.ClientOption{endpoint}, want: true},
		{name: "grpc conn only", opts: []option.ClientOption{option.WithGRPCConn(nil)}, want: true},
		{name: "endpoint with empty universe domain", opts: []option.ClientOption{endpoint, option.WithUniverseDomain("")}, want: true},
		{name: "endpoint with universe domain cleared by empty", opts: []option.ClientOption{endpoint, universe, option.WithUniverseDomain("")}, want: true},
		{name: "endpoint with universe domain", opts: []option.ClientOption{endpoint, universe}},
		{name: "grpc conn with universe domain", opts: []option.ClientOption{option.WithGRPCConn(nil), universe}},
		{name: "endpoint with universe domain env var", envVar: "tpc.example.test", opts: []option.ClientOption{endpoint}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GOOGLE_CLOUD_UNIVERSE_DOMAIN", tc.envVar)
			if got := hasCustomTargetWithoutUniverseDomain(tc.opts); got != tc.want {
				t.Errorf("hasCustomTargetWithoutUniverseDomain() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestWithoutCredentialOptions(t *testing.T) {
	universe := option.WithUniverseDomain("tpc.example.test")
	got := WithoutCredentialOptions(universe, option.WithCredentials(nil), option.WithAPIKey("k"))
	if len(got) != 1 || got[0] != universe {
		t.Errorf("WithoutCredentialOptions() = %v, want only the universe domain option", got)
	}
}

func TestResolvedUniverseDomain(t *testing.T) {
	tests := []struct {
		name   string
		envVar string
		opts   []option.ClientOption
		want   string
	}{
		{name: "default", want: DefaultUniverseDomain},
		{name: "env var", envVar: "tpc.example.test", want: "tpc.example.test"},
		{name: "option overrides env var", envVar: "tpc.example.test", opts: []option.ClientOption{option.WithUniverseDomain("googleapis.com")}, want: "googleapis.com"},
		{name: "last option wins", opts: []option.ClientOption{option.WithUniverseDomain("first.test"), option.WithUniverseDomain("second.test")}, want: "second.test"},
		{name: "empty option falls back to env var", envVar: "env.test", opts: []option.ClientOption{option.WithUniverseDomain("first.test"), option.WithUniverseDomain("")}, want: "env.test"},
		{name: "empty option falls back to default", opts: []option.ClientOption{option.WithUniverseDomain("first.test"), option.WithUniverseDomain("")}, want: DefaultUniverseDomain},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GOOGLE_CLOUD_UNIVERSE_DOMAIN", tc.envVar)
			if got := ResolvedUniverseDomain(tc.opts...); got != tc.want {
				t.Errorf("ResolvedUniverseDomain() = %q, want %q", got, tc.want)
			}
		})
	}
}
