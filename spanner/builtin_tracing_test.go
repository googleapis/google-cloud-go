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
	"bytes"
	"context"
	crand "crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log"
	"math"
	"math/rand"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	stestutil "cloud.google.com/go/spanner/internal/testutil"
	"github.com/GoogleCloudPlatform/grpc-gcp-go/grpcgcp"
	"github.com/GoogleCloudPlatform/grpc-gcp-go/grpcgcp/multiendpoint"
	"github.com/googleapis/gax-go/v2"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	otelmetric "go.opentelemetry.io/otel/metric"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
	"google.golang.org/api/option"
	"google.golang.org/api/option/internaloption"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
)

// defaultGlobalTracerProvider is the default global tracer provider of
// OpenTelemetry, before any test changes it.
var defaultGlobalTracerProvider = otel.GetTracerProvider()

const builtInTracingTestDatabase = "projects/[PROJECT]/instances/[INSTANCE]/databases/[DATABASE]"

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type recordedRequest struct {
	method string
	md     metadata.MD
}

type requestRecorder struct {
	mu       sync.Mutex
	requests []recordedRequest
}

func (r *requestRecorder) record(ctx context.Context, method string) {
	md, _ := metadata.FromIncomingContext(ctx)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.requests = append(r.requests, recordedRequest{method: method, md: md.Copy()})
}

func (r *requestRecorder) unary(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	r.record(ctx, info.FullMethod)
	return handler(ctx, req)
}

func (r *requestRecorder) stream(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
	r.record(ss.Context(), info.FullMethod)
	return handler(srv, ss)
}

func (r *requestRecorder) get(method string) []recordedRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	var requests []recordedRequest
	for _, req := range r.requests {
		if strings.HasSuffix(req.method, "/"+method) {
			requests = append(requests, req)
		}
	}
	return requests
}

type recordingSpanExporter struct {
	mu       sync.Mutex
	spans    []sdktrace.ReadOnlySpan
	exports  int
	shutdown bool
	export   func(ctx context.Context) error
}

func (e *recordingSpanExporter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	if e.export != nil {
		if err := e.export(ctx); err != nil {
			return err
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.exports++
	e.spans = append(e.spans, spans...)
	return nil
}

func (e *recordingSpanExporter) Shutdown(context.Context) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.shutdown = true
	return nil
}

func (e *recordingSpanExporter) isShutdown() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.shutdown
}

func (e *recordingSpanExporter) getSpans() []sdktrace.ReadOnlySpan {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]sdktrace.ReadOnlySpan(nil), e.spans...)
}

type exporterFactory struct {
	mu        sync.Mutex
	exporters []*recordingSpanExporter
	closed    atomic.Int32
	err       error
	export    func(ctx context.Context) error
}

func (f *exporterFactory) create(context.Context, ...option.ClientOption) (sdktrace.SpanExporter, func() error, error) {
	if f.err != nil {
		return nil, nil, f.err
	}
	e := &recordingSpanExporter{export: f.export}
	f.mu.Lock()
	f.exporters = append(f.exporters, e)
	f.mu.Unlock()
	return e, func() error {
		f.closed.Add(1)
		return nil
	}, nil
}

func (f *exporterFactory) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.exporters)
}

func (f *exporterFactory) exporter(t *testing.T, i int) *recordingSpanExporter {
	t.Helper()

	f.mu.Lock()
	defer f.mu.Unlock()
	if i >= len(f.exporters) {
		t.Fatalf("exporter %d was not created, got %d exporters", i, len(f.exporters))
	}
	return f.exporters[i]
}

// setGlobalTracerProvider sets the global tracer provider for one test.
func setGlobalTracerProvider(t *testing.T, tp trace.TracerProvider) {
	t.Helper()

	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() {
		if !isApplicationTracerProvider(previous) {
			previous = noop.NewTracerProvider()
		}
		otel.SetTracerProvider(previous)
	})
}

// setGlobalPropagator sets the global propagator for one test.
func setGlobalPropagator(t *testing.T, p propagation.TextMapPropagator) {
	t.Helper()

	previous := otel.GetTextMapPropagator()
	otel.SetTextMapPropagator(p)
	t.Cleanup(func() { otel.SetTextMapPropagator(previous) })
}

type builtInTracingTest struct {
	server     *stestutil.MockedSpannerInMemTestServer
	opts       []option.ClientOption
	unauthOpts []option.ClientOption
	requests   *requestRecorder
	factory    *exporterFactory
	testOpt    *builtInTracingTestOption
	logs       *syncBuffer
}

// newBuiltInTracingTest prepares a mock server and an exporter factory.
// Built-in tracing accepts the endpoint of the mock server if allowEndpoint
// is true.
func newBuiltInTracingTest(t *testing.T, allowEndpoint bool) *builtInTracingTest {
	t.Helper()
	t.Setenv(builtInTracingEnvVar, "")
	t.Setenv(builtInTracingSamplingRateEnvVar, "")
	t.Setenv("SPANNER_ENABLE_END_TO_END_TRACING", "")
	t.Setenv("OTEL_SERVICE_NAME", "")
	t.Setenv("SPANNER_EMULATOR_HOST", "")
	t.Setenv("GOOGLE_CLOUD_UNIVERSE_DOMAIN", "")
	t.Setenv("GOOGLE_API_USE_CLIENT_CERTIFICATE", "")

	builtInTracingLoggedMessages.Clear()
	t.Cleanup(builtInTracingLoggedMessages.Clear)
	setGlobalTracerProvider(t, noop.NewTracerProvider())
	setGlobalPropagator(t, propagation.NewCompositeTextMapPropagator())

	bt := &builtInTracingTest{
		requests: &requestRecorder{},
		factory:  &exporterFactory{},
		logs:     &syncBuffer{},
	}
	bt.testOpt = &builtInTracingTestOption{newExporter: bt.factory.create}
	server, unauthOpts, teardown := stestutil.NewMockedSpannerInMemTestServer(t,
		grpc.ChainUnaryInterceptor(bt.requests.unary),
		grpc.ChainStreamInterceptor(bt.requests.stream))
	t.Cleanup(teardown)
	bt.server = server
	bt.unauthOpts = unauthOpts
	bt.opts = authenticatedMockedServerOptions(t, server)
	if allowEndpoint {
		bt.testOpt.allowedEndpoint = server.ServerAddress
	}
	return bt
}

// clientOptions returns the client options of the test, including the test
// option of built-in tracing.
func (bt *builtInTracingTest) clientOptions(opts ...option.ClientOption) []option.ClientOption {
	all := append([]option.ClientOption(nil), bt.opts...)
	all = append(all, opts...)
	return append(all, bt.testOpt)
}

// useTelemetryAPI makes built-in tracing send spans to a fake Telemetry API.
func (bt *builtInTracingTest) useTelemetryAPI(addr string) {
	bt.testOpt.newExporter = func(ctx context.Context, opts ...option.ClientOption) (sdktrace.SpanExporter, func() error, error) {
		return createBuiltInTracingExporter(ctx, addr, testBackoff(), opts...)
	}
}

func (bt *builtInTracingTest) newClient(t *testing.T, config ClientConfig, opts ...option.ClientOption) *Client {
	t.Helper()

	config.Logger = log.New(bt.logs, "", 0)
	client, err := NewClientWithConfig(context.Background(), builtInTracingTestDatabase, config, bt.clientOptions(opts...)...)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func runQuery(t *testing.T, ctx context.Context, client *Client) {
	t.Helper()

	if err := client.Single().Query(ctx, NewStatement(stestutil.SelectFooFromBar)).Do(func(*Row) error { return nil }); err != nil {
		t.Fatal(err)
	}
}

func traceIDOfRequest(t *testing.T, req recordedRequest) trace.TraceID {
	t.Helper()

	values := req.md.Get("traceparent")
	if len(values) != 1 {
		t.Fatalf("%s: got traceparent %v, want one value", req.method, values)
	}
	ctx := propagation.TraceContext{}.Extract(context.Background(), propagation.HeaderCarrier{"Traceparent": values})
	sc := trace.SpanContextFromContext(ctx)
	if !sc.IsValid() {
		t.Fatalf("%s: invalid traceparent %q", req.method, values[0])
	}
	return sc.TraceID()
}

func hasEndToEndHeader(t *testing.T, req recordedRequest) bool {
	t.Helper()

	values := req.md.Get(endToEndTracingHeader)
	if len(values) > 1 {
		t.Fatalf("%s: got %d end to end tracing headers, want at most 1", req.method, len(values))
	}
	return len(values) == 1 && values[0] == "true"
}

func spanNames(spans []sdktrace.ReadOnlySpan) map[string]bool {
	names := make(map[string]bool)
	for _, s := range spans {
		names[s.Name()] = true
	}
	return names
}

func TestBuiltInTracingSettings(t *testing.T) {
	for _, tc := range []struct {
		name        string
		envEnabled  string
		envRate     string
		config      ClientConfig
		wantEnabled bool
		wantRate    float64
		wantWarning bool
	}{
		{name: "off by default"},
		{name: "env", envEnabled: "true", wantEnabled: true, wantRate: 0.01},
		{name: "env is case-insensitive", envEnabled: "TRUE", wantEnabled: true, wantRate: 0.01},
		{name: "env other value", envEnabled: "1"},
		{name: "config", config: ClientConfig{EnableBuiltInTracing: true}, wantEnabled: true, wantRate: 0.01},
		{name: "config off does not override env", envEnabled: "true", config: ClientConfig{EnableBuiltInTracing: false}, wantEnabled: true, wantRate: 0.01},
		{name: "env rate", envEnabled: "true", envRate: "0.5", wantEnabled: true, wantRate: 0.5},
		{name: "env rate 0", envEnabled: "true", envRate: "0", wantEnabled: true, wantRate: 0},
		{name: "config rate wins", envEnabled: "true", envRate: "0.5", config: ClientConfig{BuiltInTracingSamplingRate: 0.25}, wantEnabled: true, wantRate: 0.25},
		{name: "config rate 1", config: ClientConfig{EnableBuiltInTracing: true, BuiltInTracingSamplingRate: 1}, wantEnabled: true, wantRate: 1},
		{name: "invalid env rate", envEnabled: "true", envRate: "abc", wantEnabled: true, wantRate: 0.01, wantWarning: true},
		{name: "env rate above 1", envEnabled: "true", envRate: "1.5", wantEnabled: true, wantRate: 0.01, wantWarning: true},
		{name: "negative env rate", envEnabled: "true", envRate: "-0.1", wantEnabled: true, wantRate: 0.01, wantWarning: true},
		{name: "env rate not read when off", envRate: "abc"},
		{name: "env with spaces is not true", envEnabled: " true"},
		{name: "env mixed case", envEnabled: "True", wantEnabled: true, wantRate: 0.01},
		{name: "env rate with spaces", envEnabled: "true", envRate: " 0.5 ", wantEnabled: true, wantRate: 0.5},
		{name: "env rate 1", envEnabled: "true", envRate: "1", wantEnabled: true, wantRate: 1},
		{name: "env rate NaN", envEnabled: "true", envRate: "NaN", wantEnabled: true, wantRate: 0.01, wantWarning: true},
		{name: "env rate Inf", envEnabled: "true", envRate: "Inf", wantEnabled: true, wantRate: 0.01, wantWarning: true},
		{name: "env rate empty", envEnabled: "true", envRate: "", wantEnabled: true, wantRate: 0.01},
		{name: "env rate only spaces", envEnabled: "true", envRate: "   ", wantEnabled: true, wantRate: 0.01},
		{name: "config rate wins over env rate 0", envEnabled: "true", envRate: "0", config: ClientConfig{BuiltInTracingSamplingRate: 1}, wantEnabled: true, wantRate: 1},
		{name: "invalid env rate not read when config rate is set", envEnabled: "true", envRate: "abc", config: ClientConfig{BuiltInTracingSamplingRate: 0.5}, wantEnabled: true, wantRate: 0.5},
		{name: "smallest config rate", config: ClientConfig{EnableBuiltInTracing: true, BuiltInTracingSamplingRate: math.SmallestNonzeroFloat64}, wantEnabled: true, wantRate: math.SmallestNonzeroFloat64},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(builtInTracingEnvVar, tc.envEnabled)
			t.Setenv(builtInTracingSamplingRateEnvVar, tc.envRate)

			builtInTracingLoggedMessages.Clear()
			t.Cleanup(builtInTracingLoggedMessages.Clear)
			logs := &syncBuffer{}
			tc.config.Logger = log.New(logs, "", 0)

			for i := 0; i < 2; i++ {
				enabled, rate, err := builtInTracingSettings(tc.config)
				if err != nil {
					t.Fatal(err)
				}
				if enabled != tc.wantEnabled || (enabled && rate != tc.wantRate) {
					t.Fatalf("got enabled %v rate %v, want enabled %v rate %v", enabled, rate, tc.wantEnabled, tc.wantRate)
				}
			}
			wantWarnings := 0
			if tc.wantWarning {
				wantWarnings = 1
			}
			if got := strings.Count(logs.String(), builtInTracingSamplingRateEnvVar); got != wantWarnings {
				t.Fatalf("got %d warnings, want %d, logs: %q", got, wantWarnings, logs.String())
			}
		})
	}
}

func TestBuiltInTracingInvalidConfigSamplingRate(t *testing.T) {
	t.Parallel()

	for _, rate := range []float64{-0.1, 1.5, math.NaN(), math.Inf(1)} {
		for _, enabled := range []bool{false, true} {
			_, err := NewClientWithConfig(context.Background(), builtInTracingTestDatabase,
				ClientConfig{EnableBuiltInTracing: enabled, BuiltInTracingSamplingRate: rate},
				option.WithEndpoint("localhost:1"), option.WithoutAuthentication())
			if ErrCode(err) != codes.InvalidArgument {
				t.Fatalf("rate %v, enabled %v: got error %v, want InvalidArgument", rate, enabled, err)
			}
		}
	}
}

func TestBuiltInTracingSendsSpansAndHeaders(t *testing.T) {
	bt := newBuiltInTracingTest(t, true)
	t.Setenv("OTEL_SERVICE_NAME", "my-service")
	client := bt.newClient(t, ClientConfig{EnableBuiltInTracing: true, BuiltInTracingSamplingRate: 1})
	runQuery(t, context.Background(), client)
	if got := bt.factory.count(); got != 1 {
		t.Fatalf("got %d exporters, want 1", got)
	}
	exporter := bt.factory.exporter(t, 0)
	if got := len(exporter.getSpans()); got != 0 {
		t.Fatalf("got %d spans before the batch timeout or Close, want 0", got)
	}
	client.Close()

	spans := exporter.getSpans()
	names := spanNames(spans)
	for _, want := range []string{"NewClient", "Query", "RowIterator"} {
		if !names[prependPackageName(want)] {
			t.Errorf("missing span %q, got %v", want, names)
		}
	}
	traceIDs := make(map[trace.TraceID]bool)
	for _, s := range spans {
		traceIDs[s.SpanContext().TraceID()] = true
		attrs := make(map[attribute.Key]string)
		for _, kv := range s.Resource().Attributes() {
			attrs[kv.Key] = kv.Value.Emit()
		}
		if attrs["gcp.project_id"] != "[PROJECT]" || attrs["service.name"] != "my-service" {
			t.Fatalf("span %q: got resource %v", s.Name(), attrs)
		}
	}
	requests := bt.requests.get("ExecuteStreamingSql")
	if len(requests) != 1 {
		t.Fatalf("got %d ExecuteStreamingSql requests, want 1", len(requests))
	}
	if id := traceIDOfRequest(t, requests[0]); !traceIDs[id] {
		t.Fatalf("traceparent trace ID %v is not a trace ID of the exported spans", id)
	}
	if !hasEndToEndHeader(t, requests[0]) {
		t.Fatal("missing end to end tracing header")
	}
	if !exporter.isShutdown() || bt.factory.closed.Load() != 1 {
		t.Fatalf("got exporter shut down %v, connection closed %d times, want true and 1", exporter.isShutdown(), bt.factory.closed.Load())
	}
	if hasApplicationTracing() {
		t.Fatal("built-in tracing changed the global tracer provider")
	}
}

func TestBuiltInTracingUnsampledRequestsHaveNoEndToEndHeader(t *testing.T) {
	bt := newBuiltInTracingTest(t, true)
	t.Setenv(builtInTracingSamplingRateEnvVar, "0")
	client := bt.newClient(t, ClientConfig{EnableBuiltInTracing: true})
	runQuery(t, context.Background(), client)
	client.Close()

	if got := len(bt.factory.exporter(t, 0).getSpans()); got != 0 {
		t.Fatalf("got %d spans, want 0", got)
	}
	requests := bt.requests.get("ExecuteStreamingSql")
	if len(requests) != 1 {
		t.Fatalf("got %d ExecuteStreamingSql requests, want 1", len(requests))
	}
	assertNoTraceHeaders(t, requests)
}

func TestBuiltInTracingOff(t *testing.T) {
	bt := newBuiltInTracingTest(t, true)
	client := bt.newClient(t, ClientConfig{})
	runQuery(t, context.Background(), client)
	client.Close()

	if got := bt.factory.count(); got != 0 {
		t.Fatalf("got %d exporters, want 0", got)
	}
	assertNoTraceHeaders(t, bt.requests.get("ExecuteStreamingSql"))
	if bt.logs.String() != "" {
		t.Fatalf("got logs %q, want none", bt.logs.String())
	}
}

func TestBuiltInTracingOldSwitchSendsEndToEndHeaderOnEveryRequest(t *testing.T) {
	bt := newBuiltInTracingTest(t, true)
	t.Setenv(builtInTracingSamplingRateEnvVar, "0")
	client := bt.newClient(t, ClientConfig{EnableBuiltInTracing: true, EnableEndToEndTracing: true})
	for i := 0; i < 5; i++ {
		runQuery(t, context.Background(), client)
	}
	client.Close()

	requests := bt.requests.get("ExecuteStreamingSql")
	if len(requests) != 5 {
		t.Fatalf("got %d ExecuteStreamingSql requests, want 5", len(requests))
	}
	for _, req := range requests {
		if !hasEndToEndHeader(t, req) {
			t.Fatal("missing end to end tracing header")
		}
	}
}

func testResolver(t *testing.T, opts []option.ClientOption) ([]option.ClientOption, *internaloption.UnsafeResolver) {
	t.Helper()

	opts, _ = builtInTracingClientOptionsWithoutTestOption(opts)
	res, err := internaloption.NewUnsafeResolver(opts...)
	if err != nil {
		t.Fatal(err)
	}
	return opts, res
}

func testNotUsedReason(t *testing.T, config ClientConfig, multiEndpoint bool, opts []option.ClientOption) (string, error) {
	t.Helper()

	opts, res := testResolver(t, opts)
	return builtInTracingNotUsedReason(config, multiEndpoint, opts, res, "")
}

func testCredentialsNotUsedReason(t *testing.T, opts []option.ClientOption) string {
	t.Helper()

	opts, res := testResolver(t, opts)
	return builtInTracingCredentialsNotUsedReason(context.Background(), opts, res)
}

func TestBuiltInTracingNotUsedReason(t *testing.T) {
	t.Setenv("SPANNER_EMULATOR_HOST", "")
	t.Setenv("GOOGLE_CLOUD_UNIVERSE_DOMAIN", "")

	conn, err := grpc.NewClient("localhost:1", grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	for _, tc := range []struct {
		name          string
		emulator      string
		config        ClientConfig
		multiEndpoint bool
		opts          []option.ClientOption
		want          string
	}{
		{name: "default", want: ""},
		{name: "default endpoint", opts: []option.ClientOption{option.WithEndpoint("spanner.googleapis.com:443")}, want: ""},
		{name: "emulator", emulator: "localhost:9010", want: "the emulator"},
		{name: "omni", config: ClientConfig{Type: OMNI}, want: "Spanner Omni"},
		{name: "experimental host", config: ClientConfig{IsExperimentalHost: true}, want: "Spanner Omni"},
		{name: "multi-endpoint", multiEndpoint: true, want: "a multi-endpoint client"},
		{name: "custom connection", opts: []option.ClientOption{option.WithGRPCConn(conn)}, want: "a custom connection"},
		{name: "without authentication", opts: []option.ClientOption{option.WithoutAuthentication()}, want: "a client without credentials"},
		{name: "universe domain", opts: []option.ClientOption{option.WithUniverseDomain("example-tpc.goog")}, want: "universe domain example-tpc.goog"},
		{name: "custom endpoint", opts: []option.ClientOption{option.WithEndpoint("localhost:9010")}, want: "a custom endpoint"},
		{name: "regional endpoint", opts: []option.ClientOption{option.WithEndpoint("us-central1-spanner.googleapis.com:443")}, want: "a custom endpoint"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SPANNER_EMULATOR_HOST", tc.emulator)

			got, err := testNotUsedReason(t, tc.config, tc.multiEndpoint, tc.opts)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("got reason %q, want %q", got, tc.want)
			}
		})
	}
}

func TestBuiltInTracingNotUsedWithCustomEndpoint(t *testing.T) {
	bt := newBuiltInTracingTest(t, false)
	for i := 0; i < 2; i++ {
		client := bt.newClient(t, ClientConfig{EnableBuiltInTracing: true, BuiltInTracingSamplingRate: 1})
		runQuery(t, context.Background(), client)
		client.Close()
	}

	if got := bt.factory.count(); got != 0 {
		t.Fatalf("got %d exporters, want 0", got)
	}
	if got := strings.Count(bt.logs.String(), "Built-in tracing is enabled, but it is not used with a custom endpoint."); got != 1 {
		t.Fatalf("got %d log lines, want 1, logs: %q", got, bt.logs.String())
	}
	assertNoTraceHeaders(t, bt.requests.get("ExecuteStreamingSql"))
}

func TestBuiltInTracingExporterCreationFailure(t *testing.T) {
	bt := newBuiltInTracingTest(t, true)
	bt.factory.err = errors.New("test error")
	client := bt.newClient(t, ClientConfig{EnableBuiltInTracing: true, BuiltInTracingSamplingRate: 1})
	runQuery(t, context.Background(), client)
	client.Close()

	if !strings.Contains(bt.logs.String(), "Unable to create the exporter for built-in tracing, built-in tracing is not used: test error") {
		t.Fatalf("missing log line, logs: %q", bt.logs.String())
	}
	assertNoTraceHeaders(t, bt.requests.get("ExecuteStreamingSql"))
}

// Trace IDs inside and outside a sampling rate of 0.5.
const (
	traceIDInsideHalfRate  = "01020304050607080000000000000001"
	traceIDOutsideHalfRate = "0102030405060708ffffffffffffffff"
)

// withRemoteParent returns a context with a sampled remote parent span of the
// given trace.
func withRemoteParent(t *testing.T, traceIDHex string) context.Context {
	t.Helper()

	traceID, err := trace.TraceIDFromHex(traceIDHex)
	if err != nil {
		t.Fatal(err)
	}
	spanID, _ := trace.SpanIDFromHex("0102030405060708")
	return trace.ContextWithRemoteSpanContext(context.Background(), trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    traceID,
		SpanID:     spanID,
		TraceFlags: trace.FlagsSampled,
		Remote:     true,
	}))
}

func TestBuiltInTracingWithApplicationTracing(t *testing.T) {
	for _, tc := range []struct {
		name           string
		withPropagator bool
	}{
		{name: "without propagator"},
		{name: "with W3C propagator", withPropagator: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bt := newBuiltInTracingTest(t, true)
			appExporter := tracetest.NewInMemoryExporter()
			appProvider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(appExporter))
			defer appProvider.Shutdown(context.Background())
			setGlobalTracerProvider(t, appProvider)
			if tc.withPropagator {
				setGlobalPropagator(t, propagation.TraceContext{})
			}

			client := bt.newClient(t, ClientConfig{EnableBuiltInTracing: true, BuiltInTracingSamplingRate: 0.5})
			runQuery(t, withRemoteParent(t, traceIDInsideHalfRate), client)
			runQuery(t, withRemoteParent(t, traceIDOutsideHalfRate), client)
			client.Close()

			if got := bt.factory.count(); got != 0 {
				t.Fatalf("got %d built-in exporters, want 0", got)
			}
			if !spanNames(appExporter.GetSpans().Snapshots())[prependPackageName("Query")] {
				t.Fatal("the spans were not sent to the tracer provider of the application")
			}
			if !strings.Contains(bt.logs.String(), "the application has already registered a global OpenTelemetry tracer provider") {
				t.Fatalf("missing log line, logs: %q", bt.logs.String())
			}
			requests := bt.requests.get("ExecuteStreamingSql")
			if len(requests) != 2 {
				t.Fatalf("got %d ExecuteStreamingSql requests, want 2", len(requests))
			}
			for i, want := range []struct {
				traceID  string
				endToEnd bool
			}{
				{traceID: traceIDInsideHalfRate, endToEnd: true},
				{traceID: traceIDOutsideHalfRate, endToEnd: false},
			} {
				if got := traceIDOfRequest(t, requests[i]).String(); got != want.traceID {
					t.Fatalf("request %d: got trace %v, want %v", i, got, want.traceID)
				}
				if got := hasEndToEndHeader(t, requests[i]); got != want.endToEnd {
					t.Fatalf("request %d: got end to end tracing header %v, want %v", i, got, want.endToEnd)
				}
			}
		})
	}
}

func TestBuiltInTracingWithApplicationTracingThatDoesNotSample(t *testing.T) {
	bt := newBuiltInTracingTest(t, true)
	appProvider := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.NeverSample()))
	defer appProvider.Shutdown(context.Background())
	setGlobalTracerProvider(t, appProvider)
	client := bt.newClient(t, ClientConfig{EnableBuiltInTracing: true, BuiltInTracingSamplingRate: 1})
	runQuery(t, context.Background(), client)
	client.Close()

	requests := bt.requests.get("ExecuteStreamingSql")
	if len(requests) != 1 {
		t.Fatalf("got %d ExecuteStreamingSql requests, want 1", len(requests))
	}
	assertNoTraceHeaders(t, requests)
}

func TestBuiltInTracingNoopTracerProviderIsNotApplicationTracing(t *testing.T) {
	setGlobalTracerProvider(t, noop.NewTracerProvider())
	if hasApplicationTracing() {
		t.Fatal("got application tracing for a no-op tracer provider")
	}
	appProvider := sdktrace.NewTracerProvider()
	defer appProvider.Shutdown(context.Background())
	setGlobalTracerProvider(t, appProvider)
	if !hasApplicationTracing() {
		t.Fatal("got no application tracing for an SDK tracer provider")
	}
}

func TestBuiltInTracingSamplingRateMatchesTraceIDRatioBased(t *testing.T) {
	t.Parallel()

	r := rand.New(rand.NewSource(1))
	for _, rate := range []float64{0, 0.01, 0.25, 0.5, 0.99, 1} {
		ratio := sdktrace.TraceIDRatioBased(rate)
		for i := 0; i < 10000; i++ {
			var id trace.TraceID
			r.Read(id[:])
			want := ratio.ShouldSample(sdktrace.SamplingParameters{TraceID: id}).Decision == sdktrace.RecordAndSample
			if got := newTraceIDRatio(rate).contains(id); got != want {
				t.Fatalf("rate %v, trace %v: got %v, want %v", rate, id, got, want)
			}
		}
	}
}

func TestBuiltInTracingSamplerCapsSampledParents(t *testing.T) {
	t.Parallel()

	const rate = 0.25
	sampler := builtInTracingSampler(rate)
	r := rand.New(rand.NewSource(1))
	kept := 0
	for i := 0; i < 1000; i++ {
		var id trace.TraceID
		var spanID trace.SpanID
		r.Read(id[:])
		r.Read(spanID[:])
		for _, remote := range []bool{false, true} {
			for _, sampled := range []bool{false, true} {
				cfg := trace.SpanContextConfig{TraceID: id, SpanID: spanID, Remote: remote}
				if sampled {
					cfg.TraceFlags = trace.FlagsSampled
				}
				ctx := trace.ContextWithSpanContext(context.Background(), trace.NewSpanContext(cfg))
				got := sampler.ShouldSample(sdktrace.SamplingParameters{ParentContext: ctx, TraceID: id}).Decision == sdktrace.RecordAndSample
				want := sampled && newTraceIDRatio(rate).contains(id)
				if got != want {
					t.Fatalf("remote %v, sampled parent %v, trace %v: got %v, want %v", remote, sampled, id, got, want)
				}
				if got && remote {
					kept++
				}
			}
		}
	}
	if kept == 0 || kept == 1000 {
		t.Fatalf("kept %d of 1000 sampled parents, want some but not all", kept)
	}
}

func TestBuiltInTracingNestedSpansStayComplete(t *testing.T) {
	bt := newBuiltInTracingTest(t, true)
	client := bt.newClient(t, ClientConfig{EnableBuiltInTracing: true, BuiltInTracingSamplingRate: 0.5})
	update := NewStatement(stestutil.UpdateBarSetFoo)
	for _, traceID := range []string{traceIDInsideHalfRate, traceIDOutsideHalfRate} {
		if _, err := client.ReadWriteTransaction(withRemoteParent(t, traceID), func(ctx context.Context, tx *ReadWriteTransaction) error {
			_, err := tx.Update(ctx, update)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	client.Close()

	spansPerTrace := make(map[string]map[string]bool)
	for _, s := range bt.factory.exporter(t, 0).getSpans() {
		id := s.SpanContext().TraceID().String()
		if spansPerTrace[id] == nil {
			spansPerTrace[id] = make(map[string]bool)
		}
		spansPerTrace[id][s.Name()] = true
	}
	inside := spansPerTrace[traceIDInsideHalfRate]
	if !inside[prependPackageName("ReadWriteTransaction")] || !inside[prependPackageName("Update")] {
		t.Fatalf("got spans %v for the trace inside the sampling rate, want the ReadWriteTransaction and Update spans", inside)
	}
	if outside := spansPerTrace[traceIDOutsideHalfRate]; len(outside) != 0 {
		t.Fatalf("got spans %v for the trace outside the sampling rate, want none", outside)
	}
}

// newTestBuiltInTracing returns a built-in tracing setup that exports to
// exporter, and the number of times that its connection was closed.
func newTestBuiltInTracing(exporter sdktrace.SpanExporter) (*builtInTracing, *atomic.Int32) {
	var closed atomic.Int32
	bt := &builtInTracing{
		provider: newBuiltInTracingProvider(exporter, log.New(&syncBuffer{}, "", 0), 1, "my-project"),
		closeConn: func() error {
			closed.Add(1)
			return nil
		},
	}
	bt.tracer = bt.provider.Tracer(defaultTracerName)
	return bt, &closed
}

func TestBuiltInTracingShutdownWaitsAtMostTheTimeout(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		timeout time.Duration
	}{
		{name: "Close", timeout: builtInTracingShutdownTimeout},
		{name: "failed client", timeout: builtInTracingFailedClientTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				release := make(chan struct{})
				bt, closed := newTestBuiltInTracing(&recordingSpanExporter{export: func(context.Context) error {
					<-release
					return nil
				}})
				_, span := bt.tracer.Start(context.Background(), "test")
				span.End()

				start := time.Now()
				bt.shutdown(context.Background(), tc.timeout)
				if got := time.Since(start); got != tc.timeout {
					t.Fatalf("shutdown took %v, want %v", got, tc.timeout)
				}
				if got := closed.Load(); got != 1 {
					t.Fatalf("got the connection closed %d times, want 1", got)
				}
				close(release)
			})
		})
	}
}

func TestBuiltInTracingShutdownStopsAtTheDeadlineOfTheContext(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		bt, closed := newTestBuiltInTracing(&recordingSpanExporter{export: func(context.Context) error {
			<-release
			return nil
		}})
		_, span := bt.tracer.Start(context.Background(), "test")
		span.End()
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()

		start := time.Now()
		bt.shutdown(ctx, builtInTracingFailedClientTimeout)
		if got := time.Since(start); got != 100*time.Millisecond {
			t.Fatalf("shutdown took %v, want 100ms", got)
		}
		if got := closed.Load(); got != 1 {
			t.Fatalf("got the connection closed %d times, want 1", got)
		}
		close(release)
	})
}

func TestBuiltInTracingClientsHaveTheirOwnSetup(t *testing.T) {
	bt := newBuiltInTracingTest(t, true)
	config := ClientConfig{EnableBuiltInTracing: true, BuiltInTracingSamplingRate: 1}
	client1 := bt.newClient(t, config)
	client2 := bt.newClient(t, config)
	if got := bt.factory.count(); got != 2 {
		t.Fatalf("got %d exporters, want 2", got)
	}
	client1.Close()
	runQuery(t, context.Background(), client2)
	client2.Close()

	if names := spanNames(bt.factory.exporter(t, 0).getSpans()); names[prependPackageName("Query")] {
		t.Fatalf("got spans %v in the exporter of the first client, want no Query span", names)
	}
	if names := spanNames(bt.factory.exporter(t, 1).getSpans()); !names[prependPackageName("Query")] {
		t.Fatalf("got spans %v in the exporter of the second client, want a Query span", names)
	}
	if got := bt.factory.closed.Load(); got != 2 {
		t.Fatalf("got %d connections closed, want 2", got)
	}
}

func TestBuiltInTracingExporterLogsOncePerFailureRun(t *testing.T) {
	t.Parallel()

	logs := &syncBuffer{}
	var fail atomic.Bool
	exporter := &builtInTracingExporter{
		SpanExporter: &recordingSpanExporter{export: func(context.Context) error {
			if fail.Load() {
				return errors.New("permission denied")
			}
			return nil
		}},
		logger: log.New(logs, "", 0),
	}
	for _, failing := range []bool{true, true, false, true, true} {
		fail.Store(failing)
		if err := exporter.ExportSpans(context.Background(), nil); err != nil {
			t.Fatalf("got error %v, want nil", err)
		}
	}
	if got := strings.Count(logs.String(), "Built-in tracing failed to export spans: permission denied."); got != 2 {
		t.Fatalf("got %d log lines, want 2, logs: %q", got, logs.String())
	}
}

func TestBuiltInTracingExporterLogsTheFirstWarning(t *testing.T) {
	t.Parallel()

	logs := &syncBuffer{}
	exporter := &builtInTracingExporter{
		SpanExporter: &recordingSpanExporter{export: func(context.Context) error {
			return fmt.Errorf("traces export: %w", partialSuccessWarning("too old"))
		}},
		logger: log.New(logs, "", 0),
	}
	exporter.failing.Store(true)
	for i := 0; i < 2; i++ {
		if err := exporter.ExportSpans(context.Background(), nil); err != nil {
			t.Fatalf("got error %v, want nil", err)
		}
	}
	if got := strings.Count(logs.String(), "Built-in tracing exported spans, and the Telemetry API returned a warning: too old"); got != 1 {
		t.Fatalf("got %d warning lines, want 1, logs: %q", got, logs.String())
	}
	if strings.Contains(logs.String(), "failed to export") {
		t.Fatalf("got a failure line for a warning, logs: %q", logs.String())
	}
	if exporter.failing.Load() {
		t.Fatal("a warning did not end the series of failed exports")
	}
}

// fakeTraceService is a fake Telemetry API that decodes the requests itself,
// so that the tests do not need the generated OTLP gRPC service.
type fakeTraceService struct {
	mu       sync.Mutex
	requests [][]*tracepb.ResourceSpans
	md       []metadata.MD
	errs     []error
	response []byte
	// requested, if set, receives a value for each request.
	requested chan struct{}
}

func (s *fakeTraceService) handle(_ any, stream grpc.ServerStream) error {
	method, _ := grpc.MethodFromServerStream(stream)
	if method != traceServiceExportMethod {
		return status.Errorf(codes.Unimplemented, "unknown method %s", method)
	}
	var req []byte
	if err := stream.RecvMsg(&req); err != nil {
		return err
	}
	spans, err := unmarshalExportTraceServiceRequest(req)
	if err != nil {
		return status.Error(codes.InvalidArgument, err.Error())
	}
	md, _ := metadata.FromIncomingContext(stream.Context())
	s.mu.Lock()
	s.requests = append(s.requests, spans)
	s.md = append(s.md, md)
	if s.requested != nil {
		select {
		case s.requested <- struct{}{}:
		default:
		}
	}
	var respErr error
	if len(s.errs) > 0 {
		respErr, s.errs = s.errs[0], s.errs[1:]
	}
	resp := append([]byte{}, s.response...)
	s.mu.Unlock()
	if respErr != nil {
		return respErr
	}
	return stream.SendMsg(resp)
}

func (s *fakeTraceService) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.requests)
}

func unmarshalExportTraceServiceRequest(b []byte) ([]*tracepb.ResourceSpans, error) {
	var spans []*tracepb.ResourceSpans
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 || num != 1 || typ != protowire.BytesType {
			return nil, errors.New("invalid ExportTraceServiceRequest")
		}
		b = b[n:]
		v, n := protowire.ConsumeBytes(b)
		if n < 0 {
			return nil, errors.New("invalid ExportTraceServiceRequest")
		}
		b = b[n:]
		rs := &tracepb.ResourceSpans{}
		if err := proto.Unmarshal(v, rs); err != nil {
			return nil, err
		}
		spans = append(spans, rs)
	}
	return spans, nil
}

// startFakeTelemetryAPI starts a fake Telemetry API and returns its address.
func startFakeTelemetryAPI(t *testing.T) (*fakeTraceService, string) {
	t.Helper()

	service := &fakeTraceService{}
	server := grpc.NewServer(grpc.UnknownServiceHandler(service.handle), grpc.ForceServerCodec(rawProtoCodec{}))
	lis, err := net.Listen("tcp", "localhost:0")
	if err != nil {
		t.Fatal(err)
	}
	go server.Serve(lis)
	t.Cleanup(server.Stop)
	return service, lis.Addr().String()
}

func testBackoff() gax.Backoff {
	return gax.Backoff{Initial: time.Millisecond, Max: time.Millisecond}
}

func testCredentialsOptions(universeDomain string) []option.ClientOption {
	creds := &google.Credentials{
		ProjectID:   "[PROJECT]",
		TokenSource: oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "test-token"}),
	}
	if universeDomain != "" {
		creds.UniverseDomainProvider = func() (string, error) { return universeDomain, nil }
	}
	return []option.ClientOption{
		option.WithCredentials(creds),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())),
	}
}

func TestBuiltInTracingExporterUsesCredentialsOfTheClient(t *testing.T) {
	t.Parallel()

	service, addr := startFakeTelemetryAPI(t)
	exporter, closeConn, err := createBuiltInTracingExporter(context.Background(), addr, testBackoff(), testCredentialsOptions("")...)
	if err != nil {
		t.Fatal(err)
	}
	defer closeConn()
	if err := exporter.ExportSpans(context.Background(), tracetest.SpanStubs{{Name: "test"}}.Snapshots()); err != nil {
		t.Fatal(err)
	}
	if got := service.count(); got != 1 {
		t.Fatalf("got %d export requests, want 1", got)
	}
	if got := service.md[0].Get("authorization"); len(got) != 1 || got[0] != "Bearer test-token" {
		t.Fatalf("got authorization %v, want the token of the client", got)
	}
	if got := service.md[0].Get("content-type"); len(got) != 1 || got[0] != "application/grpc" {
		t.Fatalf("got content-type %v, want application/grpc", got)
	}
}

func TestBuiltInTracingExporterRejectsCredentialsOfAnotherUniverse(t *testing.T) {
	t.Parallel()

	service, addr := startFakeTelemetryAPI(t)
	exporter, closeConn, err := createBuiltInTracingExporter(context.Background(), addr, testBackoff(), testCredentialsOptions("example-tpc.goog")...)
	if err != nil {
		t.Fatal(err)
	}
	defer closeConn()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	err = exporter.ExportSpans(ctx, tracetest.SpanStubs{{Name: "test"}}.Snapshots())
	if err == nil || !strings.Contains(err.Error(), "universe domain") {
		t.Fatalf("got error %v, want a universe domain error", err)
	}
	if got := service.count(); got != 0 {
		t.Fatalf("got %d export requests, want 0", got)
	}
}

func TestBuiltInTracingClientWithCredentialsOfAnotherUniverse(t *testing.T) {
	bt := newBuiltInTracingTest(t, true)
	bt.opts = append([]option.ClientOption{option.WithEndpoint(bt.server.ServerAddress)}, testCredentialsOptions("example-tpc.goog")...)
	for i := 0; i < 2; i++ {
		client := bt.newClient(t, ClientConfig{EnableBuiltInTracing: true, BuiltInTracingSamplingRate: 1})
		if err := client.Single().Query(context.Background(), NewStatement(stestutil.SelectFooFromBar)).Do(func(*Row) error { return nil }); err == nil {
			t.Fatal("got no error for credentials of another universe domain")
		}
		client.Close()
	}

	if got := bt.factory.count(); got != 0 {
		t.Fatalf("got %d exporters, want 0", got)
	}
	if got := len(bt.requests.get("ExecuteStreamingSql")); got != 0 {
		t.Fatalf("got %d ExecuteStreamingSql requests, want 0", got)
	}
	if got := strings.Count(bt.logs.String(), "Built-in tracing is enabled, but it is not used with credentials of another universe domain."); got != 1 {
		t.Fatalf("got %d log lines, want 1, logs: %q", got, bt.logs.String())
	}
}

func testServiceAccountJSON(t *testing.T, universeDomain string) []byte {
	t.Helper()

	key, err := rsa.GenerateKey(crand.Reader, 1024)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	file := map[string]string{
		"type":           "service_account",
		"project_id":     "[PROJECT]",
		"private_key_id": "test",
		"private_key":    string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})),
		"client_email":   "test@example.iam.gserviceaccount.com",
		"token_uri":      "https://localhost:1/token",
	}
	if universeDomain != "" {
		file["universe_domain"] = universeDomain
	}
	b, err := json.Marshal(file)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestBuiltInTracingCredentialsNotUsedReason(t *testing.T) {
	var universeDomainRequests atomic.Int32
	tokenCredentials := func(token *oauth2.Token, tokenErr error, universeDomain string, universeDomainErr error) option.ClientOption {
		return option.WithCredentials(&google.Credentials{
			TokenSource: tokenSourceFunc(func() (*oauth2.Token, error) { return token, tokenErr }),
			UniverseDomainProvider: func() (string, error) {
				universeDomainRequests.Add(1)
				return universeDomain, universeDomainErr
			},
		})
	}
	token := &oauth2.Token{AccessToken: "test-token"}
	computeToken := token.WithExtra(map[string]any{"oauth2.google.tokenSource": "compute-metadata"})

	for _, tc := range []struct {
		name                   string
		opts                   []option.ClientOption
		noDefaultCredentials   bool
		want                   string
		wantUniverseDomainRead bool
	}{
		{name: "googleapis.com", opts: []option.ClientOption{tokenCredentials(token, nil, "googleapis.com", nil)}, want: "", wantUniverseDomainRead: true},
		{name: "another universe", opts: []option.ClientOption{tokenCredentials(token, nil, "example-tpc.goog", nil)}, want: "credentials of another universe domain", wantUniverseDomainRead: true},
		{name: "unknown universe", opts: []option.ClientOption{tokenCredentials(token, nil, "", errors.New("test error"))}, want: "credentials of an unknown universe domain", wantUniverseDomainRead: true},
		{name: "no token is fetched", opts: []option.ClientOption{tokenCredentials(nil, errors.New("test error"), "googleapis.com", nil)}, want: "", wantUniverseDomainRead: true},
		{name: "compute engine of another universe", opts: []option.ClientOption{tokenCredentials(computeToken, nil, "example-tpc.goog", nil)}, want: "credentials of another universe domain", wantUniverseDomainRead: true},
		{name: "compute engine", opts: []option.ClientOption{tokenCredentials(computeToken, nil, "googleapis.com", nil)}, want: "", wantUniverseDomainRead: true},
		{name: "service account", opts: []option.ClientOption{option.WithAuthCredentialsJSON(option.ServiceAccount, testServiceAccountJSON(t, ""))}, want: ""},
		{name: "service account of another universe", opts: []option.ClientOption{option.WithAuthCredentialsJSON(option.ServiceAccount, testServiceAccountJSON(t, "example-tpc.goog"))}, want: "credentials of another universe domain"},
		{name: "API key", opts: []option.ClientOption{option.WithAPIKey("test-key")}, noDefaultCredentials: true, want: "an API key"},
		{name: "missing credentials file", opts: []option.ClientOption{option.WithAuthCredentialsFile(option.ServiceAccount, "/nonexistent/credentials.json")}, want: "credentials of an unknown universe domain"},
		{name: "no default credentials", noDefaultCredentials: true, want: "credentials of an unknown universe domain"},
		{name: "without authentication", opts: []option.ClientOption{option.WithoutAuthentication()}, want: "credentials of an unknown universe domain"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.noDefaultCredentials {
				t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", t.TempDir()+"/missing.json")
			}
			universeDomainRequests.Store(0)
			if got := testCredentialsNotUsedReason(t, tc.opts); got != tc.want {
				t.Fatalf("got reason %q, want %q", got, tc.want)
			}
			if got := universeDomainRequests.Load() > 0; got != tc.wantUniverseDomainRead {
				t.Fatalf("got universe domain read %v, want %v", got, tc.wantUniverseDomainRead)
			}
		})
	}
}

type tokenSourceFunc func() (*oauth2.Token, error)

func (f tokenSourceFunc) Token() (*oauth2.Token, error) {
	return f()
}

func assertNoTraceHeaders(t *testing.T, requests []recordedRequest) {
	t.Helper()

	if len(requests) == 0 {
		t.Fatal("got no requests to check")
	}
	for _, req := range requests {
		if len(req.md.Get("traceparent")) > 0 || len(req.md.Get(endToEndTracingHeader)) > 0 {
			t.Fatalf("%s: got traceparent %v and end to end tracing header %v, want neither", req.method, req.md.Get("traceparent"), req.md.Get(endToEndTracingHeader))
		}
	}
}

func TestBuiltInTracingClientSkipCases(t *testing.T) {
	for _, tc := range []struct {
		name    string
		setup   func(t *testing.T, bt *builtInTracingTest) *Client
		reason  string
		noQuery bool
	}{
		{
			name: "emulator",
			setup: func(t *testing.T, bt *builtInTracingTest) *Client {
				t.Setenv("SPANNER_EMULATOR_HOST", bt.server.ServerAddress)
				bt.opts = nil
				return bt.newClient(t, ClientConfig{EnableBuiltInTracing: true})
			},
			reason: "the emulator",
		},
		{
			name: "without credentials",
			setup: func(t *testing.T, bt *builtInTracingTest) *Client {
				bt.opts = bt.unauthOpts
				return bt.newClient(t, ClientConfig{EnableBuiltInTracing: true})
			},
			reason: "a client without credentials",
		},
		{
			name: "omni",
			setup: func(t *testing.T, bt *builtInTracingTest) *Client {
				bt.opts = []option.ClientOption{option.WithEndpoint(bt.server.ServerAddress)}
				return bt.newClient(t, ClientConfig{EnableBuiltInTracing: true, Type: OMNI, UsePlainText: true})
			},
			reason: "Spanner Omni",
		},
		{
			name: "universe domain",
			setup: func(t *testing.T, bt *builtInTracingTest) *Client {
				bt.opts = append(bt.opts, option.WithUniverseDomain("example-tpc.goog"))
				return bt.newClient(t, ClientConfig{EnableBuiltInTracing: true})
			},
			reason:  "universe domain example-tpc.goog",
			noQuery: true,
		},
		{
			name: "multi-endpoint client",
			setup: func(t *testing.T, bt *builtInTracingTest) *Client {
				gmeCfg := &grpcgcp.GCPMultiEndpointOptions{
					MultiEndpoints: map[string]*multiendpoint.MultiEndpointOptions{
						"default": {Endpoints: []string{bt.server.ServerAddress}},
					},
					Default: "default",
				}
				config := ClientConfig{EnableBuiltInTracing: true, Logger: log.New(bt.logs, "", 0)}
				client, _, err := NewMultiEndpointClientWithConfig(context.Background(), builtInTracingTestDatabase, config, gmeCfg, bt.clientOptions()...)
				if err != nil {
					t.Fatal(err)
				}
				return client
			},
			reason: "a multi-endpoint client",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bt := newBuiltInTracingTest(t, true)
			client := tc.setup(t, bt)
			if !tc.noQuery {
				runQuery(t, context.Background(), client)
			}
			client.Close()

			if got := bt.factory.count(); got != 0 {
				t.Fatalf("got %d exporters, want 0", got)
			}
			if want := "Built-in tracing is enabled, but it is not used with " + tc.reason + "."; strings.Count(bt.logs.String(), want) != 1 {
				t.Fatalf("got logs %q, want one line %q", bt.logs.String(), want)
			}
			if !tc.noQuery {
				assertNoTraceHeaders(t, bt.requests.get("ExecuteStreamingSql"))
			}
		})
	}
}

func TestBuiltInTracingSkipChecksOnlyReadCredentialsWhenNeeded(t *testing.T) {
	builtInTracingLoggedMessages.Clear()
	t.Cleanup(builtInTracingLoggedMessages.Clear)
	var reads atomic.Int32
	creds := option.WithCredentials(&google.Credentials{
		TokenSource: oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "test-token"}),
		UniverseDomainProvider: func() (string, error) {
			reads.Add(1)
			return "example-tpc.goog", nil
		},
	})
	config := ClientConfig{EnableBuiltInTracing: true, Logger: log.New(&syncBuffer{}, "", 0)}
	bt, err := newBuiltInTracing(context.Background(), config, false, builtInTracingTestDatabase,
		[]option.ClientOption{creds, option.WithEndpoint("localhost:9010")})
	if err != nil || bt != nil {
		t.Fatalf("got setup %v and error %v, want neither", bt, err)
	}
	if got := reads.Load(); got != 0 {
		t.Fatalf("got %d universe domain reads, want 0", got)
	}
}

func TestBuiltInTracingInvalidClientCertificateConfig(t *testing.T) {
	bt := newBuiltInTracingTest(t, true)
	config := filepath.Join(t.TempDir(), "certificate_config.json")
	if err := os.WriteFile(config, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOOGLE_API_USE_CLIENT_CERTIFICATE", "true")
	t.Setenv("GOOGLE_API_CERTIFICATE_CONFIG", config)

	if _, err := testNotUsedReason(t, ClientConfig{}, false, nil); err == nil {
		t.Fatal("got no error for an invalid client certificate configuration")
	}
	_, err := NewClientWithConfig(context.Background(), builtInTracingTestDatabase, ClientConfig{EnableBuiltInTracing: true}, bt.opts...)
	if err == nil {
		t.Fatal("got no error from NewClient for an invalid client certificate configuration")
	}
	if got := bt.factory.count(); got != 0 {
		t.Fatalf("got %d exporters, want 0", got)
	}
}

type errorMeterProvider struct{ metricnoop.MeterProvider }

type errorMeter struct{ metricnoop.Meter }

func (errorMeterProvider) Meter(string, ...otelmetric.MeterOption) otelmetric.Meter {
	return errorMeter{}
}

func (errorMeter) Int64Counter(string, ...otelmetric.Int64CounterOption) (otelmetric.Int64Counter, error) {
	return nil, errors.New("test error")
}

func (errorMeter) Int64UpDownCounter(string, ...otelmetric.Int64UpDownCounterOption) (otelmetric.Int64UpDownCounter, error) {
	return nil, errors.New("test error")
}

func (errorMeter) Float64Histogram(string, ...otelmetric.Float64HistogramOption) (otelmetric.Float64Histogram, error) {
	return nil, errors.New("test error")
}

func TestBuiltInTracingIsShutDownWhenNewClientFails(t *testing.T) {
	bt := newBuiltInTracingTest(t, true)
	config := ClientConfig{EnableBuiltInTracing: true, ClientMetricsProvider: errorMeterProvider{}}
	if _, err := NewClientWithConfig(context.Background(), builtInTracingTestDatabase, config, bt.clientOptions()...); err == nil {
		t.Fatal("got no error from NewClient")
	}
	if got := bt.factory.count(); got != 1 {
		t.Fatalf("got %d exporters, want 1", got)
	}
	if !bt.factory.exporter(t, 0).isShutdown() || bt.factory.closed.Load() != 1 {
		t.Fatalf("got exporter shut down %v, connection closed %d times, want true and 1", bt.factory.exporter(t, 0).isShutdown(), bt.factory.closed.Load())
	}
}

func TestBuiltInTracingCloseTwice(t *testing.T) {
	bt := newBuiltInTracingTest(t, true)
	client := bt.newClient(t, ClientConfig{EnableBuiltInTracing: true})
	client.Close()
	client.Close()
	if got := bt.factory.closed.Load(); got != 1 {
		t.Fatalf("got the connection closed %d times, want 1", got)
	}
}

func TestBuiltInTracingExporterWithoutCloseFunction(t *testing.T) {
	bt := newBuiltInTracingTest(t, true)
	exporter := &recordingSpanExporter{}
	bt.testOpt.newExporter = func(context.Context, ...option.ClientOption) (sdktrace.SpanExporter, func() error, error) {
		return exporter, nil, nil
	}
	client := bt.newClient(t, ClientConfig{EnableBuiltInTracing: true, BuiltInTracingSamplingRate: 1})
	runQuery(t, context.Background(), client)
	client.Close()
	if !exporter.isShutdown() || len(exporter.getSpans()) == 0 {
		t.Fatalf("got exporter shut down %v with %d spans, want shut down with spans", exporter.isShutdown(), len(exporter.getSpans()))
	}
}

func TestBuiltInTracingClientOptionsLog(t *testing.T) {
	for _, tc := range []struct {
		name           string
		config         ClientConfig
		appTracing     bool
		allowEndpoint  bool
		wantLogContain string
	}{
		{name: "in use", config: ClientConfig{EnableBuiltInTracing: true, BuiltInTracingSamplingRate: 0.5}, allowEndpoint: true, wantLogContain: "Built-in tracing enabled: true (sampling rate 0.5)\n"},
		{name: "off", config: ClientConfig{}, allowEndpoint: true, wantLogContain: "Built-in tracing enabled: false\n"},
		{name: "not used", config: ClientConfig{EnableBuiltInTracing: true}, wantLogContain: "Built-in tracing enabled: false\n"},
		{name: "application tracing", config: ClientConfig{EnableBuiltInTracing: true, BuiltInTracingSamplingRate: 0.5}, appTracing: true, allowEndpoint: true, wantLogContain: "Built-in tracing enabled: true (using the application's tracer provider, sampling rate 0.5)\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bt := newBuiltInTracingTest(t, tc.allowEndpoint)
			t.Setenv("GOOGLE_CLOUD_SPANNER_ENABLE_LOG_CLIENT_OPTIONS", "true")
			if tc.appTracing {
				appProvider := sdktrace.NewTracerProvider()
				defer appProvider.Shutdown(context.Background())
				setGlobalTracerProvider(t, appProvider)
			}
			bt.newClient(t, tc.config).Close()
			if !strings.Contains(bt.logs.String(), tc.wantLogContain) {
				t.Fatalf("got logs %q, want %q", bt.logs.String(), tc.wantLogContain)
			}
		})
	}
}

func TestBuiltInTracingWithApplicationTracingAndSkipReason(t *testing.T) {
	bt := newBuiltInTracingTest(t, false)
	appProvider := sdktrace.NewTracerProvider()
	defer appProvider.Shutdown(context.Background())
	setGlobalTracerProvider(t, appProvider)
	client := bt.newClient(t, ClientConfig{EnableBuiltInTracing: true, BuiltInTracingSamplingRate: 1})
	runQuery(t, context.Background(), client)
	client.Close()

	assertNoTraceHeaders(t, bt.requests.get("ExecuteStreamingSql"))
	if strings.Contains(bt.logs.String(), "global OpenTelemetry tracer provider") || !strings.Contains(bt.logs.String(), "a custom endpoint") {
		t.Fatalf("got logs %q, want only the custom endpoint reason", bt.logs.String())
	}
}

func TestBuiltInTracingWithApplicationTracingAndOldSwitch(t *testing.T) {
	bt := newBuiltInTracingTest(t, true)
	appProvider := sdktrace.NewTracerProvider()
	defer appProvider.Shutdown(context.Background())
	setGlobalTracerProvider(t, appProvider)
	t.Setenv("SPANNER_ENABLE_END_TO_END_TRACING", "true")
	t.Setenv(builtInTracingSamplingRateEnvVar, "0")
	client := bt.newClient(t, ClientConfig{EnableBuiltInTracing: true})
	for i := 0; i < 5; i++ {
		runQuery(t, context.Background(), client)
	}
	client.Close()

	requests := bt.requests.get("ExecuteStreamingSql")
	if len(requests) != 5 {
		t.Fatalf("got %d ExecuteStreamingSql requests, want 5", len(requests))
	}
	for _, req := range requests {
		traceIDOfRequest(t, req)
		if !hasEndToEndHeader(t, req) {
			t.Fatal("missing end to end tracing header")
		}
	}
}

func TestBuiltInTracingApplicationTracingRegisteredAfterClientCreation(t *testing.T) {
	bt := newBuiltInTracingTest(t, true)
	client := bt.newClient(t, ClientConfig{EnableBuiltInTracing: true, BuiltInTracingSamplingRate: 1})
	appExporter := tracetest.NewInMemoryExporter()
	appProvider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(appExporter))
	defer appProvider.Shutdown(context.Background())
	setGlobalTracerProvider(t, appProvider)
	runQuery(t, context.Background(), client)
	client.Close()

	if !spanNames(bt.factory.exporter(t, 0).getSpans())[prependPackageName("Query")] {
		t.Fatal("the client did not keep using built-in tracing")
	}
	if names := spanNames(appExporter.GetSpans().Snapshots()); names[prependPackageName("Query")] {
		t.Fatalf("got Spanner spans %v in the tracer provider of the application", names)
	}
}

func TestBuiltInTracingUnaryRequestsHaveHeaders(t *testing.T) {
	bt := newBuiltInTracingTest(t, true)
	client := bt.newClient(t, ClientConfig{EnableBuiltInTracing: true, BuiltInTracingSamplingRate: 1})
	if _, err := client.ReadWriteTransaction(context.Background(), func(ctx context.Context, tx *ReadWriteTransaction) error {
		_, err := tx.Update(ctx, NewStatement(stestutil.UpdateBarSetFoo))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	client.Close()

	for _, method := range []string{"ExecuteSql", "Commit"} {
		requests := bt.requests.get(method)
		if len(requests) == 0 {
			t.Fatalf("got no %s requests", method)
		}
		for _, req := range requests {
			traceIDOfRequest(t, req)
			if !hasEndToEndHeader(t, req) {
				t.Fatalf("%s: missing end to end tracing header", method)
			}
			if got := req.md.Get(resourcePrefixHeader); len(got) != 1 || got[0] != builtInTracingTestDatabase {
				t.Fatalf("%s: got resource prefix header %v, want the database", method, got)
			}
		}
	}
}

func testSpanContext(sampled bool, state trace.TraceState) trace.SpanContext {
	traceID, _ := trace.TraceIDFromHex("0102030405060708090a0b0c0d0e0f10")
	spanID, _ := trace.SpanIDFromHex("0102030405060708")
	cfg := trace.SpanContextConfig{TraceID: traceID, SpanID: spanID, TraceState: state}
	if sampled {
		cfg.TraceFlags = trace.FlagsSampled
	}
	return trace.NewSpanContext(cfg)
}

func TestBuiltInTracingHeaderStepWithoutSpan(t *testing.T) {
	t.Parallel()

	ctx := metadata.NewOutgoingContext(context.Background(), metadata.Pairs("a", "1"))
	h := &builtInTracingHeaders{ratio: newTraceIDRatio(1)}
	if got := h.withHeaders(ctx); got != ctx {
		t.Fatal("got a new context for a request without a span")
	}
}

func TestBuiltInTracingHeaderStepKeepsExistingHeaders(t *testing.T) {
	t.Parallel()

	original := metadata.Pairs("a", "1", "traceparent", "old")
	ctx := trace.ContextWithSpanContext(metadata.NewOutgoingContext(context.Background(), original), testSpanContext(true, trace.TraceState{}))
	ctx = metadata.AppendToOutgoingContext(ctx, "b", "2")
	md, _ := metadata.FromOutgoingContext((&builtInTracingHeaders{ratio: newTraceIDRatio(1)}).withHeaders(ctx))
	if got := md.Get("a"); len(got) != 1 || got[0] != "1" {
		t.Fatalf("got a = %v", got)
	}
	if got := md.Get("b"); len(got) != 1 || got[0] != "2" {
		t.Fatalf("got b = %v", got)
	}
	if got := md.Get("traceparent"); len(got) != 1 || got[0] != "00-0102030405060708090a0b0c0d0e0f10-0102030405060708-01" {
		t.Fatalf("got traceparent %v", got)
	}
	if got := original.Get("traceparent"); len(got) != 1 || got[0] != "old" {
		t.Fatalf("the original headers were modified: %v", original)
	}
}

func TestBuiltInTracingCarrier(t *testing.T) {
	t.Parallel()

	var c builtInTracingCarrier
	for _, k := range []string{"a", "b", "c", "d"} {
		c.Set(k, k+"-value")
	}
	if got, want := c.Keys(), []string{"a", "b", "c"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("keys mismatch\n Got: %v\nWant: %v", got, want)
	}
	if got := c.Get("b"); got != "b-value" {
		t.Fatalf("got %q for b, want b-value", got)
	}
	if got := c.Get("d"); got != "" {
		t.Fatalf("got %q for a header that did not fit, want empty", got)
	}
}

func TestBuiltInTracingHeaderStepTraceState(t *testing.T) {
	t.Parallel()

	traceState, _ := trace.ParseTraceState("vendor=value")
	ctx := trace.ContextWithSpanContext(context.Background(), testSpanContext(true, traceState))
	md, _ := metadata.FromOutgoingContext((&builtInTracingHeaders{ratio: newTraceIDRatio(1)}).withHeaders(ctx))
	if got := md.Get("tracestate"); len(got) != 1 || got[0] != "vendor=value" {
		t.Fatalf("got tracestate %v", got)
	}
}

func TestBuiltInTracingHeaderStepEndToEndHeader(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name            string
		sampled         bool
		rate            float64
		alwaysEndToEnd  bool
		existing        []string
		want            []string
		wantTraceparent bool
	}{
		{name: "sampled within rate", sampled: true, rate: 1, want: []string{"true"}, wantTraceparent: true},
		{name: "sampled outside rate", sampled: true, rate: 0, wantTraceparent: true},
		{name: "not sampled", sampled: false, rate: 1},
		{name: "old switch keeps its header", sampled: false, rate: 0, alwaysEndToEnd: true, existing: []string{endToEndTracingHeader, "true"}, want: []string{"true"}, wantTraceparent: true},
		{name: "old switch header is not duplicated", sampled: true, rate: 1, alwaysEndToEnd: true, existing: []string{endToEndTracingHeader, "true"}, want: []string{"true"}, wantTraceparent: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctx := trace.ContextWithSpanContext(metadata.NewOutgoingContext(context.Background(), metadata.Pairs(tc.existing...)), testSpanContext(tc.sampled, trace.TraceState{}))
			md, _ := metadata.FromOutgoingContext((&builtInTracingHeaders{ratio: newTraceIDRatio(tc.rate), alwaysEndToEnd: tc.alwaysEndToEnd}).withHeaders(ctx))
			if got := md.Get(endToEndTracingHeader); strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("got end to end tracing header %v, want %v", got, tc.want)
			}
			wantTraceparents := 0
			if tc.wantTraceparent {
				wantTraceparents = 1
			}
			if got := len(md.Get("traceparent")); got != wantTraceparents {
				t.Fatalf("got %d traceparent values, want %d", got, wantTraceparents)
			}
		})
	}
}

func TestBuiltInTracingSamplingRateBoundary(t *testing.T) {
	t.Parallel()

	const rate = 0.5
	ratio := sdktrace.TraceIDRatioBased(rate)
	for _, tc := range []struct {
		low  uint64
		want bool
	}{
		{low: 0, want: true},
		{low: (1<<62 - 1) << 1, want: true},
		{low: (1<<62-1)<<1 | 1, want: true},
		{low: 1 << 63, want: false},
		{low: math.MaxUint64, want: false},
	} {
		var id trace.TraceID
		for i := 0; i < 8; i++ {
			id[15-i] = byte(tc.low >> (8 * i))
		}
		if got := newTraceIDRatio(rate).contains(id); got != tc.want {
			t.Fatalf("trace %v: got %v, want %v", id, got, tc.want)
		}
		if sdk := ratio.ShouldSample(sdktrace.SamplingParameters{TraceID: id}).Decision == sdktrace.RecordAndSample; sdk != tc.want {
			t.Fatalf("trace %v: the SDK sampler decided %v, want %v", id, sdk, tc.want)
		}
	}
}

func TestBuiltInTracingSamplerExtremes(t *testing.T) {
	t.Parallel()

	r := rand.New(rand.NewSource(1))
	for i := 0; i < 100; i++ {
		var id trace.TraceID
		var spanID trace.SpanID
		r.Read(id[:])
		r.Read(spanID[:])
		if builtInTracingSampler(0).ShouldSample(sdktrace.SamplingParameters{ParentContext: context.Background(), TraceID: id}).Decision == sdktrace.RecordAndSample {
			t.Fatal("rate 0 sampled a span")
		}
		if builtInTracingSampler(1).ShouldSample(sdktrace.SamplingParameters{ParentContext: context.Background(), TraceID: id}).Decision != sdktrace.RecordAndSample {
			t.Fatal("rate 1 did not sample a span")
		}
		unsampledParent := trace.ContextWithSpanContext(context.Background(), trace.NewSpanContext(trace.SpanContextConfig{TraceID: id, SpanID: spanID}))
		if builtInTracingSampler(1).ShouldSample(sdktrace.SamplingParameters{ParentContext: unsampledParent, TraceID: id}).Decision == sdktrace.RecordAndSample {
			t.Fatal("rate 1 sampled a span with an unsampled parent")
		}
	}
}

func TestBuiltInTracingResource(t *testing.T) {
	attrs := func(t *testing.T, res interface{ Attributes() []attribute.KeyValue }) map[attribute.Key]string {
		t.Helper()
		m := make(map[attribute.Key]string)
		for _, kv := range res.Attributes() {
			m[kv.Key] = kv.Value.Emit()
		}
		return m
	}
	defaults := attrs(t, resource.Default())
	for _, serviceName := range []string{"", "resource-test-service"} {
		t.Run("service name "+serviceName, func(t *testing.T) {
			t.Setenv("OTEL_SERVICE_NAME", serviceName)

			got := attrs(t, builtInTracingResource("my-project"))
			want := make(map[attribute.Key]string)
			for k, v := range defaults {
				want[k] = v
			}
			want["gcp.project_id"] = "my-project"
			if serviceName != "" {
				want["service.name"] = serviceName
			}
			if len(got) != len(want) {
				t.Fatalf("got resource %v, want %v", got, want)
			}
			for k, v := range want {
				if got[k] != v {
					t.Fatalf("got resource %v, want %v", got, want)
				}
			}
		})
	}
	if got := builtInTracingResource("my-project").SchemaURL(); got != resource.Default().SchemaURL() {
		t.Fatalf("got schema URL %q, want %q", got, resource.Default().SchemaURL())
	}
}

func TestBuiltInTracingMetricsAreNotChanged(t *testing.T) {
	collect := func(t *testing.T, enabled bool) map[string]int64 {
		t.Helper()
		bt := newBuiltInTracingTest(t, true)
		reader, provider := newTestMeterProvider()
		client := bt.newClient(t, ClientConfig{EnableBuiltInTracing: enabled, BuiltInTracingSamplingRate: 1, DisableNativeMetrics: true, ClientMetricsProvider: provider})
		runQuery(t, context.Background(), client)
		client.Close()
		counts := make(map[string]int64)
		for _, sm := range collectTestMetrics(t, reader).ScopeMetrics {
			for _, m := range sm.Metrics {
				switch data := m.Data.(type) {
				case metricdata.Sum[int64]:
					for _, p := range data.DataPoints {
						counts[m.Name] += p.Value
					}
				case metricdata.Histogram[float64]:
					for _, p := range data.DataPoints {
						counts[m.Name] += int64(p.Count)
					}
				default:
					counts[m.Name] += 0
				}
			}
		}
		return counts
	}
	off := collect(t, false)
	on := collect(t, true)
	if len(off) == 0 {
		t.Fatal("got no metrics")
	}
	if len(on) != len(off) {
		t.Fatalf("got metrics %v with tracing on, %v with tracing off", on, off)
	}
	for name, count := range off {
		if on[name] != count {
			t.Fatalf("metric %q: got %d with tracing on, %d with tracing off", name, on[name], count)
		}
	}
}

func TestBuiltInTracingManyClientsConcurrently(t *testing.T) {
	for _, tc := range []struct {
		name          string
		allowEndpoint bool
	}{
		{name: "in use", allowEndpoint: true},
		{name: "not used", allowEndpoint: false},
	} {
		allowEndpoint := tc.allowEndpoint
		t.Run(tc.name, func(t *testing.T) {
			bt := newBuiltInTracingTest(t, allowEndpoint)
			const clients = 20
			var wg sync.WaitGroup
			for i := 0; i < clients; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					config := ClientConfig{EnableBuiltInTracing: true, BuiltInTracingSamplingRate: 1, Logger: log.New(bt.logs, "", 0)}
					client, err := NewClientWithConfig(context.Background(), builtInTracingTestDatabase, config, bt.clientOptions()...)
					if err != nil {
						t.Error(err)
						return
					}
					if err := client.Single().Query(context.Background(), NewStatement(stestutil.SelectFooFromBar)).Do(func(*Row) error { return nil }); err != nil {
						t.Error(err)
					}
					client.Close()
				}()
			}
			wg.Wait()

			if allowEndpoint {
				if got := bt.factory.count(); got != clients || bt.factory.closed.Load() != clients {
					t.Fatalf("got %d exporters and %d closed connections, want %d", got, bt.factory.closed.Load(), clients)
				}
				for i := 0; i < clients; i++ {
					if !spanNames(bt.factory.exporter(t, i).getSpans())[prependPackageName("Query")] {
						t.Fatalf("exporter %d has no Query span", i)
					}
				}
			} else if got := strings.Count(bt.logs.String(), "it is not used with a custom endpoint"); got != 1 {
				t.Fatalf("got %d log lines, want 1", got)
			}
		})
	}
}

func TestBuiltInTracingBatchOptions(t *testing.T) {
	t.Setenv("OTEL_BSP_SCHEDULE_DELAY", "1")
	t.Setenv("OTEL_BSP_EXPORT_TIMEOUT", "1")
	t.Setenv("OTEL_BSP_MAX_EXPORT_BATCH_SIZE", "1")
	t.Setenv("OTEL_BSP_MAX_QUEUE_SIZE", "1")

	var got sdktrace.BatchSpanProcessorOptions
	for _, opt := range builtInTracingBatchOptions() {
		opt(&got)
	}
	want := sdktrace.BatchSpanProcessorOptions{
		BatchTimeout:       5 * time.Second,
		ExportTimeout:      10 * time.Second,
		MaxExportBatchSize: 512,
		MaxQueueSize:       2048,
	}
	if got != want {
		t.Fatalf("got batch options %+v, want %+v", got, want)
	}
}

func TestBuiltInTracingProviderUsesTheBatchTimeout(t *testing.T) {
	t.Setenv("OTEL_BSP_SCHEDULE_DELAY", "1")

	synctest.Test(t, func(t *testing.T) {
		exporter := &recordingSpanExporter{}
		bt, _ := newTestBuiltInTracing(exporter)
		_, span := bt.tracer.Start(context.Background(), "test")
		span.End()

		time.Sleep(builtInTracingBatchTimeout - time.Millisecond) // SLEEP-WAIVER: synctest.Test fake clock
		synctest.Wait()
		if got := len(exporter.getSpans()); got != 0 {
			t.Fatalf("got %d spans before the batch timeout, want 0", got)
		}
		time.Sleep(time.Millisecond) // SLEEP-WAIVER: synctest.Test fake clock
		synctest.Wait()
		if got := len(exporter.getSpans()); got != 1 {
			t.Fatalf("got %d spans after the batch timeout, want 1", got)
		}
		bt.shutdown(context.Background(), builtInTracingShutdownTimeout)
	})
}

func exportTestSpan(t *testing.T, ctx context.Context, addr string, opts ...option.ClientOption) error {
	t.Helper()

	exporter, closeConn, err := createBuiltInTracingExporter(context.Background(), addr, testBackoff(), opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer closeConn()
	return exporter.ExportSpans(ctx, tracetest.SpanStubs{{Name: "test"}}.Snapshots())
}

func TestBuiltInTracingExporterRetriesUnavailable(t *testing.T) {
	t.Parallel()

	service, addr := startFakeTelemetryAPI(t)
	service.errs = []error{status.Error(codes.Unavailable, "test")}
	if err := exportTestSpan(t, context.Background(), addr, testCredentialsOptions("")...); err != nil {
		t.Fatal(err)
	}
	if got := service.count(); got != 2 {
		t.Fatalf("got %d export requests, want 2", got)
	}
}

func TestBuiltInTracingExporterDoesNotRetryPermissionDenied(t *testing.T) {
	t.Parallel()

	service, addr := startFakeTelemetryAPI(t)
	service.errs = []error{status.Error(codes.PermissionDenied, "test")}
	if err := exportTestSpan(t, context.Background(), addr, testCredentialsOptions("")...); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("got error %v, want PermissionDenied", err)
	}
	if got := service.count(); got != 1 {
		t.Fatalf("got %d export requests, want 1", got)
	}
}

func TestBuiltInTracingExporterIgnoresOTLPEnvironment(t *testing.T) {
	service, addr := startFakeTelemetryAPI(t)
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "x-secret=abc")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_HEADERS", "x-trace-secret=def")
	t.Setenv("OTEL_EXPORTER_OTLP_TIMEOUT", "1")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_TIMEOUT", "1")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "localhost:1")
	if err := exportTestSpan(t, context.Background(), addr, testCredentialsOptions("")...); err != nil {
		t.Fatal(err)
	}
	if got := service.count(); got != 1 {
		t.Fatalf("got %d export requests, want 1", got)
	}
	if md := service.md[0]; len(md.Get("x-secret")) > 0 || len(md.Get("x-trace-secret")) > 0 {
		t.Fatalf("got headers from the OTLP environment variables: %v", md)
	}
}

func TestBuiltInTracingExporterUsesClientOptions(t *testing.T) {
	t.Parallel()

	service, addr := startFakeTelemetryAPI(t)
	opts := append(testCredentialsOptions(""),
		option.WithEndpoint("spanner.googleapis.com:443"),
		option.WithQuotaProject("my-quota-project"),
		option.WithUserAgent("my-agent"))
	if err := exportTestSpan(t, context.Background(), addr, opts...); err != nil {
		t.Fatal(err)
	}
	if got := service.count(); got != 1 {
		t.Fatalf("got %d export requests, want 1 (the Spanner endpoint must not be used)", got)
	}
	md := service.md[0]
	if got := md.Get("x-goog-user-project"); len(got) != 1 || got[0] != "my-quota-project" {
		t.Fatalf("got quota project %v", got)
	}
	if got := md.Get("user-agent"); len(got) != 1 || !strings.Contains(got[0], "my-agent") {
		t.Fatalf("got user agent %v", got)
	}
}

func TestBuiltInTracingExporterClearsTheAudienceOfTheClient(t *testing.T) {
	t.Parallel()

	_, addr := startFakeTelemetryAPI(t)
	opts := append(testCredentialsOptions(""),
		option.WithAudiences("https://spanner.googleapis.com/"),
		option.WithScopes("https://www.googleapis.com/auth/spanner.data"))
	_, closeConn, err := createBuiltInTracingExporter(context.Background(), addr, testBackoff(), opts...)
	if err != nil {
		t.Fatal(err)
	}
	closeConn()
}

func TestBuiltInTracingExporterShutdownStopsTheClient(t *testing.T) {
	t.Parallel()

	service, addr := startFakeTelemetryAPI(t)
	exporter, closeConn, err := createBuiltInTracingExporter(context.Background(), addr, testBackoff(), testCredentialsOptions("")...)
	if err != nil {
		t.Fatal(err)
	}
	defer closeConn()
	if err := exporter.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	service.errs = []error{status.Error(codes.Unavailable, "test")}
	if err := exporter.ExportSpans(context.Background(), tracetest.SpanStubs{{Name: "test"}}.Snapshots()); err == nil {
		t.Fatal("got no error for an export after Shutdown, want the export to stop instead of retrying")
	}
}

func TestBuiltInTracingExporterStopsRetryingWhenTheConnectionIsClosed(t *testing.T) {
	t.Parallel()

	service, addr := startFakeTelemetryAPI(t)
	errs := make([]error, 1000)
	for i := range errs {
		errs[i] = status.Error(codes.Unavailable, "test")
	}
	service.errs = errs
	service.requested = make(chan struct{}, 1)
	backoff := gax.Backoff{Initial: 100 * time.Millisecond, Max: 100 * time.Millisecond}
	exporter, closeConn, err := createBuiltInTracingExporter(context.Background(), addr, backoff, testCredentialsOptions("")...)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- exporter.ExportSpans(context.Background(), tracetest.SpanStubs{{Name: "test"}}.Snapshots())
	}()
	<-service.requested
	closeConn()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("got no error for an export that was stopped")
		}
	case <-time.After(builtInTracingExportTimeout / 2):
		t.Fatal("the export kept retrying after the connection was closed")
	}
}

func TestBuiltInTracingExporterRequestsAreNotTraced(t *testing.T) {
	service, addr := startFakeTelemetryAPI(t)
	appProvider := sdktrace.NewTracerProvider()
	defer appProvider.Shutdown(context.Background())
	setGlobalTracerProvider(t, appProvider)
	setGlobalPropagator(t, propagation.TraceContext{})

	ctx, span := appProvider.Tracer("test").Start(context.Background(), "parent")
	defer span.End()
	if err := exportTestSpan(t, ctx, addr, testCredentialsOptions("")...); err != nil {
		t.Fatal(err)
	}
	if got := service.md[0].Get("traceparent"); len(got) > 0 {
		t.Fatalf("got traceparent %v on an export request", got)
	}
}

func TestBuiltInTracingExporterCreationFailsWithMissingCredentials(t *testing.T) {
	t.Parallel()

	if _, _, err := createDefaultBuiltInTracingExporter(context.Background(), option.WithAuthCredentialsFile(option.ServiceAccount, filepath.Join(t.TempDir(), "missing.json"))); err == nil {
		t.Fatal("got no error for a missing credentials file")
	}
}

func TestBuiltInTracingExporterIsNotTiedToTheContextOfNewClient(t *testing.T) {
	bt := newBuiltInTracingTest(t, true)
	service, addr := startFakeTelemetryAPI(t)
	bt.useTelemetryAPI(addr)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	config := ClientConfig{EnableBuiltInTracing: true, BuiltInTracingSamplingRate: 1, Logger: log.New(bt.logs, "", 0)}
	client, err := NewClientWithConfig(ctx, builtInTracingTestDatabase, config, bt.clientOptions()...)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	runQuery(t, context.Background(), client)
	client.Close()

	if service.count() == 0 {
		t.Fatalf("got no export requests after the context of NewClient was cancelled, logs: %q", bt.logs.String())
	}
}

func TestBuiltInTracingRecognizesTheDefaultGlobalTracerProvider(t *testing.T) {
	t.Parallel()

	if isApplicationTracerProvider(defaultGlobalTracerProvider) {
		t.Fatalf("the default global tracer provider %T is seen as tracing of the application", defaultGlobalTracerProvider)
	}
	for _, tp := range []trace.TracerProvider{nil, noop.NewTracerProvider(), func() trace.TracerProvider { p := noop.NewTracerProvider(); return &p }()} {
		if isApplicationTracerProvider(tp) {
			t.Fatalf("%T is seen as tracing of the application", tp)
		}
	}
	appProvider := sdktrace.NewTracerProvider()
	defer appProvider.Shutdown(context.Background())
	if !isApplicationTracerProvider(appProvider) {
		t.Fatal("an SDK tracer provider is not seen as tracing of the application")
	}
}

type panicMeterProvider struct{ metricnoop.MeterProvider }

func (panicMeterProvider) Meter(string, ...otelmetric.MeterOption) otelmetric.Meter {
	panic("test panic")
}

func TestBuiltInTracingIsShutDownWhenNewClientPanics(t *testing.T) {
	bt := newBuiltInTracingTest(t, true)
	config := ClientConfig{EnableBuiltInTracing: true, ClientMetricsProvider: panicMeterProvider{}}
	func() {
		defer func() {
			if r := recover(); r != "test panic" {
				t.Fatalf("got panic %v, want the test panic", r)
			}
		}()
		NewClientWithConfig(context.Background(), builtInTracingTestDatabase, config, bt.clientOptions()...)
	}()
	if bt.factory.count() != 1 || !bt.factory.exporter(t, 0).isShutdown() || bt.factory.closed.Load() != 1 {
		t.Fatalf("got %d exporters, connection closed %d times, want the exporter shut down and the connection closed", bt.factory.count(), bt.factory.closed.Load())
	}
}

func TestBuiltInTracingUsesTheDefaultExporterWithoutTestOption(t *testing.T) {
	t.Parallel()

	opts, testOpt := builtInTracingClientOptionsWithoutTestOption([]option.ClientOption{nil, option.WithEndpoint("localhost:1"), &builtInTracingTestOption{allowedEndpoint: "a"}})
	if len(opts) != 1 || testOpt.allowedEndpoint != "a" {
		t.Fatalf("got %d options and test option %+v, want 1 option and the test option", len(opts), testOpt)
	}
	if _, testOpt := builtInTracingClientOptionsWithoutTestOption(nil); testOpt.newExporter != nil || testOpt.allowedEndpoint != "" {
		t.Fatalf("got test option %+v without a test option", testOpt)
	}
}

// fakeExportConn is a gRPC connection that returns the given results for the
// Export calls.
type fakeExportConn struct {
	mu       sync.Mutex
	errs     []error
	response []byte
	requests [][]byte
	methods  []string
}

func (c *fakeExportConn) Invoke(ctx context.Context, method string, args, reply any, opts ...grpc.CallOption) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.methods = append(c.methods, method)
	c.requests = append(c.requests, args.([]byte))
	if len(c.errs) > 0 {
		err := c.errs[0]
		c.errs = c.errs[1:]
		return err
	}
	return rawProtoCodec{}.Unmarshal(c.response, reply)
}

func (c *fakeExportConn) NewStream(context.Context, *grpc.StreamDesc, string, ...grpc.CallOption) (grpc.ClientStream, error) {
	return nil, errors.New("not supported")
}

func (c *fakeExportConn) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.requests)
}

func testResourceSpans() []*tracepb.ResourceSpans {
	return []*tracepb.ResourceSpans{
		{SchemaUrl: "a", ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{{Name: "span-a"}}}}},
		{SchemaUrl: "b"},
	}
}

func retryInfoError(code codes.Code, delay time.Duration) error {
	s, err := status.New(code, "test").WithDetails(&errdetails.RetryInfo{RetryDelay: durationpb.New(delay)})
	if err != nil {
		panic(err)
	}
	return s.Err()
}

func TestBuiltInTracingClientSendsTheSpans(t *testing.T) {
	t.Parallel()

	conn := &fakeExportConn{}
	client := newBuiltInTracingClient(conn, builtInTracingExportTimeout, testBackoff())
	if err := client.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := client.UploadTraces(context.Background(), testResourceSpans()); err != nil {
		t.Fatal(err)
	}
	if err := client.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(conn.methods) != 1 || conn.methods[0] != traceServiceExportMethod {
		t.Fatalf("got methods %v, want one Export call", conn.methods)
	}
	got, err := unmarshalExportTraceServiceRequest(conn.requests[0])
	if err != nil {
		t.Fatal(err)
	}
	want := testResourceSpans()
	if len(got) != len(want) {
		t.Fatalf("got %d resource spans, want %d", len(got), len(want))
	}
	for i := range want {
		if !proto.Equal(got[i], want[i]) {
			t.Fatalf("resource spans %d mismatch\n Got: %v\nWant: %v", i, got[i], want[i])
		}
	}
}

func TestBuiltInTracingClientRetries(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name         string
		errs         []error
		wantRequests int
		wantCode     codes.Code
		wantElapsed  time.Duration
	}{
		{name: "unavailable", errs: []error{status.Error(codes.Unavailable, "test")}, wantRequests: 2},
		{name: "canceled", errs: []error{status.Error(codes.Canceled, "test")}, wantRequests: 2},
		{name: "deadline exceeded", errs: []error{status.Error(codes.DeadlineExceeded, "test")}, wantRequests: 2},
		{name: "aborted", errs: []error{status.Error(codes.Aborted, "test")}, wantRequests: 2},
		{name: "out of range", errs: []error{status.Error(codes.OutOfRange, "test")}, wantRequests: 2},
		{name: "data loss", errs: []error{status.Error(codes.DataLoss, "test")}, wantRequests: 2},
		{name: "server asks to wait", errs: []error{retryInfoError(codes.Unavailable, 3*time.Second)}, wantRequests: 2, wantElapsed: 3 * time.Second},
		{name: "resource exhausted with retry info", errs: []error{retryInfoError(codes.ResourceExhausted, 2*time.Second)}, wantRequests: 2, wantElapsed: 2 * time.Second},
		{name: "resource exhausted without retry info", errs: []error{status.Error(codes.ResourceExhausted, "test")}, wantRequests: 1, wantCode: codes.ResourceExhausted},
		{name: "permission denied", errs: []error{status.Error(codes.PermissionDenied, "test")}, wantRequests: 1, wantCode: codes.PermissionDenied},
		{name: "invalid argument", errs: []error{status.Error(codes.InvalidArgument, "test")}, wantRequests: 1, wantCode: codes.InvalidArgument},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				conn := &fakeExportConn{errs: tc.errs}
				client := newBuiltInTracingClient(conn, builtInTracingExportTimeout, testBackoff())
				start := time.Now()
				err := client.UploadTraces(context.Background(), testResourceSpans())
				if g, w := status.Code(err), tc.wantCode; g != w {
					t.Fatalf("code mismatch\n Got: %v\nWant: %v", g, w)
				}
				if g, w := conn.count(), tc.wantRequests; g != w {
					t.Fatalf("requests mismatch\n Got: %v\nWant: %v", g, w)
				}
				if tc.wantElapsed > 0 {
					if g, w := time.Since(start), tc.wantElapsed; g != w {
						t.Fatalf("elapsed mismatch\n Got: %v\nWant: %v", g, w)
					}
				}
			})
		})
	}
}

func TestBuiltInTracingClientStopsRetryingAtTheTimeout(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		errs := make([]error, 1000)
		for i := range errs {
			errs[i] = status.Error(codes.Unavailable, "test")
		}
		conn := &fakeExportConn{errs: errs}
		client := newBuiltInTracingClient(conn, builtInTracingExportTimeout, defaultBuiltInTracingBackoff())
		start := time.Now()
		err := client.UploadTraces(context.Background(), testResourceSpans())
		if status.Code(err) != codes.Unavailable {
			t.Fatalf("got error %v, want the last Unavailable error", err)
		}
		if elapsed := time.Since(start); elapsed > builtInTracingExportTimeout {
			t.Fatalf("got %v, want at most %v", elapsed, builtInTracingExportTimeout)
		}
		if conn.count() < 2 {
			t.Fatalf("got %d requests, want retries", conn.count())
		}
	})
}

func TestBuiltInTracingClientMarshalError(t *testing.T) {
	t.Parallel()

	conn := &fakeExportConn{}
	client := newBuiltInTracingClient(conn, builtInTracingExportTimeout, testBackoff())
	if err := client.UploadTraces(context.Background(), []*tracepb.ResourceSpans{{SchemaUrl: "\xff"}}); err == nil {
		t.Fatal("got no error for spans that cannot be encoded")
	}
	if conn.count() != 0 {
		t.Fatalf("got %d requests, want 0", conn.count())
	}
}

func TestBuiltInTracingClientPartialSuccess(t *testing.T) {
	t.Parallel()

	partialSuccess := func(fields ...[]byte) []byte {
		var ps []byte
		for _, f := range fields {
			ps = append(ps, f...)
		}
		var resp []byte
		resp = protowire.AppendTag(resp, 1, protowire.BytesType)
		return protowire.AppendBytes(resp, ps)
	}
	rejected := protowire.AppendVarint(protowire.AppendTag(nil, 1, protowire.VarintType), 3)
	message := protowire.AppendString(protowire.AppendTag(nil, 2, protowire.BytesType), "too old")
	unknown := protowire.AppendVarint(protowire.AppendTag(nil, 9, protowire.VarintType), 1)
	unknownResponseField := protowire.AppendVarint(protowire.AppendTag(nil, 5, protowire.VarintType), 1)
	for _, tc := range []struct {
		name     string
		response []byte
		want     string
	}{
		{name: "empty response"},
		{name: "empty partial success", response: partialSuccess()},
		{name: "rejected spans", response: partialSuccess(rejected, message), want: "the Telemetry API rejected 3 spans: too old"},
		{name: "only a message", response: partialSuccess(message), want: "the Telemetry API accepted the spans with a warning: too old"},
		{name: "repeated partial success fields are merged", response: append(partialSuccess(rejected), partialSuccess(message)...), want: "the Telemetry API rejected 3 spans: too old"},
		{name: "unknown fields are skipped", response: append(unknownResponseField, partialSuccess(unknown, rejected)...), want: "the Telemetry API rejected 3 spans: "},
		{name: "invalid response tag", response: []byte{0xff}},
		{name: "invalid response field value", response: []byte{0x08}},
		{name: "invalid partial success length", response: []byte{0x0a, 0x05}},
		{name: "invalid partial success tag", response: partialSuccess([]byte{0xff})},
		{name: "invalid rejected spans", response: partialSuccess([]byte{0x08})},
		{name: "invalid message", response: partialSuccess([]byte{0x12, 0x05})},
		{name: "invalid unknown field", response: partialSuccess([]byte{0x48})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			conn := &fakeExportConn{response: tc.response}
			client := newBuiltInTracingClient(conn, builtInTracingExportTimeout, testBackoff())
			err := client.UploadTraces(context.Background(), testResourceSpans())
			got := ""
			if err != nil {
				got = err.Error()
			}
			if got != tc.want {
				t.Fatalf("error mismatch\n Got: %q\nWant: %q", got, tc.want)
			}
		})
	}
}

func TestBuiltInTracingRawProtoCodec(t *testing.T) {
	t.Parallel()

	codec := rawProtoCodec{}
	if codec.Name() != "" {
		t.Fatalf("got codec name %q, want empty", codec.Name())
	}
	if b, err := codec.Marshal([]byte("a")); err != nil || string(b) != "a" {
		t.Fatalf("got %q, %v", b, err)
	}
	if _, err := codec.Marshal("a"); err == nil {
		t.Fatal("got no error for a message that is not []byte")
	}
	var b []byte
	if err := codec.Unmarshal([]byte("a"), &b); err != nil || string(b) != "a" {
		t.Fatalf("got %q, %v", b, err)
	}
	if err := codec.Unmarshal([]byte("a"), b); err == nil {
		t.Fatal("got no error for a message that is not *[]byte")
	}
}

func TestBuiltInTracingUsesTheTelemetryAPIExporterByDefault(t *testing.T) {
	bt := newBuiltInTracingTest(t, true)
	bt.testOpt.newExporter = nil
	t.Setenv(builtInTracingSamplingRateEnvVar, "0")
	client := bt.newClient(t, ClientConfig{EnableBuiltInTracing: true})
	if !client.builtInTracing.inUse() {
		t.Fatalf("built-in tracing is not used, logs: %q", bt.logs.String())
	}
	runQuery(t, context.Background(), client)
	client.Close()
	if got := bt.factory.count(); got != 0 {
		t.Fatalf("got %d test exporters, want 0", got)
	}
}

func TestBuiltInTracingClientLogsExportFailuresOncePerFailureRun(t *testing.T) {
	bt := newBuiltInTracingTest(t, true)
	var fail atomic.Bool
	bt.factory.export = func(context.Context) error {
		if fail.Load() {
			return errors.New("permission denied")
		}
		return nil
	}
	client := bt.newClient(t, ClientConfig{EnableBuiltInTracing: true, BuiltInTracingSamplingRate: 1})
	defer client.Close()
	for _, failing := range []bool{true, true, false, true} {
		fail.Store(failing)
		runQuery(t, context.Background(), client)
		if err := client.builtInTracing.provider.ForceFlush(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if got := strings.Count(bt.logs.String(), "Built-in tracing failed to export spans: permission denied."); got != 2 {
		t.Fatalf("got %d export failure log lines, want 2, logs: %q", got, bt.logs.String())
	}
}
