/*
Copyright 2024 Google LLC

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

// This is a modified version of https://github.com/GoogleCloudPlatform/opentelemetry-operations-go/blob/exporter/metric/v0.46.0/exporter/metric/metric.go

package internal

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"go.opentelemetry.io/otel/attribute"
	otelmetric "go.opentelemetry.io/otel/sdk/metric"
	otelmetricdata "go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/resource"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/api/option"
	"google.golang.org/genproto/googleapis/api/distribution"
	googlemetricpb "google.golang.org/genproto/googleapis/api/metric"
	monitoredrespb "google.golang.org/genproto/googleapis/api/monitoredres"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	monitoring "cloud.google.com/go/monitoring/apiv3/v2"
	"cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"
)

const (
	bigtableResourceType                = "bigtable_client_raw"
	platformMappingMonitoredResourceKey = "gcp.resource_type"

	// The number of timeserieses to send to GCM in a single request. This
	// is a hard limit in the GCM API, so we never want to exceed 200.
	sendBatchSize = 200
)

var (
	monitoredResLabelsSet = map[string]bool{
		MetricLabelKeyProject:  true,
		MetricLabelKeyInstance: true,
		MetricLabelKeyCluster:  true,
		MetricLabelKeyTable:    true,
		MetricLabelKeyZone:     true,
	}

	errShutdown       = fmt.Errorf("exporter is shutdown")
	errBlankProjectID = errors.New("google cloud monitoring project ID is empty")

	nilTraceID trace.TraceID
	nilSpanID  trace.SpanID
)

type errUnexpectedAggregationKind struct {
	kind string
}

func (e errUnexpectedAggregationKind) Error() string {
	return fmt.Sprintf("the metric kind is unexpected: %v", e.kind)
}

// monitoringExporter is the implementation of OpenTelemetry metric exporter for
// Google Cloud Monitoring.
// Default exporter for built-in and internal client metrics.
type monitoringExporter struct {
	shutdown     chan struct{}
	client       *monitoring.MetricClient
	shutdownOnce sync.Once
	projectID    string

	// Optional configuration for OTel resource-mapped service metrics (e.g.
	// bigtable_client in otel.go). When zero-valued, the exporter operates in
	// built-in bigtable_client_raw mode.
	metricTypeFormatter     func(otelmetricdata.Metrics) string
	monitoredResourceType   string
	monitoredResourceLabels map[string]struct{}
	allScopes               bool
	includeDescription      bool
	includeExemplars        bool
}

func newMonitoringExporter(ctx context.Context, project string, opts ...option.ClientOption) (*monitoringExporter, error) {
	client, err := monitoring.NewMetricClient(ctx, opts...)
	if err != nil {
		return nil, err
	}
	return &monitoringExporter{
		client:    client,
		shutdown:  make(chan struct{}),
		projectID: project,
	}, nil
}

// newResourceMonitoringExporter returns a Cloud Monitoring exporter that
// publishes service time series mapped from the OTel Resource using the
// provided monitored resource type, allowed resource labels, and metric type
// formatter.
func newResourceMonitoringExporter(
	ctx context.Context,
	project string,
	formatter func(otelmetricdata.Metrics) string,
	mrType string,
	mrLabels []string,
	opts ...option.ClientOption,
) (*monitoringExporter, error) {
	if strings.TrimSpace(project) == "" {
		return nil, errBlankProjectID
	}
	if ctx == nil {
		ctx = context.Background()
	}
	client, err := monitoring.NewMetricClient(ctx, opts...)
	if err != nil {
		return nil, err
	}
	labelSet := make(map[string]struct{}, len(mrLabels))
	for _, l := range mrLabels {
		labelSet[l] = struct{}{}
	}
	return &monitoringExporter{
		client:                  client,
		shutdown:                make(chan struct{}),
		projectID:               project,
		metricTypeFormatter:     formatter,
		monitoredResourceType:   mrType,
		monitoredResourceLabels: labelSet,
		allScopes:               true,
		includeDescription:      true,
		includeExemplars:        true,
	}, nil
}

func wrapMetricsError(err error) error {
	if err == nil {
		return err
	}
	return fmt.Errorf("%v%w", MetricsErrorPrefix, err)
}

// ForceFlush does nothing, the exporter holds no state.
func (me *monitoringExporter) ForceFlush(ctx context.Context) error {
	return wrapMetricsError(ctx.Err())
}

// Shutdown shuts down the client connections.
func (me *monitoringExporter) Shutdown(ctx context.Context) error {
	err := errShutdown
	me.shutdownOnce.Do(func() {
		close(me.shutdown)
		err = errors.Join(ctx.Err(), me.client.Close())
	})
	return wrapMetricsError(err)
}

// Export exports OpenTelemetry Metrics to Google Cloud Monitoring.
func (me *monitoringExporter) Export(ctx context.Context, rm *otelmetricdata.ResourceMetrics) error {
	select {
	case <-me.shutdown:
		return wrapMetricsError(errShutdown)
	default:
	}

	return wrapMetricsError(me.exportTimeSeries(ctx, rm))
}

// Temporality returns the Temporality to use for an instrument kind.
func (me *monitoringExporter) Temporality(ik otelmetric.InstrumentKind) otelmetricdata.Temporality {
	return otelmetricdata.CumulativeTemporality
}

// Aggregation returns the Aggregation to use for an instrument kind.
func (me *monitoringExporter) Aggregation(ik otelmetric.InstrumentKind) otelmetric.Aggregation {
	return otelmetric.DefaultAggregationSelector(ik)
}

// exportTimeSeries create TimeSeries from the records in cps.
// res should be the common resource among all TimeSeries, such as instance id, application name and so on.
func (me *monitoringExporter) exportTimeSeries(ctx context.Context, rm *otelmetricdata.ResourceMetrics) error {
	tss, err := me.recordsToTimeSeriesPbs(rm)
	if len(tss) == 0 {
		return err
	}

	name := fmt.Sprintf("projects/%s", me.projectID)

	var wg sync.WaitGroup
	errs := make(chan error, len(tss)/sendBatchSize+1)
	if err != nil {
		errs <- err
	}

	for i := 0; i < len(tss); i += sendBatchSize {
		j := i + sendBatchSize
		if j > len(tss) {
			j = len(tss)
		}

		wg.Add(1)
		go func(i, j int) {
			defer wg.Done()
			req := &monitoringpb.CreateTimeSeriesRequest{
				Name:       name,
				TimeSeries: tss[i:j],
			}
			if err := me.client.CreateServiceTimeSeries(ctx, req); err != nil {
				errs <- err
			}
		}(i, j)
	}

	wg.Wait()
	close(errs)

	var allErrors []error
	for err := range errs {
		allErrors = append(allErrors, err)
	}

	return errors.Join(allErrors...)
}

// recordToMetricAndMonitoredResourcePbs converts data from records to Metric and Monitored resource proto type for Cloud Monitoring.
func (me *monitoringExporter) recordToMetricAndMonitoredResourcePbs(metrics otelmetricdata.Metrics, attributes attribute.Set) (*googlemetricpb.Metric, *monitoredrespb.MonitoredResource) {
	mr := &monitoredrespb.MonitoredResource{
		Type:   bigtableResourceType,
		Labels: map[string]string{},
	}
	labels := make(map[string]string)
	addAttributes := func(attr *attribute.Set) {
		iter := attr.Iter()
		for iter.Next() {
			kv := iter.Attribute()
			labelKey := string(kv.Key)

			if _, isResLabel := monitoredResLabelsSet[labelKey]; isResLabel {
				// Add labels to monitored resource
				mr.Labels[labelKey] = kv.Value.Emit()
			} else {
				// Add labels to metric
				labels[labelKey] = kv.Value.Emit()

			}
		}
	}
	addAttributes(&attributes)
	return &googlemetricpb.Metric{
		Type:   fmt.Sprintf("%v%s", BuiltInMetricsMeterName, metrics.Name),
		Labels: labels,
	}, mr
}

func (me *monitoringExporter) resourceToMonitoredResourcePb(res *resource.Resource) *monitoredrespb.MonitoredResource {
	mr := &monitoredrespb.MonitoredResource{
		Type:   me.monitoredResourceType,
		Labels: make(map[string]string, len(me.monitoredResourceLabels)),
	}
	if res == nil {
		return mr
	}
	resSet := res.Set()
	if mrType, ok := resSet.Value(platformMappingMonitoredResourceKey); ok && mrType.AsString() != me.monitoredResourceType {
		return mr
	}
	for expectedLabel := range me.monitoredResourceLabels {
		if value, found := resSet.Value(attribute.Key(expectedLabel)); found {
			mr.Labels[expectedLabel] = sanitizeUTF8(value.AsString())
		}
	}
	return mr
}

func (me *monitoringExporter) metricType(metrics otelmetricdata.Metrics) string {
	if me.metricTypeFormatter != nil {
		return me.metricTypeFormatter(metrics)
	}
	return fmt.Sprintf("%v%s", BuiltInMetricsMeterName, metrics.Name)
}

func (me *monitoringExporter) recordToMetricPb(metrics otelmetricdata.Metrics, attributes attribute.Set) *googlemetricpb.Metric {
	labels := make(map[string]string, attributes.Len())
	iter := attributes.Iter()
	for iter.Next() {
		kv := iter.Attribute()
		labels[normalizeLabelKey(string(kv.Key))] = sanitizeUTF8(kv.Value.String())
	}
	return &googlemetricpb.Metric{
		Type:   me.metricType(metrics),
		Labels: labels,
	}
}

func (me *monitoringExporter) pointMetricAndResource(metrics otelmetricdata.Metrics, attributes attribute.Set, resMR *monitoredrespb.MonitoredResource) (*googlemetricpb.Metric, *monitoredrespb.MonitoredResource) {
	if resMR != nil {
		return me.recordToMetricPb(metrics, attributes), resMR
	}
	return me.recordToMetricAndMonitoredResourcePbs(metrics, attributes)
}

func (me *monitoringExporter) recordsToTimeSeriesPbs(rm *otelmetricdata.ResourceMetrics) ([]*monitoringpb.TimeSeries, error) {
	if rm == nil {
		return nil, nil
	}
	var resMR *monitoredrespb.MonitoredResource
	if me.monitoredResourceType != "" {
		resMR = me.resourceToMonitoredResourcePb(rm.Resource)
	}
	var (
		tss  []*monitoringpb.TimeSeries
		errs []error
	)
	for _, scope := range rm.ScopeMetrics {
		if !me.allScopes && scope.Scope.Name != BuiltInMetricsMeterName {
			// Filter out metric data for instruments that are not part of the bigtable builtin metrics
			continue
		}
		for _, metrics := range scope.Metrics {
			ts, err := me.recordToTimeSeriesPb(metrics, resMR)
			errs = append(errs, err)
			tss = append(tss, ts...)
		}
	}

	return tss, errors.Join(errs...)
}

// recordToTimeSeriesPb converts record to TimeSeries proto type with common resource.
// ref. https://cloud.google.com/monitoring/api/ref_v3/rest/v3/TimeSeries
func (me *monitoringExporter) recordToTimeSeriesPb(m otelmetricdata.Metrics, resMR *monitoredrespb.MonitoredResource) ([]*monitoringpb.TimeSeries, error) {
	var tss []*monitoringpb.TimeSeries
	var errs []error
	if m.Data == nil {
		return nil, nil
	}
	switch a := m.Data.(type) {
	case otelmetricdata.Gauge[int64]:
		for _, point := range a.DataPoints {
			metric, mr := me.pointMetricAndResource(m, point.Attributes, resMR)
			ts, err := me.sumToTimeSeries(point, m, mr, googlemetricpb.MetricDescriptor_GAUGE)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			ts.Metric = metric
			tss = append(tss, ts)
		}
	case otelmetricdata.Gauge[float64]:
		for _, point := range a.DataPoints {
			metric, mr := me.pointMetricAndResource(m, point.Attributes, resMR)
			ts, err := me.sumToTimeSeries(point, m, mr, googlemetricpb.MetricDescriptor_GAUGE)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			ts.Metric = metric
			tss = append(tss, ts)
		}
	case otelmetricdata.Histogram[int64]:
		for _, point := range a.DataPoints {
			metric, mr := me.pointMetricAndResource(m, point.Attributes, resMR)
			ts, err := me.histogramToTimeSeries(point, m, mr)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			ts.Metric = metric
			tss = append(tss, ts)
		}
	case otelmetricdata.Histogram[float64]:
		for _, point := range a.DataPoints {
			metric, mr := me.pointMetricAndResource(m, point.Attributes, resMR)
			ts, err := me.histogramToTimeSeries(point, m, mr)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			ts.Metric = metric
			tss = append(tss, ts)
		}
	case otelmetricdata.Sum[int64]:
		kind := googlemetricpb.MetricDescriptor_CUMULATIVE
		if !a.IsMonotonic {
			kind = googlemetricpb.MetricDescriptor_GAUGE
		}
		for _, point := range a.DataPoints {
			metric, mr := me.pointMetricAndResource(m, point.Attributes, resMR)
			ts, err := me.sumToTimeSeries(point, m, mr, kind)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			ts.Metric = metric
			tss = append(tss, ts)
		}
	case otelmetricdata.Sum[float64]:
		kind := googlemetricpb.MetricDescriptor_CUMULATIVE
		if !a.IsMonotonic {
			kind = googlemetricpb.MetricDescriptor_GAUGE
		}
		for _, point := range a.DataPoints {
			metric, mr := me.pointMetricAndResource(m, point.Attributes, resMR)
			ts, err := me.sumToTimeSeries(point, m, mr, kind)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			ts.Metric = metric
			tss = append(tss, ts)
		}
	default:
		errs = append(errs, errUnexpectedAggregationKind{kind: reflect.TypeOf(m.Data).String()})
	}
	return tss, errors.Join(errs...)
}

func (me *monitoringExporter) sumToTimeSeries(point any, metrics otelmetricdata.Metrics, mr *monitoredrespb.MonitoredResource, kind googlemetricpb.MetricDescriptor_MetricKind) (*monitoringpb.TimeSeries, error) {
	var ts *monitoringpb.TimeSeries
	var err error
	switch p := point.(type) {
	case otelmetricdata.DataPoint[int64]:
		ts, err = sumToTimeSeries[int64](p, metrics, mr, kind)
	case otelmetricdata.DataPoint[float64]:
		ts, err = sumToTimeSeries[float64](p, metrics, mr, kind)
	default:
		return nil, errUnexpectedAggregationKind{kind: reflect.TypeOf(point).String()}
	}
	if err != nil {
		return nil, err
	}
	if me.includeDescription {
		ts.Description = metrics.Description
	}
	return ts, nil
}

func (me *monitoringExporter) histogramToTimeSeries(point any, metrics otelmetricdata.Metrics, mr *monitoredrespb.MonitoredResource) (*monitoringpb.TimeSeries, error) {
	var ts *monitoringpb.TimeSeries
	var err error
	projectID := ""
	if me.includeExemplars {
		projectID = me.projectID
	}
	switch p := point.(type) {
	case otelmetricdata.HistogramDataPoint[int64]:
		ts, err = histogramToTimeSeries[int64](p, metrics, mr, projectID)
	case otelmetricdata.HistogramDataPoint[float64]:
		ts, err = histogramToTimeSeries[float64](p, metrics, mr, projectID)
	default:
		return nil, errUnexpectedAggregationKind{kind: reflect.TypeOf(point).String()}
	}
	if err != nil {
		return nil, err
	}
	if me.includeDescription {
		ts.Description = metrics.Description
	}
	return ts, nil
}

func sumToTimeSeries[N int64 | float64](point otelmetricdata.DataPoint[N], metrics otelmetricdata.Metrics, mr *monitoredrespb.MonitoredResource, kind googlemetricpb.MetricDescriptor_MetricKind) (*monitoringpb.TimeSeries, error) {
	interval, err := toTimeIntervalPb(point.StartTime, point.Time, kind)
	if err != nil {
		return nil, err
	}
	value, valueType := numberDataPointToValue[N](point)
	return &monitoringpb.TimeSeries{
		Resource:   mr,
		Unit:       string(metrics.Unit),
		MetricKind: kind,
		ValueType:  valueType,
		Points: []*monitoringpb.Point{{
			Interval: interval,
			Value:    value,
		}},
	}, nil
}

func histogramToTimeSeries[N int64 | float64](point otelmetricdata.HistogramDataPoint[N], metrics otelmetricdata.Metrics, mr *monitoredrespb.MonitoredResource, exemplarProjectID string) (*monitoringpb.TimeSeries, error) {
	interval, err := toTimeIntervalPb(point.StartTime, point.Time, googlemetricpb.MetricDescriptor_CUMULATIVE)
	if err != nil {
		return nil, err
	}
	distributionValue := histToDistribution(point, exemplarProjectID)
	return &monitoringpb.TimeSeries{
		Resource:   mr,
		Unit:       string(metrics.Unit),
		MetricKind: googlemetricpb.MetricDescriptor_CUMULATIVE,
		ValueType:  googlemetricpb.MetricDescriptor_DISTRIBUTION,
		Points: []*monitoringpb.Point{{
			Interval: interval,
			Value: &monitoringpb.TypedValue{
				Value: &monitoringpb.TypedValue_DistributionValue{
					DistributionValue: distributionValue,
				},
			},
		}},
	}, nil
}

func toTimeIntervalPb(start, end time.Time, kind googlemetricpb.MetricDescriptor_MetricKind) (*monitoringpb.TimeInterval, error) {
	if kind == googlemetricpb.MetricDescriptor_GAUGE {
		// Same as https://github.com/googleapis/java-bigtable/pull/2719
		start = end
	} else { // CUMULATIVE or other types
		// The end time of a new interval must be at least a millisecond after the end time of the
		// previous interval for CUMULATIVE types.
		// https://cloud.google.com/monitoring/api/ref_v3/rpc/google.monitoring.v3#timeinterval

		if end.Sub(start) < time.Millisecond {
			end = start.Add(time.Millisecond)
		}
	}

	startpb := timestamppb.New(start)
	endpb := timestamppb.New(end)
	err := errors.Join(
		startpb.CheckValid(),
		endpb.CheckValid(),
	)
	if err != nil {
		return nil, err
	}

	return &monitoringpb.TimeInterval{
		StartTime: startpb,
		EndTime:   endpb,
	}, nil
}

func histToDistribution[N int64 | float64](hist otelmetricdata.HistogramDataPoint[N], exemplarProjectID string) *distribution.Distribution {
	counts := make([]int64, len(hist.BucketCounts))
	for i, v := range hist.BucketCounts {
		counts[i] = int64(v)
	}
	var mean float64
	if !math.IsNaN(float64(hist.Sum)) && hist.Count > 0 { // Avoid divide-by-zero
		mean = float64(hist.Sum) / float64(hist.Count)
	}
	dist := &distribution.Distribution{
		Count:        int64(hist.Count),
		Mean:         mean,
		BucketCounts: counts,
		BucketOptions: &distribution.Distribution_BucketOptions{
			Options: &distribution.Distribution_BucketOptions_ExplicitBuckets{
				ExplicitBuckets: &distribution.Distribution_BucketOptions_Explicit{
					Bounds: hist.Bounds,
				},
			},
		},
	}
	if exemplarProjectID != "" {
		dist.Exemplars = toDistributionExemplars(hist.Exemplars, exemplarProjectID)
	}
	return dist
}

func toDistributionExemplars[N int64 | float64](in []otelmetricdata.Exemplar[N], projectID string) []*distribution.Distribution_Exemplar {
	if len(in) == 0 {
		return nil
	}
	out := make([]*distribution.Distribution_Exemplar, 0, len(in))
	for _, e := range in {
		var attachments []*anypb.Any
		if len(e.TraceID) == len(nilTraceID) && len(e.SpanID) == len(nilSpanID) &&
			!bytes.Equal(e.TraceID[:], nilTraceID[:]) && !bytes.Equal(e.SpanID[:], nilSpanID[:]) {
			sctx, err := anypb.New(&monitoringpb.SpanContext{
				SpanName: fmt.Sprintf("projects/%s/traces/%s/spans/%s", projectID, hex.EncodeToString(e.TraceID[:]), hex.EncodeToString(e.SpanID[:])),
			})
			if err == nil {
				attachments = append(attachments, sctx)
			}
		}
		if len(e.FilteredAttributes) > 0 {
			labels := make(map[string]string, len(e.FilteredAttributes))
			for _, attr := range e.FilteredAttributes {
				labels[normalizeLabelKey(string(attr.Key))] = sanitizeUTF8(attr.Value.String())
			}
			if dropped, err := anypb.New(&monitoringpb.DroppedLabels{Label: labels}); err == nil {
				attachments = append(attachments, dropped)
			}
		}
		out = append(out, &distribution.Distribution_Exemplar{
			Value:       float64(e.Value),
			Timestamp:   timestamppb.New(e.Time),
			Attachments: attachments,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Value < out[j].Value
	})
	return out
}

func normalizeLabelKey(s string) string {
	if s == "" {
		return s
	}
	s = strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return r
		}
		return '_'
	}, s)
	if unicode.IsDigit(rune(s[0])) {
		return "key_" + s
	}
	return s
}

func sanitizeUTF8(s string) string {
	return strings.ToValidUTF8(s, "\ufffd")
}

func numberDataPointToValue[N int64 | float64](
	point otelmetricdata.DataPoint[N],
) (*monitoringpb.TypedValue, googlemetricpb.MetricDescriptor_ValueType) {
	switch v := any(point.Value).(type) {
	case int64:
		return &monitoringpb.TypedValue{Value: &monitoringpb.TypedValue_Int64Value{
				Int64Value: v,
			}},
			googlemetricpb.MetricDescriptor_INT64
	case float64:
		return &monitoringpb.TypedValue{Value: &monitoringpb.TypedValue_DoubleValue{
				DoubleValue: v,
			}},
			googlemetricpb.MetricDescriptor_DOUBLE
	}
	// It is impossible to reach this statement
	return nil, googlemetricpb.MetricDescriptor_INT64
}
