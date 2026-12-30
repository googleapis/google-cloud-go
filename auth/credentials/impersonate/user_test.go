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
	"cloud.google.com/go/auth/internal"
	"cloud.google.com/go/auth/internal/jwt"
)

func TestNewCredentials_user(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name               string
		targetPrincipal    string
		scopes             []string
		lifetime           time.Duration
		subject            string
		creds              *auth.Credentials
		wantErr            bool
		wantTokenErr       bool
		wantTokenErrIs     error
		universeDomain     string
		wantUniverseDomain string
	}{
		{
			name:    "missing targetPrincipal",
			wantErr: true,
		},
		{
			name:            "missing scopes",
			targetPrincipal: "foo@project-id.iam.gserviceaccount.com",
			wantErr:         true,
		},
		{
			name:            "lifetime over max",
			targetPrincipal: "foo@project-id.iam.gserviceaccount.com",
			scopes:          []string{"scope"},
			lifetime:        13 * time.Hour,
			wantErr:         true,
		},
		{
			name:               "works",
			targetPrincipal:    "foo@project-id.iam.gserviceaccount.com",
			scopes:             []string{"scope"},
			subject:            "admin@example.com",
			wantUniverseDomain: "googleapis.com",
		},
		{
			name:               "explicit GDU universeDomain",
			targetPrincipal:    "foo@project-id.iam.gserviceaccount.com",
			scopes:             []string{"scope"},
			subject:            "admin@example.com",
			universeDomain:     "googleapis.com",
			wantUniverseDomain: "googleapis.com",
		},
		{
			name:            "universeDomain",
			targetPrincipal: "foo@project-id.iam.gserviceaccount.com",
			scopes:          []string{"scope"},
			subject:         "admin@example.com",
			wantTokenErr:    true,
			wantTokenErrIs:  errUniverseNotSupportedDomainWideDelegation,
			// Non-GDU Universe Domain should result in error if
			// CredentialsOptions.Subject is present for domain-wide delegation.
			universeDomain:     "example.com",
			wantUniverseDomain: "example.com",
		},
		{
			name:               "universeDomain matching non-GDU credentials",
			targetPrincipal:    "foo@project-id.iam.gserviceaccount.com",
			scopes:             []string{"scope"},
			subject:            "admin@example.com",
			creds:              staticCredentials("example.com"),
			universeDomain:     "example.com",
			wantUniverseDomain: "example.com",
			wantTokenErr:       true,
			wantTokenErrIs:     errUniverseNotSupportedDomainWideDelegation,
		},
		{
			name:               "universeDomain mismatch with GDU credentials",
			targetPrincipal:    "foo@project-id.iam.gserviceaccount.com",
			scopes:             []string{"scope"},
			subject:            "admin@example.com",
			creds:              staticCredentials("googleapis.com"),
			universeDomain:     "example.com",
			wantUniverseDomain: "googleapis.com",
			wantTokenErr:       true,
		},
	}

	for _, tt := range tests {
		userTok := "user-token"
		name := tt.name
		t.Run(name, func(t *testing.T) {
			transportCalled := false
			client := &http.Client{
				Transport: RoundTripFn(func(req *http.Request) *http.Response {
					transportCalled = true
					defer req.Body.Close()
					if strings.Contains(req.URL.Path, "signJwt") {
						b, err := io.ReadAll(req.Body)
						if err != nil {
							t.Error(err)
						}
						var r signJWTRequest
						if err := json.Unmarshal(b, &r); err != nil {
							t.Error(err)
						}
						jwtPayload := map[string]any{}
						if err := json.Unmarshal([]byte(r.Payload), &jwtPayload); err != nil {
							t.Error(err)
						}
						if got, want := jwtPayload["iss"].(string), tt.targetPrincipal; got != want {
							t.Errorf("got %q, want %q", got, want)
						}
						if got, want := jwtPayload["sub"].(string), tt.subject; got != want {
							t.Errorf("got %q, want %q", got, want)
						}
						if got, want := jwtPayload["scope"].(string), strings.Join(tt.scopes, ","); got != want {
							t.Errorf("got %q, want %q", got, want)
						}

						resp := signJWTResponse{
							KeyID:     "123",
							SignedJWT: jwt.HeaderType,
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
					}
					if strings.Contains(req.URL.Path, "/token") {
						if got, want := req.Header.Get("Content-Type"), "application/x-www-form-urlencoded"; got != want {
							t.Errorf("got %v, want %v", got, want)
						}
						resp := exchangeTokenResponse{
							AccessToken: userTok,
							TokenType:   internal.TokenTypeBearer,
							ExpiresIn:   int64(time.Hour.Seconds()),
						}
						b, err := json.Marshal(&resp)
						if err != nil {
							t.Fatalf("unable to marshal response: %v", err)
						}
						return &http.Response{
							StatusCode: 200,
							Body:       io.NopCloser(bytes.NewReader(b)),
							Header:     make(http.Header),
						}
					}
					return nil
				}),
			}
			ts, err := NewCredentials(&CredentialsOptions{
				TargetPrincipal: tt.targetPrincipal,
				Scopes:          tt.scopes,
				Lifetime:        tt.lifetime,
				Subject:         tt.subject,
				Credentials:     tt.creds,
				Client:          client,
				UniverseDomain:  tt.universeDomain,
			})
			if tt.wantErr {
				if err == nil {
					t.Fatal("NewCredentials() = nil, want error")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got, err := ts.UniverseDomain(ctx); err != nil {
				t.Fatalf("UniverseDomain() = %v", err)
			} else if got != tt.wantUniverseDomain {
				t.Errorf("UniverseDomain() = %q, want %q", got, tt.wantUniverseDomain)
			}
			tok, err := ts.Token(ctx)
			if tt.wantTokenErr {
				if err == nil {
					t.Fatal("Token() = nil, want error")
				}
				if tt.wantTokenErrIs != nil && !errors.Is(err, tt.wantTokenErrIs) {
					t.Fatalf("Token() = %v, want %v", err, tt.wantTokenErrIs)
				}
				if transportCalled {
					t.Fatal("expected no HTTP request when Token() returns error")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tok.Value != userTok {
				t.Fatalf("got %q, want %q", tok.Value, userTok)
			}
		})
	}
}
