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

package bigtable

import (
	"context"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	btpb "cloud.google.com/go/bigtable/apiv2/bigtablepb"
	metrics "cloud.google.com/go/bigtable/internal/metrics"
	"cloud.google.com/go/bigtable/internal/metricstest"
	"cloud.google.com/go/bigtable/internal/session"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

func TestIsDirectAccessDisabled(t *testing.T) {
	tests := []struct {
		name          string
		configDisable bool
		envValue      string
		envSet        bool
		want          bool // direct access should be enabled
	}{
		{
			name:          "config_disabled_env_unset",
			configDisable: true,
			envSet:        false,
			want:          false,
		},
		{
			name:          "config_disabled_env_false",
			configDisable: true,
			envSet:        true,
			envValue:      "false",
			want:          false,
		},
		{
			name:          "config_disabled_env_true",
			configDisable: true,
			envSet:        true,
			envValue:      "true",
			want:          true,
		},
		{
			name:          "config_enabled_env_unset",
			configDisable: false,
			envSet:        false,
			want:          true,
		},
		{
			name:          "config_enabled_env_false_lowercase",
			configDisable: false,
			envSet:        true,
			envValue:      "false",
			want:          false,
		},
		{
			name:          "config_enabled_env_false_uppercase",
			configDisable: false,
			envSet:        true,
			envValue:      "FALSE",
			want:          false,
		},
		{
			name:          "config_enabled_env_false_mixedcase",
			configDisable: false,
			envSet:        true,
			envValue:      "False",
			want:          false,
		},
		{
			name:          "config_enabled_env_true_lowercase",
			configDisable: false,
			envSet:        true,
			envValue:      "true",
			want:          true,
		},
		{
			name:          "config_enabled_env_true_uppercase",
			configDisable: false,
			envSet:        true,
			envValue:      "TRUE",
			want:          true,
		},
		{
			name:          "config_enabled_env_true_mixedcase",
			configDisable: false,
			envSet:        true,
			envValue:      "True",
			want:          true,
		},
		{
			// 't' is not respected, defaults to not disabled (false)
			name:          "config_enabled_env_t",
			configDisable: false,
			envSet:        true,
			envValue:      "t",
			want:          true,
		},
		{
			// 'f' is not respected, defaults to not disabled (false)
			name:          "config_enabled_env_f",
			configDisable: false,
			envSet:        true,
			envValue:      "f",
			want:          false,
		},
		{
			name:          "config_enabled_env_invalid",
			configDisable: false,
			envSet:        true,
			envValue:      "invalid",
			want:          false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.envSet {
				os.Setenv("CBT_ENABLE_DIRECTPATH", tc.envValue)
				defer os.Unsetenv("CBT_ENABLE_DIRECTPATH")
			} else {
				os.Unsetenv("CBT_ENABLE_DIRECTPATH")
			}
			config := ClientConfig{
				DisableDirectAccess: tc.configDisable,
			}
			got := isDirectAccessEnabled(config)
			if got != tc.want {
				t.Errorf("isDirectAccessDisabled(%+v) = %v; want %v", config, got, tc.want)
			}
		})
	}
}

type shutdownOrderSessionClient struct {
	session.Client
	onClose func()
}

func (s *shutdownOrderSessionClient) Close() error {
	s.onClose()
	return s.Client.Close()
}

func TestClient_SharesMetricsFactoryWithSessionAndClosesInOrder(t *testing.T) {
	monitoringServer, err := metricstest.NewServer()
	if err != nil {
		t.Fatalf("metricstest.NewServer: %v", err)
	}
	go monitoringServer.Serve()
	t.Cleanup(monitoringServer.Shutdown)

	var exporterOptCalls atomic.Int32
	origCreateExporterOptions := metrics.CreateExporterOptions
	metrics.CreateExporterOptions = func(opts ...option.ClientOption) []option.ClientOption {
		exporterOptCalls.Add(1)
		return []option.ClientOption{
			option.WithEndpoint(monitoringServer.Endpoint),
			option.WithoutAuthentication(),
			option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())),
		}
	}
	t.Cleanup(func() { metrics.CreateExporterOptions = origCreateExporterOptions })

	lis := bufconn.Listen(1024 * 1024)
	t.Cleanup(func() { _ = lis.Close() })
	grpcSrv := grpc.NewServer()
	t.Cleanup(grpcSrv.Stop)
	btpb.RegisterBigtableServer(grpcSrv, newFakeBigtableServer(t))
	go func() { _ = grpcSrv.Serve(lis) }()

	dialer := func(ctx context.Context, _ string) (net.Conn, error) {
		return lis.DialContext(ctx)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	c, err := NewClientWithConfig(ctx, "test-project", "test-instance", ClientConfig{
		AppProfile:      "test-profile",
		MetricsProvider: DefaultMetricsProvider{},
	},
		option.WithEndpoint("passthrough:///bufnet"),
		option.WithUniverseDomain("googleapis.com"),
		option.WithGRPCDialOption(grpc.WithContextDialer(dialer)),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())),
		option.WithoutAuthentication(),
	)
	if err != nil {
		t.Fatalf("NewClientWithConfig: %v", err)
	}

	if got := exporterOptCalls.Load(); got != 1 {
		t.Errorf("metrics.CreateExporterOptions called %d times, want 1 (classic and session must share one metrics.Factory)", got)
	}
	if !c.metricsTracerFactory.Enabled {
		t.Fatal("metricsTracerFactory.Enabled = false, want true")
	}
	if c.sessionImpl == nil {
		t.Fatal("c.sessionImpl = nil, want non-nil session client")
	}
	if got, want := c.sessionImpl.MeterProvider(), c.metricsTracerFactory.OtelMeterProvider; got != want {
		t.Errorf("sessionImpl.MeterProvider() = %v, want shared %v", got, want)
	}

	// Verify Close() tears down sessionImpl BEFORE shutting down metricsTracerFactory,
	// and calls factory.Shutdown exactly once.
	var events []string
	var shutdownCalls atomic.Int32
	origShutdown := c.metricsTracerFactory.Shutdown
	c.metricsTracerFactory.Shutdown = func() {
		shutdownCalls.Add(1)
		events = append(events, "factory.Shutdown")
		origShutdown()
	}
	c.sessionImpl = &shutdownOrderSessionClient{
		Client:  c.sessionImpl,
		onClose: func() { events = append(events, "session.Close") },
	}

	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := shutdownCalls.Load(); got != 1 {
		t.Errorf("metricsTracerFactory.Shutdown called %d times, want 1", got)
	}
	if len(events) != 2 || events[0] != "session.Close" || events[1] != "factory.Shutdown" {
		t.Errorf("Close teardown order = %v, want [session.Close factory.Shutdown]", events)
	}
}

func TestClient_ClassicRetryCookiesWithNoopMetricsProvider(t *testing.T) {
	var attempts atomic.Int32
	var gotRetryCookie string

	streamInterceptor := func(srv interface{}, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		if strings.HasSuffix(info.FullMethod, "ReadRows") {
			if attempts.Add(1) == 1 {
				ss.SetTrailer(metadata.Pairs("x-goog-cbt-cookie-routing", "cookie-val-1"))
				return status.Error(codes.Unavailable, "transient error")
			}
			if md, ok := metadata.FromIncomingContext(ss.Context()); ok {
				if vals := md.Get("x-goog-cbt-cookie-routing"); len(vals) > 0 {
					gotRetryCookie = vals[0]
				}
			}
		}
		return handler(srv, ss)
	}

	tbl, cleanup, err := setupFakeServer(
		"test-project",
		"test-instance",
		ClientConfig{MetricsProvider: NoopMetricsProvider{}},
		grpc.StreamInterceptor(streamInterceptor),
	)
	if err != nil {
		t.Fatalf("setupFakeServer: %v", err)
	}
	defer cleanup()

	if err := tbl.ReadRows(context.Background(), NewRange("a", "z"), func(Row) bool { return true }); err != nil {
		t.Fatalf("ReadRows: %v", err)
	}
	if got := attempts.Load(); got != 2 {
		t.Errorf("ReadRows attempts = %d, want 2", got)
	}
	if gotRetryCookie != "cookie-val-1" {
		t.Errorf("attempt 2 incoming cookie = %q, want %q", gotRetryCookie, "cookie-val-1")
	}
}
