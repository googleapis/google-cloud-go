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
	"fmt"
	"log"
	"math"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"cloud.google.com/go/spanner/internal"
	"cloud.google.com/go/spanner/internal/transport"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/api/option"
	"google.golang.org/api/option/internaloption"
	gtransport "google.golang.org/api/transport/grpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
)

const (
	builtInTracingEnvVar              = "SPANNER_ENABLE_BUILTIN_TRACING"
	builtInTracingSamplingRateEnvVar  = "SPANNER_BUILTIN_TRACING_SAMPLING_RATE"
	defaultBuiltInTracingSamplingRate = 0.01
	builtInTracingExportTimeout       = 10 * time.Second
	builtInTracingBatchTimeout        = 5 * time.Second
	builtInTracingMaxExportBatchSize  = 512
	builtInTracingMaxQueueSize        = 2048
)

var (
	// builtInTracingEndpoint is the Telemetry API endpoint. Overwritten in tests.
	builtInTracingEndpoint = "telemetry.googleapis.com:443"

	// builtInTracingShutdownTimeout is the maximum time that Close waits for
	// the last spans to be sent. Overwritten in tests.
	builtInTracingShutdownTimeout = 10 * time.Second

	// builtInTracingAllowedEndpointForTesting is a Spanner endpoint that is
	// accepted as a default endpoint. Set in tests only.
	builtInTracingAllowedEndpointForTesting string

	// newBuiltInTracingExporter creates the exporter of built-in tracing and a
	// function that closes its connection. Overwritten in tests.
	newBuiltInTracingExporter = createBuiltInTracingExporter

	// initialTracerProvider is the global tracer provider when this package
	// is loaded. The application has registered its own tracer provider if
	// the global tracer provider is different from it.
	initialTracerProvider = otel.GetTracerProvider()

	builtInTracingLoggedMessages sync.Map
)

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
	reason, err := builtInTracingNotUsedReason(config, multiEndpoint, opts)
	if err != nil {
		return nil, err
	}
	if reason == "" {
		reason = builtInTracingCredentialsNotUsedReason(ctx, opts)
	}
	if reason != "" {
		logBuiltInTracingOnce(config.Logger, reason, "Built-in tracing is enabled, but it is not used with %s.", reason)
		return nil, nil
	}
	alwaysEndToEnd := isEndToEndTracingEnabled(config)
	bt := &builtInTracing{
		rate:       rate,
		clientOpts: builtInTracingClientOptions(rate, alwaysEndToEnd),
	}
	if hasApplicationTracing() {
		logBuiltInTracingOnce(config.Logger, "application tracing",
			"Built-in tracing is enabled, but a global OpenTelemetry tracer provider is registered. Spanner uses that tracer provider instead of built-in tracing.")
		return bt, nil
	}
	exporter, closeConn, err := newBuiltInTracingExporter(context.Background(), opts...)
	if err != nil {
		logBuiltInTracingOnce(config.Logger, "exporter failure",
			"Unable to create the exporter for built-in tracing, built-in tracing is not used: %v", err)
		return nil, nil
	}
	projectID, _, _, _ := parseDatabaseName(database)
	bt.provider = sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(&builtInTracingExporter{SpanExporter: exporter, logger: config.Logger}, builtInTracingBatchOptions()...),
		sdktrace.WithSampler(builtInTracingSampler(rate)),
		sdktrace.WithResource(builtInTracingResource(projectID)),
	)
	bt.tracer = bt.provider.Tracer(defaultTracerName, trace.WithInstrumentationVersion(internal.Version))
	bt.closeConn = closeConn
	return bt, nil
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
// a client, or an empty string if it can be used.
func builtInTracingNotUsedReason(config ClientConfig, multiEndpoint bool, opts []option.ClientOption) (string, error) {
	if isSpannerEmulatorEnabled() {
		return "the emulator", nil
	}
	if config.Type == OMNI || config.IsExperimentalHost {
		return "Spanner Omni", nil
	}
	if multiEndpoint {
		return "a multi-endpoint client", nil
	}
	filtered := make([]option.ClientOption, 0, len(opts)+1)
	for _, opt := range opts {
		if opt != nil {
			filtered = append(filtered, opt)
		}
	}
	if transport.HasCustomConnection(filtered) {
		return "a custom connection", nil
	}
	res, _ := internaloption.NewUnsafeResolver(filtered...)
	if res.ResolvedWithoutAuthentication() {
		return "a client without credentials", nil
	}
	universeDomain := res.ResolvedUniverseDomain()
	if universeDomain != "googleapis.com" {
		return "universe domain " + universeDomain, nil
	}
	epRes, _ := internaloption.NewUnsafeResolver(append(filtered, option.WithUniverseDomain(universeDomain))...)
	endpoint, err := epRes.ResolvedGRPCEndpoint()
	if err != nil {
		return "", err
	}
	if !isDefaultSpannerEndpoint(endpoint, universeDomain) && (builtInTracingAllowedEndpointForTesting == "" || endpoint != builtInTracingAllowedEndpointForTesting) {
		return "a custom endpoint", nil
	}
	return "", nil
}

// builtInTracingCredentialsNotUsedReason returns why built-in tracing cannot
// be used with the credentials of a client, or an empty string if it can be
// used. Like the transport of the client, it does not check the universe
// domain of Compute Engine credentials, to avoid a metadata server request.
func builtInTracingCredentialsNotUsedReason(ctx context.Context, opts []option.ClientOption) string {
	filtered := make([]option.ClientOption, 0, len(opts))
	for _, opt := range opts {
		if opt != nil {
			filtered = append(filtered, opt)
		}
	}
	res, _ := internaloption.NewUnsafeResolver(filtered...)
	if res.ResolvedWithAPIKeyIsCustom() {
		return ""
	}
	creds, err := internaloption.AuthCreds(ctx, builtInTracingDialOptions(filtered...))
	if err != nil || creds == nil {
		return "credentials of an unknown universe domain"
	}
	if creds.JSON() == nil {
		token, err := creds.Token(ctx)
		if err != nil {
			return "credentials of an unknown universe domain"
		}
		if token.MetadataString("auth.google.tokenSource") == "compute-metadata" {
			return ""
		}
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
// own global tracer provider. A no-op tracer provider is not tracing.
func hasApplicationTracing() bool {
	tp := otel.GetTracerProvider()
	if tp == initialTracerProvider {
		return false
	}
	switch tp.(type) {
	case noop.TracerProvider, *noop.TracerProvider:
		return false
	}
	return true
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

// isTraceIDInSamplingRate uses the same test as sdktrace.TraceIDRatioBased.
func isTraceIDInSamplingRate(traceID trace.TraceID, rate float64) bool {
	if rate >= 1 {
		return true
	}
	if rate <= 0 {
		return false
	}
	return binary.BigEndian.Uint64(traceID[8:16])>>1 < uint64(rate*(1<<63))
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
// but not its endpoint, connection or connection pool.
func builtInTracingDialOptions(opts ...option.ClientOption) []option.ClientOption {
	dialOpts := []option.ClientOption{
		internaloption.WithDefaultEndpointTemplate("telemetry.UNIVERSE_DOMAIN:443"),
		internaloption.WithDefaultUniverseDomain("googleapis.com"),
		internaloption.WithDefaultAudience("https://telemetry.googleapis.com/"),
		internaloption.WithDefaultScopes("https://www.googleapis.com/auth/cloud-platform"),
		internaloption.EnableNewAuthLibrary(),
	}
	dialOpts = append(dialOpts, opts...)
	return append(dialOpts,
		option.WithEndpoint(builtInTracingEndpoint),
		option.WithGRPCConn(nil),
		gtransport.WithConnPool(nil),
		option.WithTelemetryDisabled(),
		internaloption.EnableDirectPath(false),
	)
}

func createBuiltInTracingExporter(ctx context.Context, opts ...option.ClientOption) (sdktrace.SpanExporter, func() error, error) {
	conn, err := gtransport.Dial(ctx, builtInTracingDialOptions(opts...)...)
	if err != nil {
		return nil, nil, err
	}
	exporter, err := otlptracegrpc.New(ctx,
		otlptracegrpc.WithGRPCConn(conn),
		otlptracegrpc.WithHeaders(map[string]string{}),
		otlptracegrpc.WithTimeout(builtInTracingExportTimeout),
		otlptracegrpc.WithRetry(otlptracegrpc.RetryConfig{
			Enabled:         true,
			InitialInterval: time.Second,
			MaxInterval:     5 * time.Second,
			MaxElapsedTime:  builtInTracingExportTimeout,
		}),
	)
	if err != nil {
		conn.Close()
		return nil, nil, err
	}
	return exporter, conn.Close, nil
}

// builtInTracingExporter logs the first failure of a series of failed
// exports, and logs again after an export succeeded.
type builtInTracingExporter struct {
	sdktrace.SpanExporter
	logger  *log.Logger
	failing atomic.Bool
}

func (e *builtInTracingExporter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	if err := e.SpanExporter.ExportSpans(ctx, spans); err != nil {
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
	if !bt.inUse() {
		return "false"
	}
	return fmt.Sprintf("true (sampling rate %v)", bt.rate)
}

func (bt *builtInTracing) shutdown() {
	if !bt.inUse() {
		return
	}
	bt.shutdownOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), builtInTracingShutdownTimeout)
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
	h := &builtInTracingHeaders{rate: rate, alwaysEndToEnd: alwaysEndToEnd}
	return []option.ClientOption{
		option.WithGRPCDialOption(grpc.WithChainUnaryInterceptor(h.unaryInterceptor)),
		option.WithGRPCDialOption(grpc.WithChainStreamInterceptor(h.streamInterceptor)),
	}
}

type builtInTracingHeaders struct {
	rate           float64
	alwaysEndToEnd bool
}

func (h *builtInTracingHeaders) unaryInterceptor(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
	return invoker(h.withHeaders(ctx), method, req, reply, cc, opts...)
}

func (h *builtInTracingHeaders) streamInterceptor(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
	return streamer(h.withHeaders(ctx), desc, cc, method, opts...)
}

// withHeaders adds the traceparent header of the current span, and the end to
// end tracing header if the span is sampled and its trace ID is within the
// sampling rate.
func (h *builtInTracingHeaders) withHeaders(ctx context.Context) context.Context {
	sc := trace.SpanContextFromContext(ctx)
	if !sc.IsValid() {
		return ctx
	}
	md, _ := metadata.FromOutgoingContext(ctx)
	if md == nil {
		md = metadata.MD{}
	}
	propagation.TraceContext{}.Inject(ctx, metadataCarrier(md))
	if !h.alwaysEndToEnd && sc.IsSampled() && isTraceIDInSamplingRate(sc.TraceID(), h.rate) {
		md.Set(endToEndTracingHeader, "true")
	}
	return metadata.NewOutgoingContext(ctx, md)
}

type metadataCarrier metadata.MD

func (c metadataCarrier) Get(key string) string {
	if values := metadata.MD(c).Get(key); len(values) > 0 {
		return values[0]
	}
	return ""
}

func (c metadataCarrier) Set(key, value string) {
	metadata.MD(c).Set(key, value)
}

func (c metadataCarrier) Keys() []string {
	keys := make([]string, 0, len(c))
	for key := range c {
		keys = append(keys, key)
	}
	return keys
}
