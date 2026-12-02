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

package credentials

import (
	"errors"
	"fmt"

	"cloud.google.com/go/auth"
	"cloud.google.com/go/auth/credentials/internal/externalaccount"
	"cloud.google.com/go/auth/credentials/internal/externalaccountuser"
	"cloud.google.com/go/auth/credentials/internal/gdch"
	"cloud.google.com/go/auth/credentials/internal/impersonate"
	internalauth "cloud.google.com/go/auth/internal"
	"cloud.google.com/go/auth/internal/credsfile"
	"cloud.google.com/go/auth/internal/regionalaccessboundary"
)

const cloudPlatformScope = "https://www.googleapis.com/auth/cloud-platform"

func fileCredentials(b []byte, opts *DetectOptions) (*auth.Credentials, error) {
	return newFileCredentials(b, opts, true)
}

// newFileCredentials builds credentials from b. If allowRAB is false, the
// token provider is never wrapped with a Regional Access Boundary provider.
func newFileCredentials(b []byte, opts *DetectOptions, allowRAB bool) (*auth.Credentials, error) {
	fileType, err := credsfile.ParseFileType(b)
	if err != nil {
		return nil, err
	}
	if fileType == "" {
		return nil, errors.New("credentials: unsupported unidentified file type")
	}

	var projectID, universeDomain string
	var tp auth.TokenProvider
	switch CredType(fileType) {
	case ServiceAccount:
		f, err := credsfile.ParseServiceAccount(b)
		if err != nil {
			return nil, err
		}
		tp, err = handleServiceAccount(f, opts, allowRAB)
		if err != nil {
			return nil, err
		}
		projectID = f.ProjectID
		universeDomain = resolveUniverseDomain(opts.UniverseDomain, f.UniverseDomain)
	case AuthorizedUser:
		f, err := credsfile.ParseUserCredentials(b)
		if err != nil {
			return nil, err
		}
		tp, err = handleUserCredential(f, opts)
		if err != nil {
			return nil, err
		}
		universeDomain = f.UniverseDomain
	case ExternalAccount:
		f, err := credsfile.ParseExternalAccount(b)
		if err != nil {
			return nil, err
		}
		tp, err = handleExternalAccount(f, opts, allowRAB)
		if err != nil {
			return nil, err
		}
		universeDomain = resolveUniverseDomain(opts.UniverseDomain, f.UniverseDomain)
	case ExternalAccountAuthorizedUser:
		f, err := credsfile.ParseExternalAccountAuthorizedUser(b)
		if err != nil {
			return nil, err
		}
		tp, err = handleExternalAccountAuthorizedUser(f, opts, allowRAB)
		if err != nil {
			return nil, err
		}
		universeDomain = f.UniverseDomain
	case ImpersonatedServiceAccount:
		f, err := credsfile.ParseImpersonatedServiceAccount(b)
		if err != nil {
			return nil, err
		}
		tp, err = handleImpersonatedServiceAccount(f, opts, allowRAB)
		if err != nil {
			return nil, err
		}
		universeDomain = resolveUniverseDomain(opts.UniverseDomain, f.UniverseDomain)
	case GDCHServiceAccount:
		f, err := credsfile.ParseGDCHServiceAccount(b)
		if err != nil {
			return nil, err
		}
		tp, err = handleGDCHServiceAccount(f, opts)
		if err != nil {
			return nil, err
		}
		projectID = f.Project
		universeDomain = f.UniverseDomain
	default:
		return nil, fmt.Errorf("credentials: unsupported filetype %q", fileType)
	}
	return auth.NewCredentials(&auth.CredentialsOptions{
		TokenProvider: auth.NewCachedTokenProvider(tp, &auth.CachedTokenProviderOptions{
			ExpireEarly:         opts.EarlyTokenRefresh,
			DisableAsyncRefresh: opts.DisableAsyncRefresh,
		}),
		JSON:              b,
		ProjectIDProvider: internalauth.StaticCredentialsProperty(projectID),
		// TODO(codyoss): only set quota project here if there was a user override
		UniverseDomainProvider: internalauth.StaticCredentialsProperty(universeDomain),
	}), nil
}

// resolveUniverseDomain returns optsUniverseDomain if non-empty, in order to
// support configuring universe-specific credentials in code. Auth flows
// unsupported for universe domain should not use this func, but should instead
// simply set the file universe domain on the credentials.
func resolveUniverseDomain(optsUniverseDomain, fileUniverseDomain string) string {
	if optsUniverseDomain != "" {
		return optsUniverseDomain
	}
	return fileUniverseDomain
}

// wrapWithRAB wraps tp with a Regional Access Boundary provider when allowRAB
// is true and the feature is enabled. If config creation or provider
// initialization fails, it logs at debug level and falls back to tp.
func wrapWithRAB(opts *DetectOptions, allowRAB bool, tp auth.TokenProvider, newConfig func() (regionalaccessboundary.ConfigProvider, error)) auth.TokenProvider {
	if !allowRAB || !regionalaccessboundary.IsEnabled() {
		return tp
	}
	configProvider, err := newConfig()
	if err != nil {
		opts.logger().Debug("Regional Access Boundary lookup failed to initialize. Allowed locations lookup will be bypassed.", "error", err)
		return tp
	}
	wrappedTP, err := regionalaccessboundary.NewProvider(opts.client(), configProvider, opts.logger(), tp)
	if err != nil {
		opts.logger().Debug("Regional Access Boundary lookup failed to initialize. Allowed locations lookup will be bypassed.", "error", err)
		return tp
	}
	return wrappedTP
}

func handleServiceAccount(f *credsfile.ServiceAccountFile, opts *DetectOptions, allowRAB bool) (auth.TokenProvider, error) {
	ud := resolveUniverseDomain(opts.UniverseDomain, f.UniverseDomain)
	// Determine if we should use self-signed JWT.
	// For non-GDU universe domains, token exchange is impossible, so we must use self-signed JWT.
	useSelfSigned := opts.UseSelfSignedJWT || (ud != "" && ud != internalauth.DefaultUniverseDomain)

	var tp auth.TokenProvider
	var err error
	if useSelfSigned {
		tp, err = configureSelfSignedJWT(f, opts)
	} else {
		opts2LO := &auth.Options2LO{
			Email:          f.ClientEmail,
			PrivateKey:     []byte(f.PrivateKey),
			PrivateKeyID:   f.PrivateKeyID,
			Scopes:         opts.scopes(),
			TokenURL:       f.TokenURL,
			Subject:        opts.Subject,
			Client:         opts.client(),
			Logger:         opts.logger(),
			UniverseDomain: ud,
		}
		if opts2LO.TokenURL == "" {
			opts2LO.TokenURL = jwtTokenURL
		}
		tp, err = auth.New2LOTokenProvider(opts2LO)
	}
	if err != nil {
		return nil, err
	}
	// Domain-wide delegation mints tokens for the delegated user rather than
	// the service account, so the service account's boundary does not apply.
	if !useSelfSigned && opts.Subject != "" {
		return tp, nil
	}
	// Self-signed JWT does not require client_email; skip RAB wrapping when
	// there is no service account identifier to look up.
	if f.ClientEmail == "" {
		return tp, nil
	}
	// Only wrap self-signed JWTs when the universe domain is explicitly
	// googleapis.com. An empty universe domain does not confirm that the key
	// belongs to googleapis.com, and the lookup would send the JWT there.
	if useSelfSigned && ud != internalauth.DefaultUniverseDomain {
		return tp, nil
	}
	return wrapWithRAB(opts, allowRAB, tp, func() (regionalaccessboundary.ConfigProvider, error) {
		return regionalaccessboundary.NewServiceAccountConfigProvider(f.ClientEmail, ud), nil
	}), nil
}

func handleUserCredential(f *credsfile.UserCredentialsFile, opts *DetectOptions) (auth.TokenProvider, error) {
	opts3LO := &auth.Options3LO{
		ClientID:            f.ClientID,
		ClientSecret:        f.ClientSecret,
		Scopes:              opts.scopes(),
		AuthURL:             googleAuthURL,
		TokenURL:            opts.tokenURL(),
		AuthStyle:           auth.StyleInParams,
		EarlyTokenExpiry:    opts.EarlyTokenRefresh,
		DisableAsyncRefresh: opts.DisableAsyncRefresh,
		RefreshToken:        f.RefreshToken,
		Client:              opts.client(),
		Logger:              opts.logger(),
	}
	return auth.New3LOTokenProvider(opts3LO)
}

func handleExternalAccount(f *credsfile.ExternalAccountFile, opts *DetectOptions, allowRAB bool) (auth.TokenProvider, error) {
	externalOpts := &externalaccount.Options{
		Audience:                       f.Audience,
		SubjectTokenType:               f.SubjectTokenType,
		TokenURL:                       f.TokenURL,
		TokenInfoURL:                   f.TokenInfoURL,
		ServiceAccountImpersonationURL: f.ServiceAccountImpersonationURL,
		ClientSecret:                   f.ClientSecret,
		ClientID:                       f.ClientID,
		CredentialSource:               f.CredentialSource,
		QuotaProjectID:                 f.QuotaProjectID,
		Scopes:                         opts.scopes(),
		WorkforcePoolUserProject:       f.WorkforcePoolUserProject,
		EarlyTokenRefresh:              opts.EarlyTokenRefresh,
		DisableAsyncRefresh:            opts.DisableAsyncRefresh,
		Client:                         opts.client(),
		Logger:                         opts.logger(),
		IsDefaultClient:                opts.Client == nil,
	}
	if f.ServiceAccountImpersonation != nil {
		externalOpts.ServiceAccountImpersonationLifetimeSeconds = f.ServiceAccountImpersonation.TokenLifetimeSeconds
	}
	tp, err := externalaccount.NewUncachedTokenProvider(externalOpts)
	if err != nil {
		return nil, err
	}
	ud := resolveUniverseDomain(opts.UniverseDomain, f.UniverseDomain)
	return wrapWithRAB(opts, allowRAB, tp, func() (regionalaccessboundary.ConfigProvider, error) {
		if f.ServiceAccountImpersonationURL == "" {
			// No impersonation, this is a direct external account credential.
			// The Regional Access Boundary is based on the workload/workforce pool.
			return regionalaccessboundary.NewExternalAccountConfigProvider(f.Audience, ud)
		}
		// Impersonation is used. The Regional Access Boundary is based on the target service account.
		targetSAEmail, err := impersonate.ExtractServiceAccountEmail(f.ServiceAccountImpersonationURL)
		if err != nil {
			return nil, err
		}
		return regionalaccessboundary.NewServiceAccountConfigProvider(targetSAEmail, ud), nil
	}), nil
}

func handleExternalAccountAuthorizedUser(f *credsfile.ExternalAccountAuthorizedUserFile, opts *DetectOptions, allowRAB bool) (auth.TokenProvider, error) {
	externalOpts := &externalaccountuser.Options{
		Audience:            f.Audience,
		RefreshToken:        f.RefreshToken,
		TokenURL:            f.TokenURL,
		TokenInfoURL:        f.TokenInfoURL,
		ClientID:            f.ClientID,
		ClientSecret:        f.ClientSecret,
		Scopes:              opts.scopes(),
		EarlyTokenRefresh:   opts.EarlyTokenRefresh,
		DisableAsyncRefresh: opts.DisableAsyncRefresh,
		Client:              opts.client(),
		Logger:              opts.logger(),
	}
	tp, err := externalaccountuser.NewUncachedTokenProvider(externalOpts)
	if err != nil {
		return nil, err
	}
	// Use the file's universe domain, which is what the credentials report.
	return wrapWithRAB(opts, allowRAB, tp, func() (regionalaccessboundary.ConfigProvider, error) {
		return regionalaccessboundary.NewExternalAccountConfigProvider(f.Audience, f.UniverseDomain)
	}), nil
}

func handleImpersonatedServiceAccount(f *credsfile.ImpersonatedServiceAccountFile, opts *DetectOptions, allowRAB bool) (auth.TokenProvider, error) {
	if f.ServiceAccountImpersonationURL == "" || f.CredSource == nil {
		return nil, errors.New("missing 'source_credentials' field or 'service_account_impersonation_url' in credentials")
	}

	sourceOpts := *opts

	// Source credential needs IAM or Cloud Platform scope to call the
	// iamcredentials endpoint. The scopes provided by the user are for the
	// impersonated credentials.
	sourceOpts.Scopes = []string{cloudPlatformScope}
	// The source credential is only used to call the impersonation endpoint,
	// so it is never wrapped with a Regional Access Boundary provider.
	sourceTP, err := newFileCredentials(f.CredSource, &sourceOpts, false)
	if err != nil {
		return nil, err
	}
	ud := resolveUniverseDomain(opts.UniverseDomain, f.UniverseDomain)
	scopes := opts.scopes()
	if len(scopes) == 0 {
		scopes = f.Scopes
	}
	impOpts := &impersonate.Options{
		URL:            f.ServiceAccountImpersonationURL,
		Scopes:         scopes,
		Tp:             sourceTP,
		Delegates:      f.Delegates,
		Client:         opts.client(),
		Logger:         opts.logger(),
		UniverseDomain: ud,
	}
	tp, err := impersonate.NewTokenProvider(impOpts)
	if err != nil {
		return nil, err
	}
	return wrapWithRAB(opts, allowRAB, tp, func() (regionalaccessboundary.ConfigProvider, error) {
		targetSAEmail, err := impersonate.ExtractServiceAccountEmail(f.ServiceAccountImpersonationURL)
		if err != nil {
			return nil, err
		}
		return regionalaccessboundary.NewServiceAccountConfigProvider(targetSAEmail, ud), nil
	}), nil
}
func handleGDCHServiceAccount(f *credsfile.GDCHServiceAccountFile, opts *DetectOptions) (auth.TokenProvider, error) {
	return gdch.NewTokenProvider(f, &gdch.Options{
		STSAudience: opts.STSAudience,
		Client:      opts.client(),
		Logger:      opts.logger(),
	})
}
