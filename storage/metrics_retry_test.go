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
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"cloud.google.com/go/storage/internal/apiv2/storagepb"
	gax "github.com/googleapis/gax-go/v2"
	"github.com/googleapis/gax-go/v2/callctx"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"google.golang.org/api/option"
	"google.golang.org/api/option/internaloption"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

func sumRetryPoints(t *testing.T, mr *sdkmetric.ManualReader, filter map[string]string) int64 {
	t.Helper()
	m, ok := collectMetrics(t, mr)["gcp.storage.client.retries"]
	if !ok {
		return 0
	}
	sum, ok := m.Data.(metricdata.Sum[int64])
	if !ok {
		t.Fatalf("gcp.storage.client.retries data = %T, want metricdata.Sum[int64]", m.Data)
	}
	var total int64
	for _, dp := range sum.DataPoints {
		assertExactAttrKeys(t, m.Name, dp.Attributes,
			"error.type", "gcp.storage.operation", "network.path", "rpc.system.name", "server.address")
		match := true
		for k, want := range filter {
			if getAttr(dp, k) != want {
				match = false
				break
			}
		}
		if match {
			total += dp.Value
		}
	}
	return total
}

func TestParseRetryInfo(t *testing.T) {
	for _, tc := range []struct {
		vals []string
		want retryInfo
	}{
		{nil, retryInfo{}},
		{[]string{"gl-go/1.26 gccl/1.2"}, retryInfo{}},
		{[]string{"gl-go/1.26 gccl/1.2 gccl-invocation-id/abc gccl-attempt-count/3"}, retryInfo{"abc", 3}},
		{[]string{"gccl-invocation-id/abc gccl-attempt-count/1", "gccl-attempt-count/2"}, retryInfo{"abc", 2}},
		{[]string{"gccl-invocation-id/abc gccl-attempt-count/2", "gccl-attempt-count/1"}, retryInfo{"abc", 2}},
		{[]string{"gccl-attempt-count/x"}, retryInfo{}},
	} {
		if got := parseRetryInfo(tc.vals); got != tc.want {
			t.Errorf("parseRetryInfo(%q) = %+v, want %+v", tc.vals, got, tc.want)
		}
	}
	if (retryInfo{"a", 1}).isRetry() || !(retryInfo{"a", 2}).isRetry() {
		t.Error("isRetry: attempt 1 is not a retry, attempt 2 is")
	}
	mdCtx := metadata.NewOutgoingContext(context.Background(), metadata.Pairs(xGoogHeaderKey, "gccl-invocation-id/md-id gccl-attempt-count/4"))
	if got := grpcRetryInfo(mdCtx); got != (retryInfo{"md-id", 4}) {
		t.Errorf("grpcRetryInfo(metadata) = %+v, want {md-id 4}", got)
	}
	bothCtx := callctx.SetHeaders(mdCtx, xGoogHeaderKey, "gccl-invocation-id/ctx-id gccl-attempt-count/2")
	if got := grpcRetryInfo(bothCtx); got != (retryInfo{"ctx-id", 2}) {
		t.Errorf("grpcRetryInfo(callctx+metadata) = %+v, want {ctx-id 2}", got)
	}
}

func TestHTTPRetryMidBodyUnexpectedEOFAttribution(t *testing.T) {
	// The DeadlineExceeded cancel cause simulates gensupport's ChunkTransferTimeout abort (googleapis/google-api-go-client#3882).
	for _, tc := range []struct {
		name           string
		cancelCause    error
		attempt1Err    error
		midBody        bool
		wantErrType    string
		wantFailStatus string
	}{
		{
			name:           "mid_body_unexpected_eof",
			attempt1Err:    io.ErrUnexpectedEOF,
			midBody:        true,
			wantErrType:    "CONNECTION_ERROR",
			wantFailStatus: "200",
		},
		{
			name:           "pre_header_chunk_timeout_cancel_cause",
			cancelCause:    context.DeadlineExceeded,
			attempt1Err:    context.Canceled,
			wantErrType:    "TIMEOUT",
			wantFailStatus: "0",
		},
		{
			name:           "mid_body_chunk_timeout_cancel_cause",
			cancelCause:    context.DeadlineExceeded,
			attempt1Err:    context.Canceled,
			midBody:        true,
			wantErrType:    "TIMEOUT",
			wantFailStatus: "200",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cm, mr := newTestMetrics(t, false)
			ctx, state := cm.startOperation(t.Context(), "GetObject", true)

			var attempt int
			rt := &metricsRoundTripper{
				base: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					attempt++
					if attempt == 1 {
						if !tc.midBody {
							return nil, tc.attempt1Err
						}
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     make(http.Header),
							Body:       io.NopCloser(iotest.ErrReader(tc.attempt1Err)),
						}, nil
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     make(http.Header),
						Body:       io.NopCloser(http.NoBody),
					}, nil
				}),
				metrics: cm,
			}

			for n := 1; n <= 2; n++ {
				reqCtx := ctx
				if n == 1 && tc.cancelCause != nil {
					var cancel context.CancelCauseFunc
					reqCtx, cancel = context.WithCancelCause(ctx)
					cancel(tc.cancelCause)
				}
				req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, "https://storage.googleapis.com/storage/v1/b/bkt/o/obj", nil)
				if err != nil {
					t.Fatalf("NewRequest: %v", err)
				}
				req.Header.Set(xGoogHTTPHeaderKey, fmt.Sprintf("gccl-invocation-id/body-eof gccl-attempt-count/%d", n))
				resp, err := rt.RoundTrip(req)
				if n == 1 && !tc.midBody {
					if !errors.Is(err, tc.attempt1Err) {
						t.Fatalf("attempt 1 RoundTrip() err = %v, want %v", err, tc.attempt1Err)
					}
					continue
				}
				if err != nil {
					t.Fatalf("RoundTrip(%d): %v", n, err)
				}
				_, readErr := io.ReadAll(resp.Body)
				if n == 1 && !errors.Is(readErr, tc.attempt1Err) {
					t.Fatalf("attempt 1 ReadAll() err = %v, want %v", readErr, tc.attempt1Err)
				}
				if n == 2 && readErr != nil {
					t.Fatalf("attempt 2 ReadAll() err = %v, want nil", readErr)
				}
				_ = resp.Body.Close()
			}
			state.recordOp(ctx, nil)

			if got := sumRetryPoints(t, mr, map[string]string{
				"error.type":            tc.wantErrType,
				"gcp.storage.operation": "GetObject",
				"network.path":          networkPathCloud,
				"rpc.system.name":       "http",
				"server.address":        "storage.googleapis.com",
			}); got != 1 {
				t.Errorf("retries{%s} = %d, want 1", tc.wantErrType, got)
			}

			got := collectMetrics(t, mr)
			hist, ok := got["http.client.request.duration"].Data.(metricdata.Histogram[float64])
			if !ok || len(hist.DataPoints) != 2 {
				t.Fatalf("http.client.request.duration = %+v, want 2 datapoints", got["http.client.request.duration"].Data)
			}
			var gotFail, gotOK uint64
			for _, dp := range hist.DataPoints {
				status := getHistAttr(dp, "http.response.status_code")
				switch et := getHistAttr(dp, "error.type"); {
				case et == tc.wantErrType && status == tc.wantFailStatus:
					gotFail += dp.Count
				case et == "OK" && status == "200":
					gotOK += dp.Count
				}
			}
			if gotFail != 1 || gotOK != 1 {
				t.Errorf("http.client.request.duration counts: %s(status=%s)=%d, OK(status=200)=%d; want 1, 1",
					tc.wantErrType, tc.wantFailStatus, gotFail, gotOK)
			}
		})
	}
}

func TestRetryTrackerObserve(t *testing.T) {
	var tr retryTracker
	// Healthy attempt 1 takes lock-free fast path and retains no entry.
	if r := tr.observe(retryInfo{"ok-inv", 1}, "OK"); r != "" {
		t.Fatalf("attempt 1 OK reason = %q, want empty", r)
	}
	if tr.hasEntries.Load() || len(tr.entries) != 0 {
		t.Fatalf("after healthy attempt 1: hasEntries=%v len=%d, want false/0", tr.hasEntries.Load(), len(tr.entries))
	}

	steps := []struct {
		info      retryInfo
		errorType string
		want      string
	}{
		{retryInfo{"req1", 1}, "UNAVAILABLE", ""},            // first attempt fails
		{retryInfo{"req2", 1}, "RESOURCE_EXHAUSTED", ""},     // another request in flight fails
		{retryInfo{"req1", 2}, "UNAVAILABLE", "UNAVAILABLE"}, // retry of req1, fails again
		{retryInfo{"req2", 2}, "OK", "RESOURCE_EXHAUSTED"},   // retry of req2 succeeds
		{retryInfo{"req1", 3}, "OK", "UNAVAILABLE"},          // second retry of req1 succeeds
		{retryInfo{"req1", 1}, "OK", ""},                     // next chunk: count restarts, not a retry
		{retryInfo{"req1", 1}, "CONNECTION_ERROR", ""},       // restarted chunk fails on attempt 1
		{retryInfo{"req1", 2}, "OK", "CONNECTION_ERROR"},     // restarted chunk retries and gets its failure reason
		{retryInfo{"req3", 2}, "OK", "UNKNOWN"},              // retry whose failure was not observed
		{retryInfo{"", 2}, "OK", "UNKNOWN"},                  // retry without an invocation id
		{retryInfo{"", 1}, "DEADLINE_EXCEEDED", ""},          // failure without an id is not remembered
		// Multi-RPC attempt (writeLoop QueryWriteStatus + BidiWriteObject) sharing
		// one invocationID and attempt number:
		{retryInfo{"wl1", 1}, "TIMEOUT", ""},       // attempt 1 fails with stall timeout
		{retryInfo{"wl1", 2}, "OK", "TIMEOUT"},     // QueryWriteStatus succeeds on attempt 2
		{retryInfo{"wl1", 2}, "UNAVAILABLE", ""},   // BidiWriteObject on same attempt 2 does not duplicate retry
		{retryInfo{"wl1", 3}, "OK", "UNAVAILABLE"}, // attempt 3 receives BidiWriteObject failure reason
		// gRPCWriter withProgressReset: same attempt (2 -> 2) and lower attempt (3 -> 2):
		{retryInfo{"pr1", 1}, "UNAVAILABLE", ""},
		{retryInfo{"pr1", 2}, "DEADLINE_EXCEEDED", "UNAVAILABLE"},
		{retryInfo{"pr1", 2}, "OK", "DEADLINE_EXCEEDED"},
		{retryInfo{"pr2", 1}, "UNAVAILABLE", ""},
		{retryInfo{"pr2", 2}, "INTERNAL", "UNAVAILABLE"},
		{retryInfo{"pr2", 3}, "DEADLINE_EXCEEDED", "INTERNAL"},
		{retryInfo{"pr2", 2}, "OK", "DEADLINE_EXCEEDED"},
	}
	for i, st := range steps {
		if got := tr.observe(st.info, st.errorType); got != st.want {
			t.Errorf("step %d observe(%+v, %s) = %q, want %q", i, st.info, st.errorType, got, st.want)
		}
	}
	var nilTracker *retryTracker
	if got := nilTracker.observe(retryInfo{"x", 2}, "OK"); got != "UNKNOWN" {
		t.Errorf("nil tracker retry reason = %q, want UNKNOWN", got)
	}
	if got := nilTracker.observe(retryInfo{"x", 1}, "OK"); got != "" {
		t.Errorf("nil tracker first attempt reason = %q, want empty", got)
	}

	// Verify bounded map growth evicts completed entries before in-flight failures.
	var bounded retryTracker
	bounded.observe(retryInfo{"active-fail", 1}, "UNAVAILABLE")
	for i := 0; i < maxRetryTrackerEntries+20; i++ {
		inv := fmt.Sprintf("done-%d", i)
		bounded.observe(retryInfo{inv, 1}, "UNAVAILABLE")
		bounded.observe(retryInfo{inv, 2}, "OK")
	}
	if len(bounded.entries) > maxRetryTrackerEntries {
		t.Errorf("len(bounded.entries) = %d, want <= %d", len(bounded.entries), maxRetryTrackerEntries)
	}
	if got := bounded.observe(retryInfo{"active-fail", 2}, "OK"); got != "UNAVAILABLE" {
		t.Errorf("active-fail retry reason after eviction = %q, want UNAVAILABLE", got)
	}
}

type failOnceGetObjectServer struct {
	storagepb.UnimplementedStorageServer
	calls atomic.Int32
}

func (s *failOnceGetObjectServer) GetObject(_ context.Context, req *storagepb.GetObjectRequest) (*storagepb.Object, error) {
	if s.calls.Add(1) == 1 {
		return nil, status.Error(codes.Unavailable, "transient")
	}
	return &storagepb.Object{Bucket: req.GetBucket(), Name: req.GetObject()}, nil
}

func TestRetriesEndToEnd_HTTPAndGRPC(t *testing.T) {
	t.Setenv("STORAGE_EMULATOR_HOST", "")
	t.Setenv("STORAGE_EMULATOR_HOST_GRPC", "")
	t.Setenv(directPathDisableEnvVar, "true")

	cases := []struct {
		system    string
		newClient func(t *testing.T, provider *sdkmetric.MeterProvider) (*Client, error)
	}{
		{
			system: "http",
			newClient: func(t *testing.T, provider *sdkmetric.MeterProvider) (*Client, error) {
				var calls atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if calls.Add(1) == 1 {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"bucket":"bkt","name":"obj"}`))
				}))
				t.Cleanup(srv.Close)
				return NewClient(context.Background(),
					option.WithEndpoint(srv.URL),
					option.WithoutAuthentication(),
					withOtelMetrics(),
					withMeterProvider(provider),
				)
			},
		},
		{
			system: "grpc",
			newClient: func(t *testing.T, provider *sdkmetric.MeterProvider) (*Client, error) {
				lis, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					return nil, err
				}
				gsrv := grpc.NewServer()
				storagepb.RegisterStorageServer(gsrv, &failOnceGetObjectServer{})
				go func() { _ = gsrv.Serve(lis) }()
				t.Cleanup(gsrv.Stop)
				return NewGRPCClient(context.Background(),
					option.WithEndpoint("passthrough:///"+lis.Addr().String()),
					option.WithoutAuthentication(),
					option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())),
					internaloption.EnableDirectPath(false),
					withOtelMetrics(),
					withMeterProvider(provider),
				)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.system, func(t *testing.T) {
			mr := sdkmetric.NewManualReader()
			provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(mr))
			t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })

			client, err := tc.newClient(t, provider)
			if err != nil {
				t.Fatalf("newClient(%s): %v", tc.system, err)
			}
			t.Cleanup(func() { _ = client.Close() })
			client.SetRetry(WithBackoff(gax.Backoff{Initial: time.Millisecond, Max: 5 * time.Millisecond}))

			if _, err := client.Bucket("bkt").Object("obj").Attrs(context.Background()); err != nil {
				t.Fatalf("Attrs: %v", err)
			}
			if got := sumRetryPoints(t, mr, map[string]string{
				"error.type":            "UNAVAILABLE",
				"gcp.storage.operation": "GetObject",
				"network.path":          networkPathCloud,
				"rpc.system.name":       tc.system,
			}); got != 1 {
				t.Errorf("%s E2E retries{UNAVAILABLE} = %d, want 1", tc.system, got)
			}
		})
	}
}

func TestRetriesConcurrentRequests(t *testing.T) {
	cm, mr := newTestMetrics(t, false)
	ctx, state := cm.startOperation(context.Background(), "WriteObject", false)
	const method = "/google.storage.v2.Storage/WriteObject"
	dpPeer := &peer.Peer{Addr: &net.TCPAddr{IP: net.ParseIP("34.126.10.53"), Port: 1371}}
	reasons := []codes.Code{codes.Unavailable, codes.ResourceExhausted, codes.Internal, codes.Aborted}
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			inv := fmt.Sprintf("part-%d", i)
			code := reasons[i%len(reasons)]
			a1 := callctx.SetHeaders(ctx, xGoogHeaderKey, "gccl-invocation-id/"+inv+" gccl-attempt-count/1")
			cm.recordRPC(a1, method, "WriteObject", "storage.googleapis.com", networkPathOfPeer(dpPeer), 0.01, status.Error(code, "fail"))
			a2 := callctx.SetHeaders(ctx, xGoogHeaderKey, "gccl-invocation-id/"+inv+" gccl-attempt-count/2")
			cm.recordRPC(a2, method, "WriteObject", "storage.googleapis.com", networkPathOfPeer(dpPeer), 0.01, nil)
		}(i)
	}
	wg.Wait()
	state.recordOp(ctx, nil)
	if got := sumRetryPoints(t, mr, map[string]string{networkPathAttr: networkPathDirect}); got != 32 {
		t.Errorf("retries{network.path=directpath} = %d, want 32", got)
	}
	for _, code := range reasons {
		if got := sumRetryPoints(t, mr, map[string]string{"error.type": grpcCodeToString(code)}); got != 8 {
			t.Errorf("retries{%s} = %d, want 8", grpcCodeToString(code), got)
		}
	}
}

func TestConnectSlowStreamRotationEmitsRetry(t *testing.T) {
	cases := []struct {
		name            string
		streamErr       map[int]error
		wantQueryStatus int
		wantStreams     int
		wantSlowStream  int64
		wantUnavailable int64
	}{
		{
			name:           "clean rotation",
			wantStreams:    2,
			wantSlowStream: 1,
		},
		{
			name:            "rotated stream fails with unavailable and writeLoop retries",
			streamErr:       map[int]error{2: status.Error(codes.Unavailable, "transient")},
			wantQueryStatus: 1,
			wantStreams:     3,
			wantSlowStream:  1,
			wantUnavailable: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cm, mr := newTestMetrics(t, false)
			ctx, state := cm.startOperation(context.Background(), "WriteObject", false)

			srv := &adaptiveRotationStorageServer{
				flushDelay:     map[int]time.Duration{1: slowAck},
				delayFromFlush: 2,
				streamErr:      tc.streamErr,
			}
			unaryInt, streamInt := metricsInterceptors(cm)
			mustRunRotationUploadWithContext(t, ctx, srv, rotationUploadOpts{
				chunkTransferTimeout: time.Second,
				thresholdFloor:       25 * time.Millisecond,
				chunks:               4,
				waitPerChunk:         true,
				dialOpts: []grpc.DialOption{
					grpc.WithChainUnaryInterceptor(unaryInt),
					grpc.WithChainStreamInterceptor(streamInt),
				},
			})
			state.recordOp(ctx, nil)

			assertRotationCalls(t, srv, tc.wantQueryStatus, tc.wantStreams)
			if got := sumRetryPoints(t, mr, nil); got != tc.wantSlowStream+tc.wantUnavailable {
				t.Errorf("total retries = %d, want %d", got, tc.wantSlowStream+tc.wantUnavailable)
			}
			wantAddr := stripPort(metricsStateFromContext(ctx).getTarget())
			if wantAddr == "" {
				t.Fatal("expected non-empty server.address from gRPC target")
			}
			if got := sumRetryPoints(t, mr, map[string]string{
				"error.type":            "SLOW_STREAM",
				"gcp.storage.operation": "WriteObject",
				"network.path":          networkPathCloud,
				"rpc.system.name":       "grpc",
				"server.address":        wantAddr,
			}); got != tc.wantSlowStream {
				t.Errorf("retries{SLOW_STREAM} = %d, want %d", got, tc.wantSlowStream)
			}
			if got := sumRetryPoints(t, mr, map[string]string{
				"error.type":            "UNAVAILABLE",
				"gcp.storage.operation": "WriteObject",
				"network.path":          networkPathCloud,
				"rpc.system.name":       "grpc",
			}); got != tc.wantUnavailable {
				t.Errorf("retries{UNAVAILABLE} = %d, want %d", got, tc.wantUnavailable)
			}
		})
	}
}
