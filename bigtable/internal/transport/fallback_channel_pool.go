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

package internal

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"sync"
	"sync/atomic"
	"time"

	spb "cloud.google.com/go/bigtable/apiv2/bigtablepb"
	btopt "cloud.google.com/go/bigtable/internal/option"
	gtransport "google.golang.org/api/transport/grpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"
)

const (
	defaultFallbackErrorRate     = 0.8
	defaultFallbackCheckInterval = 60 * time.Second
)

// ChannelPoolConfigUpdater is implemented by channel pools that react to
// server-driven SessionClientConfiguration.ChannelPoolConfiguration updates
// (e.g., sizing bounds, per-server session targets, fallback thresholds).
type ChannelPoolConfigUpdater interface {
	UpdateConfig(cfg *spb.SessionClientConfiguration_ChannelPoolConfiguration)
}

// poolStarter is an optional lifecycle hook implemented by managed pools that
// start background goroutines (such as scale monitors). Implementations must
// be idempotent so starting via either the caller or FallbackChannelPool is safe.
type poolStarter interface {
	Start(ctx context.Context)
}

// DefaultFallbackParams returns the bootstrap DirectAccessWithFallback error
// rate threshold and check interval sourced from defaultClientConfig.
func DefaultFallbackParams() (errorRate float64, checkInterval time.Duration) {
	errorRate = defaultFallbackErrorRate
	checkInterval = defaultFallbackCheckInterval
	dawf := defaultClientConfig.GetSessionConfiguration().GetChannelConfiguration().GetDirectAccessWithFallback()
	if dawf == nil {
		return errorRate, checkInterval
	}
	if r := float64(dawf.GetErrorRateThreshold()); r > 0 && r <= 1 && !math.IsNaN(r) {
		errorRate = r
	}
	if d := dawf.GetCheckInterval().AsDuration(); d > 0 {
		checkInterval = d
	}
	return errorRate, checkInterval
}

// FallbackChannelPoolConfig configures a FallbackChannelPool.
type FallbackChannelPoolConfig struct {
	// Enabled controls whether automatic error-rate fallback is active.
	Enabled bool
	// ErrorRate is the session-open failure ratio in [0, 1] at or above which
	// the pool falls back from Primary to Fallback.
	ErrorRate float64
	// CheckInterval is the cadence at which the pool evaluates session-open
	// success/failure counts. Must be > 0.
	CheckInterval time.Duration
	// PrimaryName is the metric label for the primary pool (e.g.
	// "session_directpath").
	PrimaryName string
	// FallbackName is the metric label for the fallback pool (e.g.
	// "session_cloudpath").
	FallbackName string
	// Primary is the primary connection pool (required).
	Primary gtransport.ConnPool
	// Fallback is an eagerly constructed secondary connection pool.
	// Exactly one of Fallback or FallbackFactory must be non-nil.
	Fallback gtransport.ConnPool
	// FallbackFactory lazily constructs the secondary connection pool the
	// first time fallback triggers. When set, zero fallback connections exist
	// while the primary pool remains healthy.
	// Exactly one of Fallback or FallbackFactory must be non-nil.
	FallbackFactory func(ctx context.Context) (gtransport.ConnPool, error)
}

// FallbackChannelPoolOption configures optional FallbackChannelPool behavior.
type FallbackChannelPoolOption func(*FallbackChannelPool)

// WithFallbackLogger attaches a debug logger to FallbackChannelPool.
func WithFallbackLogger(logger *log.Logger) FallbackChannelPoolOption {
	return func(p *FallbackChannelPool) {
		p.logger = logger
	}
}

type connPoolRef struct {
	pool gtransport.ConnPool
}

type fallbackParams struct {
	enabled       bool
	errorRate     float64
	checkInterval time.Duration
	primaryName   string
	fallbackName  string
}

var (
	_ gtransport.ConnPool      = (*FallbackChannelPool)(nil)
	_ ChannelPoolConfigUpdater = (*FallbackChannelPool)(nil)
)

// FallbackChannelPool wraps a primary session channel pool (DirectAccess) with
// a fallback channel pool (CloudPath). It monitors session-open success and
// failure rates on the primary pool over each CheckInterval and switches new
// streams and RPCs to the fallback pool when the failure rate meets or exceeds
// ErrorRate.
//
// When configured with FallbackFactory instead of an eager Fallback pool, the
// fallback pool is created lazily on the first fallback trigger so healthy
// DirectAccess clients carry zero idle CloudPath connections.
//
// Session-open tracking mirrors Java's FallbackChannelPool:
//   - Only streams opened on the primary pool are tracked.
//   - Once a stream receives its first server response (or bigtable-peer-info
//     response header), it is counted as a success and any subsequent errors on
//     that stream are ignored.
//   - Errors during NewStream, pre-establishment SendMsg, or pre-establishment
//     RecvMsg count as failures unless caused by client-side cancellation
//     (ctx.Err() != nil, e.g. Session.ForceClose or pool teardown) or a clean
//     io.EOF.
//   - PoolFallbackListener callbacks and pool Close calls are never invoked
//     while holding internal locks.
type FallbackChannelPool struct {
	primary         gtransport.ConnPool
	fallbackFactory func(ctx context.Context) (gtransport.ConnPool, error)
	listener        PoolFallbackListener
	logger          *log.Logger

	currentPool   atomic.Pointer[connPoolRef]
	usingFallback atomic.Bool

	successCount atomic.Int64
	failureCount atomic.Int64

	// checkMu serializes checkRates evaluations so concurrent test ticks cannot
	// race lazy FallbackFactory creation. Lock order: checkMu -> propagateMu -> mu.
	checkMu sync.Mutex
	// propagateMu serializes ChannelPoolConfiguration propagation to primary
	// and secondary pools so lazily created secondary pools never receive a
	// stale config after a newer one, and no propagation races Close().
	propagateMu sync.Mutex

	mu             sync.Mutex
	params         fallbackParams
	secondary      gtransport.ConnPool
	lastChannelCfg *spb.SessionClientConfiguration_ChannelPoolConfiguration
	started        bool
	closed         bool
	loopCtx        context.Context
	cancel         context.CancelFunc
	done           chan struct{}

	reconfigureCh   chan struct{}
	tickHookEnabled bool
}

// NewFallbackChannelPool constructs a FallbackChannelPool from cfg.
// Call Start(ctx) to begin periodic error-rate checks and Close() to tear down
// the check loop and underlying pools.
func NewFallbackChannelPool(cfg FallbackChannelPoolConfig, listener PoolFallbackListener, opts ...FallbackChannelPoolOption) (*FallbackChannelPool, error) {
	if cfg.Primary == nil {
		return nil, fmt.Errorf("bigtable_connpool: FallbackChannelPool Primary cannot be nil")
	}
	if (cfg.Fallback == nil) == (cfg.FallbackFactory == nil) {
		return nil, fmt.Errorf("bigtable_connpool: FallbackChannelPool requires exactly one of Fallback or FallbackFactory")
	}
	if err := validateFallbackThresholds(cfg.ErrorRate, cfg.CheckInterval); err != nil {
		return nil, err
	}
	if listener == nil {
		listener = noopPoolFallbackListener{}
	}

	p := &FallbackChannelPool{
		primary:         cfg.Primary,
		fallbackFactory: cfg.FallbackFactory,
		listener:        listener,
		params: fallbackParams{
			enabled:       cfg.Enabled,
			errorRate:     cfg.ErrorRate,
			checkInterval: cfg.CheckInterval,
			primaryName:   cfg.PrimaryName,
			fallbackName:  cfg.FallbackName,
		},
		secondary:     cfg.Fallback,
		done:          make(chan struct{}),
		reconfigureCh: make(chan struct{}, 1),
	}
	p.currentPool.Store(&connPoolRef{pool: cfg.Primary})
	for _, opt := range opts {
		if opt != nil {
			opt(p)
		}
	}
	return p, nil
}

// newFallbackChannelPoolForTest constructs a FallbackChannelPool whose
// background check timer is disabled so tests can drive error-rate checks
// deterministically via checkRates().
func newFallbackChannelPoolForTest(cfg FallbackChannelPoolConfig, listener PoolFallbackListener, opts ...FallbackChannelPoolOption) (*FallbackChannelPool, error) {
	p, err := NewFallbackChannelPool(cfg, listener, opts...)
	if err != nil {
		return nil, err
	}
	p.tickHookEnabled = true
	return p, nil
}

func validateFallbackThresholds(errorRate float64, checkInterval time.Duration) error {
	if math.IsNaN(errorRate) || errorRate < 0 || errorRate > 1 {
		return fmt.Errorf("bigtable_connpool: FallbackChannelPool ErrorRate (%v) must be in [0, 1]", errorRate)
	}
	if checkInterval <= 0 {
		return fmt.Errorf("bigtable_connpool: FallbackChannelPool CheckInterval (%v) must be positive", checkInterval)
	}
	return nil
}

// Start starts the periodic error-rate check loop and any startable underlying
// pools. Safe to call multiple times; subsequent calls and calls after Close
// are no-ops.
func (p *FallbackChannelPool) Start(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}

	p.mu.Lock()
	if p.started || p.closed {
		p.mu.Unlock()
		return
	}
	p.started = true
	loopCtx, cancel := context.WithCancel(ctx)
	p.loopCtx = loopCtx
	p.cancel = cancel
	sec := p.secondary
	tickHook := p.tickHookEnabled
	p.mu.Unlock()

	if starter, ok := p.primary.(poolStarter); ok {
		starter.Start(loopCtx)
	}
	if sec != nil {
		if starter, ok := sec.(poolStarter); ok {
			starter.Start(loopCtx)
		}
	}

	if tickHook {
		go func() {
			<-loopCtx.Done()
			close(p.done)
		}()
		return
	}
	go p.checkLoop(loopCtx)
}

// Close stops the background check loop, waits for it to exit, and closes both
// the primary pool and the fallback pool (if initialized). Safe to call
// multiple times; subsequent calls return nil.
func (p *FallbackChannelPool) Close() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	started := p.started
	cancel := p.cancel
	done := p.done
	p.mu.Unlock()

	if started {
		cancel()
		<-done
	}

	// Acquire checkMu then propagateMu after stopping checkLoop so any direct
	// CheckRatesForTest or UpdateConfig propagation finishes before we snapshot
	// and close primary/secondary.
	p.checkMu.Lock()
	p.propagateMu.Lock()
	p.mu.Lock()
	sec := p.secondary
	p.secondary = nil
	p.mu.Unlock()
	p.propagateMu.Unlock()
	p.checkMu.Unlock()

	var errs multiError
	if err := p.primary.Close(); err != nil {
		errs = append(errs, err)
	}
	if sec != nil {
		if err := sec.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) == 0 {
		return nil
	}
	return errs
}

// UpdateConfig applies a server-driven ChannelPoolConfiguration update:
//   - DirectAccessWithFallback enables error-rate fallback and updates
//     ErrorRate and CheckInterval (falling back to defaultClientConfig for
//     unset/zero fields).
//   - DirectAccessOnly disables fallback and, if currently routed to the
//     fallback pool, switches back to Primary with ChannelFallbackReasonFallbackDisable.
//   - Configuration updates are propagated to Primary and (if initialized)
//     Fallback when they implement ChannelPoolConfigUpdater.
func (p *FallbackChannelPool) UpdateConfig(cfg *spb.SessionClientConfiguration_ChannelPoolConfiguration) {
	if cfg == nil {
		return
	}
	cloned := proto.Clone(cfg).(*spb.SessionClientConfiguration_ChannelPoolConfiguration)

	var (
		triggerDisable bool
		fromName       string
		toName         string
		intervalMoved  bool
	)

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.lastChannelCfg = cloned

	switch mode := cloned.Mode.(type) {
	case *spb.SessionClientConfiguration_ChannelPoolConfiguration_DirectAccessWithFallback_:
		dawf := mode.DirectAccessWithFallback
		defRate, defInterval := DefaultFallbackParams()

		errorRate := defRate
		if dawf != nil {
			if r := float64(dawf.GetErrorRateThreshold()); r > 0 && r <= 1 && !math.IsNaN(r) {
				errorRate = r
			}
		}
		checkInterval := defInterval
		if dawf != nil {
			if d := dawf.GetCheckInterval().AsDuration(); d > 0 {
				checkInterval = d
			}
		}
		intervalMoved = checkInterval != p.params.checkInterval
		p.params.enabled = true
		p.params.errorRate = errorRate
		p.params.checkInterval = checkInterval
	case *spb.SessionClientConfiguration_ChannelPoolConfiguration_DirectAccessOnly_:
		p.params.enabled = false
		if p.usingFallback.CompareAndSwap(true, false) {
			p.currentPool.Store(&connPoolRef{pool: p.primary})
			triggerDisable = true
			fromName = p.params.fallbackName
			toName = p.params.primaryName
		}
	}
	p.mu.Unlock()

	if intervalMoved {
		p.signalReconfigure()
	}
	if triggerDisable {
		p.listener.OnFallback(fromName, toName, ChannelFallbackReasonFallbackDisable)
	}

	p.propagateLatestConfig(true)
}

func (p *FallbackChannelPool) propagateLatestConfig(includePrimary bool) {
	p.propagateMu.Lock()
	defer p.propagateMu.Unlock()

	p.mu.Lock()
	if p.closed || p.lastChannelCfg == nil {
		p.mu.Unlock()
		return
	}
	cfg := p.lastChannelCfg
	sec := p.secondary
	p.mu.Unlock()

	if includePrimary {
		if updater, ok := p.primary.(ChannelPoolConfigUpdater); ok {
			updater.UpdateConfig(cfg)
		}
	}
	if sec != nil {
		if updater, ok := sec.(ChannelPoolConfigUpdater); ok {
			updater.UpdateConfig(cfg)
		}
	}
}

// UpdateFallbackConfig updates the fallback enabled flag, error-rate threshold,
// and check interval directly. When enabled transitions to false while routed
// to the fallback pool, it switches back to Primary and notifies the listener
// with ChannelFallbackReasonFallbackDisable outside internal locks.
func (p *FallbackChannelPool) UpdateFallbackConfig(enabled bool, errorRate float64, checkInterval time.Duration) error {
	if err := validateFallbackThresholds(errorRate, checkInterval); err != nil {
		return err
	}

	var (
		triggerDisable bool
		fromName       string
		toName         string
		intervalMoved  bool
	)

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	intervalMoved = checkInterval != p.params.checkInterval
	p.params.enabled = enabled
	p.params.errorRate = errorRate
	p.params.checkInterval = checkInterval

	if !enabled && p.usingFallback.CompareAndSwap(true, false) {
		p.currentPool.Store(&connPoolRef{pool: p.primary})
		triggerDisable = true
		fromName = p.params.fallbackName
		toName = p.params.primaryName
	}
	p.mu.Unlock()

	if intervalMoved {
		p.signalReconfigure()
	}
	if triggerDisable {
		p.listener.OnFallback(fromName, toName, ChannelFallbackReasonFallbackDisable)
	}
	return nil
}

func (p *FallbackChannelPool) signalReconfigure() {
	select {
	case p.reconfigureCh <- struct{}{}:
	default:
	}
}

// ActivePool returns whichever underlying pool (primary or fallback) is
// currently serving new streams and RPCs.
func (p *FallbackChannelPool) ActivePool() gtransport.ConnPool {
	return p.currentPool.Load().pool
}

// UsingFallback reports whether the pool is currently routing traffic to the
// fallback pool.
func (p *FallbackChannelPool) UsingFallback() bool {
	return p.usingFallback.Load()
}

// PrimaryPool returns the primary connection pool.
func (p *FallbackChannelPool) PrimaryPool() gtransport.ConnPool {
	return p.primary
}

// FallbackPool returns the fallback connection pool, or nil if it is lazily
// configured and has not yet been constructed.
func (p *FallbackChannelPool) FallbackPool() gtransport.ConnPool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.secondary
}

// Invoke delegates unary RPCs (such as GetClientConfiguration) to the active pool.
func (p *FallbackChannelPool) Invoke(ctx context.Context, method string, args any, reply any, opts ...grpc.CallOption) error {
	return p.ActivePool().Invoke(ctx, method, args, reply, opts...)
}

// Conn returns a gRPC client connection from the active pool.
func (p *FallbackChannelPool) Conn() *grpc.ClientConn {
	return p.ActivePool().Conn()
}

// Num returns the connection count of the active pool.
func (p *FallbackChannelPool) Num() int {
	return p.ActivePool().Num()
}

// NewStream opens a gRPC stream on the currently active pool. When routing on
// the primary pool, the returned stream is wrapped so session-open success or
// failure is recorded for error-rate evaluation.
func (p *FallbackChannelPool) NewStream(ctx context.Context, desc *grpc.StreamDesc, method string, opts ...grpc.CallOption) (grpc.ClientStream, error) {
	current := p.ActivePool()
	isPrimary := current == p.primary

	stream, err := current.NewStream(ctx, desc, method, opts...)
	if err != nil {
		if isPrimary && ctx.Err() == nil {
			p.failureCount.Add(1)
		}
		return nil, err
	}
	if !isPrimary {
		return stream, nil
	}
	return &fallbackClientStream{
		ClientStream: stream,
		pool:         p,
		ctx:          ctx,
	}, nil
}

func (p *FallbackChannelPool) currentCheckInterval() time.Duration {
	p.mu.Lock()
	d := p.params.checkInterval
	p.mu.Unlock()
	return d
}

func (p *FallbackChannelPool) checkLoop(ctx context.Context) {
	defer close(p.done)
	for {
		timer := time.NewTimer(p.currentCheckInterval())
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-p.reconfigureCh:
			timer.Stop()
		case <-timer.C:
			p.checkRates()
		}
	}
}

// checkRates evaluates and resets the session-open success/failure counters
// accumulated since the previous check. If fallback is enabled and the failure
// ratio meets or exceeds the configured threshold, it switches to the fallback
// pool (lazily creating it if needed) and notifies the listener outside locks.
func (p *FallbackChannelPool) checkRates() {
	var (
		switched bool
		fromName string
		toName   string
	)
	p.checkMu.Lock()
	defer func() {
		p.checkMu.Unlock()
		if switched {
			p.listener.OnFallback(fromName, toName, ChannelFallbackReasonErrorRate)
		}
	}()

	successes := p.successCount.Swap(0)
	failures := p.failureCount.Swap(0)
	total := successes + failures

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	params := p.params
	sec := p.secondary
	factoryCtx := p.loopCtx
	p.mu.Unlock()

	if !params.enabled {
		return
	}
	if failures <= 0 || total <= 0 || float64(failures)/float64(total) < params.errorRate {
		return
	}
	if p.usingFallback.Load() {
		return
	}

	if sec == nil {
		if factoryCtx == nil {
			factoryCtx = context.Background()
		}
		created, err := p.fallbackFactory(factoryCtx)
		if err != nil {
			btopt.Debugf(p.logger, "bigtable_connpool: lazy fallback pool creation failed: %v", err)
			return
		}
		if created == nil {
			btopt.Debugf(p.logger, "bigtable_connpool: lazy fallback pool factory returned nil pool")
			return
		}

		// Re-check closed / enabled under mu after returning from factory.
		p.mu.Lock()
		if p.closed || !p.params.enabled {
			p.mu.Unlock()
			_ = created.Close()
			return
		}
		p.secondary = created
		sec = created
		startCtx := p.loopCtx
		if startCtx == nil {
			startCtx = context.Background()
		}
		p.mu.Unlock()

		if starter, ok := sec.(poolStarter); ok {
			starter.Start(startCtx)
		}
		p.propagateLatestConfig(false)
	}

	p.mu.Lock()
	if !p.closed && p.params.enabled && p.secondary != nil {
		if p.usingFallback.CompareAndSwap(false, true) {
			p.currentPool.Store(&connPoolRef{pool: p.secondary})
			switched = true
			fromName = p.params.primaryName
			toName = p.params.fallbackName
		}
	}
	p.mu.Unlock()
}

// CheckRatesForTest runs a single error-rate check synchronously. Intended for
// deterministic tests constructed with newFallbackChannelPoolForTest.
func (p *FallbackChannelPool) CheckRatesForTest() {
	p.checkRates()
}

// fallbackClientStream wraps a primary-pool grpc.ClientStream to record the
// session-open outcome at most once.
type fallbackClientStream struct {
	grpc.ClientStream
	pool     *FallbackChannelPool
	ctx      context.Context
	resolved atomic.Bool
}

func (s *fallbackClientStream) Header() (metadata.MD, error) {
	md, err := s.ClientStream.Header()
	if err == nil && len(md.Get(peerInfoHeaderKey)) > 0 {
		if s.resolved.CompareAndSwap(false, true) {
			s.pool.successCount.Add(1)
		}
	}
	return md, err
}

func (s *fallbackClientStream) SendMsg(m any) error {
	err := s.ClientStream.SendMsg(m)
	if err != nil {
		if s.ctx.Err() != nil {
			s.resolved.Store(true)
		} else if s.resolved.CompareAndSwap(false, true) {
			s.pool.failureCount.Add(1)
		}
	}
	return err
}

func (s *fallbackClientStream) RecvMsg(m any) error {
	err := s.ClientStream.RecvMsg(m)
	if s.resolved.Load() {
		return err
	}
	if err == nil {
		if s.resolved.CompareAndSwap(false, true) {
			s.pool.successCount.Add(1)
		}
		return nil
	}
	if errors.Is(err, io.EOF) || s.ctx.Err() != nil {
		s.resolved.Store(true)
		return err
	}
	// If the server already sent bigtable-peer-info response headers before
	// terminating the stream, connectivity over primary succeeded (matching
	// Java's onBeforeSessionStart -> ignoreError semantics). Safe to call
	// Header() here because RecvMsg returning a non-nil error means response
	// headers/trailers have already settled in grpc-go.
	if md, hdrErr := s.ClientStream.Header(); hdrErr == nil && len(md.Get(peerInfoHeaderKey)) > 0 {
		if s.resolved.CompareAndSwap(false, true) {
			s.pool.successCount.Add(1)
		}
		return err
	}
	if s.resolved.CompareAndSwap(false, true) {
		s.pool.failureCount.Add(1)
	}
	return err
}
