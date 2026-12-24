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

package idtoken

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/auth"
	"cloud.google.com/go/auth/credentials"
	"cloud.google.com/go/auth/credentials/internal/impersonate"
	"cloud.google.com/go/auth/internal"
	"cloud.google.com/go/auth/internal/credsfile"
)

func TestNewCredentials_Validate(t *testing.T) {
	tests := []struct {
		name    string
		opts    *Options
		wantErr error
	}{
		{
			name:    "missing opts",
			wantErr: errMissingOpts,
		},
		{
			name:    "missing audience",
			opts:    &Options{},
			wantErr: errMissingAudience,
		},
		{
			name: "both credentials",
			opts: &Options{
				Audience:        "aud",
				CredentialsFile: "creds.json",
				CredentialsJSON: []byte{0, 1},
			},
			wantErr: errBothFileAndJSON,
		},
	}
	for _, tt := range tests {
		name := tt.name
		t.Run(name, func(t *testing.T) {
			err := tt.opts.validate()
			if err == nil {
				t.Fatalf("error expected: %s", tt.wantErr)
			}
			if err != tt.wantErr {
				t.Errorf("got %v, want %v", err, tt.wantErr)
			}
		})
	}
}

func TestNewCredentials_ServiceAccount(t *testing.T) {
	ctx := context.Background()
	wantTok, _ := createRS256JWT(t)
	b, err := os.ReadFile("../../internal/testdata/sa.json")
	if err != nil {
		t.Fatal(err)
	}
	f, err := credsfile.ParseServiceAccount(b)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(fmt.Sprintf(`{"id_token": "%s"}`, wantTok)))
	}))
	defer ts.Close()
	f.TokenURL = ts.URL
	b, err = json.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}

	creds, err := NewCredentials(&Options{
		Audience:        "aud",
		CredentialsJSON: b,
		CustomClaims: map[string]any{
			"foo": "bar",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	tok, err := creds.Token(ctx)
	if err != nil {
		t.Fatalf("tp.Token() = %v", err)
	}
	if tok.Value != wantTok {
		t.Errorf("got %q, want %q", tok.Value, wantTok)
	}
	if wantExp := time.Unix(expiry, 0); !tok.Expiry.Equal(wantExp) {
		t.Errorf("tok.Expiry = %v, want %v", tok.Expiry, wantExp)
	}
	if got, _ := creds.UniverseDomain(ctx); got != internal.DefaultUniverseDomain {
		t.Errorf("got %q, want %q", got, internal.DefaultUniverseDomain)
	}
}

func TestNewCredentials_ServiceAccount_UniverseDomain(t *testing.T) {
	wantAudience := "aud"
	wantClientEmail := "gopher@fake_project.iam.gserviceaccount.com"
	wantUniverseDomain := "example.com"
	wantTok, _ := createRS256JWT(t)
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
			if r.Audience != wantAudience {
				t.Errorf("got %q, want %q", r.Audience, wantAudience)
			}
			if r.IncludeEmail {
				t.Errorf("got %t, want %t", r.IncludeEmail, false)
			}
			if !strings.Contains(req.URL.Path, wantClientEmail) {
				t.Errorf("got %q, want %q", req.URL.Path, wantClientEmail)
			}
			if !strings.Contains(req.URL.Hostname(), wantUniverseDomain) {
				t.Errorf("got %q, want %q", req.URL.Hostname(), wantUniverseDomain)
			}
			if !strings.Contains(req.URL.Path, "generateIdToken") {
				t.Fatal("path must contain 'generateIdToken'")
			}

			resp := impersonate.GenerateIDTokenResponse{
				Token: wantTok,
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

	ctx := context.Background()
	creds, err := NewCredentials(&Options{
		Audience:        wantAudience,
		CredentialsFile: "../../internal/testdata/sa_universe_domain.json",
		Client:          client,
		UniverseDomain:  wantUniverseDomain,
	})
	if err != nil {
		t.Fatal(err)
	}
	tok, err := creds.Token(ctx)
	if err != nil {
		t.Fatalf("tp.Token() = %v", err)
	}
	if tok.Value != wantTok {
		t.Errorf("got %q, want %q", tok.Value, wantTok)
	}
	if wantExp := time.Unix(expiry, 0); !tok.Expiry.Equal(wantExp) {
		t.Errorf("tok.Expiry = %v, want %v", tok.Expiry, wantExp)
	}
	if got, _ := creds.UniverseDomain(ctx); got != wantUniverseDomain {
		t.Errorf("got %q, want %q", got, wantUniverseDomain)
	}
}

func TestNewCredentials_ServiceAccount_UniverseDomain_NoClient(t *testing.T) {
	wantUniverseDomain := "example.com"
	ctx := context.Background()
	creds, err := NewCredentials(&Options{
		Audience:        "aud",
		CredentialsFile: "../../internal/testdata/sa_universe_domain.json",
		UniverseDomain:  wantUniverseDomain,
	})
	if err != nil {
		t.Fatal(err)
	}
	// To test client creation and usage without a mock client, we must expect a failed token request.
	_, err = creds.Token(ctx)
	if err == nil {
		t.Fatal("token call to example.com did not fail")
	}
	// Assert that the failed token request targeted the universe domain.
	if !strings.Contains(err.Error(), wantUniverseDomain) {
		t.Errorf("got %q, want %q", err.Error(), wantUniverseDomain)
	}
	if got, _ := creds.UniverseDomain(ctx); got != wantUniverseDomain {
		t.Errorf("got %q, want %q", got, wantUniverseDomain)
	}
}

type mockTransport struct {
	handler http.HandlerFunc
}

func (m mockTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	rw := httptest.NewRecorder()
	m.handler(rw, r)
	return rw.Result(), nil
}

func TestNewCredentials_ImpersonatedAndExternal(t *testing.T) {
	tests := []struct {
		name string
		adc  string
		file string
	}{
		{
			name: "ADC external account",
			adc:  "../../internal/testdata/exaccount_url.json",
		},
		{
			name: "CredentialsFile impersonated service account",
			file: "../../internal/testdata/imp.json",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			wantTok, _ := createRS256JWT(t)
			client := internal.DefaultClient()
			client.Transport = mockTransport{
				handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if strings.Contains(r.URL.Path, "generateAccessToken") {
						t.Errorf("unexpected call to generateAccessToken")
					}
					w.Write([]byte(fmt.Sprintf(`{"token": %q}`, wantTok)))
				}),
			}

			opts := &Options{
				Audience: "aud",
				CustomClaims: map[string]any{
					"foo": "bar",
				},
				Client: client,
				Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
			}
			if tt.file != "" {
				opts.CredentialsFile = tt.file
			} else if tt.adc != "" {
				t.Setenv(credsfile.GoogleAppCredsEnvVar, tt.adc)
			} else {
				t.Fatal("test fixture must have adc or file")
			}

			creds, err := NewCredentials(opts)
			if err != nil {
				t.Fatal(err)
			}
			tok, err := creds.Token(context.Background())
			if err != nil {
				t.Fatalf("tp.Token() = %v", err)
			}
			if tok.Value != wantTok {
				t.Errorf("got %q, want %q", tok.Value, wantTok)
			}
			if wantExp := time.Unix(expiry, 0); !tok.Expiry.Equal(wantExp) {
				t.Errorf("tok.Expiry = %v, want %v", tok.Expiry, wantExp)
			}
			// Assertions for JSON and UniverseDomain propagation
			if len(creds.JSON()) == 0 {
				t.Error("expected non-empty JSON from credentials")
			}
			ud, err := creds.UniverseDomain(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if ud != internal.DefaultUniverseDomain {
				t.Errorf("got %q, want %q", ud, internal.DefaultUniverseDomain)
			}
		})
	}
}

func TestNewCredentials_TypeValidation(t *testing.T) {
	tests := []struct {
		name       string
		credType   credentials.CredType
		json       []byte // Use raw JSON to test NewCredentialsFromJSON
		file       string // For NewCredentialsFromFile
		wantErr    bool
		wantErrMsg string // Expected substring in the error message
	}{
		{
			name:     "ServiceAccount_FromFile_Success",
			credType: credentials.ServiceAccount,
			file:     "../../internal/testdata/sa.json",
			wantErr:  false,
		},
		{
			name:       "ServiceAccount_FromFile_Mismatch",
			credType:   credentials.ServiceAccount,
			file:       "../../internal/testdata/user.json",
			wantErr:    true,
			wantErrMsg: `credentials: expected type "service_account", found "authorized_user"`,
		},
		{
			name:       "UserCredentials_FromJSON_Unsupported",
			credType:   credentials.AuthorizedUser,
			json:       readTestFile(t, "../../internal/testdata/user.json"),
			wantErr:    true,
			wantErrMsg: "idtoken: unsupported credentials type: authorized_user",
		},
		{
			name:       "UserCredentials_FromJSON_Mismatch",
			credType:   credentials.AuthorizedUser,
			json:       readTestFile(t, "../../internal/testdata/sa.json"),
			wantErr:    true,
			wantErrMsg: `credentials: expected type "authorized_user", found "service_account"`,
		},
		{
			name:       "Error_NonExistentFile",
			credType:   credentials.ServiceAccount,
			file:       "nonexistent.json",
			wantErr:    true,
			wantErrMsg: "no such file or directory",
		},
		{
			name:       "Error_MalformedJSON",
			credType:   credentials.ServiceAccount,
			json:       []byte(`{"type": "service_account",}`), // Invalid JSON with trailing comma
			wantErr:    true,
			wantErrMsg: "invalid character",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var err error
			opts := &Options{Audience: "aud"}
			if tt.file != "" {
				_, err = NewCredentialsFromFile(tt.credType, tt.file, opts)
			} else {
				_, err = NewCredentialsFromJSON(tt.credType, tt.json, opts)
			}

			if (err != nil) != tt.wantErr {
				t.Errorf("test %q: got error %v, want error %v", tt.name, err, tt.wantErr)
			}
			if tt.wantErr && tt.wantErrMsg != "" && !strings.Contains(err.Error(), tt.wantErrMsg) {
				t.Errorf("test %q: got error message %q, want error message containing %q", tt.name, err.Error(), tt.wantErrMsg)
			}
		})
	}
}

func readTestFile(t *testing.T, filename string) []byte {
	t.Helper()
	b, err := os.ReadFile(filename)
	if err != nil {
		t.Fatalf("os.ReadFile(%q) = %v", filename, err)
	}
	return b
}

func TestNewCredentials_UserCredentials_ADC_Unsupported(t *testing.T) {
	t.Setenv(credsfile.GoogleAppCredsEnvVar, "../../internal/testdata/user.json")
	opts := &Options{
		Audience: "aud",
	}
	_, err := NewCredentials(opts)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	wantErrMsg := "idtoken: unsupported credentials type: authorized_user"
	if !strings.Contains(err.Error(), wantErrMsg) {
		t.Errorf("got error message %q, want error message containing %q", err.Error(), wantErrMsg)
	}
}

func TestNewCredentials_ServiceAccount_CustomClient(t *testing.T) {
	ctx := context.Background()
	wantTok, _ := createRS256JWT(t)
	b := readTestFile(t, "../../internal/testdata/sa.json")
	f, err := credsfile.ParseServiceAccount(b)
	if err != nil {
		t.Fatal(err)
	}
	f.TokenURL = "https://oauth2.example.invalid/token"
	b, err = json.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}

	var customClientCalled bool
	client := &http.Client{
		Transport: RoundTripFn(func(req *http.Request) *http.Response {
			customClientCalled = true
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(fmt.Sprintf(`{"id_token": %q}`, wantTok))),
			}
		}),
	}

	creds, err := NewCredentials(&Options{
		Audience:        "aud",
		CredentialsJSON: b,
		Client:          client,
	})
	if err != nil {
		t.Fatal(err)
	}
	tok, err := creds.Token(ctx)
	if err != nil {
		t.Fatalf("creds.Token() = %v", err)
	}
	if !customClientCalled {
		t.Error("expected custom HTTP client to be used for 2LO token exchange")
	}
	if tok.Value != wantTok {
		t.Errorf("got %q, want %q", tok.Value, wantTok)
	}
}

func TestNewCredentials_NoClient_AuthenticatesIAMRequests(t *testing.T) {
	t.Setenv("GOOGLE_API_USE_CLIENT_CERTIFICATE", "false")
	wantTok, _ := createRS256JWT(t)
	var gotAuthHeader string
	var gotHost string
	var gotSTSHost string
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/v1/token") {
			gotSTSHost = r.Host
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"access_token":"sts-access-token","token_type":"Bearer","expires_in":3600}`))
			return
		}
		if strings.Contains(r.URL.Path, "generateIdToken") {
			gotAuthHeader = r.Header.Get("Authorization")
			gotHost = r.Host
			if !strings.HasPrefix(gotAuthHeader, "Bearer ") || len(gotAuthHeader) <= len("Bearer ") {
				w.WriteHeader(http.StatusUnauthorized)
				w.Write([]byte(`{"error":{"code":401,"message":"missing bearer token"}}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(fmt.Sprintf(`{"token": %q}`, wantTok)))
			return
		}
		http.NotFound(w, r)
	}))
	defer ts.Close()

	// Route default HTTP transport traffic to the local TLS test server so
	// NewCredentials runs with opts.Client == nil end-to-end.
	origTransport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = origTransport })
	dialer := &net.Dialer{}
	tr := ts.Client().Transport.(*http.Transport).Clone()
	tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return dialer.DialContext(ctx, network, ts.Listener.Addr().String())
	}
	http.DefaultTransport = tr

	tokenFile := filepath.Join(t.TempDir(), "subject-token")
	if err := os.WriteFile(tokenFile, []byte("subject-token-value"), 0600); err != nil {
		t.Fatal(err)
	}
	extAccountJSON, err := json.Marshal(map[string]any{
		"type":                              "external_account",
		"audience":                          "//iam.googleapis.com/projects/123/locations/global/workloadIdentityPools/pool/providers/provider",
		"subject_token_type":                "urn:ietf:params:oauth:token-type:jwt",
		"token_url":                         "https://sts.googleapis.com/v1/token",
		"service_account_impersonation_url": "https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/target@fake_project.iam.gserviceaccount.com:generateAccessToken",
		"credential_source": map[string]any{
			"file": tokenFile,
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	extAccountTPCJSON, err := json.Marshal(map[string]any{
		"type":                              "external_account",
		"audience":                          "//iam.googleapis.com/projects/123/locations/global/workloadIdentityPools/pool/providers/provider",
		"subject_token_type":                "urn:ietf:params:oauth:token-type:jwt",
		"service_account_impersonation_url": "https://iamcredentials.example.com/v1/projects/-/serviceAccounts/target@fake_project.iam.gserviceaccount.com:generateAccessToken",
		"universe_domain":                   "example.com",
		"credential_source": map[string]any{
			"file": tokenFile,
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name           string
		credType       credentials.CredType
		useFromJSON    bool
		credsJSON      []byte
		universeDomain string
		wantHost       string
		wantSTSHost    string
		wantAuthExact  string
	}{
		{
			name:      "impersonated_service_account",
			credsJSON: readTestFile(t, "../../internal/testdata/imp.json"),
			wantHost:  "iamcredentials.googleapis.com",
		},
		{
			name:          "external_account",
			credsJSON:     extAccountJSON,
			wantHost:      "iamcredentials.googleapis.com",
			wantSTSHost:   "sts.googleapis.com",
			wantAuthExact: "Bearer sts-access-token",
		},
		{
			name:           "non_gdu_external_account_default_token_url",
			credsJSON:      extAccountTPCJSON,
			universeDomain: "example.com",
			wantHost:       "iamcredentials.example.com",
			wantSTSHost:    "sts.example.com",
			wantAuthExact:  "Bearer sts-access-token",
		},
		{
			name:           "non_gdu_external_account_default_token_url_from_json",
			credType:       credentials.ExternalAccount,
			useFromJSON:    true,
			credsJSON:      extAccountTPCJSON,
			universeDomain: "example.com",
			wantHost:       "iamcredentials.example.com",
			wantSTSHost:    "sts.example.com",
			wantAuthExact:  "Bearer sts-access-token",
		},
		{
			name:           "non_gdu_service_account",
			credsJSON:      readTestFile(t, "../../internal/testdata/sa_universe_domain.json"),
			universeDomain: "example.com",
			wantHost:       "iamcredentials.example.com",
		},
		{
			name:           "non_gdu_service_account_from_json",
			credType:       credentials.ServiceAccount,
			useFromJSON:    true,
			credsJSON:      readTestFile(t, "../../internal/testdata/sa_universe_domain.json"),
			universeDomain: "example.com",
			wantHost:       "iamcredentials.example.com",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotAuthHeader = ""
			gotHost = ""
			gotSTSHost = ""

			var creds *auth.Credentials
			var err error
			if tc.useFromJSON {
				creds, err = NewCredentialsFromJSON(tc.credType, tc.credsJSON, &Options{
					Audience:       "aud",
					UniverseDomain: tc.universeDomain,
				})
			} else {
				creds, err = NewCredentials(&Options{
					Audience:        "aud",
					CredentialsJSON: tc.credsJSON,
					UniverseDomain:  tc.universeDomain,
				})
			}
			if err != nil {
				t.Fatalf("NewCredentials() = %v", err)
			}
			tok, err := creds.Token(context.Background())
			if err != nil {
				t.Fatalf("creds.Token() = %v", err)
			}
			if tok.Value != wantTok {
				t.Errorf("got token %q, want %q", tok.Value, wantTok)
			}
			if gotHost != tc.wantHost {
				t.Errorf("got host %q, want %q", gotHost, tc.wantHost)
			}
			if tc.wantSTSHost != "" && gotSTSHost != tc.wantSTSHost {
				t.Errorf("got STS host %q, want %q", gotSTSHost, tc.wantSTSHost)
			}
			if tc.wantAuthExact != "" && gotAuthHeader != tc.wantAuthExact {
				t.Errorf("got Authorization %q, want %q", gotAuthHeader, tc.wantAuthExact)
			}
		})
	}
}

func TestNewCredentials_MissingFileReturnsError(t *testing.T) {
	t.Run("CredentialsFile", func(t *testing.T) {
		_, err := NewCredentials(&Options{
			Audience:        "aud",
			CredentialsFile: "/nonexistent/path/creds.json",
		})
		if err == nil {
			t.Fatal("NewCredentials() = nil error, want file read error")
		}
		if !os.IsNotExist(err) {
			t.Errorf("NewCredentials() err = %v, want os.ErrNotExist", err)
		}
	})
	t.Run("GOOGLE_APPLICATION_CREDENTIALS", func(t *testing.T) {
		t.Setenv(credsfile.GoogleAppCredsEnvVar, "/nonexistent/path/adc.json")
		_, err := NewCredentials(&Options{
			Audience: "aud",
		})
		if err == nil {
			t.Fatal("NewCredentials() = nil error, want file read error")
		}
		if !os.IsNotExist(err) {
			t.Errorf("NewCredentials() err = %v, want os.ErrNotExist", err)
		}
	})
}

func TestNewCredentials_UniverseDomainMismatch(t *testing.T) {
	saGDU := readTestFile(t, "../../internal/testdata/sa.json")
	saTPC := readTestFile(t, "../../internal/testdata/sa_universe_domain.json")
	impGDU := readTestFile(t, "../../internal/testdata/imp.json")
	extGDU := readTestFile(t, "../../internal/testdata/exaccount_url.json")

	tests := []struct {
		name     string
		credType credentials.CredType
		json     []byte
		optsUD   string
	}{
		{
			name:     "GDU SA with TPC Options.UniverseDomain",
			credType: credentials.ServiceAccount,
			json:     saGDU,
			optsUD:   "example.com",
		},
		{
			name:     "TPC SA with GDU Options.UniverseDomain",
			credType: credentials.ServiceAccount,
			json:     saTPC,
			optsUD:   internal.DefaultUniverseDomain,
		},
		{
			name:     "TPC SA with empty Options.UniverseDomain",
			credType: credentials.ServiceAccount,
			json:     saTPC,
			optsUD:   "",
		},
		{
			name:     "TPC SA with different TPC Options.UniverseDomain",
			credType: credentials.ServiceAccount,
			json:     saTPC,
			optsUD:   "other.example.com",
		},
		{
			name:     "GDU ImpersonatedSA with TPC Options.UniverseDomain",
			credType: credentials.ImpersonatedServiceAccount,
			json:     impGDU,
			optsUD:   "example.com",
		},
		{
			name:     "GDU ExternalAccount with TPC Options.UniverseDomain",
			credType: credentials.ExternalAccount,
			json:     extGDU,
			optsUD:   "example.com",
		},
	}

	for _, tc := range tests {
		t.Run("NewCredentials/"+tc.name, func(t *testing.T) {
			_, err := NewCredentials(&Options{
				Audience:        "aud",
				CredentialsJSON: tc.json,
				UniverseDomain:  tc.optsUD,
			})
			if err == nil {
				t.Fatal("NewCredentials() = nil error, want universe domain mismatch error")
			}
			if !strings.Contains(err.Error(), "does not match") {
				t.Errorf("NewCredentials() err = %q, want mismatch error", err)
			}
		})
		t.Run("NewCredentialsFromJSON/"+tc.name, func(t *testing.T) {
			_, err := NewCredentialsFromJSON(tc.credType, tc.json, &Options{
				Audience:       "aud",
				UniverseDomain: tc.optsUD,
			})
			if err == nil {
				t.Fatal("NewCredentialsFromJSON() = nil error, want universe domain mismatch error")
			}
			if !strings.Contains(err.Error(), "does not match") {
				t.Errorf("NewCredentialsFromJSON() err = %q, want mismatch error", err)
			}
		})
	}

	t.Run("NewCredentialsFromJSON/TPC SA matching Options.UniverseDomain", func(t *testing.T) {
		creds, err := NewCredentialsFromJSON(credentials.ServiceAccount, saTPC, &Options{
			Audience:       "aud",
			UniverseDomain: "example.com",
		})
		if err != nil {
			t.Fatalf("NewCredentialsFromJSON() = %v, want nil", err)
		}
		got, err := creds.UniverseDomain(context.Background())
		if err != nil {
			t.Fatalf("creds.UniverseDomain() = %v", err)
		}
		if got != "example.com" {
			t.Errorf("creds.UniverseDomain() = %q, want %q", got, "example.com")
		}
	})

	t.Run("TPC SA with custom Client and empty Options.UniverseDomain", func(t *testing.T) {
		client := &http.Client{
			Transport: RoundTripFn(func(req *http.Request) *http.Response {
				t.Fatalf("unexpected HTTP request to %s", req.URL)
				return nil
			}),
		}
		if _, err := NewCredentials(&Options{
			Audience:        "aud",
			CredentialsJSON: saTPC,
			Client:          client,
		}); err == nil || !strings.Contains(err.Error(), "does not match") {
			t.Errorf("NewCredentials() err = %v, want mismatch error", err)
		}
		if _, err := NewCredentialsFromJSON(credentials.ServiceAccount, saTPC, &Options{
			Audience: "aud",
			Client:   client,
		}); err == nil || !strings.Contains(err.Error(), "does not match") {
			t.Errorf("NewCredentialsFromJSON() err = %v, want mismatch error", err)
		}
	})

	t.Run("TPC SA ignores GOOGLE_CLOUD_UNIVERSE_DOMAIN when Options.UniverseDomain is empty", func(t *testing.T) {
		t.Setenv(internal.UniverseDomainEnvVar, "example.com")
		if _, err := NewCredentialsFromJSON(credentials.ServiceAccount, saTPC, &Options{
			Audience: "aud",
		}); err == nil || !strings.Contains(err.Error(), "does not match") {
			t.Errorf("NewCredentialsFromJSON() err = %v, want mismatch error", err)
		}
	})
}
