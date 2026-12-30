// Copyright 2024 Google LLC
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

package httptransport

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"cloud.google.com/go/auth"
	"cloud.google.com/go/auth/internal"
)

func TestAuthTransport_GetClientUniverseDomain(t *testing.T) {
	nonDefault := "example.com"
	nonDefault2 := "other-example.com"
	tests := []struct {
		name                 string
		clientUniverseDomain string
		envUniverseDomain    string
		want                 string
	}{
		{
			name:                 "default",
			clientUniverseDomain: "",
			want:                 internal.DefaultUniverseDomain,
		},
		{
			name:                 "client option",
			clientUniverseDomain: nonDefault,
			want:                 nonDefault,
		},
		{
			name:                 "env var",
			clientUniverseDomain: "",
			envUniverseDomain:    nonDefault2,
			want:                 nonDefault2,
		},
		{
			name:                 "client option and env var",
			clientUniverseDomain: nonDefault,
			envUniverseDomain:    nonDefault2,
			want:                 nonDefault,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.envUniverseDomain != "" {
				t.Setenv(internal.UniverseDomainEnvVar, tt.envUniverseDomain)
			}
			at := &authTransport{clientUniverseDomain: tt.clientUniverseDomain}
			got := at.getClientUniverseDomain()
			if got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

type countingTP struct {
	calls    int
	metadata map[string]any
}

func (tp *countingTP) Token(context.Context) (*auth.Token, error) {
	tp.calls++
	return &auth.Token{
		Value:    "fake-token",
		Metadata: tp.metadata,
	}, nil
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestAuthTransport_RoundTrip_ValidatesUniverseDomainBeforeToken(t *testing.T) {
	tests := []struct {
		name                 string
		clientUniverseDomain string
		envUniverseDomain    string
		credUniverseDomain   string
		tokenMetadata        map[string]any
		skipValidation       bool
		wantErr              bool
		wantTokenCalls       int
	}{
		{
			name:                 "mismatch via client option fails before Token",
			clientUniverseDomain: "example.com",
			credUniverseDomain:   "",
			wantErr:              true,
			wantTokenCalls:       0,
		},
		{
			name:               "mismatch via env var fails before Token",
			envUniverseDomain:  "example.com",
			credUniverseDomain: "",
			wantErr:            true,
			wantTokenCalls:     0,
		},
		{
			name:                 "compute-metadata mismatch fails before Token",
			clientUniverseDomain: "example.com",
			credUniverseDomain:   internal.DefaultUniverseDomain,
			tokenMetadata:        map[string]any{"auth.google.tokenSource": "compute-metadata"},
			wantErr:              true,
			wantTokenCalls:       0,
		},
		{
			name:                 "compute-metadata matching universe calls Token",
			clientUniverseDomain: "example.com",
			credUniverseDomain:   "example.com",
			tokenMetadata:        map[string]any{"auth.google.tokenSource": "compute-metadata"},
			wantErr:              false,
			wantTokenCalls:       1,
		},
		{
			name:                 "matching non-default universe calls Token",
			clientUniverseDomain: "example.com",
			credUniverseDomain:   "example.com",
			wantErr:              false,
			wantTokenCalls:       1,
		},
		{
			name:                 "skip validation calls Token on mismatch",
			clientUniverseDomain: "example.com",
			credUniverseDomain:   "",
			skipValidation:       true,
			wantErr:              false,
			wantTokenCalls:       1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(internal.UniverseDomainEnvVar, tt.envUniverseDomain)
			tp := &countingTP{metadata: tt.tokenMetadata}
			var udp auth.CredentialsPropertyProvider
			if tt.credUniverseDomain != "" {
				udp = internal.StaticCredentialsProperty(tt.credUniverseDomain)
			}
			var baseCalls int
			at := &authTransport{
				creds: auth.NewCredentials(&auth.CredentialsOptions{
					TokenProvider:          tp,
					UniverseDomainProvider: udp,
				}),
				base: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					baseCalls++
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(strings.NewReader("")),
						Request:    req,
					}, nil
				}),
				clientUniverseDomain:         tt.clientUniverseDomain,
				skipUniverseDomainValidation: tt.skipValidation,
			}
			req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://example.com", nil)
			if err != nil {
				t.Fatalf("http.NewRequestWithContext() = %v", err)
			}
			resp, err := at.RoundTrip(req)
			if resp != nil && resp.Body != nil {
				resp.Body.Close()
			}
			if (err != nil) != tt.wantErr {
				t.Fatalf("RoundTrip() error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr && !strings.Contains(err.Error(), "does not match the universe domain") {
				t.Errorf("RoundTrip() error = %q, want universe domain mismatch error", err.Error())
			}
			if tp.calls != tt.wantTokenCalls {
				t.Errorf("Token() called %d times, want %d", tp.calls, tt.wantTokenCalls)
			}
			if baseCalls != tt.wantTokenCalls {
				t.Errorf("base.RoundTrip() called %d times, want %d", baseCalls, tt.wantTokenCalls)
			}
		})
	}
}
