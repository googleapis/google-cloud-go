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
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/storage/experimental"
	"github.com/google/go-cmp/cmp"
	"google.golang.org/api/option"
	"google.golang.org/api/option/internaloption"
	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials/insecure"
)

func TestDirectPathDiagnostic(t *testing.T) {
	// Start a mock metadata server
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/computeMetadata/v1/instance/service-accounts/"+defaultKey+"/email" {
			w.Write([]byte("default-compute@developer.gserviceaccount.com"))
		} else if r.URL.Path == "/computeMetadata/v1/"+serviceAccountTokenKey {
			w.Write([]byte(`{"access_token": "mock-token", "expires_in": 3600, "token_type": "Bearer"}`))
		} else {
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ts.Close()

	os.Setenv("GCE_METADATA_HOST", ts.URL[7:])
	defer os.Unsetenv("GCE_METADATA_HOST")

	tests := []struct {
		name       string
		opts       []option.ClientOption
		disableEnv bool
		want       string
	}{
		{
			name:       "disabled via env var",
			opts:       []option.ClientOption{internaloption.EnableDirectPath(true)},
			disableEnv: true,
			want:       reasonEnvVarDisabled,
		},
		{
			name: "option disabled",
			opts: []option.ClientOption{internaloption.EnableDirectPath(false)},
			want: reasonOptionDisabled,
		},
		{
			name: "unsupported endpoint",
			opts: []option.ClientOption{
				internaloption.EnableDirectPath(true),
				option.WithEndpoint("https://storage.googleapis.com"),
			},
			want: reasonUnsupportedEndpoint,
		},
		{
			name: "xds not enabled",
			opts: []option.ClientOption{
				internaloption.EnableDirectPath(true),
				option.WithEndpoint("dns:///storage.googleapis.com"),
			},
			want: reasonXDSNotEnabled,
		},
		{
			name: "custom grpc conn",
			opts: []option.ClientOption{
				internaloption.EnableDirectPath(true),
				option.WithEndpoint("dns:///storage.googleapis.com"),
				internaloption.EnableDirectPathXds(),
				option.WithGRPCConn(&grpc.ClientConn{}),
			},
			want: reasonCustomGRPCConn,
		},
		{
			name: "custom http client",
			opts: []option.ClientOption{
				internaloption.EnableDirectPath(true),
				option.WithEndpoint("dns:///storage.googleapis.com"),
				internaloption.EnableDirectPathXds(),
				option.WithHTTPClient(&http.Client{}),
			},
			want: reasonCustomHTTPClient,
		},
		{
			name: "no auth",
			opts: []option.ClientOption{
				internaloption.EnableDirectPath(true),
				option.WithEndpoint("dns:///storage.googleapis.com"),
				internaloption.EnableDirectPathXds(),
				option.WithoutAuthentication(),
			},
			want: reasonNoAuth,
		},
		{
			name: "with api key",
			opts: []option.ClientOption{
				internaloption.EnableDirectPath(true),
				option.WithEndpoint("dns:///storage.googleapis.com"),
				internaloption.EnableDirectPathXds(),
				option.WithAPIKey("fake-api-key"),
			},
			want: reasonAPIKey,
		},
		{
			name: "undetermined",
			opts: []option.ClientOption{
				internaloption.EnableDirectPath(true),
				option.WithEndpoint("dns:///storage.googleapis.com"),
				internaloption.EnableDirectPathXds(),
			},
			want: reasonUndetermined,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			os.Setenv(directPathDisableEnvVar, "false") // ensure env var is not set unless specified in test case.
			if tc.disableEnv {
				os.Setenv(directPathDisableEnvVar, "true")
			}

			got := directPathDiagnostic(context.Background(), tc.opts...)
			if got != tc.want {
				t.Errorf("directPathDiagnostic() = %v; want %v", got, tc.want)
			}
		})
	}
}

func stringPtr(s string) *string {
	return &s
}

func TestDirectPathDiagnostic_Interconnect(t *testing.T) {
	origOnGCE := onGCE
	onGCE = func() bool { return false }
	t.Cleanup(func() { onGCE = origOnGCE })

	t.Setenv(directPathDisableEnvVar, "false")

	for _, tc := range []struct {
		name   string
		envVal *string
		opts   []option.ClientOption
		want   string
	}{
		{
			name: "interconnect enabled off-GCE with standard endpoint bypasses GCE check",
			opts: []option.ClientOption{
				internaloption.EnableDirectPath(true),
				internaloption.EnableDirectPathXds(),
				experimental.WithDirectPathXdsOverInterconnect(),
				option.WithEndpoint("storage.googleapis.com:443"),
			},
			want: reasonUndetermined,
		},
		{
			name: "interconnect enabled off-GCE with google-c2p endpoint bypasses GCE check",
			opts: []option.ClientOption{
				internaloption.EnableDirectPath(true),
				internaloption.EnableDirectPathXds(),
				experimental.WithDirectPathXdsOverInterconnect(),
				option.WithEndpoint("google-c2p:///storage-direct.googleapis.com?force-xds"),
			},
			want: reasonUndetermined,
		},
		{
			name:   "env var alone enables bypass off-GCE",
			envVal: stringPtr("true"),
			opts: []option.ClientOption{
				internaloption.EnableDirectPath(true),
				internaloption.EnableDirectPathXds(),
				option.WithEndpoint("storage.googleapis.com:443"),
			},
			want: reasonUndetermined,
		},
		{
			name: "endpoint with -direct. enables bypass off-GCE",
			opts: []option.ClientOption{
				internaloption.EnableDirectPath(true),
				internaloption.EnableDirectPathXds(),
				option.WithEndpoint("storage-direct.googleapis.com:443"),
			},
			want: reasonUndetermined,
		},
		{
			name: "endpoint with force-xds enables bypass off-GCE",
			opts: []option.ClientOption{
				internaloption.EnableDirectPath(true),
				internaloption.EnableDirectPathXds(),
				option.WithEndpoint("google-c2p:///storage.googleapis.com?force-xds"),
			},
			want: reasonUndetermined,
		},
		{
			name: "interconnect disabled off-GCE returns not_on_gce",
			opts: []option.ClientOption{
				internaloption.EnableDirectPath(true),
				internaloption.EnableDirectPathXds(),
				option.WithEndpoint("storage.googleapis.com:443"),
			},
			want: reasonNotOnGCE,
		},
		{
			name: "interconnect enabled with unsupported scheme endpoint returns unsupported_endpoint",
			opts: []option.ClientOption{
				internaloption.EnableDirectPath(true),
				internaloption.EnableDirectPathXds(),
				experimental.WithDirectPathXdsOverInterconnect(),
				option.WithEndpoint("https://storage.googleapis.com"),
			},
			want: reasonUnsupportedEndpoint,
		},
		{
			name: "interconnect enabled without authentication returns no_auth",
			opts: []option.ClientOption{
				internaloption.EnableDirectPath(true),
				internaloption.EnableDirectPathXds(),
				experimental.WithDirectPathXdsOverInterconnect(),
				option.WithEndpoint("storage.googleapis.com:443"),
				option.WithoutAuthentication(),
			},
			want: reasonNoAuth,
		},
		{
			name: "interconnect enabled with api key returns api_key",
			opts: []option.ClientOption{
				internaloption.EnableDirectPath(true),
				internaloption.EnableDirectPathXds(),
				experimental.WithDirectPathXdsOverInterconnect(),
				option.WithEndpoint("storage.googleapis.com:443"),
				option.WithAPIKey("fake-api-key"),
			},
			want: reasonAPIKey,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.envVal != nil {
				t.Setenv(enableDirectPathXdsOverInterconnectEnvVar, *tc.envVal)
			} else {
				origVal, had := os.LookupEnv(enableDirectPathXdsOverInterconnectEnvVar)
				os.Unsetenv(enableDirectPathXdsOverInterconnectEnvVar)
				t.Cleanup(func() {
					if had {
						os.Setenv(enableDirectPathXdsOverInterconnectEnvVar, origVal)
					} else {
						os.Unsetenv(enableDirectPathXdsOverInterconnectEnvVar)
					}
				})
			}
			if got := directPathDiagnostic(context.Background(), tc.opts...); got != tc.want {
				t.Errorf("directPathDiagnostic() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestInterconnectRequested(t *testing.T) {
	for _, tc := range []struct {
		name     string
		envVal   *string
		resOpt   bool
		endpoint string
		want     bool
	}{
		{name: "option true, env unset", envVal: nil, resOpt: true, endpoint: "storage.googleapis.com:443", want: true},
		{name: "option false, env unset", envVal: nil, resOpt: false, endpoint: "storage.googleapis.com:443", want: false},
		{name: "env true overrides option false", envVal: stringPtr("true"), resOpt: false, endpoint: "storage.googleapis.com:443", want: true},
		{name: "env 1 overrides option false", envVal: stringPtr("1"), resOpt: false, endpoint: "storage.googleapis.com:443", want: true},
		{name: "env false overrides option true", envVal: stringPtr("false"), resOpt: true, endpoint: "storage.googleapis.com:443", want: false},
		{name: "env 0 overrides option true", envVal: stringPtr("0"), resOpt: true, endpoint: "storage.googleapis.com:443", want: false},
		{name: "invalid env falls back to option true", envVal: stringPtr("invalid"), resOpt: true, endpoint: "storage.googleapis.com:443", want: true},
		{name: "empty env falls back to option true", envVal: stringPtr(""), resOpt: true, endpoint: "storage.googleapis.com:443", want: true},
		{name: "endpoint with directPathInterconnectInfix enables interconnect", envVal: nil, resOpt: false, endpoint: "storage-direct.googleapis.com:443", want: true},
		{name: "endpoint with force-xds enables interconnect", envVal: nil, resOpt: false, endpoint: "google-c2p:///storage.googleapis.com?force-xds", want: true},
		{name: "env false overrides endpoint infix", envVal: stringPtr("false"), resOpt: false, endpoint: "storage-direct.googleapis.com:443", want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.envVal != nil {
				t.Setenv(enableDirectPathXdsOverInterconnectEnvVar, *tc.envVal)
			} else {
				origVal, had := os.LookupEnv(enableDirectPathXdsOverInterconnectEnvVar)
				os.Unsetenv(enableDirectPathXdsOverInterconnectEnvVar)
				t.Cleanup(func() {
					if had {
						os.Setenv(enableDirectPathXdsOverInterconnectEnvVar, origVal)
					} else {
						os.Unsetenv(enableDirectPathXdsOverInterconnectEnvVar)
					}
				})
			}

			var opts []option.ClientOption
			if tc.resOpt {
				opts = append(opts, internaloption.EnableDirectPathXdsOverInterconnect())
			}
			res, err := internaloption.NewUnsafeResolver(opts...)
			if err != nil {
				t.Fatalf("internaloption.NewUnsafeResolver() failed: %v", err)
			}

			if got := interconnectRequested(res, tc.endpoint); got != tc.want {
				t.Errorf("interconnectRequested() = %v, want %v", got, tc.want)
			}
		})
	}
}

// unsetEnvForTest ensures key is absent from the process environment for the
// duration of t and restores the prior state on cleanup.
func unsetEnvForTest(t *testing.T, key string) {
	t.Helper()
	t.Setenv(key, "")
	if err := os.Unsetenv(key); err != nil {
		t.Fatalf("os.Unsetenv(%q) failed: %v", key, err)
	}
}

// setOnGCEForTest overrides the package-level GCE probe for the duration of t.
func setOnGCEForTest(t *testing.T, v bool) {
	t.Helper()
	origOnGCE := onGCE
	onGCE = func() bool { return v }
	t.Cleanup(func() { onGCE = origOnGCE })
}

func TestDirectPathDiagnostic_DisableEnvVar(t *testing.T) {
	setOnGCEForTest(t, false)

	// Verify GOOGLE_CLOUD_DISABLE_DIRECT_PATH uses strconv.ParseBool semantics
	// matching auth/grpctransport rather than only matching "true".
	tests := []struct {
		name   string
		envVal string
		want   string
	}{
		{name: "numeric_one", envVal: "1", want: reasonEnvVarDisabled},
		{name: "short_lower_t", envVal: "t", want: reasonEnvVarDisabled},
		{name: "short_upper_t", envVal: "T", want: reasonEnvVarDisabled},
		{name: "lower_true", envVal: "true", want: reasonEnvVarDisabled},
		{name: "upper_true", envVal: "TRUE", want: reasonEnvVarDisabled},
		{name: "title_true", envVal: "True", want: reasonEnvVarDisabled},
		{name: "numeric_zero", envVal: "0", want: reasonNotOnGCE},
		{name: "lower_false", envVal: "false", want: reasonNotOnGCE},
		{name: "mixed_case_true", envVal: "tRuE", want: reasonNotOnGCE},
		{name: "invalid_value", envVal: "invalid", want: reasonNotOnGCE},
		{name: "empty_value", envVal: "", want: reasonNotOnGCE},
	}

	opts := []option.ClientOption{
		internaloption.EnableDirectPath(true),
		internaloption.EnableDirectPathXds(),
		option.WithEndpoint("storage.googleapis.com:443"),
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			unsetEnvForTest(t, enableDirectPathXdsOverInterconnectEnvVar)
			unsetEnvForTest(t, universeDomainEnvVar)
			t.Setenv(directPathDisableEnvVar, tc.envVal)

			if got := directPathDiagnostic(t.Context(), opts...); got != tc.want {
				t.Errorf("directPathDiagnostic(disableEnv=%q) = %q, want %q", tc.envVal, got, tc.want)
			}
		})
	}
}

func TestDirectPathDiagnostic_UniverseDomain(t *testing.T) {
	setOnGCEForTest(t, false)

	// Non-default universe domains disable DirectPath in auth/grpctransport and
	// must report unsupported_endpoint rather than not_on_gce or undetermined.
	tests := []struct {
		name            string
		universeEnv     string
		interconnectEnv string
		opts            []option.ClientOption
		want            string
	}{
		{
			name: "option_with_interconnect",
			opts: []option.ClientOption{
				internaloption.EnableDirectPath(true),
				internaloption.EnableDirectPathXds(),
				experimental.WithDirectPathXdsOverInterconnect(),
				option.WithUniverseDomain("my-ud.net"),
				option.WithEndpoint("storage.my-ud.net:443"),
			},
			want: reasonUnsupportedEndpoint,
		},
		{
			name:            "env_with_interconnect",
			universeEnv:     "my-ud.net",
			interconnectEnv: "true",
			opts: []option.ClientOption{
				internaloption.EnableDirectPath(true),
				internaloption.EnableDirectPathXds(),
				option.WithEndpoint("storage.my-ud.net:443"),
			},
			want: reasonUnsupportedEndpoint,
		},
		{
			name: "option_vanilla",
			opts: []option.ClientOption{
				internaloption.EnableDirectPath(true),
				internaloption.EnableDirectPathXds(),
				option.WithUniverseDomain("my-ud.net"),
				option.WithEndpoint("storage.my-ud.net:443"),
			},
			want: reasonUnsupportedEndpoint,
		},
		{
			name: "explicit_default",
			opts: []option.ClientOption{
				internaloption.EnableDirectPath(true),
				internaloption.EnableDirectPathXds(),
				option.WithUniverseDomain(defaultUniverseDomain),
				option.WithEndpoint("storage.googleapis.com:443"),
			},
			want: reasonNotOnGCE,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(directPathDisableEnvVar, "false")
			if tc.universeEnv != "" {
				t.Setenv(universeDomainEnvVar, tc.universeEnv)
			} else {
				unsetEnvForTest(t, universeDomainEnvVar)
			}
			if tc.interconnectEnv != "" {
				t.Setenv(enableDirectPathXdsOverInterconnectEnvVar, tc.interconnectEnv)
			} else {
				unsetEnvForTest(t, enableDirectPathXdsOverInterconnectEnvVar)
			}

			if got := directPathDiagnostic(t.Context(), tc.opts...); got != tc.want {
				t.Errorf("directPathDiagnostic(%s) = %q, want %q", tc.name, got, tc.want)
			}
		})
	}
}

func TestDirectPathDiagnostic_DefaultEndpointNoOverride(t *testing.T) {
	setOnGCEForTest(t, false)

	// Matches newGRPCStorageClient calling directPathDiagnostic with
	// defaultGRPCOptions() and no option.WithEndpoint override: diagnostic must
	// resolve the default storage endpoint (including mTLS default) rather than
	// returning unsupported_endpoint on an empty endpoint string.
	tests := []struct {
		name       string
		mtlsEnvVal string
		opts       []option.ClientOption
		want       string
	}{
		{
			name: "default_off_gce",
			opts: []option.ClientOption{
				internaloption.EnableDirectPath(true),
				internaloption.EnableDirectPathXds(),
			},
			want: reasonNotOnGCE,
		},
		{
			name:       "default_mtls_always",
			mtlsEnvVal: "always",
			opts: []option.ClientOption{
				internaloption.EnableDirectPath(true),
				internaloption.EnableDirectPathXds(),
			},
			want: reasonNotOnGCE,
		},
		{
			name: "default_no_auth",
			opts: []option.ClientOption{
				internaloption.EnableDirectPath(true),
				internaloption.EnableDirectPathXds(),
				option.WithoutAuthentication(),
			},
			want: reasonNoAuth,
		},
		{
			name: "default_api_key",
			opts: []option.ClientOption{
				internaloption.EnableDirectPath(true),
				internaloption.EnableDirectPathXds(),
				option.WithAPIKey("fake-api-key"),
			},
			want: reasonAPIKey,
		},
		{
			name: "default_interconnect_option",
			opts: []option.ClientOption{
				internaloption.EnableDirectPath(true),
				internaloption.EnableDirectPathXds(),
				experimental.WithDirectPathXdsOverInterconnect(),
			},
			want: reasonUndetermined,
		},
		{
			name: "default_non_default_universe",
			opts: []option.ClientOption{
				internaloption.EnableDirectPath(true),
				internaloption.EnableDirectPathXds(),
				option.WithUniverseDomain("my-ud.net"),
			},
			want: reasonUnsupportedEndpoint,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(directPathDisableEnvVar, "false")
			unsetEnvForTest(t, enableDirectPathXdsOverInterconnectEnvVar)
			unsetEnvForTest(t, universeDomainEnvVar)
			unsetEnvForTest(t, "GOOGLE_API_USE_MTLS")
			unsetEnvForTest(t, "GOOGLE_API_USE_CLIENT_CERTIFICATE")
			if tc.mtlsEnvVal != "" {
				t.Setenv("GOOGLE_API_USE_MTLS_ENDPOINT", tc.mtlsEnvVal)
			} else {
				unsetEnvForTest(t, "GOOGLE_API_USE_MTLS_ENDPOINT")
			}

			if got := directPathDiagnostic(t.Context(), tc.opts...); got != tc.want {
				t.Errorf("directPathDiagnostic(%s) = %q, want %q", tc.name, got, tc.want)
			}
		})
	}
}

func TestDirectPathDiagnostic_DefaultEndpointOnGCE(t *testing.T) {
	setOnGCEForTest(t, true)

	// Verify default NewGRPCClient options (no option.WithEndpoint) reach
	// gceAuthDiagnostic when running on GCE rather than stopping early at
	// unsupported_endpoint.
	tests := []struct {
		name        string
		emailStatus int
		tokenStatus int
		want        string
	}{
		{
			name:        "default_sa_and_token_ok",
			emailStatus: http.StatusOK,
			tokenStatus: http.StatusOK,
			want:        reasonUndetermined,
		},
		{
			name:        "missing_default_sa",
			emailStatus: http.StatusNotFound,
			tokenStatus: http.StatusOK,
			want:        reasonNotDefaultServiceAccount,
		},
		{
			name:        "token_fetch_error",
			emailStatus: http.StatusOK,
			tokenStatus: http.StatusForbidden,
			want:        reasonTokenFetchError,
		},
	}

	opts := []option.ClientOption{
		internaloption.EnableDirectPath(true),
		internaloption.EnableDirectPathXds(),
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/computeMetadata/v1/instance/service-accounts/" + defaultKey + "/email":
					w.WriteHeader(tc.emailStatus)
					if tc.emailStatus == http.StatusOK {
						w.Write([]byte("default-compute@developer.gserviceaccount.com"))
					}
				case "/computeMetadata/v1/" + serviceAccountTokenKey:
					w.WriteHeader(tc.tokenStatus)
					if tc.tokenStatus == http.StatusOK {
						w.Write([]byte(`{"access_token": "mock-token", "expires_in": 3600, "token_type": "Bearer"}`))
					}
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(ts.Close)

			t.Setenv("GCE_METADATA_HOST", ts.Listener.Addr().String())
			t.Setenv(directPathDisableEnvVar, "false")
			unsetEnvForTest(t, enableDirectPathXdsOverInterconnectEnvVar)
			unsetEnvForTest(t, universeDomainEnvVar)
			unsetEnvForTest(t, "GOOGLE_API_USE_MTLS_ENDPOINT")
			unsetEnvForTest(t, "GOOGLE_API_USE_MTLS")
			unsetEnvForTest(t, "GOOGLE_API_USE_CLIENT_CERTIFICATE")

			if got := directPathDiagnostic(t.Context(), opts...); got != tc.want {
				t.Errorf("directPathDiagnostic(%s) = %q, want %q", tc.name, got, tc.want)
			}
		})
	}
}

type telemetryContextKey struct{}

type recordedLog struct {
	level  slog.Level
	msg    string
	attrs  map[string]any
	ctxVal string
	ctxErr error
}

// recordingLogHandler captures structured slog records in memory and notifies
// listeners on each Handle call so async watcher tests synchronize without
// fixed sleeps.
type recordingLogHandler struct {
	mu      sync.Mutex
	level   slog.Level
	records []recordedLog
	notify  chan struct{}
}

func newRecordingLogHandler(level slog.Level) *recordingLogHandler {
	return &recordingLogHandler{
		level:  level,
		notify: make(chan struct{}, 16),
	}
}

func (h *recordingLogHandler) Enabled(_ context.Context, lvl slog.Level) bool {
	return lvl >= h.level
}

func (h *recordingLogHandler) Handle(ctx context.Context, r slog.Record) error {
	attrs := make(map[string]any)
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.Any()
		return true
	})
	ctxVal, _ := ctx.Value(telemetryContextKey{}).(string)
	h.mu.Lock()
	h.records = append(h.records, recordedLog{
		level:  r.Level,
		msg:    r.Message,
		attrs:  attrs,
		ctxVal: ctxVal,
		ctxErr: ctx.Err(),
	})
	h.mu.Unlock()
	select {
	case h.notify <- struct{}{}:
	default:
	}
	return nil
}

func (h *recordingLogHandler) WithAttrs(_ []slog.Attr) slog.Handler { return h }
func (h *recordingLogHandler) WithGroup(_ string) slog.Handler      { return h }

func (h *recordingLogHandler) snapshot() []recordedLog {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]recordedLog, len(h.records))
	copy(out, h.records)
	return out
}

// waitForLogCount blocks until h has captured at least want records or timeout
// elapses.
func waitForLogCount(t *testing.T, h *recordingLogHandler, want int, timeout time.Duration) []recordedLog {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		recs := h.snapshot()
		if len(recs) >= want {
			return recs
		}
		select {
		case <-h.notify:
		case <-timer.C:
			t.Fatalf("timed out after %v waiting for %d log record(s); got %d: %+v", timeout, want, len(recs), recs)
		}
	}
}

// attrsWithoutElapsed returns a shallow copy of attrs excluding elapsed_ms so
// callers can compare all deterministic fields with cmp.Diff.
func attrsWithoutElapsed(attrs map[string]any) map[string]any {
	out := make(map[string]any, len(attrs))
	for k, v := range attrs {
		if k != "elapsed_ms" {
			out[k] = v
		}
	}
	return out
}

// fakeConnectivityWatcher implements connectivityWatcher with deterministic
// state transitions and per-wait state notifications for unit tests.
type fakeConnectivityWatcher struct {
	target string

	mu           sync.Mutex
	state        connectivity.State
	changed      chan struct{}
	connectCalls int
	onConnect    func()
	waitStates   chan connectivity.State
}

func newFakeConnectivityWatcher(target string, initial connectivity.State) *fakeConnectivityWatcher {
	return &fakeConnectivityWatcher{
		target:     target,
		state:      initial,
		changed:    make(chan struct{}),
		waitStates: make(chan connectivity.State, 16),
	}
}

func (f *fakeConnectivityWatcher) Target() string { return f.target }

func (f *fakeConnectivityWatcher) GetState() connectivity.State {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.state
}

func (f *fakeConnectivityWatcher) Connect() {
	f.mu.Lock()
	f.connectCalls++
	cb := f.onConnect
	f.mu.Unlock()
	if cb != nil {
		cb()
	}
}

func (f *fakeConnectivityWatcher) setState(s connectivity.State) {
	f.mu.Lock()
	f.state = s
	close(f.changed)
	f.changed = make(chan struct{})
	f.mu.Unlock()
}

func (f *fakeConnectivityWatcher) WaitForStateChange(ctx context.Context, sourceState connectivity.State) bool {
	f.mu.Lock()
	select {
	case f.waitStates <- sourceState:
	default:
	}
	if f.state != sourceState {
		f.mu.Unlock()
		return true
	}
	ch := f.changed
	f.mu.Unlock()

	select {
	case <-ctx.Done():
		return false
	case <-ch:
		return true
	}
}

func (f *fakeConnectivityWatcher) connects() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.connectCalls
}

// waitForObservedState blocks until fake enters WaitForStateChange for a state
// and returns it so multi-step transition tests synchronize cleanly.
func waitForObservedState(t *testing.T, fake *fakeConnectivityWatcher, timeout time.Duration) connectivity.State {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case s := <-fake.waitStates:
		return s
	case <-timer.C:
		t.Fatalf("timed out after %v waiting for WaitForStateChange call", timeout)
		return connectivity.Idle
	}
}

// startTestGRPCServer starts an in-process gRPC server on an ephemeral loopback
// port and registers Stop on test cleanup.
func startTestGRPCServer(t *testing.T) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen failed: %v", err)
	}
	srv := grpc.NewServer()
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.Serve(lis)
	}()
	t.Cleanup(func() {
		srv.Stop()
		lis.Close()
		<-done
	})
	return lis.Addr().String()
}

// localGRPCClientOptions returns client options targeting a local insecure gRPC
// server with telemetry captured by h.
func localGRPCClientOptions(t *testing.T, addr string, h *recordingLogHandler, extra ...option.ClientOption) []option.ClientOption {
	t.Helper()
	unsetEnvForTest(t, "STORAGE_EMULATOR_HOST_GRPC")
	opts := []option.ClientOption{
		option.WithEndpoint(addr),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())),
		option.WithoutAuthentication(),
		option.WithLogger(slog.New(h)),
		WithDisabledClientMetrics(),
	}
	return append(opts, extra...)
}

func TestDetectTransportType(t *testing.T) {
	tests := []struct {
		name   string
		target string
		want   string
	}{
		{name: "empty", target: "", want: transportCloudPath},
		{name: "cloudpath_default", target: "storage.googleapis.com:443", want: transportCloudPath},
		{name: "dns_scheme", target: "dns:///storage.googleapis.com:443", want: transportCloudPath},
		{name: "direct_host_without_c2p", target: "storage-direct.googleapis.com:443", want: transportCloudPath},
		{name: "emulator_host", target: "localhost:8080", want: transportCloudPath},
		{name: "directpath_default", target: "google-c2p:///storage.googleapis.com", want: transportDirectPath},
		{name: "directpath_uppercase_scheme", target: "GOOGLE-C2P:///storage.googleapis.com", want: transportDirectPath},
		{name: "direct_host_no_force_xds", target: "google-c2p:///storage-direct.googleapis.com", want: transportDirectPath},
		{name: "interconnect_prod", target: "google-c2p:///storage-direct.googleapis.com?force-xds", want: transportDirectPathInterconnect},
		{name: "interconnect_uppercase_scheme", target: "GOOGLE-C2P:///storage-direct.googleapis.com?force-xds", want: transportDirectPathInterconnect},
		{name: "interconnect_preprod", target: "google-c2p:///storage-preprod-direct.sandbox.googleapis.com?force-xds", want: transportDirectPathInterconnect},
		{name: "force_xds_with_value_true", target: "google-c2p:///storage-direct.googleapis.com?force-xds=true", want: transportDirectPathInterconnect},
		{name: "force_xds_with_value_zero", target: "google-c2p:///storage-direct.googleapis.com?force-xds=0", want: transportDirectPathInterconnect},
		{name: "force_xds_multiple_params", target: "google-c2p:///storage-direct.googleapis.com?a=1&force-xds&b=2", want: transportDirectPathInterconnect},
		{name: "force_xds_before_fragment", target: "google-c2p:///storage-direct.googleapis.com?force-xds#frag", want: transportDirectPathInterconnect},
		{name: "force_xds_percent_encoded_key", target: "google-c2p:///storage-direct.googleapis.com?force%2Dxds", want: transportDirectPathInterconnect},
		{name: "force_xds_as_value_ignored", target: "google-c2p:///storage.googleapis.com?foo=force-xds", want: transportDirectPath},
		{name: "force_xds_key_substring_ignored", target: "google-c2p:///storage.googleapis.com?disable-force-xds", want: transportDirectPath},
		{name: "force_xds_in_fragment_ignored", target: "google-c2p:///storage.googleapis.com#frag?force-xds", want: transportDirectPath},
		{name: "two_slash_c2p_not_directpath", target: "google-c2p://storage-direct.googleapis.com?force-xds", want: transportCloudPath},
		{name: "c2p_experimental_not_directpath", target: "google-c2p-experimental:///storage-direct.googleapis.com?force-xds", want: transportCloudPath},
		{name: "malformed_url_escape", target: "google-c2p:///storage.googleapis.com%zz", want: transportCloudPath},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := detectTransportType(tc.target); got != tc.want {
				t.Errorf("detectTransportType(%q) = %q, want %q", tc.target, got, tc.want)
			}
		})
	}
}

func TestChannelReadyNote(t *testing.T) {
	tests := []struct {
		name      string
		requested string
		want      string
	}{
		{name: "cloudpath_no_note", requested: transportCloudPath, want: ""},
		{name: "directpath_note", requested: transportDirectPath, want: ", but gRPC does not expose the LB policy, so transport_type assumes the requested transport"},
		{name: "interconnect_note", requested: transportDirectPathInterconnect, want: ", but gRPC does not expose the LB policy, so transport_type assumes the requested transport"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := channelReadyNote(tc.requested); got != tc.want {
				t.Errorf("channelReadyNote(%q) = %q, want %q", tc.requested, got, tc.want)
			}
		})
	}
}

func TestWatchChannelReady_ReadyLogs(t *testing.T) {
	tests := []struct {
		name          string
		target        string
		wantRequested string
		wantReadyMsg  string
	}{
		{
			name:          "cloudpath_default",
			target:        "storage.googleapis.com:443",
			wantRequested: transportCloudPath,
			wantReadyMsg:  "gRPC channel [0] is ready.",
		},
		{
			name:          "directpath",
			target:        "google-c2p:///storage.googleapis.com",
			wantRequested: transportDirectPath,
			wantReadyMsg:  "gRPC channel [0] is ready, but gRPC does not expose the LB policy, so transport_type assumes the requested transport.",
		},
		{
			name:          "interconnect",
			target:        "google-c2p:///storage-direct.googleapis.com?force-xds",
			wantRequested: transportDirectPathInterconnect,
			wantReadyMsg:  "gRPC channel [0] is ready, but gRPC does not expose the LB policy, so transport_type assumes the requested transport.",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			const wantCtxVal = "trace-ready"
			ctx := context.WithValue(t.Context(), telemetryContextKey{}, wantCtxVal)
			h := newRecordingLogHandler(slog.LevelInfo)
			logger := slog.New(h)
			fake := newFakeConnectivityWatcher(tc.target, connectivity.Ready)

			logChannelConfiguration(ctx, logger, tc.target)
			stop := watchChannelReady(ctx, logger, fake, time.Now(), time.Second)
			t.Cleanup(stop)

			recs := waitForLogCount(t, h, 2, time.Second)
			// Verify stop is idempotent and waits cleanly.
			stop()
			stop()

			wantConfig := map[string]any{
				"requested_transport_type": tc.wantRequested,
				"endpoint":                 tc.target,
				"authority":                unknownTelemetryValue,
				"grpc_version":             grpc.Version,
			}
			if recs[0].level != slog.LevelInfo || recs[0].msg != "Configured gRPC transport." {
				t.Errorf("logChannelConfiguration(%q) = (%v, %q), want (INFO, %q)", tc.target, recs[0].level, recs[0].msg, "Configured gRPC transport.")
			}
			if recs[0].ctxVal != wantCtxVal || recs[0].ctxErr != nil {
				t.Errorf("logChannelConfiguration(%q) ctx = (%q, %v), want (%q, nil)", tc.target, recs[0].ctxVal, recs[0].ctxErr, wantCtxVal)
			}
			if diff := cmp.Diff(wantConfig, recs[0].attrs); diff != "" {
				t.Errorf("logChannelConfiguration(%q) attrs diff (-want +got):\n%s", tc.target, diff)
			}

			readyRec := recs[1]
			if readyRec.level != slog.LevelInfo || readyRec.msg != tc.wantReadyMsg {
				t.Errorf("watchChannelReady(%q) = (%v, %q), want (INFO, %q)", tc.target, readyRec.level, readyRec.msg, tc.wantReadyMsg)
			}
			if readyRec.ctxVal != wantCtxVal || readyRec.ctxErr != nil {
				t.Errorf("watchChannelReady(%q) ctx = (%q, %v), want (%q, nil)", tc.target, readyRec.ctxVal, readyRec.ctxErr, wantCtxVal)
			}
			elapsedMS, ok := readyRec.attrs["elapsed_ms"].(int64)
			if !ok || elapsedMS < 0 {
				t.Errorf("watchChannelReady(%q) elapsed_ms = %v (%T), want non-negative int64", tc.target, readyRec.attrs["elapsed_ms"], readyRec.attrs["elapsed_ms"])
			}
			wantReady := map[string]any{
				"transport_type":           tc.wantRequested,
				"requested_transport_type": tc.wantRequested,
				"lb_policy":                unknownTelemetryValue,
			}
			if diff := cmp.Diff(wantReady, attrsWithoutElapsed(readyRec.attrs)); diff != "" {
				t.Errorf("watchChannelReady(%q) attrs diff (-want +got):\n%s", tc.target, diff)
			}
		})
	}
}

func TestLogChannelReady_NegativeElapsedClamped(t *testing.T) {
	h := newRecordingLogHandler(slog.LevelInfo)
	logChannelReady(t.Context(), slog.New(h), transportCloudPath, -5*time.Millisecond, "")

	recs := h.snapshot()
	if len(recs) != 1 {
		t.Fatalf("logChannelReady(-5ms) emitted %d record(s), want 1", len(recs))
	}
	if got := recs[0].attrs["elapsed_ms"]; got != int64(0) {
		t.Errorf("logChannelReady(-5ms) elapsed_ms = %v, want 0", got)
	}
}

func TestWatchChannelReady_IdleTriggersConnect(t *testing.T) {
	h := newRecordingLogHandler(slog.LevelInfo)
	target := "google-c2p:///storage-direct.googleapis.com?force-xds"
	fake := newFakeConnectivityWatcher(target, connectivity.Idle)
	// Simulate an idle channel that transitions to READY only once Connect() is
	// called.
	fake.onConnect = func() {
		fake.setState(connectivity.Connecting)
		fake.setState(connectivity.Ready)
	}

	stop := watchChannelReady(t.Context(), slog.New(h), fake, time.Now(), time.Second)
	t.Cleanup(stop)

	recs := waitForLogCount(t, h, 1, time.Second)
	stop()

	if fake.connects() < 1 {
		t.Errorf("watchChannelReady(%q, Idle) Connect calls = %d, want >= 1", target, fake.connects())
	}
	if got := recs[0].attrs["transport_type"]; got != transportDirectPathInterconnect {
		t.Errorf("watchChannelReady(%q, Idle) transport_type = %v, want %q", target, got, transportDirectPathInterconnect)
	}
}

func TestWatchChannelReady_TransientFailureRecovers(t *testing.T) {
	h := newRecordingLogHandler(slog.LevelInfo)
	target := "google-c2p:///storage-direct.googleapis.com?force-xds"
	fake := newFakeConnectivityWatcher(target, connectivity.Connecting)

	stop := watchChannelReady(t.Context(), slog.New(h), fake, time.Now(), time.Second)
	t.Cleanup(stop)

	// Synchronize each state transition with WaitForStateChange so the watcher
	// is guaranteed to observe TransientFailure rather than skipping straight
	// to Ready.
	if got := waitForObservedState(t, fake, time.Second); got != connectivity.Connecting {
		t.Fatalf("first WaitForStateChange sourceState = %v, want %v", got, connectivity.Connecting)
	}
	fake.setState(connectivity.TransientFailure)
	if got := waitForObservedState(t, fake, time.Second); got != connectivity.TransientFailure {
		t.Fatalf("second WaitForStateChange sourceState = %v, want %v", got, connectivity.TransientFailure)
	}
	fake.setState(connectivity.Connecting)
	if got := waitForObservedState(t, fake, time.Second); got != connectivity.Connecting {
		t.Fatalf("third WaitForStateChange sourceState = %v, want %v", got, connectivity.Connecting)
	}
	fake.setState(connectivity.Ready)

	recs := waitForLogCount(t, h, 1, time.Second)
	stop()

	if len(recs) != 1 {
		t.Fatalf("watchChannelReady(%q) emitted %d record(s), want 1: %+v", target, len(recs), recs)
	}
	if got := recs[0].attrs["transport_type"]; got != transportDirectPathInterconnect {
		t.Errorf("watchChannelReady(%q) transport_type = %v, want %q", target, got, transportDirectPathInterconnect)
	}
}

func TestWatchChannelReady_NotReady(t *testing.T) {
	const target = "google-c2p:///storage-direct.googleapis.com?force-xds"
	tests := []struct {
		name         string
		initialState connectivity.State
		timeout      time.Duration
		wantStatus   string
		wantConnects int
	}{
		{name: "shutdown", initialState: connectivity.Shutdown, timeout: time.Second, wantStatus: "channel shut down"},
		{name: "timeout", initialState: connectivity.Connecting, timeout: 20 * time.Millisecond, wantStatus: context.DeadlineExceeded.Error()},
		{name: "already_expired_does_not_connect", initialState: connectivity.Idle, timeout: 0, wantStatus: context.DeadlineExceeded.Error()},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			const wantCtxVal = "trace-not-ready"
			ctx := context.WithValue(t.Context(), telemetryContextKey{}, wantCtxVal)
			h := newRecordingLogHandler(slog.LevelInfo)
			fake := newFakeConnectivityWatcher(target, tc.initialState)

			stop := watchChannelReady(ctx, slog.New(h), fake, time.Now(), tc.timeout)
			t.Cleanup(stop)

			recs := waitForLogCount(t, h, 1, time.Second)
			stop()

			if got := fake.connects(); got != tc.wantConnects {
				t.Errorf("watchChannelReady(%s) Connect calls = %d, want %d", tc.name, got, tc.wantConnects)
			}
			rec := recs[0]
			if rec.level != slog.LevelInfo || rec.msg != "gRPC channel [0] did not become ready." {
				t.Errorf("watchChannelReady(%s) = (%v, %q), want (INFO, %q)", tc.name, rec.level, rec.msg, "gRPC channel [0] did not become ready.")
			}
			if rec.ctxVal != wantCtxVal || rec.ctxErr != nil {
				t.Errorf("watchChannelReady(%s) ctx = (%q, %v), want (%q, nil)", tc.name, rec.ctxVal, rec.ctxErr, wantCtxVal)
			}
			if elapsedMS, ok := rec.attrs["elapsed_ms"].(int64); !ok || elapsedMS < 0 {
				t.Errorf("watchChannelReady(%s) elapsed_ms = %v (%T), want non-negative int64", tc.name, rec.attrs["elapsed_ms"], rec.attrs["elapsed_ms"])
			}
			wantAttrs := map[string]any{
				"requested_transport_type": transportDirectPathInterconnect,
				"lb_policy":                unknownTelemetryValue,
				"status":                   tc.wantStatus,
			}
			if diff := cmp.Diff(wantAttrs, attrsWithoutElapsed(rec.attrs)); diff != "" {
				t.Errorf("watchChannelReady(%s) attrs diff (-want +got):\n%s", tc.name, diff)
			}
		})
	}
}

func TestChannelTelemetry_Ready(t *testing.T) {
	tests := []struct {
		name        string
		useEmulator bool
		extraOpts   []option.ClientOption
	}{
		{name: "local_endpoint"},
		{name: "emulator", useEmulator: true},
		{name: "pooled_client", extraOpts: []option.ClientOption{option.WithGRPCConnectionPool(2)}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			const wantCtxVal = "trace-client-ready"
			ctx := context.WithValue(t.Context(), telemetryContextKey{}, wantCtxVal)
			addr := startTestGRPCServer(t)
			h := newRecordingLogHandler(slog.LevelInfo)

			var opts []option.ClientOption
			if tc.useEmulator {
				t.Setenv("STORAGE_EMULATOR_HOST_GRPC", addr)
				opts = []option.ClientOption{
					option.WithLogger(slog.New(h)),
					WithDisabledClientMetrics(),
				}
			} else {
				opts = localGRPCClientOptions(t, addr, h, tc.extraOpts...)
			}

			client, err := NewGRPCClient(ctx, opts...)
			if err != nil {
				t.Fatalf("NewGRPCClient(%s, %q) failed: %v", tc.name, addr, err)
			}
			defer client.Close()

			recs := waitForLogCount(t, h, 2, 5*time.Second)
			wantStartup := map[string]any{
				"requested_transport_type": transportCloudPath,
				"endpoint":                 addr,
				"authority":                unknownTelemetryValue,
				"grpc_version":             grpc.Version,
			}
			if recs[0].level != slog.LevelInfo || recs[0].msg != "Configured gRPC transport." {
				t.Errorf("NewGRPCClient(%s) startup log = (%v, %q), want (INFO, %q)", tc.name, recs[0].level, recs[0].msg, "Configured gRPC transport.")
			}
			if recs[0].ctxVal != wantCtxVal || recs[0].ctxErr != nil {
				t.Errorf("NewGRPCClient(%s) startup ctx = (%q, %v), want (%q, nil)", tc.name, recs[0].ctxVal, recs[0].ctxErr, wantCtxVal)
			}
			if diff := cmp.Diff(wantStartup, recs[0].attrs); diff != "" {
				t.Errorf("NewGRPCClient(%s) startup attrs diff (-want +got):\n%s", tc.name, diff)
			}

			wantReady := map[string]any{
				"transport_type":           transportCloudPath,
				"requested_transport_type": transportCloudPath,
				"lb_policy":                unknownTelemetryValue,
			}
			if recs[1].level != slog.LevelInfo || recs[1].msg != "gRPC channel [0] is ready." {
				t.Errorf("NewGRPCClient(%s) ready log = (%v, %q), want (INFO, %q)", tc.name, recs[1].level, recs[1].msg, "gRPC channel [0] is ready.")
			}
			if recs[1].ctxVal != wantCtxVal || recs[1].ctxErr != nil {
				t.Errorf("NewGRPCClient(%s) ready ctx = (%q, %v), want (%q, nil)", tc.name, recs[1].ctxVal, recs[1].ctxErr, wantCtxVal)
			}
			if diff := cmp.Diff(wantReady, attrsWithoutElapsed(recs[1].attrs)); diff != "" {
				t.Errorf("NewGRPCClient(%s) ready attrs diff (-want +got):\n%s", tc.name, diff)
			}
			if elapsedMS, ok := recs[1].attrs["elapsed_ms"].(int64); !ok || elapsedMS < 0 {
				t.Errorf("NewGRPCClient(%s) ready elapsed_ms = %v (%T), want non-negative int64", tc.name, recs[1].attrs["elapsed_ms"], recs[1].attrs["elapsed_ms"])
			}
		})
	}
}

func TestChannelTelemetry_CloseCancelsWatcher(t *testing.T) {
	const (
		addr       = "127.0.0.1:1"
		wantCtxVal = "trace-close"
	)
	// Block dialing until the subchannel context is cancelled by client.Close
	// so channel [0] remains in CONNECTING while Close runs.
	dialer := func(ctx context.Context, _ string) (net.Conn, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	ctx := context.WithValue(t.Context(), telemetryContextKey{}, wantCtxVal)
	h := newRecordingLogHandler(slog.LevelInfo)

	client, err := NewGRPCClient(ctx, localGRPCClientOptions(t, addr, h, option.WithGRPCDialOption(grpc.WithContextDialer(dialer)))...)
	if err != nil {
		t.Fatalf("NewGRPCClient(%q) failed: %v", addr, err)
	}

	// Close immediately while channel [0] is still trying to connect. Close
	// must return promptly rather than waiting for the 30s readiness deadline.
	closeStart := time.Now()
	if err := client.Close(); err != nil {
		t.Fatalf("client.Close() failed: %v", err)
	}
	if elapsed := time.Since(closeStart); elapsed > 5*time.Second {
		t.Errorf("client.Close() took %v, want prompt cancellation well under 30s", elapsed)
	}

	recs := h.snapshot()
	if len(recs) != 2 {
		t.Fatalf("NewGRPCClient(%q) + Close() emitted %d log record(s), want 2: %+v", addr, len(recs), recs)
	}
	if recs[1].level != slog.LevelInfo || recs[1].msg != "gRPC channel [0] did not become ready." {
		t.Errorf("Close() watcher log = (%v, %q), want (INFO, %q)", recs[1].level, recs[1].msg, "gRPC channel [0] did not become ready.")
	}
	for i, rec := range recs {
		if rec.ctxVal != wantCtxVal || rec.ctxErr != nil {
			t.Errorf("Close() record[%d] (%q) ctx = (%q, %v), want (%q, nil)", i, rec.msg, rec.ctxVal, rec.ctxErr, wantCtxVal)
		}
	}
	wantAttrs := map[string]any{
		"requested_transport_type": transportCloudPath,
		"lb_policy":                unknownTelemetryValue,
		"status":                   context.Canceled.Error(),
	}
	if diff := cmp.Diff(wantAttrs, attrsWithoutElapsed(recs[1].attrs)); diff != "" {
		t.Errorf("Close() watcher attrs diff (-want +got):\n%s", diff)
	}
}

func TestChannelTelemetry_DecoupledFromInitContext(t *testing.T) {
	const wantCtxVal = "trace-decoupled"
	addr := startTestGRPCServer(t)
	h := newRecordingLogHandler(slog.LevelInfo)

	// Block the transport dial until after initCtx is canceled so the channel
	// is guaranteed to still be CONNECTING when cancelInit runs.
	dialStarted := make(chan struct{})
	releaseDial := make(chan struct{})
	var dialOnce sync.Once
	dialer := func(ctx context.Context, target string) (net.Conn, error) {
		dialOnce.Do(func() { close(dialStarted) })
		select {
		case <-releaseDial:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		var d net.Dialer
		return d.DialContext(ctx, "tcp", target)
	}

	initCtx, cancelInit := context.WithCancel(context.WithValue(t.Context(), telemetryContextKey{}, wantCtxVal))
	client, err := NewGRPCClient(initCtx, localGRPCClientOptions(t, addr, h, option.WithGRPCDialOption(grpc.WithContextDialer(dialer)))...)
	if err != nil {
		t.Fatalf("NewGRPCClient(%q) failed: %v", addr, err)
	}
	t.Cleanup(func() {
		select {
		case <-releaseDial:
		default:
			close(releaseDial)
		}
		client.Close()
	})

	select {
	case <-dialStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for blocked gRPC dial to start")
	}
	cancelInit()
	close(releaseDial)

	recs := waitForLogCount(t, h, 2, 5*time.Second)
	if recs[1].msg != "gRPC channel [0] is ready." {
		t.Errorf("NewGRPCClient(%q) after cancelInit logged %q, want %q", addr, recs[1].msg, "gRPC channel [0] is ready.")
	}
	for i, rec := range recs[:2] {
		if rec.ctxVal != wantCtxVal || rec.ctxErr != nil {
			t.Errorf("record[%d] (%q) after cancelInit ctx = (%q, %v), want (%q, nil)", i, rec.msg, rec.ctxVal, rec.ctxErr, wantCtxVal)
		}
	}
}

func TestChannelTelemetry_SkipsCustomGRPCConn(t *testing.T) {
	unsetEnvForTest(t, "STORAGE_EMULATOR_HOST_GRPC")
	addr := startTestGRPCServer(t)
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("grpc.NewClient(%q) failed: %v", addr, err)
	}
	defer conn.Close()

	h := newRecordingLogHandler(slog.LevelInfo)
	client, err := NewGRPCClient(t.Context(),
		option.WithGRPCConn(conn),
		option.WithLogger(slog.New(h)),
		WithDisabledClientMetrics(),
	)
	if err != nil {
		t.Fatalf("NewGRPCClient(WithGRPCConn) failed: %v", err)
	}
	// Verify telemetry did not call Connect() on the caller-owned connection
	// before client.Close() shuts it down.
	if got := conn.GetState(); got != connectivity.Idle {
		t.Errorf("custom conn.GetState() before Close = %v, want %v (telemetry must not call Connect)", got, connectivity.Idle)
	}
	if err := client.Close(); err != nil {
		t.Fatalf("client.Close() failed: %v", err)
	}
	if recs := h.snapshot(); len(recs) != 0 {
		t.Errorf("NewGRPCClient(WithGRPCConn) emitted %d log record(s), want 0: %+v", len(recs), recs)
	}
}

func TestStartClientChannelTelemetry_LoggingLevelGating(t *testing.T) {
	addr := startTestGRPCServer(t)
	tests := []struct {
		name        string
		envLevel    string
		withLogger  bool
		loggerLevel slog.Level
		wantStarted bool
	}{
		{name: "disabled_logger"},
		{name: "warn_level_logger", withLogger: true, loggerLevel: slog.LevelWarn},
		{name: "env_info_enables", envLevel: "info", wantStarted: true},
		{name: "env_warn_skips", envLevel: "warn"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.envLevel != "" {
				t.Setenv("GOOGLE_SDK_GO_LOGGING_LEVEL", tc.envLevel)
			} else {
				unsetEnvForTest(t, "GOOGLE_SDK_GO_LOGGING_LEVEL")
			}
			conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
			if err != nil {
				t.Fatalf("grpc.NewClient(%q) failed: %v", addr, err)
			}
			defer conn.Close()

			var opts []option.ClientOption
			if tc.withLogger {
				opts = []option.ClientOption{option.WithLogger(slog.New(newRecordingLogHandler(tc.loggerLevel)))}
			}

			stop := startClientChannelTelemetry(t.Context(), opts, conn, time.Now())
			if stop != nil {
				defer stop()
			}
			if got := stop != nil; got != tc.wantStarted {
				t.Errorf("startClientChannelTelemetry(%s) started = %v, want %v", tc.name, got, tc.wantStarted)
			}
			if !tc.wantStarted {
				if got := conn.GetState(); got != connectivity.Idle {
					t.Errorf("conn.GetState() for %s = %v, want %v", tc.name, got, connectivity.Idle)
				}
			}
		})
	}
}

func TestChannelTelemetry_NotRateLimited(t *testing.T) {
	addr := startTestGRPCServer(t)
	h := newRecordingLogHandler(slog.LevelInfo)
	opts := localGRPCClientOptions(t, addr, h)

	// Construct two clients back to back well within 1s to verify telemetry is
	// not gated behind auth/grpctransport's 1-second rate limiter.
	c1, err := NewGRPCClient(t.Context(), opts...)
	if err != nil {
		t.Fatalf("first NewGRPCClient(%q) failed: %v", addr, err)
	}
	defer c1.Close()

	c2, err := NewGRPCClient(t.Context(), opts...)
	if err != nil {
		t.Fatalf("second NewGRPCClient(%q) failed: %v", addr, err)
	}
	defer c2.Close()

	recs := waitForLogCount(t, h, 4, 5*time.Second)
	var configured, ready int
	for _, r := range recs {
		switch r.msg {
		case "Configured gRPC transport.":
			configured++
		case "gRPC channel [0] is ready.":
			ready++
		}
	}
	if configured != 2 || ready != 2 {
		t.Errorf("two NewGRPCClient(%q) calls logged (configured=%d, ready=%d), want (2, 2)", addr, configured, ready)
	}
}

func TestChannelTelemetry_NewClientErrorNoWatcher(t *testing.T) {
	unsetEnvForTest(t, "STORAGE_EMULATOR_HOST_GRPC")
	h := newRecordingLogHandler(slog.LevelInfo)

	// Passing an invalid credential file forces gapic.NewClient to fail before
	// telemetry starts.
	_, err := NewGRPCClient(t.Context(),
		option.WithCredentialsFile("/nonexistent/path/to/creds.json"),
		option.WithLogger(slog.New(h)),
		WithDisabledClientMetrics(),
	)
	if err == nil {
		t.Fatal("NewGRPCClient(nonexistent credentials) succeeded, want error")
	}
	if recs := h.snapshot(); len(recs) != 0 {
		t.Errorf("failed NewGRPCClient emitted %d log record(s), want 0: %+v", len(recs), recs)
	}
}

func TestNewGRPCStorageClient_SkipsDiagnosticForC2PTarget(t *testing.T) {
	unsetEnvForTest(t, "STORAGE_EMULATOR_HOST_GRPC")
	addr := startTestGRPCServer(t)

	tests := []struct {
		name   string
		target string
		want   string
	}{
		{
			name:   "c2p_target_skips_diagnostic",
			target: "google-c2p:///storage.googleapis.com",
			want:   "",
		},
		{
			name:   "non_c2p_target_runs_diagnostic",
			target: addr,
			want:   reasonCustomGRPCConn,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			conn, err := grpc.NewClient(tc.target, grpc.WithTransportCredentials(insecure.NewCredentials()))
			if err != nil {
				t.Fatalf("grpc.NewClient(%q) failed: %v", tc.target, err)
			}
			defer conn.Close()

			c, err := newGRPCStorageClient(t.Context(),
				withClientOptions(
					option.WithGRPCConn(conn),
					WithDisabledClientMetrics(),
				),
			)
			if err != nil {
				t.Fatalf("newGRPCStorageClient(%q) failed: %v", tc.target, err)
			}
			defer c.Close()

			if c.dpDiag != tc.want {
				t.Errorf("newGRPCStorageClient(%q).dpDiag = %q, want %q", tc.target, c.dpDiag, tc.want)
			}
		})
	}
}
