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

package regionalaccessboundary

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/auth"
	"cloud.google.com/go/auth/internal"
	"cloud.google.com/go/auth/internal/retry"
	"cloud.google.com/go/compute/metadata"
)

func init() {
	// Override retry options for testing to avoid long waits.
	retryOptions = &retry.Options{
		Initial:     1 * time.Millisecond,
		Max:         5 * time.Millisecond,
		Multiplier:  2.0,
		MaxAttempts: 6,
	}
}

func TestFetchRegionalAccessBoundaryData(t *testing.T) {
	type serverResponse struct {
		status int
		body   string
	}

	tests := []struct {
		name             string
		serverResponse   *serverResponse
		secondResponse   *serverResponse // For retry test
		token            *auth.Token
		urlOverride      *string // To test empty URL
		useNilClient     bool
		ctx              context.Context
		wantData         *internal.RegionalAccessBoundaryData
		wantErr          string
		wantReqHeaders   map[string]string
		wantRequestCount int
	}{
		{
			name: "Success - OK with locations",
			serverResponse: &serverResponse{
				status: http.StatusOK,
				body:   `{"locations": ["us-central1"], "encodedLocations": "0xABC"}`,
			},
			token:    &auth.Token{Value: "test-token"},
			ctx:      context.Background(),
			wantData: internal.NewRegionalAccessBoundaryData([]string{"us-central1"}, "0xABC"),
			wantReqHeaders: map[string]string{
				"Authorization": "Bearer test-token",
			},
			wantRequestCount: 1,
		},
		{
			name: "Success after one retry on 503 error",
			serverResponse: &serverResponse{
				status: http.StatusServiceUnavailable,
				body:   "server unavailable",
			},
			secondResponse: &serverResponse{
				status: http.StatusOK,
				body:   `{"locations": ["us-central1"], "encodedLocations": "0xABC"}`,
			},
			token:            &auth.Token{Value: "test-token"},
			ctx:              context.Background(),
			wantData:         internal.NewRegionalAccessBoundaryData([]string{"us-central1"}, "0xABC"),
			wantRequestCount: 2,
		},
		{
			name: "Error - Non-200 Status",
			serverResponse: &serverResponse{
				status: http.StatusInternalServerError,
				body:   "server error",
			},
			token:   &auth.Token{Value: "test-token"},
			ctx:     context.Background(),
			wantErr: "Regional Access Boundary request failed with status: 500 Internal Server Error, body: server error",
		},
		{
			name: "Error - Malformed JSON",
			serverResponse: &serverResponse{
				status: http.StatusOK,
				body:   `{"encodedLocations": "0x123", malformed`,
			},
			token:   &auth.Token{Value: "test-token"},
			ctx:     context.Background(),
			wantErr: "failed to unmarshal Regional Access Boundary response",
		},
		{
			name: "Error - Missing encodedLocations",
			serverResponse: &serverResponse{
				status: http.StatusOK,
				body:   `{"locations": ["us-east1"]}`,
			},
			token:   &auth.Token{Value: "test-token"},
			ctx:     context.Background(),
			wantErr: "invalid API response: encodedLocations is empty",
		},
		{
			name: "Error - Empty encodedLocations string",
			serverResponse: &serverResponse{
				status: http.StatusOK,
				body:   `{"locations": [], "encodedLocations": ""}`,
			},
			token:   &auth.Token{Value: "test-token"},
			ctx:     context.Background(),
			wantErr: "invalid API response: encodedLocations is empty",
		},
		{
			name:         "Error - Nil HTTP client",
			useNilClient: true,
			token:        &auth.Token{Value: "test-token"},
			ctx:          context.Background(),
			wantErr:      "HTTP client is required",
		},
		{
			name:        "Error - Empty URL",
			urlOverride: new(string),
			token:       &auth.Token{Value: "test-token"},
			ctx:         context.Background(),
			wantErr:     "URL cannot be empty",
		},
		{
			name: "Error - Empty Access Token",
			serverResponse: &serverResponse{
				status: http.StatusOK,
				body:   `{"encodedLocations": "0x0"}`,
			},
			token:   &auth.Token{Value: ""},
			ctx:     context.Background(),
			wantErr: "access token required for lookup API authentication",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var server *httptest.Server
			var url string
			var requestCount atomic.Int32

			if tt.serverResponse != nil {
				server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					// Use second response if it's a retry
					if count := requestCount.Add(1); tt.secondResponse != nil && count > 1 {
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(tt.secondResponse.status)
						fmt.Fprint(w, tt.secondResponse.body)
						return
					}
					// Default response
					if tt.wantReqHeaders != nil {
						for key, val := range tt.wantReqHeaders {
							if got := r.Header.Get(key); got != val {
								t.Errorf("Header %s = %q, want %q", key, got, val)
							}
						}
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tt.serverResponse.status)
					fmt.Fprint(w, tt.serverResponse.body)
				}))
				defer server.Close()
				url = server.URL
			}

			if tt.urlOverride != nil {
				url = *tt.urlOverride
			}

			var client *http.Client
			if tt.useNilClient {
				client = nil
			} else {
				client = http.DefaultClient
			}

			data, err := fetchRegionalAccessBoundaryData(tt.ctx, client, url, tt.token, nil)

			if tt.wantRequestCount > 0 && requestCount.Load() != int32(tt.wantRequestCount) {
				t.Errorf("fetchRegionalAccessBoundaryData() requestCount = %d, want %d", requestCount.Load(), tt.wantRequestCount)
			}

			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("fetchRegionalAccessBoundaryData() error = nil, want substring %q", tt.wantErr)
				}
				// Strip the common prefix before checking the specific error message part.
				gotError := strings.TrimPrefix(err.Error(), "regionalaccessboundary: ")
				if !strings.HasPrefix(gotError, tt.wantErr) {
					t.Errorf("fetchRegionalAccessBoundaryData() error = %q, want error: %q", gotError, tt.wantErr)
				}
			} else {
				if err != nil {
					t.Fatalf("fetchRegionalAccessBoundaryData() unexpected error: %v", err)
				}
				if !reflect.DeepEqual(data, tt.wantData) {
					t.Errorf("fetchRegionalAccessBoundaryData() data = %+v, want %+v", data, tt.wantData)
				}
			}
		})
	}
}

func TestFetchRegionalAccessBoundaryData_StopsRetryBeforeContextDeadline(t *testing.T) {
	origRetryOptions := retryOptions
	t.Cleanup(func() { retryOptions = origRetryOptions })
	// Use a retryable 5xx outside {500, 502, 503, 504} so the fetchTimeout cap
	// does not trigger and only ctx.Deadline() stops the retry loop, with a
	// multi-hour initial backoff so the chance of drawing pause < 2s is negligible.
	retryOptions = &retry.Options{
		Initial:     500 * time.Hour,
		Max:         500 * time.Hour,
		Multiplier:  2.0,
		MaxAttempts: 6,
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotImplemented)
		fmt.Fprint(w, "backend unavailable")
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	_, err := fetchRegionalAccessBoundaryData(ctx, server.Client(), server.URL, &auth.Token{Value: "test-token"}, nil)
	if err == nil {
		t.Fatal("fetchRegionalAccessBoundaryData() error = nil, want HTTP 501 error")
	}
	if errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("fetchRegionalAccessBoundaryData() error = %v, want HTTP 501 error instead of context.DeadlineExceeded", err)
	}
	if !strings.Contains(err.Error(), "501 Not Implemented") || !strings.Contains(err.Error(), "backend unavailable") {
		t.Errorf("fetchRegionalAccessBoundaryData() error = %q, want 501 status and body", err.Error())
	}
}

func TestIsEnabled(t *testing.T) {
	const envVar = "GOOGLE_AUTH_TRUST_BOUNDARY_ENABLED"

	tests := []struct {
		name   string
		envVal string
		want   bool
	}{
		{
			name:   "env empty/unset",
			envVal: "",
			want:   false,
		},
		{
			name:   "env true",
			envVal: "true",
			want:   true,
		},
		{
			name:   "env 1",
			envVal: "1",
			want:   true,
		},
		{
			name:   "env false",
			envVal: "false",
			want:   false,
		},
		{
			name:   "env 0",
			envVal: "0",
			want:   false,
		},
		{
			name:   "env invalid",
			envVal: "invalid",
			want:   false,
		},
		{
			name:   "env uppercase TRUE",
			envVal: "TRUE",
			want:   true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(envVar, tt.envVal)
			if got := IsEnabled(); got != tt.want {
				t.Errorf("IsEnabled() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestServiceAccountConfig(t *testing.T) {
	saEmail := "test-sa@example.iam.gserviceaccount.com"
	ud := "example.com"

	cfg := NewServiceAccountConfigProvider(saEmail, ud).(*serviceAccountConfig)

	if cfg.ServiceAccountEmail != saEmail {
		t.Errorf("NewServiceAccountConfigProvider().ServiceAccountEmail = %q, want %q", cfg.ServiceAccountEmail, saEmail)
	}
	if cfg.UniverseDomain != ud {
		t.Errorf("NewServiceAccountConfigProvider().UniverseDomain = %q, want %q", cfg.UniverseDomain, ud)
	}

	t.Run("GetRegionalAccessBoundaryEndpoint", func(t *testing.T) {
		tests := []struct {
			name      string
			saEmail   string
			ud        string
			wantURL   string
			wantErrIs error
		}{
			{
				name:    "Valid SA Email",
				ud:      "example.com",
				saEmail: "test-sa@example.iam.gserviceaccount.com",
				wantURL: fmt.Sprintf(serviceAccountAllowedLocationsEndpoint, "test-sa@example.iam.gserviceaccount.com"),
			},
			{
				name:      "Empty SA Email",
				saEmail:   "",
				wantErrIs: ErrSkipRegionalAccessBoundary,
			},
			{
				name:    "Empty UD defaults to googleapis.com",
				ud:      "",
				saEmail: "test-sa@example.iam.gserviceaccount.com",
				wantURL: fmt.Sprintf(serviceAccountAllowedLocationsEndpoint, "test-sa@example.iam.gserviceaccount.com"),
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				cfg := NewServiceAccountConfigProvider(tt.saEmail, tt.ud)
				url, err := cfg.GetRegionalAccessBoundaryEndpoint(context.Background())
				if !errors.Is(err, tt.wantErrIs) {
					t.Errorf("GetRegionalAccessBoundaryEndpoint() error = %v, want %v", err, tt.wantErrIs)
					return
				}
				if url != tt.wantURL {
					t.Errorf("GetRegionalAccessBoundaryEndpoint() url = %q, wantURL %q", url, tt.wantURL)
				}
			})
		}
	})

	t.Run("GetUniverseDomain", func(t *testing.T) {
		tests := []struct {
			name    string
			inputUD string
			wantUD  string
		}{
			{
				name:    "Valid UD",
				inputUD: "example.com",
				wantUD:  "example.com",
			},
			{
				name:    "Empty UD defaults to googleapis.com",
				inputUD: "",
				wantUD:  internal.DefaultUniverseDomain,
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				cfg := NewServiceAccountConfigProvider("test-sa@example.com", tt.inputUD)
				gotUD, err := cfg.GetUniverseDomain(context.Background())
				if err != nil {
					t.Fatalf("GetUniverseDomain() unexpected error: %v", err)
				}
				if gotUD != tt.wantUD {
					t.Errorf("GetUniverseDomain() = %q, want %q", gotUD, tt.wantUD)
				}
			})
		}
	})
}

func TestGCEConfigProvider(t *testing.T) {
	defaultTestEmail := "test-sa@example.iam.gserviceaccount.com"
	defaultTestUD := "example.com"
	defaultExpectedEndpoint := fmt.Sprintf(serviceAccountAllowedLocationsEndpoint, defaultTestEmail)

	tests := []struct {
		name                    string
		setupServer             func(t *testing.T) http.HandlerFunc
		gceUDP                  *internal.ComputeUniverseDomainProvider
		expectedEndpoint        string
		expectedUD              string
		wantErrEndpoint         string
		wantErrEndpointIs       error
		wantErrUD               string
		skipServerConfiguration bool
	}{
		{
			name: "Success",
			setupServer: func(t *testing.T) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/computeMetadata/v1/instance/service-accounts/default/email":
						w.Write([]byte(defaultTestEmail))
					case "/computeMetadata/v1/universe/universe-domain":
						w.Write([]byte(defaultTestUD))
					default:
						http.NotFound(w, r)
					}
				}
			},
			expectedEndpoint: defaultExpectedEndpoint,
			expectedUD:       defaultTestUD,
		},
		{
			name: "Error fetching email",
			setupServer: func(t *testing.T) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/computeMetadata/v1/instance/service-accounts/default/email" {
						http.Error(w, "email error", http.StatusInternalServerError)
						return
					}
					if r.URL.Path == "/computeMetadata/v1/universe/universe-domain" {
						w.Write([]byte(defaultTestUD))
						return
					}
					http.NotFound(w, r)
				}
			},
			wantErrEndpoint: "regionalaccessboundary: GCE config: failed to get service account email",
			expectedUD:      defaultTestUD,
		},
		{
			name: "Error fetching universe domain",
			setupServer: func(t *testing.T) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/computeMetadata/v1/instance/service-accounts/default/email" {
						w.Write([]byte(defaultTestEmail))
						return
					}
					if r.URL.Path == "/computeMetadata/v1/universe/universe-domain" {
						http.Error(w, "ud error", http.StatusInternalServerError)
						return
					}
					http.NotFound(w, r)
				}
			},
			expectedEndpoint: defaultExpectedEndpoint,
			wantErrUD:        "regionalaccessboundary: GCE config: failed to get universe domain",
		},
		{
			name:                    "Nil ComputeUniverseDomainProvider",
			gceUDP:                  nil,
			wantErrEndpoint:         "regionalaccessboundary: GCEConfigProvider not properly initialized",
			wantErrUD:               "regionalaccessboundary: GCEConfigProvider not properly initialized",
			skipServerConfiguration: true,
		},
		{
			name: "ComputeUniverseDomainProvider with nil MetadataClient",
			gceUDP: &internal.ComputeUniverseDomainProvider{
				MetadataClient: nil,
			},
			wantErrEndpoint:         "regionalaccessboundary: GCEConfigProvider not properly initialized",
			wantErrUD:               "regionalaccessboundary: GCEConfigProvider not properly initialized",
			skipServerConfiguration: true,
		},
		{
			name: "Metadata server returns 404 for email",
			setupServer: func(t *testing.T) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/computeMetadata/v1/instance/service-accounts/default/email" {
						http.NotFound(w, r)
						return
					}
					if r.URL.Path == "/computeMetadata/v1/universe/universe-domain" {
						w.Write([]byte(defaultTestUD))
						return
					}
					http.NotFound(w, r)
				}
			},
			wantErrEndpointIs: ErrSkipRegionalAccessBoundary,
			expectedUD:        defaultTestUD,
		},
		{
			name: "Metadata server returns empty universe domain (defaults to googleapis.com)",
			setupServer: func(t *testing.T) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/computeMetadata/v1/instance/service-accounts/default/email":
						w.Write([]byte(defaultTestEmail))
					case "/computeMetadata/v1/universe/universe-domain":
						w.Write([]byte("")) // Empty UD
					default:
						http.NotFound(w, r)
					}
				}
			},
			expectedEndpoint: fmt.Sprintf(serviceAccountAllowedLocationsEndpoint, defaultTestEmail),
			expectedUD:       internal.DefaultUniverseDomain,
		},
		{
			name: "Metadata server returns whitespace-padded email",
			setupServer: func(t *testing.T) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/computeMetadata/v1/instance/service-accounts/default/email":
						w.Write([]byte("  " + defaultTestEmail + "\n"))
					case "/computeMetadata/v1/universe/universe-domain":
						w.Write([]byte(defaultTestUD))
					default:
						http.NotFound(w, r)
					}
				}
			},
			expectedEndpoint: defaultExpectedEndpoint,
			expectedUD:       defaultTestUD,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			var provider ConfigProvider
			var mdsRequestCount atomic.Int32

			if !tt.skipServerConfiguration {
				handler := tt.setupServer(t)
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					mdsRequestCount.Add(1)
					handler(w, r)
				}))
				defer server.Close()

				parsedURL, err := url.Parse(server.URL)
				if err != nil {
					t.Fatalf("Failed to parse server URL: %v", err)
				}
				t.Setenv("GCE_METADATA_HOST", parsedURL.Host)
				mdClient := metadata.NewClient(server.Client())
				udp := &internal.ComputeUniverseDomainProvider{
					MetadataClient: mdClient,
				}
				provider = NewGCEConfigProvider(udp, nil)
			} else {
				t.Setenv("GCE_METADATA_HOST", "")
				provider = NewGCEConfigProvider(tt.gceUDP, nil)
			}

			endpoint, err := provider.GetRegionalAccessBoundaryEndpoint(ctx)
			if tt.wantErrEndpointIs != nil {
				if !errors.Is(err, tt.wantErrEndpointIs) {
					t.Errorf("GetRegionalAccessBoundaryEndpoint() error = %v, want %v", err, tt.wantErrEndpointIs)
				}
				// Verify the permanent skip is cached and does not hit MDS again.
				countAfterFirst := mdsRequestCount.Load()
				if _, err2 := provider.GetRegionalAccessBoundaryEndpoint(ctx); !errors.Is(err2, tt.wantErrEndpointIs) {
					t.Errorf("second GetRegionalAccessBoundaryEndpoint() error = %v, want %v", err2, tt.wantErrEndpointIs)
				}
				if got := mdsRequestCount.Load(); got != countAfterFirst {
					t.Errorf("second GetRegionalAccessBoundaryEndpoint() made %d extra MDS requests, want 0", got-countAfterFirst)
				}
			} else if tt.wantErrEndpoint != "" {
				if err == nil {
					t.Errorf("GetRegionalAccessBoundaryEndpoint() error = nil, want  %q", tt.wantErrEndpoint)
				} else if !strings.Contains(err.Error(), tt.wantErrEndpoint) {
					t.Errorf("GetRegionalAccessBoundaryEndpoint() error = %q, want  %q", err.Error(), tt.wantErrEndpoint)
				}
			} else if err != nil {
				t.Errorf("GetRegionalAccessBoundaryEndpoint() unexpected error: %v", err)
			} else if endpoint != tt.expectedEndpoint {
				t.Errorf("GetRegionalAccessBoundaryEndpoint() = %q, want %q", endpoint, tt.expectedEndpoint)
			}

			ud, err := provider.GetUniverseDomain(ctx)
			if tt.wantErrUD != "" {
				if err == nil {
					t.Errorf("GetUniverseDomain() error = nil, wantErr substring %q", tt.wantErrUD)
				} else if !strings.Contains(err.Error(), tt.wantErrUD) {
					t.Errorf("GetUniverseDomain() error = %q, wantErr substring %q", err.Error(), tt.wantErrUD)
				}
			} else if err != nil {
				t.Errorf("GetUniverseDomain() unexpected error: %v", err)
			} else if ud != tt.expectedUD {
				t.Errorf("GetUniverseDomain() = %q, want %q", ud, tt.expectedUD)
			}
		})
	}
}

func TestGCEConfigProvider_CachesResults(t *testing.T) {
	const (
		saEmail = "test-sa@example.iam.gserviceaccount.com"
		wantUD  = "example.com"
	)
	wantEndpoint := fmt.Sprintf(serviceAccountAllowedLocationsEndpoint, saEmail)

	var requestCount atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount.Add(1)
		switch r.URL.Path {
		case "/computeMetadata/v1/instance/service-accounts/default/email":
			w.Write([]byte(saEmail))
		case "/computeMetadata/v1/universe/universe-domain":
			w.Write([]byte(wantUD))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	parsedURL, err := url.Parse(server.URL)
	if err != nil {
		t.Fatalf("url.Parse(): %v", err)
	}
	t.Setenv("GCE_METADATA_HOST", parsedURL.Host)
	mdClient := metadata.NewClient(server.Client())
	udp := &internal.ComputeUniverseDomainProvider{MetadataClient: mdClient}
	provider := NewGCEConfigProvider(udp, nil)

	for i := 0; i < 5; i++ {
		t.Run(fmt.Sprintf("call-%d", i+1), func(t *testing.T) {
			endpoint, err := provider.GetRegionalAccessBoundaryEndpoint(context.Background())
			if err != nil {
				t.Fatalf("GetRegionalAccessBoundaryEndpoint() error = %v, want nil", err)
			}
			if endpoint != wantEndpoint {
				t.Errorf("GetRegionalAccessBoundaryEndpoint() = %q, want %q", endpoint, wantEndpoint)
			}
			ud, err := provider.GetUniverseDomain(context.Background())
			if err != nil {
				t.Fatalf("GetUniverseDomain() error = %v, want nil", err)
			}
			if ud != wantUD {
				t.Errorf("GetUniverseDomain() = %q, want %q", ud, wantUD)
			}
			// The actual number of requests to the metadata server is 2 (one for email, one for UD).
			if m := requestCount.Load(); m != 2 {
				t.Errorf("expected metadata server to be called exactly 2 times, but was called %d times", m)
			}
		})
	}
}

func TestGCEConfigProvider_TransientFailure(t *testing.T) {
	var failMDS atomic.Bool
	failMDS.Store(true)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failMDS.Load() {
			http.Error(w, "metadata server down", http.StatusInternalServerError)
			return
		}
		switch r.URL.Path {
		case "/computeMetadata/v1/instance/service-accounts/default/email":
			w.Write([]byte("test-sa@example.iam.gserviceaccount.com"))
		case "/computeMetadata/v1/universe/universe-domain":
			w.Write([]byte("example.com"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	parsedURL, err := url.Parse(server.URL)
	if err != nil {
		t.Fatalf("url.Parse(): %v", err)
	}
	t.Setenv("GCE_METADATA_HOST", parsedURL.Host)
	mdClient := metadata.NewClient(server.Client())
	udp := &internal.ComputeUniverseDomainProvider{MetadataClient: mdClient}
	provider := NewGCEConfigProvider(udp, nil)

	ctx := context.Background()

	// First calls should fail while MDS is down.
	if _, err := provider.GetRegionalAccessBoundaryEndpoint(ctx); err == nil {
		t.Fatal("GetRegionalAccessBoundaryEndpoint() expected error on first call, got nil")
	}
	if _, err := provider.GetUniverseDomain(ctx); err == nil {
		t.Fatal("GetUniverseDomain() expected error on first call, got nil")
	}

	// Enable success for the next calls.
	failMDS.Store(false)

	// Subsequent calls should retry and succeed once MDS recovers.
	endpoint, err := provider.GetRegionalAccessBoundaryEndpoint(ctx)
	if err != nil {
		t.Fatalf("GetRegionalAccessBoundaryEndpoint() unexpected error on second call: %v", err)
	}
	want := fmt.Sprintf(serviceAccountAllowedLocationsEndpoint, "test-sa@example.iam.gserviceaccount.com")
	if endpoint != want {
		t.Errorf("GetRegionalAccessBoundaryEndpoint() = %q, want %q", endpoint, want)
	}

	ud, err := provider.GetUniverseDomain(ctx)
	if err != nil {
		t.Fatalf("GetUniverseDomain() unexpected error on second call: %v", err)
	}
	if ud != "example.com" {
		t.Errorf("GetUniverseDomain() = %q, want %q", ud, "example.com")
	}
}

func TestGCEConfigProvider_ConcurrentConflictingResponses(t *testing.T) {
	const validEmail = "test-sa@example.iam.gserviceaccount.com"
	wantEndpoint := fmt.Sprintf(serviceAccountAllowedLocationsEndpoint, validEmail)

	tests := []struct {
		name           string
		firstStatus    int
		firstBody      string
		secondStatus   int
		secondBody     string
		wantSkip       bool
		wantEndpoint   string
		wantLogPresent bool
	}{
		{
			name:         "valid email cached before 404 skips setting skipLookup",
			firstStatus:  http.StatusOK,
			firstBody:    validEmail,
			secondStatus: http.StatusNotFound,
			wantEndpoint: wantEndpoint,
		},
		{
			name:         "valid email cached before non-SA skips setting skipLookup",
			firstStatus:  http.StatusOK,
			firstBody:    validEmail,
			secondStatus: http.StatusOK,
			secondBody:   "principal://iam.googleapis.com/projects/123/subject/foo",
			wantEndpoint: wantEndpoint,
		},
		{
			name:           "404 cached before valid email skips setting saEmail",
			firstStatus:    http.StatusNotFound,
			secondStatus:   http.StatusOK,
			secondBody:     validEmail,
			wantSkip:       true,
			wantLogPresent: true,
		},
		{
			name:           "non-SA cached before valid email skips setting saEmail",
			firstStatus:    http.StatusOK,
			firstBody:      "principal://iam.googleapis.com/projects/123/subject/foo",
			secondStatus:   http.StatusOK,
			secondBody:     validEmail,
			wantSkip:       true,
			wantLogPresent: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var reqNum atomic.Int32
			bothInFlight := make(chan struct{})
			releaseSecond := make(chan struct{})

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := reqNum.Add(1)
				if n == 1 {
					// Wait until the second request is also in flight so both
					// pass the initial cache check concurrently.
					<-bothInFlight
					w.WriteHeader(tt.firstStatus)
					if tt.firstBody != "" {
						w.Write([]byte(tt.firstBody))
					}
					return
				}
				close(bothInFlight)
				<-releaseSecond
				w.WriteHeader(tt.secondStatus)
				if tt.secondBody != "" {
					w.Write([]byte(tt.secondBody))
				}
			}))
			defer server.Close()

			parsedURL, err := url.Parse(server.URL)
			if err != nil {
				t.Fatalf("url.Parse() error = %v", err)
			}
			t.Setenv("GCE_METADATA_HOST", parsedURL.Host)

			var logBuf bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
			udp := &internal.ComputeUniverseDomainProvider{MetadataClient: metadata.NewClient(server.Client())}
			provider := NewGCEConfigProvider(udp, logger)

			type result struct {
				endpoint string
				err      error
			}
			done := make(chan result, 2)
			for range 2 {
				go func() {
					ep, err := provider.GetRegionalAccessBoundaryEndpoint(context.Background())
					done <- result{ep, err}
				}()
			}

			// Wait for the first response to finish writing its cached state,
			// then release the second request.
			r1 := <-done
			close(releaseSecond)
			r2 := <-done

			for i, res := range []result{r1, r2} {
				if tt.wantSkip {
					if !errors.Is(res.err, ErrSkipRegionalAccessBoundary) {
						t.Errorf("caller %d error = %v, want %v", i+1, res.err, ErrSkipRegionalAccessBoundary)
					}
					if res.endpoint != "" {
						t.Errorf("caller %d endpoint = %q, want empty", i+1, res.endpoint)
					}
				} else {
					if res.err != nil {
						t.Errorf("caller %d unexpected error: %v", i+1, res.err)
					}
					if res.endpoint != tt.wantEndpoint {
						t.Errorf("caller %d endpoint = %q, want %q", i+1, res.endpoint, tt.wantEndpoint)
					}
				}
			}

			provider.saMu.Lock()
			gotSkip := provider.skipLookup
			gotEmail := provider.saEmail
			provider.saMu.Unlock()

			if gotSkip != tt.wantSkip {
				t.Errorf("skipLookup = %v, want %v", gotSkip, tt.wantSkip)
			}
			if tt.wantSkip && gotEmail != "" {
				t.Errorf("saEmail = %q, want empty when skipLookup is true", gotEmail)
			}
			if !tt.wantSkip && gotEmail != validEmail {
				t.Errorf("saEmail = %q, want %q", gotEmail, validEmail)
			}
			if gotLog := logBuf.Len() > 0; gotLog != tt.wantLogPresent {
				t.Errorf("log present = %v (%q), want %v", gotLog, logBuf.String(), tt.wantLogPresent)
			}
		})
	}
}

type mockConfigProvider struct {
	mu                      sync.Mutex
	endpointCallCount       int
	universeCallCount       int
	endpointToReturn        string
	endpointErrToReturn     error
	universeToReturn        string
	universeErrToReturn     error
	endpointCallCh          chan struct{}
	lastUniverseDeadline    time.Time
	lastUniverseHasDeadline bool
	lastEndpointDeadline    time.Time
	lastEndpointHasDeadline bool
}

func (m *mockConfigProvider) GetRegionalAccessBoundaryEndpoint(ctx context.Context) (string, error) {
	deadline, hasDeadline := ctx.Deadline()
	m.mu.Lock()
	m.endpointCallCount++
	m.lastEndpointDeadline = deadline
	m.lastEndpointHasDeadline = hasDeadline
	m.mu.Unlock()
	if m.endpointCallCh != nil {
		select {
		case m.endpointCallCh <- struct{}{}:
		default:
		}
	}
	return m.endpointToReturn, m.endpointErrToReturn
}

func (m *mockConfigProvider) GetUniverseDomain(ctx context.Context) (string, error) {
	deadline, hasDeadline := ctx.Deadline()
	m.mu.Lock()
	m.universeCallCount++
	m.lastUniverseDeadline = deadline
	m.lastUniverseHasDeadline = hasDeadline
	m.mu.Unlock()
	return m.universeToReturn, m.universeErrToReturn
}

func (m *mockConfigProvider) Reset() {
	m.mu.Lock()
	m.endpointCallCount = 0
	m.universeCallCount = 0
	m.mu.Unlock()
}

func (m *mockConfigProvider) GetEndpointCallCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.endpointCallCount
}

type mockTokenProvider struct {
	TokenToReturn *auth.Token
	ErrorToReturn error
}

func (m *mockTokenProvider) Token(ctx context.Context) (*auth.Token, error) {
	return m.TokenToReturn, m.ErrorToReturn
}

func TestDataProvider_Token(t *testing.T) {
	ctx := context.Background()
	baseToken := &auth.Token{
		Value: "base-token",
		Metadata: map[string]interface{}{
			"pre-existing-key": "pre-existing-value",
		},
	}
	baseProvider := &mockTokenProvider{TokenToReturn: baseToken}

	provider, err := NewProvider(http.DefaultClient, &mockConfigProvider{}, nil, baseProvider)
	if err != nil {
		t.Fatalf("NewProvider() failed: %v", err)
	}

	token, err := provider.Token(ctx)
	if err != nil {
		t.Fatalf("provider.Token() unexpected error: %v", err)
	}

	if token.Value != baseToken.Value {
		t.Errorf("provider.Token() value = %q, want %q", token.Value, baseToken.Value)
	}

	if p, ok := token.Metadata[ProviderKey]; !ok || p != provider {
		t.Errorf("provider.Token() metadata missing ProviderKey or incorrect provider reference")
	}

	// Assert that the original token metadata was not mutated.
	if _, ok := baseToken.Metadata[ProviderKey]; ok {
		t.Errorf("provider.Token() mutated the base token's metadata")
	}

	// Assert that existing metadata entries are preserved.
	if v, ok := token.Metadata["pre-existing-key"]; !ok || v != "pre-existing-value" {
		t.Errorf("provider.Token() did not preserve existing metadata entries")
	}

	// Assert that the returned metadata map is not the same map instance as baseToken.Metadata.
	token.Metadata["test_mutation"] = true
	if _, ok := baseToken.Metadata["test_mutation"]; ok {
		t.Errorf("provider.Token() returned a metadata map that shares state with the base token")
	}
}

func TestShouldSkipHost(t *testing.T) {
	tests := []struct {
		host string
		want bool
	}{
		{"iam.googleapis.com", true},
		{"iam.mtls.googleapis.com", true},
		{"iamcredentials.googleapis.com", true},
		{"iamcredentials.mtls.googleapis.com", true},
		{"oauth2.googleapis.com", true},
		{"oauth2.mtls.googleapis.com", true},
		{"sts.googleapis.com", true},
		{"sts.mtls.googleapis.com", true},
		{"IAMCredentials.GoogleAPIs.com", true},
		{"STS.MTLS.GOOGLEAPIS.COM", true},
		{"sts.googleapis.com.", true},
		{"rep.googleapis.com", true},
		{"us-central1.rep.googleapis.com", true},
		{"pubsub.us-central1.rep.sandbox.googleapis.com", true},
		{"pubsub.us-central1.rep.mtls.googleapis.com", true},
		{"pubsub.us-central1.rep.mtls.sandbox.googleapis.com", true},
		{"US-CENTRAL1.REP.GOOGLEAPIS.COM", true},
		{"pubsub.googleapis.com", false},
		{"pubsub.mtls.googleapis.com", false},
		{"myrep.googleapis.com", false},
		{"iam.googleapis.com.evil.com", false},
		{"", false},
	}
	for _, tt := range tests {
		name := tt.host
		if name == "" {
			name = "empty"
		}
		t.Run(name, func(t *testing.T) {
			if got := shouldSkipHost(tt.host); got != tt.want {
				t.Errorf("shouldSkipHost(%q) = %v, want %v", tt.host, got, tt.want)
			}
		})
	}
}

func TestDataProvider_GetHeaderValue(t *testing.T) {
	ctx := context.Background()

	t.Run("Skipped hosts", func(t *testing.T) {
		tests := []struct {
			name     string
			reqURL   string
			wantCall bool
		}{
			{"Standard Regional URL", "https://us-central1.rep.googleapis.com/v1/...", false},
			{"Regional Host Only", "us-central1.rep.googleapis.com", false},
			{"Regional with Port", "us-central1.rep.googleapis.com:443", false},
			{"Uppercase Regional URL", "https://US-CENTRAL1.REP.GOOGLEAPIS.COM/v1/...", false},
			{"Regional mTLS URL", "https://pubsub.us-central1.rep.mtls.googleapis.com/v1/...", false},
			{"Uppercase IAM URL", "https://IAM.googleapis.com/v1/...", false},
			{"IAM Credentials mTLS URL", "https://iamcredentials.mtls.googleapis.com/v1/...", false},
			{"STS trailing dot URL", "https://sts.googleapis.com./v1/token", false},
			{"Injected Query Param", "https://pubsub.googleapis.com/v1/...?tracking=rep.googleapis.com", true},
			{"Non-IAM mTLS URL", "https://pubsub.mtls.googleapis.com/v1/...", true},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				token := &auth.Token{Value: "base"}
				mockConfig := &mockConfigProvider{
					universeToReturn: internal.DefaultUniverseDomain,
					endpointCallCh:   make(chan struct{}, 1),
				}
				provider, _ := NewProvider(http.DefaultClient, mockConfig, nil, &mockTokenProvider{TokenToReturn: token})

				_ = provider.GetHeaderValue(ctx, tt.reqURL, token)

				if tt.wantCall {
					select {
					case <-mockConfig.endpointCallCh:
						// Success
					case <-time.After(1 * time.Second):
						t.Errorf("GetHeaderValue(%q) did not initiate fetch (want fetch)", tt.reqURL)
					}
				} else {
					provider.mu.RLock()
					fetching := provider.isFetching
					provider.mu.RUnlock()
					mockConfig.mu.Lock()
					uCalls := mockConfig.universeCallCount
					eCalls := mockConfig.endpointCallCount
					mockConfig.mu.Unlock()
					if fetching || uCalls > 0 || eCalls > 0 {
						t.Errorf("GetHeaderValue(%q) initiated fetch unexpectedly (isFetching=%v, universeCalls=%d, endpointCalls=%d)", tt.reqURL, fetching, uCalls, eCalls)
					}
				}
			})
		}
	})

	t.Run("Resolver scheme skip", func(t *testing.T) {
		tests := []struct {
			name     string
			reqURL   string
			wantCall bool
		}{
			{"DNS Resolver Scheme IAM", "dns:///iam.googleapis.com", false},
			{"DNS Resolver Scheme STS", "dns:///sts.googleapis.com", false},
			{"DNS Resolver Scheme Regional", "dns:///us-central1.rep.googleapis.com", false},
			{"DNS Resolver Scheme Global", "dns:///pubsub.googleapis.com", true},
			{"DNS Resolver Authority Regional", "dns://8.8.8.8/pubsub.us-central1.rep.googleapis.com:443", false},
			{"XDS Resolver Authority IAM", "xds://authority/iam.googleapis.com:443", false},
			{"DNS Resolver Authority Ignored For Global Target", "dns://iam.googleapis.com/pubsub.googleapis.com:443", true},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				token := &auth.Token{Value: "base"}
				mockConfig := &mockConfigProvider{
					universeToReturn: internal.DefaultUniverseDomain,
					endpointCallCh:   make(chan struct{}, 1),
				}
				provider, _ := NewProvider(http.DefaultClient, mockConfig, nil, &mockTokenProvider{TokenToReturn: token})

				_ = provider.GetHeaderValue(ctx, tt.reqURL, token)

				if tt.wantCall {
					select {
					case <-mockConfig.endpointCallCh:
						// Success
					case <-time.After(1 * time.Second):
						t.Errorf("GetHeaderValue(%q) did not initiate fetch (want fetch)", tt.reqURL)
					}
				} else {
					provider.mu.RLock()
					fetching := provider.isFetching
					provider.mu.RUnlock()
					mockConfig.mu.Lock()
					uCalls := mockConfig.universeCallCount
					eCalls := mockConfig.endpointCallCount
					mockConfig.mu.Unlock()
					if fetching || uCalls > 0 || eCalls > 0 {
						t.Errorf("GetHeaderValue(%q) initiated fetch unexpectedly (isFetching=%v, universeCalls=%d, endpointCalls=%d)", tt.reqURL, fetching, uCalls, eCalls)
					}
				}
			})
		}
	})

	t.Run("Async fetch success", func(t *testing.T) {
		var wg sync.WaitGroup
		wg.Add(1)

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer wg.Done()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			fmt.Fprintln(w, `{"locations": ["us-east1"], "encodedLocations": "0xABC"}`)
		}))
		defer server.Close()

		mockConfig := &mockConfigProvider{
			universeToReturn: internal.DefaultUniverseDomain,
			endpointToReturn: server.URL,
		}

		token := &auth.Token{Value: "base"}
		provider, _ := NewProvider(server.Client(), mockConfig, nil, &mockTokenProvider{TokenToReturn: token})

		val := provider.GetHeaderValue(ctx, "https://example.com/v1", token)
		if val != "" {
			t.Errorf("First call should return empty while fetching async")
		}

		wg.Wait() // Wait for server to receive request

		// Wait for background fetch to complete and populate cache.
		var val2 string
		deadline := time.Now().Add(1 * time.Second)
		for time.Now().Before(deadline) {
			val2 = provider.GetHeaderValue(ctx, "https://example.com/v1", token)
			if val2 != "" {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}

		if val2 == "" {
			t.Errorf("Second call did not return cached header within timeout")
		} else if val2 != "0xABC" {
			t.Errorf("Second call returned %q, expected %q", val2, "0xABC")
		}
	})

	t.Run("Endpoint_fetch_failure_sets_cooldown", func(t *testing.T) {
		configProvider := &mockConfigProvider{
			universeToReturn:    internal.DefaultUniverseDomain,
			endpointErrToReturn: errors.New("endpoint error"),
		}
		provider, err := NewProvider(http.DefaultClient, configProvider, nil, nil)
		if err != nil {
			t.Fatalf("NewProvider() unexpected error: %v", err)
		}

		// First call should trigger async fetch (which fails).
		val := provider.GetHeaderValue(context.Background(), "https://example.com", nil)
		if val != "" {
			t.Errorf("First call expected empty string, got %q", val)
		}

		// Wait for the async fetch to complete and set cooldown.
		// Since there is no direct channel to signal completion, we poll the cooldown status.
		deadline := time.Now().Add(1 * time.Second)
		cooldownSet := false
		for time.Now().Before(deadline) {
			provider.mu.Lock()
			if !provider.cooldownExpiry.IsZero() {
				cooldownSet = true
				provider.mu.Unlock()
				break
			}
			provider.mu.Unlock()
			time.Sleep(10 * time.Millisecond)
		}

		if !cooldownSet {
			t.Errorf("Cooldown expiry was not set after endpoint failure")
		}
	})
}

func TestGCEConfigProvider_NonGSAIdentity_BypassesLookup(t *testing.T) {
	ctx := context.Background()
	nonGSAEmail := "project.svc.id.goog"

	var mdsRequestCount atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mdsRequestCount.Add(1)
		switch r.URL.Path {
		case "/computeMetadata/v1/instance/service-accounts/default/email":
			w.Write([]byte(nonGSAEmail))
		case "/computeMetadata/v1/universe/universe-domain":
			w.Write([]byte("googleapis.com"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	parsedURL, err := url.Parse(server.URL)
	if err != nil {
		t.Fatalf("url.Parse(): %v", err)
	}
	t.Setenv("GCE_METADATA_HOST", parsedURL.Host)
	mdClient := metadata.NewClient(server.Client())
	udp := &internal.ComputeUniverseDomainProvider{MetadataClient: mdClient}

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{
		Level: slog.LevelDebug,
	}))

	gceConfig := NewGCEConfigProvider(udp, logger)

	// Fetch endpoint first time - should log and return error
	endpoint, err := gceConfig.GetRegionalAccessBoundaryEndpoint(ctx)
	if !errors.Is(err, ErrSkipRegionalAccessBoundary) {
		t.Fatalf("expected ErrSkipRegionalAccessBoundary, got %v", err)
	}
	if endpoint != "" {
		t.Errorf("expected empty endpoint, got %q", endpoint)
	}
	if m := mdsRequestCount.Load(); m != 1 {
		t.Errorf("first call MDS request count = %d, want 1", m)
	}

	// Verify that the debug log message was logged at DEBUG level
	logStr := logBuf.String()
	if !strings.Contains(logStr, `"level":"DEBUG"`) || !strings.Contains(logStr, "RAB lookup is skipped for this instance") {
		t.Errorf("expected DEBUG skip log, got:\n%s", logStr)
	}

	// Reset log buffer to check one-time logging
	logBuf.Reset()

	// Fetch endpoint second time - should silently return ErrSkipRegionalAccessBoundary without logging or calling MDS again
	endpoint2, err2 := gceConfig.GetRegionalAccessBoundaryEndpoint(ctx)
	if !errors.Is(err2, ErrSkipRegionalAccessBoundary) {
		t.Fatalf("second call: expected ErrSkipRegionalAccessBoundary, got %v", err2)
	}
	if endpoint2 != "" {
		t.Errorf("second call: expected empty endpoint, got %q", endpoint2)
	}
	if logBuf.Len() > 0 {
		t.Errorf("expected no log output on second call, got:\n%s", logBuf.String())
	}
	if m := mdsRequestCount.Load(); m != 1 {
		t.Errorf("second call MDS request count = %d, want 1 (no extra MDS call)", m)
	}
}

func TestDataProvider_GetHeaderValue_BypassesUnsupportedGCEIdentity(t *testing.T) {
	tests := []struct {
		name         string
		emailHandler func(w http.ResponseWriter, r *http.Request)
	}{
		{
			name: "non-GSA identity",
			emailHandler: func(w http.ResponseWriter, r *http.Request) {
				w.Write([]byte("project.svc.id.goog[ns/sa]"))
			},
		},
		{
			name: "missing default SA",
			emailHandler: func(w http.ResponseWriter, r *http.Request) {
				http.NotFound(w, r) // returns metadata.NotDefinedError
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			var mdsRequestCount atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mdsRequestCount.Add(1)
				switch r.URL.Path {
				case "/computeMetadata/v1/instance/service-accounts/default/email":
					tt.emailHandler(w, r)
				case "/computeMetadata/v1/universe/universe-domain":
					w.Write([]byte("googleapis.com"))
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()

			parsedURL, err := url.Parse(server.URL)
			if err != nil {
				t.Fatalf("url.Parse(): %v", err)
			}
			t.Setenv("GCE_METADATA_HOST", parsedURL.Host)
			mdClient := metadata.NewClient(server.Client())
			udp := &internal.ComputeUniverseDomainProvider{MetadataClient: mdClient}

			var logBuf bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{
				Level: slog.LevelDebug,
			}))

			gceConfig := NewGCEConfigProvider(udp, logger)
			token := &auth.Token{Value: "base-token"}
			provider, err := NewProvider(server.Client(), gceConfig, nil, &mockTokenProvider{TokenToReturn: token})
			if err != nil {
				t.Fatalf("NewProvider() failed: %v", err)
			}

			val := provider.GetHeaderValue(ctx, "https://example.com/v1", token)
			if val != "" {
				t.Errorf("First call expected empty header, got %q", val)
			}

			deadline := time.Now().Add(1 * time.Second)
			skipLookupSet := false
			for time.Now().Before(deadline) {
				provider.mu.RLock()
				if provider.skipLookup && !provider.isFetching {
					skipLookupSet = true
					provider.mu.RUnlock()
					break
				}
				provider.mu.RUnlock()
				time.Sleep(10 * time.Millisecond)
			}

			if !skipLookupSet {
				t.Fatalf("skipLookup was not set on DataProvider for %s", tt.name)
			}

			logStr := logBuf.String()
			if !strings.Contains(logStr, `"level":"DEBUG"`) || !strings.Contains(logStr, "RAB lookup is skipped for this instance") {
				t.Errorf("expected debug skip log, got:\n%s", logStr)
			}
			logBuf.Reset()

			if m := mdsRequestCount.Load(); m != 2 {
				t.Errorf("initial MDS request count = %d, want 2", m)
			}

			// Reset request count to check that no more calls are made to MDS.
			mdsRequestCount.Store(0)

			// Second and subsequent calls should immediately return empty string, bypassing all fetches.
			for i := 0; i < 5; i++ {
				val2 := provider.GetHeaderValue(ctx, "https://example.com/v1", token)
				if val2 != "" {
					t.Errorf("Call %d: expected empty header, got %q", i+2, val2)
				}
			}
			if _, err := gceConfig.GetRegionalAccessBoundaryEndpoint(ctx); !errors.Is(err, ErrSkipRegionalAccessBoundary) {
				t.Errorf("second GetRegionalAccessBoundaryEndpoint() error = %v, want %v", err, ErrSkipRegionalAccessBoundary)
			}
			if logBuf.Len() > 0 {
				t.Errorf("expected no log output on subsequent calls, got:\n%s", logBuf.String())
			}

			if m := mdsRequestCount.Load(); m > 0 {
				t.Errorf("expected zero MDS metadata calls during bypass, got %d", m)
			}
		})
	}
}

func TestDataProvider_GetHeaderValue_SkipLookupSuppressesRefetch(t *testing.T) {
	tests := []struct {
		name              string
		universe          string
		endpointErr       error
		wantEndpointCalls int
	}{
		{
			name:              "ErrSkipRegionalAccessBoundary",
			universe:          internal.DefaultUniverseDomain,
			endpointErr:       ErrSkipRegionalAccessBoundary,
			wantEndpointCalls: 1,
		},
		{
			name:              "non-default universe domain",
			universe:          "custom-universe.com",
			wantEndpointCalls: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			mockConfig := &mockConfigProvider{
				universeToReturn:    tt.universe,
				endpointErrToReturn: tt.endpointErr,
			}
			token := &auth.Token{Value: "base-token"}
			provider, err := NewProvider(http.DefaultClient, mockConfig, nil, &mockTokenProvider{TokenToReturn: token})
			if err != nil {
				t.Fatalf("NewProvider() failed: %v", err)
			}

			if got := provider.GetHeaderValue(ctx, "https://example.com/v1", token); got != "" {
				t.Errorf("first GetHeaderValue() = %q, want empty", got)
			}

			deadline := time.Now().Add(1 * time.Second)
			done := false
			for time.Now().Before(deadline) {
				provider.mu.RLock()
				if provider.skipLookup && !provider.isFetching {
					done = true
					provider.mu.RUnlock()
					break
				}
				provider.mu.RUnlock()
				time.Sleep(5 * time.Millisecond)
			}
			if !done {
				t.Fatal("timed out waiting for skipLookup && !isFetching")
			}

			for i := 0; i < 5; i++ {
				if got := provider.GetHeaderValue(ctx, "https://example.com/v1", token); got != "" {
					t.Errorf("call %d: GetHeaderValue() = %q, want empty", i+2, got)
				}
				provider.mu.RLock()
				fetching := provider.isFetching
				provider.mu.RUnlock()
				if fetching {
					t.Fatalf("call %d: GetHeaderValue() started a new fetch despite skipLookup", i+2)
				}
			}

			mockConfig.mu.Lock()
			gotUniverseCalls := mockConfig.universeCallCount
			gotEndpointCalls := mockConfig.endpointCallCount
			mockConfig.mu.Unlock()
			if gotUniverseCalls != 1 {
				t.Errorf("GetUniverseDomain call count = %d, want 1", gotUniverseCalls)
			}
			if gotEndpointCalls != tt.wantEndpointCalls {
				t.Errorf("GetRegionalAccessBoundaryEndpoint call count = %d, want %d", gotEndpointCalls, tt.wantEndpointCalls)
			}
		})
	}
}

func TestDataProvider_FetchAsync_UniverseDomainGate(t *testing.T) {
	tests := []struct {
		name         string
		universe     string
		universeErr  error
		wantSkip     bool
		wantCooldown bool
	}{
		{
			name:     "non-default universe permanently skips lookup",
			universe: "custom-universe.com",
			wantSkip: true,
		},
		{
			name:     "empty universe permanently skips lookup",
			universe: "",
			wantSkip: true,
		},
		{
			name:         "universe domain error sets cooldown",
			universeErr:  errors.New("mds unavailable"),
			wantCooldown: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockConfig := &mockConfigProvider{
				universeToReturn:    tt.universe,
				universeErrToReturn: tt.universeErr,
				endpointCallCh:      make(chan struct{}, 1),
			}
			var logBuf bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
			token := &auth.Token{Value: "base-token"}
			provider, err := NewProvider(http.DefaultClient, mockConfig, logger, &mockTokenProvider{TokenToReturn: token})
			if err != nil {
				t.Fatalf("NewProvider() failed: %v", err)
			}

			provider.fetchAsync(context.Background(), token)

			select {
			case <-mockConfig.endpointCallCh:
				t.Error("fetchAsync requested the lookup endpoint without a confirmed default universe")
			default:
			}

			provider.mu.RLock()
			gotSkip := provider.skipLookup
			gotCooldown := !provider.cooldownExpiry.IsZero()
			provider.mu.RUnlock()
			if gotSkip != tt.wantSkip {
				t.Errorf("skipLookup = %v, want %v", gotSkip, tt.wantSkip)
			}
			if gotCooldown != tt.wantCooldown {
				t.Errorf("cooldown set = %v, want %v", gotCooldown, tt.wantCooldown)
			}
			if tt.wantSkip {
				logStr := logBuf.String()
				if !strings.Contains(logStr, `"level":"DEBUG"`) || !strings.Contains(logStr, "RAB lookup is skipped for non-default universe domain") {
					t.Errorf("expected debug skip log, got:\n%s", logStr)
				}
			}
		})
	}
}

func TestDataProvider_GetHeaderValue_CachedDataSkipsUniverseDomainLookup(t *testing.T) {
	mockConfig := &mockConfigProvider{universeToReturn: internal.DefaultUniverseDomain}
	token := &auth.Token{Value: "base-token"}
	provider, err := NewProvider(http.DefaultClient, mockConfig, nil, &mockTokenProvider{TokenToReturn: token})
	if err != nil {
		t.Fatalf("NewProvider() failed: %v", err)
	}
	provider.handleFetchSuccess(internal.NewRegionalAccessBoundaryData([]string{"us-central1"}, "0xABC"))

	for i := 0; i < 3; i++ {
		if got := provider.GetHeaderValue(context.Background(), "https://example.com/v1", token); got != "0xABC" {
			t.Errorf("GetHeaderValue() = %q, want %q", got, "0xABC")
		}
	}

	mockConfig.mu.Lock()
	calls := mockConfig.universeCallCount
	mockConfig.mu.Unlock()
	if calls != 0 {
		t.Errorf("GetUniverseDomain called %d times on the request path, want 0", calls)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestDataProvider_FetchAsync_SetsTimeoutDeadline(t *testing.T) {
	mockConfig := &mockConfigProvider{
		universeToReturn:    internal.DefaultUniverseDomain,
		endpointErrToReturn: ErrSkipRegionalAccessBoundary,
	}
	token := &auth.Token{Value: "base-token"}
	provider, err := NewProvider(http.DefaultClient, mockConfig, nil, &mockTokenProvider{TokenToReturn: token})
	if err != nil {
		t.Fatalf("NewProvider() failed: %v", err)
	}

	before := time.Now()
	provider.fetchAsync(context.Background(), token)
	after := time.Now()

	mockConfig.mu.Lock()
	uHas, uDeadline := mockConfig.lastUniverseHasDeadline, mockConfig.lastUniverseDeadline
	eHas, eDeadline := mockConfig.lastEndpointHasDeadline, mockConfig.lastEndpointDeadline
	mockConfig.mu.Unlock()

	for _, tc := range []struct {
		name     string
		has      bool
		deadline time.Time
	}{
		{"GetUniverseDomain", uHas, uDeadline},
		{"GetRegionalAccessBoundaryEndpoint", eHas, eDeadline},
	} {
		if !tc.has {
			t.Errorf("%s did not receive a context deadline", tc.name)
			continue
		}
		if tc.deadline.Before(before.Add(fetchTimeout-time.Second)) || tc.deadline.After(after.Add(fetchTimeout+time.Second)) {
			t.Errorf("%s deadline = %v, want within [%v, %v]", tc.name, tc.deadline, before.Add(fetchTimeout-time.Second), after.Add(fetchTimeout+time.Second))
		}
	}
}

func TestDataProvider_FetchAsync_FailureLogsAtDebugLevel(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "forbidden", http.StatusForbidden)
	}))
	defer server.Close()

	tests := []struct {
		name        string
		config      *mockConfigProvider
		wantLogText string
	}{
		{
			name: "universe domain error",
			config: &mockConfigProvider{
				universeErrToReturn: errors.New("mds error"),
			},
			wantLogText: "error getting universe domain",
		},
		{
			name: "endpoint error",
			config: &mockConfigProvider{
				universeToReturn:    internal.DefaultUniverseDomain,
				endpointErrToReturn: errors.New("endpoint error"),
			},
			wantLogText: "error getting the lookup endpoint",
		},
		{
			name: "http fetch error",
			config: &mockConfigProvider{
				universeToReturn: internal.DefaultUniverseDomain,
				endpointToReturn: server.URL,
			},
			wantLogText: "async fetch failed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logBuf bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
			token := &auth.Token{Value: "base-token"}
			provider, err := NewProvider(server.Client(), tt.config, logger, &mockTokenProvider{TokenToReturn: token})
			if err != nil {
				t.Fatalf("NewProvider() failed: %v", err)
			}

			provider.fetchAsync(context.Background(), token)

			logStr := logBuf.String()
			if !strings.Contains(logStr, `"level":"DEBUG"`) || !strings.Contains(logStr, tt.wantLogText) {
				t.Errorf("log output = %q, want DEBUG log containing %q", logStr, tt.wantLogText)
			}
			if strings.Contains(logStr, `"level":"WARN"`) || strings.Contains(logStr, `"level":"ERROR"`) {
				t.Errorf("log output contained non-DEBUG level:\n%s", logStr)
			}
		})
	}
}

func TestDataProvider_FetchAsync_ServiceAccountEmptyUniverseDefaultsToGDU(t *testing.T) {
	const saEmail = "test-sa@example.iam.gserviceaccount.com"
	wantURL := fmt.Sprintf(serviceAccountAllowedLocationsEndpoint, saEmail)

	var gotURL string
	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			gotURL = r.URL.String()
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"locations":["us-central1"],"encodedLocations":"0xABC"}`)),
			}, nil
		}),
	}

	cfg := NewServiceAccountConfigProvider(saEmail, "")
	token := &auth.Token{Value: "base-token"}
	provider, err := NewProvider(client, cfg, nil, &mockTokenProvider{TokenToReturn: token})
	if err != nil {
		t.Fatalf("NewProvider() failed: %v", err)
	}

	provider.fetchAsync(context.Background(), token)

	if gotURL != wantURL {
		t.Errorf("lookup request URL = %q, want %q", gotURL, wantURL)
	}
	if got := provider.GetHeaderValue(context.Background(), "https://pubsub.googleapis.com/v1", token); got != "0xABC" {
		t.Errorf("GetHeaderValue() = %q, want %q", got, "0xABC")
	}
}

func TestServiceAccountEmailRegexp(t *testing.T) {
	tests := []struct {
		email string
		want  bool
	}{
		{"test-sa@my-project.iam.gserviceaccount.com", true},
		{"123456-compute@developer.gserviceaccount.com", true},
		{"my-project.example.com@appspot.gserviceaccount.com", true},
		{"Test-SA@My-Project.IAM.GServiceAccount.COM", true},
		{"user@example.com", false},
		{"user@gmail.com", false},
		{"principal://iam.googleapis.com/projects/123/locations/global/workloadIdentityPools/pool/subject/user@example.com", false},
		{"principal://iam.googleapis.com/projects/123/locations/global/workloadIdentityPools/pool/subject/sa@proj.iam.gserviceaccount.com", false},
		{"project.svc.id.goog", false},
		{"project.svc.id.goog[ns/sa]", false},
		{"sa@project.iam.gserviceaccount.com.evil.com", false},
		{"bad/path@proj.iam.gserviceaccount.com", false},
		{"sa@proj.iam.gserviceaccount.com?foo=bar", false},
		{"sa@proj.iam.gserviceaccount.com#frag", false},
		{"sa with space@proj.iam.gserviceaccount.com", false},
		{"sa\n@proj.iam.gserviceaccount.com", false},
		{"sa@-bad.iam.gserviceaccount.com", false},
		{"sa@proj..iam.gserviceaccount.com", false},
		{"", false},
	}
	for _, tt := range tests {
		name := tt.email
		if name == "" {
			name = "empty"
		}
		t.Run(name, func(t *testing.T) {
			if got := serviceAccountEmailRegexp.MatchString(tt.email); got != tt.want {
				t.Errorf("serviceAccountEmailRegexp.MatchString(%q) = %v, want %v", tt.email, got, tt.want)
			}
		})
	}
}
