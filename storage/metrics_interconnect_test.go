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

package storage

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/auth"
	"cloud.google.com/go/storage/experimental"
	"github.com/google/go-cmp/cmp"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/resource"
	"golang.org/x/oauth2"
	"google.golang.org/api/option"
	"google.golang.org/api/option/internaloption"
	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/resolver"
	"google.golang.org/grpc/resolver/manual"
)

// A fake metadata host must not affect the process-wide metadata.OnGCE cache.
// A non-nil empty slice disables automatic resource detection in both providers.
type withoutResourceDetection struct {
	internaloption.EmbeddableAdapter
}

func (*withoutResourceDetection) ApplyStorageOpt(c *storageConfig) {
	c.resourceOpts = []resource.Option{}
}

type testTLSBundle struct {
	tc credentials.TransportCredentials
}

func (b *testTLSBundle) TransportCredentials() credentials.TransportCredentials { return b.tc }
func (b *testTLSBundle) PerRPCCredentials() credentials.PerRPCCredentials       { return nil }
func (b *testTLSBundle) NewWithMode(string) (credentials.Bundle, error)         { return b, nil }

// startTestTLSGRPCServer starts a loopback TLS gRPC server for serverNames so
// hermetic tests exercise real TCP, TLS handshake, and socket I/O metrics
// without touching external networks.
func startTestTLSGRPCServer(t *testing.T, serverNames ...string) (string, *tls.Config) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("ecdsa.GenerateKey() failed: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: serverNames[0]},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     serverNames,
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("x509.CreateCertificate() failed: %v", err)
	}
	cert := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("x509.ParseCertificate() failed: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(parsed)

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen() failed: %v", err)
	}
	srv := grpc.NewServer(grpc.Creds(credentials.NewServerTLSFromCert(&cert)))
	go srv.Serve(lis)
	t.Cleanup(srv.Stop)
	return lis.Addr().String(), &tls.Config{RootCAs: pool}
}

func newTestManualMeterProvider(t *testing.T) (*sdkmetric.MeterProvider, *sdkmetric.ManualReader) {
	t.Helper()
	mr := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(mr))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })
	return mp, mr
}

func waitForConnState(t *testing.T, conn *grpc.ClientConn, want connectivity.State) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for st := conn.GetState(); st != want; st = conn.GetState() {
		if !conn.WaitForStateChange(ctx, st) {
			t.Fatalf("timed out waiting for connection state %v; last state = %v", want, st)
		}
	}
}

// Only the universe lookup is expected. Resource detection is disabled to
// keep the fake metadata server from affecting the process-wide GCE cache.
func startTestMetadataServer(t *testing.T) string {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/computeMetadata/v1/universe/universe-domain" {
			t.Errorf("unexpected metadata path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Metadata-Flavor", "Google")
		_, _ = w.Write([]byte(defaultUniverseDomain))
	}))
	t.Cleanup(ts.Close)
	return ts.Listener.Addr().String()
}

func clearInterconnectMetricsTestEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"STORAGE_EMULATOR_HOST_GRPC",
		directPathDisableEnvVar,
		universeDomainEnvVar,
		enableDirectPathXdsOverInterconnectEnvVar,
		"GOOGLE_API_USE_MTLS_ENDPOINT",
		"GOOGLE_API_USE_MTLS",
		"EXPERIMENTAL_GOOGLE_API_USE_S2A",
		"GOOGLE_API_GO_EXPERIMENTAL_DISABLE_NEW_AUTH_LIB",
		"HTTPS_PROXY",
		"https_proxy",
		"HTTP_PROXY",
		"http_proxy",
		"NO_PROXY",
		"no_proxy",
		"GOOGLE_CLOUD_PROJECT",
		"GCLOUD_PROJECT",
		envOtelMetrics,
		envOtelDebugMetrics,
	} {
		unsetEnvForTest(t, k)
	}
	// Prevent ambient workstation client certificates from switching default endpoints to mTLS.
	t.Setenv("GOOGLE_API_USE_CLIENT_CERTIFICATE", "false")
}

func formatStringPtr(p *string) string {
	if p == nil {
		return "<nil>"
	}
	return fmt.Sprintf("%q", *p)
}

func metricServerAddresses(m metricdata.Metrics) ([]string, error) {
	var sets []attribute.Set
	switch d := m.Data.(type) {
	case metricdata.Histogram[float64]:
		for _, dp := range d.DataPoints {
			sets = append(sets, dp.Attributes)
		}
	case metricdata.Sum[int64]:
		for _, dp := range d.DataPoints {
			sets = append(sets, dp.Attributes)
		}
	default:
		return nil, fmt.Errorf("unexpected aggregation type %T for metric %q", m.Data, m.Name)
	}
	seen := make(map[string]bool)
	for _, set := range sets {
		v, ok := set.Value("server.address")
		if !ok {
			return nil, fmt.Errorf("metric %q datapoint missing server.address attribute", m.Name)
		}
		seen[v.AsString()] = true
	}
	out := make([]string, 0, len(seen))
	for addr := range seen {
		out = append(out, addr)
	}
	slices.Sort(out)
	return out, nil
}

// validateNetworkMetricServerAddresses verifies that every named metric was
// recorded with exactly wantAddrs as its server.address values. For
// gcp.storage.client.network.io, it also verifies that both receive and
// transmit directions were recorded for each expected address.
func validateNetworkMetricServerAddresses(got map[string]metricdata.Metrics, metricNames, wantAddrs []string) error {
	sortedWant := slices.Clone(wantAddrs)
	slices.Sort(sortedWant)
	for _, metricName := range metricNames {
		m, ok := got[metricName]
		if !ok {
			return fmt.Errorf("missing metric %q", metricName)
		}
		addrs, err := metricServerAddresses(m)
		if err != nil {
			return err
		}
		if diff := cmp.Diff(sortedWant, addrs); diff != "" {
			return fmt.Errorf("metric %q server.address mismatch (-want +got):\n%s", metricName, diff)
		}
		if metricName == "gcp.storage.client.network.io" {
			if err := validateNetworkIODirections(m, sortedWant); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateNetworkIODirections(m metricdata.Metrics, sortedWant []string) error {
	sum, ok := m.Data.(metricdata.Sum[int64])
	if !ok {
		return fmt.Errorf("unexpected aggregation type %T for metric %q", m.Data, m.Name)
	}
	byDirection := make(map[string]map[string]bool)
	for _, dp := range sum.DataPoints {
		dir, ok := dp.Attributes.Value(networkIODirectionAttr)
		if !ok {
			return fmt.Errorf("metric %q datapoint missing %q attribute", m.Name, networkIODirectionAttr)
		}
		addr, ok := dp.Attributes.Value("server.address")
		if !ok {
			return fmt.Errorf("metric %q datapoint missing server.address attribute", m.Name)
		}
		if byDirection[dir.AsString()] == nil {
			byDirection[dir.AsString()] = make(map[string]bool)
		}
		byDirection[dir.AsString()][addr.AsString()] = true
	}
	for _, dir := range []string{networkIOReceive, networkIOTransmit} {
		var addrs []string
		for addr := range byDirection[dir] {
			addrs = append(addrs, addr)
		}
		slices.Sort(addrs)
		if diff := cmp.Diff(sortedWant, addrs); diff != "" {
			return fmt.Errorf("metric %q direction %q server.address mismatch (-want +got):\n%s", m.Name, dir, diff)
		}
	}
	return nil
}

func histogramTotalCount(m metricdata.Metrics) (uint64, error) {
	hist, ok := m.Data.(metricdata.Histogram[float64])
	if !ok {
		return 0, fmt.Errorf("unexpected aggregation type %T for metric %q", m.Data, m.Name)
	}
	var total uint64
	for _, dp := range hist.DataPoints {
		total += dp.Count
	}
	return total, nil
}

func setDefaultC2PResolverBuilderForTest(t *testing.T, fn func() resolver.Builder) {
	t.Helper()
	orig := defaultC2PResolverBuilder
	defaultC2PResolverBuilder = fn
	t.Cleanup(func() { defaultC2PResolverBuilder = orig })
}

type recordingResolverBuilder struct {
	scheme             string
	buildErr           error
	returnResolver     resolver.Resolver
	mu                 sync.Mutex
	calls              int
	lastTarget         resolver.Target
	lastCC             resolver.ClientConn
	lastOpts           resolver.BuildOptions
	observedDuringCall *string
	observer           *interconnectMetricsResolver
}

func (b *recordingResolverBuilder) Scheme() string { return b.scheme }

func (b *recordingResolverBuilder) Build(target resolver.Target, cc resolver.ClientConn, opts resolver.BuildOptions) (resolver.Resolver, error) {
	b.mu.Lock()
	b.calls++
	b.lastTarget = target
	b.lastCC = cc
	b.lastOpts = opts
	if b.observer != nil {
		if p := b.observer.observed.Load(); p != nil {
			v := *p
			b.observedDuringCall = &v
		} else {
			b.observedDuringCall = nil
		}
	}
	res, err := b.returnResolver, b.buildErr
	b.mu.Unlock()
	return res, err
}

type authorityOverridingBuilder struct {
	resolver.Builder
}

func (authorityOverridingBuilder) OverrideAuthority(t resolver.Target) string {
	return t.Endpoint()
}

type noopResolver struct{}

func (noopResolver) ResolveNow(resolver.ResolveNowOptions) {}
func (noopResolver) Close()                                {}

type noopResolverClientConn struct {
	resolver.ClientConn
}

// The caller's resolver keeps the channel on loopback even when Storage skips
// the network metrics setup entirely.
func TestGRPCClient_StandardMetricsSkipC2PLookup(t *testing.T) {
	clearInterconnectMetricsTestEnv(t)
	t.Setenv("GCE_METADATA_HOST", startTestMetadataServer(t))
	addr, tlsCfg := startTestTLSGRPCServer(t, "storage-direct.googleapis.com")
	local := manual.NewBuilderWithScheme(directPathScheme)
	local.InitialState(resolver.State{Addresses: []resolver.Address{{Addr: addr}}})
	setDefaultC2PResolverBuilderForTest(t, func() resolver.Builder {
		t.Error("newGRPCStorageClient(standard metrics) looked up the google-c2p builder")
		return nil
	})
	mp, mr := newTestManualMeterProvider(t)
	c, err := newGRPCStorageClient(t.Context(), withClientOptions(
		option.WithTokenSource(oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "test-token"})),
		experimental.WithDirectPathXdsOverInterconnect(),
		experimental.WithOtelMetrics(),
		experimental.WithMeterProvider(mp),
		&withoutResourceDetection{},
		option.WithGRPCDialOption(grpc.WithResolvers(local)),
		option.WithGRPCDialOption(grpc.WithCredentialsBundle(&testTLSBundle{tc: credentials.NewTLS(tlsCfg)})),
	))
	if err != nil {
		t.Fatalf("newGRPCStorageClient(standard metrics): %v", err)
	}
	defer c.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, _ = c.GetBucket(ctx, "test-bucket", nil)
	if _, ok := collectMetrics(t, mr)["gcp.storage.client.attempts"]; !ok {
		t.Error("GetBucket(standard metrics) did not record the RPC attempt")
	}
}

// TestGRPCClient_InterconnectDialServerAddress verifies end-to-end through
// newGRPCStorageClient, auth/grpctransport.configureDirectPath, and
// interconnectMetricsResolver that socket metrics (TCP, TLS handshake,
// network.io) record the same logical Interconnect host as RPC attempt metrics.
func TestGRPCClient_InterconnectDialServerAddress(t *testing.T) {
	const (
		directHost        = "storage-direct.googleapis.com"
		mtlsDirectHost    = "storage-direct.mtls.googleapis.com"
		preprodDirectHost = "storage-preprod-direct.sandbox.googleapis.com"
	)

	// Include storage.mtls.googleapis.com because auth/grpctransport keeps the
	// non-direct authority override for storage-direct.mtls.googleapis.com.
	addr, tlsCfg := startTestTLSGRPCServer(t, directHost, mtlsDirectHost, "storage.mtls.googleapis.com", preprodDirectHost)
	metadataAddr := startTestMetadataServer(t)

	tests := []struct {
		name     string
		env      map[string]string
		opts     []option.ClientOption
		wantHost string
	}{
		{
			name:     "default_interconnect_option",
			opts:     []option.ClientOption{experimental.WithOtelDebugMetrics(), experimental.WithDirectPathXdsOverInterconnect()},
			wantHost: directHost,
		},
		{
			name:     "interconnect_env_true",
			env:      map[string]string{enableDirectPathXdsOverInterconnectEnvVar: "true"},
			opts:     []option.ClientOption{experimental.WithOtelDebugMetrics()},
			wantHost: directHost,
		},
		{
			name:     "debug_metrics_env_true",
			env:      map[string]string{envOtelDebugMetrics: "true"},
			opts:     []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect()},
			wantHost: directHost,
		},
		{
			name:     "mtls_always",
			env:      map[string]string{"GOOGLE_API_USE_MTLS_ENDPOINT": "always"},
			opts:     []option.ClientOption{experimental.WithOtelDebugMetrics(), experimental.WithDirectPathXdsOverInterconnect()},
			wantHost: mtlsDirectHost,
		},
		{
			name:     "explicit_default_endpoint",
			opts:     []option.ClientOption{experimental.WithOtelDebugMetrics(), experimental.WithDirectPathXdsOverInterconnect(), option.WithEndpoint("storage.googleapis.com:443")},
			wantHost: directHost,
		},
		{
			name:     "explicit_dns_endpoint",
			opts:     []option.ClientOption{experimental.WithOtelDebugMetrics(), experimental.WithDirectPathXdsOverInterconnect(), option.WithEndpoint("dns:///storage.googleapis.com:443")},
			wantHost: directHost,
		},
		{
			name:     "explicit_preprod_endpoint",
			opts:     []option.ClientOption{experimental.WithOtelDebugMetrics(), experimental.WithDirectPathXdsOverInterconnect(), option.WithEndpoint("storage-preprod.sandbox.googleapis.com:443")},
			wantHost: preprodDirectHost,
		},
		{
			name:     "explicit_uppercase_endpoint",
			opts:     []option.ClientOption{experimental.WithOtelDebugMetrics(), experimental.WithDirectPathXdsOverInterconnect(), option.WithEndpoint("STORAGE.GOOGLEAPIS.COM:443")},
			wantHost: directHost,
		},
		{
			name:     "explicit_uppercase_direct_endpoint",
			opts:     []option.ClientOption{experimental.WithOtelDebugMetrics(), option.WithEndpoint("STORAGE-DIRECT.GOOGLEAPIS.COM:443")},
			wantHost: directHost,
		},
		{
			name:     "s2a_skipped_when_directpath_enabled",
			env:      map[string]string{"EXPERIMENTAL_GOOGLE_API_USE_S2A": "true"},
			opts:     []option.ClientOption{experimental.WithOtelDebugMetrics(), experimental.WithDirectPathXdsOverInterconnect()},
			wantHost: directHost,
		},
	}

	socketAndAttemptMetrics := []string{
		"gcp.storage.client.network.tcp.connect.duration",
		"gcp.storage.client.network.tls.handshake.duration",
		"gcp.storage.client.network.io",
		"gcp.storage.client.attempts",
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clearInterconnectMetricsTestEnv(t)
			t.Setenv("GCE_METADATA_HOST", metadataAddr)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}

			manualC2P := manual.NewBuilderWithScheme(directPathScheme)
			manualC2P.InitialState(resolver.State{Addresses: []resolver.Address{{Addr: addr}}})
			setDefaultC2PResolverBuilderForTest(t, func() resolver.Builder { return manualC2P })

			// The dialer reads the cooldown clock synchronously before starting a
			// probe. Watching the clock avoids racing the asynchronous DNS lookup.
			oldDefault, oldLookup, oldNow := isDefaultDNSLookupHost, dnsLookupHost, dnsNow
			t.Cleanup(func() {
				isDefaultDNSLookupHost, dnsLookupHost, dnsNow = oldDefault, oldLookup, oldNow
			})
			isDefaultDNSLookupHost = false
			dnsLookupHost = func(context.Context, string) ([]string, error) { return []string{"127.0.0.1"}, nil }
			var checkedDNS atomic.Bool
			dnsNow = func() time.Time {
				checkedDNS.Store(true)
				return time.Now()
			}

			// Leave ServerName empty so gRPC verifies TLS against the channel's
			// effective :authority (including auth's authority override on mTLS).
			bundle := &testTLSBundle{tc: credentials.NewTLS(tlsCfg.Clone())}
			mp, mr := newTestManualMeterProvider(t)

			opts := []option.ClientOption{
				option.WithTokenSource(oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "test-token"})),
				experimental.WithOtelMetrics(),
				experimental.WithMeterProvider(mp),
				&withoutResourceDetection{},
				option.WithGRPCDialOption(grpc.WithCredentialsBundle(bundle)),
			}
			opts = append(opts, tc.opts...)

			c, err := newGRPCStorageClient(t.Context(), withClientOptions(opts...))
			if err != nil {
				t.Fatalf("newGRPCStorageClient(%s) failed: %v", tc.name, err)
			}
			defer c.Close()

			callCtx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			_, _ = c.GetBucket(callCtx, "test-bucket", nil)

			got := collectMetrics(t, mr)
			if checkedDNS.Load() {
				t.Errorf("newGRPCStorageClient(%s) entered DNS sampling for %q", tc.name, tc.wantHost)
			}
			if _, ok := got["gcp.storage.client.network.dns.lookup.duration"]; ok {
				t.Errorf("newGRPCStorageClient(%s) recorded DNS latency for %q", tc.name, tc.wantHost)
			}
			if err := validateNetworkMetricServerAddresses(got, socketAndAttemptMetrics, []string{tc.wantHost}); err != nil {
				t.Errorf("newGRPCStorageClient(%s): %v", tc.name, err)
			}
		})
	}
}

// TestGRPCClient_InterconnectFallbackSkipsC2PResolver verifies offline and
// across both GCE and non-GCE runners that when Interconnect is requested but
// auth falls back to a non-C2P target, the google-c2p observer is never
// invoked and socket metrics remain on the configured host.
func TestGRPCClient_InterconnectFallbackSkipsC2PResolver(t *testing.T) {
	const (
		defaultHost = "storage.googleapis.com"
		customHost  = "my-proxy.example.com"
	)

	addr, tlsCfg := startTestTLSGRPCServer(t, defaultHost, customHost)
	metadataAddr := startTestMetadataServer(t)

	defaultCreds := option.WithTokenSource(oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "test-token"}))
	nonGDUCreds := option.WithAuthCredentials(auth.NewCredentials(&auth.CredentialsOptions{
		TokenProvider: &staticAuthTokenProvider{token: &auth.Token{Value: "test-token"}},
		UniverseDomainProvider: auth.CredentialsPropertyFunc(func(context.Context) (string, error) {
			return "example.com", nil
		}),
	}))
	errUniverseCreds := option.WithAuthCredentials(auth.NewCredentials(&auth.CredentialsOptions{
		TokenProvider: &staticAuthTokenProvider{token: &auth.Token{Value: "test-token"}},
		UniverseDomainProvider: auth.CredentialsPropertyFunc(func(context.Context) (string, error) {
			return "", errors.New("universe domain lookup failed")
		}),
	}))

	tests := []struct {
		name       string
		env        map[string]string
		opts       []option.ClientOption
		wantTarget string
		wantHost   string
	}{
		{
			name:       "directpath_disabled",
			env:        map[string]string{directPathDisableEnvVar: "true"},
			opts:       []option.ClientOption{defaultCreds},
			wantTarget: defaultHost + ":443",
			wantHost:   defaultHost,
		},
		{
			name:       "credential_non_gdu_universe",
			opts:       []option.ClientOption{nonGDUCreds},
			wantTarget: defaultHost + ":443",
			wantHost:   defaultHost,
		},
		{
			name:       "credential_universe_error",
			opts:       []option.ClientOption{errUniverseCreds},
			wantTarget: defaultHost + ":443",
			wantHost:   defaultHost,
		},
		{
			name:       "custom_non_googleapis_endpoint",
			opts:       []option.ClientOption{defaultCreds, option.WithEndpoint(customHost + ":443")},
			wantTarget: customHost + ":443",
			wantHost:   customHost,
		},
	}

	socketMetrics := []string{
		"gcp.storage.client.network.tcp.connect.duration",
		"gcp.storage.client.network.tls.handshake.duration",
		"gcp.storage.client.network.io",
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clearInterconnectMetricsTestEnv(t)
			t.Setenv("GCE_METADATA_HOST", metadataAddr)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}

			recorder := &recordingResolverBuilder{scheme: directPathScheme, returnResolver: noopResolver{}}
			setDefaultC2PResolverBuilderForTest(t, func() resolver.Builder { return recorder })

			// Intercept grpc.DialContext's default passthrough scheme so fallback
			// targets connect to the local TLS server without external traffic.
			// Fallback uses TransportCredentials (not DirectPath's CredentialsBundle).
			manualPassthrough := manual.NewBuilderWithScheme("passthrough")
			manualPassthrough.InitialState(resolver.State{Addresses: []resolver.Address{{Addr: addr}}})
			mp, mr := newTestManualMeterProvider(t)

			opts := []option.ClientOption{
				experimental.WithDirectPathXdsOverInterconnect(),
				experimental.WithOtelDebugMetrics(),
				experimental.WithMeterProvider(mp),
				&withoutResourceDetection{},
				option.WithGRPCDialOption(grpc.WithResolvers(manualPassthrough)),
				option.WithGRPCDialOption(grpc.WithTransportCredentials(credentials.NewTLS(tlsCfg.Clone()))),
			}
			opts = append(opts, tc.opts...)

			c, err := newGRPCStorageClient(t.Context(), withClientOptions(opts...))
			if err != nil {
				t.Fatalf("newGRPCStorageClient(%s) failed: %v", tc.name, err)
			}
			defer c.Close()

			if got := c.raw.Connection().Target(); got != tc.wantTarget {
				t.Errorf("newGRPCStorageClient(%s) target = %q, want %q", tc.name, got, tc.wantTarget)
			}
			waitForConnState(t, c.raw.Connection(), connectivity.Ready)
			callCtx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			_, _ = c.GetBucket(callCtx, "test-bucket", nil)

			recorder.mu.Lock()
			calls := recorder.calls
			recorder.mu.Unlock()
			if calls != 0 {
				t.Errorf("newGRPCStorageClient(%s) invoked c2p resolver %d times, want 0", tc.name, calls)
			}
			if err := validateNetworkMetricServerAddresses(collectMetrics(t, mr), socketMetrics, []string{tc.wantHost}); err != nil {
				t.Errorf("newGRPCStorageClient(%s): %v", tc.name, err)
			}
		})
	}
}

// TestGRPCNetworkMetricsServerAddress verifies low-level dialer and
// interconnectMetricsResolver server.address attribution across non-blocking,
// blocking (grpc.WithBlock), mTLS, plain DirectPath, non-C2P fallback, and
// sentinel query targets.
func TestGRPCNetworkMetricsServerAddress(t *testing.T) {
	addr := startTestGRPCServer(t)

	const (
		configured = "storage.googleapis.com"
		direct     = "storage-direct.googleapis.com"
		mtlsDirect = "storage-direct.mtls.googleapis.com"
	)

	tests := []struct {
		name         string
		configured   string
		target       string
		block        bool
		wantHost     string
		wantObserved *string
	}{
		{
			name:         "first_socket_interconnect",
			configured:   configured,
			target:       "google-c2p:///" + direct + "?force-xds",
			wantHost:     direct,
			wantObserved: stringPtr(direct),
		},
		{
			name:         "blocking_dial_interconnect",
			configured:   configured,
			target:       "google-c2p:///" + direct + "?force-xds",
			block:        true,
			wantHost:     direct,
			wantObserved: stringPtr(direct),
		},
		{
			name:         "mtls_interconnect",
			configured:   configured,
			target:       "google-c2p:///" + mtlsDirect + "?force-xds",
			wantHost:     mtlsDirect,
			wantObserved: stringPtr(mtlsDirect),
		},
		{
			name:       "plain_directpath_unchanged",
			configured: configured,
			target:     "google-c2p:///" + configured,
			wantHost:   configured,
		},
		{
			name:       "fallback_non_c2p_unchanged",
			configured: configured,
			target:     "passthrough:///" + addr,
			wantHost:   configured,
		},
		{
			name:         "sentinel_query_not_leaked",
			configured:   configured,
			target:       "google-c2p:///" + direct + "?force-xds&secret=sentinel-value",
			wantHost:     direct,
			wantObserved: stringPtr(direct),
		},
	}

	socketMetrics := []string{
		"gcp.storage.client.network.tcp.connect.duration",
		"gcp.storage.client.network.tls.handshake.duration",
		"gcp.storage.client.network.io",
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clearInterconnectMetricsTestEnv(t)
			cm, mr := newTestMetrics(t, true)
			base := manual.NewBuilderWithScheme(directPathScheme)
			base.InitialState(resolver.State{Addresses: []resolver.Address{{Addr: addr}}})

			observer := &interconnectMetricsResolver{Builder: base}
			dialOpts, hasDialer := grpcNetworkMetricsRawDialOptionsWithTarget(tc.configured, cm, nil, &observer.observed)
			if !hasDialer {
				t.Fatalf("grpcNetworkMetricsRawDialOptionsWithTarget(%q) hasDialer = false, want true", tc.configured)
			}
			dialOpts = append(dialOpts,
				grpc.WithTransportCredentials(insecure.NewCredentials()),
				grpc.WithResolvers(observer),
			)
			if tc.block {
				dialOpts = append(dialOpts, grpc.WithBlock())
			}

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			conn, err := grpc.DialContext(ctx, tc.target, dialOpts...)
			if err != nil {
				t.Fatalf("grpc.DialContext(%q) failed: %v", tc.target, err)
			}
			defer conn.Close()
			_ = conn.Invoke(ctx, "/test.Svc/Ping", nil, nil)

			if diff := cmp.Diff(tc.wantObserved, observer.observed.Load()); diff != "" {
				t.Errorf("observed host (-want +got):\n%s", diff)
			}
			if err := validateNetworkMetricServerAddresses(collectMetrics(t, mr), socketMetrics, []string{tc.wantHost}); err != nil {
				t.Errorf("grpc.DialContext(%q): %v", tc.target, err)
			}
		})
	}
}

// When auth falls back, the observer exists but has not published a host.
// The dialer must still sample DNS for the configured endpoint.
func TestGRPCNetworkMetricsServerAddress_FallbackSamplesDNS(t *testing.T) {
	clearInterconnectMetricsTestEnv(t)
	addr := startTestGRPCServer(t)

	origDefault := isDefaultDNSLookupHost
	origLookup := dnsLookupHost
	origNow := dnsNow
	t.Cleanup(func() {
		isDefaultDNSLookupHost = origDefault
		dnsLookupHost = origLookup
		dnsNow = origNow
	})

	const configured = "storage.googleapis.com"
	lookedUp := make(chan string, 1)
	isDefaultDNSLookupHost = false
	dnsLookupHost = func(_ context.Context, host string) ([]string, error) {
		select {
		case lookedUp <- host:
		default:
		}
		return []string{"127.0.0.1"}, nil
	}
	dnsNow = func() time.Time { return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) }

	cm, mr := newTestMetrics(t, true)
	base := manual.NewBuilderWithScheme(directPathScheme)
	observer := &interconnectMetricsResolver{Builder: base}

	dialOpts, _ := grpcNetworkMetricsRawDialOptionsWithTarget(configured, cm, nil, &observer.observed)
	dialOpts = append(dialOpts,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithResolvers(observer),
	)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	conn, err := grpc.DialContext(ctx, "passthrough:///"+addr, dialOpts...)
	if err != nil {
		t.Fatalf("grpc.DialContext() failed: %v", err)
	}
	defer conn.Close()
	_ = conn.Invoke(ctx, "/test.Svc/Ping", nil, nil)

	select {
	case host := <-lookedUp:
		if host != configured {
			t.Errorf("dnsLookupHost called with %q, want %q", host, configured)
		}
	case <-ctx.Done():
		t.Fatalf("timed out waiting for dnsLookupHost: %v", ctx.Err())
	}

	// Wait briefly for the asynchronous DNS metric recording goroutine to finish.
	var got map[string]metricdata.Metrics
	deadline := time.Now().Add(2 * time.Second)
	for {
		got = collectMetrics(t, mr)
		if _, ok := got["gcp.storage.client.network.dns.lookup.duration"]; ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for gcp.storage.client.network.dns.lookup.duration")
		}
		time.Sleep(10 * time.Millisecond)
	}

	if err := validateNetworkMetricServerAddresses(got, []string{"gcp.storage.client.network.dns.lookup.duration"}, []string{configured}); err != nil {
		t.Errorf("validateNetworkMetricServerAddresses(dns, %q) failed: %v", configured, err)
	}
	socketMetrics := []string{
		"gcp.storage.client.network.tcp.connect.duration",
		"gcp.storage.client.network.tls.handshake.duration",
		"gcp.storage.client.network.io",
	}
	if err := validateNetworkMetricServerAddresses(got, socketMetrics, []string{configured}); err != nil {
		t.Errorf("fallback socket metrics for %q: %v", configured, err)
	}
}

// TestGRPCNetworkMetricsServerAddress_SharedProviderIsolation verifies that an
// Interconnect client and a regular client sharing one MeterProvider do not
// leak observed hosts across channels.
func TestGRPCNetworkMetricsServerAddress_SharedProviderIsolation(t *testing.T) {
	clearInterconnectMetricsTestEnv(t)
	addr := startTestGRPCServer(t)
	mp, mr := newTestManualMeterProvider(t)

	newSharedClientMetrics := func(t *testing.T) *clientMetrics {
		t.Helper()
		cm, _, err := initMetrics(t.Context(), "project-id", "GRPC", &storageConfig{
			enableOtelMetrics:      true,
			enableOtelDebugMetrics: true,
			meterProvider:          mp,
		})
		if err != nil {
			t.Fatalf("initMetrics() failed: %v", err)
		}
		return cm
	}

	const (
		configured = "storage.googleapis.com"
		direct     = "storage-direct.googleapis.com"
	)

	// Client 1: Interconnect with observer.
	cmIC := newSharedClientMetrics(t)
	baseIC := manual.NewBuilderWithScheme(directPathScheme)
	baseIC.InitialState(resolver.State{Addresses: []resolver.Address{{Addr: addr}}})
	icObserver := &interconnectMetricsResolver{Builder: baseIC}
	icOpts, _ := grpcNetworkMetricsRawDialOptionsWithTarget(configured, cmIC, nil, &icObserver.observed)
	icOpts = append(icOpts, grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithResolvers(icObserver))

	// Client 2: regular channel without observer.
	cmPlain := newSharedClientMetrics(t)
	plainOpts := append(
		grpcNetworkMetricsRawDialOptions(configured, cmPlain, nil),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	c1, err := grpc.DialContext(ctx, "google-c2p:///"+direct+"?force-xds", icOpts...)
	if err != nil {
		t.Fatalf("grpc.DialContext(interconnect) failed: %v", err)
	}
	defer c1.Close()
	c2, err := grpc.DialContext(ctx, "passthrough:///"+addr, plainOpts...)
	if err != nil {
		t.Fatalf("grpc.DialContext(plain) failed: %v", err)
	}
	defer c2.Close()

	_ = c1.Invoke(ctx, "/test.Svc/Ping", nil, nil)
	_ = c2.Invoke(ctx, "/test.Svc/Ping", nil, nil)

	socketMetrics := []string{
		"gcp.storage.client.network.tcp.connect.duration",
		"gcp.storage.client.network.tls.handshake.duration",
		"gcp.storage.client.network.io",
	}
	if err := validateNetworkMetricServerAddresses(collectMetrics(t, mr), socketMetrics, []string{direct, configured}); err != nil {
		t.Errorf("validateNetworkMetricServerAddresses(shared provider, [%q, %q]) failed: %v", direct, configured, err)
	}
}

// TestGRPCNetworkMetricsServerAddress_IdleExitRebuildsResolver verifies that
// exiting idle triggers a fresh resolver Build and TCP dial while keeping
// socket metrics attributed to the observed Interconnect host.
func TestGRPCNetworkMetricsServerAddress_IdleExitRebuildsResolver(t *testing.T) {
	clearInterconnectMetricsTestEnv(t)
	addr := startTestGRPCServer(t)

	const (
		configured = "storage.googleapis.com"
		direct     = "storage-direct.googleapis.com"
	)
	socketMetrics := []string{
		"gcp.storage.client.network.tcp.connect.duration",
		"gcp.storage.client.network.tls.handshake.duration",
		"gcp.storage.client.network.io",
	}

	cm, mr := newTestMetrics(t, true)
	base := manual.NewBuilderWithScheme(directPathScheme)
	base.InitialState(resolver.State{Addresses: []resolver.Address{{Addr: addr}}})
	var buildCalls atomic.Int32
	base.BuildCallback = func(resolver.Target, resolver.ClientConn, resolver.BuildOptions) {
		buildCalls.Add(1)
	}
	observer := &interconnectMetricsResolver{Builder: base}
	dialOpts, _ := grpcNetworkMetricsRawDialOptionsWithTarget(configured, cm, nil, &observer.observed)
	dialOpts = append(dialOpts,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithResolvers(observer),
		grpc.WithIdleTimeout(50*time.Millisecond),
	)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	conn, err := grpc.DialContext(ctx, "google-c2p:///"+direct+"?force-xds", dialOpts...)
	if err != nil {
		t.Fatalf("grpc.DialContext() failed: %v", err)
	}
	defer conn.Close()

	_ = conn.Invoke(ctx, "/test.Svc/Ping", nil, nil)
	// Wait for the channel to enter idle, then issue another RPC to force a
	// fresh Build call and a second TCP dial.
	waitForConnState(t, conn, connectivity.Idle)
	_ = conn.Invoke(ctx, "/test.Svc/Ping", nil, nil)

	if got := buildCalls.Load(); got < 2 {
		t.Errorf("idle-exit resolver Build count = %d, want >= 2", got)
	}
	got := collectMetrics(t, mr)
	if err := validateNetworkMetricServerAddresses(got, socketMetrics, []string{direct}); err != nil {
		t.Errorf("idle-exit validateNetworkMetricServerAddresses(%q) failed: %v", direct, err)
	}
	tcpCount, err := histogramTotalCount(got["gcp.storage.client.network.tcp.connect.duration"])
	if err != nil {
		t.Fatalf("histogramTotalCount(tcp) failed: %v", err)
	}
	if tcpCount < 2 {
		t.Errorf("idle-exit tcp.connect.duration sample count = %d, want >= 2", tcpCount)
	}
}

// TestGRPCNetworkMetricsServerAddress_ConcurrentDialsAndReconnect verifies
// that concurrent round-robin subchannel dials and a subsequent address-refresh
// reconnect keep socket metrics on the observed Interconnect host under -race.
func TestGRPCNetworkMetricsServerAddress_ConcurrentDialsAndReconnect(t *testing.T) {
	clearInterconnectMetricsTestEnv(t)
	addr1 := startTestGRPCServer(t)
	addr2 := startTestGRPCServer(t)
	addr3 := startTestGRPCServer(t)

	const (
		configured = "storage.googleapis.com"
		direct     = "storage-direct.googleapis.com"
	)
	socketMetrics := []string{
		"gcp.storage.client.network.tcp.connect.duration",
		"gcp.storage.client.network.tls.handshake.duration",
		"gcp.storage.client.network.io",
	}

	cm, mr := newTestMetrics(t, true)
	base := manual.NewBuilderWithScheme(directPathScheme)
	base.InitialState(resolver.State{
		Addresses: []resolver.Address{{Addr: addr1}, {Addr: addr2}},
	})
	observer := &interconnectMetricsResolver{Builder: base}
	dialOpts, _ := grpcNetworkMetricsRawDialOptionsWithTarget(configured, cm, nil, &observer.observed)
	dialOpts = append(dialOpts,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithResolvers(observer),
		grpc.WithDefaultServiceConfig(`{"loadBalancingConfig":[{"round_robin":{}}]}`),
	)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	conn, err := grpc.DialContext(ctx, "google-c2p:///"+direct+"?force-xds", dialOpts...)
	if err != nil {
		t.Fatalf("grpc.DialContext() failed: %v", err)
	}
	defer conn.Close()

	sampleCount := func(got map[string]metricdata.Metrics, name string) uint64 {
		t.Helper()
		m, ok := got[name]
		if !ok {
			return 0
		}
		n, err := histogramTotalCount(m)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}

	// TCP is recorded before ConnBegin. Wait for both histograms before
	// replacing the initial addresses and before checking the reconnect.
	waitForSamples := func(want uint64, phase string) {
		t.Helper()
		phaseCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		for {
			_ = conn.Invoke(phaseCtx, "/test.Svc/Ping", nil, nil)
			got := collectMetrics(t, mr)
			tcpCount := sampleCount(got, "gcp.storage.client.network.tcp.connect.duration")
			tlsCount := sampleCount(got, "gcp.storage.client.network.tls.handshake.duration")
			if tcpCount >= want && tlsCount >= want {
				return
			}
			select {
			case <-phaseCtx.Done():
				t.Fatalf("%s: got %d TCP and %d TLS samples, want >= %d each: %v", phase, tcpCount, tlsCount, want, phaseCtx.Err())
			case <-time.After(10 * time.Millisecond):
			}
		}
	}

	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = conn.Invoke(ctx, "/test.Svc/Ping", nil, nil)
		}()
	}
	wg.Wait()
	waitForSamples(2, "initial round-robin subchannels")

	base.UpdateState(resolver.State{Addresses: []resolver.Address{{Addr: addr3}}})
	waitForSamples(3, "reconnect to third listener")

	got := collectMetrics(t, mr)
	if err := validateNetworkMetricServerAddresses(got, socketMetrics, []string{direct}); err != nil {
		t.Errorf("concurrent/reconnect validateNetworkMetricServerAddresses(%q) failed: %v", direct, err)
	}
}

// TestInterconnectMetricsResolver verifies interconnectMetricsResolver.Build
// target filtering, port/query normalization, unchanged delegate forwarding,
// error propagation, and single-publish stability across rebuilds.
func TestInterconnectMetricsResolver(t *testing.T) {
	tests := []struct {
		name         string
		rawTarget    string
		buildErr     error
		wantObserved *string
	}{
		{
			name:         "default_interconnect",
			rawTarget:    "google-c2p:///storage-direct.googleapis.com?force-xds",
			wantObserved: stringPtr("storage-direct.googleapis.com"),
		},
		{
			name:         "mtls_interconnect",
			rawTarget:    "google-c2p:///storage-direct.mtls.googleapis.com?force-xds",
			wantObserved: stringPtr("storage-direct.mtls.googleapis.com"),
		},
		{
			name:         "preprod_interconnect",
			rawTarget:    "google-c2p:///storage-preprod-direct.sandbox.googleapis.com?force-xds",
			wantObserved: stringPtr("storage-preprod-direct.sandbox.googleapis.com"),
		},
		{
			name:         "port_stripped",
			rawTarget:    "google-c2p:///storage-direct.googleapis.com:443?force-xds",
			wantObserved: stringPtr("storage-direct.googleapis.com"),
		},
		{
			name:         "force_xds_key_with_false_value",
			rawTarget:    "google-c2p:///storage-direct.googleapis.com?force-xds=false",
			wantObserved: stringPtr("storage-direct.googleapis.com"),
		},
		{
			name:         "sentinel_query_param_not_leaked",
			rawTarget:    "google-c2p:///storage-direct.googleapis.com?force-xds&auth=secret-token",
			wantObserved: stringPtr("storage-direct.googleapis.com"),
		},
		{
			name:         "delegate_error_propagated",
			rawTarget:    "google-c2p:///storage-direct.googleapis.com?force-xds",
			buildErr:     errors.New("delegate build failed"),
			wantObserved: stringPtr("storage-direct.googleapis.com"),
		},
		{
			name:         "plain_directpath_no_force_xds",
			rawTarget:    "google-c2p:///storage.googleapis.com",
			wantObserved: nil,
		},
		{
			name:         "force_xds_as_value_only",
			rawTarget:    "google-c2p:///storage-direct.googleapis.com?ref=force-xds",
			wantObserved: nil,
		},
		{
			name:         "non_empty_authority_rejected",
			rawTarget:    "google-c2p://authority/storage-direct.googleapis.com?force-xds",
			wantObserved: nil,
		},
		{
			name:         "empty_endpoint_rejected",
			rawTarget:    "google-c2p:///?force-xds",
			wantObserved: nil,
		},
		{
			name:         "unknown_host_without_force_xds",
			rawTarget:    "google-c2p:///unknown",
			wantObserved: nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			u, err := url.Parse(tc.rawTarget)
			if err != nil {
				t.Fatalf("url.Parse(%q) failed: %v", tc.rawTarget, err)
			}
			wantRes := noopResolver{}
			recorder := &recordingResolverBuilder{
				scheme:         directPathScheme,
				returnResolver: wantRes,
				buildErr:       tc.buildErr,
			}
			observer := &interconnectMetricsResolver{Builder: recorder}
			recorder.observer = observer

			target := resolver.Target{URL: *u}
			wantCC := &noopResolverClientConn{}
			wantOpts := resolver.BuildOptions{Authority: "storage-direct.googleapis.com"}
			gotRes, gotErr := observer.Build(target, wantCC, wantOpts)

			if !errors.Is(gotErr, tc.buildErr) {
				t.Errorf("observer.Build(%q) err = %v, want %v", tc.rawTarget, gotErr, tc.buildErr)
			}
			if gotRes != wantRes {
				t.Errorf("observer.Build(%q) resolver = %v, want %v", tc.rawTarget, gotRes, wantRes)
			}
			if recorder.calls != 1 {
				t.Errorf("observer.Build(%q) delegate calls = %d, want 1", tc.rawTarget, recorder.calls)
			}
			if recorder.lastTarget.URL.String() != target.URL.String() {
				t.Errorf("observer.Build(%q) delegate target = %q, want %q", tc.rawTarget, recorder.lastTarget.URL.String(), target.URL.String())
			}
			if recorder.lastCC != wantCC {
				t.Errorf("observer.Build(%q) delegate cc = %v, want %v", tc.rawTarget, recorder.lastCC, wantCC)
			}
			if recorder.lastOpts.Authority != wantOpts.Authority {
				t.Errorf("observer.Build(%q) delegate authority = %q, want %q", tc.rawTarget, recorder.lastOpts.Authority, wantOpts.Authority)
			}

			// Publishing an empty string would incorrectly suppress DNS on fallback.
			if diff := cmp.Diff(tc.wantObserved, recorder.observedDuringCall); diff != "" {
				t.Errorf("observer.Build(%q) host during delegation (-want +got):\n%s", tc.rawTarget, diff)
			}
			if diff := cmp.Diff(tc.wantObserved, observer.observed.Load()); diff != "" {
				t.Errorf("observer.Build(%q) host after delegation (-want +got):\n%s", tc.rawTarget, diff)
			}

			// A second Build call (e.g. idle exit) keeps the first published host.
			if tc.wantObserved != nil {
				secondURL, err := url.Parse("google-c2p:///other-direct.googleapis.com?force-xds")
				if err != nil {
					t.Fatalf("url.Parse(rebuild target) failed: %v", err)
				}
				_, _ = observer.Build(resolver.Target{URL: *secondURL}, nil, wantOpts)
				if p := observer.observed.Load(); p == nil || *p != *tc.wantObserved {
					t.Errorf("observer.Build(%q) after rebuild: observed = %s, want %q", tc.rawTarget, formatStringPtr(p), *tc.wantObserved)
				}
			}
		})
	}
}

// Exercise both helpers directly so the client's early return cannot mask a
// missing guard. Any single instrument should enable the metrics dialer.
func TestGRPCNetworkMetricsDialOptions_Instruments(t *testing.T) {
	clearInterconnectMetricsTestEnv(t)
	cm, _ := newTestMetrics(t, true)
	for _, tc := range []struct {
		name       string
		metrics    *clientMetrics
		wantDialer bool
	}{
		{name: "nil"},
		{name: "empty", metrics: &clientMetrics{}},
		{name: "dns", metrics: &clientMetrics{dnsLookupDuration: cm.dnsLookupDuration}, wantDialer: true},
		{name: "tcp", metrics: &clientMetrics{tcpConnectDuration: cm.tcpConnectDuration}, wantDialer: true},
		{name: "tls", metrics: &clientMetrics{tlsHandshakeDuration: cm.tlsHandshakeDuration}, wantDialer: true},
		{name: "io", metrics: &clientMetrics{networkIO: cm.networkIO}, wantDialer: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const host = "storage.googleapis.com"
			early, late := grpcNetworkMetricsDialOptions(host, tc.metrics, nil, manual.NewBuilderWithScheme(directPathScheme))
			raw, hasDialer := grpcNetworkMetricsRawDialOptionsWithTarget(host, tc.metrics, nil, nil)
			if !tc.wantDialer {
				if early != nil || late != nil {
					t.Errorf("grpcNetworkMetricsDialOptions() = (%v, %v), want (nil, nil)", early, late)
				}
				if raw != nil || hasDialer {
					t.Errorf("grpcNetworkMetricsRawDialOptionsWithTarget() = (%v, %t), want (nil, false)", raw, hasDialer)
				}
				return
			}
			if len(early) != 2 || late == nil {
				t.Errorf("grpcNetworkMetricsDialOptions() returned %d early options, hasResolver = %t, want 2, true", len(early), late != nil)
			}
			if len(raw) != 2 || !hasDialer {
				t.Errorf("grpcNetworkMetricsRawDialOptionsWithTarget() returned %d options, hasDialer = %t, want 2, true", len(raw), hasDialer)
			}
		})
	}
}

// TestApplyGRPCNetworkMetricsOptions verifies added option counts and
// prepend/append placement across Interconnect eligibility, pool-size, proxy,
// nil-builder, and AuthorityOverrider combinations.
func TestApplyGRPCNetworkMetricsOptions(t *testing.T) {
	clearInterconnectMetricsTestEnv(t)
	debugCM, _ := newTestMetrics(t, true)
	standardCM, _ := newTestMetrics(t, false)
	validBuilder := &recordingResolverBuilder{scheme: directPathScheme, returnResolver: noopResolver{}}
	overrideBuilder := authorityOverridingBuilder{Builder: validBuilder}
	dummyConn, err := grpc.NewClient("passthrough:///127.0.0.1:1", grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("grpc.NewClient() failed: %v", err)
	}
	t.Cleanup(func() { _ = dummyConn.Close() })

	// The stats handler and dialer precede caller options. A proxy leaves only
	// the handler. The optional resolver must follow all caller options.
	tests := []struct {
		name      string
		env       map[string]string
		opts      []option.ClientOption
		metrics   *clientMetrics
		builder   resolver.Builder
		wantEarly int
		wantLate  bool
	}{
		{
			name:      "plain_no_interconnect",
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
		},
		{
			name:      "interconnect_option",
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect()},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
			wantLate:  true,
		},
		{
			name:      "directpath_disable_env_true_skips_observer",
			env:       map[string]string{directPathDisableEnvVar: "true"},
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect()},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
		},
		{
			name:      "ic_universe_option_non_gdu_skips_observer",
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect(), option.WithUniverseDomain("example.com")},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
		},
		{
			name:      "ic_universe_env_non_gdu_skips_observer",
			env:       map[string]string{universeDomainEnvVar: "example.com"},
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect()},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
		},
		{
			name:      "ic_universe_option_gdu_overrides_non_gdu_env",
			env:       map[string]string{universeDomainEnvVar: "example.com"},
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect(), option.WithUniverseDomain(defaultUniverseDomain)},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
			wantLate:  true,
		},
		{
			name:      "ic_without_authentication_skips_observer",
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect(), option.WithoutAuthentication()},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
		},
		{
			name:      "ic_with_api_key_skips_observer",
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect(), option.WithAPIKey("test-key")},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
		},
		{
			name:      "explicit_c2p_uppercase_force_xds_skips_observer",
			opts:      []option.ClientOption{option.WithEndpoint("google-c2p:///storage.googleapis.com?FORCE-XDS")},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
		},
		{
			name:      "ic_directpath_disabled_by_option_skips_observer",
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect(), internaloption.EnableDirectPath(false)},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
		},
		{
			name:      "ic_custom_host_unix_scheme_skips_observer",
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect(), option.WithEndpoint("unix:///tmp/storage.sock")},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
		},
		{
			name:      "ic_pool_size_0",
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect(), option.WithGRPCConnectionPool(0)},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
			wantLate:  true,
		},
		{
			name:      "ic_pool_size_2_excluded",
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect(), option.WithGRPCConnectionPool(2)},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
		},
		{
			name:      "ic_pool_size_negative_excluded",
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect(), option.WithGRPCConnectionPool(-1)},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
		},
		{
			name:      "ic_custom_grpc_conn_skips_observer",
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect(), option.WithGRPCConn(dummyConn)},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
		},
		{
			name:      "standard_metrics_only_adds_none",
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect()},
			metrics:   standardCM,
			builder:   validBuilder,
			wantEarly: 0,
		},
		{
			name:      "nil_metrics_adds_none",
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect()},
			metrics:   nil,
			builder:   validBuilder,
			wantEarly: 0,
		},
		{
			name: "https_proxy_matches_configured_host_skips_dialer_and_observer",
			env: map[string]string{
				"HTTPS_PROXY": "http://proxy.example.com:8080",
				"NO_PROXY":    "storage-direct.googleapis.com",
			},
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect()},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 1,
		},
		{
			name: "https_proxy_no_proxy_matches_configured_host",
			env: map[string]string{
				"HTTPS_PROXY": "http://proxy.example.com:8080",
				"NO_PROXY":    "storage.googleapis.com",
			},
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect()},
			metrics:   debugCM,
			builder:   validBuilder,
			wantEarly: 2,
			wantLate:  true,
		},
		{
			name:      "nil_c2p_builder_disable_grpc_modules",
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect()},
			metrics:   debugCM,
			builder:   nil,
			wantEarly: 2,
		},
		{
			name:      "authority_overrider_builder_skipped",
			opts:      []option.ClientOption{experimental.WithDirectPathXdsOverInterconnect()},
			metrics:   debugCM,
			builder:   overrideBuilder,
			wantEarly: 2,
		},
	}

	sentinel := option.WithUserAgent("storage-test-sentinel")
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			in := append(defaultGRPCOptions(), tc.opts...)
			in = append(in, sentinel)
			got := applyGRPCNetworkMetricsOptions(in, tc.metrics, nil, func() resolver.Builder { return tc.builder })

			wantAdded := tc.wantEarly
			if tc.wantLate {
				wantAdded++
			}
			if added := len(got) - len(in); added != wantAdded {
				t.Fatalf("applyGRPCNetworkMetricsOptions(%s) added %d options, want %d", tc.name, added, wantAdded)
			}
			// Verify exact placement: early options precede caller options, and
			// the late observer option (when present) follows the sentinel.
			sentinelIdx := tc.wantEarly + len(in) - 1
			if got[sentinelIdx] != sentinel {
				t.Errorf("applyGRPCNetworkMetricsOptions(%s) sentinel at index %d = %v, want %v", tc.name, sentinelIdx, got[sentinelIdx], sentinel)
			}
		})
	}
}

// TestGRPCNetworkMetricsOptionOrder verifies that applyGRPCNetworkMetricsOptions
// preserves caller precedence for custom google-c2p resolvers, custom dialers,
// and custom authorities.
func TestGRPCNetworkMetricsOptionOrder(t *testing.T) {
	const (
		configured = "storage.googleapis.com"
		direct     = "storage-direct.googleapis.com"
	)

	addr, tlsCfg := startTestTLSGRPCServer(t, direct, "custom.authority.example")
	metadataAddr := startTestMetadataServer(t)

	t.Run("caller_c2p_resolver_wins", func(t *testing.T) {
		clearInterconnectMetricsTestEnv(t)
		t.Setenv("GCE_METADATA_HOST", metadataAddr)

		// The observer wraps defaultRecorder; the caller supplies callerResolver
		// via option.WithGRPCDialOption(grpc.WithResolvers). Because grpc-go
		// selects the first matching local resolver, callerResolver must win and
		// defaultRecorder must not be called.
		defaultRecorder := &recordingResolverBuilder{scheme: directPathScheme, returnResolver: noopResolver{}}
		setDefaultC2PResolverBuilderForTest(t, func() resolver.Builder { return defaultRecorder })

		callerResolver := manual.NewBuilderWithScheme(directPathScheme)
		callerResolver.InitialState(resolver.State{Addresses: []resolver.Address{{Addr: addr}}})
		var callerBuilt atomic.Bool
		callerResolver.BuildCallback = func(resolver.Target, resolver.ClientConn, resolver.BuildOptions) {
			callerBuilt.Store(true)
		}

		clientTLS := tlsCfg.Clone()
		clientTLS.ServerName = direct
		bundle := &testTLSBundle{tc: credentials.NewTLS(clientTLS)}
		mp, mr := newTestManualMeterProvider(t)

		c, err := newGRPCStorageClient(t.Context(), withClientOptions(
			option.WithTokenSource(oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "test-token"})),
			experimental.WithDirectPathXdsOverInterconnect(),
			experimental.WithOtelDebugMetrics(),
			experimental.WithMeterProvider(mp),
			&withoutResourceDetection{},
			option.WithGRPCDialOption(grpc.WithResolvers(callerResolver)),
			option.WithGRPCDialOption(grpc.WithCredentialsBundle(bundle)),
		))
		if err != nil {
			t.Fatalf("newGRPCStorageClient() failed: %v", err)
		}
		defer c.Close()

		callCtx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		_, _ = c.GetBucket(callCtx, "test-bucket", nil)

		if !callerBuilt.Load() {
			t.Errorf("newGRPCStorageClient(WithResolvers): caller google-c2p resolver built = false, want true")
		}
		defaultRecorder.mu.Lock()
		defaultCalls := defaultRecorder.calls
		defaultRecorder.mu.Unlock()
		if defaultCalls != 0 {
			t.Errorf("newGRPCStorageClient(WithResolvers): observer google-c2p resolver calls = %d, want 0", defaultCalls)
		}
		if err := validateNetworkMetricServerAddresses(collectMetrics(t, mr), []string{"gcp.storage.client.network.tcp.connect.duration"}, []string{configured}); err != nil {
			t.Errorf("newGRPCStorageClient(WithResolvers): %v", err)
		}
	})

	t.Run("caller_dialer_wins_with_interconnect", func(t *testing.T) {
		clearInterconnectMetricsTestEnv(t)
		t.Setenv("GCE_METADATA_HOST", metadataAddr)

		manualC2P := manual.NewBuilderWithScheme(directPathScheme)
		manualC2P.InitialState(resolver.State{Addresses: []resolver.Address{{Addr: addr}}})
		setDefaultC2PResolverBuilderForTest(t, func() resolver.Builder { return manualC2P })

		var callerDialed atomic.Bool
		callerDialer := func(ctx context.Context, _ string) (net.Conn, error) {
			callerDialed.Store(true)
			var d net.Dialer
			return d.DialContext(ctx, "tcp", addr)
		}

		clientTLS := tlsCfg.Clone()
		clientTLS.ServerName = direct
		bundle := &testTLSBundle{tc: credentials.NewTLS(clientTLS)}
		mp, mr := newTestManualMeterProvider(t)

		c, err := newGRPCStorageClient(t.Context(), withClientOptions(
			option.WithTokenSource(oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "test-token"})),
			experimental.WithDirectPathXdsOverInterconnect(),
			experimental.WithOtelDebugMetrics(),
			experimental.WithMeterProvider(mp),
			&withoutResourceDetection{},
			option.WithGRPCDialOption(grpc.WithContextDialer(callerDialer)),
			option.WithGRPCDialOption(grpc.WithCredentialsBundle(bundle)),
		))
		if err != nil {
			t.Fatalf("newGRPCStorageClient() failed: %v", err)
		}
		defer c.Close()

		callCtx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		_, _ = c.GetBucket(callCtx, "test-bucket", nil)

		if !callerDialed.Load() {
			t.Errorf("newGRPCStorageClient(WithContextDialer): caller dialer invoked = false, want true")
		}
		got := collectMetrics(t, mr)
		if _, ok := got["gcp.storage.client.network.tcp.connect.duration"]; ok {
			t.Errorf("newGRPCStorageClient(WithContextDialer): recorded tcp.connect.duration = true, want false")
		}
	})

	t.Run("caller_authority_preserved", func(t *testing.T) {
		clearInterconnectMetricsTestEnv(t)
		t.Setenv("GCE_METADATA_HOST", metadataAddr)

		const customAuthority = "custom.authority.example"
		manualC2P := manual.NewBuilderWithScheme(directPathScheme)
		manualC2P.InitialState(resolver.State{Addresses: []resolver.Address{{Addr: addr}}})
		var seenAuthority atomic.Pointer[string]
		manualC2P.BuildCallback = func(_ resolver.Target, _ resolver.ClientConn, opts resolver.BuildOptions) {
			a := opts.Authority
			seenAuthority.Store(&a)
		}
		setDefaultC2PResolverBuilderForTest(t, func() resolver.Builder { return manualC2P })

		bundle := &testTLSBundle{tc: credentials.NewTLS(tlsCfg.Clone())}
		mp, mr := newTestManualMeterProvider(t)

		c, err := newGRPCStorageClient(t.Context(), withClientOptions(
			option.WithTokenSource(oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "test-token"})),
			experimental.WithDirectPathXdsOverInterconnect(),
			experimental.WithOtelDebugMetrics(),
			experimental.WithMeterProvider(mp),
			&withoutResourceDetection{},
			option.WithGRPCDialOption(grpc.WithAuthority(customAuthority)),
			option.WithGRPCDialOption(grpc.WithCredentialsBundle(bundle)),
		))
		if err != nil {
			t.Fatalf("newGRPCStorageClient() failed: %v", err)
		}
		defer c.Close()

		callCtx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		_, _ = c.GetBucket(callCtx, "test-bucket", nil)

		if p := seenAuthority.Load(); p == nil || *p != customAuthority {
			t.Errorf("newGRPCStorageClient(WithAuthority(%q)): resolver BuildOptions.Authority = %s, want %q", customAuthority, formatStringPtr(p), customAuthority)
		}
		if err := validateNetworkMetricServerAddresses(collectMetrics(t, mr), []string{"gcp.storage.client.network.tcp.connect.duration"}, []string{direct}); err != nil {
			t.Errorf("newGRPCStorageClient(WithAuthority(%q)): %v", customAuthority, err)
		}
	})
}
