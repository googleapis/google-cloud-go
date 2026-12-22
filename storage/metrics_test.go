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
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/auth"
	gcemetadata "cloud.google.com/go/compute/metadata"
	"cloud.google.com/go/storage/experimental"
	"cloud.google.com/go/storage/internal"
	"cloud.google.com/go/storage/internal/apiv2/storagepb"
	"github.com/google/go-cmp/cmp"
	"github.com/google/uuid"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/resource"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
	"google.golang.org/api/option/internaloption"
	"google.golang.org/api/transport"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/resolver"
	"google.golang.org/grpc/resolver/manual"
	"google.golang.org/grpc/stats"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
)

func TestFormatClientMetricType(t *testing.T) {
	for _, tc := range []struct {
		otelName string
		want     string
	}{
		// 19 registered metric types (18 implemented here; retries lands in #21002).
		{"gcp.client.request.duration", "storage.googleapis.com/client/request_duration"},
		{"gcp.storage.client.operations", "storage.googleapis.com/client/operations"},
		{"gcp.storage.client.attempts", "storage.googleapis.com/client/attempts"},
		{"gcp.storage.client.retries", "storage.googleapis.com/client/retries"},
		{"gcp.storage.client.request.body.size", "storage.googleapis.com/client/request_body_size"},
		{"gcp.storage.client.response.body.size", "storage.googleapis.com/client/response_body_size"},
		{"gcp.storage.client.ttfb", "storage.googleapis.com/client/ttfb"},
		{"gcp.storage.client.errors", "storage.googleapis.com/client/errors"},
		{"http.client.request.duration", "storage.googleapis.com/client/http/client/request/duration"},
		{"rpc.client.call.duration", "storage.googleapis.com/client/rpc/client/call/duration"},
		{"gcp.storage.client.server.unreached", "storage.googleapis.com/client/server_unreached"},
		// 8 Debug metrics.
		{"gcp.storage.client.network.io", "storage.googleapis.com/client/network_io"},
		{"gcp.storage.client.stall.duration", "storage.googleapis.com/client/stall_duration"},
		{"gcp.storage.client.server.duration", "storage.googleapis.com/client/server_duration"},
		{"gcp.storage.client.network.tls.handshake.duration", "storage.googleapis.com/client/network_tls_handshake_duration"},
		{"gcp.storage.client.network.dns.lookup.duration", "storage.googleapis.com/client/network_dns_lookup_duration"},
		{"gcp.storage.client.network.tcp.connect.duration", "storage.googleapis.com/client/network_tcp_connect_duration"},
		{"gcp.storage.client.auth.credential_refresh.duration", "storage.googleapis.com/client/auth_credential_refresh_duration"},
		{"gcp.storage.client.request.active", "storage.googleapis.com/client/request_active"},
	} {
		if got := formatClientMetricType(metricdata.Metrics{Name: tc.otelName}); got != tc.want {
			t.Errorf("formatClientMetricType(%q) = %q, want %q", tc.otelName, got, tc.want)
		}
	}
}

func TestIsOtelMetricsEnabled(t *testing.T) {
	// Test config option only (env var not set).
	// Register cleanup via t.Setenv before unsetting so the original value is restored.
	t.Setenv("GOOGLE_CLOUD_GO_STORAGE_ENABLE_METRICS", "")
	os.Unsetenv("GOOGLE_CLOUD_GO_STORAGE_ENABLE_METRICS")
	cfg := storageConfig{enableOtelMetrics: true}
	if !isOtelMetricsEnabled(&cfg) {
		t.Errorf("expected Otel metrics to be enabled via config option")
	}

	cfg = storageConfig{enableOtelMetrics: false}
	if isOtelMetricsEnabled(&cfg) {
		t.Errorf("expected Otel metrics to be disabled when config option is false")
	}

	// Test env var override (option is false, env var is true).
	cfg = storageConfig{enableOtelMetrics: false}
	t.Setenv("GOOGLE_CLOUD_GO_STORAGE_ENABLE_METRICS", "true")
	if !isOtelMetricsEnabled(&cfg) {
		t.Errorf("expected Otel metrics to be enabled via env var override (option=false)")
	}

	// Test env var override (option is true, env var is false).
	cfg = storageConfig{enableOtelMetrics: true}
	t.Setenv("GOOGLE_CLOUD_GO_STORAGE_ENABLE_METRICS", "false")
	if isOtelMetricsEnabled(&cfg) {
		t.Errorf("expected Otel metrics to be disabled via env var override (option=true)")
	}

	// Test env var override with truthy "1".
	cfg = storageConfig{enableOtelMetrics: false}
	t.Setenv("GOOGLE_CLOUD_GO_STORAGE_ENABLE_METRICS", "1")
	if !isOtelMetricsEnabled(&cfg) {
		t.Errorf("expected Otel metrics to be enabled via env var override set to 1")
	}

	// Test env var override with falsy "0".
	cfg = storageConfig{enableOtelMetrics: true}
	t.Setenv("GOOGLE_CLOUD_GO_STORAGE_ENABLE_METRICS", "0")
	if isOtelMetricsEnabled(&cfg) {
		t.Errorf("expected Otel metrics to be disabled via env var override set to 0")
	}
}

func TestIsOtelDebugMetricsEnabled(t *testing.T) {
	// Test config option only (env var not set).
	// Register cleanup via t.Setenv before unsetting so the original value is restored.
	t.Setenv("GOOGLE_CLOUD_GO_STORAGE_ENABLE_DEBUG_METRICS", "")
	os.Unsetenv("GOOGLE_CLOUD_GO_STORAGE_ENABLE_DEBUG_METRICS")
	cfg := storageConfig{enableOtelDebugMetrics: true}
	if !isOtelDebugMetricsEnabled(&cfg) {
		t.Errorf("expected Otel debug metrics to be enabled via config option")
	}

	cfg = storageConfig{enableOtelDebugMetrics: false}
	if isOtelDebugMetricsEnabled(&cfg) {
		t.Errorf("expected Otel debug metrics to be disabled when config option is false")
	}

	// Test env var override (option is false, env var is true).
	cfg = storageConfig{enableOtelDebugMetrics: false}
	t.Setenv("GOOGLE_CLOUD_GO_STORAGE_ENABLE_DEBUG_METRICS", "true")
	if !isOtelDebugMetricsEnabled(&cfg) {
		t.Errorf("expected Otel debug metrics to be enabled via env var override (option=false)")
	}

	// Test env var override (option is true, env var is false).
	cfg = storageConfig{enableOtelDebugMetrics: true}
	t.Setenv("GOOGLE_CLOUD_GO_STORAGE_ENABLE_DEBUG_METRICS", "false")
	if isOtelDebugMetricsEnabled(&cfg) {
		t.Errorf("expected Otel debug metrics to be disabled via env var override (option=true)")
	}

	// Test env var override with truthy "1".
	cfg = storageConfig{enableOtelDebugMetrics: false}
	t.Setenv("GOOGLE_CLOUD_GO_STORAGE_ENABLE_DEBUG_METRICS", "1")
	if !isOtelDebugMetricsEnabled(&cfg) {
		t.Errorf("expected Otel debug metrics to be enabled via env var override set to 1")
	}

	// Test env var override with falsy "0".
	cfg = storageConfig{enableOtelDebugMetrics: true}
	t.Setenv("GOOGLE_CLOUD_GO_STORAGE_ENABLE_DEBUG_METRICS", "0")
	if isOtelDebugMetricsEnabled(&cfg) {
		t.Errorf("expected Otel debug metrics to be disabled via env var override set to 0")
	}
}

func TestComputeURLTemplate(t *testing.T) {
	tests := []struct {
		desc string
		path string
		host string
		want string
	}{
		{
			desc: "JSON API bucket list",
			path: "/storage/v1/b",
			host: "storage.googleapis.com",
			want: "/storage/v1/b",
		},
		{
			desc: "JSON API bucket attrs",
			path: "/storage/v1/b/my-bucket",
			host: "storage.googleapis.com",
			want: "/storage/v1/b/{bucket}",
		},
		{
			desc: "JSON API object list",
			path: "/storage/v1/b/my-bucket/o",
			host: "storage.googleapis.com",
			want: "/storage/v1/b/{bucket}/o",
		},
		{
			desc: "JSON API object attrs / download",
			path: "/storage/v1/b/my-bucket/o/my/object/path",
			host: "storage.googleapis.com",
			want: "/storage/v1/b/{bucket}/o/{object}",
		},
		{
			desc: "JSON API upload",
			path: "/upload/storage/v1/b/my-bucket/o",
			host: "storage.googleapis.com",
			want: "/upload/storage/v1/b/{bucket}/o",
		},
		{
			desc: "JSON API upload bucket path",
			path: "/upload/storage/v1/b/my-bucket",
			host: "storage.googleapis.com",
			want: "/upload/storage/v1/b/{bucket}",
		},
		{
			desc: "JSON API upload object path",
			path: "/upload/storage/v1/b/my-bucket/o/my-object",
			host: "storage.googleapis.com",
			want: "/upload/storage/v1/b/{bucket}/o/{object}",
		},
		{
			desc: "JSON API bucket subresource",
			path: "/storage/v1/b/my-bucket/iam",
			host: "storage.googleapis.com",
			want: "/storage/v1/b/{bucket}/iam",
		},
		{
			desc: "JSON API non-v1 bucket path",
			path: "/storage/v2/b/my-bucket",
			host: "storage.googleapis.com",
			want: "/storage/v2/b/{bucket}",
		},
		{
			desc: "JSON API non-v1 object list",
			path: "/storage/v2/b/my-bucket/o",
			host: "storage.googleapis.com",
			want: "/storage/v2/b/{bucket}/o",
		},
		{
			desc: "JSON API non-v1 object path",
			path: "/storage/v2/b/my-bucket/o/my-object",
			host: "storage.googleapis.com",
			want: "/storage/v2/b/{bucket}/o/{object}",
		},
		{
			desc: "XML API host-style root",
			path: "/",
			host: "my-bucket.storage.googleapis.com",
			want: "/",
		},
		{
			desc: "XML API host-style object",
			path: "/my/object/path",
			host: "my-bucket.storage.googleapis.com",
			want: "/{object}",
		},
		{
			desc: "XML API path-style root",
			path: "/",
			host: "storage.googleapis.com",
			want: "/",
		},
		{
			desc: "XML API path-style bucket only",
			path: "/my-bucket",
			host: "storage.googleapis.com",
			want: "/{bucket}",
		},
		{
			desc: "XML API path-style object",
			path: "/my-bucket/my/object/path",
			host: "storage.googleapis.com",
			want: "/{bucket}/{object}",
		},
	}

	for _, tc := range tests {
		t.Run(tc.desc, func(t *testing.T) {
			got := computeURLTemplate(tc.path, tc.host)
			if got != tc.want {
				t.Errorf("computeURLTemplate(%q, %q) = %q, want %q", tc.path, tc.host, got, tc.want)
			}
		})
	}
}

func newTestMetrics(t *testing.T, debug bool) (*clientMetrics, *sdkmetric.ManualReader) {
	t.Helper()
	ctx := context.Background()
	mr := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(mr))
	t.Cleanup(func() { _ = provider.Shutdown(ctx) })
	cm, _, err := initMetrics(ctx, "project-id", "JSON", &storageConfig{
		enableOtelMetrics:      true,
		enableOtelDebugMetrics: debug,
		meterProvider:          provider,
	})
	if err != nil {
		t.Fatalf("initMetrics: %v", err)
	}
	return cm, mr
}

func collectMetrics(t *testing.T, mr *sdkmetric.ManualReader) map[string]metricdata.Metrics {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := mr.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	got := make(map[string]metricdata.Metrics)
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			got[m.Name] = m
		}
	}
	return got
}

func TestHTTPMetricsRecording(t *testing.T) {
	ctx := context.Background()
	ctx = context.WithValue(ctx, apiMethodKey{}, "storage.Object.Read")
	cm, mr := newTestMetrics(t, true)

	// Create a mock TLS HTTP server to exercise both TCP and TLS handshake metrics.
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Goog-Gfe-Service-Time", "150")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("hello world"))
	}))
	defer server.Close()

	client := server.Client()
	client.Transport = &metricsRoundTripper{
		base:    client.Transport,
		metrics: cm,
	}

	// Make a request.
	req, err := http.NewRequestWithContext(ctx, "GET", server.URL+"/storage/v1/b/my-bucket/o/my-object", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}

	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("client.Do: %v", err)
	}

	// Read and close the body (draining).
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if string(body) != "hello world" {
		t.Errorf("unexpected body: %q", string(body))
	}
	resp.Body.Close()

	metrics := collectMetrics(t, mr)

	if m, ok := metrics["http.client.request.duration"]; !ok {
		t.Errorf("metric http.client.request.duration not found")
	} else {
		hist, ok := m.Data.(metricdata.Histogram[float64])
		if !ok {
			t.Fatalf("expected Histogram data, got %T", m.Data)
		}
		if len(hist.DataPoints) != 1 {
			t.Fatalf("expected 1 datapoint, got %d", len(hist.DataPoints))
		}
		dp := hist.DataPoints[0]
		assertExactAttrKeys(t, m.Name, dp.Attributes,
			"error.type", "http.request.method", "http.response.status_code", "network.path", "rpc.system.name", "server.address", "url.template")
		if got := getHistAttr(dp, "rpc.system.name"); got != "http" {
			t.Errorf("expected rpc.system.name http, got %q", got)
		}
		if got := getHistAttr(dp, "http.request.method"); got != "GET" {
			t.Errorf("expected GET, got %q", got)
		}
		if got := getHistAttr(dp, "url.template"); got != "/storage/v1/b/{bucket}/o/{object}" {
			t.Errorf("expected template /storage/v1/b/{bucket}/o/{object}, got %q", got)
		}
		if got := getHistAttr(dp, "http.response.status_code"); got != "200" {
			t.Errorf("expected status_code 200, got %q", got)
		}
		if got := getHistAttr(dp, "error.type"); got != "OK" {
			t.Errorf("expected error.type OK, got %q", got)
		}
		if got := getHistAttr(dp, "network.path"); got != networkPathCloud {
			t.Errorf("http.client.request.duration network.path = %q, want %q", got, networkPathCloud)
		}
	}

	if m, ok := metrics["gcp.storage.client.attempts"]; !ok {
		t.Errorf("metric gcp.storage.client.attempts not found")
	} else {
		sum, ok := m.Data.(metricdata.Sum[int64])
		if !ok {
			t.Fatalf("expected Sum data for attempts, got %T", m.Data)
		}
		if len(sum.DataPoints) != 1 {
			t.Fatalf("expected 1 attempts datapoint, got %d", len(sum.DataPoints))
		}
		assertExactAttrKeys(t, m.Name, sum.DataPoints[0].Attributes,
			"error.type", "gcp.storage.operation", "http.response.status_code", "network.path", "rpc.system.name", "server.address")
		if got := getAttr(sum.DataPoints[0], "gcp.storage.operation"); got != "Unknown" {
			t.Errorf("attempts gcp.storage.operation = %q, want Unknown", got)
		}
		if got := getAttr(sum.DataPoints[0], "network.path"); got != networkPathCloud {
			t.Errorf("attempts network.path = %q, want %q", got, networkPathCloud)
		}
	}

	if m, ok := metrics["gcp.storage.client.server.duration"]; !ok {
		t.Errorf("metric gcp.storage.client.server.duration not found")
	} else if hist, ok := m.Data.(metricdata.Histogram[float64]); !ok || len(hist.DataPoints) == 0 {
		t.Errorf("expected server.duration datapoints")
	} else {
		assertExactAttrKeys(t, m.Name, hist.DataPoints[0].Attributes,
			"gcp.storage.operation", "network.path", "rpc.system.name", "server.address")
		if hist.DataPoints[0].Sum != 0.15 {
			t.Errorf("expected server.duration 0.15s, got %v", hist.DataPoints[0].Sum)
		}
		if got := getHistAttr(hist.DataPoints[0], "gcp.storage.operation"); got != "Unknown" {
			t.Errorf("server.duration gcp.storage.operation = %q, want Unknown", got)
		}
		if got := getHistAttr(hist.DataPoints[0], "network.path"); got != networkPathCloud {
			t.Errorf("server.duration network.path = %q, want %q", got, networkPathCloud)
		}
	}

	if m, ok := metrics["gcp.storage.client.ttfb"]; !ok {
		t.Errorf("metric gcp.storage.client.ttfb not found")
	} else {
		hist, ok := m.Data.(metricdata.Histogram[float64])
		if !ok || len(hist.DataPoints) != 1 {
			t.Fatalf("ttfb: got %T (len=%d), want 1 Histogram datapoint", m.Data, len(hist.DataPoints))
		}
		assertExactAttrKeys(t, m.Name, hist.DataPoints[0].Attributes,
			"gcp.storage.operation", "network.path", "rpc.system.name", "server.address")
		if got := getHistAttr(hist.DataPoints[0], "network.path"); got != networkPathCloud {
			t.Errorf("ttfb network.path = %q, want %q", got, networkPathCloud)
		}
	}

	if m, ok := metrics["gcp.storage.client.network.tcp.connect.duration"]; !ok {
		t.Errorf("metric gcp.storage.client.network.tcp.connect.duration not found")
	} else {
		hist, ok := m.Data.(metricdata.Histogram[float64])
		if !ok || len(hist.DataPoints) == 0 {
			t.Fatalf("tcp.connect.duration: got %T (len=%d), want Histogram datapoints", m.Data, len(hist.DataPoints))
		}
		assertExactAttrKeys(t, m.Name, hist.DataPoints[0].Attributes,
			"network.path", "rpc.system.name", "server.address")
		if got := getHistAttr(hist.DataPoints[0], "network.path"); got != networkPathCloud {
			t.Errorf("tcp.connect.duration network.path = %q, want %q", got, networkPathCloud)
		}
	}

	if m, ok := metrics["gcp.storage.client.network.tls.handshake.duration"]; !ok {
		t.Errorf("metric gcp.storage.client.network.tls.handshake.duration not found")
	} else {
		hist, ok := m.Data.(metricdata.Histogram[float64])
		if !ok || len(hist.DataPoints) != 1 {
			t.Fatalf("tls.handshake.duration: got %T (len=%d), want 1 Histogram datapoint", m.Data, len(hist.DataPoints))
		}
		assertExactAttrKeys(t, m.Name, hist.DataPoints[0].Attributes,
			"network.path", "rpc.system.name", "server.address")
		if got := getHistAttr(hist.DataPoints[0], "network.path"); got != networkPathCloud {
			t.Errorf("tls.handshake.duration network.path = %q, want %q", got, networkPathCloud)
		}
	}

	if m, ok := metrics["gcp.storage.client.request.active"]; !ok {
		t.Errorf("metric gcp.storage.client.request.active not found")
	} else {
		sum, ok := m.Data.(metricdata.Sum[int64])
		if !ok || len(sum.DataPoints) != 1 {
			t.Fatalf("request.active: got %T (len=%d), want 1 Sum datapoint", m.Data, len(sum.DataPoints))
		}
		assertExactAttrKeys(t, m.Name, sum.DataPoints[0].Attributes,
			"gcp.storage.operation", "rpc.system.name", "server.address")
		if sum.DataPoints[0].Value != 0 {
			t.Errorf("request.active final value = %d, want 0", sum.DataPoints[0].Value)
		}
	}
}

type mockClientStream struct {
	grpc.ClientStream
	ctx     context.Context
	recvErr error
}

func (m *mockClientStream) RecvMsg(msg interface{}) error {
	return m.recvErr
}

func (m *mockClientStream) SendMsg(msg interface{}) error {
	return nil
}

func (m *mockClientStream) Header() (metadata.MD, error) {
	return metadata.Pairs("x-goog-gfe-service-time", "120"), nil
}

func (m *mockClientStream) Trailer() metadata.MD {
	return nil
}

func (m *mockClientStream) Context() context.Context {
	if m.ctx != nil {
		return m.ctx
	}
	return context.Background()
}

func TestGRPCMetricsRecording(t *testing.T) {
	ctx := context.Background()
	cm, mr := newTestMetrics(t, true)

	unaryInt, streamInt := metricsInterceptors(cm)

	dpPeer := &peer.Peer{Addr: &net.TCPAddr{IP: net.ParseIP("34.126.0.10"), Port: 443}}
	cpPeerCtx := peer.NewContext(ctx, &peer.Peer{Addr: &net.TCPAddr{IP: net.ParseIP("142.250.1.1"), Port: 443}})

	invoker := func(ctx context.Context, method string, req, reply interface{}, cc *grpc.ClientConn, opts ...grpc.CallOption) error {
		for _, o := range opts {
			if p, ok := o.(grpc.PeerCallOption); ok {
				*p.PeerAddr = *dpPeer
			}
		}
		return status.Error(codes.NotFound, "not found")
	}

	err := unaryInt(ctx, "/google.storage.v2.Storage/GetObject", nil, nil, nil, invoker)
	if err == nil || status.Code(err) != codes.NotFound {
		t.Errorf("unexpected unary error: %v", err)
	}

	// Test Server-Streaming call (ReadObject).
	streamer := func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, opts ...grpc.CallOption) (grpc.ClientStream, error) {
		return &mockClientStream{ctx: cpPeerCtx, recvErr: io.EOF}, nil
	}

	descRead := &grpc.StreamDesc{
		ServerStreams: true,
		ClientStreams: false,
	}
	clientStream, err := streamInt(ctx, descRead, nil, "/google.storage.v2.Storage/ReadObject", streamer)
	if err != nil {
		t.Fatalf("streamInt: %v", err)
	}

	// Trigger stream termination by receiving EOF.
	if err := clientStream.RecvMsg(nil); err != io.EOF {
		t.Errorf("expected io.EOF, got %v", err)
	}

	// Test Client-Streaming call (WriteObject).
	streamerWrite := func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, opts ...grpc.CallOption) (grpc.ClientStream, error) {
		return &mockClientStream{ctx: cpPeerCtx, recvErr: nil}, nil
	}

	descWrite := &grpc.StreamDesc{
		ServerStreams: false,
		ClientStreams: true,
	}
	clientStreamWrite, err := streamInt(ctx, descWrite, nil, "/google.storage.v2.Storage/WriteObject", streamerWrite)
	if err != nil {
		t.Fatalf("streamInt: %v", err)
	}

	// Trigger stream termination by successfully receiving response (returns nil).
	if err := clientStreamWrite.RecvMsg(nil); err != nil {
		t.Errorf("expected nil error, got %v", err)
	}

	// Test Bidi-Streaming call (BidiWriteObject).
	descBidi := &grpc.StreamDesc{
		ServerStreams: true,
		ClientStreams: true,
	}
	streamerBidi := func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, opts ...grpc.CallOption) (grpc.ClientStream, error) {
		return &mockClientStream{ctx: cpPeerCtx, recvErr: nil}, nil
	}
	clientStreamBidi, err := streamInt(ctx, descBidi, nil, "/google.storage.v2.Storage/BidiWriteObject", streamerBidi)
	if err != nil {
		t.Fatalf("streamInt: %v", err)
	}

	// 1st Bidi stream.
	clientStreamBidi.SendMsg(&storagepb.BidiWriteObjectRequest{FinishWrite: true})
	clientStreamBidi.RecvMsg(nil)

	// Terminate stream with a wrapped io.EOF to verify errors.Is(err, io.EOF) handling.
	clientStreamBidi.(*wrappedClientStream).record(fmt.Errorf("bidi stream done: %w", io.EOF))

	// Collect metrics.

	rpcDps := make(map[string]metricdata.HistogramDataPoint[float64])
	var foundAttempts, foundErrors, foundServerDuration, foundTTFB, foundActive bool

	for _, m := range collectMetrics(t, mr) {
		switch m.Name {
		case "rpc.client.call.duration":
			hist, ok := m.Data.(metricdata.Histogram[float64])
			if !ok {
				t.Fatalf("expected Histogram data, got %T", m.Data)
			}
			for _, dp := range hist.DataPoints {
				assertExactAttrKeys(t, m.Name, dp.Attributes,
					"error.type", "network.path", "rpc.method", "rpc.response.status_code", "rpc.system.name", "server.address")
				rpcDps[getHistAttr(dp, "rpc.method")] = dp
			}

		case "gcp.storage.client.attempts":
			foundAttempts = true
			sum, ok := m.Data.(metricdata.Sum[int64])
			if !ok {
				t.Fatalf("attempts: got %T, want Sum[int64]", m.Data)
			}
			if len(sum.DataPoints) != 3 {
				t.Fatalf("expected 3 attempts datapoints, got %d", len(sum.DataPoints))
			}
			ops := make(map[string]int64)
			statusByOp := make(map[string]string)
			pathByOp := make(map[string]string)
			for _, dp := range sum.DataPoints {
				assertExactAttrKeys(t, m.Name, dp.Attributes,
					"error.type", "gcp.storage.operation", "network.path", "rpc.response.status_code", "rpc.system.name", "server.address")
				op := getAttr(dp, "gcp.storage.operation")
				ops[op] += dp.Value
				statusByOp[op] = getAttr(dp, "rpc.response.status_code")
				pathByOp[op] = getAttr(dp, "network.path")
			}
			if ops["GetObject"] != 1 || ops["ReadObject"] != 1 || ops["WriteObject"] != 2 {
				t.Errorf("unexpected attempts by gcp.storage.operation: %v", ops)
			}
			if statusByOp["GetObject"] != "NOT_FOUND" || statusByOp["ReadObject"] != "OK" || statusByOp["WriteObject"] != "OK" {
				t.Errorf("unexpected rpc.response.status_code on attempts: %v", statusByOp)
			}
			if pathByOp["GetObject"] != networkPathDirect || pathByOp["ReadObject"] != networkPathCloud || pathByOp["WriteObject"] != networkPathCloud {
				t.Errorf("unexpected network.path on attempts: %v", pathByOp)
			}

		case "gcp.storage.client.errors":
			foundErrors = true
			sum, ok := m.Data.(metricdata.Sum[int64])
			if !ok {
				t.Fatalf("errors: got %T, want Sum[int64]", m.Data)
			}
			if len(sum.DataPoints) != 1 {
				t.Fatalf("expected 1 errors datapoint, got %d", len(sum.DataPoints))
			}
			assertExactAttrKeys(t, m.Name, sum.DataPoints[0].Attributes,
				"error.type", "gcp.storage.operation", "network.path", "rpc.system.name", "server.address")
			if got := getAttr(sum.DataPoints[0], "gcp.storage.operation"); got != "GetObject" {
				t.Errorf("errors gcp.storage.operation = %q, want GetObject", got)
			}
			if got := getAttr(sum.DataPoints[0], "network.path"); got != networkPathDirect {
				t.Errorf("errors network.path = %q, want %q", got, networkPathDirect)
			}

		case "gcp.storage.client.server.duration":
			foundServerDuration = true
			hist, ok := m.Data.(metricdata.Histogram[float64])
			if ok && len(hist.DataPoints) > 0 {
				foundVal := false
				for _, dp := range hist.DataPoints {
					assertExactAttrKeys(t, m.Name, dp.Attributes,
						"gcp.storage.operation", "network.path", "rpc.system.name", "server.address")
					if dp.Sum == 0.12 {
						foundVal = true
					}
					if got := getHistAttr(dp, "gcp.storage.operation"); got == "" {
						t.Errorf("expected gcp.storage.operation on server.duration")
					}
					if got := getHistAttr(dp, "network.path"); got != networkPathCloud {
						t.Errorf("server.duration network.path = %q, want %q", got, networkPathCloud)
					}
				}
				if !foundVal {
					t.Errorf("expected server.duration 0.12s from stream")
				}
			} else {
				t.Errorf("expected server.duration datapoints")
			}

		case "gcp.storage.client.ttfb":
			foundTTFB = true
			hist, ok := m.Data.(metricdata.Histogram[float64])
			if !ok || len(hist.DataPoints) == 0 {
				t.Fatalf("expected ttfb Histogram datapoints")
			}
			for _, dp := range hist.DataPoints {
				assertExactAttrKeys(t, m.Name, dp.Attributes,
					"gcp.storage.operation", "network.path", "rpc.system.name", "server.address")
				if got := getHistAttr(dp, "network.path"); got != networkPathCloud {
					t.Errorf("ttfb network.path = %q, want %q", got, networkPathCloud)
				}
			}

		case "gcp.storage.client.request.active":
			foundActive = true
			sum, ok := m.Data.(metricdata.Sum[int64])
			if !ok || len(sum.DataPoints) == 0 {
				t.Fatalf("expected request.active Sum datapoints")
			}
			for _, dp := range sum.DataPoints {
				assertExactAttrKeys(t, m.Name, dp.Attributes,
					"gcp.storage.operation", "rpc.system.name", "server.address")
				if dp.Value != 0 {
					t.Errorf("request.active (%s) = %d, want 0", getAttr(dp, "gcp.storage.operation"), dp.Value)
				}
			}
		}
	}

	if !foundAttempts {
		t.Errorf("metric gcp.storage.client.attempts not found")
	}
	if !foundErrors {
		t.Errorf("metric gcp.storage.client.errors not found")
	}
	if !foundServerDuration {
		t.Errorf("metric gcp.storage.client.server.duration not found")
	}
	if !foundTTFB {
		t.Errorf("metric gcp.storage.client.ttfb not found")
	}
	if !foundActive {
		t.Errorf("metric gcp.storage.client.request.active not found")
	}

	for _, tc := range []struct {
		method     string
		wantStatus string
		wantPath   string
	}{
		{method: "google.storage.v2.Storage/GetObject", wantStatus: "NOT_FOUND", wantPath: networkPathDirect},
		{method: "google.storage.v2.Storage/ReadObject", wantStatus: "OK", wantPath: networkPathCloud},
		{method: "google.storage.v2.Storage/WriteObject", wantStatus: "OK", wantPath: networkPathCloud},
		{method: "google.storage.v2.Storage/BidiWriteObject", wantStatus: "OK", wantPath: networkPathCloud},
	} {
		dp, ok := rpcDps[tc.method]
		if !ok {
			t.Errorf("rpc.client.call.duration not recorded for %s", tc.method)
			continue
		}
		if dp.Count != 1 {
			t.Errorf("%s count = %d, want 1", tc.method, dp.Count)
		}
		if got := getHistAttr(dp, "rpc.system.name"); got != "grpc" {
			t.Errorf("%s rpc.system.name = %q, want grpc", tc.method, got)
		}
		if got := getHistAttr(dp, "rpc.response.status_code"); got != tc.wantStatus {
			t.Errorf("%s rpc.response.status_code = %q, want %q", tc.method, got, tc.wantStatus)
		}
		if got := getHistAttr(dp, "error.type"); got != tc.wantStatus {
			t.Errorf("%s error.type = %q, want %q", tc.method, got, tc.wantStatus)
		}
		if got := getHistAttr(dp, "network.path"); got != tc.wantPath {
			t.Errorf("%s network.path = %q, want %q", tc.method, got, tc.wantPath)
		}
	}
}

type mockStorageClient struct {
	storageClient
	getObjectFn  func(ctx context.Context, params *getObjectParams, opts ...storageOption) (*ObjectAttrs, error)
	newReaderFn  func(ctx context.Context, params *newRangeReaderParams, opts ...storageOption) (*Reader, error)
	newMRDFn     func(ctx context.Context, params *newMultiRangeDownloaderParams, opts ...storageOption) (*MultiRangeDownloader, error)
	openWriterFn func(params *openWriterParams, opts ...storageOption) (internalWriter, error)
}

func (m *mockStorageClient) GetObject(ctx context.Context, params *getObjectParams, opts ...storageOption) (*ObjectAttrs, error) {
	if m.getObjectFn != nil {
		return m.getObjectFn(ctx, params, opts...)
	}
	return nil, nil
}

func (m *mockStorageClient) NewRangeReader(ctx context.Context, params *newRangeReaderParams, opts ...storageOption) (*Reader, error) {
	if m.newReaderFn != nil {
		return m.newReaderFn(ctx, params, opts...)
	}
	return nil, nil
}

type mockInternalMRD struct {
	bytesRead int64
	ctx       context.Context
	closeErr  error
}

func (m *mockInternalMRD) add(output io.Writer, offset, length int64, callback func(int64, int64, error)) {
}
func (m *mockInternalMRD) close(err error) error       { return m.closeErr }
func (m *mockInternalMRD) wait()                       {}
func (m *mockInternalMRD) getHandle() []byte           { return nil }
func (m *mockInternalMRD) getPermanentError() error    { return nil }
func (m *mockInternalMRD) getSpanCtx() context.Context { return m.ctx }
func (m *mockInternalMRD) getBytesRead() int64         { return m.bytesRead }

func (m *mockStorageClient) NewMultiRangeDownloader(ctx context.Context, params *newMultiRangeDownloaderParams, opts ...storageOption) (*MultiRangeDownloader, error) {
	if m.newMRDFn != nil {
		return m.newMRDFn(ctx, params, opts...)
	}
	return nil, nil
}
func (m *mockStorageClient) OpenWriter(params *openWriterParams, opts ...storageOption) (internalWriter, error) {
	if m.openWriterFn != nil {
		return m.openWriterFn(params, opts...)
	}
	return nil, nil
}

type mockInternalWriter struct {
	internalWriter
	writeFn func([]byte) (int, error)
	closeFn func() error
}

func (m *mockInternalWriter) Write(p []byte) (n int, err error) {
	if m.writeFn != nil {
		return m.writeFn(p)
	}
	return len(p), nil
}

func (m *mockInternalWriter) Close() error {
	if m.closeFn != nil {
		return m.closeFn()
	}
	return nil
}

func TestStandardMetricsRecording(t *testing.T) {
	ctx := context.Background()
	cm, mr := newTestMetrics(t, false)

	// Create mock storageClient.
	mock := &mockStorageClient{}
	wrapped := &metricsStorageClient{
		storageClient: mock,
		metrics:       cm,
		isHTTP:        false,
	}

	client := &Client{
		tc: wrapped,
	}

	// Test GetObject (unary).
	mock.getObjectFn = func(ctx context.Context, params *getObjectParams, opts ...storageOption) (*ObjectAttrs, error) {
		return &ObjectAttrs{Name: params.object}, nil
	}
	_, err := client.Bucket("my-bucket").Object("my-object").Attrs(ctx)
	if err != nil {
		t.Fatalf("Attrs: %v", err)
	}

	// Test Reader (ReadObject).
	mock.newReaderFn = func(ctx context.Context, params *newRangeReaderParams, opts ...storageOption) (*Reader, error) {
		return &Reader{
			reader: io.NopCloser(bytes.NewReader([]byte("hello"))),
			ctx:    ctx,
		}, nil
	}
	r, err := client.Bucket("my-bucket").Object("my-object").NewReader(ctx)
	if err != nil {
		t.Fatalf("NewReader: %v", err)
	}
	buf := make([]byte, 5)
	n, err := r.Read(buf)
	if err != nil && err != io.EOF {
		t.Fatalf("Read: %v", err)
	}
	if n != 5 || string(buf) != "hello" {
		t.Errorf("got %q, want %q", string(buf), "hello")
	}
	r.Close()

	// Test NewRangeReader directly (distinguishing Object.NewRangeReader from Object.NewReader).
	rr, err := client.Bucket("my-bucket").Object("my-object").NewRangeReader(ctx, 0, 5)
	if err != nil {
		t.Fatalf("NewRangeReader: %v", err)
	}
	if _, err := rr.Read(buf); err != nil && err != io.EOF {
		t.Fatalf("Range Read: %v", err)
	}
	rr.Close()

	// Test Writer (WriteObject).
	donec := make(chan struct{})
	close(donec) // pre-close it so Close doesn't block
	mock.openWriterFn = func(params *openWriterParams, opts ...storageOption) (internalWriter, error) {
		params.setObj(&ObjectAttrs{Name: "my-object", Size: 11})
		return &mockInternalWriter{
			writeFn: func(p []byte) (int, error) {
				return len(p), nil
			},
			closeFn: func() error {
				return nil
			},
		}, nil
	}
	w := client.Bucket("my-bucket").Object("my-object").NewWriter(ctx)
	w.ChunkSize = 0
	w.donec = donec
	n, err = w.Write([]byte("hello world"))
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	if n != 11 {
		t.Errorf("got write size %d, want 11", n)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Test MultiRangeDownloader (exercising the real stream interceptor for BidiReadObject
	// when closed before RecvMsg completes).
	_, streamInterceptor := metricsInterceptors(cm)
	mock.newMRDFn = func(ctx context.Context, params *newMultiRangeDownloaderParams, opts ...storageOption) (*MultiRangeDownloader, error) {
		_, err := streamInterceptor(ctx, &grpc.StreamDesc{ServerStreams: true, ClientStreams: true}, nil, "/google.storage.v2.Storage/BidiReadObject", func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, opts ...grpc.CallOption) (grpc.ClientStream, error) {
			return &mockClientStream{}, nil
		})
		if err != nil {
			return nil, err
		}
		return &MultiRangeDownloader{
			impl: &mockInternalMRD{bytesRead: 42, ctx: ctx},
		}, nil
	}
	mrd, err := client.Bucket("my-bucket").Object("my-object").NewMultiRangeDownloader(ctx)
	if err != nil {
		t.Fatalf("NewMultiRangeDownloader: %v", err)
	}
	if err := mrd.Close(); err != nil {
		t.Fatalf("mrd.Close: %v", err)
	}

	// Verify the metrics.
	metricsMap := collectMetrics(t, mr)

	// Check gcp.client.request.duration.
	if m, ok := metricsMap["gcp.client.request.duration"]; !ok {
		t.Errorf("metric gcp.client.request.duration not found")
	} else {
		hist, ok := m.Data.(metricdata.Histogram[float64])
		if !ok {
			t.Fatalf("gcp.client.request.duration: got %T, want Histogram[float64]", m.Data)
		}
		if len(hist.DataPoints) != 5 {
			t.Errorf("expected 5 datapoints for gcp.client.request.duration, got %d", len(hist.DataPoints))
		}
		ops := make(map[string]bool)
		methods := make(map[string]bool)
		clientMethods := make(map[string]bool)
		for _, dp := range hist.DataPoints {
			assertExactAttrKeys(t, m.Name, dp.Attributes,
				"error.type", "gcp.client.method", "gcp.storage.operation", "rpc.method", "rpc.system.name", "server.address")
			ops[getHistAttr(dp, "gcp.storage.operation")] = true
			methods[getHistAttr(dp, "rpc.method")] = true
			clientMethods[getHistAttr(dp, "gcp.client.method")] = true
		}
		if !ops["GetObject"] || !ops["ReadObject"] || !ops["WriteObject"] {
			t.Errorf("expected gcp.storage.operation GetObject, ReadObject, WriteObject, got %v", ops)
		}
		if !methods["google.storage.v2.Storage/GetObject"] || !methods["google.storage.v2.Storage/ReadObject"] || !methods["google.storage.v2.Storage/BidiReadObject"] || !methods["google.storage.v2.Storage/WriteObject"] {
			t.Errorf("expected fully-qualified rpc.method (including BidiReadObject) on gcp.client.request.duration, got %v", methods)
		}
		if !clientMethods["Object.Attrs"] || !clientMethods["Object.NewReader"] || !clientMethods["Object.NewRangeReader"] || !clientMethods["Object.NewWriter"] || !clientMethods["Object.NewMultiRangeDownloader"] {
			t.Errorf("expected gcp.client.method on gcp.client.request.duration, got %v", clientMethods)
		}
	}

	// Check gcp.storage.client.operations.
	if m, ok := metricsMap["gcp.storage.client.operations"]; !ok {
		t.Errorf("metric gcp.storage.client.operations not found")
	} else {
		sum, ok := m.Data.(metricdata.Sum[int64])
		if !ok {
			t.Fatalf("gcp.storage.client.operations: got %T, want Sum[int64]", m.Data)
		}
		if len(sum.DataPoints) != 5 {
			t.Errorf("expected 5 datapoints for gcp.storage.client.operations, got %d", len(sum.DataPoints))
		}
		for _, dp := range sum.DataPoints {
			assertExactAttrKeys(t, m.Name, dp.Attributes,
				"error.type", "gcp.client.method", "gcp.storage.operation", "rpc.system.name", "server.address")
			if got := getAttr(dp, "gcp.storage.operation"); got == "" {
				t.Errorf("expected gcp.storage.operation on gcp.storage.client.operations")
			}
			if got := getAttr(dp, "gcp.client.method"); got == "" {
				t.Errorf("expected gcp.client.method on gcp.storage.client.operations")
			}
		}
	}

	// Check gcp.storage.client.response.body.size.
	if m, ok := metricsMap["gcp.storage.client.response.body.size"]; !ok {
		t.Errorf("metric gcp.storage.client.response.body.size not found")
	} else {
		hist, ok := m.Data.(metricdata.Histogram[int64])
		if !ok {
			t.Fatalf("response.body.size: got %T, want Histogram[int64]", m.Data)
		}
		if len(hist.DataPoints) != 3 {
			t.Fatalf("expected 3 datapoints for response body size (NewReader, NewRangeReader, and MRD), got %d", len(hist.DataPoints))
		}
		var totalSum int64
		for _, dp := range hist.DataPoints {
			totalSum += dp.Sum
			assertExactAttrKeys(t, m.Name, dp.Attributes,
				"gcp.client.method", "gcp.storage.operation", "rpc.system.name", "server.address")
		}
		if totalSum != 52 {
			t.Errorf("expected total sum 52, got %d", totalSum)
		}
	}

	// Check gcp.storage.client.request.body.size.
	if m, ok := metricsMap["gcp.storage.client.request.body.size"]; !ok {
		t.Errorf("metric gcp.storage.client.request.body.size not found")
	} else {
		hist, ok := m.Data.(metricdata.Histogram[int64])
		if !ok {
			t.Fatalf("request.body.size: got %T, want Histogram[int64]", m.Data)
		}
		if len(hist.DataPoints) != 1 {
			t.Fatalf("expected 1 datapoint for request body size, got %d", len(hist.DataPoints))
		}
		dp := hist.DataPoints[0]
		if dp.Sum != 11 {
			t.Errorf("expected sum 11, got %d", dp.Sum)
		}
		assertExactAttrKeys(t, m.Name, dp.Attributes,
			"gcp.client.method", "gcp.storage.operation", "rpc.system.name", "server.address")
		if v, _ := dp.Attributes.Value("gcp.storage.operation"); v.AsString() != "WriteObject" {
			t.Errorf("expected gcp.storage.operation WriteObject, got %q", v.AsString())
		}
		if v, _ := dp.Attributes.Value("gcp.client.method"); v.AsString() != "Object.NewWriter" {
			t.Errorf("expected gcp.client.method Object.NewWriter, got %q", v.AsString())
		}
	}
}

func TestGetLogicalMethod(t *testing.T) {
	var nilState *metricsState
	nilState.setRPCMethod("google.storage.v2.Storage/GetObject") // nil receiver must be a no-op

	for _, tc := range []struct {
		in   string
		want string
	}{
		{in: "GetObject", want: "GetObject"},
		{in: "/google.storage.v2.Storage/GetObject", want: "GetObject"},
		{in: "/google.storage.v2.Storage/BidiReadObject", want: "ReadObject"},
		{in: "/google.storage.v2.Storage/BidiWriteObject", want: "WriteObject"},
		{in: "/google.storage.v2.Storage/StartResumableWrite", want: "WriteObject"},
		{in: "/google.storage.v2.Storage/QueryWriteStatus", want: "WriteObject"},
		{in: "/google.storage.v2.Storage/CancelResumableWrite", want: "WriteObject"},
	} {
		if got := getLogicalMethod(tc.in); got != tc.want {
			t.Errorf("getLogicalMethod(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestOperationDuration_HTTPRPCMethodFallback(t *testing.T) {
	ctx := context.Background()
	cm, mr := newTestMetrics(t, false)

	// An HTTP operation without an operation span falls back to the v2-qualified
	// rpc.method and defaultClientMethods for gcp.client.method.
	ctx, state := cm.startOperation(ctx, "GetHMACKey", true)
	state.recordOp(ctx, nil)

	found := false
	for _, m := range collectMetrics(t, mr) {
		if m.Name != "gcp.client.request.duration" {
			continue
		}
		found = true
		hist, ok := m.Data.(metricdata.Histogram[float64])
		if !ok {
			t.Fatalf("expected Histogram data, got %T", m.Data)
		}
		if len(hist.DataPoints) != 1 {
			t.Fatalf("expected 1 datapoint, got %d", len(hist.DataPoints))
		}
		dp := hist.DataPoints[0]
		assertExactAttrKeys(t, m.Name, dp.Attributes,
			"error.type", "gcp.client.method", "gcp.storage.operation", "rpc.method", "rpc.system.name", "server.address")
		for key, want := range map[string]string{
			"rpc.system.name":       "http",
			"gcp.storage.operation": "GetHMACKey",
			"gcp.client.method":     "HMACKey.Get",
			"rpc.method":            "google.storage.v2.Storage/GetHMACKey",
		} {
			if got := getHistAttr(dp, key); got != want {
				t.Errorf("%s = %q, want %q", key, got, want)
			}
		}
	}
	if !found {
		t.Errorf("metric gcp.client.request.duration not found")
	}
}

func TestRecordTTFB_MetadataOnly(t *testing.T) {
	for _, method := range []string{
		"/google.storage.v2.Storage/ReadObject",
		"/google.storage.v2.Storage/BidiReadObject",
	} {
		t.Run(method, func(t *testing.T) {
			ctx := context.Background()
			cm, mr := newTestMetrics(t, false)

			w := &wrappedClientStream{
				metrics:   cm,
				ctx:       ctx,
				method:    method,
				startTime: time.Now(),
			}

			// First response with only metadata should trigger TTFB.
			w.maybeRecordTTFB()

			if !w.recordedTTFB.Load() {
				t.Errorf("maybeRecordTTFB did not trigger TTFB for metadata-only ReadObjectResponse")
			}

			foundTTFB := false
			for _, m := range collectMetrics(t, mr) {
				if m.Name == "gcp.storage.client.ttfb" {
					hist, ok := m.Data.(metricdata.Histogram[float64])
					if !ok {
						t.Fatalf("ttfb: got %T, want Histogram[float64]", m.Data)
					}
					if len(hist.DataPoints) == 1 {
						foundTTFB = true
						assertExactAttrKeys(t, m.Name, hist.DataPoints[0].Attributes,
							"gcp.storage.operation", "network.path", "rpc.system.name", "server.address")
						if got := getHistAttr(hist.DataPoints[0], "gcp.storage.operation"); got != "ReadObject" {
							t.Errorf("ttfb gcp.storage.operation = %q, want ReadObject", got)
						}
					}
				}
			}
			if !foundTTFB {
				t.Errorf("expected gcp.storage.client.ttfb datapoint")
			}
		})
	}
}

type concurrentFlushMockStream struct {
	mockClientStream
	onFlushSend func()
	sendErr     error
}

func (c *concurrentFlushMockStream) SendMsg(msg interface{}) error {
	if req, ok := msg.(*storagepb.BidiWriteObjectRequest); ok && (req.GetFinishWrite() || req.GetStateLookup()) && c.onFlushSend != nil {
		fn := c.onFlushSend
		c.onFlushSend = nil
		fn()
	}
	return c.sendErr
}

func (c *concurrentFlushMockStream) CloseSend() error {
	return nil
}

func TestTTFB_ClientObservedReadsAndWrites(t *testing.T) {
	setup := func(t *testing.T) (context.Context, *sdkmetric.ManualReader, *clientMetrics) {
		t.Helper()
		ctx := context.Background()
		mr := sdkmetric.NewManualReader()
		provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(mr))
		t.Cleanup(func() { _ = provider.Shutdown(ctx) })

		cm, _, err := initMetrics(ctx, "project-id", "JSON", &storageConfig{
			enableOtelMetrics: true,
			meterProvider:     provider,
		})
		if err != nil {
			t.Fatalf("initMetrics: %v", err)
		}
		return ctx, mr, cm
	}

	collectTTFB := func(t *testing.T, ctx context.Context, mr *sdkmetric.ManualReader) []metricdata.HistogramDataPoint[float64] {
		t.Helper()
		for _, m := range collectMetrics(t, mr) {
			if m.Name == "gcp.storage.client.ttfb" {
				return m.Data.(metricdata.Histogram[float64]).DataPoints
			}
		}
		return nil
	}

	newWriteStream := func(ctx context.Context, cm *clientMetrics, method string, cs grpc.ClientStream, start time.Time) *wrappedClientStream {
		return &wrappedClientStream{
			ClientStream:  cs,
			metrics:       cm,
			ctx:           ctx,
			method:        method,
			isWrite:       isWriteStreamMethod(method),
			host:          "storage.googleapis.com",
			startTime:     start,
			serverStreams: method == "/google.storage.v2.Storage/BidiWriteObject",
			clientStreams: true,
		}
	}

	t.Run("HTTP download records TTFB before body Read", func(t *testing.T) {
		ctx, mr, cm := setup(t)

		releaseBody := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			<-releaseBody
			_, _ = w.Write([]byte("hello"))
		}))
		defer server.Close()

		hc := &http.Client{Transport: &metricsRoundTripper{base: http.DefaultTransport, metrics: cm}}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/storage/v1/b/bkt/o/obj?alt=media", nil)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		resp, err := hc.Do(req)
		if err != nil {
			close(releaseBody)
			t.Fatalf("Do: %v", err)
		}

		// TTFB must already be recorded upon receiving response headers, before Read() is called.
		dps := collectTTFB(t, ctx, mr)
		if len(dps) != 1 || dps[0].Count != 1 {
			close(releaseBody)
			_ = resp.Body.Close()
			t.Fatalf("expected 1 ttfb sample before resp.Body.Read(), got %+v", dps)
		}

		close(releaseBody)
		if _, err := io.ReadAll(resp.Body); err != nil {
			t.Fatalf("ReadAll: %v", err)
		}
		_ = resp.Body.Close()

		if dpsAfter := collectTTFB(t, ctx, mr); len(dpsAfter) != 1 || dpsAfter[0].Count != 1 {
			t.Fatalf("expected ttfb count to remain 1 after body Close(), got %+v", dpsAfter)
		}
	})

	t.Run("HTTP upload measures from WroteRequest to GotFirstResponseByte", func(t *testing.T) {
		ctx, mr, cm := setup(t)

		gotFirstChunk := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			buf := make([]byte, 7)
			if _, err := io.ReadFull(r.Body, buf); err == nil {
				close(gotFirstChunk)
			}
			_, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"name":"obj"}`))
		}))
		defer server.Close()

		pr, pw := io.Pipe()
		const uploadInterval = 50 * time.Millisecond
		go func() {
			_, _ = pw.Write([]byte("chunk-1"))
			<-gotFirstChunk
			<-time.After(uploadInterval)
			_, _ = pw.Write([]byte("chunk-2"))
			_ = pw.Close()
		}()

		hc := &http.Client{Transport: &metricsRoundTripper{base: http.DefaultTransport, metrics: cm}}
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, server.URL+"/upload/storage/v1/b/bkt/o?uploadType=resumable&upload_id=123", pr)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		beforeDo := time.Now()
		resp, err := hc.Do(req)
		totalDo := time.Since(beforeDo).Seconds()
		if err != nil {
			t.Fatalf("Do: %v", err)
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()

		dps := collectTTFB(t, ctx, mr)
		if len(dps) != 1 || dps[0].Count != 1 {
			t.Fatalf("expected 1 ttfb datapoint, got %+v", dps)
		}
		// Since WroteRequest occurs after uploadInterval elapses past startTime,
		// totalDo - ttfb >= uploadInterval regardless of scheduler jitter.
		if totalDo-dps[0].Sum < 0.045 {
			t.Errorf("HTTP upload ttfb = %vs out of totalDo = %vs; expected upload streaming interval (>= 45ms) to be excluded", dps[0].Sum, totalDo)
		}
	})

	t.Run("HTTP error response records TTFB while failed round trip omits TTFB", func(t *testing.T) {
		ctx, mr, cm := setup(t)

		hcFail := &http.Client{Transport: &metricsRoundTripper{base: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return nil, &url.Error{Op: "Get", URL: r.URL.String(), Err: errors.New("connection refused")}
		}), metrics: cm}}
		reqFail, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://storage.googleapis.com/storage/v1/b/bkt/o/obj", nil)
		_, _ = hcFail.Do(reqFail)

		if dps := collectTTFB(t, ctx, mr); len(dps) != 0 {
			t.Fatalf("expected 0 ttfb datapoints on failed HTTP round trip, got %+v", dps)
		}

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":404}}`))
		}))
		defer server.Close()

		hc404 := &http.Client{Transport: &metricsRoundTripper{base: http.DefaultTransport, metrics: cm}}
		req404, _ := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/storage/v1/b/bkt/o/missing", nil)
		resp, err := hc404.Do(req404)
		if err != nil {
			t.Fatalf("Do(404): %v", err)
		}
		_ = resp.Body.Close()

		if dps := collectTTFB(t, ctx, mr); len(dps) != 1 || dps[0].Count != 1 {
			t.Fatalf("expected 1 ttfb datapoint on HTTP 404 response, got %+v", dps)
		}
	})

	t.Run("HTTP trace hook edge cases", func(t *testing.T) {
		const (
			uploadURL   = "https://storage.googleapis.com/upload/storage/v1/b/bkt/o?uploadType=resumable&upload_id=123"
			downloadURL = "https://storage.googleapis.com/storage/v1/b/bkt/o/obj?alt=media"
			hookDelay   = 50 * time.Millisecond
		)
		for _, tc := range []struct {
			name        string
			method      string
			url         string
			body        []byte
			statusCode  int
			fire        func(*httptrace.ClientTrace)
			wantCount   uint64
			wantZeroSum bool
			wantMinSum  float64
			wantMaxGap  float64 // require totalElapsed - ttfb >= wantMaxGap when > 0
		}{
			{
				name:       "WroteRequest defer trails GotFirstResponseByte clamps to 0",
				method:     http.MethodPut,
				url:        uploadURL,
				body:       []byte("payload"),
				statusCode: http.StatusOK,
				fire: func(tr *httptrace.ClientTrace) {
					tr.GotFirstResponseByte()
					tr.WroteRequest(httptrace.WroteRequestInfo{})
				},
				wantCount:   1,
				wantZeroSum: true,
			},
			{
				name:       "first byte before body was written skips sample",
				method:     http.MethodPut,
				url:        uploadURL,
				body:       []byte("payload"),
				statusCode: http.StatusOK,
				fire: func(tr *httptrace.ClientTrace) {
					tr.GotFirstResponseByte()
				},
				wantCount: 0,
			},
			{
				name:       "failed body write clears earlier WroteRequest anchor",
				method:     http.MethodPut,
				url:        uploadURL,
				body:       []byte("payload"),
				statusCode: http.StatusOK,
				fire: func(tr *httptrace.ClientTrace) {
					tr.WroteRequest(httptrace.WroteRequestInfo{})
					tr.GotFirstResponseByte()
					tr.WroteRequest(httptrace.WroteRequestInfo{Err: errors.New("write: broken pipe")})
				},
				wantCount: 0,
			},
			{
				name:       "transport without trace hooks skips upload sample",
				method:     http.MethodPut,
				url:        uploadURL,
				body:       []byte("payload"),
				statusCode: http.StatusOK,
				wantCount:  0,
			},
			{
				name:       "GetConn clears prior hop trace timestamps before early upload rejection",
				method:     http.MethodPut,
				url:        uploadURL,
				body:       []byte("payload"),
				statusCode: http.StatusPreconditionFailed,
				fire: func(tr *httptrace.ClientTrace) {
					tr.GetConn("oauth2.googleapis.com:443")
					tr.WroteRequest(httptrace.WroteRequestInfo{})
					tr.GotFirstResponseByte()
					tr.GetConn("storage.googleapis.com:443")
					tr.GotFirstResponseByte()
				},
				wantCount: 0,
			},
			{
				name:       "GetConn anchors read TTFB after auth token refresh",
				method:     http.MethodGet,
				url:        downloadURL,
				statusCode: http.StatusOK,
				fire: func(tr *httptrace.ClientTrace) {
					time.Sleep(hookDelay)
					tr.GetConn("storage.googleapis.com:443")
					tr.GotFirstResponseByte()
				},
				wantCount:  1,
				wantMaxGap: 0.045,
			},
			{
				name:       "GetConn clears prior hop firstByteTime on read",
				method:     http.MethodGet,
				url:        downloadURL,
				statusCode: http.StatusOK,
				fire: func(tr *httptrace.ClientTrace) {
					tr.GetConn("oauth2.googleapis.com:443")
					tr.GotFirstResponseByte()
					time.Sleep(hookDelay)
					tr.GetConn("storage.googleapis.com:443")
					time.Sleep(hookDelay)
				},
				wantCount:  1,
				wantMinSum: 0.045,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ctx, mr, cm := setup(t)
				hc := &http.Client{Transport: &metricsRoundTripper{base: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if trace := httptrace.ContextClientTrace(r.Context()); trace != nil && tc.fire != nil {
						tc.fire(trace)
					}
					return &http.Response{StatusCode: tc.statusCode, Body: io.NopCloser(bytes.NewReader(nil)), Header: make(http.Header)}, nil
				}), metrics: cm}}
				var body io.Reader
				if tc.body != nil {
					body = bytes.NewReader(tc.body)
				}
				req, err := http.NewRequestWithContext(ctx, tc.method, tc.url, body)
				if err != nil {
					t.Fatalf("NewRequest: %v", err)
				}
				beforeDo := time.Now()
				resp, err := hc.Do(req)
				totalElapsed := time.Since(beforeDo).Seconds()
				if err != nil {
					t.Fatalf("Do: %v", err)
				}
				_ = resp.Body.Close()

				dps := collectTTFB(t, ctx, mr)
				var got uint64
				for _, dp := range dps {
					got += dp.Count
				}
				if got != tc.wantCount {
					t.Fatalf("ttfb sample count = %d, want %d", got, tc.wantCount)
				}
				if tc.wantZeroSum && dps[0].Sum != 0 {
					t.Errorf("expected clamped ttfb = 0s, got %vs", dps[0].Sum)
				}
				if tc.wantMinSum > 0 && dps[0].Sum < tc.wantMinSum {
					t.Errorf("ttfb = %vs, want >= %vs", dps[0].Sum, tc.wantMinSum)
				}
				if tc.wantMaxGap > 0 && totalElapsed-dps[0].Sum < tc.wantMaxGap {
					t.Errorf("ttfb = %vs with totalElapsed = %vs; expected delay >= %vs to be excluded", dps[0].Sum, totalElapsed, tc.wantMaxGap)
				}
			})
		}
	})

	t.Run("gRPC BidiWriteObject pipelined flush does not overwrite the first flush anchor", func(t *testing.T) {
		ctx, mr, cm := setup(t)
		w := newWriteStream(ctx, cm, "/google.storage.v2.Storage/BidiWriteObject", &concurrentFlushMockStream{}, time.Now())

		if err := w.SendMsg(&storagepb.BidiWriteObjectRequest{WriteOffset: 0, StateLookup: true}); err != nil {
			t.Fatalf("SendMsg first flush: %v", err)
		}
		firstAnchor := w.firstFlushNs.Load()
		if firstAnchor == 0 {
			t.Fatalf("expected firstFlushNs to be set on first flush")
		}
		// Both flushes are sent before the first response is received.
		if err := w.SendMsg(&storagepb.BidiWriteObjectRequest{WriteOffset: 1024, FinishWrite: true}); err != nil {
			t.Fatalf("SendMsg second flush: %v", err)
		}
		if err := w.CloseSend(); err != nil {
			t.Fatalf("CloseSend: %v", err)
		}
		if got := w.firstFlushNs.Load(); got != firstAnchor {
			t.Errorf("pipelined FinishWrite or CloseSend overwrote the first flush anchor")
		}
		if err := w.RecvMsg(&storagepb.BidiWriteObjectResponse{}); err != nil {
			t.Fatalf("RecvMsg: %v", err)
		}
		if dps := collectTTFB(t, ctx, mr); len(dps) != 1 || dps[0].Count != 1 {
			t.Fatalf("expected 1 ttfb datapoint, got %+v", dps)
		}
	})

	t.Run("gRPC BidiWriteObject anchors first flush when RecvMsg runs during SendMsg", func(t *testing.T) {
		ctx, mr, cm := setup(t)

		recvReady := make(chan struct{})
		recvDone := make(chan error, 1)
		mockStream := &concurrentFlushMockStream{
			onFlushSend: func() {
				// Unblock RecvMsg inside ClientStream.SendMsg before SendMsg returns
				// so the anchor must already be stamped.
				close(recvReady)
				<-recvDone
			},
		}
		w := newWriteStream(ctx, cm, "/google.storage.v2.Storage/BidiWriteObject", mockStream, time.Now().Add(-2*time.Second))

		if err := w.SendMsg(&storagepb.BidiWriteObjectRequest{WriteOffset: 0}); err != nil {
			t.Fatalf("SendMsg non-flush: %v", err)
		}
		if w.firstFlushNs.Load() != 0 {
			t.Fatalf("expected firstFlushNs to remain 0 after non-flush frame")
		}

		go func() {
			<-recvReady
			recvDone <- w.RecvMsg(&storagepb.BidiWriteObjectResponse{})
		}()

		beforeFlush := time.Now()
		if err := w.SendMsg(&storagepb.BidiWriteObjectRequest{WriteOffset: 1024, StateLookup: true}); err != nil {
			t.Fatalf("SendMsg first flush: %v", err)
		}
		dps := collectTTFB(t, ctx, mr)
		if len(dps) != 1 || dps[0].Count != 1 {
			t.Fatalf("expected 1 ttfb datapoint, got %+v", dps)
		}
		if maxExpected := time.Since(beforeFlush).Seconds(); dps[0].Sum > maxExpected || dps[0].Sum >= 1.0 {
			t.Errorf("BidiWriteObject ttfb = %vs, want <= %vs (and < 1.0s)", dps[0].Sum, maxExpected)
		}
	})

	t.Run("gRPC BidiWriteObject re-stamps flush anchor after slow SendMsg", func(t *testing.T) {
		ctx, mr, cm := setup(t)
		const sendDelay = 50 * time.Millisecond
		mockStream := &concurrentFlushMockStream{
			onFlushSend: func() {
				time.Sleep(sendDelay)
			},
		}
		w := newWriteStream(ctx, cm, "/google.storage.v2.Storage/BidiWriteObject", mockStream, time.Now().Add(-2*time.Second))

		beforeSend := time.Now()
		if err := w.SendMsg(&storagepb.BidiWriteObjectRequest{WriteOffset: 1024, StateLookup: true}); err != nil {
			t.Fatalf("SendMsg: %v", err)
		}
		if err := w.RecvMsg(&storagepb.BidiWriteObjectResponse{}); err != nil {
			t.Fatalf("RecvMsg: %v", err)
		}
		totalElapsed := time.Since(beforeSend).Seconds()

		dps := collectTTFB(t, ctx, mr)
		if len(dps) != 1 || dps[0].Count != 1 {
			t.Fatalf("expected 1 ttfb datapoint, got %+v", dps)
		}
		if totalElapsed-dps[0].Sum < 0.045 {
			t.Errorf("BidiWriteObject ttfb = %vs with totalElapsed = %vs; expected SendMsg delay >= 0.045s to be excluded", dps[0].Sum, totalElapsed)
		}
	})

	t.Run("gRPC BidiWriteObject clears flush anchor when SendMsg fails", func(t *testing.T) {
		ctx, _, cm := setup(t)
		sendErr := errors.New("send failed")
		w := newWriteStream(ctx, cm, "/google.storage.v2.Storage/BidiWriteObject", &concurrentFlushMockStream{sendErr: sendErr}, time.Now())

		if err := w.SendMsg(&storagepb.BidiWriteObjectRequest{WriteOffset: 0, StateLookup: true}); !errors.Is(err, sendErr) {
			t.Fatalf("SendMsg err = %v, want %v", err, sendErr)
		}
		if got := w.firstFlushNs.Load(); got != 0 {
			t.Errorf("expected firstFlushNs to be cleared on send error, got %v", got)
		}
	})

	t.Run("gRPC BidiWriteObject append takeover with typed-nil Data anchors TTFB", func(t *testing.T) {
		ctx, mr, cm := setup(t)

		// Construct the takeover probe via bidiWriteObjectRequest with nil buf so
		// req.Data holds a typed-nil *BidiWriteObjectRequest_ChecksummedData.
		probe := bidiWriteObjectRequest(gRPCBidiWriteRequest{}, nil, nil)
		proto.Merge(probe, &storagepb.BidiWriteObjectRequest{
			FirstMessage: &storagepb.BidiWriteObjectRequest_AppendObjectSpec{
				AppendObjectSpec: &storagepb.AppendObjectSpec{Bucket: "projects/_/buckets/bkt", Object: "obj", Generation: 42},
			},
		})
		if !isWriteFlushMsg(probe) {
			t.Fatalf("expected isWriteFlushMsg(probe) = true for append-takeover probe with typed-nil Data")
		}

		w := newWriteStream(ctx, cm, "/google.storage.v2.Storage/BidiWriteObject", &concurrentFlushMockStream{}, time.Now().Add(-2*time.Second))
		beforeProbe := time.Now()
		if err := w.SendMsg(probe); err != nil {
			t.Fatalf("SendMsg(probe): %v", err)
		}
		if err := w.RecvMsg(&storagepb.BidiWriteObjectResponse{}); err != nil {
			t.Fatalf("RecvMsg: %v", err)
		}

		dps := collectTTFB(t, ctx, mr)
		if len(dps) != 1 || dps[0].Count != 1 {
			t.Fatalf("expected 1 ttfb datapoint, got %+v", dps)
		}
		if maxExpected := time.Since(beforeProbe).Seconds(); dps[0].Sum > maxExpected || dps[0].Sum >= 1.0 {
			t.Errorf("append takeover ttfb = %vs, want <= %vs (and < 1.0s)", dps[0].Sum, maxExpected)
		}
	})

	t.Run("gRPC WriteObject CloseSend anchors TTFB when no prior FinishWrite was sent", func(t *testing.T) {
		ctx, mr, cm := setup(t)
		w := newWriteStream(ctx, cm, "/google.storage.v2.Storage/WriteObject", &concurrentFlushMockStream{}, time.Now().Add(-2*time.Second))

		if err := w.SendMsg(&storagepb.WriteObjectRequest{WriteOffset: 0}); err != nil {
			t.Fatalf("SendMsg: %v", err)
		}
		beforeClose := time.Now()
		if err := w.CloseSend(); err != nil {
			t.Fatalf("CloseSend: %v", err)
		}
		if err := w.RecvMsg(&storagepb.WriteObjectResponse{}); err != nil {
			t.Fatalf("RecvMsg: %v", err)
		}

		dps := collectTTFB(t, ctx, mr)
		if len(dps) != 1 || dps[0].Count != 1 {
			t.Fatalf("expected 1 ttfb datapoint, got %+v", dps)
		}
		if maxExpected := time.Since(beforeClose).Seconds(); dps[0].Sum > maxExpected || dps[0].Sum >= 1.0 {
			t.Errorf("WriteObject CloseSend ttfb = %vs, want <= %vs (and < 1.0s)", dps[0].Sum, maxExpected)
		}
	})

	t.Run("gRPC write stream skips TTFB when server responds before any flush", func(t *testing.T) {
		ctx, mr, cm := setup(t)
		w := newWriteStream(ctx, cm, "/google.storage.v2.Storage/BidiWriteObject", &concurrentFlushMockStream{}, time.Now().Add(-2*time.Second))

		if err := w.SendMsg(&storagepb.BidiWriteObjectRequest{WriteOffset: 0}); err != nil {
			t.Fatalf("SendMsg non-flush: %v", err)
		}
		if err := w.RecvMsg(&storagepb.BidiWriteObjectResponse{}); err != nil {
			t.Fatalf("RecvMsg: %v", err)
		}
		if dps := collectTTFB(t, ctx, mr); len(dps) != 0 {
			t.Fatalf("expected 0 ttfb datapoints on unanchored write response, got %+v", dps)
		}
	})

	t.Run("gRPC unary records TTFB only on genuine server responses", func(t *testing.T) {
		t.Run("real server response over bufconn records TTFB", func(t *testing.T) {
			ctx, mr, cm := setup(t)
			unaryInt, _ := metricsInterceptors(cm)

			lis := bufconn.Listen(1024 * 1024)
			srv := grpc.NewServer()
			storagepb.RegisterStorageServer(srv, &storagepb.UnimplementedStorageServer{})
			go func() { _ = srv.Serve(lis) }()
			t.Cleanup(srv.Stop)

			conn, err := grpc.NewClient("passthrough:///bufnet",
				grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() }),
				grpc.WithTransportCredentials(insecure.NewCredentials()),
				grpc.WithUnaryInterceptor(unaryInt),
			)
			if err != nil {
				t.Fatalf("grpc.NewClient: %v", err)
			}
			t.Cleanup(func() { _ = conn.Close() })

			_, err = storagepb.NewStorageClient(conn).GetObject(ctx, &storagepb.GetObjectRequest{Bucket: "projects/_/buckets/bkt", Object: "obj"})
			if status.Code(err) != codes.Unimplemented {
				t.Fatalf("GetObject err = %v, want Unimplemented", err)
			}
			if dps := collectTTFB(t, ctx, mr); len(dps) != 1 || dps[0].Count != 1 {
				t.Errorf("expected 1 ttfb datapoint from server Unimplemented response, got %+v", dps)
			}
		})

		for _, tc := range []struct {
			name        string
			withHeader  bool
			withTrailer bool
			err         error
			wantCount   uint64
		}{
			{name: "successful call without metadata", withHeader: false, err: nil, wantCount: 1},
			{name: "server NotFound with headers", withHeader: true, err: status.Error(codes.NotFound, "object not found"), wantCount: 1},
			{name: "server NotFound with trailers", withTrailer: true, err: status.Error(codes.NotFound, "object not found"), wantCount: 1},
			{name: "local transport closing without metadata", withHeader: false, err: status.Error(codes.Unavailable, "transport is closing"), wantCount: 0},
			{name: "local dial connection refused", withHeader: false, err: status.Error(codes.Unavailable, "connection error: desc = \"transport: Error while dialing: dial tcp: connection refused\""), wantCount: 0},
			{name: "connection reset after server headers", withHeader: true, err: status.Error(codes.Unavailable, "connection error: desc = \"transport: read tcp: connection reset by peer\""), wantCount: 0},
			{name: "client cancel after server headers", withHeader: true, err: status.Error(codes.Canceled, "context canceled"), wantCount: 0},
			{name: "client deadline after server headers", withHeader: true, err: status.Error(codes.DeadlineExceeded, "context deadline exceeded"), wantCount: 0},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ctx, mr, cm := setup(t)
				unaryInt, _ := metricsInterceptors(cm)
				_ = unaryInt(ctx, "/google.storage.v2.Storage/GetObject", nil, nil, nil, func(_ context.Context, _ string, _, _ interface{}, _ *grpc.ClientConn, opts ...grpc.CallOption) error {
					for _, o := range opts {
						if tc.withHeader {
							if h, ok := o.(grpc.HeaderCallOption); ok {
								*h.HeaderAddr = metadata.Pairs(uploadIDHeader, "u-123")
							}
						}
						if tc.withTrailer {
							if tr, ok := o.(grpc.TrailerCallOption); ok {
								*tr.TrailerAddr = metadata.Pairs(uploadIDHeader, "u-123")
							}
						}
					}
					return tc.err
				})

				var got uint64
				for _, dp := range collectTTFB(t, ctx, mr) {
					got += dp.Count
				}
				if got != tc.wantCount {
					t.Errorf("ttfb sample count = %d, want %d", got, tc.wantCount)
				}
			})
		}
	})
}

func TestIsHTTPPayloadUpload(t *testing.T) {
	for _, tc := range []struct {
		name          string
		method        string
		url           string
		body          io.Reader
		logicalMethod string
		want          bool
	}{
		{name: "resumable chunk PUT", method: http.MethodPut, url: "https://storage.googleapis.com/upload/storage/v1/b/bkt/o?uploadType=resumable&upload_id=1", body: bytes.NewReader([]byte("x")), logicalMethod: "WriteObject", want: true},
		{name: "resumable chunk POST", method: http.MethodPost, url: "https://storage.googleapis.com/upload/storage/v1/b/bkt/o?uploadType=resumable&upload_id=1", body: bytes.NewReader([]byte("x")), logicalMethod: "WriteObject", want: true},
		{name: "multipart upload POST", method: http.MethodPost, url: "https://storage.googleapis.com/upload/storage/v1/b/bkt/o?uploadType=multipart", body: bytes.NewReader([]byte("x")), logicalMethod: "WriteObject", want: true},
		{name: "write operation PUT outside the upload path", method: http.MethodPut, url: "https://bkt.storage.googleapis.com/obj?partNumber=1&uploadId=1", body: bytes.NewReader([]byte("x")), logicalMethod: "WriteObject", want: true},
		{name: "resumable session initiation POST", method: http.MethodPost, url: "https://storage.googleapis.com/upload/storage/v1/b/bkt/o?uploadType=resumable", body: bytes.NewReader([]byte("{}")), logicalMethod: "WriteObject", want: false},
		{name: "compose POST with JSON body", method: http.MethodPost, url: "https://storage.googleapis.com/storage/v1/b/bkt/o/obj/compose", body: bytes.NewReader([]byte("{}")), logicalMethod: "ComposeObject", want: false},
		{name: "bucket insert POST with JSON body", method: http.MethodPost, url: "https://storage.googleapis.com/storage/v1/b", body: bytes.NewReader([]byte("{}")), logicalMethod: "CreateBucket", want: false},
		{name: "object PATCH with JSON body", method: http.MethodPatch, url: "https://storage.googleapis.com/storage/v1/b/bkt/o/obj", body: bytes.NewReader([]byte("{}")), logicalMethod: "UpdateObject", want: false},
		{name: "upload PUT without body", method: http.MethodPut, url: "https://storage.googleapis.com/upload/storage/v1/b/bkt/o?uploadType=resumable&upload_id=1", logicalMethod: "WriteObject", want: false},
		{name: "upload PUT with http.NoBody", method: http.MethodPut, url: "https://storage.googleapis.com/upload/storage/v1/b/bkt/o?uploadType=resumable&upload_id=1", body: http.NoBody, logicalMethod: "WriteObject", want: false},
		{name: "download GET", method: http.MethodGet, url: "https://storage.googleapis.com/storage/v1/b/bkt/o/obj?alt=media", logicalMethod: "ReadObject", want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(tc.method, tc.url, tc.body)
			if err != nil {
				t.Fatalf("NewRequest: %v", err)
			}
			if got := isHTTPPayloadUpload(req, tc.logicalMethod); got != tc.want {
				t.Errorf("isHTTPPayloadUpload = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestIsWriteFlushMsg(t *testing.T) {
	appendSpec := &storagepb.BidiWriteObjectRequest_AppendObjectSpec{AppendObjectSpec: &storagepb.AppendObjectSpec{Object: "obj"}}
	appendableNewSpec := &storagepb.BidiWriteObjectRequest_WriteObjectSpec{WriteObjectSpec: &storagepb.WriteObjectSpec{Appendable: proto.Bool(true)}}
	nonAppendableNewSpec := &storagepb.BidiWriteObjectRequest_WriteObjectSpec{WriteObjectSpec: &storagepb.WriteObjectSpec{Appendable: proto.Bool(false)}}
	data := &storagepb.BidiWriteObjectRequest_ChecksummedData{ChecksummedData: &storagepb.ChecksummedData{Content: []byte("x")}}
	for _, tc := range []struct {
		name string
		msg  interface{}
		want bool
	}{
		{name: "bidi data only", msg: &storagepb.BidiWriteObjectRequest{Data: data}, want: false},
		{name: "bidi flush without finish or lookup", msg: &storagepb.BidiWriteObjectRequest{Data: data, Flush: true}, want: false},
		{name: "bidi finish_write", msg: &storagepb.BidiWriteObjectRequest{Data: data, FinishWrite: true}, want: true},
		{name: "bidi state_lookup", msg: &storagepb.BidiWriteObjectRequest{StateLookup: true}, want: true},
		{name: "bidi append spec without data", msg: &storagepb.BidiWriteObjectRequest{FirstMessage: appendSpec}, want: true},
		{name: "bidi append spec with inline data", msg: &storagepb.BidiWriteObjectRequest{FirstMessage: appendSpec, Data: data}, want: true},
		{name: "bidi new appendable write spec with inline data", msg: &storagepb.BidiWriteObjectRequest{FirstMessage: appendableNewSpec, Data: data}, want: true},
		{name: "bidi non-appendable write spec without flush", msg: &storagepb.BidiWriteObjectRequest{FirstMessage: nonAppendableNewSpec, Data: data}, want: false},
		{name: "write data only", msg: &storagepb.WriteObjectRequest{WriteOffset: 1}, want: false},
		{name: "write finish_write", msg: &storagepb.WriteObjectRequest{FinishWrite: true}, want: true},
		{name: "read request", msg: &storagepb.BidiReadObjectRequest{}, want: false},
		{name: "nil message", msg: nil, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := isWriteFlushMsg(tc.msg); got != tc.want {
				t.Errorf("isWriteFlushMsg = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestComputeErrorType(t *testing.T) {
	dnsErr := &net.DNSError{Err: "no such host", Name: "storage.googleapis.com", IsTimeout: true}

	tests := []struct {
		name       string
		err        error
		isHTTP     bool
		statusCode int64
		want       string
	}{
		{name: "dns no such host", err: errors.New("dial tcp: no such host"), want: "DNS_FAILURE"},
		{name: "connection refused", err: errors.New("connection refused"), want: "CONNECTION_ERROR"},
		{name: "connection reset", err: errors.New("connection reset by peer"), want: "CONNECTION_ERROR"},
		{name: "tls bad certificate", err: errors.New("tls: bad certificate"), want: "TLS_FAILURE"},
		{name: "unexpected eof", err: errors.New("unexpected eof"), want: "CONNECTION_ERROR"},
		{name: "context deadline exceeded", err: context.DeadlineExceeded, want: "TIMEOUT"},
		{name: "context canceled", err: context.Canceled, want: "CANCELLED"},
		{name: "grpc not found", err: status.Error(codes.NotFound, "not found"), want: "NOT_FOUND"},
		{name: "ErrObjectNotExist", err: ErrObjectNotExist, isHTTP: true, want: "NOT_FOUND"},
		{name: "ErrBucketNotExist", err: ErrBucketNotExist, want: "NOT_FOUND"},
		{name: "grpc not found with key in object name", err: status.Error(codes.NotFound, "No such object: bucket/my-key"), want: "NOT_FOUND"},
		{name: "http 404 with author in object name", err: &googleapi.Error{Code: 404, Message: "No such object: bucket/author.txt"}, isHTTP: true, want: "NOT_FOUND"},
		{name: "grpc invalid page token", err: status.Error(codes.InvalidArgument, "Invalid page token."), want: "INVALID_ARGUMENT"},
		{name: "grpc unavailable connection reset", err: status.Error(codes.Unavailable, "connection error: connection reset by peer"), want: "CONNECTION_ERROR"},
		{name: "grpc unavailable", err: status.Error(codes.Unavailable, "unavailable"), want: "UNAVAILABLE"},
		{name: "grpc crc32c mismatch", err: status.Error(codes.InvalidArgument, "Object crc32c mismatch: server computed 1234, client provided 5678."), want: "CHECKSUM_MISMATCH"},
		{name: "http 400 crc32c mismatch", err: &googleapi.Error{Code: 400, Message: `Provided CRC32C "AAAAAA==" doesn't match calculated CRC32C "BBBBBB==".`}, isHTTP: true, want: "CHECKSUM_MISMATCH"},
		{name: "client checksum mismatch sentinel", err: fmt.Errorf("%w: bad CRC on read: got %d, want %d", errChecksumMismatch, 1, 2), want: "CHECKSUM_MISMATCH"},
		{name: "http 412 failed precondition", err: &googleapi.Error{Code: 412, Message: "At least one of the pre-conditions you specified did not hold."}, isHTTP: true, want: "FAILED_PRECONDITION"},
		{name: "http 408 deadline exceeded", err: &googleapi.Error{Code: 408}, isHTTP: true, want: "DEADLINE_EXCEEDED"},
		{name: "grpc server deadline exceeded", err: status.Error(codes.DeadlineExceeded, "Deadline exceeded."), want: "DEADLINE_EXCEEDED"},
		{name: "wrapped io.EOF on grpc read", err: fmt.Errorf("read: %w", io.EOF), want: "OK"},

		// HTTP status, url.Error & EOF edge cases.
		{name: "http 429 too many requests", isHTTP: true, statusCode: 429, want: "RESOURCE_EXHAUSTED"},
		{name: "http 502 bad gateway", err: &googleapi.Error{Code: 502}, isHTTP: true, want: "UNAVAILABLE"},
		{name: "http body io.EOF with 200", err: io.EOF, isHTTP: true, statusCode: 200, want: "OK"},
		{name: "http body io.EOF with 404", err: io.EOF, isHTTP: true, statusCode: 404, want: "NOT_FOUND"},
		{name: "http round-trip io.EOF before headers", err: fmt.Errorf("Get \"https://storage.googleapis.com\": %w", io.EOF), isHTTP: true, statusCode: 0, want: "CONNECTION_ERROR"},
		{name: "http ErrUnexpectedEOF", err: io.ErrUnexpectedEOF, isHTTP: true, want: "CONNECTION_ERROR"},
		{name: "url.Error with author bucket and deadline", err: &url.Error{Op: "Get", URL: "https://storage.googleapis.com/b/author-bkt/o/tls-certs", Err: context.DeadlineExceeded}, isHTTP: true, want: "TIMEOUT"},
		{name: "url.Error with author bucket and unknown error", err: &url.Error{Op: "Get", URL: "https://storage.googleapis.com/b/author-bkt/o/tls-certs", Err: errors.New("unexpected failure")}, isHTTP: true, want: "UNKNOWN"},

		// Timeouts & stall watchdogs.
		{name: "grpc client context deadline exceeded", err: status.Error(codes.DeadlineExceeded, "context deadline exceeded"), want: "TIMEOUT"},
		{name: "write stall timeout error", err: &stallTimeoutError{timeout: time.Second, stage: "BidiWriteObject"}, want: "TIMEOUT"},
		// wrappedCallErr.Is matches both context.Canceled and errStallTimeout when the
		// caller cancels ctx during retry backoff after a stall; user cancel wins.
		{name: "user cancel after write stall attempt", err: wrappedCallErr{ctxErr: context.Canceled, wrappedErr: &stallTimeoutError{timeout: time.Second, stage: "BidiWriteObject"}}, want: "CANCELLED"},

		// Authentication failures.
		{name: "credentialError wrapping dial timeout", err: &credentialError{err: errors.New("dial tcp 169.254.169.254:80: i/o timeout")}, isHTTP: true, want: "AUTHENTICATION_ERROR"},
		{name: "grpc per-RPC creds timeout", err: status.Error(codes.Unavailable, "transport: per-RPC creds failed due to error: context deadline exceeded"), want: "AUTHENTICATION_ERROR"},

		// Structured DNS, TCP, and TLS transport errors.
		{name: "dial OpError wrapping DNSError", err: &net.OpError{Op: "dial", Net: "tcp", Err: dnsErr}, isHTTP: true, want: "DNS_FAILURE"},
		{name: "dial OpError wrapping os.ErrDeadlineExceeded", err: &net.OpError{Op: "dial", Net: "tcp", Err: os.ErrDeadlineExceeded}, isHTTP: true, want: "CONNECTION_ERROR"},
		{name: "net.ErrClosed", err: net.ErrClosed, isHTTP: true, want: "CONNECTION_ERROR"},
		{name: "tls unknown authority", err: errors.New("tls: failed to verify certificate: x509: certificate signed by unknown authority"), isHTTP: true, want: "TLS_FAILURE"},
		{name: "grpc authentication handshake failed without tls keyword", err: status.Error(codes.Unavailable, `connection error: desc = "transport: authentication handshake failed: remote error: bad MAC"`), want: "TLS_FAILURE"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := computeErrorType(tc.err, tc.isHTTP, tc.statusCode)
			if got != tc.want {
				t.Errorf("computeErrorType(%v, %v, %v) = %v, want %v", tc.err, tc.isHTTP, tc.statusCode, got, tc.want)
			}
		})
	}

	uerr := &url.Error{Op: "Get", URL: "https://storage.googleapis.com", Err: &credentialError{err: os.ErrDeadlineExceeded}}
	if !uerr.Timeout() || !uerr.Temporary() {
		t.Errorf("url.Error wrapping credentialError(os.ErrDeadlineExceeded): Timeout()=%v, Temporary()=%v; want both true", uerr.Timeout(), uerr.Temporary())
	}
}

func TestExecuteWithReadStallTimeout_RecordsTimeoutMetric(t *testing.T) {
	ctx := context.Background()
	cm, mr := newTestMetrics(t, false)

	unblock := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-unblock
	}))
	defer func() {
		close(unblock)
		server.Close()
	}()

	dm, err := newBucketDelayManager(0.99, 15, 0, time.Millisecond, time.Second)
	if err != nil {
		t.Fatalf("newBucketDelayManager: %v", err)
	}
	client := &http.Client{
		Transport: &metricsRoundTripper{base: http.DefaultTransport, metrics: cm},
	}

	err = executeWithReadStallTimeout(ctx, dm, "my-bucket", func(reqCtx context.Context) error {
		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, server.URL+"/storage/v1/b/my-bucket/o/my-object?alt=media", nil)
		if err != nil {
			return err
		}
		resp, err := client.Do(req)
		if resp != nil {
			resp.Body.Close()
		}
		return err
	}, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("executeWithReadStallTimeout err = %v, want context.DeadlineExceeded", err)
	}

	seen := make(map[string]bool)
	for _, m := range collectMetrics(t, mr) {
		switch m.Name {
		case "gcp.storage.client.attempts", "gcp.storage.client.errors":
			seen[m.Name] = true
			dps := m.Data.(metricdata.Sum[int64]).DataPoints
			if len(dps) != 1 {
				t.Fatalf("%s: got %d data points, want 1", m.Name, len(dps))
			}
			if got := getAttr(dps[0], "error.type"); got != "TIMEOUT" {
				t.Errorf("%s error.type = %q, want TIMEOUT", m.Name, got)
			}
			if got := getAttr(dps[0], "network.path"); got != networkPathCloud {
				t.Errorf("%s network.path = %q, want %q", m.Name, got, networkPathCloud)
			}
		case "http.client.request.duration":
			seen[m.Name] = true
			dps := m.Data.(metricdata.Histogram[float64]).DataPoints
			if len(dps) != 1 {
				t.Fatalf("%s: got %d data points, want 1", m.Name, len(dps))
			}
			if got := getHistAttr(dps[0], "error.type"); got != "TIMEOUT" {
				t.Errorf("%s error.type = %q, want TIMEOUT", m.Name, got)
			}
		}
	}
	for _, name := range []string{"gcp.storage.client.attempts", "gcp.storage.client.errors", "http.client.request.duration"} {
		if !seen[name] {
			t.Errorf("metric %s not recorded", name)
		}
	}
}

func TestRefineCancelled(t *testing.T) {
	readCtx, readCancel := context.WithCancelCause(context.Background())
	readCancel(errReadStallTimeout)

	writeCtx, writeCancel := context.WithCancelCause(context.Background())
	writeCancel(errStallTimeout)

	userCtx, userCancel := context.WithCancel(context.Background())
	userCancel()

	for _, tc := range []struct {
		name      string
		ctx       context.Context
		errorType string
		want      string
	}{
		{name: "read stall timeout cause", ctx: readCtx, errorType: "CANCELLED", want: "TIMEOUT"},
		{name: "write stall timeout cause", ctx: writeCtx, errorType: "CANCELLED", want: "TIMEOUT"},
		{name: "user context cancel", ctx: userCtx, errorType: "CANCELLED", want: "CANCELLED"},
		{name: "non-cancelled error type", ctx: readCtx, errorType: "CONNECTION_ERROR", want: "CONNECTION_ERROR"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := refineCancelled(tc.ctx, tc.errorType); got != tc.want {
				t.Errorf("refineCancelled(ctx, %q) = %q, want %q", tc.errorType, got, tc.want)
			}
		})
	}
}

func TestStripPort(t *testing.T) {
	for _, tc := range []struct {
		name, in, want string
	}{
		{name: "host_and_port", in: "storage.googleapis.com:443", want: "storage.googleapis.com"},
		{name: "dns_three_slash_with_port", in: "dns:///storage.googleapis.com:443", want: "storage.googleapis.com"},
		{name: "c2p_default", in: "google-c2p:///storage.googleapis.com", want: "storage.googleapis.com"},
		{name: "dns_with_authority_and_port", in: "dns://authority/storage.googleapis.com:443", want: "storage.googleapis.com"},
		{name: "ipv6_bracketed_with_port", in: "[::1]:8080", want: "::1"},
		{name: "ipv6_bracketed", in: "[::1]", want: "::1"},
		// DirectPath over Interconnect targets and query/fragment handling.
		{name: "c2p_interconnect_query", in: "google-c2p:///storage-direct.googleapis.com?force-xds", want: "storage-direct.googleapis.com"},
		{name: "c2p_preprod_interconnect_query", in: "google-c2p:///storage-preprod-direct.sandbox.googleapis.com?force-xds", want: "storage-preprod-direct.sandbox.googleapis.com"},
		{name: "c2p_multiple_query_params", in: "google-c2p:///storage-direct.googleapis.com?a=1&force-xds=true", want: "storage-direct.googleapis.com"},
		{name: "c2p_colon_in_query", in: "google-c2p:///storage-direct.googleapis.com?a=1:2", want: "storage-direct.googleapis.com"},
		// Two slashes omit a leading path separator so "/" in the query would
		// be matched by strings.Cut if the query were not stripped first.
		{name: "dns_two_slash_slash_in_query", in: "dns://storage-direct.googleapis.com?foo=a/b", want: "storage-direct.googleapis.com"},
		{name: "embedded_url_in_query", in: "storage.googleapis.com:443?ref=https://example.com/path", want: "storage.googleapis.com"},
		{name: "c2p_query_and_fragment", in: "google-c2p:///storage-direct.googleapis.com?force-xds#frag", want: "storage-direct.googleapis.com"},
		{name: "c2p_fragment", in: "google-c2p:///storage.googleapis.com#frag", want: "storage.googleapis.com"},
		{name: "c2p_port_and_query", in: "google-c2p:///storage-direct.googleapis.com:443?force-xds", want: "storage-direct.googleapis.com"},
		{name: "c2p_ipv6_bracketed_with_query", in: "google-c2p:///[::1]?force-xds", want: "::1"},
		// Boundary and unix-socket targets.
		{name: "c2p_empty_host_with_query", in: "google-c2p:///?force-xds", want: ""},
		{name: "empty", in: "", want: ""},
		{name: "unix_socket", in: "unix:///var/run/storage.sock", want: "var/run/storage.sock"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := stripPort(tc.in); got != tc.want {
				t.Errorf("stripPort(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestMetricsInterceptors_ServerAddressStripsTargetQuery verifies that unary,
// streaming, and operation-level gRPC metrics normalize a DirectPath over
// Interconnect target (which carries "?force-xds") to the bare host name in
// server.address.
func TestMetricsInterceptors_ServerAddressStripsTargetQuery(t *testing.T) {
	const (
		target   = "google-c2p:///storage-direct.googleapis.com?force-xds"
		wantHost = "storage-direct.googleapis.com"
	)

	cm, mr := newTestMetrics(t, true)
	unary, stream := metricsInterceptors(cm)

	// grpc.NewClient is lazy, so no resolver or network dial runs while the
	// connection still supplies cc.Target() to the interceptors.
	cc, err := grpc.NewClient(target, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("grpc.NewClient(%q) failed: %v", target, err)
	}
	t.Cleanup(func() { _ = cc.Close() })

	unaryCtx, unaryState := cm.startOperation(t.Context(), "GetObject", false)
	invoker := func(context.Context, string, any, any, *grpc.ClientConn, ...grpc.CallOption) error {
		return nil
	}
	if err := unary(unaryCtx, "/google.storage.v2.Storage/GetObject", nil, nil, cc, invoker); err != nil {
		t.Fatalf("unary interceptor for %q failed: %v", target, err)
	}
	unaryState.recordOp(unaryCtx, nil)

	streamCtx, streamState := cm.startOperation(t.Context(), "ReadObject", false)
	streamer := func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, opts ...grpc.CallOption) (grpc.ClientStream, error) {
		return &mockClientStream{ctx: ctx, recvErr: io.EOF}, nil
	}
	clientStream, err := stream(streamCtx, &grpc.StreamDesc{ServerStreams: true}, cc, "/google.storage.v2.Storage/ReadObject", streamer)
	if err != nil {
		t.Fatalf("stream interceptor for %q failed: %v", target, err)
	}
	if err := clientStream.RecvMsg(nil); !errors.Is(err, io.EOF) {
		t.Fatalf("stream RecvMsg() = %v, want %v", err, io.EOF)
	}
	streamState.recordOp(streamCtx, nil)

	gotMetrics := collectMetrics(t, mr)
	wantMetrics := []string{
		"rpc.client.call.duration",
		"gcp.client.request.duration",
		"gcp.storage.client.operations",
		"gcp.storage.client.attempts",
		"gcp.storage.client.ttfb",
		"gcp.storage.client.request.active",
	}
	for _, name := range wantMetrics {
		if _, ok := gotMetrics[name]; !ok {
			t.Errorf("collectMetrics() missing expected metric %q", name)
		}
	}

	checkedDatapoints := 0
	seenAttempts := make(map[string]bool)
	seenOperations := make(map[string]bool)
	for name, m := range gotMetrics {
		var attrSets []attribute.Set
		switch d := m.Data.(type) {
		case metricdata.Sum[int64]:
			for _, dp := range d.DataPoints {
				attrSets = append(attrSets, dp.Attributes)
			}
		case metricdata.Histogram[float64]:
			for _, dp := range d.DataPoints {
				attrSets = append(attrSets, dp.Attributes)
			}
		default:
			t.Fatalf("collectMetrics() metric %q has unexpected aggregation type %T", name, m.Data)
		}
		if len(attrSets) == 0 {
			t.Errorf("collectMetrics() metric %q recorded 0 datapoints", name)
		}
		for _, attrs := range attrSets {
			addr, ok := attrs.Value("server.address")
			if !ok {
				t.Errorf("metric %q datapoint missing server.address attribute", name)
				continue
			}
			checkedDatapoints++
			if got := addr.AsString(); got != wantHost {
				t.Errorf("metric %q server.address for target %q = %q, want %q", name, target, got, wantHost)
			}
			if op, ok := attrs.Value("gcp.storage.operation"); ok {
				switch name {
				case "gcp.storage.client.attempts":
					seenAttempts[op.AsString()] = true
				case "gcp.storage.client.operations":
					seenOperations[op.AsString()] = true
				}
			}
		}
	}
	if checkedDatapoints == 0 {
		t.Fatalf("collectMetrics() for target %q recorded 0 datapoints with server.address", target)
	}
	for _, op := range []string{"GetObject", "ReadObject"} {
		if !seenAttempts[op] {
			t.Errorf("gcp.storage.client.attempts missing datapoint for operation %q", op)
		}
		if !seenOperations[op] {
			t.Errorf("gcp.storage.client.operations missing datapoint for operation %q", op)
		}
	}
}

func TestGRPCMetricsStatsHandler(t *testing.T) {
	ctx := context.Background()
	cm, mr := newTestMetrics(t, true)

	var dialTimes sync.Map
	localAddr := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 50000}
	remoteAddr := &net.TCPAddr{IP: net.IPv4(34, 126, 10, 53), Port: 443}
	connKey := dialConnKey(localAddr, remoteAddr)
	dialTimes.Store(connKey, dialInfo{
		doneTime:    time.Now().Add(-5 * time.Millisecond),
		host:        "storage.googleapis.com",
		networkPath: networkPathOfAddr(remoteAddr),
	})

	h := &grpcMetricsStatsHandler{metrics: cm, dialTimes: &dialTimes}
	connCtx := h.TagConn(ctx, &stats.ConnTagInfo{LocalAddr: localAddr, RemoteAddr: remoteAddr})
	if _, ok := dialTimes.Load(connKey); ok {
		t.Errorf("expected TagConn to delete dialTimes entry")
	}
	h.HandleConn(connCtx, &stats.ConnBegin{})

	var foundTLS bool
	for _, m := range collectMetrics(t, mr) {
		if m.Name == "gcp.storage.client.network.tls.handshake.duration" {
			foundTLS = true
			dps := m.Data.(metricdata.Histogram[float64]).DataPoints
			if len(dps) != 1 {
				t.Fatalf("tls.handshake.duration datapoints = %d, want 1", len(dps))
			}
			assertExactAttrKeys(t, m.Name, dps[0].Attributes,
				"network.path", "rpc.system.name", "server.address")
			if got := getHistAttr(dps[0], "network.path"); got != networkPathDirect {
				t.Errorf("tls.handshake.duration network.path = %q, want %q", got, networkPathDirect)
			}
		}
	}
	if !foundTLS {
		t.Errorf("expected gcp.storage.client.network.tls.handshake.duration to be recorded")
	}
}

func TestCountingConn(t *testing.T) {
	cm, mr := newTestMetrics(t, true)

	// Test countingConn records socket-level gcp.storage.client.network.io with
	// network.path and invokes onClose once to clean up dialTimes.
	c1, c2 := net.Pipe()
	defer c2.Close()

	var dialTimes sync.Map
	dialTimes.Store("local-1", dialInfo{doneTime: time.Now(), host: "storage.googleapis.com"})
	var closeCalls int
	cc := newCountingConn(c1, cm.networkIO, "storage.googleapis.com", networkPathDirect, func() {
		closeCalls++
		dialTimes.Delete("local-1")
	})

	done := make(chan error, 1)
	go func() {
		buf := make([]byte, 16)
		if _, err := cc.Read(buf); err != nil {
			done <- err
			return
		}
		_, err := cc.Write([]byte("ping"))
		done <- err
	}()
	if _, err := c2.Write([]byte("0123456789abcdef")); err != nil {
		t.Fatalf("pipe write: %v", err)
	}
	reply := make([]byte, 4)
	if _, err := io.ReadFull(c2, reply); err != nil {
		t.Fatalf("pipe read: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("countingConn I/O: %v", err)
	}
	if err := cc.Close(); err != nil {
		t.Fatalf("countingConn.Close: %v", err)
	}
	_ = cc.Close()
	if closeCalls != 1 {
		t.Errorf("onClose called %d times, want 1", closeCalls)
	}
	if _, ok := dialTimes.Load("local-1"); ok {
		t.Errorf("expected countingConn.Close to delete dialTimes entry")
	}

	var ingress, egress int64
	for _, m := range collectMetrics(t, mr) {
		if m.Name == "gcp.storage.client.network.io" {
			sum := m.Data.(metricdata.Sum[int64])
			for _, dp := range sum.DataPoints {
				assertExactAttrKeys(t, m.Name, dp.Attributes,
					"network.io.direction", "network.path", "rpc.system.name", "server.address")
				if got := getAttr(dp, "network.path"); got != networkPathDirect {
					t.Errorf("network.path = %q, want %q", got, networkPathDirect)
				}
				switch getAttr(dp, "network.io.direction") {
				case networkIOReceive:
					ingress += dp.Value
				case networkIOTransmit:
					egress += dp.Value
				}
			}
		}
	}

	if ingress != 16 {
		t.Errorf("expected ingress 16, got %v", ingress)
	}
	if egress != 4 {
		t.Errorf("expected egress 4, got %v", egress)
	}
}

func attrSetValueString(s attribute.Set, key string) string {
	v, ok := s.Value(attribute.Key(key))
	if !ok {
		return ""
	}
	return v.String()
}

func assertExactAttrKeys(t *testing.T, metricName string, s attribute.Set, wantKeys ...string) {
	t.Helper()
	got := make([]string, 0, s.Len())
	iter := s.Iter()
	for iter.Next() {
		got = append(got, string(iter.Attribute().Key))
	}
	slices.Sort(got)
	want := slices.Clone(wantKeys)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("%s attribute keys = %v, want %v", metricName, got, want)
	}
}

func getAttr(dp metricdata.DataPoint[int64], key string) string {
	return attrSetValueString(dp.Attributes, key)
}

func getHistAttr(dp metricdata.HistogramDataPoint[float64], key string) string {
	return attrSetValueString(dp.Attributes, key)
}

func TestRecordCredentialRefreshDuration(t *testing.T) {
	ctx := context.Background()
	cm, mr := newTestMetrics(t, true)

	tok1 := &auth.Token{Value: "tok-1", Expiry: time.Unix(1000, 0)}
	tok2 := &auth.Token{Value: "tok-2", Expiry: time.Unix(2000, 0)}
	seq := 0
	creds := wrapAuthCredentials(&auth.Credentials{
		TokenProvider: &mockTokenProvider{
			tokenFn: func() (*auth.Token, error) {
				seq++
				switch seq {
				case 1, 2:
					return tok1, nil // 2nd call is a cache hit and should not be recorded
				case 3:
					return tok2, nil // rotated token should be recorded
				case 4:
					return nil, errors.New("refresh failed")
				case 5:
					return nil, context.DeadlineExceeded
				default:
					return nil, context.Canceled
				}
			},
		},
	}, cm)

	for i := 0; i < 6; i++ {
		_, _ = creds.TokenProvider.Token(ctx)
	}

	found := false
	for _, m := range collectMetrics(t, mr) {
		if m.Name == "gcp.storage.client.auth.credential_refresh.duration" {
			found = true
			hist := m.Data.(metricdata.Histogram[float64])
			byType := make(map[string]metricdata.HistogramDataPoint[float64])
			for _, dp := range hist.DataPoints {
				byType[getHistAttr(dp, "error.type")] = dp
			}
			if dp, ok := byType["OK"]; !ok || dp.Count != 2 {
				t.Errorf("expected 2 OK datapoints (initial + rotated token, excluding cache hit), got %+v", dp)
			}
			for _, wantType := range []string{"AUTHENTICATION_ERROR", "TIMEOUT", "CANCELLED"} {
				if dp, ok := byType[wantType]; !ok || dp.Count != 1 {
					t.Errorf("missing or unexpected %s datapoint: %+v", wantType, dp)
				}
			}
		}
	}
	if !found {
		t.Errorf("metric not found")
	}
}

func TestWrapAuthCredentials(t *testing.T) {
	if wrapAuthCredentials(nil, nil) != nil {
		t.Errorf("expected nil when c is nil")
	}
	c := &auth.Credentials{}
	if wrapAuthCredentials(c, nil) != c {
		t.Errorf("expected original credentials when TokenProvider is nil")
	}
	c.TokenProvider = &mockTokenProvider{}
	m := &clientMetrics{}
	wrapped := wrapAuthCredentials(c, m)
	if wrapped == c {
		t.Errorf("expected a new copy of credentials, got original")
	}
	if _, ok := wrapped.TokenProvider.(*metricsTokenProvider); !ok {
		t.Errorf("expected TokenProvider to be *metricsTokenProvider")
	}
	wrapped2 := wrapAuthCredentials(wrapped, m)
	if wrapped2 != wrapped {
		t.Errorf("expected original wrapped credentials on double wrap")
	}

	rootErr := &net.OpError{Op: "dial", Net: "tcp", Err: context.DeadlineExceeded}
	errCreds := wrapAuthCredentials(&auth.Credentials{
		TokenProvider: &mockTokenProvider{err: rootErr},
	}, m)
	_, err := errCreds.TokenProvider.Token(context.Background())
	if !errors.Is(err, rootErr) {
		t.Errorf("expected errors.Is(err, rootErr) to be true, got %v", err)
	}
	if got := computeErrorType(err, true, 0); got != "AUTHENTICATION_ERROR" {
		t.Errorf("computeErrorType(err, true, 0) = %q, want AUTHENTICATION_ERROR", got)
	}
}

type debugOnlyGRPCServer struct {
	storagepb.UnimplementedStorageServer
}

func (s *debugOnlyGRPCServer) GetObject(ctx context.Context, req *storagepb.GetObjectRequest) (*storagepb.Object, error) {
	_ = grpc.SetHeader(ctx, metadata.Pairs("x-goog-gfe-service-time", "12"))
	return &storagepb.Object{Name: req.GetObject(), Bucket: req.GetBucket()}, nil
}

func TestNewClient_DebugMetricsOnly(t *testing.T) {
	standard := map[string]bool{
		"rpc.client.call.duration":              true,
		"http.client.request.duration":          true,
		"gcp.client.request.duration":           true,
		"gcp.storage.client.operations":         true,
		"gcp.storage.client.attempts":           true,
		"gcp.storage.client.retries":            true,
		"gcp.storage.client.errors":             true,
		"gcp.storage.client.ttfb":               true,
		"gcp.storage.client.request.body.size":  true,
		"gcp.storage.client.response.body.size": true,
		"gcp.storage.client.server.unreached":   true,
	}

	for _, tc := range []struct {
		name      string
		newClient func(t *testing.T, ctx context.Context, provider *sdkmetric.MeterProvider) *Client
		wantDebug []string
	}{
		{
			name: "HTTP",
			newClient: func(t *testing.T, ctx context.Context, provider *sdkmetric.MeterProvider) *Client {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("X-Goog-Gfe-Service-Time", "15")
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(`{"name":"my-object"}`))
				}))
				t.Cleanup(srv.Close)
				c, err := NewClient(ctx,
					option.WithEndpoint(srv.URL+"/storage/v1/"),
					option.WithAuthCredentials(auth.NewCredentials(&auth.CredentialsOptions{
						TokenProvider: &mockTokenProvider{},
					})),
					withMeterProvider(provider),
				)
				if err != nil {
					t.Fatalf("NewClient: %v", err)
				}
				return c
			},
			wantDebug: []string{
				"gcp.storage.client.auth.credential_refresh.duration",
				"gcp.storage.client.network.tcp.connect.duration",
				"gcp.storage.client.server.duration",
			},
		},
		{
			name: "gRPC",
			newClient: func(t *testing.T, ctx context.Context, provider *sdkmetric.MeterProvider) *Client {
				lis, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatalf("net.Listen: %v", err)
				}
				srv := grpc.NewServer()
				storagepb.RegisterStorageServer(srv, &debugOnlyGRPCServer{})
				go func() { _ = srv.Serve(lis) }()
				t.Cleanup(srv.Stop)
				c, err := NewGRPCClient(ctx,
					option.WithEndpoint(lis.Addr().String()),
					option.WithoutAuthentication(),
					option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())),
					internaloption.EnableDirectPath(false),
					withMeterProvider(provider),
				)
				if err != nil {
					t.Fatalf("NewGRPCClient: %v", err)
				}
				return c
			},
			wantDebug: []string{
				"gcp.storage.client.network.tcp.connect.duration",
				"gcp.storage.client.server.duration",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			mr := sdkmetric.NewManualReader()
			provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(mr))
			defer provider.Shutdown(ctx)

			t.Setenv(envOtelDebugMetrics, "true")
			t.Setenv(envOtelMetrics, "false")
			client := tc.newClient(t, ctx, provider)
			defer client.Close()

			if _, err := client.Bucket("my-bucket").Object("my-object").Attrs(ctx); err != nil {
				t.Fatalf("Attrs: %v", err)
			}

			seen := make(map[string]uint64)
			for _, m := range collectMetrics(t, mr) {
				if standard[m.Name] {
					t.Errorf("standard metric %s emitted with only debug metrics enabled", m.Name)
				}
				if hist, ok := m.Data.(metricdata.Histogram[float64]); ok && len(hist.DataPoints) > 0 {
					seen[m.Name] = hist.DataPoints[0].Count
				}
			}
			for _, name := range tc.wantDebug {
				if seen[name] == 0 {
					t.Errorf("expected debug metric %s to record at least 1 sample, seen=%v", name, seen)
				}
			}
		})
	}
}

type mockTokenProvider struct {
	err     error
	tokenFn func() (*auth.Token, error)
}

func (m *mockTokenProvider) Token(ctx context.Context) (*auth.Token, error) {
	if m.tokenFn != nil {
		return m.tokenFn()
	}
	if m.err != nil {
		return nil, m.err
	}
	return &auth.Token{Value: "test-token", Expiry: time.Now().Add(time.Hour)}, nil
}

func TestRecordStallDuration_BidiWriteObject(t *testing.T) {
	dpAddr, _ := net.ResolveTCPAddr("tcp", "34.126.0.1:443")
	cpAddr, _ := net.ResolveTCPAddr("tcp", "142.250.80.10:443")

	for _, tc := range []struct {
		name          string
		run           func(ctx context.Context, cm *clientMetrics)
		wantSystem    string
		wantOperation string
		wantMethod    string
		wantPath      string
		wantSum       float64
	}{
		{
			name: "gRPC BidiWriteObject without peer defaults to unknown",
			run: func(ctx context.Context, cm *clientMetrics) {
				cm.recordStallDuration(ctx, 2*time.Second, rpcBidiWriteObject, "grpc", "storage.googleapis.com")
			},
			wantSystem: "grpc", wantOperation: "WriteObject", wantMethod: "google.storage.v2.Storage/BidiWriteObject", wantPath: "unknown", wantSum: 2.0,
		},
		{
			name: "gRPC BidiWriteObject with DirectPath OutHeader",
			run: func(ctx context.Context, cm *clientMetrics) {
				dpCtx, _ := cm.startOperation(ctx, "WriteObject", false)
				(&grpcMetricsStatsHandler{metrics: cm}).HandleRPC(dpCtx, &stats.OutHeader{RemoteAddr: dpAddr})
				cm.recordStallDuration(dpCtx, 2*time.Second, rpcBidiWriteObject, "grpc", "storage.googleapis.com")
			},
			wantSystem: "grpc", wantOperation: "WriteObject", wantMethod: "google.storage.v2.Storage/BidiWriteObject", wantPath: "directpath", wantSum: 2.0,
		},
		{
			name: "gRPC StartResumableWrite with CloudPath OutHeader",
			run: func(ctx context.Context, cm *clientMetrics) {
				cpCtx, _ := cm.startOperation(ctx, "WriteObject", false)
				(&grpcMetricsStatsHandler{metrics: cm}).HandleRPC(cpCtx, &stats.OutHeader{RemoteAddr: cpAddr})
				cm.recordStallDuration(cpCtx, 1500*time.Millisecond, rpcStartResumableWrite, "grpc", "storage.googleapis.com")
			},
			wantSystem: "grpc", wantOperation: "WriteObject", wantMethod: "google.storage.v2.Storage/StartResumableWrite", wantPath: "cloudpath", wantSum: 1.5,
		},
		{
			name: "gRPC BidiReadObject with DirectPath peer",
			run: func(ctx context.Context, cm *clientMetrics) {
				dpCtx, _ := cm.startOperation(ctx, "ReadObject", false)
				metricsStateFromContext(dpCtx).setNetworkPath(networkPathOfPeer(&peer.Peer{Addr: dpAddr}))
				cm.recordStallDuration(dpCtx, time.Second, rpcBidiReadObject, "grpc", "storage.googleapis.com")
			},
			wantSystem: "grpc", wantOperation: "ReadObject", wantMethod: "google.storage.v2.Storage/BidiReadObject", wantPath: "directpath", wantSum: 1.0,
		},
		{
			name: "HTTP ReadObject defaults to cloudpath",
			run: func(ctx context.Context, cm *clientMetrics) {
				cm.recordStallDuration(ctx, 3*time.Second, "ReadObject", "http", "storage.googleapis.com")
			},
			wantSystem: "http", wantOperation: "ReadObject", wantMethod: "google.storage.v2.Storage/ReadObject", wantPath: "cloudpath", wantSum: 3.0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			cm, mr := newTestMetrics(t, true)
			tc.run(ctx, cm)

			var found bool
			for _, m := range collectMetrics(t, mr) {
				if m.Name != "gcp.storage.client.stall.duration" {
					continue
				}
				found = true
				dps := m.Data.(metricdata.Histogram[float64]).DataPoints
				if len(dps) != 1 {
					t.Fatalf("got %d data points, want 1", len(dps))
				}
				dp := dps[0]
				if dp.Sum != tc.wantSum {
					t.Errorf("sum = %v, want %v", dp.Sum, tc.wantSum)
				}
				for k, want := range map[string]string{
					"rpc.system.name":       tc.wantSystem,
					"gcp.storage.operation": tc.wantOperation,
					"rpc.method":            tc.wantMethod,
					"network.path":          tc.wantPath,
					"server.address":        "storage.googleapis.com",
				} {
					if got := getHistAttr(dp, k); got != want {
						t.Errorf("%s = %q, want %q", k, got, want)
					}
				}
			}
			if !found {
				t.Errorf("metric gcp.storage.client.stall.duration not found")
			}
		})
	}
}

func TestGRPCNetworkMetricsDialOptions_DNSLookup(t *testing.T) {
	ctx := context.Background()
	cm, mr := newTestMetrics(t, true)

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer lis.Close()
	srv := grpc.NewServer()
	defer srv.Stop()
	go srv.Serve(lis)

	origDefault := isDefaultDNSLookupHost
	origLookup := dnsLookupHost
	origNow := dnsNow
	t.Cleanup(func() {
		isDefaultDNSLookupHost = origDefault
		dnsLookupHost = origLookup
		dnsNow = origNow
	})

	isDefaultDNSLookupHost = false
	dnsLookupHost = func(ctx context.Context, host string) ([]string, error) {
		return []string{"127.0.0.1"}, nil
	}
	currentTime := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	dnsNow = func() time.Time { return currentTime }

	dialOpts := append(grpcNetworkMetricsRawDialOptions("storage.us-central1.rep.googleapis.com:443", cm, nil), grpc.WithTransportCredentials(insecure.NewCredentials()))

	dialOnce := func() {
		conn, err := grpc.NewClient("passthrough:///"+lis.Addr().String(), dialOpts...)
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		defer conn.Close()
		conn.Connect()
		waitCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		for st := conn.GetState(); st != connectivity.Ready; st = conn.GetState() {
			if !conn.WaitForStateChange(waitCtx, st) {
				t.Fatalf("timed out waiting for connection Ready; state=%v", st)
			}
		}
	}

	waitDNSCount := func(want uint64) metricdata.HistogramDataPoint[float64] {
		deadline := time.Now().Add(2 * time.Second)
		for {
			for _, m := range collectMetrics(t, mr) {
				if m.Name == "gcp.storage.client.network.dns.lookup.duration" {
					dps := m.Data.(metricdata.Histogram[float64]).DataPoints
					if len(dps) == 1 && dps[0].Count == want {
						return dps[0]
					}
				}
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for DNS lookup count == %d", want)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}

	// 1st dial triggers async DNS probe; 2nd immediate dial hits the 60s cooldown.
	dialOnce()
	waitDNSCount(1)
	dialOnce()

	// Advance clock past the 60s cooldown; 3rd dial triggers a second DNS probe.
	currentTime = currentTime.Add(61 * time.Second)
	dialOnce()
	dp := waitDNSCount(2)

	for k, want := range map[string]string{
		"rpc.system.name": "grpc",
		"server.address":  "storage.us-central1.rep.googleapis.com",
		"network.path":    "",
	} {
		if got := getHistAttr(dp, k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}

	var foundTCP, foundIO bool
	for _, m := range collectMetrics(t, mr) {
		switch m.Name {
		case "gcp.storage.client.network.tcp.connect.duration":
			foundTCP = true
			for _, tdp := range m.Data.(metricdata.Histogram[float64]).DataPoints {
				if got := getHistAttr(tdp, "network.path"); got != networkPathCloud {
					t.Errorf("tcp.connect.duration network.path = %q, want %q", got, networkPathCloud)
				}
			}
		case "gcp.storage.client.network.io":
			foundIO = true
			for _, idp := range m.Data.(metricdata.Sum[int64]).DataPoints {
				if got := getAttr(idp, "network.path"); got != networkPathCloud {
					t.Errorf("network.io network.path = %q, want %q", got, networkPathCloud)
				}
			}
		}
	}
	if !foundTCP {
		t.Errorf("expected gcp.storage.client.network.tcp.connect.duration to be recorded")
	}
	if !foundIO {
		t.Errorf("expected gcp.storage.client.network.io to be recorded through dialer")
	}
}

func TestKeepFilteredResourceAttribute(t *testing.T) {
	for _, tc := range []struct {
		key  string
		want bool
	}{
		{"gcp.client.version", true},
		{"gcp.client.service", true},
		{"gcp.client.artifact", true},
		{"gcp.client.instance_id", false},
		{"cloud.platform", false},
		{"cloud.region", false},
		{"host.id", false},
		{"cloud.availability_zone", false},
		{"service.name", false},
		{"", false},
		{"gcp.clientX", false},
	} {
		if got := keepFilteredResourceAttribute(tc.key); got != tc.want {
			t.Errorf("keepFilteredResourceAttribute(%q) = %v, want %v", tc.key, got, tc.want)
		}
	}
}

func TestBuildMetricsResource(t *testing.T) {
	ctx := context.Background()
	baseOpts := resource.WithAttributes(
		attribute.String("cloud.region", "us-central1"),
		attribute.String("cloud.platform", "gcp_compute_engine"),
		attribute.String("host.id", "vm-123"),
	)
	toMap := func(res *resource.Resource) map[string]string {
		m := make(map[string]string)
		for _, kv := range res.Attributes() {
			m[string(kv.Key)] = kv.Value.AsString()
		}
		return m
	}

	if got := len(metricBaseLabels()); got != 3 {
		t.Fatalf("expected 3 base labels, got %d", got)
	}

	r1, _, err := buildMetricsResource(ctx, "proj-1", "GRPC", true, baseOpts)
	if err != nil {
		t.Fatalf("buildMetricsResource(1): %v", err)
	}
	r2, _, err := buildMetricsResource(ctx, "proj-1", "GRPC", true, baseOpts)
	if err != nil {
		t.Fatalf("buildMetricsResource(2): %v", err)
	}
	if id1, id2 := toMap(r1)["instance_id"], toMap(r2)["instance_id"]; id1 == id2 {
		t.Errorf("expected distinct instance_id values across calls, got duplicate %q", id1)
	}

	for _, tc := range []struct {
		name           string
		projectID      string
		api            string
		requireProject bool
		extraAttrs     []attribute.KeyValue
		wantProject    string
		wantAPI        string
		wantErr        string
	}{
		{
			name:           "explicit project GRPC",
			projectID:      "proj-1",
			api:            "GRPC",
			requireProject: true,
			wantProject:    "proj-1",
			wantAPI:        "GRPC",
		},
		{
			name:           "explicit project JSON",
			projectID:      "proj-1",
			api:            "JSON",
			requireProject: true,
			wantProject:    "proj-1",
			wantAPI:        "JSON",
		},
		{
			name:           "project resolved from cloud.account.id",
			projectID:      "",
			api:            "JSON",
			requireProject: true,
			extraAttrs:     []attribute.KeyValue{attribute.String("cloud.account.id", "detected-proj")},
			wantProject:    "detected-proj",
			wantAPI:        "JSON",
		},
		{
			name:           "missing project with requireProject=true",
			projectID:      "",
			api:            "GRPC",
			requireProject: true,
			wantErr:        "storage: google cloud project is required",
		},
		{
			name:           "empty cloud.account.id with requireProject=true",
			projectID:      "",
			api:            "GRPC",
			requireProject: true,
			extraAttrs:     []attribute.KeyValue{attribute.String("cloud.account.id", "")},
			wantErr:        "storage: google cloud project is required",
		},
		{
			name:           "missing project with requireProject=false preserves resource labels",
			projectID:      "",
			api:            "GRPC",
			requireProject: false,
			wantProject:    "",
			wantAPI:        "GRPC",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := []resource.Option{baseOpts}
			if len(tc.extraAttrs) > 0 {
				opts = append(opts, resource.WithAttributes(tc.extraAttrs...))
			}
			res, proj, err := buildMetricsResource(ctx, tc.projectID, tc.api, tc.requireProject, opts...)
			if tc.wantErr != "" {
				if err == nil {
					t.Fatalf("buildMetricsResource() = nil, want error containing %q", tc.wantErr)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Errorf("buildMetricsResource() error = %q, want substring %q", err.Error(), tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("buildMetricsResource(): %v", err)
			}
			if proj != tc.wantProject {
				t.Errorf("resolved project = %q, want %q", proj, tc.wantProject)
			}
			got := toMap(res)
			if _, err := uuid.Parse(got["instance_id"]); err != nil {
				t.Errorf("expected valid UUID for instance_id, got %q: %v", got["instance_id"], err)
			}
			delete(got, "instance_id")
			want := map[string]string{
				"cloud.region":        "us-central1",
				"cloud.platform":      "gcp_compute_engine",
				"host.id":             "vm-123",
				"gcp.resource_type":   monitoredResourceName,
				"project_id":          tc.wantProject,
				"location":            "us-central1",
				"cloud_platform":      "gcp_compute_engine",
				"host_id":             "vm-123",
				"api":                 tc.wantAPI,
				"gcp.client.version":  internal.Version,
				"gcp.client.service":  "storage",
				"gcp.client.artifact": "cloud.google.com/go/storage",
			}
			for _, kv := range tc.extraAttrs {
				want[string(kv.Key)] = kv.Value.AsString()
			}
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("resource attributes mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestInitMetrics_StandardTier(t *testing.T) {
	cm, _ := newTestMetrics(t, false)
	if cm.serverUnreached == nil {
		t.Fatalf("expected server.unreached instrument to be initialized under standard metrics")
	}
	if cm.serverDuration != nil {
		t.Errorf("expected server.duration to remain disabled when debug metrics are off")
	}

	cmDebug, _ := newTestMetrics(t, true)
	if cmDebug.serverUnreached == nil || cmDebug.serverDuration == nil {
		t.Fatalf("expected both server.unreached and server.duration to be initialized when debug metrics are on")
	}
}

func TestRecordServerMetrics(t *testing.T) {
	var statsBuf [10]byte
	binary.LittleEndian.PutUint64(statsBuf[2:], uint64(42*time.Millisecond))
	trailerWithStats := metadata.Pairs("grpc-server-stats-bin", string(statsBuf[:]))
	dpPeer := &peer.Peer{Addr: &net.TCPAddr{IP: net.ParseIP("34.126.0.10"), Port: 443}}
	cpPeer := &peer.Peer{Addr: &net.TCPAddr{IP: net.ParseIP("142.250.1.1"), Port: 443}}

	httpRespWithUploadID := &http.Response{Header: make(http.Header)}
	httpRespWithUploadID.Header.Set(uploadIDHeader, "upload-123")
	httpRespWithUploadID.Header.Set("X-Goog-Gfe-Service-Time", "bad-float")

	for _, tc := range []struct {
		name            string
		debug           bool
		run             func(ctx context.Context, cm *clientMetrics)
		wantUnreached   int64
		wantDuration    float64
		wantNetworkPath string
	}{
		{
			name:  "DirectPath with grpc-server-stats-bin",
			debug: true,
			run: func(ctx context.Context, cm *clientMetrics) {
				cm.recordServerMetrics(ctx, nil, trailerWithStats, nil, "GetObject", "storage.googleapis.com", networkPathOfPeer(dpPeer))
			},
			wantUnreached:   0,
			wantDuration:    0.042,
			wantNetworkPath: networkPathDirect,
		},
		{
			name:  "DirectPath success without headers",
			debug: true,
			run: func(ctx context.Context, cm *clientMetrics) {
				cm.recordServerMetrics(ctx, nil, nil, nil, "GetObject", "storage.googleapis.com", networkPathOfPeer(dpPeer))
			},
			wantUnreached: 0,
		},
		{
			name:  "DirectPath pre-response connection error",
			debug: true,
			run: func(ctx context.Context, cm *clientMetrics) {
				cm.recordServerMetrics(ctx, nil, nil, errors.New("connection refused"), "GetObject", "storage.googleapis.com", networkPathOfPeer(dpPeer))
			},
			wantUnreached:   1,
			wantNetworkPath: networkPathDirect,
		},
		{
			name:  "DirectPath ambiguous client timeout",
			debug: true,
			run: func(ctx context.Context, cm *clientMetrics) {
				cm.recordServerMetrics(ctx, nil, nil, status.Error(codes.DeadlineExceeded, "context deadline exceeded"), "GetObject", "storage.googleapis.com", networkPathOfPeer(dpPeer))
			},
			wantUnreached: 0,
		},
		{
			name:  "DirectPath unavailable without metadata skipped as ambiguous",
			debug: true,
			run: func(ctx context.Context, cm *clientMetrics) {
				cm.recordServerMetrics(ctx, nil, nil, status.Error(codes.Unavailable, "transport is closing"), "GetObject", "storage.googleapis.com", networkPathOfPeer(dpPeer))
			},
			wantUnreached: 0,
		},
		{
			name:  "CloudPath ambiguous client timeout",
			debug: true,
			run: func(ctx context.Context, cm *clientMetrics) {
				cm.recordServerMetrics(ctx, nil, nil, status.Error(codes.DeadlineExceeded, "context deadline exceeded"), "GetObject", "storage.googleapis.com", networkPathOfPeer(cpPeer))
			},
			wantUnreached: 0,
		},
		{
			name:  "CloudPath service deadline exceeded",
			debug: true,
			run: func(ctx context.Context, cm *clientMetrics) {
				cm.recordServerMetrics(ctx, nil, nil, status.Error(codes.DeadlineExceeded, "Deadline exceeded."), "GetObject", "storage.googleapis.com", networkPathOfPeer(cpPeer))
			},
			wantUnreached: 0,
		},
		{
			name:  "CloudPath with upload ID and malformed GFE/stats headers",
			debug: true,
			run: func(ctx context.Context, cm *clientMetrics) {
				cm.recordServerMetrics(ctx, metadata.Pairs(uploadIDHeader, "abc", "x-goog-gfe-service-time", "not-a-number"), metadata.Pairs("grpc-server-stats-bin", "short"), nil, "GetObject", "storage.googleapis.com", networkPathOfPeer(cpPeer))
			},
			wantUnreached: 0,
		},
		{
			name:  "CloudPath failure without headers",
			debug: true,
			run: func(ctx context.Context, cm *clientMetrics) {
				cm.recordServerMetrics(ctx, nil, nil, errors.New("connection refused"), "GetObject", "storage.googleapis.com", networkPathOfPeer(cpPeer))
			},
			wantUnreached:   1,
			wantNetworkPath: networkPathCloud,
		},
		{
			name:  "Nil peer failure without headers",
			debug: true,
			run: func(ctx context.Context, cm *clientMetrics) {
				cm.recordServerMetrics(ctx, nil, nil, errors.New("connection refused"), "GetObject", "storage.googleapis.com", networkPathOfPeer(nil))
			},
			wantUnreached:   1,
			wantNetworkPath: networkPathUnknown,
		},
		{
			name:  "HTTP with upload ID and malformed GFE header",
			debug: true,
			run: func(ctx context.Context, cm *clientMetrics) {
				cm.recordHTTPServerMetrics(ctx, httpRespWithUploadID, "GetObject", "storage.googleapis.com", "OK")
			},
			wantUnreached: 0,
		},
		{
			name:  "HTTP response without headers and debug off",
			debug: false,
			run: func(ctx context.Context, cm *clientMetrics) {
				cm.recordHTTPServerMetrics(ctx, &http.Response{Header: make(http.Header)}, "GetObject", "storage.googleapis.com", "UNAVAILABLE")
			},
			wantUnreached:   1,
			wantNetworkPath: networkPathCloud,
		},
		{
			name:  "HTTP 504 response without GFE headers",
			debug: true,
			run: func(ctx context.Context, cm *clientMetrics) {
				cm.recordHTTPServerMetrics(ctx, &http.Response{StatusCode: http.StatusGatewayTimeout, Header: make(http.Header)}, "GetObject", "storage.googleapis.com", "DEADLINE_EXCEEDED")
			},
			wantUnreached:   1,
			wantNetworkPath: networkPathCloud,
		},
		{
			name:  "HTTP nil response connection error",
			debug: true,
			run: func(ctx context.Context, cm *clientMetrics) {
				cm.recordHTTPServerMetrics(ctx, nil, "GetObject", "storage.googleapis.com", "CONNECTION_ERROR")
			},
			wantUnreached:   1,
			wantNetworkPath: networkPathCloud,
		},
		{
			name:  "HTTP nil response ambiguous client cancel",
			debug: true,
			run: func(ctx context.Context, cm *clientMetrics) {
				cm.recordHTTPServerMetrics(ctx, nil, "GetObject", "storage.googleapis.com", "CANCELLED")
			},
			wantUnreached: 0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			cm, mr := newTestMetrics(t, tc.debug)
			tc.run(ctx, cm)

			var gotUnreached int64
			var gotDuration float64
			var gotDurationCount uint64
			for _, m := range collectMetrics(t, mr) {
				if m.Name == "gcp.storage.client.server.unreached" {
					for _, dp := range m.Data.(metricdata.Sum[int64]).DataPoints {
						gotUnreached += dp.Value
						assertExactAttrKeys(t, m.Name, dp.Attributes,
							"error.type", "gcp.storage.operation", "network.path", "rpc.system.name", "server.address")
						if tc.wantNetworkPath != "" {
							if got := getAttr(dp, "network.path"); got != tc.wantNetworkPath {
								t.Errorf("server.unreached network.path = %q, want %q", got, tc.wantNetworkPath)
							}
						}
					}
				}
				if m.Name == "gcp.storage.client.server.duration" {
					for _, dp := range m.Data.(metricdata.Histogram[float64]).DataPoints {
						gotDurationCount += dp.Count
						gotDuration += dp.Sum
						assertExactAttrKeys(t, m.Name, dp.Attributes,
							"gcp.storage.operation", "network.path", "rpc.system.name", "server.address")
						if tc.wantNetworkPath != "" {
							if got := getHistAttr(dp, "network.path"); got != tc.wantNetworkPath {
								t.Errorf("server.duration network.path = %q, want %q", got, tc.wantNetworkPath)
							}
						}
					}
				}
			}
			if gotUnreached != tc.wantUnreached {
				t.Errorf("server.unreached = %d, want %d", gotUnreached, tc.wantUnreached)
			}
			if tc.wantDuration == 0 && gotDurationCount != 0 {
				t.Errorf("server.duration count = %d, want 0", gotDurationCount)
			}
			if tc.wantDuration > 0 && (gotDurationCount != 1 || gotDuration < tc.wantDuration-0.001 || gotDuration > tc.wantDuration+0.001) {
				t.Errorf("server.duration = %v (count=%d), want %v", gotDuration, gotDurationCount, tc.wantDuration)
			}
		})
	}
}

func TestMetricUnits(t *testing.T) {
	ctx := context.Background()
	cm, mr := newTestMetrics(t, true)
	cm.operations.Add(ctx, 1)
	cm.attempts.Add(ctx, 1)
	cm.retries.Add(ctx, 1)
	cm.errors.Add(ctx, 1)
	cm.serverUnreached.Add(ctx, 1)
	cm.activeRequests.Add(ctx, 1)

	units := make(map[string]string)
	for _, m := range collectMetrics(t, mr) {
		units[m.Name] = m.Unit
	}
	for name, wantUnit := range map[string]string{
		"gcp.storage.client.operations":       "{operation}",
		"gcp.storage.client.attempts":         "{attempt}",
		"gcp.storage.client.retries":          "{retry}",
		"gcp.storage.client.errors":           "{error}",
		"gcp.storage.client.server.unreached": "{request}",
		"gcp.storage.client.request.active":   "{request}",
	} {
		if units[name] != wantUnit {
			t.Errorf("metric %s unit = %q, want %q", name, units[name], wantUnit)
		}
	}
}

func TestMonitoringClientOptions(t *testing.T) {
	t.Setenv("GOOGLE_CLOUD_UNIVERSE_DOMAIN", "")
	t.Setenv("GOOGLE_API_USE_MTLS_ENDPOINT", "")

	t.Run("disabled_without_authentication", func(t *testing.T) {
		if _, ok := monitoringClientOptions([]option.ClientOption{option.WithoutAuthentication()}, nil, nil); ok {
			t.Fatal("monitoringClientOptions() ok = true, want false with WithoutAuthentication")
		}
	})

	t.Run("disabled_on_custom_transport_or_api_key_or_nil_creds", func(t *testing.T) {
		ambientCreds := &auth.Credentials{TokenProvider: &staticAuthTokenProvider{token: &auth.Token{Value: "ambient"}}}
		if _, ok := monitoringClientOptions([]option.ClientOption{option.WithHTTPClient(http.DefaultClient)}, ambientCreds, nil); ok {
			t.Fatal("monitoringClientOptions() ok = true, want false with custom HTTP client")
		}
		if _, ok := monitoringClientOptions([]option.ClientOption{option.WithGRPCConn(&grpc.ClientConn{})}, ambientCreds, nil); ok {
			t.Fatal("monitoringClientOptions() ok = true, want false with custom gRPC conn")
		}
		if _, ok := monitoringClientOptions([]option.ClientOption{option.WithAPIKey("test-api-key")}, ambientCreds, nil); ok {
			t.Fatal("monitoringClientOptions() ok = true, want false with API key")
		}
		if _, ok := monitoringClientOptions([]option.ClientOption{option.WithUniverseDomain("custom.example.com")}, nil, nil); ok {
			t.Fatal("monitoringClientOptions() ok = true, want false when resolved credentials are nil")
		}
	})

	t.Run("forwards_universe_domain_and_cloned_auth_creds", func(t *testing.T) {
		parentCreds := &auth.Credentials{TokenProvider: &staticAuthTokenProvider{token: &auth.Token{Value: "tok"}}}
		clientOpts := []option.ClientOption{
			option.WithUniverseDomain("custom.example.com"),
			option.WithEndpoint("https://storage.custom.example.com/storage/v1/"),
		}

		mOpts, ok := monitoringClientOptions(clientOpts, parentCreds, nil)
		if !ok {
			t.Fatal("monitoringClientOptions() ok = false, want true")
		}

		res, err := internaloption.NewUnsafeResolver(mOpts...)
		if err != nil {
			t.Fatalf("NewUnsafeResolver: %v", err)
		}
		if got := res.ResolvedUniverseDomain(); got != "custom.example.com" {
			t.Errorf("ResolvedUniverseDomain() = %q, want %q", got, "custom.example.com")
		}

		// Mutate parentCreds in place (as http_client.go does when wrapping) and ensure
		// the forwarded Monitoring credentials remain untouched.
		parentCreds.TokenProvider = nil
		gotCreds, err := internaloption.AuthCreds(context.Background(), mOpts)
		if err != nil {
			t.Fatalf("internaloption.AuthCreds: %v", err)
		}
		if gotCreds == nil || gotCreds.TokenProvider == nil {
			t.Fatal("forwarded auth credentials were nil or mutated by parent in-place update")
		}
	})

	t.Run("forwards_legacy_google_creds", func(t *testing.T) {
		gCreds := &google.Credentials{
			ProjectID:   "test-proj",
			TokenSource: oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "legacy-tok"}),
		}
		mOpts, ok := monitoringClientOptions([]option.ClientOption{option.WithUniverseDomain("custom.example.com")}, nil, gCreds)
		if !ok {
			t.Fatal("monitoringClientOptions() ok = false, want true")
		}
		gotCreds, err := transport.Creds(context.Background(), mOpts...)
		if err != nil {
			t.Fatalf("transport.Creds: %v", err)
		}
		if gotCreds != gCreds {
			t.Errorf("resolved credentials = %v, want caller's legacy credentials", gotCreds)
		}
	})

	t.Run("disabled_on_endpoint_only_non_googleapis_without_universe", func(t *testing.T) {
		ambientCreds := &auth.Credentials{TokenProvider: &staticAuthTokenProvider{token: &auth.Token{Value: "ambient"}}}
		if _, ok := monitoringClientOptions([]option.ClientOption{option.WithEndpoint("storage.custom-tpc.goog:443")}, ambientCreds, nil); ok {
			t.Fatal("monitoringClientOptions() ok = true, want false for endpoint-only non-googleapis.com host")
		}
		if _, ok := monitoringClientOptions([]option.ClientOption{option.WithEndpoint("https://storage.custom-tpc.goog/storage/v1/")}, ambientCreds, nil); ok {
			t.Fatal("monitoringClientOptions() ok = true, want false for HTTPS endpoint-only non-googleapis.com host")
		}
	})

	t.Run("enabled_on_regional_googleapis_endpoint", func(t *testing.T) {
		ambientCreds := &auth.Credentials{TokenProvider: &staticAuthTokenProvider{token: &auth.Token{Value: "ambient"}}}
		if _, ok := monitoringClientOptions([]option.ClientOption{option.WithEndpoint("https://us-central1-storage.googleapis.com/storage/v1/")}, ambientCreds, nil); !ok {
			t.Fatal("monitoringClientOptions() ok = false, want true for regional googleapis.com endpoint")
		}
	})
}

func TestInitMetrics_EmptyProjectIDReturnsError(t *testing.T) {
	if gcemetadata.OnGCE() {
		t.Skip("skipping on GCE where metadata detector populates project ID")
	}
	// Ensure initMetrics fails fast instead of passing an empty project ID to
	// mexporter.New (which would fall back to google.FindDefaultCredentials).
	_, _, err := initMetrics(context.Background(), "", "JSON", &storageConfig{})
	if err == nil {
		t.Fatal("initMetrics() with empty projectID = nil, want error")
	}
	if !strings.Contains(err.Error(), "project is required") {
		t.Errorf("initMetrics() error = %q, want substring %q", err.Error(), "project is required")
	}
}

func TestNewClient_PreservesDefaultHTTPMonitoringOptions(t *testing.T) {
	t.Setenv("STORAGE_EMULATOR_HOST", "")
	t.Setenv("GOOGLE_CLOUD_UNIVERSE_DOMAIN", "")
	ctx := context.Background()

	creds := auth.NewCredentials(&auth.CredentialsOptions{
		TokenProvider:     &staticAuthTokenProvider{token: &auth.Token{Value: "tok"}},
		ProjectIDProvider: auth.CredentialsPropertyFunc(func(context.Context) (string, error) { return "test-proj", nil }),
	})

	// Standard NewClient (without caller-supplied WithHTTPClient) must NOT treat
	// its own internal htransport.NewClient as a custom HTTP client: exportOK
	// must be true so default OTel metrics initialize with monitoringOpts.
	c, err := NewClient(ctx,
		option.WithAuthCredentials(creds),
		option.WithUniverseDomain("custom.example.com"),
		withOtelMetrics(),
	)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer func() { _ = c.Close() }()

	msc, ok := c.tc.(*metricsStorageClient)
	if !ok {
		t.Fatalf("c.tc = %T, want *metricsStorageClient", c.tc)
	}
	hsc, ok := msc.storageClient.(*httpStorageClient)
	if !ok {
		t.Fatalf("msc.storageClient = %T, want *httpStorageClient", msc.storageClient)
	}
	if len(hsc.config.monitoringOpts) == 0 {
		t.Fatal("expected NewClient to populate monitoringOpts on default HTTP transport, got empty")
	}
	if !hsc.config.gcmExportOK {
		t.Fatal("expected NewClient to set gcmExportOK=true on default HTTP transport")
	}
	res, err := internaloption.NewUnsafeResolver(hsc.config.monitoringOpts...)
	if err != nil {
		t.Fatalf("NewUnsafeResolver: %v", err)
	}
	if got := res.ResolvedUniverseDomain(); got != "custom.example.com" {
		t.Errorf("ResolvedUniverseDomain() = %q, want %q", got, "custom.example.com")
	}

	// Conversely, when the caller explicitly passes option.WithHTTPClient,
	// default Cloud Monitoring export must be skipped (c.tc stays unwrapped).
	customHC, err := NewClient(ctx,
		option.WithHTTPClient(&http.Client{}),
		withOtelMetrics(),
	)
	if err != nil {
		t.Fatalf("NewClient(WithHTTPClient): %v", err)
	}
	defer func() { _ = customHC.Close() }()
	if _, wrapped := customHC.tc.(*metricsStorageClient); wrapped {
		t.Error("expected default OTel metrics to be skipped when caller supplies option.WithHTTPClient")
	}
}

func TestGRPCNetworkMetricsDialOptionsRespectsProxy(t *testing.T) {
	cm, _ := newTestMetrics(t, true)

	tests := []struct {
		name       string
		target     string
		httpsProxy string
		httpProxy  string
		noProxy    string
		noProxyLow string
		wantOpts   int
	}{
		{
			name:     "no_proxy",
			target:   "storage.googleapis.com:443",
			wantOpts: 2,
		},
		{
			name:       "https_proxy_enabled",
			target:     "storage.googleapis.com:443",
			httpsProxy: "http://proxy.example.com:8080",
			wantOpts:   1,
		},
		{
			name:      "http_proxy_only",
			target:    "storage.googleapis.com:443",
			httpProxy: "http://proxy.example.com:8080",
			wantOpts:  2,
		},
		{
			name:       "no_proxy_matches_domain",
			target:     "storage.googleapis.com:443",
			httpsProxy: "http://proxy.example.com:8080",
			noProxy:    "googleapis.com",
			wantOpts:   2,
		},
		{
			name:       "no_proxy_does_not_match",
			target:     "storage.googleapis.com:443",
			httpsProxy: "http://proxy.example.com:8080",
			noProxy:    "example.com",
			wantOpts:   1,
		},
		{
			name:       "port_scoped_no_proxy_matches_port",
			target:     "storage.googleapis.com:443",
			httpsProxy: "http://proxy.example.com:8080",
			noProxy:    "storage.googleapis.com:443",
			wantOpts:   2,
		},
		{
			name:       "port_scoped_no_proxy_mismatches_port",
			target:     "storage.googleapis.com:443",
			httpsProxy: "http://proxy.example.com:8080",
			noProxy:    "storage.googleapis.com:8443",
			wantOpts:   1,
		},
		{
			name:       "no_proxy_wildcard",
			target:     "dns:///storage.googleapis.com:443",
			httpsProxy: "http://proxy.example.com:8080",
			noProxy:    "*",
			wantOpts:   2,
		},
		{
			name:       "lowercase_no_proxy_matches",
			target:     "storage.googleapis.com:443",
			httpsProxy: "http://proxy.example.com:8080",
			noProxyLow: "googleapis.com",
			wantOpts:   2,
		},
		{
			name:       "empty_host",
			target:     "",
			httpsProxy: "http://proxy.example.com:8080",
			wantOpts:   2,
		},
		{
			name:       "unix_target",
			target:     "unix:///var/run/storage.sock",
			httpsProxy: "http://proxy.example.com:8080",
			wantOpts:   2,
		},
		// DirectPath targets with query or fragment suffixes.
		{
			name:       "no_proxy_matches_c2p_query_domain",
			target:     "google-c2p:///storage-direct.googleapis.com?force-xds",
			httpsProxy: "http://proxy.example.com:8080",
			noProxy:    "googleapis.com",
			wantOpts:   2,
		},
		{
			name:       "no_proxy_matches_c2p_query_exact_host",
			target:     "google-c2p:///storage-direct.googleapis.com?force-xds",
			httpsProxy: "http://proxy.example.com:8080",
			noProxy:    "storage-direct.googleapis.com",
			wantOpts:   2,
		},
		{
			name:       "port_scoped_no_proxy_matches_c2p_port_and_query",
			target:     "google-c2p:///storage-direct.googleapis.com:8443?force-xds",
			httpsProxy: "http://proxy.example.com:8080",
			noProxy:    "storage-direct.googleapis.com:8443",
			wantOpts:   2,
		},
		{
			name:       "port_scoped_no_proxy_mismatches_c2p_port_and_query",
			target:     "google-c2p:///storage-direct.googleapis.com:8443?force-xds",
			httpsProxy: "http://proxy.example.com:8080",
			noProxy:    "storage-direct.googleapis.com:443",
			wantOpts:   1,
		},
		{
			name:       "no_proxy_matches_c2p_fragment",
			target:     "google-c2p:///storage-direct.googleapis.com#frag",
			httpsProxy: "http://proxy.example.com:8080",
			noProxy:    "googleapis.com",
			wantOpts:   2,
		},
		{
			name:       "empty_host_with_query",
			target:     "google-c2p:///?force-xds",
			httpsProxy: "http://proxy.example.com:8080",
			wantOpts:   2,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HTTPS_PROXY", tc.httpsProxy)
			t.Setenv("https_proxy", "")
			t.Setenv("HTTP_PROXY", tc.httpProxy)
			t.Setenv("http_proxy", "")
			t.Setenv("NO_PROXY", tc.noProxy)
			t.Setenv("no_proxy", tc.noProxyLow)

			got := grpcNetworkMetricsRawDialOptions(tc.target, cm, nil)
			if len(got) != tc.wantOpts {
				t.Fatalf("grpcNetworkMetricsRawDialOptions(%q): got %d dial options, want %d", tc.target, len(got), tc.wantOpts)
			}
		})
	}
}

func TestGRPCClientCustomDialerPrecedenceWithDebugMetrics(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("https_proxy", "")
	t.Setenv("HTTP_PROXY", "")
	t.Setenv("http_proxy", "")
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	t.Setenv("STORAGE_EMULATOR_HOST_GRPC", "")
	t.Setenv(directPathDisableEnvVar, "true")
	t.Setenv(envOtelDebugMetrics, "true")

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	srv := grpc.NewServer()
	go srv.Serve(lis)
	t.Cleanup(srv.Stop)

	ctx := context.Background()
	mr := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(mr))
	defer provider.Shutdown(ctx)

	var customDialerCalled atomic.Bool
	customDialer := func(ctx context.Context, addr string) (net.Conn, error) {
		customDialerCalled.Store(true)
		var d net.Dialer
		return d.DialContext(ctx, "tcp", lis.Addr().String())
	}

	c, err := NewGRPCClient(ctx,
		option.WithEndpoint("passthrough:///"+lis.Addr().String()),
		option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())),
		option.WithGRPCDialOption(grpc.WithContextDialer(customDialer)),
		withMeterProvider(provider),
	)
	if err != nil {
		t.Fatalf("NewGRPCClient: %v", err)
	}
	defer c.Close()

	mc, ok := c.tc.(*metricsStorageClient)
	if !ok || mc.metrics == nil || mc.metrics.tcpConnectDuration == nil {
		t.Fatalf("expected debug client metrics to be active on gRPC client")
	}

	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, _ = c.Bucket("test-bucket").Retryer(WithPolicy(RetryNever)).Attrs(callCtx)

	if !customDialerCalled.Load() {
		t.Fatal("caller-supplied grpc.WithContextDialer was not invoked; metrics dialer overrode it")
	}
}

type stringAddr string

func (a stringAddr) Network() string { return "tcp" }
func (a stringAddr) String() string  { return string(a) }

func TestNetworkPathOfAddr(t *testing.T) {
	for _, tc := range []struct {
		name string
		addr net.Addr
		want string
	}{
		{name: "nil addr", addr: nil, want: networkPathUnknown},
		{name: "tcp ipv4 directpath", addr: &net.TCPAddr{IP: net.IPv4(34, 126, 10, 53), Port: 443}, want: networkPathDirect},
		{name: "tcp ipv4-mapped ipv6 directpath", addr: &net.TCPAddr{IP: net.ParseIP("::ffff:34.126.1.1"), Port: 443}, want: networkPathDirect},
		{name: "tcp ipv6 directpath", addr: &net.TCPAddr{IP: net.ParseIP("2001:4860:8040::1"), Port: 443}, want: networkPathDirect},
		{name: "tcp cloudpath", addr: &net.TCPAddr{IP: net.IPv4(74, 125, 126, 207), Port: 443}, want: networkPathCloud},
		{name: "non-tcp directpath", addr: stringAddr("34.126.0.1:443"), want: networkPathDirect},
		{name: "non-tcp cloudpath", addr: stringAddr("74.125.126.207:443"), want: networkPathCloud},
		{name: "non-ip hostname", addr: stringAddr("storage.googleapis.com:443"), want: networkPathUnknown},
		{name: "unix socket", addr: &net.UnixAddr{Name: "/tmp/test.sock", Net: "unix"}, want: networkPathUnknown},
	} {
		if got := networkPathOfAddr(tc.addr); got != tc.want {
			t.Errorf("%s: networkPathOfAddr(%v) = %q, want %q", tc.name, tc.addr, got, tc.want)
		}
	}
}

func TestResolveGRPCTCPUserTimeout(t *testing.T) {
	for _, tc := range []struct {
		name string
		kp   *experimental.GRPCKeepaliveConfig
		path string
		want time.Duration
	}{
		{name: "custom keepalive timeout", kp: &experimental.GRPCKeepaliveConfig{Timeout: 60 * time.Second}, path: networkPathCloud, want: 60 * time.Second},
		{name: "keepalive with zero timeout defaults to 20s", kp: &experimental.GRPCKeepaliveConfig{Time: 30 * time.Second}, path: networkPathCloud, want: 20 * time.Second},
		{name: "nil keepalive on directpath defaults to 20s", kp: nil, path: networkPathDirect, want: 20 * time.Second},
		{name: "nil keepalive on cloudpath leaves unset", kp: nil, path: networkPathCloud, want: 0},
		{name: "nil keepalive on unknown path leaves unset", kp: nil, path: networkPathUnknown, want: 0},
	} {
		if got := resolveGRPCTCPUserTimeout(tc.kp, tc.path); got != tc.want {
			t.Errorf("%s: resolveGRPCTCPUserTimeout(%+v, %q) = %v, want %v", tc.name, tc.kp, tc.path, got, tc.want)
		}
	}
}

type failOnceCloseReader struct {
	io.Reader
	err    error
	failed bool
}

func (f *failOnceCloseReader) Close() error {
	if !f.failed {
		f.failed = true
		return f.err
	}
	return nil
}

func TestMetricsState_RecordBodySizeZeroAndOnce(t *testing.T) {
	var (
		errClose     = errors.New("close failed")
		errPriorRead = errors.New("prior read error")
		errUpload    = errors.New("upload failed")
		errMRDClose  = errors.New("mrd close failed")
	)

	type wantMetric struct {
		count     uint64
		sum       int64
		operation string
		method    string
	}
	assertMetric := func(t *testing.T, collected map[string]metricdata.Metrics, name string, want wantMetric) {
		t.Helper()
		m, ok := collected[name]
		if !ok {
			if want.count != 0 {
				t.Errorf("%s not recorded, want count=%d sum=%d", name, want.count, want.sum)
			}
			return
		}
		hist, ok := m.Data.(metricdata.Histogram[int64])
		if !ok {
			t.Fatalf("%s: got %T, want metricdata.Histogram[int64]", name, m.Data)
		}
		var count uint64
		var sum int64
		for _, dp := range hist.DataPoints {
			count += dp.Count
			sum += dp.Sum
		}
		if count != want.count || sum != want.sum {
			t.Errorf("%s count=%d sum=%d, want count=%d sum=%d", name, count, sum, want.count, want.sum)
		}
		if want.count == 0 {
			return
		}
		if len(hist.DataPoints) != 1 {
			t.Fatalf("%s datapoints=%d, want 1", name, len(hist.DataPoints))
		}
		attrs := hist.DataPoints[0].Attributes
		if v, ok := attrs.Value("gcp.storage.operation"); !ok || v.AsString() != want.operation {
			t.Errorf("%s gcp.storage.operation = %q, want %q", name, v.AsString(), want.operation)
		}
		if v, ok := attrs.Value("gcp.client.method"); !ok || v.AsString() != want.method {
			t.Errorf("%s gcp.client.method = %q, want %q", name, v.AsString(), want.method)
		}
	}

	newReader := func(cm *clientMetrics, method string, rc io.ReadCloser, bytesRead int64, priorErr error) *Reader {
		rCtx := withAPIMethod(context.Background(), method)
		rCtx, _ = cm.startOperation(rCtx, "ReadObject", false)
		return &Reader{
			ctx:          rCtx,
			reader:       rc,
			bytesRead:    bytesRead,
			err:          priorErr,
			metricsState: metricsStateFromContext(rCtx),
		}
	}

	newWriter := func(cm *clientMetrics, uploadErr error) *Writer {
		mock := &mockStorageClient{
			openWriterFn: func(params *openWriterParams, opts ...storageOption) (internalWriter, error) {
				return &mockInternalWriter{
					closeFn: func() error {
						if uploadErr != nil {
							params.setError(uploadErr)
						}
						close(params.donec)
						return nil
					},
				}, nil
			},
		}
		client := &Client{tc: &metricsStorageClient{storageClient: mock, metrics: cm}}
		return client.Bucket("b").Object("o").NewWriter(context.Background())
	}

	newMRD := func(cm *clientMetrics, bytesRead int64, closeErr error) *MultiRangeDownloader {
		mrdCtx := withAPIMethod(context.Background(), "Object.NewMultiRangeDownloader")
		mrdCtx, _ = cm.startOperation(mrdCtx, "ReadObject", false)
		return &MultiRangeDownloader{
			impl: &mockInternalMRD{bytesRead: bytesRead, ctx: mrdCtx, closeErr: closeErr},
		}
	}

	cases := []struct {
		name     string
		run      func(t *testing.T, cm *clientMetrics)
		wantReq  wantMetric
		wantResp wantMetric
	}{
		{
			name: "direct helper independent req/resp guards and concurrent CAS",
			run: func(t *testing.T, cm *clientMetrics) {
				ctx := withAPIMethod(context.Background(), "Object.NewWriter")
				ctx, _ = cm.startOperation(ctx, "WriteObject", false)
				state := metricsStateFromContext(ctx)
				state.recordRequestBodySize(ctx, "WriteObject", 0, errUpload)
				var wg sync.WaitGroup
				for range 8 {
					wg.Add(1)
					go func() {
						defer wg.Done()
						state.recordRequestBodySize(ctx, "WriteObject", 0, nil)
						state.recordResponseBodySize(ctx, "ReadObject", 0, nil)
					}()
				}
				wg.Wait()
			},
			wantReq:  wantMetric{count: 1, sum: 0, operation: "WriteObject", method: "Object.NewWriter"},
			wantResp: wantMetric{count: 1, sum: 0, operation: "ReadObject", method: "Object.NewWriter"},
		},
		{
			name: "Reader 0 B close and double-close",
			run: func(t *testing.T, cm *clientMetrics) {
				rdr := newReader(cm, "Object.NewReader", io.NopCloser(bytes.NewReader(nil)), 0, nil)
				if err := rdr.Close(); err != nil {
					t.Fatalf("Reader.Close: %v", err)
				}
				_ = rdr.Close()
			},
			wantResp: wantMetric{count: 1, sum: 0, operation: "ReadObject", method: "Object.NewReader"},
		},
		{
			name: "Reader 0 B failed first close persists error",
			run: func(t *testing.T, cm *clientMetrics) {
				rdr := newReader(cm, "Object.NewReader", &failOnceCloseReader{Reader: bytes.NewReader(nil), err: errClose}, 0, nil)
				if err := rdr.Close(); !errors.Is(err, errClose) {
					t.Fatalf("first Close() = %v, want %v", err, errClose)
				}
				if err := rdr.Close(); !errors.Is(err, errClose) {
					t.Fatalf("second Close() = %v, want persisted %v", err, errClose)
				}
			},
		},
		{
			name: "Reader 0 B pre-existing r.err with nil reader.Close",
			run: func(t *testing.T, cm *clientMetrics) {
				rdr := newReader(cm, "Object.NewReader", io.NopCloser(bytes.NewReader(nil)), 0, errPriorRead)
				if err := rdr.Close(); !errors.Is(err, errPriorRead) {
					t.Fatalf("Close() = %v, want %v", err, errPriorRead)
				}
			},
		},
		{
			name: "Reader failed partial transfer records bytes once",
			run: func(t *testing.T, cm *clientMetrics) {
				rdr := newReader(cm, "Object.NewRangeReader", &failOnceCloseReader{Reader: bytes.NewReader(nil), err: errClose}, 42, nil)
				if err := rdr.Close(); !errors.Is(err, errClose) {
					t.Fatalf("Close() = %v, want %v", err, errClose)
				}
				_ = rdr.Close()
			},
			wantResp: wantMetric{count: 1, sum: 42, operation: "ReadObject", method: "Object.NewRangeReader"},
		},
		{
			name: "MultiRangeDownloader 0 B close and double-close",
			run: func(t *testing.T, cm *clientMetrics) {
				mrd := newMRD(cm, 0, nil)
				if err := mrd.Close(); err != nil {
					t.Fatalf("MultiRangeDownloader.Close: %v", err)
				}
				_ = mrd.Close()
			},
			wantResp: wantMetric{count: 1, sum: 0, operation: "ReadObject", method: "Object.NewMultiRangeDownloader"},
		},
		{
			name: "MultiRangeDownloader 0 B failed close omits metric",
			run: func(t *testing.T, cm *clientMetrics) {
				mrd := newMRD(cm, 0, errMRDClose)
				if err := mrd.Close(); !errors.Is(err, errMRDClose) {
					t.Fatalf("MultiRangeDownloader.Close() = %v, want %v", err, errMRDClose)
				}
			},
		},
		{
			name: "MultiRangeDownloader failed partial close records bytes once",
			run: func(t *testing.T, cm *clientMetrics) {
				mrd := newMRD(cm, 17, errMRDClose)
				if err := mrd.Close(); !errors.Is(err, errMRDClose) {
					t.Fatalf("MultiRangeDownloader.Close() = %v, want %v", err, errMRDClose)
				}
				_ = mrd.Close()
			},
			wantResp: wantMetric{count: 1, sum: 17, operation: "ReadObject", method: "Object.NewMultiRangeDownloader"},
		},
		{
			name: "NewWriter 0 B close and double-close",
			run: func(t *testing.T, cm *clientMetrics) {
				w := newWriter(cm, nil)
				if err := w.Close(); err != nil {
					t.Fatalf("Writer.Close: %v", err)
				}
				_ = w.Close()
			},
			wantReq: wantMetric{count: 1, sum: 0, operation: "WriteObject", method: "Object.NewWriter"},
		},
		{
			name: "NewWriter 0 B failed close omits metric",
			run: func(t *testing.T, cm *clientMetrics) {
				w := newWriter(cm, errUpload)
				if err := w.Close(); !errors.Is(err, errUpload) {
					t.Fatalf("Writer.Close() = %v, want %v", err, errUpload)
				}
			},
		},
		{
			name: "NewWriter failed partial write records bytes once",
			run: func(t *testing.T, cm *clientMetrics) {
				w := newWriter(cm, errUpload)
				if _, err := w.Write([]byte("hello")); err != nil {
					t.Fatalf("Writer.Write: %v", err)
				}
				if err := w.Close(); !errors.Is(err, errUpload) {
					t.Fatalf("Writer.Close() = %v, want %v", err, errUpload)
				}
				_ = w.Close()
			},
			wantReq: wantMetric{count: 1, sum: 5, operation: "WriteObject", method: "Object.NewWriter"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cm, mr := newTestMetrics(t, false)
			tc.run(t, cm)
			collected := collectMetrics(t, mr)
			assertMetric(t, collected, "gcp.storage.client.request.body.size", tc.wantReq)
			assertMetric(t, collected, "gcp.storage.client.response.body.size", tc.wantResp)
		})
	}
}

func TestWrappedClientStream_SendMsgEOFDoesNotRecordOK(t *testing.T) {
	const target = "storage.googleapis.com:443"
	cases := []struct {
		name          string
		method        string
		clientStreams bool
		cancelCtx     bool
		sendErr       error
		recvErr       error
		wantImmediate bool
		wantStatus    string
	}{
		{
			name:          "bidi io.EOF defers recording to RecvMsg",
			method:        "/google.storage.v2.Storage/BidiReadObject",
			clientStreams: true,
			sendErr:       io.EOF,
			recvErr:       status.Error(codes.Aborted, "redirected"),
			wantImmediate: false,
			wantStatus:    "ABORTED",
		},
		{
			name:          "non-EOF SendMsg error records immediately",
			method:        "/google.storage.v2.Storage/BidiReadObject",
			clientStreams: true,
			sendErr:       status.Error(codes.Unavailable, "transport closed"),
			wantImmediate: true,
			wantStatus:    "UNAVAILABLE",
		},
		{
			name:          "server-streaming io.EOF records immediately",
			method:        "/google.storage.v2.Storage/ReadObject",
			clientStreams: false,
			sendErr:       io.EOF,
			wantImmediate: true,
			wantStatus:    "OK",
		},
		{
			name:          "bidi io.EOF with cancelled ctx records CANCELLED",
			method:        "/google.storage.v2.Storage/BidiReadObject",
			clientStreams: true,
			cancelCtx:     true,
			sendErr:       io.EOF,
			wantImmediate: true,
			wantStatus:    "CANCELLED",
		},
		{
			name:          "server-streaming io.EOF with cancelled ctx records CANCELLED",
			method:        "/google.storage.v2.Storage/ReadObject",
			clientStreams: false,
			cancelCtx:     true,
			sendErr:       io.EOF,
			wantImmediate: true,
			wantStatus:    "CANCELLED",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cm, reader := newTestMetrics(t, true)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			cm.activeRequests.Add(ctx, 1, metric.WithAttributes(
				attribute.String(storageOperationAttr, operationName(ctx, tc.method)),
				attribute.String("rpc.system.name", "grpc"),
				attribute.String("server.address", stripPort(target)),
			))

			inner := &eofDrainMockStream{sendErr: tc.sendErr}
			if tc.recvErr != nil {
				inner.recvErrs = []error{tc.recvErr}
			}
			w := &wrappedClientStream{
				ClientStream:  inner,
				metrics:       cm,
				ctx:           ctx,
				method:        tc.method,
				host:          stripPort(target),
				startTime:     time.Now(),
				clientStreams: tc.clientStreams,
				serverStreams: true,
			}
			if tc.cancelCtx {
				cancel()
			}

			sendErr := w.SendMsg(&storagepb.BidiReadObjectRequest{})
			if !errors.Is(sendErr, tc.sendErr) {
				t.Fatalf("SendMsg() = %v, want %v", sendErr, tc.sendErr)
			}
			if got := w.recorded.Load(); got != tc.wantImmediate {
				t.Fatalf("recorded after SendMsg = %v, want %v", got, tc.wantImmediate)
			}
			if !tc.wantImmediate {
				var resp storagepb.BidiReadObjectResponse
				if gotErr := drainStreamSendEOF(w, sendErr, &resp); status.Code(gotErr) != status.Code(tc.recvErr) {
					t.Fatalf("drainStreamSendEOF() = %v, want code %v", gotErr, status.Code(tc.recvErr))
				}
				if !w.recorded.Load() {
					t.Fatal("expected RecvMsg inside drainStreamSendEOF to record RPC metrics")
				}
			}

			collected := collectMetrics(t, reader)
			var statuses []string
			if m, ok := collected["rpc.client.call.duration"]; ok {
				for _, dp := range m.Data.(metricdata.Histogram[float64]).DataPoints {
					if dp.Count != 1 {
						t.Errorf("rpc.client.call.duration dp.Count = %d, want 1", dp.Count)
					}
					if v, ok := dp.Attributes.Value("rpc.response.status_code"); ok {
						statuses = append(statuses, v.AsString())
					}
				}
			}
			if len(statuses) != 1 || statuses[0] != tc.wantStatus {
				t.Errorf("recorded rpc.response.status_code = %v, want [%s]", statuses, tc.wantStatus)
			}
			m, ok := collected["gcp.storage.client.request.active"]
			if !ok {
				t.Fatal("gcp.storage.client.request.active not recorded")
			}
			activeDPs := m.Data.(metricdata.Sum[int64]).DataPoints
			if len(activeDPs) != 1 || activeDPs[0].Value != 0 {
				t.Errorf("gcp.storage.client.request.active = %+v, want single datapoint with value 0", activeDPs)
			}
		})
	}
}

func TestMetricAttrCache(t *testing.T) {
	var nilCache *metricAttrCache
	if opts := nilCache.get(metricAttrKey{shape: attrShapeActiveReq, system: "grpc", op: "ReadObject", server: "storage.googleapis.com"}); len(opts.add) != 1 || len(opts.record) != 1 {
		t.Fatalf("nil cache opts = (add=%d, record=%d), want (1, 1)", len(opts.add), len(opts.record))
	}

	var cache metricAttrCache
	firstKey := metricAttrKey{
		shape:  attrShapeActiveReq,
		system: "grpc",
		op:     "ReadObject",
		server: "host-0.googleapis.com",
	}
	first := cache.get(firstKey)
	second := cache.get(firstKey)
	if &first.add[0] != &second.add[0] || &first.record[0] != &second.record[0] {
		t.Fatalf("cache hit add=%p/%p record=%p/%p, want identical cached slices", &first.add[0], &second.add[0], &first.record[0], &second.record[0])
	}

	for i := 1; i < maxMetricAttrCacheEntries; i++ {
		cache.get(metricAttrKey{
			shape:  attrShapeActiveReq,
			system: "grpc",
			op:     "ReadObject",
			server: fmt.Sprintf("host-%d.googleapis.com", i),
		})
	}
	if got := cache.size(); got != maxMetricAttrCacheEntries {
		t.Fatalf("cache size = %d, want %d", got, maxMetricAttrCacheEntries)
	}

	// Already-cached keys still hit after reaching the cap.
	if hit := cache.get(firstKey); &hit.add[0] != &first.add[0] {
		t.Fatalf("cached key after cap add=%p, want %p", &hit.add[0], &first.add[0])
	}

	// Overflow misses return valid options without growing the map.
	overflowOpts := cache.get(metricAttrKey{
		shape:  attrShapeActiveReq,
		system: "grpc",
		op:     "ReadObject",
		server: "overflow.googleapis.com",
	})
	if got := cache.size(); got != maxMetricAttrCacheEntries {
		t.Fatalf("cache size after overflow = %d, want %d", got, maxMetricAttrCacheEntries)
	}
	gotSet := metric.NewAddConfig(overflowOpts.add).Attributes()
	wantSet := attribute.NewSet(
		attribute.String(storageOperationAttr, "ReadObject"),
		attribute.String("rpc.system.name", "grpc"),
		attribute.String("server.address", "overflow.googleapis.com"),
	)
	if !gotSet.Equals(&wantSet) {
		t.Fatalf("overflow attributes = %v, want %v", gotSet.ToSlice(), wantSet.ToSlice())
	}

	// Concurrent access must be race-free.
	var concurrentCache metricAttrCache
	var wg sync.WaitGroup
	for g := range 16 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 200 {
				opts := concurrentCache.get(metricAttrKey{
					shape:       attrShapeOpPath,
					system:      "grpc",
					op:          "ReadObject",
					server:      fmt.Sprintf("host-%d.googleapis.com", (id+i)%32),
					networkPath: networkPathDirect,
				})
				if len(opts.record) != 1 || len(opts.add) != 1 {
					t.Errorf("concurrent opts = (add=%d, record=%d), want (1, 1)", len(opts.add), len(opts.record))
				}
			}
		}(g)
	}
	wg.Wait()
}

type recordingMetricExporter struct {
	mu      sync.Mutex
	exports int
	names   map[string]bool
	res     *resource.Resource
	err     error
}

func (e *recordingMetricExporter) Temporality(sdkmetric.InstrumentKind) metricdata.Temporality {
	return metricdata.CumulativeTemporality
}

func (e *recordingMetricExporter) Aggregation(k sdkmetric.InstrumentKind) sdkmetric.Aggregation {
	return sdkmetric.DefaultAggregationSelector(k)
}

func (e *recordingMetricExporter) Export(_ context.Context, rm *metricdata.ResourceMetrics) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.exports++
	if rm != nil && rm.Resource != nil {
		e.res = rm.Resource
	}
	if e.err != nil {
		return e.err
	}
	if e.names == nil {
		e.names = make(map[string]bool)
	}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			e.names[m.Name] = true
		}
	}
	return nil
}

func (e *recordingMetricExporter) ForceFlush(context.Context) error { return nil }
func (e *recordingMetricExporter) Shutdown(context.Context) error   { return nil }

func stubGCMExporterFactory(t *testing.T, fn func(context.Context, string, ...option.ClientOption) (sdkmetric.Exporter, error)) {
	t.Helper()
	orig := gcmExporterFactory
	gcmExporterFactory = fn
	t.Cleanup(func() { gcmExporterFactory = orig })
}

func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(prev) })
	return &buf
}

func TestGCMExportInterval(t *testing.T) {
	if got := gcmExportInterval(10 * time.Second); got != time.Minute {
		t.Errorf("gcmExportInterval(10s) = %v, want %v", got, time.Minute)
	}
	if got := gcmExportInterval(2 * time.Minute); got != 2*time.Minute {
		t.Errorf("gcmExportInterval(2m) = %v, want %v", got, 2*time.Minute)
	}
}

func TestInitMetrics_DualExport(t *testing.T) {
	ctx := context.Background()

	tests := []struct {
		name           string
		project        string
		gcmExportOK    bool
		userErr        error
		gcmInitErr     error
		gcmExportErr   error
		wantGCMCalled  bool
		wantGCMMetrics bool
		wantLogSubstr  string
	}{
		{
			name:           "exports to both user exporter and GCM when gcmExportOK",
			project:        "test-project",
			gcmExportOK:    true,
			wantGCMCalled:  true,
			wantGCMMetrics: true,
		},
		{
			name:          "user exporter still works when GCM exporter init fails",
			project:       "test-project",
			gcmExportOK:   true,
			gcmInitErr:    errors.New("gcm unavailable"),
			wantGCMCalled: true,
			wantLogSubstr: "storage: warning: failed to enable Cloud Monitoring metrics exporter: gcm unavailable",
		},
		{
			name:          "skips GCM when projectID is empty",
			project:       "",
			gcmExportOK:   true,
			wantGCMCalled: false,
		},
		{
			name:          "GCM export failure warns once without breaking user exporter",
			project:       "test-project",
			gcmExportOK:   true,
			gcmExportErr:  errors.New("PermissionDenied"),
			wantGCMCalled: true,
			wantLogSubstr: "storage: warning: failed to export client metrics",
		},
		{
			name:          "failing user exporter stays unwrapped",
			project:       "test-project",
			gcmExportOK:   false,
			userErr:       errors.New("custom exporter failed"),
			wantGCMCalled: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			userRec := &recordingMetricExporter{err: tc.userErr}
			gcmRec := &recordingMetricExporter{err: tc.gcmExportErr}
			var userExp sdkmetric.Exporter = userRec
			buf := captureLogs(t)

			gcmCalled := false
			stubGCMExporterFactory(t, func(context.Context, string, ...option.ClientOption) (sdkmetric.Exporter, error) {
				gcmCalled = true
				if tc.gcmInitErr != nil {
					return nil, tc.gcmInitErr
				}
				return gcmRec, nil
			})

			cm, cleanup, err := initMetrics(ctx, tc.project, "GRPC", &storageConfig{
				enableOtelMetrics: true,
				metricExporter:    &userExp,
				metricInterval:    time.Hour,
				gcmExportOK:       tc.gcmExportOK,
				resourceOpts:      []resource.Option{},
			})
			if err != nil {
				t.Fatalf("initMetrics() error = %v, want nil", err)
			}
			opCtx, state := cm.startOperation(ctx, "ReadObject", false)
			state.recordOp(opCtx, nil)
			cleanup()

			if gcmCalled != tc.wantGCMCalled {
				t.Errorf("gcmCalled = %v, want %v", gcmCalled, tc.wantGCMCalled)
			}
			if userRec.exports == 0 || (tc.userErr == nil && !userRec.names["gcp.storage.client.operations"]) {
				t.Errorf("user exporter missing operations metric: exports=%d names=%v", userRec.exports, userRec.names)
			}
			if tc.wantGCMMetrics && (gcmRec.exports == 0 || !gcmRec.names["gcp.storage.client.operations"]) {
				t.Errorf("GCM exporter missing operations metric: exports=%d names=%v", gcmRec.exports, gcmRec.names)
			}
			if tc.wantLogSubstr != "" {
				if strings.Count(buf.String(), tc.wantLogSubstr) != 1 {
					t.Errorf("log count for %q = %d, want 1; logs=%q", tc.wantLogSubstr, strings.Count(buf.String(), tc.wantLogSubstr), buf.String())
				}
			} else if strings.Contains(buf.String(), "storage: warning:") {
				t.Errorf("unexpected storage warning in logs: %q", buf.String())
			}
		})
	}
}

func TestInitMetrics_DualMeterProvider(t *testing.T) {
	ctx := context.Background()
	wantStorageMetrics := []string{
		"gcp.storage.client.operations",
		"gcp.storage.client.request.active",
		"gcp.client.request.duration",
		"gcp.storage.client.response.body.size",
	}

	for _, tc := range []struct {
		name          string
		project       string
		gcmExportOK   bool
		gcmInitErr    error
		wantGCMCalled bool
		wantGCM       bool
		wantLogSubstr string
	}{
		{
			name:          "exports storage metrics to both user MeterProvider and GCM without leaking app metrics",
			project:       "test-project",
			gcmExportOK:   true,
			wantGCMCalled: true,
			wantGCM:       true,
		},
		{
			name:          "user MeterProvider still works when GCM exporter init fails",
			project:       "test-project",
			gcmExportOK:   true,
			gcmInitErr:    errors.New("gcm init failed"),
			wantGCMCalled: true,
			wantLogSubstr: "storage: warning: failed to enable Cloud Monitoring metrics exporter: gcm init failed",
		},
		{
			name:          "skips GCM when gcmExportOK is false",
			project:       "test-project",
			gcmExportOK:   false,
			wantGCMCalled: false,
		},
		{
			name:          "skips GCM quietly when project is empty",
			project:       "",
			gcmExportOK:   true,
			wantGCMCalled: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			userRes := resource.NewSchemaless(attribute.String("service.name", "customer-app"))
			userReader := sdkmetric.NewManualReader()
			userMP := sdkmetric.NewMeterProvider(
				sdkmetric.WithResource(userRes),
				sdkmetric.WithReader(userReader),
			)
			t.Cleanup(func() { _ = userMP.Shutdown(ctx) })

			buf := captureLogs(t)
			gcmRec := &recordingMetricExporter{}
			gcmCalled := false
			stubGCMExporterFactory(t, func(context.Context, string, ...option.ClientOption) (sdkmetric.Exporter, error) {
				gcmCalled = true
				if tc.gcmInitErr != nil {
					return nil, tc.gcmInitErr
				}
				return gcmRec, nil
			})

			cm, cleanup, err := initMetrics(ctx, tc.project, "GRPC", &storageConfig{
				enableOtelMetrics:      true,
				enableOtelDebugMetrics: true,
				meterProvider:          userMP,
				gcmExportOK:            tc.gcmExportOK,
				resourceOpts:           []resource.Option{},
			})
			if err != nil {
				t.Fatalf("initMetrics() error = %v, want nil", err)
			}
			if (cleanup != nil) != tc.wantGCM {
				t.Fatalf("initMetrics() cleanup != nil is %v, want %v", cleanup != nil, tc.wantGCM)
			}
			if gcmCalled != tc.wantGCMCalled {
				t.Errorf("gcmCalled = %v, want %v", gcmCalled, tc.wantGCMCalled)
			}

			opCtx, state := cm.startOperation(ctx, "ReadObject", false)
			cm.activeRequests.Add(opCtx, 1)
			cm.activeRequests.Add(opCtx, -1)
			cm.responseBodySize.Record(opCtx, 1024)
			state.recordOp(opCtx, nil)
			appCounter, err := userMP.Meter("my-app").Int64Counter("app.unrelated.requests")
			if err != nil {
				t.Fatalf("Int64Counter: %v", err)
			}
			appCounter.Add(ctx, 1)

			if cleanup != nil {
				cleanup()
			}

			// Collecting after cleanup() also confirms userMP stays open.
			userMetrics := collectMetrics(t, userReader)
			for _, name := range append(wantStorageMetrics, "app.unrelated.requests") {
				if _, ok := userMetrics[name]; !ok {
					t.Errorf("user MeterProvider missing %q: names=%v", name, userMetrics)
				}
			}

			if tc.wantGCM {
				for _, name := range wantStorageMetrics {
					if !gcmRec.names[name] {
						t.Errorf("GCM exporter missing %q: exports=%d names=%v", name, gcmRec.exports, gcmRec.names)
					}
				}
				if gcmRec.res == nil {
					t.Fatal("GCM resource was not captured")
				}
				if v, ok := gcmRec.res.Set().Value("gcp.resource_type"); !ok || v.AsString() != monitoredResourceName {
					t.Errorf("GCM resource gcp.resource_type = %v, want %q", v, monitoredResourceName)
				}
				if _, ok := gcmRec.res.Set().Value("service.name"); ok {
					t.Errorf("GCM resource leaked customer service.name: %v", gcmRec.res)
				}
			} else if gcmRec.exports != 0 {
				t.Errorf("GCM exporter unexpectedly exported %d times: names=%v", gcmRec.exports, gcmRec.names)
			}
			if gcmRec.names["app.unrelated.requests"] {
				t.Errorf("GCM exporter leaked unrelated application metric: names=%v", gcmRec.names)
			}

			if tc.wantLogSubstr != "" {
				if !strings.Contains(buf.String(), tc.wantLogSubstr) {
					t.Errorf("warning log = %q, want %q", buf.String(), tc.wantLogSubstr)
				}
			} else if buf.Len() != 0 {
				t.Errorf("unexpected warning log: %q", buf.String())
			}
		})
	}
}

func TestDualMeterProvider(t *testing.T) {
	ctx := context.Background()
	r1, r2 := sdkmetric.NewManualReader(), sdkmetric.NewManualReader()
	mp1 := sdkmetric.NewMeterProvider(sdkmetric.WithReader(r1))
	mp2 := sdkmetric.NewMeterProvider(sdkmetric.WithReader(r2))
	t.Cleanup(func() {
		_ = mp1.Shutdown(ctx)
		_ = mp2.Shutdown(ctx)
	})

	m := (&dualMeterProvider{primary: mp1, secondary: mp2}).Meter("grpc-go")

	og, err := m.Int64ObservableGauge("grpc.lb.rls.cache_entries")
	if err != nil {
		t.Fatalf("Int64ObservableGauge: %v", err)
	}
	reg, err := m.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		o.ObserveInt64(og, 7)
		return nil
	}, og)
	if err != nil {
		t.Fatalf("RegisterCallback: %v", err)
	}

	for i, r := range []*sdkmetric.ManualReader{r1, r2} {
		got := collectMetrics(t, r)
		gd, ok := got["grpc.lb.rls.cache_entries"].Data.(metricdata.Gauge[int64])
		if !ok || len(gd.DataPoints) == 0 || gd.DataPoints[0].Value != 7 {
			t.Errorf("reader %d grpc.lb.rls.cache_entries = %v, want 7", i, got["grpc.lb.rls.cache_entries"])
		}
	}
	if err := reg.Unregister(); err != nil {
		t.Fatalf("Unregister: %v", err)
	}
}

type testTLSBundle struct {
	tc credentials.TransportCredentials
}

func (b *testTLSBundle) TransportCredentials() credentials.TransportCredentials { return b.tc }
func (b *testTLSBundle) PerRPCCredentials() credentials.PerRPCCredentials       { return nil }
func (b *testTLSBundle) NewWithMode(string) (credentials.Bundle, error)         { return b, nil }

type staticTokenProvider string

func (p staticTokenProvider) Token(context.Context) (*auth.Token, error) {
	return &auth.Token{Value: string(p)}, nil
}

// startTestInsecureGRPCServer starts a loopback plaintext gRPC server for
// low-level dialer and resolver tests without touching external networks.
func startTestInsecureGRPCServer(t *testing.T) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen() failed: %v", err)
	}
	srv := grpc.NewServer()
	go srv.Serve(lis)
	t.Cleanup(srv.Stop)
	return lis.Addr().String()
}

// startTestTLSGRPCServer starts a loopback TLS gRPC server for serverNames so
// hermetic tests exercise real TCP, TLS handshake, and socket I/O metrics
// without touching external networks.
func startTestTLSGRPCServer(t *testing.T, serverNames ...string) (string, *tls.Config) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("ecdsa.GenerateKey() failed: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: serverNames[0]},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     serverNames,
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("x509.CreateCertificate() failed: %v", err)
	}
	cert := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("x509.ParseCertificate() failed: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(parsed)

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen() failed: %v", err)
	}
	srv := grpc.NewServer(grpc.Creds(credentials.NewServerTLSFromCert(&cert)))
	go srv.Serve(lis)
	t.Cleanup(srv.Stop)
	return lis.Addr().String(), &tls.Config{RootCAs: pool}
}

func newTestManualMeterProvider(t *testing.T) (*sdkmetric.MeterProvider, *sdkmetric.ManualReader) {
	t.Helper()
	mr := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(mr))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })
	return mp, mr
}

func waitForConnState(t *testing.T, conn *grpc.ClientConn, want connectivity.State) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for st := conn.GetState(); st != want; st = conn.GetState() {
		if !conn.WaitForStateChange(ctx, st) {
			t.Fatalf("timed out waiting for connection state %v; last state = %v", want, st)
		}
	}
}

// startTestMetadataServer serves only the GCE universe-domain path (with
// universeStatus and universeDomain) and returns 404 elsewhere (including
// project-id), keeping real-client metrics tests offline and preventing Cloud
// Monitoring dual-export.
func startTestMetadataServer(t *testing.T, universeStatus int, universeDomain string) string {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/computeMetadata/v1/universe/universe-domain" {
			w.Header().Set("Metadata-Flavor", "Google")
			w.WriteHeader(universeStatus)
			if universeStatus == http.StatusOK {
				_, _ = w.Write([]byte(universeDomain))
			}
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(ts.Close)
	return ts.Listener.Addr().String()
}

func clearInterconnectMetricsTestEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"STORAGE_EMULATOR_HOST_GRPC",
		directPathDisableEnvVar,
		universeDomainEnvVar,
		enableDirectPathXdsOverInterconnectEnvVar,
		"GOOGLE_API_USE_MTLS_ENDPOINT",
		"GOOGLE_API_USE_MTLS",
		"EXPERIMENTAL_GOOGLE_API_USE_S2A",
		"GOOGLE_API_GO_EXPERIMENTAL_DISABLE_NEW_AUTH_LIB",
		"HTTPS_PROXY",
		"https_proxy",
		"HTTP_PROXY",
		"http_proxy",
		"NO_PROXY",
		"no_proxy",
		"GOOGLE_CLOUD_PROJECT",
		"GCLOUD_PROJECT",
		envOtelMetrics,
		envOtelDebugMetrics,
	} {
		unsetEnvForTest(t, k)
	}
	// Prevent ambient workstation client certificates from switching default endpoints to mTLS.
	t.Setenv("GOOGLE_API_USE_CLIENT_CERTIFICATE", "false")
}

func formatStringPtr(p *string) string {
	if p == nil {
		return "<nil>"
	}
	return fmt.Sprintf("%q", *p)
}

func metricServerAddresses(m metricdata.Metrics) ([]string, error) {
	var sets []attribute.Set
	switch d := m.Data.(type) {
	case metricdata.Histogram[float64]:
		for _, dp := range d.DataPoints {
			sets = append(sets, dp.Attributes)
		}
	case metricdata.Sum[int64]:
		for _, dp := range d.DataPoints {
			sets = append(sets, dp.Attributes)
		}
	default:
		return nil, fmt.Errorf("unexpected aggregation type %T for metric %q", m.Data, m.Name)
	}
	seen := make(map[string]bool)
	for _, set := range sets {
		v, ok := set.Value("server.address")
		if !ok {
			return nil, fmt.Errorf("metric %q datapoint missing server.address attribute", m.Name)
		}
		seen[v.AsString()] = true
	}
	out := make([]string, 0, len(seen))
	for addr := range seen {
		out = append(out, addr)
	}
	slices.Sort(out)
	return out, nil
}

// validateNetworkMetricServerAddresses verifies that every named metric was
// recorded with exactly wantAddrs as its server.address values. For
// gcp.storage.client.network.io, it also verifies that both receive and
// transmit directions were recorded for each expected address.
func validateNetworkMetricServerAddresses(got map[string]metricdata.Metrics, metricNames, wantAddrs []string) error {
	sortedWant := slices.Clone(wantAddrs)
	slices.Sort(sortedWant)
	for _, metricName := range metricNames {
		m, ok := got[metricName]
		if !ok {
			return fmt.Errorf("missing metric %q", metricName)
		}
		addrs, err := metricServerAddresses(m)
		if err != nil {
			return err
		}
		if diff := cmp.Diff(sortedWant, addrs); diff != "" {
			return fmt.Errorf("metric %q server.address mismatch (-want +got):\n%s", metricName, diff)
		}
		if metricName == "gcp.storage.client.network.io" {
			if err := validateNetworkIODirections(m, sortedWant); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateNetworkIODirections(m metricdata.Metrics, sortedWant []string) error {
	sum, ok := m.Data.(metricdata.Sum[int64])
	if !ok {
		return fmt.Errorf("unexpected aggregation type %T for metric %q", m.Data, m.Name)
	}
	byDirection := make(map[string]map[string]bool)
	for _, dp := range sum.DataPoints {
		dir, ok := dp.Attributes.Value(networkIODirectionAttr)
		if !ok {
			return fmt.Errorf("metric %q datapoint missing %q attribute", m.Name, networkIODirectionAttr)
		}
		addr, ok := dp.Attributes.Value("server.address")
		if !ok {
			return fmt.Errorf("metric %q datapoint missing server.address attribute", m.Name)
		}
		if byDirection[dir.AsString()] == nil {
			byDirection[dir.AsString()] = make(map[string]bool)
		}
		byDirection[dir.AsString()][addr.AsString()] = true
	}
	for _, dir := range []string{networkIOReceive, networkIOTransmit} {
		var addrs []string
		for addr := range byDirection[dir] {
			addrs = append(addrs, addr)
		}
		slices.Sort(addrs)
		if diff := cmp.Diff(sortedWant, addrs); diff != "" {
			return fmt.Errorf("metric %q direction %q server.address mismatch (-want +got):\n%s", m.Name, dir, diff)
		}
	}
	return nil
}

func histogramTotalCount(m metricdata.Metrics) (uint64, error) {
	hist, ok := m.Data.(metricdata.Histogram[float64])
	if !ok {
		return 0, fmt.Errorf("unexpected aggregation type %T for metric %q", m.Data, m.Name)
	}
	var total uint64
	for _, dp := range hist.DataPoints {
		total += dp.Count
	}
	return total, nil
}

func setDefaultC2PResolverBuilderForTest(t *testing.T, fn func() resolver.Builder) {
	t.Helper()
	orig := defaultC2PResolverBuilder
	defaultC2PResolverBuilder = fn
	t.Cleanup(func() { defaultC2PResolverBuilder = orig })
}

type recordingResolverBuilder struct {
	scheme             string
	buildErr           error
	returnResolver     resolver.Resolver
	mu                 sync.Mutex
	calls              int
	lastTarget         resolver.Target
	lastCC             resolver.ClientConn
	lastOpts           resolver.BuildOptions
	observedDuringCall *string
	observer           *interconnectMetricsResolver
}

func (b *recordingResolverBuilder) Scheme() string { return b.scheme }

func (b *recordingResolverBuilder) Build(target resolver.Target, cc resolver.ClientConn, opts resolver.BuildOptions) (resolver.Resolver, error) {
	b.mu.Lock()
	b.calls++
	b.lastTarget = target
	b.lastCC = cc
	b.lastOpts = opts
	if b.observer != nil {
		if p := b.observer.observed.Load(); p != nil {
			v := *p
			b.observedDuringCall = &v
		} else {
			b.observedDuringCall = nil
		}
	}
	res, err := b.returnResolver, b.buildErr
	b.mu.Unlock()
	return res, err
}

type authorityOverridingBuilder struct {
	resolver.Builder
}

func (authorityOverridingBuilder) OverrideAuthority(t resolver.Target) string {
	return t.Endpoint()
}

type noopResolver struct{}

func (noopResolver) ResolveNow(resolver.ResolveNowOptions) {}
func (noopResolver) Close()                                {}

type noopResolverClientConn struct {
	resolver.ClientConn
}

// TestGRPCClient_InterconnectDialServerAddress verifies end-to-end through
// newGRPCStorageClient, auth/grpctransport.configureDirectPath, and
// interconnectMetricsResolver that socket metrics (TCP, TLS handshake,
// network.io) record the same logical Interconnect host as RPC attempt metrics.
func TestGRPCClient_InterconnectDialServerAddress(t *testing.T) {
	const (
		directHost        = "storage-direct.googleapis.com"
		mtlsDirectHost    = "storage-direct.mtls.googleapis.com"
		preprodDirectHost = "storage-preprod-direct.sandbox.googleapis.com"
	)

	// Include storage.mtls.googleapis.com because auth/grpctransport keeps the
	// non-direct authority override for storage-direct.mtls.googleapis.com.
	addr, tlsCfg := startTestTLSGRPCServer(t, directHost, mtlsDirectHost, "storage.mtls.googleapis.com", preprodDirectHost)
	metadataAddr := startTestMetadataServer(t, http.StatusOK, defaultUniverseDomain)

	tests := []struct {
		name     string
		env      map[string]string
		opts     []option.ClientOption
		wantHost string
	}{
		{
			name:     "default_interconnect_option",
			opts:     []option.ClientOption{experimental.WithOtelDebugMetrics(), experimental.WithDirectPathXdsOverInterconnect()},
			wantHost: directHost,
		},
		{
			name:     "interconnect_env_true",
			env:      map[string]string{enableDirectPathXdsOverInterconnectEnvVar: "true"},
			opts:     []option.ClientOption{experimental.WithOtelDebugMetrics()},
			wantHost: directHost,
		},
		{
			name:     "debug_metrics_env_true",
			env:      map[string]string{envOtelDebugMetrics: "true"},
			opts:     []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect()},
			wantHost: directHost,
		},
		{
			name:     "mtls_always",
			env:      map[string]string{"GOOGLE_API_USE_MTLS_ENDPOINT": "always"},
			opts:     []option.ClientOption{experimental.WithOtelDebugMetrics(), experimental.WithDirectPathXdsOverInterconnect()},
			wantHost: mtlsDirectHost,
		},
		{
			name:     "explicit_default_endpoint",
			opts:     []option.ClientOption{experimental.WithOtelDebugMetrics(), experimental.WithDirectPathXdsOverInterconnect(), option.WithEndpoint("storage.googleapis.com:443")},
			wantHost: directHost,
		},
		{
			name:     "explicit_dns_endpoint",
			opts:     []option.ClientOption{experimental.WithOtelDebugMetrics(), experimental.WithDirectPathXdsOverInterconnect(), option.WithEndpoint("dns:///storage.googleapis.com:443")},
			wantHost: directHost,
		},
		{
			name:     "explicit_preprod_endpoint",
			opts:     []option.ClientOption{experimental.WithOtelDebugMetrics(), experimental.WithDirectPathXdsOverInterconnect(), option.WithEndpoint("storage-preprod.sandbox.googleapis.com:443")},
			wantHost: preprodDirectHost,
		},
		{
			name:     "explicit_uppercase_endpoint",
			opts:     []option.ClientOption{experimental.WithOtelDebugMetrics(), experimental.WithDirectPathXdsOverInterconnect(), option.WithEndpoint("STORAGE.GOOGLEAPIS.COM:443")},
			wantHost: directHost,
		},
		{
			name:     "explicit_uppercase_direct_endpoint",
			opts:     []option.ClientOption{experimental.WithOtelDebugMetrics(), option.WithEndpoint("STORAGE-DIRECT.GOOGLEAPIS.COM:443")},
			wantHost: directHost,
		},
		{
			name:     "s2a_skipped_when_directpath_enabled",
			env:      map[string]string{"EXPERIMENTAL_GOOGLE_API_USE_S2A": "true"},
			opts:     []option.ClientOption{experimental.WithOtelDebugMetrics(), experimental.WithDirectPathXdsOverInterconnect()},
			wantHost: directHost,
		},
	}

	socketAndAttemptMetrics := []string{
		"gcp.storage.client.network.tcp.connect.duration",
		"gcp.storage.client.network.tls.handshake.duration",
		"gcp.storage.client.network.io",
		"gcp.storage.client.attempts",
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clearInterconnectMetricsTestEnv(t)
			t.Setenv("GCE_METADATA_HOST", metadataAddr)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}

			manualC2P := manual.NewBuilderWithScheme(directPathScheme)
			manualC2P.InitialState(resolver.State{Addresses: []resolver.Address{{Addr: addr}}})
			setDefaultC2PResolverBuilderForTest(t, func() resolver.Builder { return manualC2P })

			// Leave ServerName empty so gRPC verifies TLS against the channel's
			// effective :authority (including auth's authority override on mTLS).
			bundle := &testTLSBundle{tc: credentials.NewTLS(tlsCfg.Clone())}
			mp, mr := newTestManualMeterProvider(t)

			opts := []option.ClientOption{
				option.WithTokenSource(oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "test-token"})),
				experimental.WithOtelMetrics(),
				experimental.WithMeterProvider(mp),
				option.WithGRPCDialOption(grpc.WithCredentialsBundle(bundle)),
			}
			opts = append(opts, tc.opts...)

			c, err := newGRPCStorageClient(t.Context(), withClientOptions(opts...))
			if err != nil {
				t.Fatalf("newGRPCStorageClient(%s) failed: %v", tc.name, err)
			}
			defer c.Close()

			callCtx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			_, _ = c.GetBucket(callCtx, "test-bucket", nil)

			if err := validateNetworkMetricServerAddresses(collectMetrics(t, mr), socketAndAttemptMetrics, []string{tc.wantHost}); err != nil {
				t.Errorf("newGRPCStorageClient(%s): %v", tc.name, err)
			}
		})
	}
}

// TestGRPCClient_InterconnectFallbackSkipsC2PResolver verifies offline and
// across both GCE and non-GCE runners that when Interconnect is requested but
// auth falls back to a non-C2P target, the google-c2p observer is never
// invoked and socket metrics remain on the configured host.
func TestGRPCClient_InterconnectFallbackSkipsC2PResolver(t *testing.T) {
	const (
		defaultHost = "storage.googleapis.com"
		customHost  = "my-proxy.example.com"
	)

	addr, tlsCfg := startTestTLSGRPCServer(t, defaultHost, customHost)
	metadataAddr := startTestMetadataServer(t, http.StatusOK, defaultUniverseDomain)

	defaultCreds := option.WithTokenSource(oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "test-token"}))
	nonGDUCreds := option.WithAuthCredentials(auth.NewCredentials(&auth.CredentialsOptions{
		TokenProvider: staticTokenProvider("test-token"),
		UniverseDomainProvider: auth.CredentialsPropertyFunc(func(context.Context) (string, error) {
			return "example.com", nil
		}),
	}))
	errUniverseCreds := option.WithAuthCredentials(auth.NewCredentials(&auth.CredentialsOptions{
		TokenProvider: staticTokenProvider("test-token"),
		UniverseDomainProvider: auth.CredentialsPropertyFunc(func(context.Context) (string, error) {
			return "", errors.New("universe domain lookup failed")
		}),
	}))

	tests := []struct {
		name       string
		env        map[string]string
		opts       []option.ClientOption
		wantTarget string
		wantHost   string
	}{
		{
			name:       "directpath_disabled",
			env:        map[string]string{directPathDisableEnvVar: "true"},
			opts:       []option.ClientOption{defaultCreds},
			wantTarget: defaultHost + ":443",
			wantHost:   defaultHost,
		},
		{
			name:       "credential_non_gdu_universe",
			opts:       []option.ClientOption{nonGDUCreds},
			wantTarget: defaultHost + ":443",
			wantHost:   defaultHost,
		},
		{
			name:       "credential_universe_error",
			opts:       []option.ClientOption{errUniverseCreds},
			wantTarget: defaultHost + ":443",
			wantHost:   defaultHost,
		},
		{
			name:       "custom_non_googleapis_endpoint",
			opts:       []option.ClientOption{defaultCreds, option.WithEndpoint(customHost + ":443")},
			wantTarget: customHost + ":443",
			wantHost:   customHost,
		},
	}

	socketMetrics := []string{
		"gcp.storage.client.network.tcp.connect.duration",
		"gcp.storage.client.network.tls.handshake.duration",
		"gcp.storage.client.network.io",
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clearInterconnectMetricsTestEnv(t)
			t.Setenv("GCE_METADATA_HOST", metadataAddr)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}

			recorder := &recordingResolverBuilder{scheme: directPathScheme, returnResolver: noopResolver{}}
			setDefaultC2PResolverBuilderForTest(t, func() resolver.Builder { return recorder })

			// Intercept grpc.DialContext's default passthrough scheme so fallback
			// targets connect to the local TLS server without external traffic.
			// Fallback uses TransportCredentials (not DirectPath's CredentialsBundle).
			manualPassthrough := manual.NewBuilderWithScheme("passthrough")
			manualPassthrough.InitialState(resolver.State{Addresses: []resolver.Address{{Addr: addr}}})
			mp, mr := newTestManualMeterProvider(t)

			opts := []option.ClientOption{
				experimental.WithDirectPathXdsOverInterconnect(),
				experimental.WithOtelDebugMetrics(),
				experimental.WithMeterProvider(mp),
				option.WithGRPCDialOption(grpc.WithResolvers(manualPassthrough)),
				option.WithGRPCDialOption(grpc.WithTransportCredentials(credentials.NewTLS(tlsCfg.Clone()))),
			}
			opts = append(opts, tc.opts...)

			c, err := newGRPCStorageClient(t.Context(), withClientOptions(opts...))
			if err != nil {
				t.Fatalf("newGRPCStorageClient(%s) failed: %v", tc.name, err)
			}
			defer c.Close()

			if got := c.raw.Connection().Target(); got != tc.wantTarget {
				t.Errorf("newGRPCStorageClient(%s) target = %q, want %q", tc.name, got, tc.wantTarget)
			}
			waitForConnState(t, c.raw.Connection(), connectivity.Ready)
			callCtx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			_, _ = c.GetBucket(callCtx, "test-bucket", nil)

			recorder.mu.Lock()
			calls := recorder.calls
			recorder.mu.Unlock()
			if calls != 0 {
				t.Errorf("newGRPCStorageClient(%s) invoked c2p resolver %d times, want 0", tc.name, calls)
			}
			if err := validateNetworkMetricServerAddresses(collectMetrics(t, mr), socketMetrics, []string{tc.wantHost}); err != nil {
				t.Errorf("newGRPCStorageClient(%s): %v", tc.name, err)
			}
		})
	}
}

// TestGRPCNetworkMetricsServerAddress verifies low-level dialer and
// interconnectMetricsResolver server.address attribution across non-blocking,
// blocking (grpc.WithBlock), mTLS, plain DirectPath, non-C2P fallback, and
// sentinel query targets.
func TestGRPCNetworkMetricsServerAddress(t *testing.T) {
	addr := startTestInsecureGRPCServer(t)

	const (
		configured = "storage.googleapis.com"
		direct     = "storage-direct.googleapis.com"
		mtlsDirect = "storage-direct.mtls.googleapis.com"
	)

	tests := []struct {
		name       string
		configured string
		target     string
		block      bool
		wantHost   string
	}{
		{
			name:       "first_socket_interconnect",
			configured: configured,
			target:     "google-c2p:///" + direct + "?force-xds",
			wantHost:   direct,
		},
		{
			name:       "blocking_dial_interconnect",
			configured: configured,
			target:     "google-c2p:///" + direct + "?force-xds",
			block:      true,
			wantHost:   direct,
		},
		{
			name:       "mtls_interconnect",
			configured: configured,
			target:     "google-c2p:///" + mtlsDirect + "?force-xds",
			wantHost:   mtlsDirect,
		},
		{
			name:       "plain_directpath_unchanged",
			configured: configured,
			target:     "google-c2p:///" + configured,
			wantHost:   configured,
		},
		{
			name:       "fallback_non_c2p_unchanged",
			configured: configured,
			target:     "passthrough:///" + addr,
			wantHost:   configured,
		},
		{
			name:       "sentinel_query_not_leaked",
			configured: configured,
			target:     "google-c2p:///" + direct + "?force-xds&secret=sentinel-value",
			wantHost:   direct,
		},
	}

	socketMetrics := []string{
		"gcp.storage.client.network.tcp.connect.duration",
		"gcp.storage.client.network.tls.handshake.duration",
		"gcp.storage.client.network.io",
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clearInterconnectMetricsTestEnv(t)
			cm, mr := newTestMetrics(t, true)
			base := manual.NewBuilderWithScheme(directPathScheme)
			base.InitialState(resolver.State{Addresses: []resolver.Address{{Addr: addr}}})

			observer := &interconnectMetricsResolver{Builder: base}
			dialOpts, hasDialer := grpcNetworkMetricsRawDialOptionsWithTarget(tc.configured, cm, nil, &observer.observed)
			if !hasDialer {
				t.Fatalf("grpcNetworkMetricsRawDialOptionsWithTarget(%q) hasDialer = false, want true", tc.configured)
			}
			dialOpts = append(dialOpts,
				grpc.WithTransportCredentials(insecure.NewCredentials()),
				grpc.WithResolvers(observer),
			)
			if tc.block {
				dialOpts = append(dialOpts, grpc.WithBlock())
			}

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			conn, err := grpc.DialContext(ctx, tc.target, dialOpts...)
			if err != nil {
				t.Fatalf("grpc.DialContext(%q) failed: %v", tc.target, err)
			}
			defer conn.Close()
			_ = conn.Invoke(ctx, "/test.Svc/Ping", nil, nil)

			if err := validateNetworkMetricServerAddresses(collectMetrics(t, mr), socketMetrics, []string{tc.wantHost}); err != nil {
				t.Errorf("grpc.DialContext(%q): %v", tc.target, err)
			}
		})
	}
}

// TestGRPCNetworkMetricsServerAddress_DNSUsesConfiguredHost verifies that
// sampled DNS lookups still resolve and record the configured host while TCP,
// TLS handshake, and network.io record the observed Interconnect host.
func TestGRPCNetworkMetricsServerAddress_DNSUsesConfiguredHost(t *testing.T) {
	clearInterconnectMetricsTestEnv(t)
	addr := startTestInsecureGRPCServer(t)

	origDefault := isDefaultDNSLookupHost
	origLookup := dnsLookupHost
	origNow := dnsNow
	t.Cleanup(func() {
		isDefaultDNSLookupHost = origDefault
		dnsLookupHost = origLookup
		dnsNow = origNow
	})

	const (
		configured = "storage.googleapis.com"
		direct     = "storage-direct.googleapis.com"
	)

	lookedUp := make(chan string, 1)
	isDefaultDNSLookupHost = false
	dnsLookupHost = func(_ context.Context, host string) ([]string, error) {
		select {
		case lookedUp <- host:
		default:
		}
		return []string{"127.0.0.1"}, nil
	}
	dnsNow = func() time.Time { return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) }

	cm, mr := newTestMetrics(t, true)
	base := manual.NewBuilderWithScheme(directPathScheme)
	base.InitialState(resolver.State{Addresses: []resolver.Address{{Addr: addr}}})
	observer := &interconnectMetricsResolver{Builder: base}

	dialOpts, _ := grpcNetworkMetricsRawDialOptionsWithTarget(configured, cm, nil, &observer.observed)
	dialOpts = append(dialOpts,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithResolvers(observer),
	)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	conn, err := grpc.DialContext(ctx, "google-c2p:///"+direct+"?force-xds", dialOpts...)
	if err != nil {
		t.Fatalf("grpc.DialContext() failed: %v", err)
	}
	defer conn.Close()
	_ = conn.Invoke(ctx, "/test.Svc/Ping", nil, nil)

	select {
	case host := <-lookedUp:
		if host != configured {
			t.Errorf("dnsLookupHost called with %q, want %q", host, configured)
		}
	case <-ctx.Done():
		t.Fatalf("timed out waiting for dnsLookupHost: %v", ctx.Err())
	}

	// Wait briefly for the asynchronous DNS metric recording goroutine to finish.
	var got map[string]metricdata.Metrics
	deadline := time.Now().Add(2 * time.Second)
	for {
		got = collectMetrics(t, mr)
		if _, ok := got["gcp.storage.client.network.dns.lookup.duration"]; ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for gcp.storage.client.network.dns.lookup.duration")
		}
		time.Sleep(10 * time.Millisecond)
	}

	if err := validateNetworkMetricServerAddresses(got, []string{"gcp.storage.client.network.dns.lookup.duration"}, []string{configured}); err != nil {
		t.Errorf("validateNetworkMetricServerAddresses(dns, %q) failed: %v", configured, err)
	}
	socketMetrics := []string{
		"gcp.storage.client.network.tcp.connect.duration",
		"gcp.storage.client.network.tls.handshake.duration",
		"gcp.storage.client.network.io",
	}
	if err := validateNetworkMetricServerAddresses(got, socketMetrics, []string{direct}); err != nil {
		t.Errorf("validateNetworkMetricServerAddresses(socket, %q) failed: %v", direct, err)
	}
}

// TestGRPCNetworkMetricsServerAddress_SharedProviderIsolation verifies that an
// Interconnect client and a regular client sharing one MeterProvider do not
// leak observed hosts across channels.
func TestGRPCNetworkMetricsServerAddress_SharedProviderIsolation(t *testing.T) {
	clearInterconnectMetricsTestEnv(t)
	addr := startTestInsecureGRPCServer(t)
	mp, mr := newTestManualMeterProvider(t)

	newSharedClientMetrics := func(t *testing.T) *clientMetrics {
		t.Helper()
		cm, _, err := initMetrics(t.Context(), "project-id", "GRPC", &storageConfig{
			enableOtelMetrics:      true,
			enableOtelDebugMetrics: true,
			meterProvider:          mp,
		})
		if err != nil {
			t.Fatalf("initMetrics() failed: %v", err)
		}
		return cm
	}

	const (
		configured = "storage.googleapis.com"
		direct     = "storage-direct.googleapis.com"
	)

	// Client 1: Interconnect with observer.
	cmIC := newSharedClientMetrics(t)
	baseIC := manual.NewBuilderWithScheme(directPathScheme)
	baseIC.InitialState(resolver.State{Addresses: []resolver.Address{{Addr: addr}}})
	icObserver := &interconnectMetricsResolver{Builder: baseIC}
	icOpts, _ := grpcNetworkMetricsRawDialOptionsWithTarget(configured, cmIC, nil, &icObserver.observed)
	icOpts = append(icOpts, grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithResolvers(icObserver))

	// Client 2: regular channel without observer.
	cmPlain := newSharedClientMetrics(t)
	plainOpts := append(
		grpcNetworkMetricsRawDialOptions(configured, cmPlain, nil),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	c1, err := grpc.DialContext(ctx, "google-c2p:///"+direct+"?force-xds", icOpts...)
	if err != nil {
		t.Fatalf("grpc.DialContext(interconnect) failed: %v", err)
	}
	defer c1.Close()
	c2, err := grpc.DialContext(ctx, "passthrough:///"+addr, plainOpts...)
	if err != nil {
		t.Fatalf("grpc.DialContext(plain) failed: %v", err)
	}
	defer c2.Close()

	_ = c1.Invoke(ctx, "/test.Svc/Ping", nil, nil)
	_ = c2.Invoke(ctx, "/test.Svc/Ping", nil, nil)

	socketMetrics := []string{
		"gcp.storage.client.network.tcp.connect.duration",
		"gcp.storage.client.network.tls.handshake.duration",
		"gcp.storage.client.network.io",
	}
	if err := validateNetworkMetricServerAddresses(collectMetrics(t, mr), socketMetrics, []string{direct, configured}); err != nil {
		t.Errorf("validateNetworkMetricServerAddresses(shared provider, [%q, %q]) failed: %v", direct, configured, err)
	}
}

// TestGRPCNetworkMetricsServerAddress_IdleExitRebuildsResolver verifies that
// exiting idle triggers a fresh resolver Build and TCP dial while keeping
// socket metrics attributed to the observed Interconnect host.
func TestGRPCNetworkMetricsServerAddress_IdleExitRebuildsResolver(t *testing.T) {
	clearInterconnectMetricsTestEnv(t)
	addr := startTestInsecureGRPCServer(t)

	const (
		configured = "storage.googleapis.com"
		direct     = "storage-direct.googleapis.com"
	)
	socketMetrics := []string{
		"gcp.storage.client.network.tcp.connect.duration",
		"gcp.storage.client.network.tls.handshake.duration",
		"gcp.storage.client.network.io",
	}

	cm, mr := newTestMetrics(t, true)
	base := manual.NewBuilderWithScheme(directPathScheme)
	base.InitialState(resolver.State{Addresses: []resolver.Address{{Addr: addr}}})
	var buildCalls atomic.Int32
	base.BuildCallback = func(resolver.Target, resolver.ClientConn, resolver.BuildOptions) {
		buildCalls.Add(1)
	}
	observer := &interconnectMetricsResolver{Builder: base}
	dialOpts, _ := grpcNetworkMetricsRawDialOptionsWithTarget(configured, cm, nil, &observer.observed)
	dialOpts = append(dialOpts,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithResolvers(observer),
		grpc.WithIdleTimeout(50*time.Millisecond),
	)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	conn, err := grpc.DialContext(ctx, "google-c2p:///"+direct+"?force-xds", dialOpts...)
	if err != nil {
		t.Fatalf("grpc.DialContext() failed: %v", err)
	}
	defer conn.Close()

	_ = conn.Invoke(ctx, "/test.Svc/Ping", nil, nil)
	// Wait for the channel to enter idle, then issue another RPC to force a
	// fresh Build call and a second TCP dial.
	waitForConnState(t, conn, connectivity.Idle)
	_ = conn.Invoke(ctx, "/test.Svc/Ping", nil, nil)

	if got := buildCalls.Load(); got < 2 {
		t.Errorf("idle-exit resolver Build count = %d, want >= 2", got)
	}
	got := collectMetrics(t, mr)
	if err := validateNetworkMetricServerAddresses(got, socketMetrics, []string{direct}); err != nil {
		t.Errorf("idle-exit validateNetworkMetricServerAddresses(%q) failed: %v", direct, err)
	}
	tcpCount, err := histogramTotalCount(got["gcp.storage.client.network.tcp.connect.duration"])
	if err != nil {
		t.Fatalf("histogramTotalCount(tcp) failed: %v", err)
	}
	if tcpCount < 2 {
		t.Errorf("idle-exit tcp.connect.duration sample count = %d, want >= 2", tcpCount)
	}
}

// TestGRPCNetworkMetricsServerAddress_ConcurrentDialsAndReconnect verifies
// that concurrent round-robin subchannel dials and a subsequent address-refresh
// reconnect keep socket metrics on the observed Interconnect host under -race.
func TestGRPCNetworkMetricsServerAddress_ConcurrentDialsAndReconnect(t *testing.T) {
	clearInterconnectMetricsTestEnv(t)
	addr1 := startTestInsecureGRPCServer(t)
	addr2 := startTestInsecureGRPCServer(t)
	addr3 := startTestInsecureGRPCServer(t)

	const (
		configured = "storage.googleapis.com"
		direct     = "storage-direct.googleapis.com"
	)
	socketMetrics := []string{
		"gcp.storage.client.network.tcp.connect.duration",
		"gcp.storage.client.network.tls.handshake.duration",
		"gcp.storage.client.network.io",
	}

	cm, mr := newTestMetrics(t, true)
	base := manual.NewBuilderWithScheme(directPathScheme)
	base.InitialState(resolver.State{
		Addresses: []resolver.Address{{Addr: addr1}, {Addr: addr2}},
	})
	observer := &interconnectMetricsResolver{Builder: base}
	dialOpts, _ := grpcNetworkMetricsRawDialOptionsWithTarget(configured, cm, nil, &observer.observed)
	dialOpts = append(dialOpts,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithResolvers(observer),
		grpc.WithDefaultServiceConfig(`{"loadBalancingConfig":[{"round_robin":{}}]}`),
	)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	conn, err := grpc.DialContext(ctx, "google-c2p:///"+direct+"?force-xds", dialOpts...)
	if err != nil {
		t.Fatalf("grpc.DialContext() failed: %v", err)
	}
	defer conn.Close()

	// Drive concurrent RPCs across both round-robin subchannels, wait until
	// both initial TCP dials have recorded, then swap to a third listener to
	// force a fresh reconnect dial.
	waitTCPCount := func(want uint64, phase string) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for {
			_ = conn.Invoke(ctx, "/test.Svc/Ping", nil, nil)
			got := collectMetrics(t, mr)
			if m, ok := got["gcp.storage.client.network.tcp.connect.duration"]; ok {
				if count, err := histogramTotalCount(m); err == nil && count >= want {
					return
				}
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for >= %d TCP dials (%s)", want, phase)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}

	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = conn.Invoke(ctx, "/test.Svc/Ping", nil, nil)
		}()
	}
	wg.Wait()
	waitTCPCount(2, "initial round-robin subchannels")

	base.UpdateState(resolver.State{Addresses: []resolver.Address{{Addr: addr3}}})
	waitTCPCount(3, "reconnect to third listener")

	got := collectMetrics(t, mr)
	if err := validateNetworkMetricServerAddresses(got, socketMetrics, []string{direct}); err != nil {
		t.Errorf("concurrent/reconnect validateNetworkMetricServerAddresses(%q) failed: %v", direct, err)
	}
}

// TestInterconnectMetricsResolver verifies interconnectMetricsResolver.Build
// target filtering, port/query normalization, unchanged delegate forwarding,
// error propagation, and single-publish stability across rebuilds.
func TestInterconnectMetricsResolver(t *testing.T) {
	tests := []struct {
		name         string
		rawTarget    string
		buildErr     error
		wantObserved string
	}{
		{
			name:         "default_interconnect",
			rawTarget:    "google-c2p:///storage-direct.googleapis.com?force-xds",
			wantObserved: "storage-direct.googleapis.com",
		},
		{
			name:         "mtls_interconnect",
			rawTarget:    "google-c2p:///storage-direct.mtls.googleapis.com?force-xds",
			wantObserved: "storage-direct.mtls.googleapis.com",
		},
		{
			name:         "preprod_interconnect",
			rawTarget:    "google-c2p:///storage-preprod-direct.sandbox.googleapis.com?force-xds",
			wantObserved: "storage-preprod-direct.sandbox.googleapis.com",
		},
		{
			name:         "port_stripped",
			rawTarget:    "google-c2p:///storage-direct.googleapis.com:443?force-xds",
			wantObserved: "storage-direct.googleapis.com",
		},
		{
			name:         "force_xds_key_with_false_value",
			rawTarget:    "google-c2p:///storage-direct.googleapis.com?force-xds=false",
			wantObserved: "storage-direct.googleapis.com",
		},
		{
			name:         "sentinel_query_param_not_leaked",
			rawTarget:    "google-c2p:///storage-direct.googleapis.com?force-xds&auth=secret-token",
			wantObserved: "storage-direct.googleapis.com",
		},
		{
			name:         "delegate_error_propagated",
			rawTarget:    "google-c2p:///storage-direct.googleapis.com?force-xds",
			buildErr:     errors.New("delegate build failed"),
			wantObserved: "storage-direct.googleapis.com",
		},
		{
			name:         "plain_directpath_no_force_xds",
			rawTarget:    "google-c2p:///storage.googleapis.com",
			wantObserved: "",
		},
		{
			name:         "force_xds_as_value_only",
			rawTarget:    "google-c2p:///storage-direct.googleapis.com?ref=force-xds",
			wantObserved: "",
		},
		{
			name:         "non_empty_authority_rejected",
			rawTarget:    "google-c2p://authority/storage-direct.googleapis.com?force-xds",
			wantObserved: "",
		},
		{
			name:         "empty_endpoint_rejected",
			rawTarget:    "google-c2p:///?force-xds",
			wantObserved: "",
		},
		{
			name:         "unknown_host_without_force_xds",
			rawTarget:    "google-c2p:///unknown",
			wantObserved: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			u, err := url.Parse(tc.rawTarget)
			if err != nil {
				t.Fatalf("url.Parse(%q) failed: %v", tc.rawTarget, err)
			}
			wantRes := noopResolver{}
			recorder := &recordingResolverBuilder{
				scheme:         directPathScheme,
				returnResolver: wantRes,
				buildErr:       tc.buildErr,
			}
			observer := &interconnectMetricsResolver{Builder: recorder}
			recorder.observer = observer

			target := resolver.Target{URL: *u}
			wantCC := &noopResolverClientConn{}
			wantOpts := resolver.BuildOptions{Authority: "storage-direct.googleapis.com"}
			gotRes, gotErr := observer.Build(target, wantCC, wantOpts)

			if !errors.Is(gotErr, tc.buildErr) {
				t.Errorf("observer.Build(%q) err = %v, want %v", tc.rawTarget, gotErr, tc.buildErr)
			}
			if gotRes != wantRes {
				t.Errorf("observer.Build(%q) resolver = %v, want %v", tc.rawTarget, gotRes, wantRes)
			}
			if recorder.calls != 1 {
				t.Errorf("observer.Build(%q) delegate calls = %d, want 1", tc.rawTarget, recorder.calls)
			}
			if recorder.lastTarget.URL.String() != target.URL.String() {
				t.Errorf("observer.Build(%q) delegate target = %q, want %q", tc.rawTarget, recorder.lastTarget.URL.String(), target.URL.String())
			}
			if recorder.lastCC != wantCC {
				t.Errorf("observer.Build(%q) delegate cc = %v, want %v", tc.rawTarget, recorder.lastCC, wantCC)
			}
			if recorder.lastOpts.Authority != wantOpts.Authority {
				t.Errorf("observer.Build(%q) delegate authority = %q, want %q", tc.rawTarget, recorder.lastOpts.Authority, wantOpts.Authority)
			}

			gotDuring := ""
			if recorder.observedDuringCall != nil {
				gotDuring = *recorder.observedDuringCall
			}
			if gotDuring != tc.wantObserved {
				t.Errorf("observer.Build(%q) observed host inside delegate = %q, want %q", tc.rawTarget, gotDuring, tc.wantObserved)
			}

			// A second Build call (e.g. idle exit) keeps the first published host.
			if tc.wantObserved != "" {
				secondURL, err := url.Parse("google-c2p:///other-direct.googleapis.com?force-xds")
				if err != nil {
					t.Fatalf("url.Parse(rebuild target) failed: %v", err)
				}
				_, _ = observer.Build(resolver.Target{URL: *secondURL}, nil, wantOpts)
				if p := observer.observed.Load(); p == nil || *p != tc.wantObserved {
					t.Errorf("observer.Build(%q) after rebuild: observed = %s, want %q", tc.rawTarget, formatStringPtr(p), tc.wantObserved)
				}
			}
		})
	}
}

// TestIsOtelDebugMetricsEnabled_DisabledAndInvalidEnv verifies that
// WithDisabledClientMetrics overrides GOOGLE_CLOUD_GO_STORAGE_ENABLE_DEBUG_METRICS
// and that empty or non-boolean env values fall back to the config option.
func TestIsOtelDebugMetricsEnabled_DisabledAndInvalidEnv(t *testing.T) {
	tests := []struct {
		name      string
		envVal    string
		cfg       storageConfig
		wantState bool
	}{
		{
			name:      "disabled_client_metrics_overrides_env_true",
			envVal:    "true",
			cfg:       storageConfig{disableClientMetrics: true, enableOtelDebugMetrics: true},
			wantState: false,
		},
		{
			name:      "empty_env_falls_back_to_option_true",
			envVal:    "",
			cfg:       storageConfig{enableOtelDebugMetrics: true},
			wantState: true,
		},
		{
			name:      "invalid_env_falls_back_to_option_true",
			envVal:    "not-a-bool",
			cfg:       storageConfig{enableOtelDebugMetrics: true},
			wantState: true,
		},
		{
			name:      "invalid_env_falls_back_to_option_false",
			envVal:    "not-a-bool",
			cfg:       storageConfig{enableOtelDebugMetrics: false},
			wantState: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(envOtelDebugMetrics, tc.envVal)
			if got := isOtelDebugMetricsEnabled(&tc.cfg); got != tc.wantState {
				t.Errorf("isOtelDebugMetricsEnabled(%+v) with %s=%q = %v, want %v", tc.cfg, envOtelDebugMetrics, tc.envVal, got, tc.wantState)
			}
		})
	}
}

// TestApplyGRPCNetworkMetricsOptions verifies added option counts and
// prepend/append placement across Interconnect eligibility, pool-size, proxy,
// nil-builder, and AuthorityOverrider combinations.
func TestApplyGRPCNetworkMetricsOptions(t *testing.T) {
	debugCM, _ := newTestMetrics(t, true)
	standardCM, _ := newTestMetrics(t, false)
	validBuilder := &recordingResolverBuilder{scheme: directPathScheme, returnResolver: noopResolver{}}
	overrideBuilder := authorityOverridingBuilder{Builder: validBuilder}
	dummyConn, err := grpc.NewClient("passthrough:///127.0.0.1:1", grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("grpc.NewClient() failed: %v", err)
	}
	t.Cleanup(func() { _ = dummyConn.Close() })

	// Expected added options from applyGRPCNetworkMetricsOptions:
	//   wantEarly=0, wantLate=false: no dial instruments enabled
	//   wantEarly=1, wantLate=false: proxy configured for target (stats handler only)
	//   wantEarly=2, wantLate=false: custom dialer + stats handler (no observer)
	//   wantEarly=2, wantLate=true:  custom dialer + stats handler (prepended) + observer resolver (appended)
	tests := []struct {
		name      string
		env       map[string]string
		opts      []option.ClientOption
		metrics   *clientMetrics
		builder   resolver.Builder
		wantEarly int
		wantLate  bool
	}{
		{
			name:      "plain_no_interconnect",
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
		},
		{
			name:      "interconnect_option",
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect()},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
			wantLate:  true,
		},
		{
			name:      "interconnect_env_true",
			env:       map[string]string{enableDirectPathXdsOverInterconnectEnvVar: "true"},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
			wantLate:  true,
		},
		{
			name:      "interconnect_env_1",
			env:       map[string]string{enableDirectPathXdsOverInterconnectEnvVar: "1"},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
			wantLate:  true,
		},
		{
			name:      "interconnect_env_false_overrides_option",
			env:       map[string]string{enableDirectPathXdsOverInterconnectEnvVar: "false"},
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect()},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
		},
		{
			name:      "interconnect_env_0_overrides_option",
			env:       map[string]string{enableDirectPathXdsOverInterconnectEnvVar: "0"},
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect()},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
		},
		{
			name:      "interconnect_env_false_plain",
			env:       map[string]string{enableDirectPathXdsOverInterconnectEnvVar: "false"},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
		},
		{
			name:      "interconnect_env_empty_with_option",
			env:       map[string]string{enableDirectPathXdsOverInterconnectEnvVar: ""},
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect()},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
			wantLate:  true,
		},
		{
			name:      "interconnect_env_invalid_with_option",
			env:       map[string]string{enableDirectPathXdsOverInterconnectEnvVar: "unknown"},
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect()},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
			wantLate:  true,
		},
		{
			name:      "interconnect_env_invalid_plain",
			env:       map[string]string{enableDirectPathXdsOverInterconnectEnvVar: "bogus"},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
		},
		{
			name:      "directpath_disable_env_true_skips_observer",
			env:       map[string]string{directPathDisableEnvVar: "true"},
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect()},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
		},
		{
			name:      "directpath_disable_env_1_skips_observer",
			env:       map[string]string{directPathDisableEnvVar: "1"},
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect()},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
		},
		{
			name:      "directpath_disable_env_false_keeps_observer",
			env:       map[string]string{directPathDisableEnvVar: "false"},
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect()},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
			wantLate:  true,
		},
		{
			name:      "directpath_disable_env_empty_keeps_observer",
			env:       map[string]string{directPathDisableEnvVar: ""},
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect()},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
			wantLate:  true,
		},
		{
			name:      "directpath_disable_env_invalid_keeps_observer",
			env:       map[string]string{directPathDisableEnvVar: "not-a-bool"},
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect()},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
			wantLate:  true,
		},
		{
			name:      "non_ic_mtls_always_skips_observer",
			env:       map[string]string{"GOOGLE_API_USE_MTLS_ENDPOINT": "always"},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
		},
		{
			name:      "ic_mtls_always",
			env:       map[string]string{"GOOGLE_API_USE_MTLS_ENDPOINT": "always"},
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect()},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
			wantLate:  true,
		},
		{
			name:      "ic_mtls_auto",
			env:       map[string]string{"GOOGLE_API_USE_MTLS_ENDPOINT": "auto"},
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect()},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
			wantLate:  true,
		},
		{
			name:      "ic_mtls_never",
			env:       map[string]string{"GOOGLE_API_USE_MTLS_ENDPOINT": "never"},
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect()},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
			wantLate:  true,
		},
		{
			name:      "ic_mtls_invalid",
			env:       map[string]string{"GOOGLE_API_USE_MTLS_ENDPOINT": "invalid"},
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect()},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
			wantLate:  true,
		},
		{
			name:      "ic_legacy_mtls_always",
			env:       map[string]string{"GOOGLE_API_USE_MTLS": "always"},
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect()},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
			wantLate:  true,
		},
		{
			name:      "ic_s2a_enabled",
			env:       map[string]string{"EXPERIMENTAL_GOOGLE_API_USE_S2A": "true"},
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect()},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
			wantLate:  true,
		},
		{
			name:      "ic_universe_option_non_gdu_skips_observer",
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect(), option.WithUniverseDomain("example.com")},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
		},
		{
			name:      "ic_universe_env_non_gdu_skips_observer",
			env:       map[string]string{universeDomainEnvVar: "example.com"},
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect()},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
		},
		{
			name:      "ic_universe_option_gdu_overrides_non_gdu_env",
			env:       map[string]string{universeDomainEnvVar: "example.com"},
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect(), option.WithUniverseDomain(defaultUniverseDomain)},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
			wantLate:  true,
		},
		{
			name:      "ic_without_authentication_skips_observer",
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect(), option.WithoutAuthentication()},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
		},
		{
			name:      "ic_with_api_key_skips_observer",
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect(), option.WithAPIKey("test-key")},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
		},
		{
			name:      "ic_legacy_auth_env_observer_remains_noop_without_force_xds",
			env:       map[string]string{"GOOGLE_API_GO_EXPERIMENTAL_DISABLE_NEW_AUTH_LIB": "true"},
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect()},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
			wantLate:  true,
		},
		{
			name:      "ic_empty_endpoint",
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect(), option.WithEndpoint("")},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
			wantLate:  true,
		},
		{
			name:      "ic_explicit_default_endpoint",
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect(), option.WithEndpoint("storage.googleapis.com:443")},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
			wantLate:  true,
		},
		{
			name:      "ic_explicit_dns_endpoint",
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect(), option.WithEndpoint("dns:///storage.googleapis.com:443")},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
			wantLate:  true,
		},
		{
			name:      "explicit_uppercase_direct_no_option",
			opts:      []option.ClientOption{option.WithEndpoint("STORAGE-DIRECT.GOOGLEAPIS.COM:443")},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
			wantLate:  true,
		},
		{
			name:      "explicit_c2p_force_xds_no_option",
			opts:      []option.ClientOption{option.WithEndpoint("google-c2p:///storage-direct.googleapis.com?force-xds")},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
			wantLate:  true,
		},
		{
			name:      "explicit_c2p_uppercase_force_xds_skips_observer",
			opts:      []option.ClientOption{option.WithEndpoint("google-c2p:///storage.googleapis.com?FORCE-XDS")},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
		},
		{
			name:      "ic_directpath_disabled_by_option_skips_observer",
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect(), internaloption.EnableDirectPath(false)},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
		},
		{
			name:      "ic_custom_host_unix_scheme_skips_observer",
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect(), option.WithEndpoint("unix:///tmp/storage.sock")},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
		},
		{
			name:      "ic_custom_host_passthrough_scheme_skips_observer",
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect(), option.WithEndpoint("passthrough:///127.0.0.1:1")},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
		},
		{
			name:      "ic_custom_host_loopback_no_scheme",
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect(), option.WithEndpoint("127.0.0.1:1")},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
			wantLate:  true,
		},
		{
			name:      "emulator_host_grpc_skips_observer",
			env:       map[string]string{"STORAGE_EMULATOR_HOST_GRPC": "localhost:9000"},
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect()},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
		},
		{
			name:      "ic_pool_size_0",
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect(), option.WithGRPCConnectionPool(0)},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
			wantLate:  true,
		},
		{
			name:      "ic_pool_size_1",
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect(), option.WithGRPCConnectionPool(1)},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
			wantLate:  true,
		},
		{
			name:      "ic_pool_size_2_excluded",
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect(), option.WithGRPCConnectionPool(2)},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
		},
		{
			name:      "ic_pool_size_max_int_excluded",
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect(), option.WithGRPCConnectionPool(math.MaxInt)},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
		},
		{
			name:      "ic_pool_size_negative_excluded",
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect(), option.WithGRPCConnectionPool(-1)},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
		},
		{
			name:      "ic_custom_grpc_conn_skips_observer",
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect(), option.WithGRPCConn(dummyConn)},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
		},
		{
			name:      "standard_metrics_only_adds_none",
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect()},
			metrics:   standardCM,
			builder:   validBuilder,
			wantEarly: 0,
		},
		{
			name:      "nil_metrics_adds_none",
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect()},
			metrics:   nil,
			builder:   validBuilder,
			wantEarly: 0,
		},
		{
			name: "https_proxy_matches_configured_host_skips_dialer_and_observer",
			env: map[string]string{
				"HTTPS_PROXY": "http://proxy.example.com:8080",
				"NO_PROXY":    "storage-direct.googleapis.com",
			},
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect()},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 1,
		},
		{
			name: "https_proxy_no_proxy_matches_configured_host",
			env: map[string]string{
				"HTTPS_PROXY": "http://proxy.example.com:8080",
				"NO_PROXY":    "storage.googleapis.com",
			},
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect()},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
			wantLate:  true,
		},
		{
			name: "http_proxy_only_keeps_dialer_and_observer",
			env: map[string]string{
				"HTTP_PROXY": "http://proxy.example.com:8080",
			},
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect()},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
			wantLate:  true,
		},
		{
			name:      "nil_c2p_builder_disable_grpc_modules",
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect()},
			metrics:   debugCM,
			builder:   nil,
			wantEarly: 2,
		},
		{
			name:      "authority_overrider_builder_skipped",
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect()},
			metrics:   debugCM,
			builder:   overrideBuilder,
			wantEarly: 2,
		},
	}

	sentinel := option.WithUserAgent("storage-test-sentinel")
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clearInterconnectMetricsTestEnv(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			in := append(defaultGRPCOptions(), tc.opts...)
			in = append(in, sentinel)
			got := applyGRPCNetworkMetricsOptions(in, tc.metrics, nil, tc.builder)

			wantAdded := tc.wantEarly
			if tc.wantLate {
				wantAdded++
			}
			if added := len(got) - len(in); added != wantAdded {
				t.Fatalf("applyGRPCNetworkMetricsOptions(%s) added %d options, want %d", tc.name, added, wantAdded)
			}
			// Verify exact placement: early options precede caller options, and
			// the late observer option (when present) follows the sentinel.
			sentinelIdx := tc.wantEarly + len(in) - 1
			if got[sentinelIdx] != sentinel {
				t.Errorf("applyGRPCNetworkMetricsOptions(%s) sentinel at index %d = %v, want %v", tc.name, sentinelIdx, got[sentinelIdx], sentinel)
			}
			if hasLate := sentinelIdx != len(got)-1; hasLate != tc.wantLate {
				t.Errorf("applyGRPCNetworkMetricsOptions(%s) appended late option = %v, want %v", tc.name, hasLate, tc.wantLate)
			}
		})
	}
}

// TestGRPCNetworkMetricsOptionOrder verifies that applyGRPCNetworkMetricsOptions
// preserves caller precedence for custom google-c2p resolvers, custom dialers,
// and custom authorities.
func TestGRPCNetworkMetricsOptionOrder(t *testing.T) {
	const (
		configured = "storage.googleapis.com"
		direct     = "storage-direct.googleapis.com"
	)

	addr, tlsCfg := startTestTLSGRPCServer(t, direct, "custom.authority.example")
	metadataAddr := startTestMetadataServer(t, http.StatusOK, defaultUniverseDomain)

	t.Run("caller_c2p_resolver_wins", func(t *testing.T) {
		clearInterconnectMetricsTestEnv(t)
		t.Setenv("GCE_METADATA_HOST", metadataAddr)

		// The observer wraps defaultRecorder; the caller supplies callerResolver
		// via option.WithGRPCDialOption(grpc.WithResolvers). Because grpc-go
		// selects the first matching local resolver, callerResolver must win and
		// defaultRecorder must not be called.
		defaultRecorder := &recordingResolverBuilder{scheme: directPathScheme, returnResolver: noopResolver{}}
		setDefaultC2PResolverBuilderForTest(t, func() resolver.Builder { return defaultRecorder })

		callerResolver := manual.NewBuilderWithScheme(directPathScheme)
		callerResolver.InitialState(resolver.State{Addresses: []resolver.Address{{Addr: addr}}})
		var callerBuilt atomic.Bool
		callerResolver.BuildCallback = func(resolver.Target, resolver.ClientConn, resolver.BuildOptions) {
			callerBuilt.Store(true)
		}

		clientTLS := tlsCfg.Clone()
		clientTLS.ServerName = direct
		bundle := &testTLSBundle{tc: credentials.NewTLS(clientTLS)}
		mp, mr := newTestManualMeterProvider(t)

		c, err := newGRPCStorageClient(t.Context(), withClientOptions(
			option.WithTokenSource(oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "test-token"})),
			experimental.WithDirectPathXdsOverInterconnect(),
			experimental.WithOtelDebugMetrics(),
			experimental.WithMeterProvider(mp),
			option.WithGRPCDialOption(grpc.WithResolvers(callerResolver)),
			option.WithGRPCDialOption(grpc.WithCredentialsBundle(bundle)),
		))
		if err != nil {
			t.Fatalf("newGRPCStorageClient() failed: %v", err)
		}
		defer c.Close()

		callCtx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		_, _ = c.GetBucket(callCtx, "test-bucket", nil)

		if !callerBuilt.Load() {
			t.Errorf("newGRPCStorageClient(WithResolvers): caller google-c2p resolver built = false, want true")
		}
		defaultRecorder.mu.Lock()
		defaultCalls := defaultRecorder.calls
		defaultRecorder.mu.Unlock()
		if defaultCalls != 0 {
			t.Errorf("newGRPCStorageClient(WithResolvers): observer google-c2p resolver calls = %d, want 0", defaultCalls)
		}
		if err := validateNetworkMetricServerAddresses(collectMetrics(t, mr), []string{"gcp.storage.client.network.tcp.connect.duration"}, []string{configured}); err != nil {
			t.Errorf("newGRPCStorageClient(WithResolvers): %v", err)
		}
	})

	t.Run("caller_dialer_wins_with_interconnect", func(t *testing.T) {
		clearInterconnectMetricsTestEnv(t)
		t.Setenv("GCE_METADATA_HOST", metadataAddr)

		manualC2P := manual.NewBuilderWithScheme(directPathScheme)
		manualC2P.InitialState(resolver.State{Addresses: []resolver.Address{{Addr: addr}}})
		setDefaultC2PResolverBuilderForTest(t, func() resolver.Builder { return manualC2P })

		var callerDialed atomic.Bool
		callerDialer := func(ctx context.Context, _ string) (net.Conn, error) {
			callerDialed.Store(true)
			var d net.Dialer
			return d.DialContext(ctx, "tcp", addr)
		}

		clientTLS := tlsCfg.Clone()
		clientTLS.ServerName = direct
		bundle := &testTLSBundle{tc: credentials.NewTLS(clientTLS)}
		mp, mr := newTestManualMeterProvider(t)

		c, err := newGRPCStorageClient(t.Context(), withClientOptions(
			option.WithTokenSource(oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "test-token"})),
			experimental.WithDirectPathXdsOverInterconnect(),
			experimental.WithOtelDebugMetrics(),
			experimental.WithMeterProvider(mp),
			option.WithGRPCDialOption(grpc.WithContextDialer(callerDialer)),
			option.WithGRPCDialOption(grpc.WithCredentialsBundle(bundle)),
		))
		if err != nil {
			t.Fatalf("newGRPCStorageClient() failed: %v", err)
		}
		defer c.Close()

		callCtx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		_, _ = c.GetBucket(callCtx, "test-bucket", nil)

		if !callerDialed.Load() {
			t.Errorf("newGRPCStorageClient(WithContextDialer): caller dialer invoked = false, want true")
		}
		got := collectMetrics(t, mr)
		if _, ok := got["gcp.storage.client.network.tcp.connect.duration"]; ok {
			t.Errorf("newGRPCStorageClient(WithContextDialer): recorded tcp.connect.duration = true, want false")
		}
	})

	t.Run("caller_authority_preserved", func(t *testing.T) {
		clearInterconnectMetricsTestEnv(t)
		t.Setenv("GCE_METADATA_HOST", metadataAddr)

		const customAuthority = "custom.authority.example"
		manualC2P := manual.NewBuilderWithScheme(directPathScheme)
		manualC2P.InitialState(resolver.State{Addresses: []resolver.Address{{Addr: addr}}})
		var seenAuthority atomic.Pointer[string]
		manualC2P.BuildCallback = func(_ resolver.Target, _ resolver.ClientConn, opts resolver.BuildOptions) {
			a := opts.Authority
			seenAuthority.Store(&a)
		}
		setDefaultC2PResolverBuilderForTest(t, func() resolver.Builder { return manualC2P })

		bundle := &testTLSBundle{tc: credentials.NewTLS(tlsCfg.Clone())}
		mp, mr := newTestManualMeterProvider(t)

		c, err := newGRPCStorageClient(t.Context(), withClientOptions(
			option.WithTokenSource(oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "test-token"})),
			experimental.WithDirectPathXdsOverInterconnect(),
			experimental.WithOtelDebugMetrics(),
			experimental.WithMeterProvider(mp),
			option.WithGRPCDialOption(grpc.WithAuthority(customAuthority)),
			option.WithGRPCDialOption(grpc.WithCredentialsBundle(bundle)),
		))
		if err != nil {
			t.Fatalf("newGRPCStorageClient() failed: %v", err)
		}
		defer c.Close()

		callCtx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		_, _ = c.GetBucket(callCtx, "test-bucket", nil)

		if p := seenAuthority.Load(); p == nil || *p != customAuthority {
			t.Errorf("newGRPCStorageClient(WithAuthority(%q)): resolver BuildOptions.Authority = %s, want %q", customAuthority, formatStringPtr(p), customAuthority)
		}
		if err := validateNetworkMetricServerAddresses(collectMetrics(t, mr), []string{"gcp.storage.client.network.tcp.connect.duration"}, []string{direct}); err != nil {
			t.Errorf("newGRPCStorageClient(WithAuthority(%q)): %v", customAuthority, err)
		}
	})
}
