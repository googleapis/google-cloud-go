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
	"context"
	"errors"
	"fmt"
	"log"
	"sync/atomic"
	"time"

	mexporter "github.com/GoogleCloudPlatform/opentelemetry-operations-go/exporter/metric"
	"github.com/google/uuid"
	"go.opentelemetry.io/contrib/detectors/gcp"
	"go.opentelemetry.io/otel/attribute"
	otelmetric "go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/resource"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/experimental/stats"
	"google.golang.org/grpc/stats/opentelemetry"
)

const (
	monitoredResourceName = "storage.googleapis.com/Client"
	metricPrefix          = "storage.googleapis.com/client/"
)

// Added to help with tests
type storageMonitoredResource struct {
	project       string
	api           string
	location      string
	instance      string
	cloudPlatform string
	host          string
	resource      *resource.Resource
}

var storageMonitoredResourceLabels = []string{"project_id", "location", "cloud_platform", "host_id", "instance_id", "api"}

func (smr *storageMonitoredResource) exporter(monitoringOpts ...option.ClientOption) (metric.Exporter, error) {
	exporter, err := mexporter.New(
		mexporter.WithProjectID(smr.project),
		mexporter.WithMetricDescriptorTypeFormatter(func(m metricdata.Metrics) string {
			return formatMetricWithPrefix(m, metricPrefix)
		}),
		mexporter.WithCreateServiceTimeSeries(),
		mexporter.WithMonitoredResourceDescription(monitoredResourceName, storageMonitoredResourceLabels),
		mexporter.WithMonitoringClientOptions(monitoringOpts...),
	)
	if err != nil {
		return nil, fmt.Errorf("storage: creating metrics exporter: %w", err)
	}
	return exporter, nil
}

// grpcGCMExporterFactory creates the built-in gRPC Cloud Monitoring exporter; overridable in tests.
var grpcGCMExporterFactory = func(smr *storageMonitoredResource, monitoringOpts ...option.ClientOption) (metric.Exporter, error) {
	return smr.exporter(monitoringOpts...)
}

func shutdownMeterProvider(ctx context.Context, mp *metric.MeterProvider) {
	if mp == nil {
		return
	}
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_ = mp.Shutdown(shutdownCtx)
}

func logGCMExporterWarning(err error) {
	log.Printf("storage: warning: failed to enable Cloud Monitoring metrics exporter: %v", err)
}

func newGRPCGCMReader(smr *storageMonitoredResource, interval time.Duration, monitoringOpts []option.ClientOption) (metric.Reader, error) {
	gcmExporter, err := grpcGCMExporterFactory(smr, monitoringOpts...)
	if err != nil {
		return nil, err
	}
	return metric.NewPeriodicReader(&exporterLogSuppressor{Exporter: gcmExporter}, metric.WithInterval(gcmExportInterval(interval))), nil
}

func newStorageMonitoredResource(ctx context.Context, project, api string, requireProject bool, opts ...resource.Option) (*storageMonitoredResource, error) {
	detectedAttrs, err := resource.New(ctx, opts...)
	if err != nil && !errors.Is(err, resource.ErrPartialResource) {
		return nil, err
	}
	smr, err := buildStorageMonitoredResource(project, api, requireProject, detectedAttrs)
	if err != nil {
		return nil, err
	}
	merged, err := resource.Merge(detectedAttrs, smr.resource)
	if err != nil {
		return nil, err
	}
	smr.resource = merged
	return smr, nil
}

func buildStorageMonitoredResource(project, api string, requireProject bool, detectedAttrs *resource.Resource) (*storageMonitoredResource, error) {
	smr := &storageMonitoredResource{
		instance: uuid.New().String(),
		api:      api,
		project:  project,
	}
	s := detectedAttrs.Set()
	// Attempt to use resource detector project id if project id wasn't
	// identified using ADC as a last resort. Otherwise metrics cannot be started.
	if p, present := s.Value("cloud.account.id"); present && smr.project == "" {
		smr.project = p.AsString()
	}
	if requireProject && smr.project == "" {
		return nil, errors.New("google cloud project is required to start client-side metrics")
	}
	if v, ok := s.Value("cloud.region"); ok {
		smr.location = v.AsString()
	} else {
		smr.location = "global"
	}
	if v, ok := s.Value("cloud.platform"); ok {
		smr.cloudPlatform = v.AsString()
	} else {
		smr.cloudPlatform = "unknown"
	}
	if v, ok := s.Value("host.id"); ok {
		smr.host = v.AsString()
	} else if v, ok := s.Value("faas.id"); ok {
		smr.host = v.AsString()
	} else {
		smr.host = "unknown"
	}
	smr.resource = resource.NewSchemaless(
		attribute.String("gcp.resource_type", monitoredResourceName),
		attribute.String("project_id", smr.project),
		attribute.String("api", smr.api),
		attribute.String("instance_id", smr.instance),
		attribute.String("location", smr.location),
		attribute.String("cloud_platform", smr.cloudPlatform),
		attribute.String("host_id", smr.host),
	)
	return smr, nil
}

type metricsContext struct {
	// client options passed to gRPC channels
	clientOpts []option.ClientOption
	// instance of metric reader used by gRPC client-side metrics
	provider *metric.MeterProvider
	// clean func to call when closing gRPC client
	close func()
}

type metricsConfig struct {
	project         string
	interval        time.Duration
	customExporter  *metric.Exporter
	meterProvider   *metric.MeterProvider
	manualReader    *metric.ManualReader // used by tests
	disableExporter bool                 // used by tests disables exports
	resourceOpts    []resource.Option    // used by tests
	monitoringOpts  []option.ClientOption
}

func newGRPCMetricContext(ctx context.Context, cfg metricsConfig) (*metricsContext, error) {
	grpcViews := metric.WithView(
		createHistogramView("grpc.client.attempt.duration", latencyHistogramBoundaries()),
		createHistogramView("grpc.client.attempt.rcvd_total_compressed_message_size", sizeHistogramBoundaries()),
		createHistogramView("grpc.client.attempt.sent_total_compressed_message_size", sizeHistogramBoundaries()),
	)
	ropts := cfg.resourceOpts
	if ropts == nil {
		ropts = []resource.Option{resource.WithDetectors(gcp.NewDetector())}
	}

	var provider *metric.MeterProvider
	var ownedProvider *metric.MeterProvider
	var statsProvider otelmetric.MeterProvider

	if cfg.meterProvider != nil {
		provider = cfg.meterProvider
		statsProvider = cfg.meterProvider
		if !cfg.disableExporter {
			smr, err := newStorageMonitoredResource(ctx, cfg.project, "grpc", false, ropts...)
			if err != nil {
				logGCMExporterWarning(err)
			} else if smr.project != "" {
				if gcmReader, err := newGRPCGCMReader(smr, time.Minute, cfg.monitoringOpts); err != nil {
					logGCMExporterWarning(err)
				} else {
					ownedOpts := []metric.Option{
						metric.WithResource(smr.resource),
						metric.WithReader(gcmReader),
						grpcViews,
					}
					if cfg.manualReader != nil {
						ownedOpts = append(ownedOpts, metric.WithReader(cfg.manualReader))
					}
					ownedProvider = metric.NewMeterProvider(ownedOpts...)
					statsProvider = &dualMeterProvider{primary: cfg.meterProvider, secondary: ownedProvider}
				}
			}
		}
	} else {
		hasCustomExporter := cfg.customExporter != nil && *cfg.customExporter != nil
		interval := time.Minute
		if cfg.interval > 0 {
			interval = cfg.interval
		}

		var meterOpts []metric.Option
		smr, err := newStorageMonitoredResource(ctx, cfg.project, "grpc", !hasCustomExporter, ropts...)
		if err != nil {
			if !cfg.disableExporter {
				if !hasCustomExporter {
					return nil, err
				}
				logGCMExporterWarning(err)
			}
		} else {
			meterOpts = append(meterOpts, metric.WithResource(smr.resource))
			if !cfg.disableExporter && smr.project != "" {
				gcmReader, err := newGRPCGCMReader(smr, interval, cfg.monitoringOpts)
				if err != nil {
					if !hasCustomExporter {
						return nil, err
					}
					logGCMExporterWarning(err)
				} else {
					meterOpts = append(meterOpts, metric.WithReader(gcmReader))
				}
			}
		}
		if hasCustomExporter {
			meterOpts = append(meterOpts, metric.WithReader(
				metric.NewPeriodicReader(*cfg.customExporter, metric.WithInterval(interval))))
		}
		meterOpts = append(meterOpts, grpcViews)
		if cfg.manualReader != nil {
			meterOpts = append(meterOpts, metric.WithReader(cfg.manualReader))
		}
		ownedProvider = metric.NewMeterProvider(meterOpts...)
		provider = ownedProvider
		statsProvider = ownedProvider
	}
	mo := opentelemetry.MetricsOptions{
		MeterProvider: statsProvider,
		// Keep in sync with dualMeter in metrics.go, which forwards Int64Counter,
		// Int64UpDownCounter, Float64Histogram, Int64Histogram, and Int64ObservableGauge.
		Metrics: stats.NewMetrics(
			"grpc.client.attempt.started",
			"grpc.client.attempt.duration",
			"grpc.client.attempt.sent_total_compressed_message_size",
			"grpc.client.attempt.rcvd_total_compressed_message_size",
			"grpc.client.call.duration",
			"grpc.lb.wrr.rr_fallback",
			"grpc.lb.wrr.endpoint_weight_not_yet_usable",
			"grpc.lb.wrr.endpoint_weight_stale",
			"grpc.lb.wrr.endpoint_weights",
			"grpc.lb.rls.cache_entries",
			"grpc.lb.rls.cache_size",
			"grpc.lb.rls.default_target_picks",
			"grpc.lb.rls.target_picks",
			"grpc.lb.rls.failed_picks",
			"grpc.xds_client.connected",
			"grpc.xds_client.server_failure",
			"grpc.xds_client.resource_updates_valid",
			"grpc.xds_client.resource_updates_invalid",
			"grpc.xds_client.resources",
		),
		OptionalLabels: []string{"grpc.lb.locality"},
	}
	opts := []option.ClientOption{
		option.WithGRPCDialOption(
			opentelemetry.DialOption(opentelemetry.Options{MetricsOptions: mo})),
		option.WithGRPCDialOption(
			grpc.WithDefaultCallOptions(grpc.StaticMethodCallOption{})),
	}
	return &metricsContext{
		clientOpts: opts,
		provider:   provider,
		close: func() {
			shutdownMeterProvider(ctx, ownedProvider)
		},
	}, nil
}

// exporterLogSuppressor wraps a metric.Exporter so publishing failures emit a
// single warning instead of returning errors or spamming logs on every export.
type exporterLogSuppressor struct {
	metric.Exporter
	emittedFailure atomic.Bool
}

// Export delegates to the underlying exporter and logs a single warning on
// failure so metric publishing errors never surface as application errors or
// spam logs on subsequent periodic flushes.
func (e *exporterLogSuppressor) Export(ctx context.Context, rm *metricdata.ResourceMetrics) error {
	if err := e.Exporter.Export(ctx, rm); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
			return nil
		}
		if e.emittedFailure.CompareAndSwap(false, true) {
			log.Printf("storage: warning: failed to export client metrics (suppressing further export errors): %v", err)
		}
	}
	return nil
}

func latencyHistogramBoundaries() []float64 {
	boundaries := []float64{}
	boundary := 0.0
	increment := 0.002
	// 2ms buckets for first 100ms, so we can have higher resolution for uploads and downloads in the 100 KiB range
	for i := 0; i < 50; i++ {
		boundaries = append(boundaries, boundary)
		// increment by 2ms
		boundary += increment
	}
	// For the remaining buckets do 10 10ms, 10 20ms, and so on, up until 5 minutes
	for i := 0; i < 150 && boundary < 300; i++ {
		boundaries = append(boundaries, boundary)
		if i != 0 && i%10 == 0 {
			increment *= 2
		}
		boundary += increment
	}
	return boundaries
}

func sizeHistogramBoundaries() []float64 {
	kb := 1024.0
	mb := 1024.0 * kb
	gb := 1024.0 * mb
	boundaries := []float64{}
	boundary := 0.0
	increment := 128 * kb
	// 128 KiB increments up to 4MiB, then exponential growth
	for len(boundaries) < 200 && boundary <= 16*gb {
		boundaries = append(boundaries, boundary)
		boundary += increment
		if boundary >= 4*mb {
			increment *= 2
		}
	}
	return boundaries
}

func createHistogramView(name string, boundaries []float64) metric.View {
	return metric.NewView(metric.Instrument{
		Name: name,
		Kind: metric.InstrumentKindHistogram,
	}, metric.Stream{
		Name:        name,
		Aggregation: metric.AggregationExplicitBucketHistogram{Boundaries: boundaries},
	})
}
