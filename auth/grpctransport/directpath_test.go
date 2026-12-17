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

package grpctransport

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/auth"
	"cloud.google.com/go/auth/credentials"
	"cloud.google.com/go/auth/internal"
	"golang.org/x/time/rate"
	"google.golang.org/grpc"
	grpccreds "google.golang.org/grpc/credentials"
)

func TestIsTokenProviderComputeEngine(t *testing.T) {
	for _, tt := range []struct {
		name string
		tp   auth.TokenProvider
		want bool
	}{
		{
			name: "nil token provider",
			want: false,
		},
		{
			name: "token provider error",
			tp:   &errTP{},
			want: false,
		},
		{
			name: "nil token",
			tp:   &staticTP{},
			want: false,
		},
		{
			name: "non-compute token source",
			tp:   &staticTP{tok: token(map[string]any{"auth.google.tokenSource": "NOT-compute-metadata"})},
			want: false,
		},
		{
			name: "compute-metadata with non-default SA",
			tp: &staticTP{
				tok: token(map[string]any{
					"auth.google.tokenSource":    "compute-metadata",
					"auth.google.serviceAccount": "NON-default",
				}),
			},
			want: false,
		},
		{
			name: "non-default service account without token source",
			tp:   &staticTP{tok: token(map[string]any{"auth.google.serviceAccount": "NOT-default"})},
			want: false,
		},
		{
			name: "default service account on compute",
			tp:   defaultComputeTokenProvider(),
			want: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := isTokenProviderComputeEngine(t.Context(), tt.tp); got != tt.want {
				t.Fatalf("isTokenProviderComputeEngine() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestIsDirectPathXdsUsed(t *testing.T) {
	for _, tt := range []struct {
		name string
		env  string
		opts *Options
		want bool
	}{
		{
			name: "nil options without env",
			want: false,
		},
		{
			name: "neither env nor option",
			opts: &Options{InternalOptions: &InternalOptions{}},
			want: false,
		},
		{
			name: "option enabled",
			opts: &Options{InternalOptions: &InternalOptions{EnableDirectPathXds: true}},
			want: true,
		},
		{
			name: "env enabled",
			env:  "true",
			want: true,
		},
		{
			name: "env false falls back to option",
			env:  "false",
			opts: &Options{InternalOptions: &InternalOptions{EnableDirectPathXds: true}},
			want: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(enableDirectPathXdsEnvVar, tt.env)
			if got := isDirectPathXdsUsed(tt.opts); got != tt.want {
				t.Fatalf("isDirectPathXdsUsed() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestIsDirectPathBoundTokenEnabled(t *testing.T) {
	for _, tt := range []struct {
		name string
		opts *InternalOptions
		want bool
	}{
		{
			name: "nil opts",
		},
		{
			name: "nil list",
			opts: &InternalOptions{},
		},
		{
			name: "empty list",
			opts: &InternalOptions{
				AllowHardBoundTokens: []string{},
			},
		},
		{
			name: "list does not contain ALTS",
			opts: &InternalOptions{
				AllowHardBoundTokens: []string{"MTLS_S2A"},
			},
		},
		{
			name: "list only contains ALTS",
			opts: &InternalOptions{
				AllowHardBoundTokens: []string{"ALTS"},
			},
			want: true,
		},
		{
			name: "list contains ALTS and others",
			opts: &InternalOptions{
				AllowHardBoundTokens: []string{"ALTS", "MTLS_S2A"},
			},
			want: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := isDirectPathBoundTokenEnabled(tt.opts); got != tt.want {
				t.Fatalf("isDirectPathBoundTokenEnabled() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestParseTarget(t *testing.T) {
	for _, tc := range []struct {
		input     string
		wantHost  string
		wantQuery map[string][]string
		wantErr   bool
	}{
		{
			input:    "storage.googleapis.com:443",
			wantHost: "storage.googleapis.com",
		},
		{
			input:    "storage.googleapis.com",
			wantHost: "storage.googleapis.com",
		},
		{
			input:    "dns:///storage.googleapis.com:443",
			wantHost: "storage.googleapis.com",
		},
		{
			input:    "google-c2p:///storage.googleapis.com",
			wantHost: "storage.googleapis.com",
		},
		{
			input:    "google-c2p:///storage-direct.googleapis.com?force-xds",
			wantHost: "storage-direct.googleapis.com",
			wantQuery: map[string][]string{
				"force-xds": {""},
			},
		},
		{
			input:    "google-c2p:///storage-direct.googleapis.com?foo=bar&force-xds",
			wantHost: "storage-direct.googleapis.com",
			wantQuery: map[string][]string{
				"foo":       {"bar"},
				"force-xds": {""},
			},
		},
		{
			input:    "STORAGE.GOOGLEAPIS.COM:443",
			wantHost: "storage.googleapis.com",
		},
		{input: "", wantErr: true},
		{input: "dns:///", wantErr: true},
		{input: "google-c2p:///", wantErr: true},
		{input: ":443", wantErr: true},
		{input: "[storage.googleapis.com]:443", wantErr: true},
		{input: "[::1]:8080", wantErr: true},
		{input: "[::1]", wantErr: true},
		{input: "https://storage.googleapis.com:443", wantErr: true},
		{input: "dns://8.8.8.8/storage.googleapis.com:443", wantErr: true},
		{input: "google-c2p://8.8.8.8/storage.googleapis.com", wantErr: true},
		{input: "evil.com@storage.googleapis.com:443", wantErr: true},
		{input: "dns:///evil.com@storage.googleapis.com:443", wantErr: true},
		{input: "google-c2p:///evil.com@storage.googleapis.com?force-xds", wantErr: true},
		{input: "evil.com/storage.googleapis.com:443", wantErr: true},
		{input: "storage.googleapis.com:443/evil", wantErr: true},
		{input: "storage.googleapis.com:443?foo=bar", wantErr: true},
		{input: "dns:///storage.googleapis.com:443?foo=bar", wantErr: true},
		{input: "google-c2p:///storage.googleapis.com?force-xds#frag", wantErr: true},
		{input: "foo:bar:baz.googleapis.com", wantErr: true},
		{input: "google-c2p:///storage.googleapis.com?%zz", wantErr: true},
		{input: "google-c2p:///storage.googleapis.com\t", wantErr: true},
	} {
		t.Run(tc.input, func(t *testing.T) {
			gotHost, gotQuery, err := parseTarget(tc.input)
			if (err != nil) != tc.wantErr {
				t.Fatalf("parseTarget(%q) err = %v, wantErr = %v", tc.input, err, tc.wantErr)
			}
			if err != nil {
				return
			}
			if gotHost != tc.wantHost {
				t.Errorf("parseTarget(%q) host = %q, want %q", tc.input, gotHost, tc.wantHost)
			}
			if len(gotQuery) != len(tc.wantQuery) {
				t.Errorf("parseTarget(%q) query = %v, want %v", tc.input, gotQuery, tc.wantQuery)
			}
			for k, wantVs := range tc.wantQuery {
				gotVs := gotQuery[k]
				if !reflect.DeepEqual(gotVs, wantVs) {
					t.Errorf("parseTarget(%q) query[%q] = %v, want %v", tc.input, k, gotVs, wantVs)
				}
			}
		})
	}
}

func TestEncodeQuery(t *testing.T) {
	for _, tc := range []struct {
		name  string
		query url.Values
		want  string
	}{
		{
			name:  "empty",
			query: url.Values{},
			want:  "",
		},
		{
			name:  "nil slice key omits equals sign",
			query: url.Values{"force-xds": nil},
			want:  "force-xds",
		},
		{
			name:  "empty string value omits equals sign",
			query: url.Values{"force-xds": {""}},
			want:  "force-xds",
		},
		{
			name:  "single key-value pair",
			query: url.Values{"foo": {"bar"}},
			want:  "foo=bar",
		},
		{
			name:  "multiple sorted key-value pairs",
			query: url.Values{"b": {"2"}, "a": {"1"}},
			want:  "a=1&b=2",
		},
		{
			name:  "repeated key values",
			query: url.Values{"a": {"1", "2"}},
			want:  "a=1&a=2",
		},
		{
			name:  "bare flag mixed with key-value pairs",
			query: url.Values{"force-xds": nil, "a": {"1"}, "z": {"2"}},
			want:  "a=1&force-xds&z=2",
		},
		{
			name:  "escapes keys and values",
			query: url.Values{"a b": {"c=d"}},
			want:  "a+b=c%3Dd",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := encodeQuery(tc.query); got != tc.want {
				t.Errorf("encodeQuery(%v) = %q, want %q", tc.query, got, tc.want)
			}
		})
	}
}

func TestHasUniverseDomainHost(t *testing.T) {
	tests := []struct {
		name           string
		endpoint       string
		universeDomain string
		want           bool
	}{
		{name: "host_with_port", endpoint: "storage.googleapis.com:443", universeDomain: "googleapis.com", want: true},
		{name: "host_without_port", endpoint: "storage.googleapis.com", universeDomain: "googleapis.com", want: true},
		{name: "exact_universe_domain_with_port", endpoint: "googleapis.com:443", universeDomain: "googleapis.com", want: true},
		{name: "exact_universe_domain", endpoint: "googleapis.com", universeDomain: "googleapis.com", want: true},
		{name: "sandbox_subdomain", endpoint: "storage-preprod.sandbox.googleapis.com:443", universeDomain: "googleapis.com", want: true},
		{name: "dns_scheme_with_port", endpoint: "dns:///storage.googleapis.com:443", universeDomain: "googleapis.com", want: true},
		{name: "google_c2p_scheme_with_query", endpoint: "google-c2p:///storage-direct.googleapis.com?force-xds", universeDomain: "googleapis.com", want: true},
		{name: "uppercase_host", endpoint: "STORAGE.GOOGLEAPIS.COM:443", universeDomain: "googleapis.com", want: true},
		{name: "mismatched_universe_and_endpoint", endpoint: "storage.example.com:443", universeDomain: "googleapis.com", want: false},
		{name: "lookalike_suffix_domain", endpoint: "storage.googleapis.com.evil.com:443", universeDomain: "googleapis.com", want: false},
		{name: "missing_dot_boundary", endpoint: "evilgoogleapis.com:443", universeDomain: "googleapis.com", want: false},
		{name: "leading_dot", endpoint: ".googleapis.com:443", universeDomain: "googleapis.com", want: false},
		{name: "empty_label", endpoint: "foo..googleapis.com:443", universeDomain: "googleapis.com", want: false},
		{name: "localhost", endpoint: "localhost:8080", universeDomain: "googleapis.com", want: false},
		{name: "ipv4_loopback", endpoint: "127.0.0.1:8080", universeDomain: "googleapis.com", want: false},
		{name: "invalid_target", endpoint: "evil.com@storage.googleapis.com:443", universeDomain: "googleapis.com", want: false},
		{name: "empty_universe_domain", endpoint: "storage.googleapis.com:443", universeDomain: "", want: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := hasUniverseDomainHost(tc.endpoint, tc.universeDomain); got != tc.want {
				t.Errorf("hasUniverseDomainHost(%q, %q) = %v, want %v", tc.endpoint, tc.universeDomain, got, tc.want)
			}
		})
	}
}

func TestInterconnectHostAndAuthority(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		host                  string
		wantTargetHost        string
		wantAuthorityOverride string
	}{
		{
			name:           "storage host is rewritten and keeps derived authority",
			host:           "storage.googleapis.com",
			wantTargetHost: "storage-direct.googleapis.com",
		},
		{
			name:           "storage-direct host keeps derived authority",
			host:           "storage-direct.googleapis.com",
			wantTargetHost: "storage-direct.googleapis.com",
		},
		{
			name:                  "other service host is rewritten and overridden",
			host:                  "spanner.googleapis.com",
			wantTargetHost:        "spanner-direct.googleapis.com",
			wantAuthorityOverride: "spanner.googleapis.com",
		},
		{
			name:                  "other service -direct host is overridden",
			host:                  "spanner-direct.googleapis.com",
			wantTargetHost:        "spanner-direct.googleapis.com",
			wantAuthorityOverride: "spanner.googleapis.com",
		},
		{
			name:           "preprod storage host is rewritten and keeps derived authority",
			host:           "storage-preprod.sandbox.googleapis.com",
			wantTargetHost: "storage-preprod-direct.sandbox.googleapis.com",
		},
		{
			name:           "preprod storage-direct host keeps derived authority",
			host:           "storage-preprod-direct.sandbox.googleapis.com",
			wantTargetHost: "storage-preprod-direct.sandbox.googleapis.com",
		},
		{
			// -direct is inserted after the first label, mirroring how the
			// override removes it.
			name:                  "other multi-label host is rewritten after its first label and overridden",
			host:                  "foo.sandbox.googleapis.com",
			wantTargetHost:        "foo-direct.sandbox.googleapis.com",
			wantAuthorityOverride: "foo.sandbox.googleapis.com",
		},
		{
			name:           "uppercase storage host is normalized and keeps derived authority",
			host:           "STORAGE.GOOGLEAPIS.COM",
			wantTargetHost: "storage-direct.googleapis.com",
		},
		{
			name:                  "uppercase other service host is normalized, rewritten, and overridden",
			host:                  "SPANNER.GOOGLEAPIS.COM",
			wantTargetHost:        "spanner-direct.googleapis.com",
			wantAuthorityOverride: "spanner.googleapis.com",
		},
		{
			name:           "non-googleapis host is unchanged",
			host:           "localhost",
			wantTargetHost: "localhost",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gotTargetHost, gotAuthorityOverride := interconnectHostAndAuthority(tc.host)
			if gotTargetHost != tc.wantTargetHost || gotAuthorityOverride != tc.wantAuthorityOverride {
				t.Errorf("interconnectHostAndAuthority(%q) = (%q, %q), want (%q, %q)", tc.host, gotTargetHost, gotAuthorityOverride, tc.wantTargetHost, tc.wantAuthorityOverride)
			}
		})
	}
}

func TestEvaluateDirectPath(t *testing.T) {
	tests := []struct {
		name             string
		endpoint         string
		opts             *Options
		creds            *auth.Credentials
		disableEnv       string
		interconnectEnv  string
		udEnv            string
		gce              bool
		mdsUD            string
		mdsErr           error
		want             bool
		wantReason       string
		wantComputeToken bool
	}{
		{
			name:     "gdu_gce_adc",
			endpoint: "storage.googleapis.com:443",
			opts:     &Options{InternalOptions: &InternalOptions{EnableDirectPath: true}},
			creds: auth.NewCredentials(&auth.CredentialsOptions{
				TokenProvider:          defaultComputeTokenProvider(),
				UniverseDomainProvider: internal.StaticCredentialsProperty("googleapis.com"),
			}),
			gce:              true,
			mdsUD:            "googleapis.com",
			want:             true,
			wantComputeToken: true,
		},
		{
			name:     "gdu_gce_adc_with_trailing_newline",
			endpoint: "storage.googleapis.com:443",
			opts:     &Options{InternalOptions: &InternalOptions{EnableDirectPath: true}},
			creds: auth.NewCredentials(&auth.CredentialsOptions{
				TokenProvider:          defaultComputeTokenProvider(),
				UniverseDomainProvider: internal.StaticCredentialsProperty("googleapis.com\n"),
			}),
			gce:              true,
			mdsUD:            "googleapis.com\n",
			want:             true,
			wantComputeToken: true,
		},
		{
			name:     "gdu_gce_adc_explicit_universe_domain",
			endpoint: "storage.googleapis.com:443",
			opts: &Options{
				UniverseDomain:  "googleapis.com",
				InternalOptions: &InternalOptions{EnableDirectPath: true},
			},
			creds:            auth.NewCredentials(&auth.CredentialsOptions{TokenProvider: defaultComputeTokenProvider()}),
			gce:              true,
			mdsUD:            "googleapis.com",
			want:             true,
			wantComputeToken: true,
		},
		{
			name:             "gdu_gce_adc_dns_scheme",
			endpoint:         "dns:///storage.googleapis.com:443",
			opts:             &Options{InternalOptions: &InternalOptions{EnableDirectPath: true}},
			creds:            auth.NewCredentials(&auth.CredentialsOptions{TokenProvider: defaultComputeTokenProvider()}),
			gce:              true,
			mdsUD:            "googleapis.com",
			want:             true,
			wantComputeToken: true,
		},
		{
			name:            "opts_nil_even_with_interconnect_env",
			endpoint:        "storage.googleapis.com:443",
			interconnectEnv: "true",
			want:            false,
			wantReason:      directPathNotEnabledReason,
		},
		{
			name:            "internal_options_nil_even_with_interconnect_env",
			endpoint:        "storage.googleapis.com:443",
			opts:            &Options{},
			interconnectEnv: "true",
			want:            false,
			wantReason:      directPathNotEnabledReason,
		},
		{
			name:            "direct_path_disabled_even_with_interconnect_env",
			endpoint:        "storage.googleapis.com:443",
			opts:            &Options{InternalOptions: &InternalOptions{}},
			creds:           auth.NewCredentials(&auth.CredentialsOptions{TokenProvider: defaultComputeTokenProvider()}),
			interconnectEnv: "true",
			gce:             true,
			mdsUD:           "googleapis.com",
			want:            false,
			wantReason:      directPathNotEnabledReason,
		},
		{
			name:       "disabled_by_env",
			endpoint:   "storage.googleapis.com:443",
			opts:       &Options{InternalOptions: &InternalOptions{EnableDirectPath: true}},
			creds:      auth.NewCredentials(&auth.CredentialsOptions{TokenProvider: defaultComputeTokenProvider()}),
			disableEnv: "true",
			gce:        true,
			mdsUD:      "googleapis.com",
			want:       false,
		},
		{
			name:     "empty_endpoint_no_warning",
			endpoint: "",
			opts:     &Options{InternalOptions: &InternalOptions{EnableDirectPath: true}},
			creds:    auth.NewCredentials(&auth.CredentialsOptions{TokenProvider: defaultComputeTokenProvider()}),
			gce:      true,
			mdsUD:    "googleapis.com",
			want:     false,
		},
		{
			name:     "unsupported_scheme_no_warning",
			endpoint: "https://storage.googleapis.com:443",
			opts:     &Options{InternalOptions: &InternalOptions{EnableDirectPath: true}},
			creds:    auth.NewCredentials(&auth.CredentialsOptions{TokenProvider: defaultComputeTokenProvider()}),
			gce:      true,
			mdsUD:    "googleapis.com",
			want:     false,
		},
		{
			name:     "localhost_emulator_no_warning",
			endpoint: "localhost:8080",
			opts:     &Options{InternalOptions: &InternalOptions{EnableDirectPath: true}},
			creds:    auth.NewCredentials(&auth.CredentialsOptions{TokenProvider: defaultComputeTokenProvider()}),
			gce:      true,
			mdsUD:    "googleapis.com",
			want:     false,
		},
		{
			name:     "ipv4_emulator_no_warning",
			endpoint: "127.0.0.1:8080",
			opts:     &Options{InternalOptions: &InternalOptions{EnableDirectPath: true}},
			creds:    auth.NewCredentials(&auth.CredentialsOptions{TokenProvider: defaultComputeTokenProvider()}),
			gce:      true,
			mdsUD:    "googleapis.com",
			want:     false,
		},
		{
			name:     "ipv6_emulator_no_warning",
			endpoint: "[::1]:8080",
			opts:     &Options{InternalOptions: &InternalOptions{EnableDirectPath: true}},
			creds:    auth.NewCredentials(&auth.CredentialsOptions{TokenProvider: defaultComputeTokenProvider()}),
			gce:      true,
			mdsUD:    "googleapis.com",
			want:     false,
		},
		{
			name:     "tpc_gce_adc_without_client_universe_domain",
			endpoint: "storage.googleapis.com:443",
			opts:     &Options{InternalOptions: &InternalOptions{EnableDirectPath: true}},
			creds: auth.NewCredentials(&auth.CredentialsOptions{
				TokenProvider:          defaultComputeTokenProvider(),
				UniverseDomainProvider: internal.StaticCredentialsProperty("example.com"),
			}),
			gce:        true,
			mdsUD:      "example.com",
			want:       false,
			wantReason: directPathUnsupportedUniverseReason,
		},
		{
			name:     "tpc_gce_adc_with_trailing_newline",
			endpoint: "storage.googleapis.com:443",
			opts:     &Options{InternalOptions: &InternalOptions{EnableDirectPath: true}},
			creds: auth.NewCredentials(&auth.CredentialsOptions{
				TokenProvider:          defaultComputeTokenProvider(),
				UniverseDomainProvider: internal.StaticCredentialsProperty("example.com\n"),
			}),
			gce:        true,
			mdsUD:      "example.com",
			want:       false,
			wantReason: directPathUnsupportedUniverseReason,
		},
		{
			name:     "creds_universe_domain_error_fails_closed",
			endpoint: "storage.googleapis.com:443",
			opts:     &Options{InternalOptions: &InternalOptions{EnableDirectPath: true}},
			creds: auth.NewCredentials(&auth.CredentialsOptions{
				TokenProvider: defaultComputeTokenProvider(),
				UniverseDomainProvider: auth.CredentialsPropertyFunc(func(context.Context) (string, error) {
					return "", errors.New("mds unavailable")
				}),
			}),
			gce:        true,
			mdsUD:      "googleapis.com",
			want:       false,
			wantReason: directPathUDLookupErrReason + ": mds unavailable",
		},
		{
			name:       "creds_without_ud_provider_blocked_by_tpc_mds",
			endpoint:   "storage.googleapis.com:443",
			opts:       &Options{InternalOptions: &InternalOptions{EnableDirectPath: true}},
			creds:      auth.NewCredentials(&auth.CredentialsOptions{TokenProvider: defaultComputeTokenProvider()}),
			gce:        true,
			mdsUD:      "example.com",
			want:       false,
			wantReason: directPathUnsupportedUniverseReason,
		},
		{
			name:       "creds_without_ud_provider_mds_error_fails_closed",
			endpoint:   "storage.googleapis.com:443",
			opts:       &Options{InternalOptions: &InternalOptions{EnableDirectPath: true}},
			creds:      auth.NewCredentials(&auth.CredentialsOptions{TokenProvider: defaultComputeTokenProvider()}),
			gce:        true,
			mdsErr:     errors.New("mds error"),
			want:       false,
			wantReason: directPathUDLookupErrReason + ": mds error",
		},
		{
			name:             "creds_without_ud_provider_allowed_by_gdu_mds",
			endpoint:         "storage.googleapis.com:443",
			opts:             &Options{InternalOptions: &InternalOptions{EnableDirectPath: true}},
			creds:            auth.NewCredentials(&auth.CredentialsOptions{TokenProvider: defaultComputeTokenProvider()}),
			gce:              true,
			mdsUD:            "googleapis.com",
			want:             true,
			wantComputeToken: true,
		},
		{
			name:     "gdu_wrapped_ud_provider_blocked_by_tpc_mds",
			endpoint: "storage.googleapis.com:443",
			opts:     &Options{InternalOptions: &InternalOptions{EnableDirectPath: true}},
			creds: auth.NewCredentials(&auth.CredentialsOptions{
				TokenProvider:          defaultComputeTokenProvider(),
				UniverseDomainProvider: internal.StaticCredentialsProperty("googleapis.com"),
			}),
			gce:        true,
			mdsUD:      "example.com",
			want:       false,
			wantReason: directPathUnsupportedUniverseReason,
		},
		{
			name:     "tpc_endpoint_without_client_universe_domain",
			endpoint: "storage.example.com:443",
			opts:     &Options{InternalOptions: &InternalOptions{EnableDirectPath: true}},
			creds: auth.NewCredentials(&auth.CredentialsOptions{
				TokenProvider:          defaultComputeTokenProvider(),
				UniverseDomainProvider: internal.StaticCredentialsProperty("googleapis.com"),
			}),
			gce:        true,
			mdsUD:      "googleapis.com",
			want:       false,
			wantReason: directPathUnsupportedUniverseReason,
		},
		{
			name:     "tpc_client_universe_domain_with_gdu_endpoint",
			endpoint: "storage.googleapis.com:443",
			opts: &Options{
				UniverseDomain:  "example.com",
				InternalOptions: &InternalOptions{EnableDirectPath: true},
			},
			creds: auth.NewCredentials(&auth.CredentialsOptions{
				TokenProvider:          defaultComputeTokenProvider(),
				UniverseDomainProvider: internal.StaticCredentialsProperty("googleapis.com"),
			}),
			gce:        true,
			mdsUD:      "googleapis.com",
			want:       false,
			wantReason: directPathUnsupportedUniverseReason,
		},
		{
			name:     "tpc_env_var_with_gdu_endpoint",
			endpoint: "storage.googleapis.com:443",
			opts:     &Options{InternalOptions: &InternalOptions{EnableDirectPath: true}},
			creds: auth.NewCredentials(&auth.CredentialsOptions{
				TokenProvider:          defaultComputeTokenProvider(),
				UniverseDomainProvider: internal.StaticCredentialsProperty("googleapis.com"),
			}),
			udEnv:      "example.com",
			gce:        true,
			mdsUD:      "googleapis.com",
			want:       false,
			wantReason: directPathUnsupportedUniverseReason,
		},
		{
			name:       "not_on_gce",
			endpoint:   "storage.googleapis.com:443",
			opts:       &Options{InternalOptions: &InternalOptions{EnableDirectPath: true}},
			creds:      auth.NewCredentials(&auth.CredentialsOptions{TokenProvider: defaultComputeTokenProvider()}),
			gce:        false,
			want:       false,
			wantReason: directPathNotOnGCEReason,
		},
		{
			name:       "nil_creds",
			endpoint:   "storage.googleapis.com:443",
			opts:       &Options{InternalOptions: &InternalOptions{EnableDirectPath: true}},
			gce:        true,
			want:       false,
			wantReason: directPathIncompatibleCredReason,
		},
		{
			name:       "creds_with_nil_token_provider",
			endpoint:   "storage.googleapis.com:443",
			opts:       &Options{InternalOptions: &InternalOptions{EnableDirectPath: true}},
			creds:      &auth.Credentials{},
			gce:        true,
			want:       false,
			wantReason: directPathIncompatibleCredReason,
		},
		{
			name:       "non_compute_token_provider_disallowed",
			endpoint:   "storage.googleapis.com:443",
			opts:       &Options{InternalOptions: &InternalOptions{EnableDirectPath: true}},
			creds:      auth.NewCredentials(&auth.CredentialsOptions{TokenProvider: nonComputeTokenProvider()}),
			gce:        true,
			mdsUD:      "googleapis.com",
			want:       false,
			wantReason: directPathIncompatibleCredReason,
		},
		{
			name:     "non_default_sa_compute_token_disallowed",
			endpoint: "storage.googleapis.com:443",
			opts:     &Options{InternalOptions: &InternalOptions{EnableDirectPath: true}},
			creds: auth.NewCredentials(&auth.CredentialsOptions{
				TokenProvider: &staticTP{
					tok: token(map[string]any{
						"auth.google.tokenSource":    "compute-metadata",
						"auth.google.serviceAccount": "custom@project.iam.gserviceaccount.com",
					}),
				},
			}),
			gce:        true,
			mdsUD:      "googleapis.com",
			want:       false,
			wantReason: directPathIncompatibleCredReason,
		},
		{
			name:       "token_provider_error_disallowed",
			endpoint:   "storage.googleapis.com:443",
			opts:       &Options{InternalOptions: &InternalOptions{EnableDirectPath: true}},
			creds:      auth.NewCredentials(&auth.CredentialsOptions{TokenProvider: &errTP{}}),
			gce:        true,
			mdsUD:      "googleapis.com",
			want:       false,
			wantReason: directPathIncompatibleCredReason,
		},
		{
			name:     "allow_non_default_sa_tpc_creds_rejected",
			endpoint: "storage.googleapis.com:443",
			opts: &Options{
				InternalOptions: &InternalOptions{
					EnableDirectPath:                true,
					EnableNonDefaultSAForDirectPath: true,
				},
			},
			creds: auth.NewCredentials(&auth.CredentialsOptions{
				TokenProvider:          nonComputeTokenProvider(),
				UniverseDomainProvider: internal.StaticCredentialsProperty("example.com"),
			}),
			gce:        true,
			mdsUD:      "googleapis.com",
			want:       false,
			wantReason: directPathUnsupportedUniverseReason,
		},
		{
			name:     "allow_non_default_sa_gdu_creds_on_tpc_vm_rejected",
			endpoint: "storage.googleapis.com:443",
			opts: &Options{
				InternalOptions: &InternalOptions{
					EnableDirectPath:                true,
					EnableNonDefaultSAForDirectPath: true,
				},
			},
			creds:      auth.NewCredentials(&auth.CredentialsOptions{TokenProvider: nonComputeTokenProvider()}),
			gce:        true,
			mdsUD:      "example.com",
			want:       false,
			wantReason: directPathUnsupportedUniverseReason,
		},
		{
			name:     "allow_non_default_sa_gdu_creds_on_gdu_vm_allowed",
			endpoint: "storage.googleapis.com:443",
			opts: &Options{
				InternalOptions: &InternalOptions{
					EnableDirectPath:                true,
					EnableNonDefaultSAForDirectPath: true,
				},
			},
			creds:            auth.NewCredentials(&auth.CredentialsOptions{TokenProvider: nonComputeTokenProvider()}),
			gce:              true,
			mdsUD:            "googleapis.com",
			want:             true,
			wantComputeToken: false,
		},
		{
			name:     "interconnect_non_default_client_universe_domain",
			endpoint: "storage.example.com:443",
			opts: &Options{
				UniverseDomain: "example.com",
				InternalOptions: &InternalOptions{
					EnableDirectPath:                    true,
					EnableDirectPathXds:                 true,
					EnableDirectPathXdsOverInterconnect: true,
				},
			},
			creds:      auth.NewCredentials(&auth.CredentialsOptions{TokenProvider: nonComputeTokenProvider()}),
			gce:        false,
			want:       false,
			wantReason: directPathInterconnectUnsupportedUDReason,
		},
		{
			name:     "interconnect_nil_creds",
			endpoint: "storage-direct.googleapis.com:443",
			opts: &Options{
				InternalOptions: &InternalOptions{
					EnableDirectPath:                    true,
					EnableDirectPathXds:                 true,
					EnableDirectPathXdsOverInterconnect: true,
				},
			},
			gce:        false,
			want:       false,
			wantReason: directPathInterconnectInvalidCredsReason,
		},
		{
			name:     "interconnect_nil_token_provider",
			endpoint: "storage-direct.googleapis.com:443",
			opts: &Options{
				InternalOptions: &InternalOptions{
					EnableDirectPath:                    true,
					EnableDirectPathXds:                 true,
					EnableDirectPathXdsOverInterconnect: true,
				},
			},
			creds:      &auth.Credentials{},
			gce:        false,
			want:       false,
			wantReason: directPathInterconnectInvalidCredsReason,
		},
		{
			name:     "interconnect_tpc_creds_rejected",
			endpoint: "storage.googleapis.com:443",
			opts: &Options{
				InternalOptions: &InternalOptions{
					EnableDirectPath:                    true,
					EnableDirectPathXds:                 true,
					EnableDirectPathXdsOverInterconnect: true,
				},
			},
			creds: auth.NewCredentials(&auth.CredentialsOptions{
				TokenProvider:          nonComputeTokenProvider(),
				UniverseDomainProvider: internal.StaticCredentialsProperty("example.com"),
			}),
			gce:        false,
			want:       false,
			wantReason: directPathInterconnectUnsupportedUDReason,
		},
		{
			name:     "interconnect_creds_ud_error_fails_closed",
			endpoint: "storage.googleapis.com:443",
			opts: &Options{
				InternalOptions: &InternalOptions{
					EnableDirectPath:                    true,
					EnableDirectPathXds:                 true,
					EnableDirectPathXdsOverInterconnect: true,
				},
			},
			creds: auth.NewCredentials(&auth.CredentialsOptions{
				TokenProvider: nonComputeTokenProvider(),
				UniverseDomainProvider: auth.CredentialsPropertyFunc(func(context.Context) (string, error) {
					return "", errors.New("ud error")
				}),
			}),
			gce:        false,
			want:       false,
			wantReason: directPathInterconnectUDLookupErrReason + ": ud error",
		},
		{
			name:     "interconnect_gdu_creds_off_gce_allowed",
			endpoint: "storage.googleapis.com:443",
			opts: &Options{
				InternalOptions: &InternalOptions{
					EnableDirectPath:                    true,
					EnableDirectPathXds:                 true,
					EnableDirectPathXdsOverInterconnect: true,
				},
			},
			creds: auth.NewCredentials(&auth.CredentialsOptions{
				TokenProvider:          nonComputeTokenProvider(),
				UniverseDomainProvider: internal.StaticCredentialsProperty("googleapis.com"),
			}),
			gce:              false,
			want:             true,
			wantComputeToken: false,
		},
		{
			name:     "interconnect_on_tpc_gce_vm_raw_creds_rejected",
			endpoint: "storage.googleapis.com:443",
			opts: &Options{
				InternalOptions: &InternalOptions{
					EnableDirectPath:                    true,
					EnableDirectPathXds:                 true,
					EnableDirectPathXdsOverInterconnect: true,
				},
			},
			creds:      auth.NewCredentials(&auth.CredentialsOptions{TokenProvider: defaultComputeTokenProvider()}),
			gce:        true,
			mdsUD:      "example.com",
			want:       false,
			wantReason: directPathInterconnectUnsupportedUDReason,
		},
		{
			name:     "interconnect_on_tpc_gce_vm_gdu_sa_rejected",
			endpoint: "storage-direct.googleapis.com:443",
			opts: &Options{
				InternalOptions: &InternalOptions{
					EnableDirectPath:    true,
					EnableDirectPathXds: true,
				},
			},
			creds: auth.NewCredentials(&auth.CredentialsOptions{
				TokenProvider:          nonComputeTokenProvider(),
				UniverseDomainProvider: internal.StaticCredentialsProperty("googleapis.com"),
			}),
			gce:        true,
			mdsUD:      "example.com",
			want:       false,
			wantReason: directPathInterconnectUnsupportedUDReason,
		},
		{
			name:     "interconnect_on_gce_vm_mds_error_fails_closed",
			endpoint: "storage.googleapis.com:443",
			opts: &Options{
				InternalOptions: &InternalOptions{
					EnableDirectPath:                    true,
					EnableDirectPathXds:                 true,
					EnableDirectPathXdsOverInterconnect: true,
				},
			},
			creds: auth.NewCredentials(&auth.CredentialsOptions{
				TokenProvider:          nonComputeTokenProvider(),
				UniverseDomainProvider: internal.StaticCredentialsProperty("googleapis.com"),
			}),
			gce:        true,
			mdsErr:     errors.New("mds error"),
			want:       false,
			wantReason: directPathInterconnectUDLookupErrReason + ": mds error",
		},
		{
			name:     "interconnect_on_gdu_gce_vm_allowed",
			endpoint: "storage.googleapis.com:443",
			opts: &Options{
				InternalOptions: &InternalOptions{
					EnableDirectPath:                    true,
					EnableDirectPathXds:                 true,
					EnableDirectPathXdsOverInterconnect: true,
				},
			},
			creds: auth.NewCredentials(&auth.CredentialsOptions{
				TokenProvider:          nonComputeTokenProvider(),
				UniverseDomainProvider: internal.StaticCredentialsProperty("googleapis.com"),
			}),
			gce:              true,
			mdsUD:            "googleapis.com",
			want:             true,
			wantComputeToken: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(disableDirectPathEnvVar, tc.disableEnv)
			t.Setenv(enableDirectPathXdsOverInterconnectEnvVar, tc.interconnectEnv)
			t.Setenv(internal.UniverseDomainEnvVar, tc.udEnv)
			stubGCEState(t, tc.gce, tc.mdsUD, tc.mdsErr)

			gotReason, got, gotComputeToken := evaluateDirectPath(t.Context(), tc.endpoint, tc.opts, tc.creds)
			if got != tc.want || gotReason != tc.wantReason || gotComputeToken != tc.wantComputeToken {
				t.Errorf("evaluateDirectPath(%q) = (%q, %v, %v), want (%q, %v, %v)",
					tc.endpoint, gotReason, got, gotComputeToken, tc.wantReason, tc.want, tc.wantComputeToken)
			}
		})
	}
}

func TestLogDirectPathMisconfig(t *testing.T) {
	tests := []struct {
		name     string
		xdsEnv   string
		opts     *Options
		endpoint string
		reason   string
		wantLog  string
	}{
		{
			name:     "nil options does not log",
			endpoint: "storage.googleapis.com:443",
			reason:   directPathNotEnabledReason,
		},
		{
			name:     "empty reason does not log",
			opts:     &Options{InternalOptions: &InternalOptions{EnableDirectPathXds: true}},
			endpoint: "storage.googleapis.com:443",
			reason:   "",
		},
		{
			name:     "neither xds nor interconnect does not log",
			opts:     &Options{InternalOptions: &InternalOptions{EnableDirectPath: true}},
			endpoint: "storage.googleapis.com:443",
			reason:   directPathNotOnGCEReason,
		},
		{
			name:     "xds option logs reason",
			opts:     &Options{InternalOptions: &InternalOptions{EnableDirectPathXds: true}},
			endpoint: "storage.googleapis.com:443",
			reason:   directPathNotOnGCEReason,
			wantLog:  directPathNotOnGCEReason,
		},
		{
			name:     "xds env logs reason",
			xdsEnv:   "true",
			opts:     &Options{InternalOptions: &InternalOptions{}},
			endpoint: "storage.googleapis.com:443",
			reason:   directPathNotEnabledReason,
			wantLog:  directPathNotEnabledReason,
		},
		{
			name:     "interconnect option logs reason",
			opts:     &Options{InternalOptions: &InternalOptions{EnableDirectPathXdsOverInterconnect: true}},
			endpoint: "storage.googleapis.com:443",
			reason:   directPathInterconnectInvalidCredsReason,
			wantLog:  directPathInterconnectInvalidCredsReason,
		},
		{
			name:     "interconnect endpoint logs reason",
			opts:     &Options{InternalOptions: &InternalOptions{}},
			endpoint: "storage-direct.googleapis.com:443",
			reason:   directPathInterconnectUnsupportedUDReason,
			wantLog:  directPathInterconnectUnsupportedUDReason,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(enableDirectPathXdsEnvVar, tc.xdsEnv)
			t.Setenv(enableDirectPathXdsOverInterconnectEnvVar, "")
			logRateLimiter = rate.Sometimes{Interval: time.Second}
			t.Cleanup(func() {
				logRateLimiter = rate.Sometimes{Interval: time.Second}
			})

			var logOutput bytes.Buffer
			if tc.opts != nil {
				tc.opts.Logger = slog.New(slog.NewTextHandler(&logOutput, nil))
			}

			logDirectPathMisconfig(tc.opts, tc.endpoint, tc.reason)
			if tc.wantLog == "" {
				if logOutput.Len() != 0 {
					t.Errorf("logDirectPathMisconfig() logged %q, want empty output", logOutput.String())
				}
				return
			}
			if !strings.Contains(logOutput.String(), tc.wantLog) {
				t.Errorf("logDirectPathMisconfig() logged %q, want substring %q", logOutput.String(), tc.wantLog)
			}
		})
	}
}

// tlsCredsType is the dynamic type of plain TLS transport credentials. The
// Google Default transport credentials also report "tls" from Info() while
// selecting ALTS per cluster during the handshake, so tests compare types.
var tlsCredsType = reflect.TypeOf(grpccreds.NewTLS(nil))

// TestDirectPathCredentialsBundle verifies the credentials bundle selected for
// a DirectPath channel. Over Interconnect the bundle uses plain TLS transport
// credentials and the given per-RPC credentials, without probing the token
// source for ALTS hard-bound tokens. Otherwise the Google Default bundle is
// used, adding ALTS hard-bound per-RPC credentials when the token comes from
// the GCE metadata server's default service account.
func TestDirectPathCredentialsBundle(t *testing.T) {
	perRPCCreds := &grpcCredentialsProvider{endpoint: "storage.googleapis.com:443"}
	for _, tc := range []struct {
		name                string
		interconnect        bool
		baseTP              auth.TokenProvider
		knownComputeToken   bool
		credsFile           string
		wantTokenCalls      int
		wantALTSPerRPCCreds bool
		wantErr             bool
	}{
		{
			name:           "interconnect uses TLS without probing the GCE token source",
			interconnect:   true,
			baseTP:         defaultComputeTokenProvider(),
			wantTokenCalls: 0,
		},
		{
			name:           "directpath without a GCE token omits ALTS hard-bound credentials",
			interconnect:   false,
			baseTP:         &errTP{},
			wantTokenCalls: 1,
		},
		{
			name:                "directpath with a GCE token adds ALTS hard-bound credentials",
			interconnect:        false,
			baseTP:              defaultComputeTokenProvider(),
			wantTokenCalls:      1,
			wantALTSPerRPCCreds: true,
		},
		{
			name:                "directpath with knownComputeToken skips token probe",
			interconnect:        false,
			baseTP:              &errTP{},
			knownComputeToken:   true,
			wantTokenCalls:      0,
			wantALTSPerRPCCreds: true,
		},
		{
			name:              "directpath ALTS DetectDefault error returns error",
			interconnect:      false,
			baseTP:            defaultComputeTokenProvider(),
			knownComputeToken: true,
			credsFile:         filepath.Join(t.TempDir(), "nonexistent.json"),
			wantErr:           true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tp := &countingTP{base: tc.baseTP}
			creds := auth.NewCredentials(&auth.CredentialsOptions{TokenProvider: tp})
			credsFile := tc.credsFile
			if credsFile == "" {
				// Resolves the ALTS hard-bound credentials from a local file,
				// so the test does not reach the metadata server.
				credsFile = "../internal/testdata/sa.json"
			}
			opts := &Options{
				DetectOpts: &credentials.DetectOptions{
					CredentialsFile: credsFile,
				},
				InternalOptions: &InternalOptions{
					EnableDirectPath:                    true,
					EnableDirectPathXds:                 true,
					EnableDirectPathXdsOverInterconnect: tc.interconnect,
					AllowHardBoundTokens:                []string{"ALTS"},
				},
			}
			bundle, err := directPathCredentialsBundle(t.Context(), tc.interconnect, opts, "storage.googleapis.com:443", creds, perRPCCreds, nil, tc.knownComputeToken)
			if (err != nil) != tc.wantErr {
				t.Fatalf("directPathCredentialsBundle(interconnect=%v) err = %v, wantErr = %v", tc.interconnect, err, tc.wantErr)
			}
			if tc.wantErr {
				return
			}
			if tp.calls != tc.wantTokenCalls {
				t.Errorf("directPathCredentialsBundle(interconnect=%v) Token() calls = %d, want %d", tc.interconnect, tp.calls, tc.wantTokenCalls)
			}
			if _, ok := bundle.(*interconnectCredentials); ok != tc.interconnect {
				t.Errorf("directPathCredentialsBundle(interconnect=%v) = %T, want *interconnectCredentials=%v", tc.interconnect, bundle, tc.interconnect)
			}
			if got := reflect.TypeOf(bundle.TransportCredentials()); (got == tlsCredsType) != tc.interconnect {
				t.Errorf("directPathCredentialsBundle(interconnect=%v).TransportCredentials() type = %v, want plain TLS (%v)=%v", tc.interconnect, got, tlsCredsType, tc.interconnect)
			}
			gotPerRPC := bundle.PerRPCCredentials()
			if gotALTS := gotPerRPC != grpccreds.PerRPCCredentials(perRPCCreds); gotALTS != tc.wantALTSPerRPCCreds {
				t.Errorf("directPathCredentialsBundle(interconnect=%v).PerRPCCredentials() = %T, want wrapped with ALTS hard-bound credentials=%v", tc.interconnect, gotPerRPC, tc.wantALTSPerRPCCreds)
			}
		})
	}
}

func TestDirectPathCredentialsBundle_ALTSPerRPCCredsUniverseDomain(t *testing.T) {
	tests := []struct {
		name      string
		clientUD  string
		envUD     string
		credsFile string
		wantErr   bool
	}{
		{
			name:      "matching_non_default_universe_domain_succeeds",
			clientUD:  "example.com",
			credsFile: "../internal/testdata/sa_universe_domain.json",
			wantErr:   false,
		},
		{
			name:      "mismatched_client_universe_domain_rejected",
			clientUD:  "example.com",
			credsFile: "../internal/testdata/sa.json",
			wantErr:   true,
		},
		{
			name:      "mismatched_env_universe_domain_rejected",
			envUD:     "example.com",
			credsFile: "../internal/testdata/sa.json",
			wantErr:   true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(internal.UniverseDomainEnvVar, tc.envUD)
			creds := auth.NewCredentials(&auth.CredentialsOptions{
				TokenProvider: defaultComputeTokenProvider(),
			})
			perRPCCreds := &grpcCredentialsProvider{
				creds:                creds,
				endpoint:             "storage.googleapis.com:443",
				clientUniverseDomain: tc.clientUD,
			}
			opts := &Options{
				UniverseDomain: tc.clientUD,
				DetectOpts: &credentials.DetectOptions{
					CredentialsFile:  tc.credsFile,
					Audience:         "https://storage.example.com/",
					UseSelfSignedJWT: true,
				},
				InternalOptions: &InternalOptions{
					EnableDirectPath:     true,
					EnableDirectPathXds:  true,
					AllowHardBoundTokens: []string{"ALTS"},
				},
			}
			bundle, err := directPathCredentialsBundle(t.Context(), false, opts, "storage.googleapis.com:443", creds, perRPCCreds, nil, false)
			if err != nil {
				t.Fatalf("directPathCredentialsBundle() unexpected error: %v", err)
			}
			altsCtx := grpccreds.NewContextWithRequestInfo(t.Context(), grpccreds.RequestInfo{
				AuthInfo: fakeALTSAuthInfo{},
			})
			md, err := bundle.PerRPCCredentials().GetRequestMetadata(altsCtx, "https://storage.example.com/")
			if (err != nil) != tc.wantErr {
				t.Fatalf("ALTSPerRPCCreds.GetRequestMetadata() err = %v, wantErr = %v", err, tc.wantErr)
			}
			if !tc.wantErr && md["authorization"] == "" {
				t.Errorf("ALTSPerRPCCreds.GetRequestMetadata() missing authorization header")
			}
		})
	}
}

func TestDirectPathCredentialsBundle_ALTSPerRPCCredsMetadata(t *testing.T) {
	t.Setenv(internal.UniverseDomainEnvVar, "")
	creds := auth.NewCredentials(&auth.CredentialsOptions{
		TokenProvider: defaultComputeTokenProvider(),
	})
	metadata := map[string]string{
		"x-custom":            "val",
		quotaProjectHeaderKey: "my-quota-project",
	}
	perRPCCreds := &grpcCredentialsProvider{
		creds:    creds,
		endpoint: "storage.googleapis.com:443",
		metadata: metadata,
	}
	opts := &Options{
		DetectOpts: &credentials.DetectOptions{
			CredentialsFile:  "../internal/testdata/sa.json",
			Audience:         "https://storage.googleapis.com/",
			UseSelfSignedJWT: true,
		},
		InternalOptions: &InternalOptions{
			EnableDirectPath:     true,
			EnableDirectPathXds:  true,
			AllowHardBoundTokens: []string{"ALTS"},
		},
	}
	bundle, err := directPathCredentialsBundle(t.Context(), false, opts, "storage.googleapis.com:443", creds, perRPCCreds, metadata, false)
	if err != nil {
		t.Fatalf("directPathCredentialsBundle() unexpected error: %v", err)
	}
	altsCtx := grpccreds.NewContextWithRequestInfo(t.Context(), grpccreds.RequestInfo{
		AuthInfo: fakeALTSAuthInfo{},
	})
	got, err := bundle.PerRPCCredentials().GetRequestMetadata(altsCtx, "https://storage.googleapis.com/")
	if err != nil {
		t.Fatalf("ALTSPerRPCCreds.GetRequestMetadata() unexpected error: %v", err)
	}
	if got["authorization"] == "" {
		t.Errorf("ALTSPerRPCCreds.GetRequestMetadata() missing authorization header")
	}
	for k, want := range metadata {
		if got[k] != want {
			t.Errorf("ALTSPerRPCCreds.GetRequestMetadata()[%q] = %q, want %q", k, got[k], want)
		}
	}
}

// TestInterconnectCredentials_NewWithMode verifies that every bundle mode keeps
// TLS transport credentials and the same per-RPC credentials. gRPC's RLS
// control channel requests fallback mode and relies on the per-RPC credentials
// attached to the bundle.
func TestInterconnectCredentials_NewWithMode(t *testing.T) {
	perRPCCreds := &grpcCredentialsProvider{endpoint: "storage.googleapis.com:443"}
	bundle := newInterconnectCredentials(perRPCCreds)
	for _, mode := range []string{"fallback", "balancer", "backend-from-balancer", "unknown"} {
		t.Run(mode, func(t *testing.T) {
			got, err := bundle.NewWithMode(mode)
			if err != nil {
				t.Fatalf("NewWithMode(%q) unexpected error: %v", mode, err)
			}
			if got == grpccreds.Bundle(bundle) {
				t.Fatalf("NewWithMode(%q) returned the receiver, want a distinct copy", mode)
			}
			if gotType := reflect.TypeOf(got.TransportCredentials()); gotType != tlsCredsType {
				t.Errorf("NewWithMode(%q).TransportCredentials() type = %v, want %v", mode, gotType, tlsCredsType)
			}
			if got.TransportCredentials() == bundle.TransportCredentials() {
				t.Errorf("NewWithMode(%q) shares TransportCredentials with the receiver, want a clone", mode)
			}
			if got.PerRPCCredentials() != grpccreds.PerRPCCredentials(perRPCCreds) {
				t.Errorf("NewWithMode(%q).PerRPCCredentials() = %v, want %v", mode, got.PerRPCCredentials(), perRPCCreds)
			}
		})
	}
}

// TestConfigureDirectPath_Interconnect verifies Interconnect target rewriting,
// custom google-c2p URI handling, environment variable precedence, :authority
// override selection, and fallback preservation.
//
// grpc.DialOption values are opaque, so the presence of grpc.WithAuthority is
// detected by comparing the returned option count against the base bundle (+
// optional TCP timeout dialer) count.
func TestConfigureDirectPath_Interconnect(t *testing.T) {
	stubGCEState(t, false, "", nil)
	// Use errTP to also verify that configureDirectPath does not synchronously
	// fetch a token for ALTS hard-bound token probing when Interconnect is enabled.
	creds := auth.NewCredentials(&auth.CredentialsOptions{
		TokenProvider: &errTP{},
	})
	interconnectOpts := &Options{
		InternalOptions: &InternalOptions{
			EnableDirectPath:                    true,
			EnableDirectPathXds:                 true,
			EnableDirectPathXdsOverInterconnect: true,
			AllowHardBoundTokens:                []string{"ALTS"},
		},
	}
	nonInterconnectOpts := &Options{
		InternalOptions: &InternalOptions{
			EnableDirectPath:    true,
			EnableDirectPathXds: true,
		},
	}
	baseOpts := 1
	if timeoutDialerOption != nil {
		baseOpts++
	}

	for _, tc := range []struct {
		name            string
		disableEnv      string
		interconnectEnv string
		opts            *Options
		endpoint        string
		wantEndpoint    string
		wantNumOpts     int
	}{
		{
			name:         "standard storage host rewritten without authority override",
			opts:         interconnectOpts,
			endpoint:     "storage.googleapis.com:443",
			wantEndpoint: "google-c2p:///storage-direct.googleapis.com?force-xds",
			wantNumOpts:  baseOpts,
		},
		{
			name:         "uppercase storage host normalized and rewritten without authority override",
			opts:         interconnectOpts,
			endpoint:     "STORAGE.GOOGLEAPIS.COM:443",
			wantEndpoint: "google-c2p:///storage-direct.googleapis.com?force-xds",
			wantNumOpts:  baseOpts,
		},
		{
			name:         "preprod storage host rewritten without authority override",
			opts:         interconnectOpts,
			endpoint:     "storage-preprod.sandbox.googleapis.com:443",
			wantEndpoint: "google-c2p:///storage-preprod-direct.sandbox.googleapis.com?force-xds",
			wantNumOpts:  baseOpts,
		},
		{
			name:         "other service rewritten with authority override",
			opts:         interconnectOpts,
			endpoint:     "spanner.googleapis.com:443",
			wantEndpoint: "google-c2p:///spanner-direct.googleapis.com?force-xds",
			wantNumOpts:  baseOpts + 1,
		},
		{
			name:         "application-supplied storage-direct endpoint activates interconnect without override",
			opts:         nonInterconnectOpts,
			endpoint:     "storage-direct.googleapis.com:443",
			wantEndpoint: "google-c2p:///storage-direct.googleapis.com?force-xds",
			wantNumOpts:  baseOpts,
		},
		{
			name:         "application-supplied spanner-direct endpoint activates interconnect with override",
			opts:         nonInterconnectOpts,
			endpoint:     "spanner-direct.googleapis.com:443",
			wantEndpoint: "google-c2p:///spanner-direct.googleapis.com?force-xds",
			wantNumOpts:  baseOpts + 1,
		},
		{
			name:         "dns scheme storage-direct endpoint rewritten without override",
			opts:         nonInterconnectOpts,
			endpoint:     "dns:///storage-direct.googleapis.com:443",
			wantEndpoint: "google-c2p:///storage-direct.googleapis.com?force-xds",
			wantNumOpts:  baseOpts,
		},
		{
			name:         "google-c2p with force-xds preserved",
			opts:         nonInterconnectOpts,
			endpoint:     "google-c2p:///storage-direct.googleapis.com?force-xds",
			wantEndpoint: "google-c2p:///storage-direct.googleapis.com?force-xds",
			wantNumOpts:  baseOpts,
		},
		{
			name:         "google-c2p without query appends force-xds",
			opts:         interconnectOpts,
			endpoint:     "google-c2p:///storage-direct.googleapis.com",
			wantEndpoint: "google-c2p:///storage-direct.googleapis.com?force-xds",
			wantNumOpts:  baseOpts,
		},
		{
			name:         "google-c2p with existing query appends force-xds",
			opts:         interconnectOpts,
			endpoint:     "google-c2p:///storage-direct.googleapis.com?foo=bar",
			wantEndpoint: "google-c2p:///storage-direct.googleapis.com?foo=bar&force-xds",
			wantNumOpts:  baseOpts,
		},
		{
			name:         "google-c2p standard host rewritten to -direct with force-xds",
			opts:         interconnectOpts,
			endpoint:     "google-c2p:///storage.googleapis.com",
			wantEndpoint: "google-c2p:///storage-direct.googleapis.com?force-xds",
			wantNumOpts:  baseOpts,
		},
		{
			name:         "google-c2p force-xds on standard storage host activates interconnect without override",
			opts:         nonInterconnectOpts,
			endpoint:     "google-c2p:///storage.googleapis.com?force-xds",
			wantEndpoint: "google-c2p:///storage-direct.googleapis.com?force-xds",
			wantNumOpts:  baseOpts,
		},
		{
			name:            "env true enables interconnect when option is false",
			interconnectEnv: "true",
			opts:            nonInterconnectOpts,
			endpoint:        "storage.googleapis.com:443",
			wantEndpoint:    "google-c2p:///storage-direct.googleapis.com?force-xds",
			wantNumOpts:     baseOpts,
		},
		{
			name:            "env true enables interconnect with authority override for other service",
			interconnectEnv: "true",
			opts:            nonInterconnectOpts,
			endpoint:        "spanner.googleapis.com:443",
			wantEndpoint:    "google-c2p:///spanner-direct.googleapis.com?force-xds",
			wantNumOpts:     baseOpts + 1,
		},
		{
			name:            "invalid env falls back to option",
			interconnectEnv: "yes",
			opts:            interconnectOpts,
			endpoint:        "storage.googleapis.com:443",
			wantEndpoint:    "google-c2p:///storage-direct.googleapis.com?force-xds",
			wantNumOpts:     baseOpts,
		},
		{
			name:            "env false disables interconnect even when option is true",
			interconnectEnv: "false",
			opts:            interconnectOpts,
			endpoint:        "storage.googleapis.com:443",
			wantEndpoint:    "storage.googleapis.com:443",
			wantNumOpts:     0,
		},
		{
			name:            "env false preserves application-supplied storage-direct endpoint",
			interconnectEnv: "false",
			opts:            nonInterconnectOpts,
			endpoint:        "storage-direct.googleapis.com:443",
			wantEndpoint:    "storage-direct.googleapis.com:443",
			wantNumOpts:     0,
		},
		{
			name:         "disable DirectPath env preserves original endpoint",
			disableEnv:   "true",
			opts:         interconnectOpts,
			endpoint:     "storage.googleapis.com:443",
			wantEndpoint: "storage.googleapis.com:443",
			wantNumOpts:  0,
		},
		{
			name:         "unsupported experimental scheme preserves original endpoint",
			opts:         interconnectOpts,
			endpoint:     "google-c2p-experimental:///storage-direct.googleapis.com?force-xds",
			wantEndpoint: "google-c2p-experimental:///storage-direct.googleapis.com?force-xds",
			wantNumOpts:  0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(disableDirectPathEnvVar, tc.disableEnv)
			// t.Setenv cannot unset a variable; an empty value fails
			// strconv.ParseBool and falls back to the option and endpoint,
			// matching an unset variable.
			t.Setenv(enableDirectPathXdsOverInterconnectEnvVar, tc.interconnectEnv)
			t.Setenv(internal.UniverseDomainEnvVar, "")

			grpcOpts, gotEndpoint, err := configureDirectPath(t.Context(), nil, tc.opts, tc.endpoint, creds, nil)
			if err != nil {
				t.Fatalf("configureDirectPath(%q) unexpected error: %v", tc.endpoint, err)
			}
			if gotEndpoint != tc.wantEndpoint {
				t.Errorf("configureDirectPath(%q) endpoint = %q, want %q", tc.endpoint, gotEndpoint, tc.wantEndpoint)
			}
			if len(grpcOpts) != tc.wantNumOpts {
				t.Errorf("configureDirectPath(%q) len(grpcOpts) = %d, want %d", tc.endpoint, len(grpcOpts), tc.wantNumOpts)
			}
		})
	}
}

func TestConfigureDirectPath_BundleError(t *testing.T) {
	t.Setenv(disableDirectPathEnvVar, "")
	t.Setenv(enableDirectPathXdsEnvVar, "")
	t.Setenv(enableDirectPathXdsOverInterconnectEnvVar, "")
	t.Setenv(internal.UniverseDomainEnvVar, "")
	stubGCEState(t, true, internal.DefaultUniverseDomain, nil)

	opts := &Options{
		DetectOpts: &credentials.DetectOptions{
			CredentialsFile: filepath.Join(t.TempDir(), "nonexistent.json"),
		},
		InternalOptions: &InternalOptions{
			EnableDirectPath:     true,
			EnableDirectPathXds:  true,
			AllowHardBoundTokens: []string{"ALTS"},
		},
	}
	creds := auth.NewCredentials(&auth.CredentialsOptions{
		TokenProvider: defaultComputeTokenProvider(),
	})

	if _, _, err := configureDirectPath(t.Context(), nil, opts, "storage.googleapis.com:443", creds, nil); err == nil {
		t.Fatal("configureDirectPath() = nil error, want error from ALTS credential detection")
	}
}

func TestDial_DirectPathUniverseDomainGating(t *testing.T) {
	tests := []struct {
		name        string
		opts        *Options
		udEnv       string
		mdsUD       string
		wantTarget  string
		wantNumOpts int
	}{
		{
			name: "gdu_gce_xds_rewrites_to_google_c2p",
			opts: &Options{
				DisableTelemetry: true,
				Credentials: auth.NewCredentials(&auth.CredentialsOptions{
					TokenProvider:          defaultComputeTokenProvider(),
					UniverseDomainProvider: internal.StaticCredentialsProperty("googleapis.com"),
				}),
				InternalOptions: &InternalOptions{
					DefaultEndpointTemplate: "storage.UNIVERSE_DOMAIN:443",
					EnableDirectPath:        true,
					EnableDirectPathXds:     true,
				},
			},
			mdsUD:       "googleapis.com",
			wantTarget:  "google-c2p:///storage.googleapis.com",
			wantNumOpts: 1,
		},
		{
			name: "gdu_gce_xds_dns_scheme_rewrites_to_google_c2p",
			opts: &Options{
				Endpoint:         "dns:///storage.googleapis.com:443",
				DisableTelemetry: true,
				Credentials: auth.NewCredentials(&auth.CredentialsOptions{
					TokenProvider:          defaultComputeTokenProvider(),
					UniverseDomainProvider: internal.StaticCredentialsProperty("googleapis.com"),
				}),
				InternalOptions: &InternalOptions{
					EnableDirectPath:    true,
					EnableDirectPathXds: true,
				},
			},
			mdsUD:       "googleapis.com",
			wantTarget:  "google-c2p:///storage.googleapis.com",
			wantNumOpts: 1,
		},
		{
			name: "gdu_gce_grpclb_rewrites_to_dns",
			opts: &Options{
				DisableTelemetry: true,
				Credentials: auth.NewCredentials(&auth.CredentialsOptions{
					TokenProvider:          defaultComputeTokenProvider(),
					UniverseDomainProvider: internal.StaticCredentialsProperty("googleapis.com"),
				}),
				InternalOptions: &InternalOptions{
					DefaultEndpointTemplate: "storage.UNIVERSE_DOMAIN:443",
					EnableDirectPath:        true,
				},
			},
			mdsUD:       "googleapis.com",
			wantTarget:  "dns:///storage.googleapis.com:443",
			wantNumOpts: 3,
		},
		{
			name: "gdu_gce_grpclb_preserves_existing_dns_prefix",
			opts: &Options{
				Endpoint:         "dns:///storage.googleapis.com:443",
				DisableTelemetry: true,
				Credentials: auth.NewCredentials(&auth.CredentialsOptions{
					TokenProvider:          defaultComputeTokenProvider(),
					UniverseDomainProvider: internal.StaticCredentialsProperty("googleapis.com"),
				}),
				InternalOptions: &InternalOptions{
					EnableDirectPath: true,
				},
			},
			mdsUD:       "googleapis.com",
			wantTarget:  "dns:///storage.googleapis.com:443",
			wantNumOpts: 3,
		},
		{
			name: "tpc_universe_domain_option_with_template_blocks_directpath",
			opts: &Options{
				UniverseDomain:   "example.com",
				DisableTelemetry: true,
				Credentials: auth.NewCredentials(&auth.CredentialsOptions{
					TokenProvider:          defaultComputeTokenProvider(),
					UniverseDomainProvider: internal.StaticCredentialsProperty("example.com"),
				}),
				InternalOptions: &InternalOptions{
					DefaultEndpointTemplate: "storage.UNIVERSE_DOMAIN:443",
					EnableDirectPath:        true,
					EnableDirectPathXds:     true,
				},
			},
			mdsUD:       "example.com",
			wantTarget:  "storage.example.com:443",
			wantNumOpts: 2,
		},
		{
			name: "tpc_env_var_with_template_resolves_tpc_endpoint_and_blocks_directpath",
			opts: &Options{
				DisableTelemetry: true,
				Credentials: auth.NewCredentials(&auth.CredentialsOptions{
					TokenProvider:          defaultComputeTokenProvider(),
					UniverseDomainProvider: internal.StaticCredentialsProperty("example.com"),
				}),
				InternalOptions: &InternalOptions{
					DefaultEndpointTemplate: "storage.UNIVERSE_DOMAIN:443",
					EnableDirectPath:        true,
					EnableDirectPathXds:     true,
				},
			},
			udEnv:       "example.com",
			mdsUD:       "example.com",
			wantTarget:  "storage.example.com:443",
			wantNumOpts: 2,
		},
		{
			name: "tpc_creds_blocks_directpath_on_gdu_endpoint",
			opts: &Options{
				DisableTelemetry: true,
				Credentials: auth.NewCredentials(&auth.CredentialsOptions{
					TokenProvider:          defaultComputeTokenProvider(),
					UniverseDomainProvider: internal.StaticCredentialsProperty("example.com"),
				}),
				InternalOptions: &InternalOptions{
					DefaultEndpointTemplate: "storage.UNIVERSE_DOMAIN:443",
					EnableDirectPath:        true,
					EnableDirectPathXds:     true,
				},
			},
			mdsUD:       "example.com",
			wantTarget:  "storage.googleapis.com:443",
			wantNumOpts: 2,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(disableDirectPathEnvVar, "")
			t.Setenv(enableDirectPathXdsEnvVar, "")
			t.Setenv(enableDirectPathXdsOverInterconnectEnvVar, "")
			t.Setenv(internal.UniverseDomainEnvVar, tc.udEnv)
			t.Setenv("GOOGLE_API_USE_CLIENT_CERTIFICATE", "false")
			t.Setenv("EXPERIMENTAL_GOOGLE_API_USE_S2A", "false")
			stubGCEState(t, true, tc.mdsUD, nil)

			origDialContext := grpcDialContext
			origTimeoutDialer := timeoutDialerOption
			timeoutDialerOption = nil
			var gotTarget string
			var gotNumOpts int
			grpcDialContext = func(_ context.Context, target string, opts ...grpc.DialOption) (*grpc.ClientConn, error) {
				gotTarget = target
				gotNumOpts = len(opts)
				return nil, nil
			}
			t.Cleanup(func() {
				grpcDialContext = origDialContext
				timeoutDialerOption = origTimeoutDialer
			})

			if _, err := dial(t.Context(), true, tc.opts); err != nil {
				t.Fatalf("dial() unexpected error: %v", err)
			}
			if gotTarget != tc.wantTarget {
				t.Errorf("dial() target = %q, want %q", gotTarget, tc.wantTarget)
			}
			if gotNumOpts != tc.wantNumOpts {
				t.Errorf("dial() len(opts) = %d, want %d", gotNumOpts, tc.wantNumOpts)
			}
		})
	}
}

func TestDial_ExplicitGoogleC2PEndpointGating(t *testing.T) {
	tests := []struct {
		name          string
		opts          *Options
		disableEnv    string
		gce           bool
		mdsUD         string
		wantErrSubstr string
		wantTarget    string
	}{
		{
			name: "gdu_gce_allowed",
			opts: &Options{
				Endpoint:         "google-c2p:///storage.googleapis.com",
				DisableTelemetry: true,
				Credentials: auth.NewCredentials(&auth.CredentialsOptions{
					TokenProvider:          defaultComputeTokenProvider(),
					UniverseDomainProvider: internal.StaticCredentialsProperty("googleapis.com"),
				}),
				InternalOptions: &InternalOptions{
					EnableDirectPath:    true,
					EnableDirectPathXds: true,
				},
			},
			gce:        true,
			mdsUD:      "googleapis.com",
			wantTarget: "google-c2p:///storage.googleapis.com",
		},
		{
			name: "rejected_with_reason_returns_reason_error",
			opts: &Options{
				Endpoint:         "google-c2p:///storage.googleapis.com",
				DisableTelemetry: true,
				Credentials: auth.NewCredentials(&auth.CredentialsOptions{
					TokenProvider: defaultComputeTokenProvider(),
				}),
				InternalOptions: &InternalOptions{
					EnableDirectPath:    true,
					EnableDirectPathXds: true,
				},
			},
			gce:           true,
			mdsUD:         "example.com",
			wantErrSubstr: directPathUnsupportedUniverseReason,
		},
		{
			name: "disabled_by_env_returns_generic_error",
			opts: &Options{
				Endpoint:         "google-c2p:///storage.googleapis.com",
				DisableTelemetry: true,
				Credentials: auth.NewCredentials(&auth.CredentialsOptions{
					TokenProvider:          defaultComputeTokenProvider(),
					UniverseDomainProvider: internal.StaticCredentialsProperty("googleapis.com"),
				}),
				InternalOptions: &InternalOptions{
					EnableDirectPath:    true,
					EnableDirectPathXds: true,
				},
			},
			disableEnv:    "true",
			gce:           true,
			mdsUD:         "googleapis.com",
			wantErrSubstr: "DirectPath is disabled for endpoint",
		},
		{
			name: "uppercase_scheme_rejected",
			opts: &Options{
				Endpoint:         "GOOGLE-C2P:///storage.googleapis.com",
				DisableTelemetry: true,
				Credentials: auth.NewCredentials(&auth.CredentialsOptions{
					TokenProvider: defaultComputeTokenProvider(),
				}),
				InternalOptions: &InternalOptions{
					EnableDirectPath:    true,
					EnableDirectPathXds: true,
				},
			},
			gce:           true,
			mdsUD:         "example.com",
			wantErrSubstr: "DirectPath is disabled for endpoint",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(disableDirectPathEnvVar, tc.disableEnv)
			t.Setenv(enableDirectPathXdsEnvVar, "")
			t.Setenv(enableDirectPathXdsOverInterconnectEnvVar, "")
			t.Setenv(internal.UniverseDomainEnvVar, "")
			t.Setenv("GOOGLE_API_USE_CLIENT_CERTIFICATE", "false")
			t.Setenv("EXPERIMENTAL_GOOGLE_API_USE_S2A", "false")
			stubGCEState(t, tc.gce, tc.mdsUD, nil)

			origDialContext := grpcDialContext
			dialCalled := false
			var gotTarget string
			grpcDialContext = func(_ context.Context, target string, _ ...grpc.DialOption) (*grpc.ClientConn, error) {
				dialCalled = true
				gotTarget = target
				return nil, nil
			}
			t.Cleanup(func() { grpcDialContext = origDialContext })

			_, err := dial(t.Context(), true, tc.opts)
			if tc.wantErrSubstr != "" {
				if err == nil {
					t.Fatalf("dial() err = nil, want substring %q", tc.wantErrSubstr)
				}
				if !strings.Contains(err.Error(), tc.wantErrSubstr) {
					t.Errorf("dial() err = %q, want substring %q", err.Error(), tc.wantErrSubstr)
				}
				if dialCalled {
					t.Errorf("grpcDialContext was called with %q despite rejected google-c2p endpoint", gotTarget)
				}
				return
			}
			if err != nil {
				t.Fatalf("dial() unexpected error: %v", err)
			}
			if !dialCalled || gotTarget != tc.wantTarget {
				t.Errorf("dial() called=%v target=%q, want called=true target=%q", dialCalled, gotTarget, tc.wantTarget)
			}
		})
	}
}

func TestFetchMetadataUniverseDomain(t *testing.T) {
	tests := []struct {
		name       string
		statusCode int
		body       string
		want       string
		wantErr    bool
	}{
		{name: "gdu_response", statusCode: http.StatusOK, body: "googleapis.com", want: "googleapis.com"},
		{name: "tpc_response_trimmed", statusCode: http.StatusOK, body: "example.com\n", want: "example.com"},
		{name: "empty_response_defaults_to_gdu", statusCode: http.StatusOK, body: "", want: "googleapis.com"},
		{name: "not_found_defaults_to_gdu", statusCode: http.StatusNotFound, body: "not found", want: "googleapis.com"},
		{name: "non_404_error_fails_closed", statusCode: http.StatusForbidden, body: "forbidden", wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resetMetadataUniverseDomainCache()
			t.Cleanup(resetMetadataUniverseDomainCache)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/computeMetadata/v1/universe/universe-domain" {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				w.WriteHeader(tc.statusCode)
				_, _ = w.Write([]byte(tc.body))
			}))
			t.Cleanup(srv.Close)

			t.Setenv("GCE_METADATA_HOST", strings.TrimPrefix(srv.URL, "http://"))

			got, err := fetchMetadataUniverseDomain(t.Context())
			if (err != nil) != tc.wantErr {
				t.Fatalf("fetchMetadataUniverseDomain() error = %v, wantErr %v", err, tc.wantErr)
			}
			if err != nil {
				return
			}
			if got != tc.want {
				t.Errorf("fetchMetadataUniverseDomain() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestFetchMetadataUniverseDomain_CachingAndRetry(t *testing.T) {
	resetMetadataUniverseDomainCache()
	t.Cleanup(resetMetadataUniverseDomainCache)

	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte("forbidden"))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("googleapis.com\n"))
	}))
	t.Cleanup(srv.Close)

	t.Setenv("GCE_METADATA_HOST", strings.TrimPrefix(srv.URL, "http://"))

	// First call returns error and must not be cached.
	if got, err := fetchMetadataUniverseDomain(t.Context()); err == nil || got != "" {
		t.Fatalf("first fetchMetadataUniverseDomain() = (%q, %v), want error", got, err)
	}
	// Second call succeeds and caches the result.
	if got, err := fetchMetadataUniverseDomain(t.Context()); err != nil || got != "googleapis.com" {
		t.Fatalf("second fetchMetadataUniverseDomain() = (%q, %v), want (%q, nil)", got, err, "googleapis.com")
	}
	// Third call hits the cache without contacting the server again.
	if got, err := fetchMetadataUniverseDomain(t.Context()); err != nil || got != "googleapis.com" {
		t.Fatalf("third fetchMetadataUniverseDomain() = (%q, %v), want (%q, nil)", got, err, "googleapis.com")
	}
	if calls != 2 {
		t.Errorf("metadata server hits = %d, want 2", calls)
	}
}

func TestFetchMetadataUniverseDomain_Timeout(t *testing.T) {
	resetMetadataUniverseDomainCache()
	t.Cleanup(resetMetadataUniverseDomainCache)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)

	t.Setenv("GCE_METADATA_HOST", strings.TrimPrefix(srv.URL, "http://"))

	got, err := fetchMetadataUniverseDomain(t.Context())
	if err == nil {
		t.Fatalf("fetchMetadataUniverseDomain() = (%q, nil), want timeout error", got)
	}
}

func TestDial_DirectPathDoesNotDuplicateLookups(t *testing.T) {
	tests := []struct {
		name                 string
		mdsUD                string
		allowHardBoundTokens []string
		wantWarning          string
	}{
		{name: "healthy_gdu", mdsUD: "googleapis.com"},
		{name: "healthy_gdu_with_alts_bound_tokens", mdsUD: "googleapis.com", allowHardBoundTokens: []string{"ALTS"}},
		{name: "rejected_non_gdu_mds", mdsUD: "example.com", wantWarning: directPathUnsupportedUniverseReason},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(disableDirectPathEnvVar, "")
			t.Setenv(enableDirectPathXdsEnvVar, "")
			t.Setenv(enableDirectPathXdsOverInterconnectEnvVar, "")
			t.Setenv(internal.UniverseDomainEnvVar, "")
			t.Setenv("GOOGLE_API_USE_CLIENT_CERTIFICATE", "false")
			t.Setenv("EXPERIMENTAL_GOOGLE_API_USE_S2A", "false")

			origOnComputeEngine := onComputeEngine
			origMDS := metadataUniverseDomain
			origDialContext := grpcDialContext
			onComputeEngine = func() bool { return true }
			mdsCalls := 0
			metadataUniverseDomain = func(context.Context) (string, error) {
				mdsCalls++
				return tc.mdsUD, nil
			}
			grpcDialContext = func(context.Context, string, ...grpc.DialOption) (*grpc.ClientConn, error) {
				return nil, nil
			}
			logRateLimiter = rate.Sometimes{Interval: time.Second}
			t.Cleanup(func() {
				onComputeEngine = origOnComputeEngine
				metadataUniverseDomain = origMDS
				grpcDialContext = origDialContext
				logRateLimiter = rate.Sometimes{Interval: time.Second}
			})

			var logOutput bytes.Buffer
			tp := &countingTP{base: defaultComputeTokenProvider()}
			opts := &Options{
				DisableTelemetry: true,
				Logger:           slog.New(slog.NewTextHandler(&logOutput, nil)),
				Credentials:      auth.NewCredentials(&auth.CredentialsOptions{TokenProvider: tp}),
				DetectOpts: &credentials.DetectOptions{
					CredentialsFile: "../internal/testdata/sa.json",
				},
				InternalOptions: &InternalOptions{
					DefaultEndpointTemplate: "storage.UNIVERSE_DOMAIN:443",
					EnableDirectPath:        true,
					EnableDirectPathXds:     true,
					AllowHardBoundTokens:    tc.allowHardBoundTokens,
				},
			}

			if _, err := dial(t.Context(), true, opts); err != nil {
				t.Fatalf("dial() unexpected error: %v", err)
			}
			if tp.calls != 1 {
				t.Errorf("dial() token lookups = %d, want 1", tp.calls)
			}
			if mdsCalls != 1 {
				t.Errorf("dial() metadata universe domain lookups = %d, want 1", mdsCalls)
			}
			if tc.wantWarning == "" {
				if logOutput.Len() != 0 {
					t.Errorf("dial() logged %q, want empty output", logOutput.String())
				}
			} else if !strings.Contains(logOutput.String(), tc.wantWarning) {
				t.Errorf("dial() logged %q, want substring %q", logOutput.String(), tc.wantWarning)
			}
		})
	}
}

func TestDial_PoolCachesMetadataUniverseDomain(t *testing.T) {
	resetMetadataUniverseDomainCache()
	t.Cleanup(resetMetadataUniverseDomainCache)

	t.Setenv(disableDirectPathEnvVar, "")
	t.Setenv(enableDirectPathXdsEnvVar, "")
	t.Setenv(enableDirectPathXdsOverInterconnectEnvVar, "")
	t.Setenv(internal.UniverseDomainEnvVar, "")
	t.Setenv("GOOGLE_API_USE_CLIENT_CERTIFICATE", "false")
	t.Setenv("EXPERIMENTAL_GOOGLE_API_USE_S2A", "false")

	mdsHits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mdsHits++
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("googleapis.com"))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("GCE_METADATA_HOST", strings.TrimPrefix(srv.URL, "http://"))

	origOnComputeEngine := onComputeEngine
	origDialContext := grpcDialContext
	onComputeEngine = func() bool { return true }
	dialCount := 0
	grpcDialContext = func(_ context.Context, target string, _ ...grpc.DialOption) (*grpc.ClientConn, error) {
		dialCount++
		if target != "google-c2p:///storage.googleapis.com" {
			t.Errorf("dial %d target = %q, want google-c2p:///storage.googleapis.com", dialCount, target)
		}
		return nil, nil
	}
	t.Cleanup(func() {
		onComputeEngine = origOnComputeEngine
		grpcDialContext = origDialContext
	})

	opts := &Options{
		PoolSize:         3,
		DisableTelemetry: true,
		Credentials:      auth.NewCredentials(&auth.CredentialsOptions{TokenProvider: defaultComputeTokenProvider()}),
		InternalOptions: &InternalOptions{
			DefaultEndpointTemplate: "storage.UNIVERSE_DOMAIN:443",
			EnableDirectPath:        true,
			EnableDirectPathXds:     true,
		},
	}

	if _, err := Dial(t.Context(), true, opts); err != nil {
		t.Fatalf("Dial() unexpected error: %v", err)
	}
	if dialCount != 3 {
		t.Errorf("dialCount = %d, want 3", dialCount)
	}
	if mdsHits != 1 {
		t.Errorf("metadata server hits across PoolSize=3 = %d, want 1", mdsHits)
	}
}

func resetMetadataUniverseDomainCache() {
	metadataUDProviderMu.Lock()
	metadataUDProviderHost = ""
	metadataUDProvider = nil
	metadataUDProviderMu.Unlock()
}

type errTP struct{}

func (tp *errTP) Token(context.Context) (*auth.Token, error) {
	return nil, errors.New("error fetching Token")
}

type countingTP struct {
	base  auth.TokenProvider
	calls int
}

func (c *countingTP) Token(ctx context.Context) (*auth.Token, error) {
	c.calls++
	return c.base.Token(ctx)
}

func token(metadata map[string]any) *auth.Token {
	tok := &auth.Token{Value: "fakeToken"}
	tok.Metadata = metadata
	return tok
}

func defaultComputeTokenProvider() auth.TokenProvider {
	return &staticTP{
		tok: token(map[string]any{
			"auth.google.tokenSource":    "compute-metadata",
			"auth.google.serviceAccount": "default",
		}),
	}
}

func nonComputeTokenProvider() auth.TokenProvider {
	return &staticTP{tok: &auth.Token{Value: "fakeToken"}}
}

func stubGCEState(t *testing.T, gce bool, mdsUD string, mdsErr error) {
	t.Helper()
	origOnComputeEngine := onComputeEngine
	origMDS := metadataUniverseDomain
	onComputeEngine = func() bool { return gce }
	metadataUniverseDomain = func(context.Context) (string, error) {
		return mdsUD, mdsErr
	}
	t.Cleanup(func() {
		onComputeEngine = origOnComputeEngine
		metadataUniverseDomain = origMDS
	})
}

type fakeALTSAuthInfo struct{}

func (fakeALTSAuthInfo) AuthType() string { return "alts" }
