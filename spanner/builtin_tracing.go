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
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"cloud.google.com/go/spanner/internal"
	"cloud.google.com/go/spanner/internal/transport"
	"github.com/googleapis/gax-go/v2"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/api/option"
	"google.golang.org/api/option/internaloption"
	gtransport "google.golang.org/api/transport/grpc"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

const (
	builtInTracingEnvVar              = "SPANNER_ENABLE_BUILTIN_TRACING"
	builtInTracingSamplingRateEnvVar  = "SPANNER_BUILTIN_TRACING_SAMPLING_RATE"
	defaultBuiltInTracingSamplingRate = 0.01
	builtInTracingEndpoint            = "telemetry.googleapis.com:443"
	builtInTracingExportTimeout       = 10 * time.Second
	builtInTracingShutdownTimeout     = 10 * time.Second
	builtInTracingFailedClientTimeout = time.Second
	builtInTracingBatchTimeout        = 5 * time.Second
	builtInTracingMaxExportBatchSize  = 512
	builtInTracingMaxQueueSize        = 2048
	traceServiceExportMethod          = "/opentelemetry.proto.collector.trace.v1.TraceService/Export"
)

var builtInTracingLoggedMessages sync.Map

// builtInTracingExporterFactory creates the exporter of built-in tracing and a
// function that closes its connection.
type builtInTracingExporterFactory func(ctx context.Context, opts ...option.ClientOption) (sdktrace.SpanExporter, func() error, error)

// builtInTracingTestOption is a client option that tests use to replace the
// exporter of built-in tracing and to accept the endpoint of a mock server.
type builtInTracingTestOption struct {
	internaloption.EmbeddableAdapter
	newExporter     builtInTracingExporterFactory
	allowedEndpoint string
}

// builtInTracing is the tracing setup of one client.
type builtInTracing struct {
	// provider is nil when the application has its own tracing.
	provider     *sdktrace.TracerProvider
	tracer       trace.Tracer
	closeConn    func() error
	clientOpts   []option.ClientOption
	rate         float64
	shutdownOnce sync.Once
}

// newBuiltInTracing returns the built-in tracing setup of a client, or nil if
// built-in tracing is not enabled or is not used.
func newBuiltInTracing(ctx context.Context, config ClientConfig, multiEndpoint bool, database string, opts []option.ClientOption) (*builtInTracing, error) {
	enabled, rate, err := builtInTracingSettings(config)
	if err != nil || !enabled {
		return nil, err
	}
	opts, testOpt := builtInTracingClientOptionsWithoutTestOption(opts)
	res, err := internaloption.NewUnsafeResolver(opts...)
	if err != nil {
		return nil, err
	}
	reason, err := builtInTracingNotUsedReason(config, multiEndpoint, opts, res, testOpt.allowedEndpoint)
	if err != nil {
		return nil, err
	}
	if reason == "" {
		reason = builtInTracingCredentialsNotUsedReason(ctx, opts, res)
	}
	if reason != "" {
		logBuiltInTracingOnce(config.Logger, reason, "Built-in tracing is enabled, but it is not used with %s.", reason)
		return nil, nil
	}
	bt := &builtInTracing{
		rate:       rate,
		clientOpts: builtInTracingClientOptions(rate, isEndToEndTracingEnabled(config)),
	}
	if hasApplicationTracing() {
		logBuiltInTracingOnce(config.Logger, "application tracing",
			"Built-in tracing is enabled, and the application has already registered a global OpenTelemetry tracer provider. Spanner sends its client spans to that tracer provider instead of creating its own Cloud Trace exporter. Spanner still adds trace headers to its requests and requests matching server-side spans in Cloud Trace, up to the built-in tracing sampling rate. This is not an error.")
		return bt, nil
	}
	newExporter := testOpt.newExporter
	if newExporter == nil {
		newExporter = createDefaultBuiltInTracingExporter
	}
	exporter, closeConn, err := newExporter(ctx, opts...)
	if err != nil {
		logBuiltInTracingOnce(config.Logger, "exporter failure",
			"Unable to create the exporter for built-in tracing, built-in tracing is not used: %v", err)
		return nil, nil
	}
	projectID, _, _, _ := parseDatabaseName(database)
	bt.provider = newBuiltInTracingProvider(exporter, config.Logger, rate, projectID)
	bt.tracer = bt.provider.Tracer(defaultTracerName, trace.WithInstrumentationVersion(internal.Version))
	bt.closeConn = closeConn
	return bt, nil
}

// builtInTracingClientOptionsWithoutTestOption returns the non-nil options
// without the test option, and the test option.
func builtInTracingClientOptionsWithoutTestOption(opts []option.ClientOption) ([]option.ClientOption, builtInTracingTestOption) {
	var testOpt builtInTracingTestOption
	filtered := make([]option.ClientOption, 0, len(opts))
	for _, opt := range opts {
		switch o := opt.(type) {
		case nil:
		case *builtInTracingTestOption:
			testOpt = *o
		default:
			filtered = append(filtered, opt)
		}
	}
	return filtered, testOpt
}

func newBuiltInTracingProvider(exporter sdktrace.SpanExporter, logger *log.Logger, rate float64, projectID string) *sdktrace.TracerProvider {
	return sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(&builtInTracingExporter{SpanExporter: exporter, logger: logger}, builtInTracingBatchOptions()...),
		sdktrace.WithSampler(builtInTracingSampler(rate)),
		sdktrace.WithResource(builtInTracingResource(projectID)),
	)
}

// builtInTracingSettings returns whether built-in tracing is enabled and its
// sampling rate.
func builtInTracingSettings(config ClientConfig) (bool, float64, error) {
	rate := config.BuiltInTracingSamplingRate
	if math.IsNaN(rate) || rate < 0 || rate > 1 {
		return false, 0, spannerErrorf(codes.InvalidArgument, "BuiltInTracingSamplingRate must be between 0.0 and 1.0, got %v", rate)
	}
	if !config.EnableBuiltInTracing && !strings.EqualFold(os.Getenv(builtInTracingEnvVar), "true") {
		return false, 0, nil
	}
	if rate == 0 {
		rate = builtInTracingSamplingRateFromEnv(config.Logger)
	}
	return true, rate, nil
}

func builtInTracingSamplingRateFromEnv(logger *log.Logger) float64 {
	value := strings.TrimSpace(os.Getenv(builtInTracingSamplingRateEnvVar))
	if value == "" {
		return defaultBuiltInTracingSamplingRate
	}
	rate, err := strconv.ParseFloat(value, 64)
	if err != nil || math.IsNaN(rate) || rate < 0 || rate > 1 {
		logBuiltInTracingOnce(logger, "invalid sampling rate",
			"The value of %s (%q) is not a number between 0.0 and 1.0, so built-in tracing uses a sampling rate of %v.",
			builtInTracingSamplingRateEnvVar, value, defaultBuiltInTracingSamplingRate)
		return defaultBuiltInTracingSamplingRate
	}
	return rate
}

func isEndToEndTracingEnabled(config ClientConfig) bool {
	return config.EnableEndToEndTracing || strings.EqualFold(os.Getenv("SPANNER_ENABLE_END_TO_END_TRACING"), "true")
}

// builtInTracingNotUsedReason returns why built-in tracing cannot be used with
// a client, or an empty string if it can be used. opts must not contain nil
// options, and res must be resolved from opts.
func builtInTracingNotUsedReason(config ClientConfig, multiEndpoint bool, opts []option.ClientOption, res *internaloption.UnsafeResolver, allowedEndpoint string) (string, error) {
	if isSpannerEmulatorEnabled() {
		return "the emulator", nil
	}
	if config.Type == OMNI || config.IsExperimentalHost {
		return "Spanner Omni", nil
	}
	if multiEndpoint {
		return "a multi-endpoint client", nil
	}
	if transport.HasCustomConnection(opts) {
		return "a custom connection", nil
	}
	if res.ResolvedWithoutAuthentication() {
		return "a client without credentials", nil
	}
	universeDomain := res.ResolvedUniverseDomain()
	if universeDomain != "googleapis.com" {
		return "universe domain " + universeDomain, nil
	}
	epRes, err := internaloption.NewUnsafeResolver(append(opts[:len(opts):len(opts)], option.WithUniverseDomain(universeDomain))...)
	if err != nil {
		return "", err
	}
	endpoint, err := epRes.ResolvedGRPCEndpoint()
	if err != nil {
		return "", err
	}
	if !isDefaultSpannerEndpoint(endpoint, universeDomain) && (allowedEndpoint == "" || endpoint != allowedEndpoint) {
		return "a custom endpoint", nil
	}
	return "", nil
}

// builtInTracingCredentialsNotUsedReason returns why built-in tracing cannot
// be used with the credentials of a client, or an empty string if it can be
// used. opts must not contain nil options, and res must be resolved from opts.
func builtInTracingCredentialsNotUsedReason(ctx context.Context, opts []option.ClientOption, res *internaloption.UnsafeResolver) string {
	if res.ResolvedWithAPIKeyIsCustom() {
		return "an API key"
	}
	creds, err := internaloption.AuthCreds(ctx, builtInTracingDialOptions(builtInTracingEndpoint, opts...))
	if err != nil || creds == nil {
		return "credentials of an unknown universe domain"
	}
	universeDomain, err := creds.UniverseDomain(ctx)
	if err != nil {
		return "credentials of an unknown universe domain"
	}
	if universeDomain != "googleapis.com" {
		return "credentials of another universe domain"
	}
	return ""
}

// hasApplicationTracing reports whether the application has registered its
// own global tracer provider.
func hasApplicationTracing() bool {
	return isApplicationTracerProvider(otel.GetTracerProvider())
}

// isApplicationTracerProvider reports whether tp is a tracer provider of the
// application. The default global tracer provider of OpenTelemetry and no-op
// tracer providers are not.
func isApplicationTracerProvider(tp trace.TracerProvider) bool {
	if tp == nil {
		return false
	}
	switch tp.(type) {
	case noop.TracerProvider, *noop.TracerProvider:
		return false
	}
	t := reflect.TypeOf(tp)
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return t.PkgPath() != "go.opentelemetry.io/otel/internal/global"
}

func logBuiltInTracingOnce(logger *log.Logger, key, format string, v ...any) {
	if _, loaded := builtInTracingLoggedMessages.LoadOrStore(key, true); !loaded {
		logf(logger, format, v...)
	}
}

// builtInTracingBatchOptions returns the batch options of built-in tracing.
// They are set explicitly, so that the OTEL_BSP_* environment variables of
// the application do not change them.
func builtInTracingBatchOptions() []sdktrace.BatchSpanProcessorOption {
	return []sdktrace.BatchSpanProcessorOption{
		sdktrace.WithBatchTimeout(builtInTracingBatchTimeout),
		sdktrace.WithExportTimeout(builtInTracingExportTimeout),
		sdktrace.WithMaxExportBatchSize(builtInTracingMaxExportBatchSize),
		sdktrace.WithMaxQueueSize(builtInTracingMaxQueueSize),
	}
}

// builtInTracingSampler samples spans without a parent with the sampling
// rate. A span with a sampled parent is only sampled if its trace ID is also
// within the sampling rate.
func builtInTracingSampler(rate float64) sdktrace.Sampler {
	ratio := sdktrace.TraceIDRatioBased(rate)
	return sdktrace.ParentBased(ratio,
		sdktrace.WithRemoteParentSampled(ratio),
		sdktrace.WithLocalParentSampled(ratio),
	)
}

// traceIDRatio uses the same test as sdktrace.TraceIDRatioBased.
type traceIDRatio struct {
	all       bool
	threshold uint64
}

func newTraceIDRatio(rate float64) traceIDRatio {
	if rate >= 1 {
		return traceIDRatio{all: true}
	}
	if rate <= 0 {
		return traceIDRatio{}
	}
	return traceIDRatio{threshold: uint64(rate * (1 << 63))}
}

func (r traceIDRatio) contains(traceID trace.TraceID) bool {
	return r.all || binary.BigEndian.Uint64(traceID[8:16])>>1 < r.threshold
}

func builtInTracingResource(projectID string) *resource.Resource {
	attrs := append(resource.Default().Attributes(), attribute.String("gcp.project_id", projectID))
	if serviceName := os.Getenv("OTEL_SERVICE_NAME"); serviceName != "" {
		attrs = append(attrs, attribute.String("service.name", serviceName))
	}
	return resource.NewWithAttributes(resource.Default().SchemaURL(), attrs...)
}

// builtInTracingDialOptions returns the options of the connection to the
// Telemetry API. They use the credentials and other options of the client,
// but not its endpoint, audiences, connection or connection pool.
func builtInTracingDialOptions(endpoint string, opts ...option.ClientOption) []option.ClientOption {
	dialOpts := []option.ClientOption{
		internaloption.WithDefaultEndpointTemplate("telemetry.UNIVERSE_DOMAIN:443"),
		internaloption.WithDefaultUniverseDomain("googleapis.com"),
		internaloption.WithDefaultAudience("https://telemetry.googleapis.com/"),
		internaloption.WithDefaultScopes("https://www.googleapis.com/auth/cloud-platform"),
		internaloption.EnableNewAuthLibrary(),
	}
	dialOpts = append(dialOpts, opts...)
	return append(dialOpts,
		option.WithEndpoint(endpoint),
		option.WithAudiences(),
		option.WithGRPCConn(nil),
		gtransport.WithConnPool(nil),
		option.WithTelemetryDisabled(),
		internaloption.EnableDirectPath(false),
	)
}

func defaultBuiltInTracingBackoff() gax.Backoff {
	return gax.Backoff{Initial: time.Second, Max: 5 * time.Second, Multiplier: 1.5}
}

func createDefaultBuiltInTracingExporter(ctx context.Context, opts ...option.ClientOption) (sdktrace.SpanExporter, func() error, error) {
	return createBuiltInTracingExporter(ctx, builtInTracingEndpoint, defaultBuiltInTracingBackoff(), opts...)
}

// createBuiltInTracingExporter creates an exporter that sends spans to
// endpoint, and a function that closes its connection.
func createBuiltInTracingExporter(ctx context.Context, endpoint string, backoff gax.Backoff, opts ...option.ClientOption) (sdktrace.SpanExporter, func() error, error) {
	conn, err := gtransport.Dial(ctx, builtInTracingDialOptions(endpoint, opts...)...)
	if err != nil {
		return nil, nil, err
	}
	client := newBuiltInTracingClient(conn, builtInTracingExportTimeout, backoff)
	exporter, err := otlptrace.New(ctx, client)
	if err != nil {
		conn.Close()
		return nil, nil, err
	}
	return exporter, func() error {
		client.stop()
		return conn.Close()
	}, nil
}

// builtInTracingClient sends spans to the Telemetry API. It is an
// otlptrace.Client that does not need the generated OTLP gRPC client, which
// would add more dependencies.
type builtInTracingClient struct {
	conn    grpc.ClientConnInterface
	timeout time.Duration
	backoff gax.Backoff
	stopCtx context.Context
	stop    context.CancelFunc
}

func newBuiltInTracingClient(conn grpc.ClientConnInterface, timeout time.Duration, backoff gax.Backoff) *builtInTracingClient {
	stopCtx, stop := context.WithCancel(context.Background())
	return &builtInTracingClient{conn: conn, timeout: timeout, backoff: backoff, stopCtx: stopCtx, stop: stop}
}

func (c *builtInTracingClient) Start(context.Context) error { return nil }

func (c *builtInTracingClient) Stop(context.Context) error {
	c.stop()
	return nil
}

// UploadTraces sends spans, and retries failed attempts until the export
// timeout.
func (c *builtInTracingClient) UploadTraces(ctx context.Context, spans []*tracepb.ResourceSpans) error {
	req, err := marshalExportTraceServiceRequest(spans)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	stopUpload := context.AfterFunc(c.stopCtx, cancel)
	defer stopUpload()
	backoff := c.backoff
	for {
		var resp []byte
		err := c.conn.Invoke(ctx, traceServiceExportMethod, req, &resp, grpc.ForceCodec(rawProtoCodec{}))
		if err == nil {
			return partialSuccessError(resp)
		}
		retry, delay := retryableExportError(err)
		if !retry || ctx.Err() != nil {
			return err
		}
		if pause := backoff.Pause(); pause > delay {
			delay = pause
		}
		if sleepErr := gax.Sleep(ctx, delay); sleepErr != nil {
			return err
		}
	}
}

// marshalExportTraceServiceRequest encodes an ExportTraceServiceRequest, which
// has one field: repeated ResourceSpans resource_spans = 1.
func marshalExportTraceServiceRequest(spans []*tracepb.ResourceSpans) ([]byte, error) {
	var req []byte
	for _, rs := range spans {
		b, err := proto.Marshal(rs)
		if err != nil {
			return nil, err
		}
		req = protowire.AppendTag(req, 1, protowire.BytesType)
		req = protowire.AppendBytes(req, b)
	}
	return req, nil
}

// partialSuccessError returns an error if an ExportTraceServiceResponse
// reports rejected spans, and a partialSuccessWarning if it only has a
// message. The response has one field: ExportTracePartialSuccess
// partial_success = 1, with the fields int64 rejected_spans = 1 and string
// error_message = 2. Repeated partial_success fields are merged.
func partialSuccessError(resp []byte) error {
	var rejected int64
	var message string
	for len(resp) > 0 {
		num, typ, n := protowire.ConsumeTag(resp)
		if n < 0 {
			return nil
		}
		resp = resp[n:]
		if num == 1 && typ == protowire.BytesType {
			v, m := protowire.ConsumeBytes(resp)
			if m < 0 || !mergePartialSuccess(v, &rejected, &message) {
				return nil
			}
			n = m
		} else {
			n = protowire.ConsumeFieldValue(num, typ, resp)
			if n < 0 {
				return nil
			}
		}
		resp = resp[n:]
	}
	if rejected != 0 {
		return fmt.Errorf("the Telemetry API rejected %d spans: %s", rejected, message)
	}
	if message != "" {
		return partialSuccessWarning(message)
	}
	return nil
}

// mergePartialSuccess merges the fields of an encoded
// ExportTracePartialSuccess into rejected and message, and reports whether it
// could be decoded.
func mergePartialSuccess(b []byte, rejected *int64, message *string) bool {
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return false
		}
		b = b[n:]
		switch {
		case num == 1 && typ == protowire.VarintType:
			v, m := protowire.ConsumeVarint(b)
			if m < 0 {
				return false
			}
			*rejected = int64(v)
			n = m
		case num == 2 && typ == protowire.BytesType:
			v, m := protowire.ConsumeBytes(b)
			if m < 0 {
				return false
			}
			*message = string(v)
			n = m
		default:
			n = protowire.ConsumeFieldValue(num, typ, b)
			if n < 0 {
				return false
			}
		}
		b = b[n:]
	}
	return true
}

// partialSuccessWarning is a message of the Telemetry API about an export in
// which no spans were rejected.
type partialSuccessWarning string

func (w partialSuccessWarning) Error() string {
	return "the Telemetry API accepted the spans with a warning: " + string(w)
}

// retryableExportError reports whether an export error can be retried, and
// how long the server asked to wait. These are the same rules as in the OTLP
// gRPC trace exporter of OpenTelemetry.
func retryableExportError(err error) (bool, time.Duration) {
	s := status.Convert(err)
	switch s.Code() {
	case codes.Canceled, codes.DeadlineExceeded, codes.Aborted, codes.OutOfRange, codes.Unavailable, codes.DataLoss:
		_, delay := retryInfoDelay(s)
		return true, delay
	case codes.ResourceExhausted:
		return retryInfoDelay(s)
	}
	return false, 0
}

func retryInfoDelay(s *status.Status) (bool, time.Duration) {
	for _, detail := range s.Details() {
		if info, ok := detail.(*errdetails.RetryInfo); ok {
			return true, info.GetRetryDelay().AsDuration()
		}
	}
	return false, 0
}

// rawProtoCodec sends and receives messages that are already encoded.
type rawProtoCodec struct{}

func (rawProtoCodec) Marshal(v any) ([]byte, error) {
	b, ok := v.([]byte)
	if !ok {
		return nil, fmt.Errorf("unexpected message type %T", v)
	}
	return b, nil
}

func (rawProtoCodec) Unmarshal(data []byte, v any) error {
	b, ok := v.(*[]byte)
	if !ok {
		return fmt.Errorf("unexpected message type %T", v)
	}
	*b = append((*b)[:0], data...)
	return nil
}

// Name is empty so that the content type is application/grpc. The Telemetry
// API returns 404 for application/grpc+proto.
func (rawProtoCodec) Name() string { return "" }

// builtInTracingExporter logs the first failure of a series of failed
// exports, and logs again after an export succeeded. It logs the first
// warning of the Telemetry API once.
type builtInTracingExporter struct {
	sdktrace.SpanExporter
	logger  *log.Logger
	failing atomic.Bool
	warned  atomic.Bool
}

func (e *builtInTracingExporter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	err := e.SpanExporter.ExportSpans(ctx, spans)
	var warning partialSuccessWarning
	if errors.As(err, &warning) {
		if e.warned.CompareAndSwap(false, true) {
			logf(e.logger, "Built-in tracing exported spans, and the Telemetry API returned a warning: %s", string(warning))
		}
		err = nil
	}
	if err != nil {
		if e.failing.CompareAndSwap(false, true) {
			logf(e.logger, "Built-in tracing failed to export spans: %v. Check that the Telemetry API and the Cloud Trace API are enabled, and that the credentials have the telemetry.traces.write permission and the cloud-platform or trace.append scope.", err)
		}
		return nil
	}
	e.failing.Store(false)
	return nil
}

func (bt *builtInTracing) spanTracer() trace.Tracer {
	if bt == nil {
		return nil
	}
	return bt.tracer
}

func (bt *builtInTracing) inUse() bool {
	return bt != nil && bt.provider != nil
}

func (bt *builtInTracing) description() string {
	if bt == nil {
		return "false"
	}
	if !bt.inUse() {
		return fmt.Sprintf("true (using the application's tracer provider, sampling rate %v)", bt.rate)
	}
	return fmt.Sprintf("true (sampling rate %v)", bt.rate)
}

// shutdown sends the spans that have not been sent yet, and closes the
// connection. It waits at most timeout, and not longer than ctx allows.
func (bt *builtInTracing) shutdown(ctx context.Context, timeout time.Duration) {
	if !bt.inUse() {
		return
	}
	bt.shutdownOnce.Do(func() {
		ctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		bt.provider.Shutdown(ctx)
		if bt.closeConn != nil {
			bt.closeConn()
		}
	})
}

// builtInTracingClientOptions returns the options that add the trace headers
// to the requests of a client.
func builtInTracingClientOptions(rate float64, alwaysEndToEnd bool) []option.ClientOption {
	h := &builtInTracingHeaders{ratio: newTraceIDRatio(rate), alwaysEndToEnd: alwaysEndToEnd}
	return []option.ClientOption{
		option.WithGRPCDialOption(grpc.WithChainUnaryInterceptor(h.unaryInterceptor)),
		option.WithGRPCDialOption(grpc.WithChainStreamInterceptor(h.streamInterceptor)),
	}
}

type builtInTracingHeaders struct {
	ratio          traceIDRatio
	alwaysEndToEnd bool
}

func (h *builtInTracingHeaders) unaryInterceptor(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
	return invoker(h.withHeaders(ctx), method, req, reply, cc, opts...)
}

func (h *builtInTracingHeaders) streamInterceptor(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
	return streamer(h.withHeaders(ctx), desc, cc, method, opts...)
}

// withHeaders adds the traceparent header of the current span if the span is
// sampled or end to end tracing is always enabled, and the end to end tracing
// header if the span is sampled and its trace ID is within the sampling rate.
func (h *builtInTracingHeaders) withHeaders(ctx context.Context) context.Context {
	sc := trace.SpanContextFromContext(ctx)
	if !sc.IsValid() || (!sc.IsSampled() && !h.alwaysEndToEnd) {
		return ctx
	}
	var headers builtInTracingCarrier
	propagation.TraceContext{}.Inject(ctx, &headers)
	if !h.alwaysEndToEnd && h.ratio.contains(sc.TraceID()) {
		headers.Set(endToEndTracingHeader, "true")
	}
	kv := headers.kv[:headers.n]
	if len(metadata.ValueFromOutgoingContext(ctx, "traceparent")) == 0 && len(metadata.ValueFromOutgoingContext(ctx, "tracestate")) == 0 {
		return metadata.AppendToOutgoingContext(ctx, kv...)
	}
	merged, _ := metadata.FromOutgoingContext(ctx)
	for i := 0; i < len(kv); i += 2 {
		merged.Set(kv[i], kv[i+1])
	}
	return metadata.NewOutgoingContext(ctx, merged)
}

// builtInTracingCarrier holds the trace headers of a request (traceparent,
// tracestate and the end to end tracing header) without allocating a map.
type builtInTracingCarrier struct {
	kv [6]string
	n  int
}

func (c *builtInTracingCarrier) Get(key string) string {
	for i := 0; i < c.n; i += 2 {
		if c.kv[i] == key {
			return c.kv[i+1]
		}
	}
	return ""
}

func (c *builtInTracingCarrier) Set(key, value string) {
	if c.n < len(c.kv) {
		c.kv[c.n], c.kv[c.n+1] = key, value
		c.n += 2
	}
}

func (c *builtInTracingCarrier) Keys() []string {
	keys := make([]string, 0, c.n/2)
	for i := 0; i < c.n; i += 2 {
		keys = append(keys, c.kv[i])
	}
	return keys
}
