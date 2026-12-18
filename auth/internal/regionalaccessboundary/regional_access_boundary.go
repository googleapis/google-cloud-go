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

package regionalaccessboundary

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/auth"
	"cloud.google.com/go/auth/internal"
	"cloud.google.com/go/auth/internal/retry"
	"cloud.google.com/go/compute/metadata"
	"github.com/googleapis/gax-go/v2/internallog"
)

// ProviderKey is the key to fetch the DataProvider from Token Metadata.
const ProviderKey = "regionalaccessboundary.ProviderKey"

const (
	// serviceAccountAllowedLocationsEndpoint is the URL for fetching allowed locations for a given service account email.
	serviceAccountAllowedLocationsEndpoint = "https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/%s/allowedLocations"

	// cacheTTL is the duration cached RAB data remains valid before hard expiry.
	cacheTTL = 6 * time.Hour
	// cacheSoftExpiry is the threshold before hard expiry where a background refresh is triggered.
	cacheSoftExpiry = 1 * time.Hour
	// baseCooldownDuration is the initial delay after a failed background fetch.
	baseCooldownDuration = 15 * time.Minute
	// fetchTimeout is the maximum duration for a background RAB lookup and its retries.
	fetchTimeout = 1 * time.Minute
)

var (
	// retryOptions configures the retry behavior for Regional Access Boundary lookups.
	retryOptions = &retry.Options{
		Initial:     1 * time.Second,
		Max:         60 * time.Second,
		Multiplier:  2.0,
		MaxAttempts: 6,
	}

	// ErrSkipRegionalAccessBoundary indicates that the Regional Access Boundary lookup
	// should be permanently skipped for this instance or credential.
	ErrSkipRegionalAccessBoundary = errors.New("regionalaccessboundary: skip lookup")

	// serviceAccountEmailRegexp matches Google service account emails. GCE
	// identities that do not match (for example GKE workload identity pools
	// or non-service-account principals) skip the lookup.
	serviceAccountEmailRegexp = regexp.MustCompile(`(?i)^[a-z0-9._+-]+@(?:[a-z0-9](?:[a-z0-9-]*[a-z0-9])?\.)+gserviceaccount\.com$`)
)

// IsEnabled reports whether the Regional Access Boundary feature is enabled
// via the GOOGLE_AUTH_TRUST_BOUNDARY_ENABLED environment variable.
//
// If the environment variable is not set or empty, it is considered false.
// Case-insensitive "true" and "1" are considered true; all other values are false.
func IsEnabled() bool {
	val := strings.ToLower(os.Getenv("GOOGLE_AUTH_TRUST_BOUNDARY_ENABLED"))
	return val == "true" || val == "1"
}

// ConfigProvider provides specific configuration for Regional Access Boundary lookups.
type ConfigProvider interface {
	// GetRegionalAccessBoundaryEndpoint returns the endpoint URL for the Regional Access Boundary lookup.
	// It returns ErrSkipRegionalAccessBoundary (or an error wrapping it) when lookups should be permanently skipped.
	GetRegionalAccessBoundaryEndpoint(ctx context.Context) (url string, err error)
	// GetUniverseDomain returns the universe domain associated with the credential.
	// It may return an error if the universe domain cannot be determined.
	GetUniverseDomain(ctx context.Context) (string, error)
}

// AllowedLocationsResponse is the structure of the response from the Regional Access Boundary API.
type AllowedLocationsResponse struct {
	// Locations is the list of allowed locations.
	Locations []string `json:"locations"`
	// EncodedLocations is the encoded representation of the allowed locations.
	EncodedLocations string `json:"encodedLocations"`
}

// fetchRegionalAccessBoundaryData fetches the Regional Access Boundary data from the API.
func fetchRegionalAccessBoundaryData(ctx context.Context, client *http.Client, url string, token *auth.Token, logger *slog.Logger) (*internal.RegionalAccessBoundaryData, error) {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if client == nil {
		return nil, errors.New("regionalaccessboundary: HTTP client is required")
	}

	if url == "" {
		return nil, errors.New("regionalaccessboundary: URL cannot be empty")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("regionalaccessboundary: failed to create Regional Access Boundary request: %w", err)
	}

	if token == nil || token.Value == "" {
		return nil, errors.New("regionalaccessboundary: access token required for lookup API authentication")
	}
	typ := token.Type
	if typ == "" {
		typ = internal.TokenTypeBearer
	}
	req.Header.Set("Authorization", typ+" "+token.Value)
	logger.DebugContext(ctx, "Regional Access Boundary request", "request", internallog.HTTPRequest(req, nil))

	retryer := retry.NewWithOptions(retryOptions)
	startTime := time.Now()
	var response *http.Response
	for {
		response, err = client.Do(req)

		var statusCode int
		if response != nil {
			statusCode = response.StatusCode
		}
		pause, shouldRetry := retryer.Retry(statusCode, err)

		// Enforce a maximum 1 minute retry window for specific server errors,
		// and stop retrying if the next backoff pause would exceed ctx's deadline.
		if shouldRetry {
			if (statusCode == 500 || statusCode == 502 || statusCode == 503 || statusCode == 504) &&
				time.Since(startTime)+pause > fetchTimeout {
				shouldRetry = false
			} else if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= pause {
				shouldRetry = false
			}
		}

		if !shouldRetry {
			break
		}

		if response != nil {
			// Drain and close the body to reuse the connection
			io.Copy(io.Discard, response.Body)
			response.Body.Close()
		}

		if err := retry.Sleep(ctx, pause); err != nil {
			return nil, err
		}
	}

	if err != nil {
		return nil, fmt.Errorf("regionalaccessboundary: failed to fetch Regional Access Boundary: %w", err)
	}
	defer response.Body.Close()

	body, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, fmt.Errorf("regionalaccessboundary: failed to read Regional Access Boundary response: %w", err)
	}

	logger.DebugContext(ctx, "Regional Access Boundary response", "response", internallog.HTTPResponse(response, body))

	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("regionalaccessboundary: Regional Access Boundary request failed with status: %s, body: %s", response.Status, string(body))
	}

	apiResponse := AllowedLocationsResponse{}
	if err := json.Unmarshal(body, &apiResponse); err != nil {
		return nil, fmt.Errorf("regionalaccessboundary: failed to unmarshal Regional Access Boundary response: %w", err)
	}

	if apiResponse.EncodedLocations == "" {
		return nil, errors.New("regionalaccessboundary: invalid API response: encodedLocations is empty")
	}

	return internal.NewRegionalAccessBoundaryData(apiResponse.Locations, apiResponse.EncodedLocations), nil
}

// DataProvider fetches and caches Regional Access Boundary Data.
// It implements the auth.TokenProvider interface and uses a ConfigProvider
// to get type-specific details for the lookup.
type DataProvider struct {
	client         *http.Client
	configProvider ConfigProvider
	logger         *slog.Logger
	base           auth.TokenProvider

	mu               sync.RWMutex
	data             *internal.RegionalAccessBoundaryData
	dataExpiry       time.Time
	isFetching       bool
	cooldownExpiry   time.Time
	cooldownDuration time.Duration // tracks the current cooldown duration for exponential backoff
	skipLookup       bool          // permanently skips RAB lookup if the identity or universe domain is unsupported
}

// NewProvider wraps the provided base [auth.TokenProvider] and returns a new
// provider that fetches and caches the Regional Access Boundary data. It uses
// the provided HTTP client and configProvider.
func NewProvider(client *http.Client, configProvider ConfigProvider, logger *slog.Logger, base auth.TokenProvider) (*DataProvider, error) {
	if client == nil {
		return nil, errors.New("regionalaccessboundary: HTTP client cannot be nil for DataProvider")
	}
	if configProvider == nil {
		return nil, errors.New("regionalaccessboundary: ConfigProvider cannot be nil for DataProvider")
	}
	p := &DataProvider{
		client:           client,
		configProvider:   configProvider,
		logger:           internallog.New(logger),
		base:             base,
		cooldownDuration: baseCooldownDuration,
	}
	return p, nil
}

// Token retrieves a token from the base provider and injects the DataProvider
// instance into its metadata.
func (p *DataProvider) Token(ctx context.Context) (*auth.Token, error) {
	token, err := p.base.Token(ctx)
	if err != nil {
		return nil, err
	}

	// Clone the token and its metadata to avoid mutating shared/cached state.
	newToken := *token
	newToken.Metadata = maps.Clone(token.Metadata)
	if newToken.Metadata == nil {
		newToken.Metadata = make(map[string]interface{})
	}
	newToken.Metadata[ProviderKey] = p

	return &newToken, nil
}

// skipHosts are IAM, STS, and OAuth2 endpoints that do not require RAB headers.
var skipHosts = map[string]bool{
	"iam.googleapis.com":                 true,
	"iam.mtls.googleapis.com":            true,
	"iamcredentials.googleapis.com":      true,
	"iamcredentials.mtls.googleapis.com": true,
	"oauth2.googleapis.com":              true,
	"oauth2.mtls.googleapis.com":         true,
	"sts.googleapis.com":                 true,
	"sts.mtls.googleapis.com":            true,
}

// regionalDomains are the domains of regional endpoints, which do not require
// RAB headers. A host matches if it equals the domain or is a subdomain of it.
var regionalDomains = []string{
	"rep.googleapis.com",
	"rep.sandbox.googleapis.com",
	"rep.mtls.googleapis.com",
	"rep.mtls.sandbox.googleapis.com",
}

// shouldSkipHost reports whether requests to host should skip RAB lookup and header injection.
// The comparison is case-insensitive and ignores a trailing dot.
func shouldSkipHost(host string) bool {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if skipHosts[host] {
		return true
	}
	for _, d := range regionalDomains {
		if host == d || strings.HasSuffix(host, "."+d) {
			return true
		}
	}
	return false
}

// GetHeaderValue immediately returns a valid header if it's cached, or kicks off a background fetch
// if it is unpopulated or expired.
func (p *DataProvider) GetHeaderValue(_ context.Context, reqURL string, accessToken *auth.Token) string {
	p.mu.RLock()
	skip := p.skipLookup
	data := p.data
	dataExpiry := p.dataExpiry
	p.mu.RUnlock()

	if skip {
		return ""
	}

	if !strings.Contains(reqURL, "://") {
		reqURL = "https://" + reqURL
	}
	if u, err := url.Parse(reqURL); err == nil {
		host := u.Host
		if u.Scheme != "http" && u.Scheme != "https" && strings.HasPrefix(u.Path, "/") {
			host = strings.TrimPrefix(u.Path, "/")
		}
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		if shouldSkipHost(host) {
			return ""
		}
	}

	now := time.Now()
	if data != nil && now.Before(dataExpiry) {
		val, _ := data.RegionalAccessBoundaryHeader()

		// Soft Expiry: if the cached data is within the soft expiration window,
		// initiate a non-blocking background refresh to proactively fetch new data
		// while continuing to serve the current valid cache block.
		if now.After(dataExpiry.Add(-cacheSoftExpiry)) {
			p.mu.Lock()
			if p.skipLookup {
				p.mu.Unlock()
				return ""
			}
			now = time.Now()
			if !p.isFetching && now.After(p.cooldownExpiry) &&
				(p.data == nil || now.After(p.dataExpiry.Add(-cacheSoftExpiry))) {
				p.isFetching = true
				go p.fetchAsync(context.Background(), accessToken)
			}
			p.mu.Unlock()
		}

		return val
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	if p.skipLookup {
		return ""
	}
	now = time.Now()
	if p.data != nil && now.Before(p.dataExpiry) {
		val, _ := p.data.RegionalAccessBoundaryHeader()
		if now.After(p.dataExpiry.Add(-cacheSoftExpiry)) && !p.isFetching && now.After(p.cooldownExpiry) {
			p.isFetching = true
			go p.fetchAsync(context.Background(), accessToken)
		}
		return val
	}

	// Skip lookup if in cooldown or another process is already fetching.
	if p.isFetching || now.Before(p.cooldownExpiry) {
		return ""
	}

	// Start async RAB lookup and return empty header.
	p.isFetching = true
	go p.fetchAsync(context.Background(), accessToken)
	return ""
}

// fetchAsync performs the background lookup for Regional Access Boundary data.
// It updates the provider's state based on the result (success or failure).
func (p *DataProvider) fetchAsync(ctx context.Context, accessToken *auth.Token) {
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()

	defer func() {
		p.mu.Lock()
		p.isFetching = false
		p.mu.Unlock()
	}()

	// Only call the lookup endpoint when the credential is confirmed to belong
	// to the default universe. Sending the token from another universe to the
	// googleapis.com lookup endpoint would leak it.
	uniDomain, err := p.configProvider.GetUniverseDomain(ctx)
	if err != nil {
		p.logger.DebugContext(ctx, "regionalaccessboundary: error getting universe domain", "error", err)
		p.handleFetchFailure()
		return
	}
	if uniDomain != internal.DefaultUniverseDomain {
		p.logger.DebugContext(ctx, "regionalaccessboundary: RAB lookup is skipped for non-default universe domain", "universe_domain", uniDomain)
		p.mu.Lock()
		p.skipLookup = true
		p.mu.Unlock()
		return
	}

	url, err := p.configProvider.GetRegionalAccessBoundaryEndpoint(ctx)
	if errors.Is(err, ErrSkipRegionalAccessBoundary) {
		// If the compute environment or identity does not support Regional Access Boundary
		// lookups, permanently disable subsequent attempts to avoid redundant retries.
		p.mu.Lock()
		p.skipLookup = true
		p.mu.Unlock()
		return
	}
	if err != nil {
		p.logger.DebugContext(ctx, "regionalaccessboundary: error getting the lookup endpoint", "error", err)
		p.handleFetchFailure()
		return
	}

	newData, fetchErr := fetchRegionalAccessBoundaryData(ctx, p.client, url, accessToken, p.logger)

	if fetchErr != nil {
		p.logger.DebugContext(ctx, "regionalaccessboundary: async fetch failed", "error", fetchErr)
		p.handleFetchFailure()
		return
	}

	p.handleFetchSuccess(newData)
}

// handleFetchSuccess updates the cache with new data and clears any existing cooldown.
func (p *DataProvider) handleFetchSuccess(newData *internal.RegionalAccessBoundaryData) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.data = newData
	p.dataExpiry = time.Now().Add(cacheTTL)
	p.cooldownExpiry = time.Time{}
	p.cooldownDuration = baseCooldownDuration
}

// handleFetchFailure triggers the cooldown period using exponential backoff.
func (p *DataProvider) handleFetchFailure() {
	p.mu.Lock()
	defer p.mu.Unlock()

	// Add random bounded jitter (between half of the base and the full base) to prevent thundering herds
	jitter := p.cooldownDuration/2 + time.Duration(rand.Int63n(int64(p.cooldownDuration/2)))
	p.cooldownExpiry = time.Now().Add(jitter)

	// Exponential backoff for the NEXT attempt, up to cacheTTL max (6 hours)
	nextCooldown := p.cooldownDuration * 2
	if nextCooldown > cacheTTL {
		nextCooldown = cacheTTL
	}
	p.cooldownDuration = nextCooldown
}

// serviceAccountConfig holds configuration for SA Regional Access Boundary lookups.
// It implements the ConfigProvider interface.
type serviceAccountConfig struct {
	ServiceAccountEmail string
	UniverseDomain      string
}

// NewServiceAccountConfigProvider creates a new config for service accounts.
func NewServiceAccountConfigProvider(saEmail, universeDomain string) ConfigProvider {
	return &serviceAccountConfig{
		ServiceAccountEmail: saEmail,
		UniverseDomain:      universeDomain,
	}
}

// GetRegionalAccessBoundaryEndpoint returns the formatted URL for fetching allowed locations
// for the configured service account. It returns an error wrapping ErrSkipRegionalAccessBoundary
// if the service account email is empty.
func (sac *serviceAccountConfig) GetRegionalAccessBoundaryEndpoint(ctx context.Context) (url string, err error) {
	if sac.ServiceAccountEmail == "" {
		return "", fmt.Errorf("%w: service account email cannot be empty for config", ErrSkipRegionalAccessBoundary)
	}
	return fmt.Sprintf(serviceAccountAllowedLocationsEndpoint, sac.ServiceAccountEmail), nil
}

// GetUniverseDomain returns the configured universe domain, defaulting to
// [internal.DefaultUniverseDomain] if not explicitly set.
func (sac *serviceAccountConfig) GetUniverseDomain(ctx context.Context) (string, error) {
	if sac.UniverseDomain == "" {
		return internal.DefaultUniverseDomain, nil
	}
	return sac.UniverseDomain, nil
}

// GCEConfigProvider implements ConfigProvider for GCE environments.
// It lazily fetches and caches the necessary service account email metadata.
type GCEConfigProvider struct {
	// universeDomainProvider provides the universe domain and underlying metadata client.
	universeDomainProvider *internal.ComputeUniverseDomainProvider
	logger                 *slog.Logger

	// Caching for service account email and permanent skip state.
	saMu       sync.Mutex
	saEmail    string
	skipLookup bool
}

// NewGCEConfigProvider creates a new GCEConfigProvider
// which uses the provided gceUDP to interact with the GCE metadata server.
func NewGCEConfigProvider(gceUDP *internal.ComputeUniverseDomainProvider, logger *slog.Logger) *GCEConfigProvider {
	// The validity of gceUDP and its internal MetadataClient will be checked
	// within the GetRegionalAccessBoundaryEndpoint and GetUniverseDomain methods.
	return &GCEConfigProvider{
		universeDomainProvider: gceUDP,
		logger:                 internallog.New(logger),
	}
}

func (g *GCEConfigProvider) fetchSA(ctx context.Context) (string, error) {
	if g.universeDomainProvider == nil || g.universeDomainProvider.MetadataClient == nil {
		return "", errors.New("regionalaccessboundary: GCEConfigProvider not properly initialized (missing ComputeUniverseDomainProvider or MetadataClient)")
	}
	mdClient := g.universeDomainProvider.MetadataClient
	saEmail, err := mdClient.EmailWithContext(ctx, "default")
	if err != nil {
		var ndErr metadata.NotDefinedError
		if errors.As(err, &ndErr) {
			return "", ErrSkipRegionalAccessBoundary
		}
		return "", fmt.Errorf("regionalaccessboundary: GCE config: failed to get service account email: %w", err)
	}
	return saEmail, nil
}

func (g *GCEConfigProvider) recordSkipLookup() (cachedEmail string, alreadySkipped bool) {
	g.saMu.Lock()
	defer g.saMu.Unlock()
	if g.saEmail != "" {
		return g.saEmail, false
	}
	alreadySkipped = g.skipLookup
	g.skipLookup = true
	return "", alreadySkipped
}

// GetRegionalAccessBoundaryEndpoint constructs the Regional Access Boundary lookup URL for a GCE environment.
// It uses the cached service account email or skip state after the first call, returning
// ErrSkipRegionalAccessBoundary when the instance has no supported service account identity.
func (g *GCEConfigProvider) GetRegionalAccessBoundaryEndpoint(ctx context.Context) (string, error) {
	// Check if we already have a cached service account email.
	g.saMu.Lock()
	if g.skipLookup {
		g.saMu.Unlock()
		return "", ErrSkipRegionalAccessBoundary
	}
	if g.saEmail != "" {
		email := g.saEmail
		g.saMu.Unlock()
		return fmt.Sprintf(serviceAccountAllowedLocationsEndpoint, url.PathEscape(email)), nil
	}
	g.saMu.Unlock()

	// Fetch the email from the metadata server. We do not hold the lock
	// during this I/O operation to avoid blocking other goroutines.
	email, err := g.fetchSA(ctx)
	if err != nil {
		if errors.Is(err, ErrSkipRegionalAccessBoundary) {
			cachedEmail, alreadySkipped := g.recordSkipLookup()
			if cachedEmail != "" {
				return fmt.Sprintf(serviceAccountAllowedLocationsEndpoint, url.PathEscape(cachedEmail)), nil
			}
			if !alreadySkipped && g.logger != nil {
				g.logger.DebugContext(ctx, "regionalaccessboundary: RAB lookup is skipped for this instance: default service account email not defined")
			}
		}
		return "", err
	}
	email = strings.TrimSpace(email)

	if !serviceAccountEmailRegexp.MatchString(email) {
		// If the metadata server response is not a service account email (e.g.,
		// a GKE Workload Identity pool ID or principal), permanently skip RAB lookups.
		cachedEmail, alreadySkipped := g.recordSkipLookup()
		if cachedEmail != "" {
			return fmt.Sprintf(serviceAccountAllowedLocationsEndpoint, url.PathEscape(cachedEmail)), nil
		}
		if !alreadySkipped && g.logger != nil {
			g.logger.DebugContext(ctx, "regionalaccessboundary: RAB lookup is skipped for this instance", "metadata_email", email)
		}
		return "", ErrSkipRegionalAccessBoundary
	}

	// Cache the successful result.
	g.saMu.Lock()
	if g.skipLookup {
		g.saMu.Unlock()
		return "", ErrSkipRegionalAccessBoundary
	}
	if g.saEmail == "" {
		g.saEmail = email
	} else {
		email = g.saEmail
	}
	g.saMu.Unlock()

	return fmt.Sprintf(serviceAccountAllowedLocationsEndpoint, url.PathEscape(email)), nil
}

// GetUniverseDomain retrieves the universe domain from the GCE metadata server.
func (g *GCEConfigProvider) GetUniverseDomain(ctx context.Context) (string, error) {
	if g.universeDomainProvider == nil || g.universeDomainProvider.MetadataClient == nil {
		return "", errors.New("regionalaccessboundary: GCEConfigProvider not properly initialized (missing ComputeUniverseDomainProvider or MetadataClient)")
	}
	ud, err := g.universeDomainProvider.GetProperty(ctx)
	if err != nil {
		return "", fmt.Errorf("regionalaccessboundary: GCE config: failed to get universe domain: %w", err)
	}
	return ud, nil
}
