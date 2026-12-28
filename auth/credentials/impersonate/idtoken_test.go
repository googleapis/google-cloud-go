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
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/auth"
	"cloud.google.com/go/auth/credentials/internal/impersonate"
	"cloud.google.com/go/auth/httptransport"
	"cloud.google.com/go/auth/internal"
	"cloud.google.com/go/auth/internal/jwt"
)

func TestNewIDTokenCredentials(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name               string
		config             IDTokenOptions
		wantErr            bool
		wantUniverseDomain string
	}{
		{
			name: "missing aud",
			config: IDTokenOptions{
				TargetPrincipal: "foo@project-id.iam.gserviceaccount.com",
			},
			wantErr: true,
		},
		{
			name: "missing targetPrincipal",
			config: IDTokenOptions{
				Audience: "http://example.com/",
			},
			wantErr: true,
		},
		{
			name: "works",
			config: IDTokenOptions{
				Audience:        "http://example.com/",
				TargetPrincipal: "foo@project-id.iam.gserviceaccount.com",
			},
			wantUniverseDomain: "googleapis.com",
		},
		{
			name: "universe domain from options with custom client",
			config: IDTokenOptions{
				Audience:        "http://example.com/",
				TargetPrincipal: "foo@project-id.iam.gserviceaccount.com",
				UniverseDomain:  "example.com",
			},
			wantUniverseDomain: "example.com",
		},
		{
			name: "universe domain from options and credentials",
			config: IDTokenOptions{
				Audience:        "http://example.com/",
				TargetPrincipal: "foo@project-id.iam.gserviceaccount.com",
				UniverseDomain:  "NOT.example.com",
				Credentials:     staticCredentials("example.com"),
			},
			wantUniverseDomain: "example.com", // From creds, not IDTokenOptions.UniverseDomain
		},
		{
			name: "universe domain from credentials",
			config: IDTokenOptions{
				Audience:        "http://example.com/",
				TargetPrincipal: "foo@project-id.iam.gserviceaccount.com",
				Credentials:     staticCredentials("example.com"),
			},
			wantUniverseDomain: "example.com",
		},
	}

	const wantExp = 1893456000
	idTok := newTestIDToken(t, "http://example.com/", wantExp)

	for _, tt := range tests {
		name := tt.name
		t.Run(name, func(t *testing.T) {
			client := &http.Client{
				Transport: RoundTripFn(func(req *http.Request) *http.Response {
					defer req.Body.Close()
					b, err := io.ReadAll(req.Body)
					if err != nil {
						t.Error(err)
					}
					var r impersonate.GenerateIDTokenRequest
					if err := json.Unmarshal(b, &r); err != nil {
						t.Error(err)
					}
					if r.Audience != tt.config.Audience {
						t.Errorf("got %q, want %q", r.Audience, tt.config.Audience)
					}
					if !strings.Contains(req.URL.Path, tt.config.TargetPrincipal) {
						t.Errorf("got %q, want %q", req.URL.Path, tt.config.TargetPrincipal)
					}
					if wantHost := "iamcredentials." + tt.wantUniverseDomain; req.URL.Hostname() != wantHost {
						t.Errorf("got %q, want %q", req.URL.Hostname(), wantHost)
					}
					if !strings.Contains(req.URL.Path, "generateIdToken") {
						t.Error("path must contain 'generateIdToken'")
					}

					resp := impersonate.GenerateIDTokenResponse{
						Token: idTok,
					}
					b, err = json.Marshal(&resp)
					if err != nil {
						t.Fatalf("unable to marshal response: %v", err)
					}
					return &http.Response{
						StatusCode: 200,
						Body:       io.NopCloser(bytes.NewReader(b)),
						Header:     make(http.Header),
					}
				}),
			}
			if tt.config.Credentials == nil {
				tt.config.Client = client
			}
			creds, err := NewIDTokenCredentials(&tt.config)
			if err != nil {
				if !tt.wantErr {
					t.Errorf("err: %v", err)
				}
				return
			}
			if tt.wantErr {
				t.Fatal("got nil error, want error")
			}
			// Static config.Credentials is invalid for Token request, skip.
			if tt.config.Credentials == nil {
				tok, err := creds.Token(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if tok.Value != idTok {
					t.Errorf("got %q, want %q", tok.Value, idTok)
				}
				if want := time.Unix(wantExp, 0); !tok.Expiry.Equal(want) {
					t.Errorf("tok.Expiry = %v, want %v", tok.Expiry, want)
				}
			}
			if got, err := creds.UniverseDomain(ctx); err != nil {
				t.Fatalf("UniverseDomain() = %v", err)
			} else if got != tt.wantUniverseDomain {
				t.Errorf("got %q, want %q", got, tt.wantUniverseDomain)
			}
		})
	}
}

func TestNewIDTokenCredentials_CustomHTTPTransportClient_UniverseDomain(t *testing.T) {
	ctx := t.Context()
	const (
		universeDomain  = "example.com"
		bearerToken     = "base-token"
		targetPrincipal = "target@project-id.iam.gserviceaccount.com"
		audience        = "https://example.com/"
		wantExp         = 1893456000
	)
	idTok := newTestIDToken(t, audience, wantExp)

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
			resp := impersonate.GenerateIDTokenResponse{
				Token: idTok,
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

	creds, err := NewIDTokenCredentials(&IDTokenOptions{
		Audience:        audience,
		TargetPrincipal: targetPrincipal,
		Client:          customClient,
		UniverseDomain:  universeDomain,
	})
	if err != nil {
		t.Fatalf("NewIDTokenCredentials() = %v", err)
	}

	tok, err := creds.Token(ctx)
	if err != nil {
		t.Fatalf("creds.Token() = %v", err)
	}
	if tok.Value != idTok {
		t.Errorf("tok.Value = %q, want %q", tok.Value, idTok)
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

func TestNewIDTokenCredentials_UniverseDomainValidation(t *testing.T) {
	const (
		audience = "https://example.com/"
		wantExp  = 1893456000
	)
	idTok := newTestIDToken(t, audience, wantExp)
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
			opts := &IDTokenOptions{
				Audience:        audience,
				TargetPrincipal: "foo@project-id.iam.gserviceaccount.com",
				UniverseDomain:  tc.optsUniverseDomain,
			}
			if tc.useCustomClient {
				opts.Client = &http.Client{
					Transport: RoundTripFn(func(req *http.Request) *http.Response {
						httpCalled = true
						gotHost = req.URL.Hostname()
						resp := impersonate.GenerateIDTokenResponse{
							Token: idTok,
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

			creds, err := NewIDTokenCredentials(opts)
			if err != nil {
				t.Fatalf("NewIDTokenCredentials() = %v", err)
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

func newTestIDToken(t *testing.T, audience string, exp int64) string {
	t.Helper()
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	idTok, err := jwt.EncodeJWS(
		&jwt.Header{Algorithm: jwt.HeaderAlgRSA256, Type: jwt.HeaderType},
		&jwt.Claims{Iss: "example.com", Aud: audience, Iat: exp - 3600, Exp: exp},
		privateKey,
	)
	if err != nil {
		t.Fatal(err)
	}
	return idTok
}
