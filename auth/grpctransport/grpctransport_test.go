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

package grpctransport

import (
	"context"
	"crypto/tls"
	"errors"
	"log"
	"net"
	"os"
	"strings"
	"testing"

	"cloud.google.com/go/auth"
	"cloud.google.com/go/auth/credentials"
	echo "cloud.google.com/go/auth/grpctransport/testdata"
	"cloud.google.com/go/auth/internal"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
)

func TestDial_FailsValidation(t *testing.T) {
	tests := []struct {
		name string
		opts *Options
	}{
		{
			name: "missing options",
		},
		{
			name: "has creds with disable options, tp",
			opts: &Options{
				DisableAuthentication: true,
				Credentials: auth.NewCredentials(&auth.CredentialsOptions{
					TokenProvider: &staticTP{tok: &auth.Token{Value: "fakeToken"}},
				}),
			},
		},
		{
			name: "has creds with disable options, cred file",
			opts: &Options{
				DisableAuthentication: true,
				DetectOpts: &credentials.DetectOptions{
					CredentialsFile: "abc.123",
				},
			},
		},
		{
			name: "has creds with disable options, cred json",
			opts: &Options{
				DisableAuthentication: true,
				DetectOpts: &credentials.DetectOptions{
					CredentialsJSON: []byte(`{"foo":"bar"}`),
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Dial(context.Background(), false, tt.opts)
			if err == nil {
				t.Fatal("NewClient() = _, nil, want error")
			}
		})
	}
}

func TestDial_SkipValidation(t *testing.T) {
	opts := &Options{
		DisableAuthentication: true,
		Credentials: auth.NewCredentials(&auth.CredentialsOptions{
			TokenProvider: &staticTP{tok: &auth.Token{Value: "fakeToken"}},
		}),
	}
	t.Run("invalid opts", func(t *testing.T) {
		if err := opts.validate(); err == nil {
			t.Fatalf("opts.validate() = nil, want error")
		}
	})

	t.Run("skip invalid opts", func(t *testing.T) {
		opts.InternalOptions = &InternalOptions{SkipValidation: true}
		if err := opts.validate(); err != nil {
			t.Fatalf("opts.validate() = %v, want nil", err)
		}
	})
}

func TestOptions_ResolveDetectOptions(t *testing.T) {
	tests := []struct {
		name string
		in   *Options
		want *credentials.DetectOptions
	}{
		{
			name: "base",
			in: &Options{
				DetectOpts: &credentials.DetectOptions{
					Scopes:          []string{"scope"},
					CredentialsFile: "/path/to/a/file",
				},
			},
			want: &credentials.DetectOptions{
				Scopes:          []string{"scope"},
				CredentialsFile: "/path/to/a/file",
			},
		},
		{
			name: "self-signed, with scope",
			in: &Options{
				InternalOptions: &InternalOptions{
					EnableJWTWithScope: true,
				},
				DetectOpts: &credentials.DetectOptions{
					Scopes:          []string{"scope"},
					CredentialsFile: "/path/to/a/file",
				},
			},
			want: &credentials.DetectOptions{
				Scopes:           []string{"scope"},
				CredentialsFile:  "/path/to/a/file",
				UseSelfSignedJWT: true,
			},
		},
		{
			name: "self-signed, with aud",
			in: &Options{
				DetectOpts: &credentials.DetectOptions{
					Audience:        "aud",
					CredentialsFile: "/path/to/a/file",
				},
			},
			want: &credentials.DetectOptions{
				Audience:         "aud",
				CredentialsFile:  "/path/to/a/file",
				UseSelfSignedJWT: true,
			},
		},
		{
			name: "use default scopes",
			in: &Options{
				InternalOptions: &InternalOptions{
					DefaultScopes:   []string{"default"},
					DefaultAudience: "default",
				},
				DetectOpts: &credentials.DetectOptions{
					CredentialsFile: "/path/to/a/file",
				},
			},
			want: &credentials.DetectOptions{
				Scopes:          []string{"default"},
				CredentialsFile: "/path/to/a/file",
			},
		},
		{
			name: "don't use default scopes, scope provided",
			in: &Options{
				InternalOptions: &InternalOptions{
					DefaultScopes:   []string{"default"},
					DefaultAudience: "default",
				},
				DetectOpts: &credentials.DetectOptions{
					Scopes:          []string{"non-default"},
					CredentialsFile: "/path/to/a/file",
				},
			},
			want: &credentials.DetectOptions{
				Scopes:          []string{"non-default"},
				CredentialsFile: "/path/to/a/file",
			},
		},
		{
			name: "don't use default scopes, aud provided",
			in: &Options{
				InternalOptions: &InternalOptions{
					DefaultScopes:   []string{"default"},
					DefaultAudience: "default",
				},
				DetectOpts: &credentials.DetectOptions{
					Audience:        "non-default",
					CredentialsFile: "/path/to/a/file",
				},
			},
			want: &credentials.DetectOptions{
				Audience:         "non-default",
				CredentialsFile:  "/path/to/a/file",
				UseSelfSignedJWT: true,
			},
		},
		{
			name: "use default aud",
			in: &Options{
				InternalOptions: &InternalOptions{
					DefaultAudience: "default",
				},
				DetectOpts: &credentials.DetectOptions{
					CredentialsFile: "/path/to/a/file",
				},
			},
			want: &credentials.DetectOptions{
				Audience:        "default",
				CredentialsFile: "/path/to/a/file",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.in.resolveDetectOptions()
			if diff := cmp.Diff(tt.want, got, cmpopts.IgnoreFields(credentials.DetectOptions{}, "Logger")); diff != "" {
				t.Errorf("mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestGrpcCredentialsProvider_GetClientUniverseDomain(t *testing.T) {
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
			at := &grpcCredentialsProvider{clientUniverseDomain: tt.clientUniverseDomain}
			got := at.getClientUniverseDomain()
			if got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestGrpcCredentialsProvider_TokenType(t *testing.T) {
	tests := []struct {
		name string
		tok  *auth.Token
		want string
	}{
		{
			name: "type set",
			tok: &auth.Token{
				Value: "token",
				Type:  "Basic",
			},
			want: "Basic token",
		},
		{
			name: "type set",
			tok: &auth.Token{
				Value: "token",
			},
			want: "Bearer token",
		},
	}
	for _, tc := range tests {
		cp := grpcCredentialsProvider{
			creds: &auth.Credentials{
				TokenProvider: &staticTP{tok: tc.tok},
			},
		}
		m, err := cp.GetRequestMetadata(context.Background(), "")
		if err != nil {
			log.Fatalf("cp.GetRequestMetadata() = %v, want nil", err)
		}
		if got := m["authorization"]; got != tc.want {
			t.Fatalf("got %q, want %q", got, tc.want)
		}
	}
}

type mockRABProvider struct {
	gotCtx context.Context
}

func (m *mockRABProvider) GetHeaderValue(ctx context.Context, reqURL string, token *auth.Token) string {
	m.gotCtx = ctx
	return ""
}

func TestGrpcCredentialsProvider_GetRequestMetadata_Context(t *testing.T) {
	type testKeyType struct{}
	var testKey testKeyType
	testCtx := context.WithValue(context.Background(), testKey, "testVal")

	rabProvider := &mockRABProvider{}
	cp := grpcCredentialsProvider{
		creds: &auth.Credentials{
			TokenProvider: &staticTP{
				tok: &auth.Token{
					Value: "token",
					Metadata: map[string]any{
						"regionalaccessboundary.ProviderKey": rabProvider,
					},
				},
			},
		},
	}

	_, err := cp.GetRequestMetadata(testCtx, "")
	if err != nil {
		t.Fatalf("cp.GetRequestMetadata() unexpected error: %v", err)
	}

	if rabProvider.gotCtx == nil {
		t.Fatal("GetRequestMetadata did not pass context to RAB provider")
	}
	if v := rabProvider.gotCtx.Value(testKey); v != "testVal" {
		t.Errorf("GetRequestMetadata did not pass context to RAB provider, got value %v", v)
	}
}

func TestNewClient_DetectedServiceAccount(t *testing.T) {
	testQuota := "testquota"
	wantHeader := "bar"
	t.Setenv(internal.QuotaProjectEnvVar, testQuota)
	l, err := net.Listen("tcp", "localhost:0")
	if err != nil {
		t.Fatal(err)
	}
	gsrv := grpc.NewServer()
	defer gsrv.Stop()
	echo.RegisterEchoerServer(gsrv, &fakeEchoService{
		Fn: func(ctx context.Context, _ *echo.EchoRequest) (*echo.EchoReply, error) {
			md, ok := metadata.FromIncomingContext(ctx)
			if !ok {
				t.Error("unable to extract metadata")
				return nil, errors.New("oops")
			}
			if got := md.Get("authorization"); len(got) != 1 {
				t.Errorf(`got "", want an auth token`)
			}
			if got := md.Get("Foo"); len(got) != 1 || got[0] != wantHeader {
				t.Errorf("got %q, want %q", got, wantHeader)
			}
			if got := md.Get(quotaProjectHeaderKey); len(got) != 1 || got[0] != testQuota {
				t.Errorf("got %q, want %q", got, testQuota)
			}
			return &echo.EchoReply{}, nil
		},
	})
	go func() {
		if err := gsrv.Serve(l); err != nil {
			panic(err)
		}
	}()

	pool, err := Dial(context.Background(), false, &Options{
		Metadata: map[string]string{"Foo": wantHeader},
		InternalOptions: &InternalOptions{
			DefaultEndpointTemplate: l.Addr().String(),
		},
		DetectOpts: &credentials.DetectOptions{
			Audience:         l.Addr().String(),
			CredentialsFile:  "../internal/testdata/sa_universe_domain.json",
			UseSelfSignedJWT: true,
		},
		GRPCDialOpts:   []grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())},
		UniverseDomain: "example.com", // Also configured in sa_universe_domain.json
	})
	if err != nil {
		t.Fatalf("NewClient() = %v", err)
	}
	client := echo.NewEchoerClient(pool)
	if _, err := client.Echo(context.Background(), &echo.EchoRequest{}); err != nil {
		t.Fatalf("client.Echo() = %v", err)
	}
}

func TestGRPCKeyProvider_GetRequestMetadata(t *testing.T) {
	apiKey := "MY_API_KEY"
	reason := "MY_REQUEST_REASON"
	ts := grpcKeyProvider{
		apiKey: apiKey,
		metadata: map[string]string{
			"X-goog-request-reason": reason,
		},
	}
	got, err := ts.GetRequestMetadata(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"X-goog-api-key":        ts.apiKey,
		"X-goog-request-reason": reason,
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("mismatch (-want +got):\n%s", diff)
	}
}

func TestNewClient_QuotaPrecedence(t *testing.T) {
	testQuota := "testquotaWins"
	t.Setenv(internal.QuotaProjectEnvVar, "testquotaLoses")
	l, err := net.Listen("tcp", "localhost:0")
	if err != nil {
		t.Fatal(err)
	}
	gsrv := grpc.NewServer()
	defer gsrv.Stop()
	echo.RegisterEchoerServer(gsrv, &fakeEchoService{
		Fn: func(ctx context.Context, _ *echo.EchoRequest) (*echo.EchoReply, error) {
			md, ok := metadata.FromIncomingContext(ctx)
			if !ok {
				t.Error("unable to extract metadata")
				return nil, errors.New("oops")
			}
			if got := md.Get(quotaProjectHeaderKey); len(got) != 1 || got[0] != testQuota {
				t.Errorf("got %q, want %q", got, testQuota)
			}
			return &echo.EchoReply{}, nil
		},
	})
	go func() {
		if err := gsrv.Serve(l); err != nil {
			panic(err)
		}
	}()

	pool, err := Dial(context.Background(), false, &Options{
		Metadata: map[string]string{quotaProjectHeaderKey: "testquotaWins"},
		InternalOptions: &InternalOptions{
			DefaultEndpointTemplate: l.Addr().String(),
		},
		DetectOpts: &credentials.DetectOptions{
			Audience:         l.Addr().String(),
			CredentialsFile:  "../internal/testdata/sa_universe_domain.json",
			UseSelfSignedJWT: true,
		},
		GRPCDialOpts:   []grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())},
		UniverseDomain: "example.com", // Also configured in sa_universe_domain.json
	})
	if err != nil {
		t.Fatalf("NewClient() = %v", err)
	}
	client := echo.NewEchoerClient(pool)
	if _, err := client.Echo(context.Background(), &echo.EchoRequest{}); err != nil {
		t.Fatalf("client.Echo() = %v", err)
	}
}

type staticTP struct {
	tok *auth.Token
}

func (tp *staticTP) Token(context.Context) (*auth.Token, error) {
	return tp.tok, nil
}

type fakeEchoService struct {
	Fn func(context.Context, *echo.EchoRequest) (*echo.EchoReply, error)
	echo.UnimplementedEchoerServer
}

func (s *fakeEchoService) Echo(c context.Context, r *echo.EchoRequest) (*echo.EchoReply, error) {
	return s.Fn(c, r)
}

func TestGrpcCredentialsProvider_GetRequestMetadata_ValidatesUniverseDomainBeforeToken(t *testing.T) {
	tests := []struct {
		name                 string
		clientUniverseDomain string
		envUniverseDomain    string
		credUniverseDomain   string
		tokenMetadata        map[string]any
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
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(internal.UniverseDomainEnvVar, tt.envUniverseDomain)
			tp := &countingTP{base: &staticTP{tok: &auth.Token{
				Value:    "fake-token",
				Metadata: tt.tokenMetadata,
			}}}
			var udp auth.CredentialsPropertyProvider
			if tt.credUniverseDomain != "" {
				udp = internal.StaticCredentialsProperty(tt.credUniverseDomain)
			}
			cp := &grpcCredentialsProvider{
				creds: auth.NewCredentials(&auth.CredentialsOptions{
					TokenProvider:          tp,
					UniverseDomainProvider: udp,
				}),
				clientUniverseDomain: tt.clientUniverseDomain,
			}
			_, err := cp.GetRequestMetadata(context.Background(), "")
			if (err != nil) != tt.wantErr {
				t.Fatalf("GetRequestMetadata() error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr && !strings.Contains(err.Error(), "does not match the universe domain") {
				t.Errorf("GetRequestMetadata() error = %q, want universe domain mismatch error", err.Error())
			}
			if tp.calls != tt.wantTokenCalls {
				t.Errorf("Token() called %d times, want %d", tp.calls, tt.wantTokenCalls)
			}
		})
	}
}

func TestDial_UniverseDomainEnvVar(t *testing.T) {
	fakeCertProvider := func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
		return nil, nil
	}

	t.Run("non-GDU env var resolves endpoint template and disables default client cert", func(t *testing.T) {
		t.Setenv(internal.UniverseDomainEnvVar, "example.com")
		t.Setenv("GOOGLE_API_USE_CLIENT_CERTIFICATE", "")
		os.Unsetenv("GOOGLE_API_USE_CLIENT_CERTIFICATE")
		t.Setenv("GOOGLE_API_USE_MTLS_ENDPOINT", "")
		t.Setenv("EXPERIMENTAL_GOOGLE_API_USE_S2A", "false")

		origDialContext := grpcDialContext
		var gotTarget string
		grpcDialContext = func(_ context.Context, target string, _ ...grpc.DialOption) (*grpc.ClientConn, error) {
			gotTarget = target
			return nil, nil
		}
		t.Cleanup(func() { grpcDialContext = origDialContext })

		opts := &Options{
			DisableTelemetry:   true,
			ClientCertProvider: fakeCertProvider,
			Credentials: auth.NewCredentials(&auth.CredentialsOptions{
				TokenProvider:          &staticTP{tok: &auth.Token{Value: "fakeToken"}},
				UniverseDomainProvider: internal.StaticCredentialsProperty("example.com"),
			}),
			InternalOptions: &InternalOptions{
				DefaultEndpointTemplate: "storage.UNIVERSE_DOMAIN:443",
			},
		}
		if _, err := dial(context.Background(), true, opts); err != nil {
			t.Fatalf("dial() = %v, want nil", err)
		}
		if want := "storage.example.com:443"; gotTarget != want {
			t.Errorf("dial() target = %q, want %q", gotTarget, want)
		}
		if opts.ClientCertProvider != nil {
			t.Errorf("opts.ClientCertProvider = non-nil, want nil for non-GDU env var")
		}
	})

	t.Run("non-GDU env var rejects forced mTLS on hardcoded GDU endpoint", func(t *testing.T) {
		t.Setenv(internal.UniverseDomainEnvVar, "example.com")
		t.Setenv("GOOGLE_API_USE_CLIENT_CERTIFICATE", "false")
		t.Setenv("GOOGLE_API_USE_MTLS_ENDPOINT", "always")

		_, err := dial(context.Background(), true, &Options{
			DisableTelemetry: true,
			Credentials: auth.NewCredentials(&auth.CredentialsOptions{
				TokenProvider:          &staticTP{tok: &auth.Token{Value: "fakeToken"}},
				UniverseDomainProvider: internal.StaticCredentialsProperty("example.com"),
			}),
			InternalOptions: &InternalOptions{
				DefaultEndpointTemplate: "storage.UNIVERSE_DOMAIN:443",
				DefaultMTLSEndpoint:     "storage.mtls.googleapis.com:443",
			},
		})
		if err == nil {
			t.Fatal("dial() = _, nil, want mTLS non-GDU error")
		}
		if !strings.Contains(err.Error(), "mTLS is not supported in any universe other than googleapis.com") {
			t.Errorf("dial() err = %q, want mTLS non-GDU error", err.Error())
		}
	})
}
