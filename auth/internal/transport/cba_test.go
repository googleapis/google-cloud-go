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

package transport

import (
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"testing"

	"cloud.google.com/go/auth/internal"
	"cloud.google.com/go/auth/internal/transport/cert"
)

const (
	testEndpointTemplate            = "https://test.UNIVERSE_DOMAIN/"
	testMTLSEndpoint                = "https://test.mtls.googleapis.com/"
	testMTLSEndpointTemplate        = "https://test.mtls.UNIVERSE_DOMAIN/"
	testDefaultUniverseEndpoint     = "https://test.googleapis.com/"
	testDefaultUniverseMTLSEndpoint = "https://test.mtls.googleapis.com/"
	testOverrideEndpoint            = "https://test.override.example.com/"
	testUniverseDomain              = "example.com"
	testUniverseDomainEndpoint      = "https://test.example.com/"
	testUniverseDomainMTLSEndpoint  = "https://test.mtls.example.com/"
)

var (
	validConfigResp = func(*slog.Logger) (string, error) {
		validConfig := mtlsConfig{
			S2A: &s2aAddresses{
				PlaintextAddress: testS2AAddr,
				MTLSAddress:      "",
			},
		}
		configStr, err := json.Marshal(validConfig)
		if err != nil {
			return "", err
		}
		return string(configStr), nil
	}

	validConfigRespMTLSS2A = func(*slog.Logger) (string, error) {
		validConfig := mtlsConfig{
			S2A: &s2aAddresses{
				PlaintextAddress: "",
				MTLSAddress:      testMTLSS2AAddr,
			},
		}
		configStr, err := json.Marshal(validConfig)
		if err != nil {
			return "", err
		}
		return string(configStr), nil
	}

	validConfigRespDualS2A = func(*slog.Logger) (string, error) {
		validConfig := mtlsConfig{
			S2A: &s2aAddresses{
				PlaintextAddress: testS2AAddr,
				MTLSAddress:      testMTLSS2AAddr,
			},
		}
		configStr, err := json.Marshal(validConfig)
		if err != nil {
			return "", err
		}
		return string(configStr), nil
	}

	errorConfigResp = func(*slog.Logger) (string, error) {
		return "", fmt.Errorf("error getting config")
	}

	invalidConfigResp = func(*slog.Logger) (string, error) {
		return "{}", nil
	}

	invalidJSONResp = func(*slog.Logger) (string, error) {
		return "test", nil
	}
	fakeClientCertSource = func(info *tls.CertificateRequestInfo) (*tls.Certificate, error) { return nil, nil }
)

func TestOptions_UniverseDomain(t *testing.T) {
	testCases := []struct {
		name                string
		opts                *Options
		envUniverseDomain   string
		wantUniverseDomain  string
		wantDefaultEndpoint string
		wantIsGDU           bool
		wantMergedEndpoint  string
	}{
		{
			name:                "nil options default",
			opts:                nil,
			wantUniverseDomain:  "googleapis.com",
			wantDefaultEndpoint: "",
			wantIsGDU:           true,
			wantMergedEndpoint:  "",
		},
		{
			name:                "nil options env var",
			opts:                nil,
			envUniverseDomain:   "example.com",
			wantUniverseDomain:  "example.com",
			wantDefaultEndpoint: "",
			wantIsGDU:           false,
			wantMergedEndpoint:  "",
		},
		{
			name:                "empty",
			opts:                &Options{},
			wantUniverseDomain:  "googleapis.com",
			wantDefaultEndpoint: "",
			wantIsGDU:           true,
			wantMergedEndpoint:  "",
		},
		{
			name: "defaults",
			opts: &Options{
				DefaultEndpointTemplate: "https://test.UNIVERSE_DOMAIN/",
			},
			wantUniverseDomain:  "googleapis.com",
			wantDefaultEndpoint: "https://test.googleapis.com/",
			wantIsGDU:           true,
			wantMergedEndpoint:  "",
		},
		{
			name: "non-GDU",
			opts: &Options{
				DefaultEndpointTemplate: "https://test.UNIVERSE_DOMAIN/",
				UniverseDomain:          "example.com",
			},
			wantUniverseDomain:  "example.com",
			wantDefaultEndpoint: "https://test.example.com/",
			wantIsGDU:           false,
			wantMergedEndpoint:  "",
		},
		{
			name: "non-GDU from env var",
			opts: &Options{
				DefaultEndpointTemplate: "https://test.UNIVERSE_DOMAIN/",
			},
			envUniverseDomain:   "example.com",
			wantUniverseDomain:  "example.com",
			wantDefaultEndpoint: "https://test.example.com/",
			wantIsGDU:           false,
			wantMergedEndpoint:  "",
		},
		{
			name: "explicit UniverseDomain overrides env var",
			opts: &Options{
				DefaultEndpointTemplate: "https://test.UNIVERSE_DOMAIN/",
				UniverseDomain:          "override.example.com",
			},
			envUniverseDomain:   "env.example.com",
			wantUniverseDomain:  "override.example.com",
			wantDefaultEndpoint: "https://test.override.example.com/",
			wantIsGDU:           false,
			wantMergedEndpoint:  "",
		},
		{
			name: "explicit GDU overrides non-GDU env var",
			opts: &Options{
				DefaultEndpointTemplate: "https://test.UNIVERSE_DOMAIN/",
				UniverseDomain:          internal.DefaultUniverseDomain,
			},
			envUniverseDomain:   "env.example.com",
			wantUniverseDomain:  internal.DefaultUniverseDomain,
			wantDefaultEndpoint: "https://test.googleapis.com/",
			wantIsGDU:           true,
			wantMergedEndpoint:  "",
		},
		{
			name: "merged endpoint",
			opts: &Options{
				DefaultEndpointTemplate: "https://test.UNIVERSE_DOMAIN/bar/baz",
				Endpoint:                "myhost:8000",
			},
			wantUniverseDomain:  "googleapis.com",
			wantDefaultEndpoint: "https://test.googleapis.com/bar/baz",
			wantIsGDU:           true,
			wantMergedEndpoint:  "https://myhost:8000/bar/baz",
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(internal.UniverseDomainEnvVar, tc.envUniverseDomain)
			if got := tc.opts.getUniverseDomain(); got != tc.wantUniverseDomain {
				t.Errorf("got %v, want %v", got, tc.wantUniverseDomain)
			}
			if got := tc.opts.isUniverseDomainGDU(); got != tc.wantIsGDU {
				t.Errorf("got %v, want %v", got, tc.wantIsGDU)
			}
			if tc.opts == nil {
				return
			}
			if got := tc.opts.defaultEndpoint(); got != tc.wantDefaultEndpoint {
				t.Errorf("got %v, want %v", got, tc.wantDefaultEndpoint)
			}
			if tc.opts.Endpoint != "" {
				got, err := tc.opts.mergedEndpoint()
				if err != nil {
					t.Fatalf("%v", err)
				}
				if got != tc.wantMergedEndpoint {
					t.Errorf("got %v, want %v", got, tc.wantMergedEndpoint)
				}
			}
		})
	}
}

func TestGetEndpoint(t *testing.T) {
	testCases := []struct {
		endpoint                string
		defaultEndpointTemplate string
		want                    string
		wantErr                 bool
	}{
		{
			defaultEndpointTemplate: "https://foo.UNIVERSE_DOMAIN/bar/baz",
			want:                    "https://foo.googleapis.com/bar/baz",
		},
		{
			endpoint:                "myhost:3999",
			defaultEndpointTemplate: "https://foo.UNIVERSE_DOMAIN/bar/baz",
			want:                    "https://myhost:3999/bar/baz",
		},
		{
			endpoint:                "https://host/path/to/bar",
			defaultEndpointTemplate: "https://foo.UNIVERSE_DOMAIN/bar/baz",
			want:                    "https://host/path/to/bar",
		},
		{
			endpoint:                "host:123",
			defaultEndpointTemplate: "",
			want:                    "host:123",
		},
		{
			endpoint:                "host:123",
			defaultEndpointTemplate: "default:443",
			want:                    "host:123",
		},
		{
			endpoint:                "host:123",
			defaultEndpointTemplate: "default:443/bar/baz",
			want:                    "host:123/bar/baz",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.want, func(t *testing.T) {
			t.Setenv(internal.UniverseDomainEnvVar, "")
			got, err := getEndpoint(&Options{
				Endpoint:                tc.endpoint,
				DefaultEndpointTemplate: tc.defaultEndpointTemplate,
			}, nil)
			if tc.wantErr && err == nil {
				t.Fatalf("want err, got nil err")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("want nil err, got %v", err)
			}
			if tc.want != got {
				t.Errorf("getEndpoint(%q, %q): got %v; want %v", tc.endpoint, tc.defaultEndpointTemplate, got, tc.want)
			}
		})
	}
}

func TestGetEndpointWithClientCertSource(t *testing.T) {
	testCases := []struct {
		endpoint                string
		defaultEndpointTemplate string
		defaultMTLSEndpoint     string
		want                    string
		wantErr                 bool
	}{
		{
			defaultEndpointTemplate: "https://foo.UNIVERSE_DOMAIN/bar/baz",
			defaultMTLSEndpoint:     "https://foo.mtls.googleapis.com/bar/baz",
			want:                    "https://foo.mtls.googleapis.com/bar/baz",
		},
		{
			defaultEndpointTemplate: "https://staging-foo.sandbox.UNIVERSE_DOMAIN/bar/baz",
			defaultMTLSEndpoint:     "https://staging-foo.mtls.sandbox.googleapis.com/bar/baz",
			want:                    "https://staging-foo.mtls.sandbox.googleapis.com/bar/baz",
		},
		{
			endpoint:                "myhost:3999",
			defaultEndpointTemplate: "https://foo.UNIVERSE_DOMAIN/bar/baz",
			want:                    "https://myhost:3999/bar/baz",
		},
		{
			endpoint:                "https://host/path/to/bar",
			defaultEndpointTemplate: "https://foo.UNIVERSE_DOMAIN/bar/baz",
			want:                    "https://host/path/to/bar",
		},
		{
			endpoint:                "host:port",
			defaultEndpointTemplate: "",
			want:                    "host:port",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.want, func(t *testing.T) {
			t.Setenv(internal.UniverseDomainEnvVar, "")
			got, err := getEndpoint(&Options{
				Endpoint:                tc.endpoint,
				DefaultEndpointTemplate: tc.defaultEndpointTemplate,
				DefaultMTLSEndpoint:     tc.defaultMTLSEndpoint,
			}, fakeClientCertSource)
			if tc.wantErr && err == nil {
				t.Fatalf("want err, got nil err")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("want nil err, got %v", err)
			}
			if tc.want != got {
				t.Fatalf("getEndpoint(%q, %q): got %v; want %v", tc.endpoint, tc.defaultEndpointTemplate, got, tc.want)
			}
		})
	}
}

func TestGetGRPCTransportConfigAndEndpoint_S2A(t *testing.T) {
	testCases := []struct {
		name         string
		opts         *Options
		s2ARespFn    func(*slog.Logger) (string, error)
		wantEndpoint string
		wantType     Type
	}{
		{
			name: "has client cert",
			opts: &Options{
				DefaultEndpointTemplate: testEndpointTemplate,
				DefaultMTLSEndpoint:     testMTLSEndpoint,
				ClientCertProvider:      fakeClientCertSource,
			},
			s2ARespFn:    validConfigResp,
			wantEndpoint: testDefaultUniverseMTLSEndpoint,
			wantType:     TransportTypeUnknown,
		},
		{
			name: "has client cert, MTLSEndpointTemplate",
			opts: &Options{
				DefaultEndpointTemplate: testEndpointTemplate,
				DefaultMTLSEndpoint:     testMTLSEndpointTemplate,
				ClientCertProvider:      fakeClientCertSource,
			},
			s2ARespFn:    validConfigResp,
			wantEndpoint: testDefaultUniverseMTLSEndpoint,
			wantType:     TransportTypeUnknown,
		},
		{
			name: "no client cert, S2A address not empty",
			opts: &Options{
				DefaultEndpointTemplate: testEndpointTemplate,
				DefaultMTLSEndpoint:     testMTLSEndpoint,
			},
			s2ARespFn:    validConfigResp,
			wantEndpoint: testDefaultUniverseMTLSEndpoint,
			wantType:     TransportTypeMTLSS2A,
		},
		{
			name: "no client cert, S2A address not empty, MTLSEndpointTemplate",
			opts: &Options{
				DefaultEndpointTemplate: testEndpointTemplate,
				DefaultMTLSEndpoint:     testMTLSEndpointTemplate,
			},
			s2ARespFn:    validConfigResp,
			wantEndpoint: testDefaultUniverseMTLSEndpoint,
			wantType:     TransportTypeMTLSS2A,
		},
		{
			name: "no client cert, S2A address not empty, EnableDirectPath == true",
			opts: &Options{
				DefaultEndpointTemplate: testEndpointTemplate,
				DefaultMTLSEndpoint:     testMTLSEndpointTemplate,
				EnableDirectPath:        true,
			},
			s2ARespFn:    validConfigResp,
			wantEndpoint: testDefaultUniverseEndpoint,
			wantType:     TransportTypeUnknown,
		},
		{
			name: "no client cert, S2A address not empty, EnableDirectPathXds == true",
			opts: &Options{
				DefaultEndpointTemplate: testEndpointTemplate,
				DefaultMTLSEndpoint:     testMTLSEndpointTemplate,
				EnableDirectPathXds:     true,
			},
			s2ARespFn:    validConfigResp,
			wantEndpoint: testDefaultUniverseEndpoint,
			wantType:     TransportTypeUnknown,
		},
		{
			name: "no client cert, S2A address empty",
			opts: &Options{
				DefaultEndpointTemplate: testEndpointTemplate,
				DefaultMTLSEndpoint:     testMTLSEndpointTemplate,
			},
			s2ARespFn:    invalidConfigResp,
			wantEndpoint: testDefaultUniverseEndpoint,
			wantType:     TransportTypeUnknown,
		},
		{
			name: "no client cert, S2A address not empty, override endpoint",
			opts: &Options{
				DefaultEndpointTemplate: testEndpointTemplate,
				DefaultMTLSEndpoint:     testMTLSEndpointTemplate,
				Endpoint:                testOverrideEndpoint,
			},
			s2ARespFn:    validConfigResp,
			wantEndpoint: testOverrideEndpoint,
			wantType:     TransportTypeUnknown,
		},
		{
			name: "no client cert, S2A address not empty, DefaultMTLSEndpoint not set",
			opts: &Options{
				DefaultEndpointTemplate: testEndpointTemplate,
				DefaultMTLSEndpoint:     "",
			},
			s2ARespFn:    validConfigResp,
			wantEndpoint: testDefaultUniverseEndpoint,
			wantType:     TransportTypeUnknown,
		},
		{
			name: "no client cert, MTLS S2A address not empty, no MTLS MDS cert",
			opts: &Options{
				DefaultEndpointTemplate: testEndpointTemplate,
				DefaultMTLSEndpoint:     testMTLSEndpointTemplate,
			},
			s2ARespFn:    validConfigRespMTLSS2A,
			wantEndpoint: testDefaultUniverseEndpoint,
			wantType:     TransportTypeUnknown,
		},
		{
			name: "no client cert, dual S2A addresses, no MTLS MDS cert",
			opts: &Options{
				DefaultEndpointTemplate: testEndpointTemplate,
				DefaultMTLSEndpoint:     testMTLSEndpoint,
			},
			s2ARespFn:    validConfigRespDualS2A,
			wantEndpoint: testDefaultUniverseMTLSEndpoint,
			wantType:     TransportTypeMTLSS2A,
		},
		{
			name: "no client cert, dual S2A addresses, no MTLS MDS cert, MTLSEndpointTemplate",
			opts: &Options{
				DefaultEndpointTemplate: testEndpointTemplate,
				DefaultMTLSEndpoint:     testMTLSEndpointTemplate,
			},
			s2ARespFn:    validConfigRespDualS2A,
			wantEndpoint: testDefaultUniverseMTLSEndpoint,
			wantType:     TransportTypeMTLSS2A,
		},
	}
	defer setupTest(t)()
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			httpGetMetadataMTLSConfig = tc.s2ARespFn
			mtlsConfiguration, _ = queryConfig(slog.New(slog.NewTextHandler(io.Discard, nil)))
			if tc.opts.ClientCertProvider != nil {
				t.Setenv(googleAPIUseCertSource, "true")
			} else {
				t.Setenv(googleAPIUseCertSource, "false")
			}
			transportCreds, _ := GetGRPCTransportCredsAndEndpoint(tc.opts)
			if tc.wantEndpoint != transportCreds.Endpoint {
				t.Fatalf("want endpoint: %s, got %s", tc.wantEndpoint, transportCreds.Endpoint)
			}
			if tc.wantType != transportCreds.TransportType {
				t.Fatalf("want type: %v, got %v", tc.wantType, transportCreds.TransportType)
			}
		})
	}
}

func TestGetHTTPTransportConfig_S2A(t *testing.T) {
	testCases := []struct {
		name        string
		opts        *Options
		s2ARespFn   func(*slog.Logger) (string, error)
		want        string
		isDialFnNil bool
	}{
		{
			name: "has client cert",
			opts: &Options{
				DefaultEndpointTemplate: testEndpointTemplate,
				DefaultMTLSEndpoint:     testMTLSEndpointTemplate,
				ClientCertProvider:      fakeClientCertSource,
			},
			s2ARespFn:   validConfigResp,
			want:        testMTLSEndpointTemplate,
			isDialFnNil: true,
		},
		{
			name: "no client cert, S2A address not empty",
			opts: &Options{
				DefaultEndpointTemplate: testEndpointTemplate,
				DefaultMTLSEndpoint:     testMTLSEndpointTemplate,
			},
			s2ARespFn: validConfigResp,
			want:      testMTLSEndpointTemplate,
		},
		{
			name: "no client cert, S2A address empty",
			opts: &Options{
				DefaultEndpointTemplate: testEndpointTemplate,
				DefaultMTLSEndpoint:     testMTLSEndpointTemplate,
			},
			s2ARespFn:   invalidConfigResp,
			want:        testDefaultUniverseEndpoint,
			isDialFnNil: true,
		},
		{
			name: "no client cert, S2A address not empty, override endpoint",
			opts: &Options{
				DefaultEndpointTemplate: testEndpointTemplate,
				DefaultMTLSEndpoint:     testMTLSEndpointTemplate,
				Endpoint:                testOverrideEndpoint,
			},
			s2ARespFn:   validConfigResp,
			want:        testOverrideEndpoint,
			isDialFnNil: true,
		},
		{
			name: "no client cert, S2A address not empty, but DefaultMTLSEndpoint is not set",
			opts: &Options{
				DefaultEndpointTemplate: testEndpointTemplate,
				DefaultMTLSEndpoint:     "",
			},
			s2ARespFn:   validConfigResp,
			want:        testDefaultUniverseEndpoint,
			isDialFnNil: true,
		},
		{
			name: "no client cert, S2A address not empty, custom HTTP client",
			opts: &Options{
				DefaultEndpointTemplate: testEndpointTemplate,
				DefaultMTLSEndpoint:     testMTLSEndpointTemplate,
				Client:                  http.DefaultClient,
			},
			s2ARespFn:   validConfigResp,
			want:        testDefaultUniverseEndpoint,
			isDialFnNil: true,
		},
		{
			name: "no client cert, MTLS S2A address not empty, no MTLS MDS cert",
			opts: &Options{
				DefaultEndpointTemplate: testEndpointTemplate,
				DefaultMTLSEndpoint:     testMTLSEndpointTemplate,
			},
			s2ARespFn:   validConfigRespMTLSS2A,
			want:        testDefaultUniverseEndpoint,
			isDialFnNil: true,
		},
		{
			name: "no client cert, dual S2A addresses, no MTLS MDS cert",
			opts: &Options{
				DefaultEndpointTemplate: testEndpointTemplate,
				DefaultMTLSEndpoint:     testMTLSEndpointTemplate,
			},
			s2ARespFn:   validConfigRespDualS2A,
			want:        testMTLSEndpointTemplate,
			isDialFnNil: false,
		},
	}
	defer setupTest(t)()
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			httpGetMetadataMTLSConfig = tc.s2ARespFn
			mtlsConfiguration, _ = queryConfig(slog.New(slog.NewTextHandler(io.Discard, nil)))
			if tc.opts.ClientCertProvider != nil {
				t.Setenv(googleAPIUseCertSource, "true")
			} else {
				t.Setenv(googleAPIUseCertSource, "false")
			}
			_, dialFunc, err := GetHTTPTransportConfig(tc.opts)
			if err != nil {
				t.Fatalf("err: %v", err)
			}
			if want, got := tc.isDialFnNil, dialFunc == nil; want != got {
				t.Errorf("expecting returned dialFunc is nil: [%v], got [%v]", tc.isDialFnNil, got)
			}
		})
	}
}

func TestLoadMTLSMDSTransportCreds(t *testing.T) {
	testCases := []struct {
		name     string
		rootFile string
		keyFile  string
		wantErr  bool
	}{
		{
			name:     "missing root file",
			rootFile: "",
			keyFile:  "./testdata/mtls_mds_key.pem",
			wantErr:  true,
		},
		{
			name:     "missing key file",
			rootFile: "./testdata/mtls_mds_root.pem",
			keyFile:  "",
			wantErr:  true,
		},
		{
			name:     "missing both root and key files",
			rootFile: "",
			keyFile:  "",
			wantErr:  true,
		},
		{
			name:     "load credentials success",
			rootFile: "./testdata/mtls_mds_root.pem",
			keyFile:  "./testdata/mtls_mds_key.pem",
			wantErr:  false,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadMTLSMDSTransportCreds(tc.rootFile, tc.keyFile)
			if gotErr := err != nil; gotErr != tc.wantErr {
				t.Errorf("loadMTLSMDSTransportCreds(%q, %q) got error: %v, want error: %v", tc.rootFile, tc.keyFile, gotErr, tc.wantErr)
			}
		})
	}
}

func setupTest(t *testing.T) func() {
	oldHTTPGet := httpGetMetadataMTLSConfig
	t.Setenv(googleAPIUseS2AEnv, "true")
	t.Setenv(internal.UniverseDomainEnvVar, "")

	return func() {
		httpGetMetadataMTLSConfig = oldHTTPGet
	}
}

func TestGetTransportConfig_UniverseDomain(t *testing.T) {
	testCases := []struct {
		name         string
		opts         *Options
		wantEndpoint string
	}{
		{
			name: "google default universe (GDU), no client cert, template is regular endpoint",
			opts: &Options{
				DefaultEndpointTemplate: testDefaultUniverseEndpoint,
				DefaultMTLSEndpoint:     testMTLSEndpointTemplate,
			},
			wantEndpoint: testDefaultUniverseEndpoint,
		},
		{
			name: "google default universe (GDU), no client cert",
			opts: &Options{
				DefaultEndpointTemplate: testEndpointTemplate,
				DefaultMTLSEndpoint:     testMTLSEndpointTemplate,
			},
			wantEndpoint: testDefaultUniverseEndpoint,
		},
		{
			name: "google default universe (GDU), client cert",
			opts: &Options{
				DefaultEndpointTemplate: testEndpointTemplate,
				DefaultMTLSEndpoint:     testMTLSEndpoint,
				ClientCertProvider:      fakeClientCertSource,
			},
			wantEndpoint: testDefaultUniverseMTLSEndpoint,
		},
		{
			name: "google default universe (GDU), client cert, MTLSEndpointTemplate",
			opts: &Options{
				DefaultEndpointTemplate: testEndpointTemplate,
				DefaultMTLSEndpoint:     testMTLSEndpointTemplate,
				ClientCertProvider:      fakeClientCertSource,
			},
			wantEndpoint: testDefaultUniverseMTLSEndpoint,
		},
		{
			name: "UniverseDomain, no client cert",
			opts: &Options{
				DefaultEndpointTemplate: testEndpointTemplate,
				DefaultMTLSEndpoint:     testMTLSEndpointTemplate,
				UniverseDomain:          testUniverseDomain,
			},
			wantEndpoint: testUniverseDomainEndpoint,
		},
		{
			name: "UniverseDomain, client cert",
			opts: &Options{
				DefaultEndpointTemplate: testEndpointTemplate,
				DefaultMTLSEndpoint:     testMTLSEndpointTemplate,
				UniverseDomain:          testUniverseDomain,
				ClientCertProvider:      fakeClientCertSource,
			},
			wantEndpoint: testUniverseDomainMTLSEndpoint,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(internal.UniverseDomainEnvVar, "")
			if tc.opts.ClientCertProvider != nil {
				t.Setenv(googleAPIUseCertSource, "true")
			} else {
				t.Setenv(googleAPIUseCertSource, "false")
			}
			config, err := getTransportConfig(tc.opts)
			if err != nil {
				t.Fatalf("err: %v", err)
			} else {
				if tc.wantEndpoint != config.endpoint {
					t.Errorf("want endpoint: %s, got %s", tc.wantEndpoint, config.endpoint)
				}
			}
		})
	}
}

func TestGetGRPCTransportCredsAndEndpoint_UniverseDomain(t *testing.T) {
	testCases := []struct {
		name              string
		opts              *Options
		envUniverseDomain string
		wantEndpoint      string
	}{
		{
			name: "google default universe (GDU), no client cert",
			opts: &Options{
				DefaultEndpointTemplate: testEndpointTemplate,
				DefaultMTLSEndpoint:     testMTLSEndpointTemplate,
			},
			wantEndpoint: testDefaultUniverseEndpoint,
		},
		{
			name: "google default universe (GDU), no client cert, endpoint",
			opts: &Options{
				DefaultEndpointTemplate: testEndpointTemplate,
				DefaultMTLSEndpoint:     testMTLSEndpointTemplate,
				Endpoint:                testOverrideEndpoint,
			},
			wantEndpoint: testOverrideEndpoint,
		},
		{
			name: "google default universe (GDU), client cert",
			opts: &Options{
				DefaultEndpointTemplate: testEndpointTemplate,
				DefaultMTLSEndpoint:     testMTLSEndpoint,
				ClientCertProvider:      fakeClientCertSource,
			},
			wantEndpoint: testDefaultUniverseMTLSEndpoint,
		},
		{
			name: "google default universe (GDU), client cert, MTLSEndpointTemplate",
			opts: &Options{
				DefaultEndpointTemplate: testEndpointTemplate,
				DefaultMTLSEndpoint:     testMTLSEndpointTemplate,
				ClientCertProvider:      fakeClientCertSource,
			},
			wantEndpoint: testDefaultUniverseMTLSEndpoint,
		},
		{
			name: "google default universe (GDU), client cert, endpoint",
			opts: &Options{
				DefaultEndpointTemplate: testEndpointTemplate,
				DefaultMTLSEndpoint:     testMTLSEndpointTemplate,
				ClientCertProvider:      fakeClientCertSource,
				Endpoint:                testOverrideEndpoint,
			},
			wantEndpoint: testOverrideEndpoint,
		},
		{
			name: "UniverseDomain, no client cert",
			opts: &Options{
				DefaultEndpointTemplate: testEndpointTemplate,
				DefaultMTLSEndpoint:     testMTLSEndpointTemplate,
				UniverseDomain:          testUniverseDomain,
			},
			wantEndpoint: testUniverseDomainEndpoint,
		},
		{
			name: "UniverseDomain from env var, no client cert",
			opts: &Options{
				DefaultEndpointTemplate: testEndpointTemplate,
				DefaultMTLSEndpoint:     testMTLSEndpointTemplate,
			},
			envUniverseDomain: testUniverseDomain,
			wantEndpoint:      testUniverseDomainEndpoint,
		},
		{
			name: "UniverseDomain option overrides env var",
			opts: &Options{
				DefaultEndpointTemplate: testEndpointTemplate,
				DefaultMTLSEndpoint:     testMTLSEndpointTemplate,
				UniverseDomain:          testUniverseDomain,
			},
			envUniverseDomain: "other.example.com",
			wantEndpoint:      testUniverseDomainEndpoint,
		},
		{
			name: "UniverseDomain, no client cert, endpoint",
			opts: &Options{
				DefaultEndpointTemplate: testEndpointTemplate,
				DefaultMTLSEndpoint:     testMTLSEndpointTemplate,
				UniverseDomain:          testUniverseDomain,
				Endpoint:                testOverrideEndpoint,
			},
			wantEndpoint: testOverrideEndpoint,
		},
		{
			name: "UniverseDomain, client cert",
			opts: &Options{
				DefaultEndpointTemplate: testEndpointTemplate,
				DefaultMTLSEndpoint:     testMTLSEndpointTemplate,
				UniverseDomain:          testUniverseDomain,
				ClientCertProvider:      fakeClientCertSource,
			},
			wantEndpoint: testUniverseDomainMTLSEndpoint,
		},
		{
			name: "UniverseDomain from env var, client cert",
			opts: &Options{
				DefaultEndpointTemplate: testEndpointTemplate,
				DefaultMTLSEndpoint:     testMTLSEndpointTemplate,
				ClientCertProvider:      fakeClientCertSource,
			},
			envUniverseDomain: testUniverseDomain,
			wantEndpoint:      testUniverseDomainMTLSEndpoint,
		},
		{
			name: "UniverseDomain, client cert, endpoint",
			opts: &Options{
				DefaultEndpointTemplate: testEndpointTemplate,
				DefaultMTLSEndpoint:     testMTLSEndpointTemplate,
				UniverseDomain:          testUniverseDomain,
				ClientCertProvider:      fakeClientCertSource,
				Endpoint:                testOverrideEndpoint,
			},
			wantEndpoint: testOverrideEndpoint,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(internal.UniverseDomainEnvVar, tc.envUniverseDomain)
			if tc.opts.ClientCertProvider != nil {
				t.Setenv(googleAPIUseCertSource, "true")
			} else {
				t.Setenv(googleAPIUseCertSource, "false")
			}
			transportCreds, err := GetGRPCTransportCredsAndEndpoint(tc.opts)
			if err != nil {
				t.Fatalf("err: %v", err)
			} else {
				if tc.wantEndpoint != transportCreds.Endpoint {
					t.Errorf("want endpoint: %s, got %s", tc.wantEndpoint, transportCreds.Endpoint)
				}
			}
		})
	}
}

func TestGetClientCertificateProvider(t *testing.T) {
	testCases := []struct {
		name              string
		opts              *Options
		useCertEnvVar     string
		envUniverseDomain string
		wantCertProvider  cert.Provider
		wantErr           error
	}{
		{
			name: "UseCertEnvVar false, Domain is GDU",
			opts: &Options{
				UniverseDomain:     internal.DefaultUniverseDomain,
				ClientCertProvider: fakeClientCertSource,
				Endpoint:           testDefaultUniverseEndpoint,
			},
			useCertEnvVar:    "false",
			wantCertProvider: nil,
		},
		{
			name: "UseCertEnvVar unset, Domain is not GDU",
			opts: &Options{
				UniverseDomain:     testUniverseDomain,
				ClientCertProvider: fakeClientCertSource,
				Endpoint:           testOverrideEndpoint,
			},
			useCertEnvVar:    "unset",
			wantCertProvider: nil,
		},
		{
			name: "UseCertEnvVar unset, Domain is not GDU via env var",
			opts: &Options{
				ClientCertProvider: fakeClientCertSource,
				Endpoint:           testOverrideEndpoint,
			},
			useCertEnvVar:     "unset",
			envUniverseDomain: testUniverseDomain,
			wantCertProvider:  nil,
		},
		{
			name: "UseCertEnvVar unset, explicit GDU overrides non-GDU env var",
			opts: &Options{
				UniverseDomain:     internal.DefaultUniverseDomain,
				ClientCertProvider: fakeClientCertSource,
				Endpoint:           testDefaultUniverseEndpoint,
			},
			useCertEnvVar:     "unset",
			envUniverseDomain: testUniverseDomain,
			wantCertProvider:  fakeClientCertSource,
		},
		{
			name: "UseCertEnvVar unset, Domain is GDU",
			opts: &Options{
				UniverseDomain:     internal.DefaultUniverseDomain,
				ClientCertProvider: fakeClientCertSource,
				Endpoint:           testDefaultUniverseEndpoint,
			},
			useCertEnvVar:    "unset",
			wantCertProvider: fakeClientCertSource,
		},
		{
			name: "UseCertEnvVar true, Domain is not GDU",
			opts: &Options{
				UniverseDomain:     testUniverseDomain,
				ClientCertProvider: fakeClientCertSource,
				Endpoint:           testOverrideEndpoint,
			},
			useCertEnvVar:    "true",
			wantCertProvider: fakeClientCertSource,
		},
		{
			name: "UseCertEnvVar true, Domain is not GDU via env var",
			opts: &Options{
				ClientCertProvider: fakeClientCertSource,
				Endpoint:           testOverrideEndpoint,
			},
			useCertEnvVar:     "true",
			envUniverseDomain: testUniverseDomain,
			wantCertProvider:  fakeClientCertSource,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(internal.UniverseDomainEnvVar, tc.envUniverseDomain)
			if tc.useCertEnvVar != "unset" {
				t.Setenv(googleAPIUseCertSource, tc.useCertEnvVar)
			} else {
				t.Setenv(googleAPIUseCertSource, "")
				os.Unsetenv(googleAPIUseCertSource)
			}
			certProvider, err := GetClientCertificateProvider(tc.opts)
			if err != nil {
				if err != tc.wantErr {
					t.Fatalf("err: %v", err)
				}
			} else {
				want := fmt.Sprintf("%v", tc.wantCertProvider)
				got := fmt.Sprintf("%v", certProvider)
				if want != got {
					t.Errorf("want cert provider: %v, got %v", want, got)
				}
			}
		})
	}
}

func TestGetEndpoint_NonGDUMTLSGuard(t *testing.T) {
	testCases := []struct {
		name              string
		opts              *Options
		envUniverseDomain string
		mtlsModeEnv       string
		useCertEnv        string
		useS2AEnv         string
		wantEndpoint      string
		wantErr           error
	}{
		{
			name: "non-GDU forced mTLS with hardcoded GDU DefaultMTLSEndpoint rejected",
			opts: &Options{
				DefaultEndpointTemplate: "monitoring.UNIVERSE_DOMAIN:443",
				DefaultMTLSEndpoint:     "monitoring.mtls.googleapis.com:443",
				UniverseDomain:          testUniverseDomain,
			},
			mtlsModeEnv: "always",
			useCertEnv:  "false",
			wantErr:     errUniverseNotSupportedMTLS,
		},
		{
			name: "non-GDU env var forced mTLS with hardcoded GDU DefaultMTLSEndpoint rejected",
			opts: &Options{
				DefaultEndpointTemplate: "monitoring.UNIVERSE_DOMAIN:443",
				DefaultMTLSEndpoint:     "monitoring.mtls.googleapis.com:443",
			},
			envUniverseDomain: testUniverseDomain,
			mtlsModeEnv:       "always",
			useCertEnv:        "false",
			wantErr:           errUniverseNotSupportedMTLS,
		},
		{
			name: "non-GDU client cert with hardcoded GDU DefaultMTLSEndpoint rejected",
			opts: &Options{
				DefaultEndpointTemplate: "monitoring.UNIVERSE_DOMAIN:443",
				DefaultMTLSEndpoint:     "monitoring.mtls.googleapis.com:443",
				UniverseDomain:          testUniverseDomain,
				ClientCertProvider:      fakeClientCertSource,
			},
			mtlsModeEnv: "auto",
			useCertEnv:  "true",
			wantErr:     errUniverseNotSupportedMTLS,
		},
		{
			name: "non-GDU env var client cert with hardcoded GDU DefaultMTLSEndpoint rejected",
			opts: &Options{
				DefaultEndpointTemplate: "monitoring.UNIVERSE_DOMAIN:443",
				DefaultMTLSEndpoint:     "monitoring.mtls.googleapis.com:443",
				ClientCertProvider:      fakeClientCertSource,
			},
			envUniverseDomain: testUniverseDomain,
			mtlsModeEnv:       "auto",
			useCertEnv:        "true",
			wantErr:           errUniverseNotSupportedMTLS,
		},
		{
			name: "non-GDU forced mTLS with templated DefaultMTLSEndpoint allowed",
			opts: &Options{
				DefaultEndpointTemplate: testEndpointTemplate,
				DefaultMTLSEndpoint:     testMTLSEndpointTemplate,
				UniverseDomain:          testUniverseDomain,
			},
			mtlsModeEnv:  "always",
			useCertEnv:   "false",
			wantEndpoint: testUniverseDomainMTLSEndpoint,
		},
		{
			name: "non-GDU env var forced mTLS with templated DefaultMTLSEndpoint allowed",
			opts: &Options{
				DefaultEndpointTemplate: testEndpointTemplate,
				DefaultMTLSEndpoint:     testMTLSEndpointTemplate,
			},
			envUniverseDomain: testUniverseDomain,
			mtlsModeEnv:       "always",
			useCertEnv:        "false",
			wantEndpoint:      testUniverseDomainMTLSEndpoint,
		},
		{
			name: "non-GDU mTLS never with hardcoded GDU DefaultMTLSEndpoint uses default endpoint",
			opts: &Options{
				DefaultEndpointTemplate: "monitoring.UNIVERSE_DOMAIN:443",
				DefaultMTLSEndpoint:     "monitoring.mtls.googleapis.com:443",
				UniverseDomain:          testUniverseDomain,
				ClientCertProvider:      fakeClientCertSource,
			},
			mtlsModeEnv:  "never",
			useCertEnv:   "true",
			wantEndpoint: "monitoring.example.com:443",
		},
		{
			name: "non-GDU S2A skipped when DefaultMTLSEndpoint is GDU hardcoded",
			opts: &Options{
				DefaultEndpointTemplate: "monitoring.UNIVERSE_DOMAIN:443",
				DefaultMTLSEndpoint:     "monitoring.mtls.googleapis.com:443",
				UniverseDomain:          testUniverseDomain,
			},
			mtlsModeEnv:  "auto",
			useCertEnv:   "false",
			useS2AEnv:    "true",
			wantEndpoint: "monitoring.example.com:443",
		},
		{
			name: "non-GDU env var S2A skipped when DefaultMTLSEndpoint is GDU hardcoded",
			opts: &Options{
				DefaultEndpointTemplate: "monitoring.UNIVERSE_DOMAIN:443",
				DefaultMTLSEndpoint:     "monitoring.mtls.googleapis.com:443",
			},
			envUniverseDomain: testUniverseDomain,
			mtlsModeEnv:       "auto",
			useCertEnv:        "false",
			useS2AEnv:         "true",
			wantEndpoint:      "monitoring.example.com:443",
		},
	}

	oldHTTPGet := httpGetMetadataMTLSConfig
	oldMTLSConfig := mtlsConfiguration
	t.Cleanup(func() {
		httpGetMetadataMTLSConfig = oldHTTPGet
		mtlsConfiguration = oldMTLSConfig
	})

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(internal.UniverseDomainEnvVar, tc.envUniverseDomain)
			t.Setenv(googleAPIUseMTLS, tc.mtlsModeEnv)
			t.Setenv(googleAPIUseCertSource, tc.useCertEnv)
			if tc.useS2AEnv != "" {
				t.Setenv(googleAPIUseS2AEnv, tc.useS2AEnv)
				httpGetMetadataMTLSConfig = validConfigResp
				mtlsConfiguration, _ = queryConfig(slog.New(slog.NewTextHandler(io.Discard, nil)))
			} else {
				t.Setenv(googleAPIUseS2AEnv, "false")
			}

			grpcCreds, err := GetGRPCTransportCredsAndEndpoint(tc.opts)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("GetGRPCTransportCredsAndEndpoint() err = %v, want %v", err, tc.wantErr)
				}
				if _, _, httpErr := GetHTTPTransportConfig(tc.opts); !errors.Is(httpErr, tc.wantErr) {
					t.Fatalf("GetHTTPTransportConfig() err = %v, want %v", httpErr, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("GetGRPCTransportCredsAndEndpoint() unexpected err: %v", err)
			}
			if grpcCreds.Endpoint != tc.wantEndpoint {
				t.Errorf("GetGRPCTransportCredsAndEndpoint() endpoint = %q, want %q", grpcCreds.Endpoint, tc.wantEndpoint)
			}
			if grpcCreds.TransportType != TransportTypeUnknown {
				t.Errorf("GetGRPCTransportCredsAndEndpoint() transportType = %v, want TransportTypeUnknown", grpcCreds.TransportType)
			}
		})
	}
}
