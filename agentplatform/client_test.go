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

package agentplatform

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"cloud.google.com/go/agentplatform/types"
	"google.golang.org/genai"
)

func TestNewClient(t *testing.T) {
	ctx := context.Background()
	projectKey := "GOOGLE_CLOUD_PROJECT"
	locationKey := "GOOGLE_CLOUD_LOCATION"
	originalProjectValue, _ := os.LookupEnv(projectKey)
	originalLocationValue, _ := os.LookupEnv(locationKey)
	os.Setenv(projectKey, "test-gcp-project")
	os.Setenv(locationKey, "us-central1")

	t.Cleanup(func() {
		os.Setenv(locationKey, originalLocationValue)
		os.Setenv(projectKey, originalProjectValue)
	})

	for _, test := range []struct {
		name string
		cc   *genai.ClientConfig
	}{
		{name: "nil config", cc: nil},
		{name: "empty config", cc: &genai.ClientConfig{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			client, err := NewClient(ctx, test.cc)
			if err != nil {
				t.Fatalf("NewClient() failed unexpectedly, err: %v", err)
			}
			if client == nil {
				t.Error("client must not be nil")
			}
		})
	}
}

func TestNewClientErrors(t *testing.T) {
	ctx := context.Background()
	for _, test := range []struct {
		name string
		cc   *genai.ClientConfig
	}{
		{name: "gemini backend", cc: &genai.ClientConfig{Backend: genai.BackendGeminiAPI}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := NewClient(ctx, test.cc); err == nil {
				t.Error("wants error, but got nil")
			}
		})
	}
}

func TestNewClientUniverseDomain(t *testing.T) {
	ctx := context.Background()

	for _, tc := range []struct {
		name             string
		envUniverse      string
		envVertexURL     string
		defaultVertexURL string
		cc               genai.ClientConfig
		wantBaseURL      string
	}{
		{
			name:        "regional endpoint",
			envUniverse: "example.com",
			cc:          genai.ClientConfig{Project: "test-project", Location: "us-central1", HTTPClient: &http.Client{}},
			wantBaseURL: "https://us-central1-aiplatform.example.com/",
		},
		{
			name:        "global endpoint",
			envUniverse: "example.com",
			cc:          genai.ClientConfig{Project: "test-project", Location: "global", HTTPClient: &http.Client{}},
			wantBaseURL: "https://aiplatform.example.com/",
		},
		{
			name:        "implicit global location",
			envUniverse: "example.com",
			cc:          genai.ClientConfig{Project: "test-project", HTTPClient: &http.Client{}},
			wantBaseURL: "https://aiplatform.example.com/",
		},
		{
			name:        "multi-regional us endpoint",
			envUniverse: "example.com",
			cc:          genai.ClientConfig{Project: "test-project", Location: "us", HTTPClient: &http.Client{}},
			wantBaseURL: "https://aiplatform.us.rep.example.com/",
		},
		{
			name:        "multi-regional eu endpoint",
			envUniverse: "example.com",
			cc:          genai.ClientConfig{Project: "test-project", Location: "eu", HTTPClient: &http.Client{}},
			wantBaseURL: "https://aiplatform.eu.rep.example.com/",
		},
		{
			name:        "api key endpoint",
			envUniverse: "example.com",
			cc:          genai.ClientConfig{APIKey: "test-api-key", HTTPClient: &http.Client{}},
			wantBaseURL: "https://aiplatform.example.com/",
		},
		{
			name:        "empty universe defaults to googleapis.com",
			envUniverse: "",
			cc:          genai.ClientConfig{Project: "test-project", Location: "us-central1", HTTPClient: &http.Client{}},
			wantBaseURL: "https://us-central1-aiplatform.googleapis.com/",
		},
		{
			name:        "HTTPOptions.BaseURL overrides universe domain",
			envUniverse: "example.com",
			cc: genai.ClientConfig{
				Project:     "test-project",
				Location:    "us-central1",
				HTTPClient:  &http.Client{},
				HTTPOptions: genai.HTTPOptions{BaseURL: "https://custom.example.net/"},
			},
			wantBaseURL: "https://custom.example.net/",
		},
		{
			name:         "GOOGLE_VERTEX_BASE_URL overrides universe domain",
			envUniverse:  "example.com",
			envVertexURL: "https://env.example.net/",
			cc:           genai.ClientConfig{Project: "test-project", Location: "us-central1", HTTPClient: &http.Client{}},
			wantBaseURL:  "https://env.example.net/",
		},
		{
			name:             "SetDefaultBaseURLs overrides universe domain",
			envUniverse:      "example.com",
			defaultVertexURL: "https://default.example.net/",
			cc:               genai.ClientConfig{Project: "test-project", Location: "us-central1", HTTPClient: &http.Client{}},
			wantBaseURL:      "https://default.example.net/",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GOOGLE_CLOUD_UNIVERSE_DOMAIN", tc.envUniverse)
			t.Setenv("GOOGLE_VERTEX_BASE_URL", tc.envVertexURL)
			t.Setenv("GOOGLE_CLOUD_PROJECT", "")
			t.Setenv("GOOGLE_CLOUD_LOCATION", "")
			t.Setenv("GOOGLE_CLOUD_REGION", "")
			t.Setenv("GOOGLE_API_KEY", "")
			t.Setenv("GEMINI_API_KEY", "")

			if tc.defaultVertexURL != "" {
				genai.SetDefaultBaseURLs(genai.BaseURLParameters{VertexURL: tc.defaultVertexURL})
				t.Cleanup(func() { genai.SetDefaultBaseURLs(genai.BaseURLParameters{}) })
			}

			cfg := tc.cc
			client, err := NewClient(ctx, &cfg)
			if err != nil {
				t.Fatalf("NewClient() unexpected error: %v", err)
			}
			if got := client.AgentEngines.apiClient.ClientConfig().HTTPOptions.BaseURL; got != tc.wantBaseURL {
				t.Errorf("BaseURL = %q, want %q", got, tc.wantBaseURL)
			}
		})
	}
}

type capturedEndpointCall struct {
	dialedTarget string
	method       string
	schemeHost   string
	path         string
	authHeader   string
	apiKeyHeader string
	quotaProject string
	body         string
}

func generateTestServiceAccountFile(t *testing.T, universeDomain string) string {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	pkcs8DER, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatalf("x509.MarshalPKCS8PrivateKey: %v", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{
		Type:  "PRIVATE KEY",
		Bytes: pkcs8DER,
	})
	credJSON, err := json.Marshal(map[string]string{
		"type":             "service_account",
		"project_id":       "test-project",
		"private_key_id":   "test-key-1",
		"private_key":      string(pemBytes),
		"client_email":     "test-sa@test-project.iam." + universeDomain,
		"client_id":        "100000000000000000001",
		"universe_domain":  universeDomain,
		"quota_project_id": "test-quota-project",
	})
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	path := filepath.Join(t.TempDir(), "test_sa.json")
	if err := os.WriteFile(path, credJSON, 0600); err != nil {
		t.Fatalf("os.WriteFile: %v", err)
	}
	return path
}

func decodeJWTClaims(t *testing.T, bearerHeader string) string {
	t.Helper()
	tok := strings.TrimPrefix(bearerHeader, "Bearer ")
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		t.Fatalf("expected 3-part JWT in Authorization header, got %q", bearerHeader)
	}
	claimsJSON, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatalf("DecodeString JWT claims: %v", err)
	}
	return string(claimsJSON)
}

func TestNewClientUniverseDomainRequests(t *testing.T) {
	var (
		mu         sync.Mutex
		lastDialed string
		calls      []capturedEndpointCall
	)

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		_ = r.Body.Close()

		mu.Lock()
		calls = append(calls, capturedEndpointCall{
			dialedTarget: lastDialed,
			method:       r.Method,
			schemeHost:   "https://" + r.Host,
			path:         r.URL.RequestURI(),
			authHeader:   r.Header.Get("Authorization"),
			apiKeyHeader: r.Header.Get("x-goog-api-key"),
			quotaProject: r.Header.Get("X-Goog-User-Project"),
			body:         string(bodyBytes),
		})
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"name":"projects/test-project/locations/us-central1/operations/op-1","done":true}`))
	}))
	t.Cleanup(server.Close)

	loopbackAddr := server.Listener.Addr().String()
	origTransport := http.DefaultTransport
	http.DefaultTransport = &http.Transport{
		DialTLSContext: func(ctx context.Context, _ string, addr string) (net.Conn, error) {
			mu.Lock()
			lastDialed = addr
			mu.Unlock()
			tlsDialer := &tls.Dialer{
				Config: &tls.Config{InsecureSkipVerify: true},
			}
			return tlsDialer.DialContext(ctx, "tcp", loopbackAddr)
		},
	}
	t.Cleanup(func() { http.DefaultTransport = origTransport })

	t.Setenv("GOOGLE_CLOUD_UNIVERSE_DOMAIN", "example.com")
	t.Setenv("GOOGLE_VERTEX_BASE_URL", "")
	t.Setenv("GOOGLE_CLOUD_PROJECT", "")
	t.Setenv("GOOGLE_CLOUD_LOCATION", "")
	t.Setenv("GOOGLE_CLOUD_REGION", "")
	t.Setenv("GOOGLE_API_KEY", "")
	t.Setenv("GEMINI_API_KEY", "")

	t.Run("ServiceAccountADC_AgentEngineAndMemoryBankRouteToUniverseDomain", func(t *testing.T) {
		saPath := generateTestServiceAccountFile(t, "example.com")
		t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", saPath)

		mu.Lock()
		calls = nil
		mu.Unlock()

		ctx := context.Background()
		client, err := NewClient(ctx, &genai.ClientConfig{
			Project:  "test-project",
			Location: "us-central1",
		})
		if err != nil {
			t.Fatalf("NewClient failed: %v", err)
		}

		_, err = client.AgentEngines.Create(ctx, &types.CreateAgentEngineConfig{
			DisplayName: "sample-agent-engine",
			Description: "sample-agent-engine-description",
		})
		if err != nil {
			t.Fatalf("AgentEngines.Create failed: %v", err)
		}

		_, err = client.MemoryBanks.Memories.Create(
			ctx,
			"projects/test-project/locations/us-central1/reasoningEngines/123",
			"sample-memory-fact",
			map[string]string{"user_id": "user-1"},
			nil,
		)
		if err != nil {
			t.Fatalf("MemoryBanks.Memories.Create failed: %v", err)
		}

		mu.Lock()
		gotCalls := append([]capturedEndpointCall(nil), calls...)
		mu.Unlock()

		if len(gotCalls) != 2 {
			t.Fatalf("expected 2 outbound calls, got %d", len(gotCalls))
		}

		aeCall := gotCalls[0]
		jwtClaims := decodeJWTClaims(t, aeCall.authHeader)
		if aeCall.dialedTarget != "us-central1-aiplatform.example.com:443" || aeCall.schemeHost != "https://us-central1-aiplatform.example.com" {
			t.Fatalf("expected regional endpoint us-central1-aiplatform.example.com, got dial=%s host=%s", aeCall.dialedTarget, aeCall.schemeHost)
		}
		if aeCall.path != "/v1beta1/projects/test-project/locations/us-central1/reasoningEngines" {
			t.Fatalf("unexpected AgentEngines.Create path: %s", aeCall.path)
		}
		if !strings.Contains(jwtClaims, "test-sa@test-project.iam.example.com") {
			t.Fatalf("expected service account JWT in Authorization header, got claims=%s", jwtClaims)
		}
		if aeCall.quotaProject != "test-quota-project" {
			t.Fatalf("expected X-Goog-User-Project=test-quota-project, got %q", aeCall.quotaProject)
		}
		if !strings.Contains(aeCall.body, "sample-agent-engine") {
			t.Fatalf("expected AgentEngine payload in body, got %s", aeCall.body)
		}

		memCall := gotCalls[1]
		if memCall.dialedTarget != "us-central1-aiplatform.example.com:443" || memCall.schemeHost != "https://us-central1-aiplatform.example.com" {
			t.Fatalf("expected regional endpoint us-central1-aiplatform.example.com, got dial=%s host=%s", memCall.dialedTarget, memCall.schemeHost)
		}
		if memCall.path != "/v1beta1/projects/test-project/locations/us-central1/reasoningEngines/123/memories" {
			t.Fatalf("unexpected Memories.Create path: %s", memCall.path)
		}
		if !strings.Contains(memCall.body, "sample-memory-fact") {
			t.Fatalf("expected MemoryBank payload in body, got %s", memCall.body)
		}
	})

	t.Run("APIKey_GlobalEndpointRoutesToUniverseDomain", func(t *testing.T) {
		mu.Lock()
		calls = nil
		mu.Unlock()

		ctx := context.Background()
		client, err := NewClient(ctx, &genai.ClientConfig{
			APIKey: "test-api-key",
		})
		if err != nil {
			t.Fatalf("NewClient(APIKey) failed: %v", err)
		}

		if _, err := client.AgentEngines.List(ctx, nil); err != nil {
			t.Fatalf("AgentEngines.List failed: %v", err)
		}

		mu.Lock()
		gotCalls := append([]capturedEndpointCall(nil), calls...)
		mu.Unlock()

		if len(gotCalls) != 1 {
			t.Fatalf("expected 1 outbound APIKey call, got %d", len(gotCalls))
		}
		got := gotCalls[0]
		if got.dialedTarget != "aiplatform.example.com:443" || got.schemeHost != "https://aiplatform.example.com" {
			t.Fatalf("expected global endpoint aiplatform.example.com, got dial=%s host=%s", got.dialedTarget, got.schemeHost)
		}
		if got.path != "/v1beta1/reasoningEngines" {
			t.Fatalf("unexpected AgentEngines.List path: %s", got.path)
		}
		if got.apiKeyHeader != "test-api-key" {
			t.Fatalf("expected x-goog-api-key=test-api-key, got %q", got.apiKeyHeader)
		}
	})
}
