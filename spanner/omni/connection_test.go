/*
Copyright 2026 Google LLC

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package omni

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/api/option"
	"google.golang.org/api/option/internaloption"
	gtransport "google.golang.org/api/transport/grpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/resolver"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func generateCerts(t *testing.T) (caFile, certFile, keyFile string) {
	t.Helper()

	// Generate CA
	caPrivKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("failed to generate ca key: %v", err)
	}
	caTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject: pkix.Name{
			Organization: []string{"Test CA Org"},
		},
		NotBefore:             time.Now(),
		NotAfter:              time.Now().Add(1 * time.Hour),
		IsCA:                  true,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth},
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
	}
	caBytes, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caPrivKey.PublicKey, caPrivKey)
	if err != nil {
		t.Fatalf("failed to create ca cert: %v", err)
	}

	tempDir := t.TempDir()
	caFile = filepath.Join(tempDir, "ca.pem")
	caOut, err := os.Create(caFile)
	if err != nil {
		t.Fatalf("failed to open ca.pem: %v", err)
	}
	defer caOut.Close()
	if err := pem.Encode(caOut, &pem.Block{Type: "CERTIFICATE", Bytes: caBytes}); err != nil {
		t.Fatalf("failed to write ca.pem: %v", err)
	}

	// Generate Client Cert/Key
	clientPrivKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("failed to generate client key: %v", err)
	}
	clientTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject: pkix.Name{
			Organization: []string{"Test Client Org"},
		},
		NotBefore:   time.Now(),
		NotAfter:    time.Now().Add(1 * time.Hour),
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		KeyUsage:    x509.KeyUsageDigitalSignature,
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
	}
	clientBytes, err := x509.CreateCertificate(rand.Reader, clientTemplate, caTemplate, &clientPrivKey.PublicKey, caPrivKey)
	if err != nil {
		t.Fatalf("failed to create client cert: %v", err)
	}

	certFile = filepath.Join(tempDir, "client.pem")
	certOut, err := os.Create(certFile)
	if err != nil {
		t.Fatalf("failed to open client.pem: %v", err)
	}
	defer certOut.Close()
	if err := pem.Encode(certOut, &pem.Block{Type: "CERTIFICATE", Bytes: clientBytes}); err != nil {
		t.Fatalf("failed to write client.pem: %v", err)
	}

	keyFile = filepath.Join(tempDir, "client.key")
	keyOut, err := os.OpenFile(keyFile, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		t.Fatalf("failed to open client.key: %v", err)
	}
	defer keyOut.Close()
	privBytes, err := x509.MarshalECPrivateKey(clientPrivKey)
	if err != nil {
		t.Fatalf("failed to marshal client key: %v", err)
	}
	if err := pem.Encode(keyOut, &pem.Block{Type: "EC PRIVATE KEY", Bytes: privBytes}); err != nil {
		t.Fatalf("failed to write client.key: %v", err)
	}

	return caFile, certFile, keyFile
}

// generateServerCert generates a self-signed test CA PEM file and a CA-signed
// server certificate valid for "localhost" so bufconn tests exercise real TLS.
func generateServerCert(t *testing.T) (caFile string, serverCert tls.Certificate) {
	t.Helper()

	caPrivKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("failed to generate ca key: %v", err)
	}
	caTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{Organization: []string{"Test CA Org"}},
		NotBefore:             time.Now().Add(-1 * time.Minute),
		NotAfter:              time.Now().Add(1 * time.Hour),
		IsCA:                  true,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
	}
	caBytes, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caPrivKey.PublicKey, caPrivKey)
	if err != nil {
		t.Fatalf("failed to create ca cert: %v", err)
	}

	caFile = filepath.Join(t.TempDir(), "ca.pem")
	caOut, err := os.Create(caFile)
	if err != nil {
		t.Fatalf("failed to open ca.pem: %v", err)
	}
	defer caOut.Close()
	if err := pem.Encode(caOut, &pem.Block{Type: "CERTIFICATE", Bytes: caBytes}); err != nil {
		t.Fatalf("failed to write ca.pem: %v", err)
	}

	serverPrivKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("failed to generate server key: %v", err)
	}
	serverTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "localhost"},
		NotBefore:    time.Now().Add(-1 * time.Minute),
		NotAfter:     time.Now().Add(1 * time.Hour),
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		KeyUsage:     x509.KeyUsageDigitalSignature,
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1)},
	}
	serverBytes, err := x509.CreateCertificate(rand.Reader, serverTemplate, caTemplate, &serverPrivKey.PublicKey, caPrivKey)
	if err != nil {
		t.Fatalf("failed to create server cert: %v", err)
	}
	return caFile, tls.Certificate{
		Certificate: [][]byte{serverBytes},
		PrivateKey:  serverPrivKey,
	}
}

func TestConnectionOptions(t *testing.T) {
	t.Run("plaintext connection options", func(t *testing.T) {
		opts, err := ConnectionOptions(true, "", "", "")
		if err != nil {
			t.Fatalf("ConnectionOptions() unexpected error: %v", err)
		}
		if len(opts) != 1 {
			t.Errorf("expected 1 connection option, got %v", len(opts))
		}
	})

	t.Run("valid TLS connection options (System Roots)", func(t *testing.T) {
		opts, err := ConnectionOptions(false, "", "", "")
		if err != nil {
			t.Fatalf("ConnectionOptions() unexpected error: %v", err)
		}
		if len(opts) != 1 {
			t.Errorf("expected 1 connection option, got %v", len(opts))
		}
	})

	t.Run("valid TLS connection options (One-way TLS)", func(t *testing.T) {
		caFile, _, _ := generateCerts(t)
		opts, err := ConnectionOptions(false, caFile, "", "")
		if err != nil {
			t.Fatalf("ConnectionOptions() unexpected error: %v", err)
		}
		if len(opts) != 1 {
			t.Errorf("expected 1 connection option, got %v", len(opts))
		}
	})

	t.Run("valid mTLS connection options", func(t *testing.T) {
		caFile, certFile, keyFile := generateCerts(t)
		opts, err := ConnectionOptions(false, caFile, certFile, keyFile)
		if err != nil {
			t.Fatalf("ConnectionOptions() unexpected error: %v", err)
		}
		if len(opts) != 1 {
			t.Errorf("expected 1 connection option, got %v", len(opts))
		}
	})

	t.Run("missing CA cert file returns error", func(t *testing.T) {
		_, err := ConnectionOptions(false, "nonexistent-ca-file.pem", "", "")
		if err == nil {
			t.Fatal("expected error for nonexistent CA cert file")
		}
	})

	t.Run("missing client cert file returns error", func(t *testing.T) {
		caFile, _, keyFile := generateCerts(t)
		_, err := ConnectionOptions(false, caFile, "nonexistent-client-file.pem", keyFile)
		if err == nil {
			t.Fatal("expected error for nonexistent client cert file")
		}
	})

	t.Run("missing client key file returns error", func(t *testing.T) {
		caFile, certFile, _ := generateCerts(t)
		_, err := ConnectionOptions(false, caFile, certFile, "nonexistent-key-file.key")
		if err == nil {
			t.Fatal("expected error for nonexistent client key file")
		}
	})

	t.Run("only client certificate provided returns error", func(t *testing.T) {
		caFile, certFile, _ := generateCerts(t)
		_, err := ConnectionOptions(false, caFile, certFile, "")
		if err == nil {
			t.Fatal("expected error when client key is missing for mTLS")
		}
	})

	t.Run("only client key provided returns error", func(t *testing.T) {
		caFile, _, keyFile := generateCerts(t)
		_, err := ConnectionOptions(false, caFile, "", keyFile)
		if err == nil {
			t.Fatal("expected error when client certificate is missing for mTLS")
		}
	})
}

type mockLoginServer struct {
	handler func(grpc.ServerStream) error
}

func (s *mockLoginServer) Login(stream grpc.ServerStream) error {
	return s.handler(stream)
}

func startMockServer(t *testing.T, handler func(grpc.ServerStream) error, serverOpts ...grpc.ServerOption) (*bufconn.Listener, func()) {
	t.Helper()
	lis := bufconn.Listen(1024 * 1024)
	server := grpc.NewServer(serverOpts...)
	server.RegisterService(&grpc.ServiceDesc{
		ServiceName: "google.spanner.auth.v1.LoginService",
		HandlerType: (*interface{})(nil),
		Streams: []grpc.StreamDesc{
			{
				StreamName: "Login",
				Handler: func(srv interface{}, stream grpc.ServerStream) error {
					return srv.(*mockLoginServer).Login(stream)
				},
				ServerStreams: true,
				ClientStreams: true,
			},
		},
	}, &mockLoginServer{handler: handler})

	go func() {
		_ = server.Serve(lis)
	}()

	cleanup := func() {
		server.Stop()
		_ = lis.Close()
	}

	return lis, cleanup
}

func TestTokenSource_ServerUnsupportedProtocol(t *testing.T) {
	caFile, serverCert := generateServerCert(t)
	lis, cleanup := startMockServer(t, func(stream grpc.ServerStream) error {
		req := &LoginRequest{}
		if err := stream.RecvMsg(req); err != nil {
			return err
		}
		resp := &LoginResponse{
			Response: &LoginResponse_HandshakeResponse{
				HandshakeResponse: &PasswordAuthenticationHandshakeResponse{
					PasswordAuthenticationProtocol: PasswordAuthenticationProtocol_PASSWORD_AUTHENTICATION_PROTOCOL_UNSPECIFIED,
				},
			},
		}
		return stream.SendMsg(resp)
	}, grpc.Creds(credentials.NewTLS(&tls.Config{Certificates: []tls.Certificate{serverCert}})))
	defer cleanup()

	connOpts, err := ConnectionOptions(false, caFile, "", "")
	if err != nil {
		t.Fatalf("ConnectionOptions() unexpected error: %v", err)
	}
	opts := append(connOpts,
		option.WithEndpoint("localhost:443"),
		option.WithGRPCDialOption(grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
			return lis.Dial()
		})),
	)
	ts := NewTokenSource(context.Background(), "user", []byte("pass"), opts)

	_, err = ts.Token()
	if err == nil || !strings.Contains(err.Error(), "server does not support OPAQUE authentication") {
		t.Fatalf("ts.Token() err = %v, want unsupported-protocol error", err)
	}
}

// startMockOpaqueServer starts a TLS-enabled mock LoginService that performs a
// real OPAQUE handshake for username/password and returns finalToken in the
// final LoginResponse.
func startMockOpaqueServer(t *testing.T, username string, password []byte, finalToken *AccessToken) ([]option.ClientOption, *atomic.Int32, func()) {
	t.Helper()

	// Pre-derive server & client user registration data for OPAQUE.
	serverSeed := []byte("server-seed")
	serverPublicKey, serverPrivateKey, err := deriveKeyPair(serverSeed, []byte(diffieHellmanKeyInfo))
	if err != nil {
		t.Fatalf("deriveKeyPair failed: %v", err)
	}

	oprfSeed := []byte("oprf-seed-32-bytes-long-1234567")
	argon2Params := &HashParameters_Argon2IdParameters{
		IterationCount: 1,
		MemoryUsage:    8,
		Parallelism:    1,
		HashSize:       32,
	}
	oprfSeedKey, err := expand(oprfSeed, []byte(username+"OprfKey"), 32)
	if err != nil {
		t.Fatalf("expand failed: %v", err)
	}
	_, oprfKey, err := deriveKeyPair(oprfSeedKey, []byte("OPAQUE-DeriveKeyPair"))
	if err != nil {
		t.Fatalf("deriveKeyPair failed: %v", err)
	}
	oprf, err := evaluate(t, password, oprfKey)
	if err != nil {
		t.Fatalf("evaluate failed: %v", err)
	}
	stretchedOprf, err := stretch(oprf, argon2Params)
	if err != nil {
		t.Fatalf("stretch failed: %v", err)
	}
	randomizedPassword, err := extract(slices.Concat(oprf, stretchedOprf))
	if err != nil {
		t.Fatalf("extract failed: %v", err)
	}

	// Client registration store.
	envelopeNonce, err := nonce()
	if err != nil {
		t.Fatalf("nonce failed: %v", err)
	}
	maskingKey, err := expand(randomizedPassword, []byte(maskingKeyInfo), sha256.Size)
	if err != nil {
		t.Fatalf("expand failed: %v", err)
	}
	authKey, err := expand(randomizedPassword, slices.Concat(envelopeNonce, []byte(authKeyInfo)), sha256.Size)
	if err != nil {
		t.Fatalf("expand failed: %v", err)
	}
	seed, err := expand(randomizedPassword, slices.Concat(envelopeNonce, []byte(privateKeyInfo)), sha256.Size)
	if err != nil {
		t.Fatalf("expand failed: %v", err)
	}
	clientPublicKey, _, err := deriveKeyPair(seed, []byte(diffieHellmanKeyInfo))
	if err != nil {
		t.Fatalf("deriveKeyPair failed: %v", err)
	}
	authTag := mac(authKey, slices.Concat(envelopeNonce, serverPublicKey, []byte(username)))

	var streamCount atomic.Int32

	caFile, serverCert := generateServerCert(t)
	lis, cleanup := startMockServer(t, func(stream grpc.ServerStream) error {
		streamCount.Add(1)
		// 1. Recv Handshake
		req1 := &LoginRequest{}
		if err := stream.RecvMsg(req1); err != nil {
			return err
		}
		resp1 := &LoginResponse{
			Response: &LoginResponse_HandshakeResponse{
				HandshakeResponse: &PasswordAuthenticationHandshakeResponse{
					PasswordAuthenticationProtocol: PasswordAuthenticationProtocol_PASSWORD_AUTHENTICATION_PROTOCOL_OPAQUE,
					HashParameters: &HashParameters{
						Parameters: &HashParameters_Argon2IdParameters_{
							Argon2IdParameters: argon2Params,
						},
					},
				},
			},
		}
		if err := stream.SendMsg(resp1); err != nil {
			return err
		}

		// 2. Recv InitialRequest
		req2 := &LoginRequest{}
		if err := stream.RecvMsg(req2); err != nil {
			return err
		}
		initReq := req2.GetOpaqueRequest().GetInitialRequest()

		// Server OPAQUE response generation
		evaluatedElement, err := blindEvaluateServer(username, initReq.BlindedMessage, oprfSeed)
		if err != nil {
			return err
		}
		serverNonce, err := nonce()
		if err != nil {
			return err
		}
		maskingNonce, err := nonce()
		if err != nil {
			return err
		}
		serverPublicKeyshare, serverPrivateKeyshare, err := deriveKeyPair(serverNonce, []byte(diffieHellmanKeyInfo))
		if err != nil {
			return err
		}

		clearTextEnvelope := slices.Concat(serverPublicKey, envelopeNonce, authTag)
		credentialResponsePad, err := expand(maskingKey, slices.Concat(maskingNonce, []byte("CredentialResponsePad")), len(clearTextEnvelope))
		if err != nil {
			return err
		}
		maskedResponse, err := xorBytes(clearTextEnvelope, credentialResponsePad)
		if err != nil {
			return err
		}

		dh1, err := diffieHellman(serverPrivateKeyshare, initReq.ClientPublicKeyshare)
		if err != nil {
			return err
		}
		dh2, err := diffieHellman(serverPrivateKey, initReq.ClientPublicKeyshare)
		if err != nil {
			return err
		}
		dh3, err := diffieHellman(serverPrivateKeyshare, clientPublicKey)
		if err != nil {
			return err
		}
		inputKeyMaterial := slices.Concat(dh1, dh2, dh3)

		preamble := slices.Concat([]byte("OPAQUEv1-"), []byte(username), initReq.ClientNonce, initReq.ClientPublicKeyshare, serverPublicKey, evaluatedElement, serverNonce, serverPublicKeyshare)
		km2, _, _, err := deriveSharedKeys(inputKeyMaterial, preamble)
		if err != nil {
			return err
		}
		hashedPreamble := sha256Hash(preamble)
		serverMac := mac(km2, hashedPreamble[:])

		resp2 := &LoginResponse{
			Response: &LoginResponse_OpaqueResponse{
				OpaqueResponse: &OpaqueLoginResponse{
					Response: &OpaqueLoginResponse_InitialResponse{
						InitialResponse: &InitialOpaqueLoginResponse{
							EvaluatedMessage:     evaluatedElement,
							MaskingNonce:         maskingNonce,
							MaskedResponse:       maskedResponse,
							ServerNonce:          serverNonce,
							ServerMac:            serverMac,
							ServerPublicKeyshare: serverPublicKeyshare,
						},
					},
				},
			},
		}
		if err := stream.SendMsg(resp2); err != nil {
			return err
		}

		// 3. Recv FinalRequest
		req3 := &LoginRequest{}
		if err := stream.RecvMsg(req3); err != nil {
			return err
		}

		resp3 := &LoginResponse{
			AccessToken: finalToken,
		}
		return stream.SendMsg(resp3)
	}, grpc.Creds(credentials.NewTLS(&tls.Config{Certificates: []tls.Certificate{serverCert}})))

	connOpts, err := ConnectionOptions(false, caFile, "", "")
	if err != nil {
		cleanup()
		t.Fatalf("ConnectionOptions() unexpected error: %v", err)
	}
	opts := append(connOpts,
		option.WithEndpoint("localhost:443"),
		option.WithGRPCDialOption(grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
			return lis.Dial()
		})),
	)
	return opts, &streamCount, cleanup
}

func TestTokenSource_NoAccessTokenInFinalResponse(t *testing.T) {
	t.Parallel()

	username := "admin"
	password := []byte("password")

	opts, _, cleanup := startMockOpaqueServer(t, username, password, nil)
	defer cleanup()

	ts := NewTokenSource(context.Background(), username, password, opts)

	_, err := ts.Token()
	if err == nil || !strings.Contains(err.Error(), "no access token in final response") {
		t.Fatalf("ts.Token() err = %v, want missing-access-token error", err)
	}
}

func TestTokenSource_SuccessAndCaching(t *testing.T) {
	username := "admin"
	password := []byte("admin1234")

	opts, streamCount, cleanup := startMockOpaqueServer(t, username, password, &AccessToken{
		Signature:      []byte("mock-signature"),
		ExpirationTime: timestamppb.New(time.Now().Add(1 * time.Hour)),
	})
	defer cleanup()

	ts := NewTokenSource(context.Background(), username, password, opts)

	token1, err := ts.Token()
	if err != nil {
		t.Fatalf("ts.Token() failed: %v", err)
	}
	if token1 == nil || token1.AccessToken == "" {
		t.Fatalf("expected valid token, got nil/empty")
	}
	if got := streamCount.Load(); got != 1 {
		t.Errorf("expected 1 stream creation, got %d", got)
	}

	// Second call should return cached token
	token2, err := ts.Token()
	if err != nil {
		t.Fatalf("ts.Token() second call failed: %v", err)
	}
	if token2.AccessToken != token1.AccessToken {
		t.Errorf("expected cached token %s, got %s", token1.AccessToken, token2.AccessToken)
	}
	if got := streamCount.Load(); got != 1 {
		t.Errorf("expected streamCount to remain 1 due to token caching, got %d", got)
	}
}

func blindEvaluateServer(username string, pubKey, oprfSeed []byte) ([]byte, error) {
	seed, err := expand(oprfSeed, []byte(username+"OprfKey"), 32)
	if err != nil {
		return nil, fmt.Errorf("expand() failed: %v", err)
	}
	_, oprfKey, err := deriveKeyPair(seed, []byte("OPAQUE-DeriveKeyPair"))
	if err != nil {
		return nil, fmt.Errorf("deriveKeyPair() failed: %v", err)
	}
	curve := elliptic.P256()
	x, y := elliptic.UnmarshalCompressed(curve, pubKey)
	if x == nil {
		return nil, fmt.Errorf("UnmarshalCompressed() failed")
	}
	sx, sy := curve.ScalarMult(x, y, oprfKey)
	if sx == nil {
		return nil, fmt.Errorf("ScalarMult() failed")
	}
	return elliptic.MarshalCompressed(curve, sx, sy), nil
}

type stubCommonAuthInfo struct {
	credentials.CommonAuthInfo
}

func (stubCommonAuthInfo) AuthType() string { return "stub-common" }

type stubBareAuthInfo struct{}

func (stubBareAuthInfo) AuthType() string { return "stub-bare" }

type stubTransportCreds struct {
	authInfo credentials.AuthInfo
}

func (s stubTransportCreds) ClientHandshake(_ context.Context, _ string, conn net.Conn) (net.Conn, credentials.AuthInfo, error) {
	return conn, s.authInfo, nil
}

func (s stubTransportCreds) ServerHandshake(conn net.Conn) (net.Conn, credentials.AuthInfo, error) {
	return conn, s.authInfo, nil
}

func (s stubTransportCreds) Info() credentials.ProtocolInfo {
	return credentials.ProtocolInfo{SecurityProtocol: "custom"}
}

func (s stubTransportCreds) Clone() credentials.TransportCredentials { return s }

func (s stubTransportCreds) OverrideServerName(string) error { return nil }

func TestTokenSource_RejectsInsecureTransport(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		extraOpts []option.ClientOption
	}{
		{
			name: "legacy auth path",
		},
		{
			name:      "new auth library path",
			extraOpts: []option.ClientOption{internaloption.EnableNewAuthLibrary()},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var handlerCalled atomic.Bool
			lis, cleanup := startMockServer(t, func(stream grpc.ServerStream) error {
				handlerCalled.Store(true)
				return nil
			})
			defer cleanup()

			opts := []option.ClientOption{
				option.WithEndpoint("passthrough:///bufnet"),
				option.WithGRPCDialOption(grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
					return lis.Dial()
				})),
				option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())),
			}
			opts = append(opts, tt.extraOpts...)

			ts := NewTokenSource(t.Context(), "admin", []byte("secret"), opts)
			_, err := ts.Token()
			if err == nil {
				t.Fatal("ts.Token() expected error for insecure transport, got nil")
			}
			if !strings.Contains(err.Error(), "failed to dial spanner omni") ||
				!strings.Contains(err.Error(), "transport level security") {
				t.Fatalf("ts.Token() error mismatch:\n Want: dial-time transport-security rejection\n  Got: %v", err)
			}
			if w, g := false, handlerCalled.Load(); w != g {
				t.Fatalf("login handler invoked mismatch:\n Want: %v\n  Got: %v", w, g)
			}
		})
	}
}

func TestTokenSource_RejectsInsufficientSecurityLevel(t *testing.T) {
	t.Parallel()

	secCases := []struct {
		name  string
		creds credentials.TransportCredentials
	}{
		{
			name:  "insecure pre-dialed connection",
			creds: insecure.NewCredentials(),
		},
		{
			name:  "NoSecurity",
			creds: stubTransportCreds{authInfo: stubCommonAuthInfo{CommonAuthInfo: credentials.CommonAuthInfo{SecurityLevel: credentials.NoSecurity}}},
		},
		{
			name:  "IntegrityOnly",
			creds: stubTransportCreds{authInfo: stubCommonAuthInfo{CommonAuthInfo: credentials.CommonAuthInfo{SecurityLevel: credentials.IntegrityOnly}}},
		},
		{
			name:  "InvalidSecurityLevel",
			creds: stubTransportCreds{authInfo: stubCommonAuthInfo{CommonAuthInfo: credentials.CommonAuthInfo{SecurityLevel: credentials.InvalidSecurityLevel}}},
		},
		{
			name:  "nil AuthInfo",
			creds: stubTransportCreds{authInfo: nil},
		},
		{
			name:  "AuthInfo without CommonAuthInfo",
			creds: stubTransportCreds{authInfo: stubBareAuthInfo{}},
		},
	}

	type testCase struct {
		name      string
		creds     credentials.TransportCredentials
		optFunc   func(*grpc.ClientConn) option.ClientOption
		extraOpts []option.ClientOption
	}
	var tests []testCase
	for _, sc := range secCases {
		tests = append(tests,
			testCase{
				name:    sc.name,
				creds:   sc.creds,
				optFunc: option.WithGRPCConn,
			},
			testCase{
				name:      sc.name + " (new auth)",
				creds:     sc.creds,
				optFunc:   option.WithGRPCConn,
				extraOpts: []option.ClientOption{internaloption.EnableNewAuthLibrary()},
			},
		)
	}
	tests = append(tests,
		testCase{
			name:  "insecure WithConnPool",
			creds: insecure.NewCredentials(),
			optFunc: func(conn *grpc.ClientConn) option.ClientOption {
				return gtransport.WithConnPool(singleConnPool{ClientConn: conn})
			},
		},
		testCase{
			name:  "insecure WithConnPool (new auth)",
			creds: insecure.NewCredentials(),
			optFunc: func(conn *grpc.ClientConn) option.ClientOption {
				return gtransport.WithConnPool(singleConnPool{ClientConn: conn})
			},
			extraOpts: []option.ClientOption{internaloption.EnableNewAuthLibrary()},
		},
		testCase{
			name:  "insecure WithConnPool nil Conn",
			creds: insecure.NewCredentials(),
			optFunc: func(conn *grpc.ClientConn) option.ClientOption {
				return gtransport.WithConnPool(nilConnPool{ClientConn: conn})
			},
		},
		testCase{
			name:  "insecure WithConnPool nil Conn (new auth)",
			creds: insecure.NewCredentials(),
			optFunc: func(conn *grpc.ClientConn) option.ClientOption {
				return gtransport.WithConnPool(nilConnPool{ClientConn: conn})
			},
			extraOpts: []option.ClientOption{internaloption.EnableNewAuthLibrary()},
		},
	)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var handlerCalled atomic.Bool
			lis, cleanup := startMockServer(t, func(stream grpc.ServerStream) error {
				handlerCalled.Store(true)
				return nil
			})
			defer cleanup()

			conn, err := grpc.NewClient(
				"passthrough:///bufnet",
				grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
					return lis.Dial()
				}),
				grpc.WithTransportCredentials(tt.creds),
			)
			if err != nil {
				t.Fatalf("grpc.NewClient() unexpected error: %v", err)
			}
			defer conn.Close()

			opts := append([]option.ClientOption{tt.optFunc(conn)}, tt.extraOpts...)
			ts := NewTokenSource(t.Context(), "admin", []byte("secret"), opts)
			_, err = ts.Token()
			if err == nil {
				t.Fatalf("ts.Token() expected error for %s, got nil", tt.name)
			}
			if w, g := codes.Unauthenticated, status.Code(errors.Unwrap(err)); w != g {
				t.Errorf("ts.Token() status code mismatch (err: %v):\n Want: %v\n  Got: %v", err, w, g)
			}
			if w, g := false, handlerCalled.Load(); w != g {
				t.Fatalf("login handler invoked mismatch for %s:\n Want: %v\n  Got: %v", tt.name, w, g)
			}
		})
	}
}

type singleConnPool struct {
	*grpc.ClientConn
}

func (p singleConnPool) Conn() *grpc.ClientConn { return p.ClientConn }
func (p singleConnPool) Num() int               { return 1 }

// nilConnPool implements gtransport.ConnPool with Conn() returning nil while
// delegating ClientConnInterface RPCs to the embedded ClientConn.
type nilConnPool struct {
	*grpc.ClientConn
}

func (p nilConnPool) Conn() *grpc.ClientConn { return nil }
func (p nilConnPool) Num() int               { return 1 }

func TestTokenSource_PreservesPreDialedTLSConn(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		optFunc   func(*grpc.ClientConn) option.ClientOption
		extraOpts []option.ClientOption
	}{
		{
			name: "WithGRPCConn",
			optFunc: func(conn *grpc.ClientConn) option.ClientOption {
				return option.WithGRPCConn(conn)
			},
		},
		{
			name: "WithGRPCConn (new auth)",
			optFunc: func(conn *grpc.ClientConn) option.ClientOption {
				return option.WithGRPCConn(conn)
			},
			extraOpts: []option.ClientOption{internaloption.EnableNewAuthLibrary()},
		},
		{
			name: "WithConnPool",
			optFunc: func(conn *grpc.ClientConn) option.ClientOption {
				return gtransport.WithConnPool(singleConnPool{ClientConn: conn})
			},
		},
		{
			name: "WithConnPool (new auth)",
			optFunc: func(conn *grpc.ClientConn) option.ClientOption {
				return gtransport.WithConnPool(singleConnPool{ClientConn: conn})
			},
			extraOpts: []option.ClientOption{internaloption.EnableNewAuthLibrary()},
		},
		{
			name: "WithConnPool nil Conn",
			optFunc: func(conn *grpc.ClientConn) option.ClientOption {
				return gtransport.WithConnPool(nilConnPool{ClientConn: conn})
			},
		},
		{
			name: "WithConnPool nil Conn (new auth)",
			optFunc: func(conn *grpc.ClientConn) option.ClientOption {
				return gtransport.WithConnPool(nilConnPool{ClientConn: conn})
			},
			extraOpts: []option.ClientOption{internaloption.EnableNewAuthLibrary()},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			username := "admin"
			password := []byte("admin1234")

			opts, streamCount, cleanup := startMockOpaqueServer(t, username, password, &AccessToken{
				Signature:      []byte("mock-signature"),
				ExpirationTime: timestamppb.New(time.Now().Add(-1 * time.Minute)),
			})
			defer cleanup()

			ctx := t.Context()

			conn, err := gtransport.Dial(ctx, append([]option.ClientOption{option.WithoutAuthentication()}, opts...)...)
			if err != nil {
				t.Fatalf("gtransport.Dial() unexpected error: %v", err)
			}
			defer conn.Close()

			tsOpts := append([]option.ClientOption{tt.optFunc(conn)}, tt.extraOpts...)
			ts := NewTokenSource(ctx, username, password, tsOpts)

			if _, err := ts.Token(); err != nil {
				t.Fatalf("first ts.Token() failed: %v", err)
			}
			if g := conn.GetState(); g == connectivity.Shutdown {
				t.Fatalf("pre-dialed conn state after ts.Token():\n Want: not %v\n  Got: %v", connectivity.Shutdown, g)
			}

			if _, err := ts.Token(); err != nil {
				t.Fatalf("second ts.Token() after expiry failed: %v", err)
			}
			if g := conn.GetState(); g == connectivity.Shutdown {
				t.Fatalf("pre-dialed conn state after refresh ts.Token():\n Want: not %v\n  Got: %v", connectivity.Shutdown, g)
			}
			if w, g := int32(2), streamCount.Load(); w != g {
				t.Fatalf("login stream count mismatch:\n Want: %v\n  Got: %v", w, g)
			}
		})
	}
}

type countingResolverBuilder struct {
	scheme string
	builds *atomic.Int32
	closes *atomic.Int32
}

func (b *countingResolverBuilder) Build(target resolver.Target, cc resolver.ClientConn, _ resolver.BuildOptions) (resolver.Resolver, error) {
	b.builds.Add(1)
	if err := cc.UpdateState(resolver.State{
		Addresses: []resolver.Address{{Addr: target.Endpoint()}},
	}); err != nil {
		return nil, err
	}
	return countingResolver{closes: b.closes}, nil
}

func (b *countingResolverBuilder) Scheme() string { return b.scheme }

type countingResolver struct {
	closes *atomic.Int32
}

func (countingResolver) ResolveNow(resolver.ResolveNowOptions) {}
func (r countingResolver) Close()                              { r.closes.Add(1) }

func TestTokenSource_UsesSingleConnectionDespitePoolSizeOption(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		extraOpts []option.ClientOption
	}{
		{
			name: "default_auth",
		},
		{
			name:      "new_auth",
			extraOpts: []option.ClientOption{internaloption.EnableNewAuthLibrary()},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			username := "admin"
			password := []byte("admin1234")

			baseOpts, _, cleanup := startMockOpaqueServer(t, username, password, &AccessToken{
				Signature:      []byte("mock-signature"),
				ExpirationTime: timestamppb.New(time.Now().Add(1 * time.Hour)),
			})
			defer cleanup()

			var resolverBuilds, resolverCloses atomic.Int32
			rb := &countingResolverBuilder{
				scheme: "counting",
				builds: &resolverBuilds,
				closes: &resolverCloses,
			}

			tsOpts := append(append([]option.ClientOption(nil), baseOpts...),
				option.WithEndpoint("counting:///localhost:443"),
				option.WithGRPCDialOption(grpc.WithResolvers(rb)),
				option.WithGRPCConnectionPool(4),
			)
			tsOpts = append(tsOpts, tt.extraOpts...)

			ts := NewTokenSource(t.Context(), username, password, tsOpts)
			tok, err := ts.Token()
			if err != nil {
				t.Fatalf("ts.Token() failed: %v", err)
			}
			if tok == nil || tok.AccessToken == "" {
				t.Fatalf("ts.Token() returned empty token: %v", tok)
			}
			if w, g := int32(1), resolverBuilds.Load(); w != g {
				t.Errorf("resolver build count mismatch:\n Want: %v\n  Got: %v", w, g)
			}
			if w, g := int32(1), resolverCloses.Load(); w != g {
				t.Errorf("resolver close count after ts.Token() mismatch:\n Want: %v\n  Got: %v", w, g)
			}
		})
	}
}

func TestTokenSource_PreDialedConnTakesPrecedenceOverEndpoint(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		extraOpts []option.ClientOption
	}{
		{
			name: "default_auth",
		},
		{
			name:      "new_auth",
			extraOpts: []option.ClientOption{internaloption.EnableNewAuthLibrary()},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			username := "admin"
			password := []byte("admin1234")

			opts, streamCount, cleanup := startMockOpaqueServer(t, username, password, &AccessToken{
				Signature:      []byte("mock-signature"),
				ExpirationTime: timestamppb.New(time.Now().Add(1 * time.Hour)),
			})
			defer cleanup()

			ctx := t.Context()

			conn, err := gtransport.Dial(ctx, append([]option.ClientOption{option.WithoutAuthentication()}, opts...)...)
			if err != nil {
				t.Fatalf("gtransport.Dial() unexpected error: %v", err)
			}
			defer conn.Close()

			var dialerTrapCalls atomic.Int32
			tsOpts := []option.ClientOption{
				option.WithGRPCConn(conn),
				option.WithEndpoint("localhost:443"),
				option.WithGRPCDialOption(grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
					dialerTrapCalls.Add(1)
					return nil, errors.New("unexpected dial when WithGRPCConn is provided")
				})),
			}
			tsOpts = append(tsOpts, tt.extraOpts...)

			ts := NewTokenSource(ctx, username, password, tsOpts)
			tok, err := ts.Token()
			if err != nil {
				t.Fatalf("ts.Token() failed: %v", err)
			}
			if tok == nil || tok.AccessToken == "" {
				t.Fatalf("ts.Token() returned empty token: %v", tok)
			}
			if w, g := int32(0), dialerTrapCalls.Load(); w != g {
				t.Errorf("dialer trap invocation count mismatch:\n Want: %v\n  Got: %v", w, g)
			}
			if w, g := int32(1), streamCount.Load(); w != g {
				t.Errorf("login stream count mismatch:\n Want: %v\n  Got: %v", w, g)
			}
			if g := conn.GetState(); g == connectivity.Shutdown {
				t.Fatalf("pre-dialed conn state after ts.Token():\n Want: not %v\n  Got: %v", connectivity.Shutdown, g)
			}
		})
	}
}

func TestRequireTransportSecurity_GetRequestMetadata(t *testing.T) {
	t.Parallel()

	guard := requireTransportSecurity{}
	if w, g := true, guard.RequireTransportSecurity(); w != g {
		t.Fatalf("RequireTransportSecurity() mismatch:\n Want: %v\n  Got: %v", w, g)
	}

	tests := []struct {
		name     string
		ctx      context.Context
		wantCode codes.Code
	}{
		{
			name:     "missing RequestInfo",
			ctx:      context.Background(),
			wantCode: codes.Unauthenticated,
		},
		{
			name:     "nil AuthInfo",
			ctx:      credentials.NewContextWithRequestInfo(context.Background(), credentials.RequestInfo{AuthInfo: nil}),
			wantCode: codes.Unauthenticated,
		},
		{
			name:     "AuthInfo without CommonAuthInfo",
			ctx:      credentials.NewContextWithRequestInfo(context.Background(), credentials.RequestInfo{AuthInfo: stubBareAuthInfo{}}),
			wantCode: codes.Unauthenticated,
		},
		{
			name: "InvalidSecurityLevel",
			ctx: credentials.NewContextWithRequestInfo(context.Background(), credentials.RequestInfo{
				AuthInfo: stubCommonAuthInfo{CommonAuthInfo: credentials.CommonAuthInfo{SecurityLevel: credentials.InvalidSecurityLevel}},
			}),
			wantCode: codes.Unauthenticated,
		},
		{
			name: "NoSecurity",
			ctx: credentials.NewContextWithRequestInfo(context.Background(), credentials.RequestInfo{
				AuthInfo: stubCommonAuthInfo{CommonAuthInfo: credentials.CommonAuthInfo{SecurityLevel: credentials.NoSecurity}},
			}),
			wantCode: codes.Unauthenticated,
		},
		{
			name: "IntegrityOnly",
			ctx: credentials.NewContextWithRequestInfo(context.Background(), credentials.RequestInfo{
				AuthInfo: stubCommonAuthInfo{CommonAuthInfo: credentials.CommonAuthInfo{SecurityLevel: credentials.IntegrityOnly}},
			}),
			wantCode: codes.Unauthenticated,
		},
		{
			name: "PrivacyAndIntegrity",
			ctx: credentials.NewContextWithRequestInfo(context.Background(), credentials.RequestInfo{
				AuthInfo: credentials.TLSInfo{
					CommonAuthInfo: credentials.CommonAuthInfo{SecurityLevel: credentials.PrivacyAndIntegrity},
				},
			}),
			wantCode: codes.OK,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			md, err := guard.GetRequestMetadata(tt.ctx)
			if w, g := tt.wantCode, status.Code(err); w != g {
				t.Errorf("GetRequestMetadata() status code mismatch (err: %v):\n Want: %v\n  Got: %v", err, w, g)
			}
			if md != nil {
				t.Errorf("GetRequestMetadata() metadata mismatch:\n Want: <nil>\n  Got: %v", md)
			}
		})
	}
}
