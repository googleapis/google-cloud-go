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

// Package accelerator exposes an in-process grpc.ClientConnInterface that
// translates Bigtable V2 RPCs into proto-native session vRPCs handled by
// internal/session.
//
// Channel is scoped to a GCP project (and optionally a pinned instance and
// appProfile). It owns one or more session.Client instances (keyed by
// (instance, appProfile)) and a session.TableCache, and dispatches each RPC by
// resolving a per-resource session.TableAPI through the cache. Table handles
// are kept warm for reuse and evicted on idle TTL, so a long-lived daemon
// reclaims idle resources' session pools instead of accumulating one per
// resource forever. Close tears down the cache (releasing cached handles'
// pools) and then all session.Client instances.
package accelerator

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"time"

	v2pb "cloud.google.com/go/bigtable/apiv2/bigtablepb"
	"cloud.google.com/go/bigtable/internal"
	"cloud.google.com/go/bigtable/internal/accelerator/adapters"
	metrics "cloud.google.com/go/bigtable/internal/metrics"
	btopt "cloud.google.com/go/bigtable/internal/option"
	"cloud.google.com/go/bigtable/internal/session"
	btransport "cloud.google.com/go/bigtable/internal/transport"
	"google.golang.org/api/option"
	"google.golang.org/api/option/internaloption"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	gmetadata "google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// Default data-plane dial parameters. These mirror the unexported
// bigtable.prodAddr / mtlsProdAddr / Scope / clientUserAgent constants; they
// are duplicated here (rather than imported) to keep the daemon from pulling
// in the full bigtable client package, matching how internal/session already
// duplicates its feature-flag metadata to avoid the same import cycle.
const (
	prodAddr     = "bigtable.UNIVERSE_DOMAIN:443"
	mtlsProdAddr = "bigtable.mtls.googleapis.com:443"
)

// DataScope is the default OAuth scope the channel dials with when the caller
// supplies no scope override. Exported so the daemon binary can resolve ADC
// once with the same effective scope the channel would, then hand the resolved
// credentials back via option.WithCredentials (avoiding a second ADC lookup).
const DataScope = "https://www.googleapis.com/auth/bigtable.data"

var userAgent = "go-acc/v" + internal.Version

// ComposeUserAgent joins a caller-supplied user-agent prefix with the daemon's
// own token. Cross-language clients (e.g. the Python SDK) pass their own client
// user agent so the service sees both the caller and the accelerator build, e.g.
// "python-bigtable/2.1.0 go-acc/v1.38.0". Tokens are space-separated
// per the HTTP/gRPC user-agent product-token convention. An empty or blank
// prefix yields the daemon token alone.
func ComposeUserAgent(prefix string) string {
	if prefix = strings.TrimSpace(prefix); prefix == "" {
		return userAgent
	}
	return prefix + " " + userAgent
}

// Ensure Channel implements grpc.ClientConnInterface.
var _ grpc.ClientConnInterface = (*Channel)(nil)

// newSessionClient constructs the session.Client a Channel dials on
// construction. It is a package-level seam that tests override to inject a
// mock; package-level state mutation is not parallel-safe.
var newSessionClient = func(
	ctx context.Context,
	project, instance, appProfile, clientName string,
	opts ...option.ClientOption,
) (session.Client, error) {
	// Verify credentials universe domain fail-closed before constructing any
	// metrics exporters, so in-process NewChannel callers on TPC VMs or with
	// TPC credentials cannot start background GDU monitoring exporters.
	creds, err := internaloption.AuthCreds(ctx, opts)
	if err != nil {
		return nil, err
	}
	if creds != nil {
		ud, err := creds.UniverseDomain(ctx)
		if err != nil {
			return nil, fmt.Errorf("accelerator: failed to resolve credentials universe domain: %w", err)
		}
		if ud != metrics.DefaultUniverseDomain {
			return nil, fmt.Errorf("accelerator: not supported for non-default universe domain %q", ud)
		}
	}

	// Phase 1 keeps built-in client-side metrics on: a nil MetricsProvider is
	// what metrics.NewFactory treats as the default Cloud Monitoring exporter.
	var metricsProvider metrics.MetricsProvider

	// Mirror bigtable.NewClientWithConfig: derive the on-wire feature flags
	// from the REAL metrics state rather than assuming it. metrics.NewFactory
	// reports Enabled=false when the provider disables metrics or built-in
	// setup fails (client-UID / exporter init), so the advertised
	// ClientSideMetricsEnabled matches what this client can actually emit.
	//
	// session.NewClient builds the live factory from the same provider below;
	// this instance exists only to read .Enabled, so shut it down immediately.
	// The accelerator has no separate classic data path that would use a second
	// factory, and leaving it running would double-export session's metrics.
	// The daemon's metrics exporters always use Application Default
	// Credentials: caller credentials are scoped to Bigtable data only.
	exporterOpts := metrics.WithoutCredentialOptions(opts...)
	factory, err := metrics.NewFactory(ctx, project, instance, appProfile, clientName, metricsProvider, exporterOpts...)
	if err != nil {
		return nil, err
	}
	metricsEnabled := factory.Enabled
	factory.Shutdown()

	// One FeatureFlags proto, from the same btransport source of truth the
	// classic client uses. session.NewClient reuses this single reference for
	// both the bigtable-features header and OpenSessionRequest.Flags, so the two
	// stay byte-identical (the server rejects OpenSession with INVALID_ARGUMENT
	// when they disagree).
	featureFlags := btransport.NewFeatureFlagsProto(btransport.FeatureFlagsInput{
		ClientSideMetricsEnabled: metricsEnabled,
		// Advertise direct access, matching the classic client's default
		// (isDirectAccessEnabled → !DisableDirectAccess, i.e. true).
		EnableDirectAccess: true,
	})

	return session.NewClient(ctx, project, instance, appProfile, clientName, metricsProvider, featureFlags, exporterOpts, opts...)
}

// clientKey identifies a distinct (project, instance, appProfile)
// session.Client within a Channel. project is part of the key because instance
// IDs are only unique within a project.
type clientKey struct {
	project    string
	instance   string
	appProfile string
}

// clientLoadState coordinates single-flight lazy client creation per clientKey.
type clientLoadState struct {
	ready chan struct{}
}

// Channel is an in-process grpc.ClientConnInterface backed by
// internal/session. It is optionally scoped to a GCP project, and within it to
// a pinned instance/appProfile. When project or instance is omitted at
// construction, Channel takes them from each incoming RPC's resource name and
// lazily creates and caches one session.Client per (project, instance,
// appProfile) observed.
//
// scopePrefix is "projects/<project>/instances/<instance>/" when instance is
// pinned, "projects/<project>/instances/" when project-scoped, or "" when no
// project is pinned, precomputed
// once at construction. The dispatch path validates that an incoming V2
// resource name targets this daemon's scope against it, then strips it to the
// instance ID and leaf ID(s) session.Client expects (see resourcename.go).
//
// sessionTables caches per-resource session.TableAPI handles keyed by the
// fully-qualified V2 resource name and effective app profile, so repeated RPCs
// to the same resource share one warm handle and idle resources' pools are
// reclaimed by its TTL sweeper.
type Channel struct {
	ctx        context.Context
	project    string
	instance   string
	appProfile string
	clientName string
	opts       []option.ClientOption

	scopePrefix   string
	sessionTables *session.TableCache

	mu            sync.RWMutex
	clients       map[clientKey]session.Client
	diverters     map[clientKey]*btransport.Diverter
	loading       map[clientKey]*clientLoadState
	closedClients map[clientKey]struct{}
	idle          idleTracker // lazily dialed clients only; see idle.go
	closed        bool
	closedCh      chan struct{}
	closeWG       sync.WaitGroup
	sweeperWG     sync.WaitGroup
}

// NewChannel constructs a Channel scoped to project, instance, and appProfile,
// each optional. When instance is provided at construction, the underlying
// session.Client is dialed eagerly; when instance is empty, session.Client
// instances are dialed lazily per (project, instance, appProfile) on incoming
// RPCs and closed via Close (below). An empty project accepts any project and
// requires an empty instance.
//
// clientName is stamped as the client_name attribute on exported client-side
// metrics. The daemon passes its composed user agent here (see ComposeUserAgent),
// e.g. "python-bigtable/2.1.0 go-acc/v1.38.0", so CSM attributes the metrics to
// both the calling client library and the daemon build; an empty string keeps
// the default "go-bigtable/<version>" token.
func NewChannel(
	ctx context.Context,
	project, instance, appProfile, clientName string,
	opts ...option.ClientOption,
) (*Channel, error) {
	if err := validateScope(project, instance); err != nil {
		return nil, err
	}
	if ud := metrics.ResolvedUniverseDomain(opts...); ud != metrics.DefaultUniverseDomain {
		return nil, fmt.Errorf("accelerator: not supported for non-default universe domain %q", ud)
	}
	if ep := resolvedEndpointOverride(opts...); ep != "" && !isAllowedAcceleratorEndpoint(ep) {
		return nil, fmt.Errorf("accelerator: not supported for non-GDU endpoint %q", ep)
	}

	// session.NewClient forwards opts straight to gtransport.Dial
	// without supplying a default endpoint, so without these the dial target
	// is empty ("received empty target in Build()"). Establish the standard
	// Bigtable data-plane endpoint, scope, and user agent first, then let the
	// caller's opts override. Mirrors bigtable.NewClient's use of
	// btopt.DefaultClientOptions, EnableNewAuthLibrary, and EnableJwtWithScope.
	defaultOpts, err := btopt.DefaultClientOptions(prodAddr, mtlsProdAddr, DataScope, userAgent)
	if err != nil {
		return nil, err
	}
	// DefaultClientOptions does not touch message sizes, and this dial does not
	// go through bigtable.NewClient, so without this the daemon would keep
	// gRPC's 4 MiB default receive limit — making the accelerated path reject
	// ReadRows responses the client it stands in for accepts.
	defaultOpts = append(defaultOpts, btopt.MessageSizeOptions()...)
	opts = append(defaultOpts, opts...)
	opts = append(opts, internaloption.EnableNewAuthLibrary(), internaloption.EnableJwtWithScope())

	ch := &Channel{
		ctx:           ctx,
		project:       project,
		instance:      instance,
		appProfile:    appProfile,
		clientName:    clientName,
		opts:          opts,
		scopePrefix:   scopePrefixFor(project, instance),
		sessionTables: session.NewTableCache(session.DefaultTableCacheTTL, session.DefaultTableCacheSweepInterval, nil /* time.Now */),
		clients:       make(map[clientKey]session.Client),
		diverters:     make(map[clientKey]*btransport.Diverter),
		loading:       make(map[clientKey]*clientLoadState),
		closedCh:      make(chan struct{}),
	}
	if instance != "" {
		sc, err := newSessionClient(ctx, project, instance, appProfile, clientName, opts...)
		if err != nil {
			ch.sessionTables.Close()
			return nil, err
		}
		key := clientKey{project: project, instance: instance, appProfile: appProfile}
		d := btransport.NewDiverter()
		sc.AddSessionDiversionListener(d.ApplySessionClientConfiguration)
		ch.clients[key] = sc
		ch.diverters[key] = d
	}
	ttl, interval := clientIdleTTL, clientSweepInterval
	ch.sweeperWG.Add(1)
	go func() {
		defer ch.sweeperWG.Done()
		runSweeper(interval, ch.closedCh, func() { ch.evictIdleClients(ttl) })
	}()
	return ch, nil
}

// getOrCreateSessionClient returns the session.Client for (project, instanceID,
// appProfile), dialing and caching a new one if needed using per-key
// single-flight coordination so warm clients return immediately without waiting
// on cold dials.
func (c *Channel) getOrCreateSessionClient(ctx context.Context, project, instanceID, appProfile string) (session.Client, error) {
	sc, _, err := c.getOrCreateSessionClientAndDiverter(ctx, project, instanceID, appProfile)
	return sc, err
}

func (c *Channel) getOrCreateSessionClientAndDiverter(ctx context.Context, project, instanceID, appProfile string) (session.Client, *btransport.Diverter, error) {
	key := clientKey{project: project, instance: instanceID, appProfile: appProfile}
	c.mu.RLock()
	if c.closed {
		c.mu.RUnlock()
		return nil, nil, status.Error(codes.Unavailable, "accelerator: channel is closed")
	}
	if c.isClientClosedLocked(key) {
		c.mu.RUnlock()
		return nil, nil, status.Errorf(codes.Unimplemented, "accelerator: session disabled for instance %q app profile %q", instanceID, appProfile)
	}
	if sc, ok := c.clients[key]; ok {
		d := c.diverters[key]
		c.idle.touch(key)
		c.mu.RUnlock()
		return sc, d, nil
	}
	c.mu.RUnlock()

	for {
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return nil, nil, status.Error(codes.Unavailable, "accelerator: channel is closed")
		}
		if c.isClientClosedLocked(key) {
			c.mu.Unlock()
			return nil, nil, status.Errorf(codes.Unimplemented, "accelerator: session disabled for instance %q app profile %q", instanceID, appProfile)
		}
		if sc, ok := c.clients[key]; ok {
			d := c.diverters[key]
			c.idle.touch(key)
			c.mu.Unlock()
			return sc, d, nil
		}
		if c.loading == nil {
			c.loading = make(map[clientKey]*clientLoadState)
		}
		if ls, ok := c.loading[key]; ok {
			closedCh := c.closedCh
			c.mu.Unlock()
			select {
			case <-ls.ready:
				continue
			case <-ctx.Done():
				return nil, nil, status.FromContextError(ctx.Err()).Err()
			case <-closedCh:
				return nil, nil, status.Error(codes.Unavailable, "accelerator: channel is closed")
			}
		}
		ls := &clientLoadState{ready: make(chan struct{})}
		c.loading[key] = ls
		c.mu.Unlock()

		var (
			sc  session.Client
			d   *btransport.Diverter
			err error
		)
		func() {
			defer func() {
				c.mu.Lock()
				delete(c.loading, key)
				c.mu.Unlock()
				close(ls.ready)
			}()

			ctx := c.ctx
			if ctx == nil {
				ctx = context.Background()
			}
			sc, err = newSessionClient(ctx, project, instanceID, appProfile, c.clientName, c.opts...)
			if err != nil {
				return
			}
			d = btransport.NewDiverter()
			sc.AddSessionDiversionListener(d.ApplySessionClientConfiguration)

			c.mu.Lock()
			if c.closed {
				c.mu.Unlock()
				_ = sc.Close()
				sc = nil
				d = nil
				err = status.Error(codes.Unavailable, "accelerator: channel is closed")
				return
			}
			if c.isClientClosedLocked(key) {
				c.mu.Unlock()
				_ = sc.Close()
				sc = nil
				d = nil
				err = status.Errorf(codes.Unimplemented, "accelerator: session disabled for instance %q app profile %q", instanceID, appProfile)
				return
			}
			if c.clients == nil && c.diverters == nil {
				c.clients = make(map[clientKey]session.Client)
				c.diverters = make(map[clientKey]*btransport.Diverter)
			} else if (c.clients == nil) != (c.diverters == nil) {
				c.mu.Unlock()
				_ = sc.Close()
				sc = nil
				d = nil
				err = status.Error(codes.Internal, "accelerator: inconsistent clients and diverters map state")
				return
			}
			c.clients[key] = sc
			c.diverters[key] = d
			c.idle.track(key)
			c.mu.Unlock()
		}()
		return sc, d, err
	}
}

// useSessionForMethod reports whether the next RPC for (project, instanceID, reqAppProfile, methodScope)
// should be routed to the session data path according to its server-driven
// per-scope SessionLoad ratio. Returns (true, nil) when c is nil or instanceID
// is empty (letting downstream resource validation surface any malformed name
// error). Context cancellation/deadline and closed-channel errors are returned
// directly so FallbackChannel does not fall through to a cold classic dial.
// Other diverter/dial errors record a debug tag and return (false, nil) so
// FallbackChannel routes the traffic to classic.
func (c *Channel) useSessionForMethod(ctx context.Context, project, instanceID, reqAppProfile, methodScope string) (bool, error) {
	if c == nil || instanceID == "" {
		return true, nil
	}
	appProfile, err := c.resolveAppProfile(reqAppProfile)
	if err != nil {
		btransport.RecordDebugTag(btransport.TagAcceleratorSessionDiverterError)
		return false, nil
	}
	key := clientKey{project: project, instance: instanceID, appProfile: appProfile}
	if c.isClientClosed(key) {
		return false, nil
	}
	_, d, err := c.getOrCreateSessionClientAndDiverter(ctx, project, instanceID, appProfile)
	if err != nil {
		if ctx.Err() != nil || c.isClosed() {
			return false, err
		}
		if c.isClientClosed(key) {
			return false, nil
		}
		btransport.RecordDebugTag(btransport.TagAcceleratorSessionDiverterError)
		return false, nil
	}
	if d == nil {
		btransport.RecordDebugTag(btransport.TagAcceleratorSessionDiverterError)
		return false, nil
	}
	return d.UseSessionForMethod(methodScope), nil
}

func (c *Channel) isClosed() bool {
	c.mu.RLock()
	closed := c.closed
	c.mu.RUnlock()
	return closed
}

func (c *Channel) isClientClosedLocked(key clientKey) bool {
	_, ok := c.closedClients[key]
	return ok
}

func (c *Channel) isClientClosed(key clientKey) bool {
	if c == nil || key.instance == "" {
		return false
	}
	c.mu.RLock()
	closed := c.isClientClosedLocked(key)
	c.mu.RUnlock()
	return closed
}

// closeClient permanently disables session routing for (project, instanceID,
// appProfile) on this Channel, evicts its cached TableHandles, and closes its
// cached session.Client without affecting other app profiles on the same
// instance.
// Concurrent single-flight dials for the same key close their freshly-dialed
// client before returning.
func (c *Channel) closeClient(project, instanceID, appProfile string) {
	if c == nil || instanceID == "" {
		return
	}
	key := clientKey{project: project, instance: instanceID, appProfile: appProfile}
	c.mu.Lock()
	if c.closed || c.isClientClosedLocked(key) {
		c.mu.Unlock()
		return
	}
	if c.closedClients == nil {
		c.closedClients = make(map[clientKey]struct{})
	}
	c.closedClients[key] = struct{}{}
	sc := c.clients[key]
	delete(c.clients, key)
	delete(c.diverters, key)
	c.idle.forget(key)
	c.closeWG.Add(1)
	c.mu.Unlock()

	var detached []*session.TableHandle
	if c.sessionTables != nil {
		detached = c.sessionTables.DetachMatching(tableKeyMatcher(key))
	}
	go func() {
		defer c.closeWG.Done()
		for _, h := range detached {
			_ = h.Close()
		}
		if sc != nil {
			_ = sc.Close()
		}
	}()
}

// evictIdleClients closes every lazily dialed session.Client unused for longer
// than ttl, along with its cached TableHandles. Unlike closeClient it does not
// disable the key: the next RPC dials a new client. The handles are detached
// under c.mu so an RPC that redials cannot pick up a handle bound to the client
// being closed.
func (c *Channel) evictIdleClients(ttl time.Duration) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	var (
		clients []session.Client
		handles []*session.TableHandle
	)
	for _, key := range c.idle.takeIdle(ttl) {
		if sc := c.clients[key]; sc != nil {
			clients = append(clients, sc)
		}
		delete(c.clients, key)
		delete(c.diverters, key)
		if c.sessionTables != nil {
			handles = append(handles, c.sessionTables.DetachMatching(tableKeyMatcher(key))...)
		}
	}
	c.mu.Unlock()

	for _, h := range handles {
		_ = h.Close()
	}
	for _, sc := range clients {
		_ = sc.Close()
	}
}

// closeAsync marks the channel closed and detaches all cached clients
// synchronously under c.mu, then tears down TableCache and session.Client
// instances in a closeWG-tracked goroutine (joined by Close).
func (c *Channel) closeAsync() {
	if c == nil {
		return
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	if c.closedCh != nil {
		close(c.closedCh)
	}
	clients := make([]session.Client, 0, len(c.clients))
	for _, sc := range c.clients {
		if sc != nil {
			clients = append(clients, sc)
		}
	}
	c.clients = nil
	c.diverters = nil
	c.closeWG.Add(1)
	c.mu.Unlock()

	go func() {
		defer c.closeWG.Done()
		if c.sessionTables != nil {
			c.sessionTables.Close()
		}
		for _, sc := range clients {
			_ = sc.Close()
		}
	}()
}

// resolveAppProfile returns the effective app profile for an RPC, checking
// against the channel's pinned app profile if one was configured at startup.
func (c *Channel) resolveAppProfile(reqAppProfile string) (string, error) {
	if c.appProfile != "" {
		if reqAppProfile != "" && reqAppProfile != c.appProfile {
			return "", status.Errorf(codes.InvalidArgument,
				"accelerator: request app_profile_id %q does not match this daemon's app profile (%s)",
				reqAppProfile, c.appProfile)
		}
		return c.appProfile, nil
	}
	return reqAppProfile, nil
}

// validateResource validates the resource name, project/instance scope, leaf
// format, and app profile, returning the resolved (project, instanceID,
// appProfile). Called by FallbackChannel before useSessionForMethod so invalid
// or out-of-scope requests fail fast without dialing a session.Client pool.
func (c *Channel) validateResource(res adapters.Resource) (project, instanceID, appProfile string, err error) {
	appProfile, err = c.resolveAppProfile(res.AppProfile)
	if err != nil {
		return "", "", "", err
	}
	switch res.Kind {
	case adapters.ResourceTable:
		instanceID, _, err = c.parseTableName(res.Name)
	case adapters.ResourceAuthorizedView:
		instanceID, _, _, err = c.parseAuthorizedViewName(res.Name)
	case adapters.ResourceMaterializedView:
		instanceID, _, err = c.parseMaterializedViewName(res.Name)
	default:
		return "", "", "", status.Errorf(codes.Internal, "accelerator: unknown resource kind %v", res.Kind)
	}
	if err != nil {
		return "", "", "", err
	}
	// The parse above validated the name, so its project segment is the pinned
	// project or, when none is pinned, the project this RPC targets.
	project, _, _, _ = splitResourceName(res.Name)
	return project, instanceID, appProfile, nil
}

// openHandle resolves an extracted resource to a per-resource, cached
// session.TableAPI based on its kind. The adapter already determined the kind
// from the populated V2 name field; here the full name is validated against
// this daemon's scope and reduced to the project, instance ID and leaf ID(s)
// session.Client expects, which re-prefixes the leaves with its own
// project/instance.
// A name targeting a different project (or a different instance when pinned) is
// rejected rather than silently served from this daemon's scope.
//
// Validation runs before the cache lookup, so an out-of-scope name is rejected
// without ever creating or caching a handle. In-scope names resolve through the
// TableCache keyed by the full V2 name and effective app profile, so repeated
// RPCs to the same resource share one warm handle; the cache's sweeper evicts
// idle handles (releasing their pools) on TTL.
func (c *Channel) openHandle(ctx context.Context, res adapters.Resource) (session.TableAPI, error) {
	appProfile, err := c.resolveAppProfile(res.AppProfile)
	if err != nil {
		return nil, err
	}

	var (
		instanceID string
		openWith   func(session.Client) session.TableAPI
	)
	switch res.Kind {
	case adapters.ResourceTable:
		var tableID string
		instanceID, tableID, err = c.parseTableName(res.Name)
		if err != nil {
			return nil, err
		}
		openWith = func(sc session.Client) session.TableAPI { return sc.OpenTable(tableID) }
	case adapters.ResourceAuthorizedView:
		var tableID, viewID string
		instanceID, tableID, viewID, err = c.parseAuthorizedViewName(res.Name)
		if err != nil {
			return nil, err
		}
		openWith = func(sc session.Client) session.TableAPI { return sc.OpenAuthorizedView(tableID, viewID) }
	case adapters.ResourceMaterializedView:
		var viewID string
		instanceID, viewID, err = c.parseMaterializedViewName(res.Name)
		if err != nil {
			return nil, err
		}
		openWith = func(sc session.Client) session.TableAPI { return sc.OpenMaterializedView(viewID) }
	default:
		// Kind is set by the adapter from the populated V2 name field, so an
		// unrecognized kind is an internal invariant violation, not bad input.
		return nil, status.Errorf(codes.Internal, "accelerator: unknown resource kind %v", res.Kind)
	}

	// Validated above: the pinned project, or the one this RPC names.
	project, _, _, _ := splitResourceName(res.Name)
	sc, err := c.getOrCreateSessionClient(ctx, project, instanceID, appProfile)
	if err != nil {
		return nil, err
	}

	// Key on the full V2 name plus effective app profile, so table /
	// authorized-view / materialized-view keys and distinct app profiles never
	// collide. A nil handle means the cache has been Closed (Channel.Close), so
	// the channel is no longer usable.
	cacheKey := res.Name
	if appProfile != "" {
		cacheKey = res.Name + "\x00" + appProfile
	}
	key := clientKey{project: project, instance: instanceID, appProfile: appProfile}
	tbl := c.sessionTables.GetOrOpen(cacheKey, func() session.TableAPI {
		if c.isClientClosed(key) {
			return nil
		}
		return openWith(sc)
	})
	if tbl == nil {
		if c.isClientClosed(key) {
			return nil, status.Errorf(codes.Unimplemented, "accelerator: session disabled for instance %q app profile %q", instanceID, appProfile)
		}
		return nil, status.Error(codes.Unavailable, "accelerator: channel is closed")
	}
	if c.isClientClosed(key) {
		_ = tbl.Close()
		return nil, status.Errorf(codes.Unimplemented, "accelerator: session disabled for instance %q app profile %q", instanceID, appProfile)
	}
	return tbl, nil
}

// Invoke implements grpc.ClientConnInterface for unary V2 RPCs.
func (c *Channel) Invoke(ctx context.Context, method string, args, reply interface{}, _ ...grpc.CallOption) error {
	switch method {
	case v2pb.Bigtable_MutateRow_FullMethodName:
		return c.mutateRowImpl(ctx, args, reply)
	default:
		// Unimplemented is the fallback signal: the method is a valid Bigtable
		// RPC this sidecar does not serve, and the caller is expected to retry
		// it over a direct connection. See validateSingleRowReadRequest.
		return status.Errorf(codes.Unimplemented, "accelerator: method %s not implemented", method)
	}
}

func (c *Channel) mutateRowImpl(ctx context.Context, args, reply interface{}) error {
	reqV2, ok := args.(*v2pb.MutateRowRequest)
	if !ok {
		return status.Errorf(codes.Internal, "accelerator: unexpected request type %T for MutateRow", args)
	}
	respV2, ok := reply.(*v2pb.MutateRowResponse)
	if !ok {
		return status.Errorf(codes.Internal, "accelerator: unexpected reply type %T for MutateRow", reply)
	}

	reqAdapter := adapters.DefaultMutateRowRequestAdapter
	resource, err := reqAdapter.ExtractResource(reqV2)
	if err != nil {
		return err
	}
	sessionReq, err := reqAdapter.Adapt(reqV2)
	if err != nil {
		return err
	}

	// Resolve a cached handle for the resource, routed to a table or authorized
	// view by the resource kind; repeated calls to the same resource reuse one
	// warm handle from the TableCache.
	tbl, err := c.openHandle(ctx, resource)
	if err != nil {
		return err
	}

	sessionResp, err := tbl.MutateRow(ctx, sessionReq)
	if err != nil {
		return err
	}

	respAdapter := adapters.DefaultMutateRowResponseAdapter
	adapted, err := respAdapter.Adapt(sessionResp)
	if err != nil {
		return err
	}
	proto.Reset(respV2)
	if adapted != nil {
		proto.Merge(respV2, adapted)
	}
	return nil
}

// NewStream implements grpc.ClientConnInterface for streaming V2 RPCs.
// ReadRows is dispatched through session.TableAPI.ReadRow lazily: the
// session call is deferred until the first RecvMsg so the consumer's pull
// rate controls when work happens.
func (c *Channel) NewStream(ctx context.Context, _ *grpc.StreamDesc, method string, _ ...grpc.CallOption) (grpc.ClientStream, error) {
	switch method {
	case v2pb.Bigtable_ReadRows_FullMethodName:
		return &readRowsClientStream{ctx: ctx, c: c}, nil
	default:
		// Unimplemented is the fallback signal: the method is a valid Bigtable
		// RPC this sidecar does not serve, and the caller is expected to retry
		// it over a direct connection. See validateSingleRowReadRequest.
		return nil, status.Errorf(codes.Unimplemented, "accelerator: streaming method %s not implemented", method)
	}
}

// Close releases resources held by the channel. It closes the per-resource
// TableCache first — stopping its sweeper and Close()ing every cached handle so
// each releases its session pools — then tears down all session.Client
// instances that own those pools.
func (c *Channel) Close() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		c.sweeperWG.Wait()
		c.closeWG.Wait()
		return nil
	}
	c.closed = true
	if c.closedCh != nil {
		close(c.closedCh)
	}
	clients := make([]session.Client, 0, len(c.clients))
	for _, sc := range c.clients {
		if sc != nil {
			clients = append(clients, sc)
		}
	}
	c.clients = nil
	c.diverters = nil
	c.mu.Unlock()

	c.sweeperWG.Wait()
	if c.sessionTables != nil {
		c.sessionTables.Close()
	}
	var errs []error
	for _, sc := range clients {
		if err := sc.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	c.closeWG.Wait()
	return errors.Join(errs...)
}

// readRowsClientStream implements grpc.ClientStream for the V2 ReadRows RPC,
// dispatching to a single SessionTableApi.ReadRow call lazily on the first
// RecvMsg. Backpressure flows naturally: no session work happens until the
// consumer pulls.
//
// Concurrency contract: unlike a general google.golang.org/grpc.ClientStream,
// this stream must be driven sequentially by a single goroutine. It does NOT
// support concurrent SendMsg/RecvMsg (nor SendMsg concurrent with CloseSend):
// the send and receive paths share unsynchronized state (req, sent, done,
// terminalErr) with no locking, so concurrent access races. This narrower
// contract is deliberate — the stream is effectively unary (one SendMsg, then
// RecvMsg until EOF), and the daemon's stream interceptor (interceptors.go),
// the only production caller, always drives one stream sequentially from a
// single per-RPC goroutine, so no synchronization is warranted.
//
// State machine:
//   - awaitingSend: SendMsg has not been called.
//   - awaitingRecv: request captured; session call has not run.
//   - done: session call has completed (or errored) and the single response
//     has been delivered (or never will be). Subsequent RecvMsg returns the
//     terminal status recorded in terminalErr — io.EOF after a successful read,
//     or the error that aborted the stream — matching grpc.ClientStream, which
//     keeps reporting the terminal status on repeated RecvMsg calls.
type readRowsClientStream struct {
	ctx context.Context
	c   *Channel

	req  *v2pb.ReadRowsRequest
	sent bool
	done bool
	// terminalErr is the status a post-completion RecvMsg replays: io.EOF once
	// the single response was delivered, or the error that aborted the stream.
	// Set together with done.
	terminalErr error
}

func (s *readRowsClientStream) Header() (gmetadata.MD, error) { return nil, nil }
func (s *readRowsClientStream) Trailer() gmetadata.MD         { return nil }
func (s *readRowsClientStream) CloseSend() error              { return nil }
func (s *readRowsClientStream) Context() context.Context      { return s.ctx }

func (s *readRowsClientStream) SendMsg(m any) error {
	if s.sent {
		return status.Error(codes.Internal, "accelerator: ReadRows SendMsg called more than once")
	}
	req, ok := m.(*v2pb.ReadRowsRequest)
	if !ok {
		return status.Errorf(codes.Internal, "accelerator: unexpected request type %T for ReadRows", m)
	}
	if err := validateSingleRowReadRequest(req); err != nil {
		return err
	}
	s.req = req
	s.sent = true
	return nil
}

func (s *readRowsClientStream) RecvMsg(m any) error {
	if s.done {
		// Replay the terminal status: io.EOF after a successful read, or the
		// error that aborted the stream. Returning io.EOF here after an error
		// would falsely signal clean completion to a caller that keeps pulling.
		return s.terminalErr
	}
	if !s.sent {
		return status.Error(codes.Internal, "accelerator: ReadRows RecvMsg called before SendMsg")
	}
	resp, ok := m.(*v2pb.ReadRowsResponse)
	if !ok {
		return status.Errorf(codes.Internal, "accelerator: unexpected reply type %T for ReadRows", m)
	}

	reqAdapter := adapters.DefaultReadRowRequestAdapter
	resource, err := reqAdapter.ExtractResource(s.req)
	if err != nil {
		return s.terminate(err)
	}
	sessionReq, err := reqAdapter.Adapt(s.req)
	if err != nil {
		return s.terminate(err)
	}

	// Routed to a table, authorized view, or materialized view by the
	// resource kind the adapter extracted.
	tbl, err := s.c.openHandle(s.ctx, resource)
	if err != nil {
		return s.terminate(err)
	}

	sessionResp, err := tbl.ReadRow(s.ctx, sessionReq)
	if err != nil {
		return s.terminate(err)
	}

	adapted, err := adapters.DefaultReadRowResponseAdapter.Adapt(sessionResp)
	if err != nil {
		return s.terminate(err)
	}
	proto.Reset(resp)
	if adapted != nil {
		proto.Merge(resp, adapted)
	}
	// The single response was delivered; the next RecvMsg reports EOF.
	s.done = true
	s.terminalErr = io.EOF
	return nil
}

// terminate marks the stream done, records err as the terminal status so
// subsequent RecvMsg calls replay it, and returns err for this call.
func (s *readRowsClientStream) terminate(err error) error {
	s.done = true
	s.terminalErr = err
	return err
}

// validateSingleRowReadRequest rejects request shapes the session transport
// cannot express. SessionReadRow targets exactly one row by key; the only
// accepted shapes are (a) exactly one RowKey and no RowRanges, or (b) no
// RowKeys and one closed-closed RowRange whose start and end are equal
// (which pins the range to a single row). Anything broader must fail fast
// rather than silently drop rows.
//
// Fallback contract: the accelerator is a fast-path sidecar for point reads and
// writes, not a full Bigtable implementation. The status code encodes what the
// caller should do next:
//
//   - codes.Unimplemented — the request is well-formed but outside the
//     fast path (e.g. a range scan, reversed read, or multi-row read). Callers
//     are expected to treat this as a signal to transparently retry the same
//     request over a direct Bigtable connection; the operation is valid, this
//     sidecar just does not serve it.
//   - codes.InvalidArgument — the request is genuinely malformed (e.g. nil).
//     A direct backend would reject it too, so callers must not fall back or
//     retry.
//
// Preserving this distinction is why unsupported-but-valid shapes below return
// Unimplemented rather than InvalidArgument.
func validateSingleRowReadRequest(req *v2pb.ReadRowsRequest) error {
	if req == nil {
		return status.Error(codes.InvalidArgument, "accelerator: nil ReadRowsRequest")
	}
	if req.Reversed {
		return status.Error(codes.Unimplemented, "accelerator: reversed ReadRows not supported")
	}
	if req.Rows == nil {
		return status.Error(codes.Unimplemented, "accelerator: ReadRows without a single row key not supported")
	}
	nKeys, nRanges := len(req.Rows.RowKeys), len(req.Rows.RowRanges)
	switch {
	case nKeys == 1 && nRanges == 0:
		return nil
	case nKeys == 0 && nRanges == 1:
		return validateSingleRowRange(req.Rows.RowRanges[0])
	default:
		return status.Errorf(codes.Unimplemented, "accelerator: ReadRows must specify exactly one row (got %d row keys, %d row ranges)", nKeys, nRanges)
	}
}

// validateSingleRowRange accepts only a closed-closed range whose start and
// end bounds are non-empty and byte-equal — the only range shape that pins to
// exactly one row (empty bounds denote an unbounded Bigtable scan).
func validateSingleRowRange(r *v2pb.RowRange) error {
	if r == nil {
		return status.Error(codes.Unimplemented, "accelerator: nil RowRange")
	}
	start, ok := r.StartKey.(*v2pb.RowRange_StartKeyClosed)
	if !ok {
		return status.Error(codes.Unimplemented, "accelerator: ReadRows RowRange must use start_key_closed")
	}
	end, ok := r.EndKey.(*v2pb.RowRange_EndKeyClosed)
	if !ok {
		return status.Error(codes.Unimplemented, "accelerator: ReadRows RowRange must use end_key_closed")
	}
	if len(start.StartKeyClosed) == 0 {
		return status.Error(codes.Unimplemented, "accelerator: ReadRows RowRange bounds must be non-empty")
	}
	if !bytes.Equal(start.StartKeyClosed, end.EndKeyClosed) {
		return status.Error(codes.Unimplemented, "accelerator: ReadRows RowRange must have equal start and end bounds")
	}
	return nil
}

var endpointOptionType = reflect.TypeOf(option.WithEndpoint(""))

// resolvedEndpointOverride returns the last option.WithEndpoint value in opts,
// matching google.golang.org/api precedence (where a trailing empty value
// clears any prior override).
func resolvedEndpointOverride(opts ...option.ClientOption) string {
	var ep string
	for _, opt := range opts {
		if opt != nil && reflect.TypeOf(opt) == endpointOptionType {
			ep = reflect.ValueOf(opt).String()
		}
	}
	return ep
}

// isAllowedAcceleratorEndpoint reports whether ep targets a Google Default
// Universe (*.googleapis.com) or local loopback endpoint. Accelerator does not
// support TPC; rejecting non-GDU endpoint overrides prevents --data-endpoint /
// option.WithEndpoint from bypassing universe-domain checks when
// WithUniverseDomain and GOOGLE_CLOUD_UNIVERSE_DOMAIN are unset.
func isAllowedAcceleratorEndpoint(ep string) bool {
	if ep == "" {
		return true
	}
	if strings.TrimSpace(ep) != ep {
		return false
	}

	lowerEp := strings.ToLower(ep)
	var host string
	switch {
	case strings.HasPrefix(lowerEp, "https://") || strings.HasPrefix(lowerEp, "http://"):
		u, err := url.Parse(ep)
		if err != nil || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
			return false
		}
		host = u.Hostname()
	case strings.HasPrefix(lowerEp, "dns:///"):
		var ok bool
		host, ok = extractEndpointHost(ep[len("dns:///"):])
		if !ok {
			return false
		}
	case strings.HasPrefix(lowerEp, "passthrough:///"):
		var ok bool
		host, ok = extractEndpointHost(ep[len("passthrough:///"):])
		if !ok {
			return false
		}
	case strings.Contains(ep, "://"):
		return false
	default:
		var ok bool
		host, ok = extractEndpointHost(ep)
		if !ok {
			return false
		}
	}

	h := strings.TrimSuffix(strings.ToLower(host), ".")
	if h == "" || strings.HasPrefix(h, ".") || strings.Contains(h, "..") || strings.ContainsAny(h, "\\ \t") {
		return false
	}
	if h == "localhost" {
		return true
	}
	if ip := net.ParseIP(h); ip != nil {
		return ip.IsLoopback()
	}
	return h == metrics.DefaultUniverseDomain || strings.HasSuffix(h, "."+metrics.DefaultUniverseDomain)
}

func extractEndpointHost(addr string) (string, bool) {
	if addr == "" || strings.ContainsAny(addr, "/?#@") {
		return "", false
	}
	if h, port, err := net.SplitHostPort(addr); err == nil {
		if h == "" || port == "" {
			return "", false
		}
		return h, true
	}
	if strings.HasPrefix(addr, "[") && strings.HasSuffix(addr, "]") {
		h := addr[1 : len(addr)-1]
		if net.ParseIP(h) == nil {
			return "", false
		}
		return h, true
	}
	if strings.ContainsAny(addr, ":[]") {
		return "", false
	}
	return addr, true
}
