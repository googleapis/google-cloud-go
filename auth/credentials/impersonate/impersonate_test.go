// Copyright 2023 Google LLC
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

package impersonate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/auth"
	"cloud.google.com/go/auth/httptransport"
	"cloud.google.com/go/auth/internal"
	"github.com/google/go-cmp/cmp"
)

func TestNewCredentials_serviceAccount(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name               string
		config             CredentialsOptions
		wantErr            error
		wantUniverseDomain string
	}{
		{
			name:    "missing targetPrincipal",
			wantErr: errMissingTargetPrincipal,
		},
		{
			name: "missing scopes",
			config: CredentialsOptions{
				TargetPrincipal: "foo@project-id.iam.gserviceaccount.com",
			},
			wantErr: errMissingScopes,
		},
		{
			name: "lifetime over max",
			config: CredentialsOptions{
				TargetPrincipal: "foo@project-id.iam.gserviceaccount.com",
				Scopes:          []string{"scope"},
				Lifetime:        13 * time.Hour,
			},
			wantErr: errLifetimeOverMax,
		},
		{
			name: "works",
			config: CredentialsOptions{
				TargetPrincipal: "foo@project-id.iam.gserviceaccount.com",
				Scopes:          []string{"scope"},
			},
			wantErr:            nil,
			wantUniverseDomain: "googleapis.com",
		},
		{
			name: "universe domain from options with custom client",
			config: CredentialsOptions{
				TargetPrincipal: "foo@project-id.iam.gserviceaccount.com",
				Scopes:          []string{"scope"},
				UniverseDomain:  "example.com",
			},
			wantErr:            nil,
			wantUniverseDomain: "example.com",
		},
		{
			name: "universe domain from options and credentials",
			config: CredentialsOptions{
				TargetPrincipal: "foo@project-id.iam.gserviceaccount.com",
				Scopes:          []string{"scope"},
				UniverseDomain:  "NOT.example.com",
				Credentials:     staticCredentials("example.com"),
			},
			wantErr:            nil,
			wantUniverseDomain: "example.com", // From creds, not CredentialsOptions.UniverseDomain
		},
		{
			name: "universe domain from credentials",
			config: CredentialsOptions{
				TargetPrincipal: "foo@project-id.iam.gserviceaccount.com",
				Scopes:          []string{"scope"},
				Credentials:     staticCredentials("example.com"),
			},
			wantErr:            nil,
			wantUniverseDomain: "example.com",
		},
	}

	for _, tt := range tests {
		name := tt.name
		t.Run(name, func(t *testing.T) {
			saTok := "sa-token"
			client := &http.Client{
				Transport: RoundTripFn(func(req *http.Request) *http.Response {
					defer req.Body.Close()
					b, err := io.ReadAll(req.Body)
					if err != nil {
						t.Error(err)
					}
					var r generateAccessTokenRequest
					if err := json.Unmarshal(b, &r); err != nil {
						t.Error(err)
					}
					if !cmp.Equal(r.Scope, tt.config.Scopes) {
						t.Errorf("got %v, want %v", r.Scope, tt.config.Scopes)
					}
					if !strings.Contains(req.URL.Path, tt.config.TargetPrincipal) {
						t.Errorf("got %q, want %q", req.URL.Path, tt.config.TargetPrincipal)
					}
					if wantHost := "iamcredentials." + tt.wantUniverseDomain; req.URL.Hostname() != wantHost {
						t.Errorf("got %q, want %q", req.URL.Hostname(), wantHost)
					}
					if !strings.Contains(req.URL.Path, "generateAccessToken") {
						t.Fatal("path must contain 'generateAccessToken'")
					}

					resp := generateAccessTokenResponse{
						AccessToken: saTok,
						ExpireTime:  time.Now().Format(time.RFC3339),
					}
					b, err = json.Marshal(&resp)
					if err != nil {
						t.Fatalf("unable to marshal response: %v", err)
					}
					return &http.Response{
						StatusCode: 200,
						Body:       io.NopCloser(bytes.NewReader(b)),
						Header:     http.Header{},
					}
				}),
			}
			if tt.config.Credentials == nil {
				tt.config.Client = client
			}
			creds, err := NewCredentials(&tt.config)
			if err != nil {
				if err != tt.wantErr {
					t.Fatalf("err: %v", err)
				}
			} else if tt.wantErr != nil {
				t.Fatalf("got nil error, want %v", tt.wantErr)
			} else if tt.config.Credentials != nil {
				// config.Credentials is invalid for Token request, just assert universe domain.
				if got, err := creds.UniverseDomain(ctx); err != nil {
					t.Fatalf("UniverseDomain() = %v", err)
				} else if got != tt.wantUniverseDomain {
					t.Errorf("got %q, want %q", got, tt.wantUniverseDomain)
				}
			} else {
				tok, err := creds.Token(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if tok.Value != saTok {
					t.Errorf("got %q, want %q", tok.Value, saTok)
				}
				if got, err := creds.UniverseDomain(ctx); err != nil {
					t.Fatalf("UniverseDomain() = %v", err)
				} else if got != tt.wantUniverseDomain {
					t.Errorf("got %q, want %q", got, tt.wantUniverseDomain)
				}
			}
		})
	}
}

func TestNewCredentials_CustomHTTPTransportClient_UniverseDomain(t *testing.T) {
	ctx := t.Context()
	const (
		universeDomain  = "example.com"
		bearerToken     = "base-token"
		saTok           = "impersonated-sa-token"
		targetPrincipal = "target@project-id.iam.gserviceaccount.com"
	)

	baseCreds := auth.NewCredentials(&auth.CredentialsOptions{
		TokenProvider:          staticTokenProvider(bearerToken),
		UniverseDomainProvider: internal.StaticCredentialsProperty(universeDomain),
	})

	var gotHost, gotAuth string
	customClient, err := httptransport.NewClient(&httptransport.Options{
		Credentials:      baseCreds,
		UniverseDomain:   universeDomain,
		DisableTelemetry: true,
		BaseRoundTripper: RoundTripFn(func(req *http.Request) *http.Response {
			gotHost = req.URL.Hostname()
			gotAuth = req.Header.Get("Authorization")
			resp := generateAccessTokenResponse{
				AccessToken: saTok,
				ExpireTime:  time.Now().Add(time.Hour).Format(time.RFC3339),
			}
			b, err := json.Marshal(&resp)
			if err != nil {
				t.Fatalf("unable to marshal response: %v", err)
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(bytes.NewReader(b)),
				Header:     http.Header{},
			}
		}),
	})
	if err != nil {
		t.Fatalf("httptransport.NewClient() = %v", err)
	}

	creds, err := NewCredentials(&CredentialsOptions{
		TargetPrincipal: targetPrincipal,
		Scopes:          []string{defaultScope},
		Client:          customClient,
		UniverseDomain:  universeDomain,
	})
	if err != nil {
		t.Fatalf("NewCredentials() = %v", err)
	}

	tok, err := creds.Token(ctx)
	if err != nil {
		t.Fatalf("creds.Token() = %v", err)
	}
	if tok.Value != saTok {
		t.Errorf("tok.Value = %q, want %q", tok.Value, saTok)
	}
	if wantHost := "iamcredentials." + universeDomain; gotHost != wantHost {
		t.Errorf("request hostname = %q, want %q", gotHost, wantHost)
	}
	if wantAuth := "Bearer " + bearerToken; gotAuth != wantAuth {
		t.Errorf("Authorization header = %q, want %q", gotAuth, wantAuth)
	}
	gotUD, err := creds.UniverseDomain(ctx)
	if err != nil {
		t.Fatalf("creds.UniverseDomain() = %v", err)
	}
	if gotUD != universeDomain {
		t.Errorf("creds.UniverseDomain() = %q, want %q", gotUD, universeDomain)
	}
}

func TestNewCredentials_UniverseDomainValidation(t *testing.T) {
	errMetadata := errors.New("metadata server unavailable")
	tests := []struct {
		name               string
		useCustomClient    bool
		hasCreds           bool
		sourceUDP          auth.CredentialsPropertyProvider
		optsUniverseDomain string
		envUniverseDomain  string
		wantUniverseDomain string
		wantHost           string
		wantTokenErr       bool
		wantErrIs          error
	}{
		{
			name:               "custom client and creds matching",
			useCustomClient:    true,
			hasCreds:           true,
			sourceUDP:          internal.StaticCredentialsProperty("example.com"),
			optsUniverseDomain: "example.com",
			wantUniverseDomain: "example.com",
			wantHost:           "iamcredentials.example.com",
		},
		{
			name:               "custom client and creds with empty option",
			useCustomClient:    true,
			hasCreds:           true,
			sourceUDP:          internal.StaticCredentialsProperty("example.com"),
			wantUniverseDomain: "example.com",
			wantHost:           "iamcredentials.example.com",
		},
		{
			name:               "custom client and creds mismatch non-GDU vs GDU",
			useCustomClient:    true,
			hasCreds:           true,
			sourceUDP:          internal.StaticCredentialsProperty("example.com"),
			optsUniverseDomain: "googleapis.com",
			wantUniverseDomain: "example.com",
			wantTokenErr:       true,
		},
		{
			name:               "custom client and creds mismatch non-GDU vs other non-GDU",
			useCustomClient:    true,
			hasCreds:           true,
			sourceUDP:          internal.StaticCredentialsProperty("example.com"),
			optsUniverseDomain: "other.example.com",
			wantUniverseDomain: "example.com",
			wantTokenErr:       true,
		},
		{
			name:               "custom client and default GDU creds mismatch vs non-GDU",
			useCustomClient:    true,
			hasCreds:           true,
			optsUniverseDomain: "example.com",
			wantUniverseDomain: "googleapis.com",
			wantTokenErr:       true,
		},
		{
			name:               "default client and creds mismatch",
			hasCreds:           true,
			sourceUDP:          internal.StaticCredentialsProperty("example.com"),
			optsUniverseDomain: "other.example.com",
			wantUniverseDomain: "example.com",
			wantTokenErr:       true,
		},
		{
			name:            "custom client and creds universe domain error",
			useCustomClient: true,
			hasCreds:        true,
			sourceUDP: auth.CredentialsPropertyFunc(func(context.Context) (string, error) {
				return "", errMetadata
			}),
			optsUniverseDomain: "example.com",
			wantTokenErr:       true,
			wantErrIs:          errMetadata,
		},
		{
			name:               "custom client without creds ignores env var",
			useCustomClient:    true,
			envUniverseDomain:  "example.com",
			wantUniverseDomain: "googleapis.com",
			wantHost:           "iamcredentials.googleapis.com",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(internal.UniverseDomainEnvVar, tc.envUniverseDomain)
			ctx := t.Context()
			var (
				httpCalled bool
				gotHost    string
			)
			opts := &CredentialsOptions{
				TargetPrincipal: "foo@project-id.iam.gserviceaccount.com",
				Scopes:          []string{"scope"},
				UniverseDomain:  tc.optsUniverseDomain,
			}
			if tc.useCustomClient {
				opts.Client = &http.Client{
					Transport: RoundTripFn(func(req *http.Request) *http.Response {
						httpCalled = true
						gotHost = req.URL.Hostname()
						resp := generateAccessTokenResponse{
							AccessToken: "sa-token",
							ExpireTime:  time.Now().Add(time.Hour).Format(time.RFC3339),
						}
						b, err := json.Marshal(&resp)
						if err != nil {
							t.Fatalf("unable to marshal response: %v", err)
						}
						return &http.Response{
							StatusCode: http.StatusOK,
							Body:       io.NopCloser(bytes.NewReader(b)),
							Header:     http.Header{},
						}
					}),
				}
			}
			spy := &spyTokenProvider{}
			if tc.hasCreds {
				opts.Credentials = auth.NewCredentials(&auth.CredentialsOptions{
					TokenProvider:          spy,
					UniverseDomainProvider: tc.sourceUDP,
				})
			}

			creds, err := NewCredentials(opts)
			if err != nil {
				t.Fatalf("NewCredentials() = %v", err)
			}
			if tc.wantUniverseDomain != "" {
				gotUD, err := creds.UniverseDomain(ctx)
				if err != nil {
					t.Fatalf("creds.UniverseDomain() = %v", err)
				}
				if gotUD != tc.wantUniverseDomain {
					t.Errorf("creds.UniverseDomain() = %q, want %q", gotUD, tc.wantUniverseDomain)
				}
			}

			_, err = creds.Token(ctx)
			if tc.wantTokenErr {
				if err == nil {
					t.Fatal("creds.Token() = nil, want error")
				}
				if tc.wantErrIs != nil && !errors.Is(err, tc.wantErrIs) {
					t.Errorf("creds.Token() = %v, want errors.Is(%v)", err, tc.wantErrIs)
				}
				if spy.called {
					t.Error("base Credentials.Token() was called, want no call on error")
				}
				if httpCalled {
					t.Error("HTTP request was sent, want no request on error")
				}
				return
			}
			if err != nil {
				t.Fatalf("creds.Token() = %v", err)
			}
			if gotHost != tc.wantHost {
				t.Errorf("request hostname = %q, want %q", gotHost, tc.wantHost)
			}
		})
	}
}

type RoundTripFn func(req *http.Request) *http.Response

func (f RoundTripFn) RoundTrip(req *http.Request) (*http.Response, error) { return f(req), nil }

func staticCredentials(universeDomain string) *auth.Credentials {
	return auth.NewCredentials(&auth.CredentialsOptions{
		TokenProvider:          staticTokenProvider("base credentials Token should never be called"),
		UniverseDomainProvider: internal.StaticCredentialsProperty(universeDomain),
	})
}

type staticTokenProvider string

func (s staticTokenProvider) Token(context.Context) (*auth.Token, error) {
	return &auth.Token{Value: string(s)}, nil
}

type spyTokenProvider struct {
	called bool
}

func (s *spyTokenProvider) Token(context.Context) (*auth.Token, error) {
	s.called = true
	return &auth.Token{Value: "base-token"}, nil
}
