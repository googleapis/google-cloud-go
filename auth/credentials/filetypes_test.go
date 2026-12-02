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

package credentials

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"cloud.google.com/go/auth"
	"cloud.google.com/go/auth/credentials/internal/impersonate"
	"cloud.google.com/go/auth/internal/credsfile"
	"cloud.google.com/go/auth/internal/regionalaccessboundary"
)

type staticTokenProvider struct{}

func (staticTokenProvider) Token(context.Context) (*auth.Token, error) {
	return &auth.Token{Value: "token"}, nil
}

func TestWrapWithRAB(t *testing.T) {
	base := staticTokenProvider{}
	saConfig := func() (regionalaccessboundary.ConfigProvider, error) {
		return regionalaccessboundary.NewServiceAccountConfigProvider("sa@project.iam.gserviceaccount.com", ""), nil
	}

	t.Run("disabled does not build config", func(t *testing.T) {
		t.Setenv("GOOGLE_AUTH_TRUST_BOUNDARY_ENABLED", "")
		called := false
		got := wrapWithRAB(&DetectOptions{}, true, base, func() (regionalaccessboundary.ConfigProvider, error) {
			called = true
			return saConfig()
		})
		if called {
			t.Error("wrapWithRAB() built the config provider while RAB is disabled")
		}
		if got != base {
			t.Errorf("wrapWithRAB() = %T, want the base token provider", got)
		}
	})

	t.Run("not allowed does not build config", func(t *testing.T) {
		t.Setenv("GOOGLE_AUTH_TRUST_BOUNDARY_ENABLED", "true")
		called := false
		got := wrapWithRAB(&DetectOptions{}, false, base, func() (regionalaccessboundary.ConfigProvider, error) {
			called = true
			return saConfig()
		})
		if called {
			t.Error("wrapWithRAB() built the config provider while allowRAB is false")
		}
		if got != base {
			t.Errorf("wrapWithRAB() = %T, want the base token provider", got)
		}
	})

	t.Run("enabled wraps with RAB provider", func(t *testing.T) {
		t.Setenv("GOOGLE_AUTH_TRUST_BOUNDARY_ENABLED", "true")
		got := wrapWithRAB(&DetectOptions{}, true, base, saConfig)
		if _, ok := got.(*regionalaccessboundary.DataProvider); !ok {
			t.Errorf("wrapWithRAB() = %T, want *regionalaccessboundary.DataProvider", got)
		}
	})

	t.Run("config error falls back to base provider", func(t *testing.T) {
		t.Setenv("GOOGLE_AUTH_TRUST_BOUNDARY_ENABLED", "true")
		got := wrapWithRAB(&DetectOptions{}, true, base, func() (regionalaccessboundary.ConfigProvider, error) {
			return nil, errors.New("bad audience")
		})
		if got != base {
			t.Errorf("wrapWithRAB() = %T, want the base token provider", got)
		}
	})
}

func TestHandleExternalAccountAuthorizedUser_IgnoresOptionsUniverseDomainForRAB(t *testing.T) {
	t.Setenv("GOOGLE_AUTH_TRUST_BOUNDARY_ENABLED", "true")
	f := &credsfile.ExternalAccountAuthorizedUserFile{
		Audience:       "//iam.googleapis.com/locations/global/workforcePools/pool/providers/provider",
		RefreshToken:   "refresh",
		TokenURL:       "https://sts.googleapis.com/v1/oauthtoken",
		ClientID:       "id",
		ClientSecret:   "secret",
		UniverseDomain: "googleapis.com",
	}
	// The credentials report the file's universe domain and ignore the one
	// passed in options, so the RAB setup must do the same.
	tp, err := handleExternalAccountAuthorizedUser(f, &DetectOptions{UniverseDomain: "example.com"}, true)
	if err != nil {
		t.Fatalf("handleExternalAccountAuthorizedUser(): %v", err)
	}
	if _, ok := tp.(*regionalaccessboundary.DataProvider); !ok {
		t.Errorf("handleExternalAccountAuthorizedUser() = %T, want *regionalaccessboundary.DataProvider", tp)
	}
}

func TestHandleImpersonatedServiceAccount_SourceNotWrappedWithRAB(t *testing.T) {
	t.Setenv("GOOGLE_AUTH_TRUST_BOUNDARY_ENABLED", "true")
	_, jsonKey, err := setupFakeKey()
	if err != nil {
		t.Fatal(err)
	}
	// The source key explicitly targets googleapis.com, so it would be
	// wrapped with RAB if it were loaded as a top-level credential.
	sourceKey := withUniverseDomain(t, jsonKey, "googleapis.com")
	// The impersonation URL has no service account email, so the top-level
	// RAB setup falls back to the unwrapped impersonation provider and the
	// source credential can be inspected.
	b := []byte(fmt.Sprintf(`{
		"type": "impersonated_service_account",
		"service_account_impersonation_url": "https://example.com/impersonate",
		"source_credentials": %s
	}`, sourceKey))
	f, err := credsfile.ParseImpersonatedServiceAccount(b)
	if err != nil {
		t.Fatalf("credsfile.ParseImpersonatedServiceAccount(): %v", err)
	}

	tp, err := handleImpersonatedServiceAccount(f, &DetectOptions{
		Audience:         "audience",
		UseSelfSignedJWT: true,
	}, true)
	if err != nil {
		t.Fatalf("handleImpersonatedServiceAccount(): %v", err)
	}
	impOpts, ok := tp.(*impersonate.Options)
	if !ok {
		t.Fatalf("handleImpersonatedServiceAccount() = %T, want *impersonate.Options", tp)
	}
	tok, err := impOpts.Tp.Token(context.Background())
	if err != nil {
		t.Fatalf("source Token(): %v", err)
	}
	if _, exists := tok.Metadata[regionalaccessboundary.ProviderKey]; exists {
		t.Errorf("source tok.Metadata[%q] is present, want absent", regionalaccessboundary.ProviderKey)
	}
}

func TestHandleServiceAccount_DomainWideDelegationSkipsRAB(t *testing.T) {
	t.Setenv("GOOGLE_AUTH_TRUST_BOUNDARY_ENABLED", "true")
	_, jsonKey, err := setupFakeKey()
	if err != nil {
		t.Fatal(err)
	}
	f, err := credsfile.ParseServiceAccount(withUniverseDomain(t, jsonKey, "googleapis.com"))
	if err != nil {
		t.Fatalf("credsfile.ParseServiceAccount(): %v", err)
	}

	t.Run("2LO with subject skips RAB", func(t *testing.T) {
		tp, err := handleServiceAccount(f, &DetectOptions{
			Scopes:  []string{cloudPlatformScope},
			Subject: "user@example.com",
		}, true)
		if err != nil {
			t.Fatalf("handleServiceAccount(): %v", err)
		}
		if _, ok := tp.(*regionalaccessboundary.DataProvider); ok {
			t.Errorf("handleServiceAccount() = %T, want unwrapped provider", tp)
		}
	})

	t.Run("2LO without subject wraps RAB", func(t *testing.T) {
		tp, err := handleServiceAccount(f, &DetectOptions{
			Scopes: []string{cloudPlatformScope},
		}, true)
		if err != nil {
			t.Fatalf("handleServiceAccount(): %v", err)
		}
		if _, ok := tp.(*regionalaccessboundary.DataProvider); !ok {
			t.Errorf("handleServiceAccount() = %T, want *regionalaccessboundary.DataProvider", tp)
		}
	})

	t.Run("self-signed JWT ignores subject and wraps RAB", func(t *testing.T) {
		tp, err := handleServiceAccount(f, &DetectOptions{
			Scopes:           []string{cloudPlatformScope},
			Subject:          "user@example.com",
			UseSelfSignedJWT: true,
		}, true)
		if err != nil {
			t.Fatalf("handleServiceAccount(): %v", err)
		}
		if _, ok := tp.(*regionalaccessboundary.DataProvider); !ok {
			t.Errorf("handleServiceAccount() = %T, want *regionalaccessboundary.DataProvider", tp)
		}
	})
}

func TestHandleServiceAccount_EmptyEmailSkipsRAB(t *testing.T) {
	t.Setenv("GOOGLE_AUTH_TRUST_BOUNDARY_ENABLED", "true")
	_, jsonKey, err := setupFakeKey()
	if err != nil {
		t.Fatal(err)
	}
	f, err := credsfile.ParseServiceAccount(withUniverseDomain(t, jsonKey, "googleapis.com"))
	if err != nil {
		t.Fatalf("credsfile.ParseServiceAccount(): %v", err)
	}
	f.ClientEmail = ""

	tp, err := handleServiceAccount(f, &DetectOptions{
		Scopes:           []string{cloudPlatformScope},
		UseSelfSignedJWT: true,
	}, true)
	if err != nil {
		t.Fatalf("handleServiceAccount(): %v", err)
	}
	if _, ok := tp.(*regionalaccessboundary.DataProvider); ok {
		t.Errorf("handleServiceAccount() = %T, want unwrapped provider", tp)
	}
}

func TestExternalAccountHandlers_UncachedBaseProvider(t *testing.T) {
	t.Setenv("GOOGLE_AUTH_TRUST_BOUNDARY_ENABLED", "true")

	t.Run("external account direct", func(t *testing.T) {
		f := &credsfile.ExternalAccountFile{
			Audience:         "//iam.googleapis.com/projects/123/locations/global/workloadIdentityPools/pool/providers/provider",
			SubjectTokenType: "urn:ietf:params:oauth:token-type:jwt",
			TokenURL:         "https://sts.googleapis.com/v1/token",
			CredentialSource: &credsfile.CredentialSource{File: "/tmp/token"},
		}
		tp, err := handleExternalAccount(f, &DetectOptions{}, false)
		if err != nil {
			t.Fatalf("handleExternalAccount(allowRAB=false): %v", err)
		}
		if auth.NewCachedTokenProvider(tp, nil) == tp {
			t.Errorf("handleExternalAccount(allowRAB=false) returned an already-cached provider %T, want uncached", tp)
		}
		wrapped, err := handleExternalAccount(f, &DetectOptions{}, true)
		if err != nil {
			t.Fatalf("handleExternalAccount(allowRAB=true): %v", err)
		}
		if _, ok := wrapped.(*regionalaccessboundary.DataProvider); !ok {
			t.Errorf("handleExternalAccount(allowRAB=true) = %T, want *regionalaccessboundary.DataProvider", wrapped)
		}
	})

	t.Run("external account impersonating", func(t *testing.T) {
		f := &credsfile.ExternalAccountFile{
			Audience:                       "//iam.googleapis.com/projects/123/locations/global/workloadIdentityPools/pool/providers/provider",
			SubjectTokenType:               "urn:ietf:params:oauth:token-type:jwt",
			TokenURL:                       "https://sts.googleapis.com/v1/token",
			ServiceAccountImpersonationURL: "https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/sa@project.iam.gserviceaccount.com:generateAccessToken",
			CredentialSource:               &credsfile.CredentialSource{File: "/tmp/token"},
		}
		tp, err := handleExternalAccount(f, &DetectOptions{}, false)
		if err != nil {
			t.Fatalf("handleExternalAccount(allowRAB=false): %v", err)
		}
		imp, ok := tp.(*impersonate.Options)
		if !ok {
			t.Fatalf("handleExternalAccount(allowRAB=false) = %T, want *impersonate.Options", tp)
		}
		if auth.NewCachedTokenProvider(imp.Tp, nil) != imp.Tp {
			t.Errorf("impersonate source Tp = %T, want cached provider", imp.Tp)
		}
		wrapped, err := handleExternalAccount(f, &DetectOptions{}, true)
		if err != nil {
			t.Fatalf("handleExternalAccount(allowRAB=true): %v", err)
		}
		if _, ok := wrapped.(*regionalaccessboundary.DataProvider); !ok {
			t.Errorf("handleExternalAccount(allowRAB=true) = %T, want *regionalaccessboundary.DataProvider", wrapped)
		}
	})

	t.Run("external account authorized user", func(t *testing.T) {
		f := &credsfile.ExternalAccountAuthorizedUserFile{
			Audience:       "//iam.googleapis.com/locations/global/workforcePools/pool/providers/provider",
			RefreshToken:   "refresh",
			TokenURL:       "https://sts.googleapis.com/v1/oauthtoken",
			ClientID:       "id",
			ClientSecret:   "secret",
			UniverseDomain: "googleapis.com",
		}
		tp, err := handleExternalAccountAuthorizedUser(f, &DetectOptions{}, false)
		if err != nil {
			t.Fatalf("handleExternalAccountAuthorizedUser(allowRAB=false): %v", err)
		}
		if auth.NewCachedTokenProvider(tp, nil) == tp {
			t.Errorf("handleExternalAccountAuthorizedUser(allowRAB=false) returned an already-cached provider %T, want uncached", tp)
		}
		wrapped, err := handleExternalAccountAuthorizedUser(f, &DetectOptions{}, true)
		if err != nil {
			t.Fatalf("handleExternalAccountAuthorizedUser(allowRAB=true): %v", err)
		}
		if _, ok := wrapped.(*regionalaccessboundary.DataProvider); !ok {
			t.Errorf("handleExternalAccountAuthorizedUser(allowRAB=true) = %T, want *regionalaccessboundary.DataProvider", wrapped)
		}
	})

	t.Run("fileCredentials caches outer RAB provider", func(t *testing.T) {
		b := []byte(`{
			"type": "external_account",
			"audience": "//iam.googleapis.com/projects/123/locations/global/workloadIdentityPools/pool/providers/provider",
			"subject_token_type": "urn:ietf:params:oauth:token-type:jwt",
			"token_url": "https://sts.googleapis.com/v1/token",
			"credential_source": {"file": "/tmp/token"}
		}`)
		creds, err := fileCredentials(b, &DetectOptions{})
		if err != nil {
			t.Fatalf("fileCredentials(): %v", err)
		}
		if auth.NewCachedTokenProvider(creds.TokenProvider, nil) != creds.TokenProvider {
			t.Errorf("creds.TokenProvider = %T is not a cached provider", creds.TokenProvider)
		}
	})
}
