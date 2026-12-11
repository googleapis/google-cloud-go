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
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"cloud.google.com/go/auth"
	"cloud.google.com/go/auth/credentials/externalaccount"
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

type spyTokenProvider struct {
	calls atomic.Int32
	tok   *auth.Token
	err   error
}

func (s *spyTokenProvider) Token(context.Context) (*auth.Token, error) {
	s.calls.Add(1)
	if s.err != nil {
		return nil, s.err
	}
	return s.tok, nil
}

type staticSubjectTokenProvider string

func (s staticSubjectTokenProvider) SubjectToken(context.Context, *externalaccount.RequestOptions) (string, error) {
	return string(s), nil
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestAuthTransport_ValidateUniverseDomainBeforeToken(t *testing.T) {
	t.Run("static creds mismatch fails before Token", func(t *testing.T) {
		tp := &spyTokenProvider{tok: &auth.Token{Value: "tok"}}
		creds := auth.NewCredentials(&auth.CredentialsOptions{
			TokenProvider:          tp,
			UniverseDomainProvider: internal.StaticCredentialsProperty(internal.DefaultUniverseDomain),
		})
		at := &authTransport{
			creds:                creds,
			clientUniverseDomain: "apis-tpclp.goog",
			base: roundTripFunc(func(*http.Request) (*http.Response, error) {
				t.Fatal("base RoundTrip should not be called on universe mismatch")
				return nil, nil
			}),
		}
		req, err := http.NewRequest(http.MethodGet, "https://storage.apis-tpclp.goog/", nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := at.RoundTrip(req); err == nil || !strings.Contains(err.Error(), "does not match") {
			t.Fatalf("RoundTrip() err = %v, want universe mismatch error", err)
		}
		if got := tp.calls.Load(); got != 0 {
			t.Errorf("Token() called %d times, want 0", got)
		}
	})

	t.Run("externalaccount creds with env var mismatch fails before STS exchange", func(t *testing.T) {
		t.Setenv(internal.UniverseDomainEnvVar, "apis-tpclp.goog")
		var stsCalls atomic.Int32
		stsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			stsCalls.Add(1)
			http.Error(w, "unexpected STS request", http.StatusInternalServerError)
		}))
		defer stsSrv.Close()

		creds, err := externalaccount.NewCredentials(&externalaccount.Options{
			Audience:             "//iam.googleapis.com/projects/123/locations/global/workloadIdentityPools/p/providers/pr",
			SubjectTokenType:     "urn:ietf:params:oauth:token-type:jwt",
			TokenURL:             stsSrv.URL,
			SubjectTokenProvider: staticSubjectTokenProvider("secret-subject-token"),
		})
		if err != nil {
			t.Fatalf("externalaccount.NewCredentials() = %v", err)
		}

		at := &authTransport{
			creds: creds,
			base: roundTripFunc(func(*http.Request) (*http.Response, error) {
				t.Fatal("base RoundTrip should not be called on universe mismatch")
				return nil, nil
			}),
		}
		req, err := http.NewRequest(http.MethodGet, "https://storage.apis-tpclp.goog/", nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := at.RoundTrip(req); err == nil || !strings.Contains(err.Error(), "does not match") {
			t.Fatalf("RoundTrip() err = %v, want universe mismatch error", err)
		}
		if got := stsCalls.Load(); got != 0 {
			t.Errorf("STS server called %d times, want 0", got)
		}
	})

	t.Run("skipUniverseDomainValidation still skips check", func(t *testing.T) {
		tp := &spyTokenProvider{tok: &auth.Token{Value: "tok"}}
		creds := auth.NewCredentials(&auth.CredentialsOptions{
			TokenProvider:          tp,
			UniverseDomainProvider: internal.StaticCredentialsProperty(internal.DefaultUniverseDomain),
		})
		at := &authTransport{
			creds:                        creds,
			clientUniverseDomain:         "apis-tpclp.goog",
			skipUniverseDomainValidation: true,
			base: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
			}),
		}
		req, err := http.NewRequest(http.MethodGet, "https://storage.apis-tpclp.goog/", nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := at.RoundTrip(req); err != nil {
			t.Fatalf("RoundTrip() = %v, want nil", err)
		}
		if got := tp.calls.Load(); got != 1 {
			t.Errorf("Token() called %d times, want 1", got)
		}
	})

	t.Run("compute-metadata skips dynamic universe domain lookup", func(t *testing.T) {
		var udCalls atomic.Int32
		tp := &spyTokenProvider{
			tok: &auth.Token{
				Value:    "mds-tok",
				Metadata: map[string]interface{}{"auth.google.tokenSource": "compute-metadata"},
			},
		}
		creds := auth.NewCredentials(&auth.CredentialsOptions{
			TokenProvider: tp,
			UniverseDomainProvider: auth.CredentialsPropertyFunc(func(context.Context) (string, error) {
				udCalls.Add(1)
				return "", errors.New("MDS universe endpoint unavailable")
			}),
		})
		at := &authTransport{
			creds:                creds,
			clientUniverseDomain: "apis-tpclp.goog",
			base: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
			}),
		}
		req, err := http.NewRequest(http.MethodGet, "https://storage.apis-tpclp.goog/", nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := at.RoundTrip(req); err != nil {
			t.Fatalf("RoundTrip() = %v, want nil", err)
		}
		if got := udCalls.Load(); got != 0 {
			t.Errorf("UniverseDomainProvider called %d times, want 0", got)
		}
	})
}
