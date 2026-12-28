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
	"context"
	"fmt"
	"net/url"
	"time"

	"cloud.google.com/go/auth"
	"cloud.google.com/go/auth/internal"
	"cloud.google.com/go/auth/internal/jwt"
	"cloud.google.com/go/compute/metadata"
	"github.com/googleapis/gax-go/v2/internallog"
)

const identitySuffix = "instance/service-accounts/default/identity"

// computeCredentials checks if this code is being run on GCE. If it is, it
// will use the metadata service to build a Credentials that fetches ID
// tokens.
func computeCredentials(opts *Options) (*auth.Credentials, error) {
	if opts.CustomClaims != nil {
		return nil, fmt.Errorf("idtoken: Options.CustomClaims can't be used with the metadata service, please provide a service account if you would like to use this feature")
	}
	metadataClient := metadata.NewWithOptions(&metadata.Options{
		Logger: internallog.New(opts.Logger),
	})
	udProvider := &internal.ComputeUniverseDomainProvider{
		MetadataClient: metadataClient,
	}
	tp := &computeIDTokenProvider{
		audience:       opts.Audience,
		format:         opts.ComputeTokenFormat,
		client:         metadataClient,
		universeDomain: opts.UniverseDomain,
		udProvider:     udProvider,
	}
	return auth.NewCredentials(&auth.CredentialsOptions{
		TokenProvider: auth.NewCachedTokenProvider(tp, &auth.CachedTokenProviderOptions{
			ExpireEarly: 5 * time.Minute,
		}),
		ProjectIDProvider: auth.CredentialsPropertyFunc(func(ctx context.Context) (string, error) {
			return metadataClient.ProjectIDWithContext(ctx)
		}),
		UniverseDomainProvider: udProvider,
	}), nil
}

type computeIDTokenProvider struct {
	audience       string
	format         ComputeTokenFormat
	client         *metadata.Client
	universeDomain string
	udProvider     auth.CredentialsPropertyProvider
}

func (c *computeIDTokenProvider) Token(ctx context.Context) (*auth.Token, error) {
	if c.universeDomain != "" {
		ud, err := c.udProvider.GetProperty(ctx)
		if err != nil {
			return nil, fmt.Errorf("idtoken: unable to determine universe domain: %w", err)
		}
		if ud != c.universeDomain {
			return nil, fmt.Errorf("idtoken: the configured universe domain (%q) does not match the universe domain found in the credentials (%q)", c.universeDomain, ud)
		}
	}
	v := url.Values{}
	v.Set("audience", c.audience)
	if c.format != ComputeTokenFormatStandard {
		v.Set("format", "full")
	}
	if c.format == ComputeTokenFormatFullWithLicense {
		v.Set("licenses", "TRUE")
	}
	urlSuffix := identitySuffix + "?" + v.Encode()
	res, err := c.client.GetWithContext(ctx, urlSuffix)
	if err != nil {
		return nil, err
	}
	if res == "" {
		return nil, fmt.Errorf("idtoken: invalid empty response from metadata service")
	}
	claimSet, err := jwt.DecodeJWS(res)
	if err != nil {
		return nil, fmt.Errorf("idtoken: error decoding JWT token: %w", err)
	}
	return &auth.Token{
		Value:  res,
		Type:   internal.TokenTypeBearer,
		Expiry: claimSet.Expiry(),
	}, nil
}
