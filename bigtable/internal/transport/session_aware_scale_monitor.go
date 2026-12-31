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
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	spb "cloud.google.com/go/bigtable/apiv2/bigtablepb"
	btopt "cloud.google.com/go/bigtable/internal/option"
)

// SessionAwareHeadroom is the multiplier applied to per-channel session
// capacity when picking the target channel count. Sessions are
// long-lived bidi streams pinned to one channel — an AFE-side hiccup
// affects every session on that channel, so oversizing the pool is
// the correct safety-margin tradeoff.
//
// Note: SessionClientConfiguration.ChannelPoolConfiguration in
// google/bigtable/v2/session.proto only defines min_server_count,
// max_server_count, per_server_session_count, and mode (unlike
// SessionPoolConfiguration, it has no headroom field), so this mirrors
// the client-side constant in Java's ChannelPoolDpImpl (HEADROOM = 2.0).
// TODO(b/445071688): Source channel-pool headroom from
// ChannelPoolConfiguration / defaultClientConfig if a proto field is added.
const SessionAwareHeadroom = 2

// SessionAwareTickInterval is the default cadence for target
// recomputation. Sessions live minutes-to-hours; picking a shorter
// interval only adds jitter, not signal.
const SessionAwareTickInterval = 1 * time.Minute

const (
	// defaultDownscaleTicksRequired is the number of consecutive ticks with
	// target < have before removing channels, matching DynamicScaleMonitor's
	// hysteresis so brief session dips do not cause connection churn.
	defaultDownscaleTicksRequired = 3

	// maxRemovePerTick caps the number of channels removed in a single
	// downscale tick, matching DynamicScaleMonitor's MaxRemoveConns default
	// so downscaling happens gradually.
	maxRemovePerTick = 2
)

// sessionScalePool is the narrow surface SessionAwareScaleMonitor needs from
// BigtableChannelPool. Interfaced so unit tests can drive tick() directly
// without dialing real gRPC connections.
type sessionScalePool interface {
	ActiveStreamCount() int
	DrainingCount() int
	Num() int
	addConnections(increaseDelta, maxConns int) bool
	removeLeastStreamedConnections(decreaseDelta, minConns, maxRemoveConns int) bool
}

var _ sessionScalePool = (*BigtableChannelPool)(nil)

// SessionAwareScaleMonitor sizes a BigtableChannelPool from live
// streaming-RPC count instead of RPC load. Complements (and, in the
// session client, replaces) DynamicScaleMonitor. On each tick:
//
//  1. Read pool.ActiveStreamCount() and pool.DrainingCount() — sum of
//     streamingLoad across active (non-draining) connEntries plus the number
//     of channels currently draining. Excluding draining streams prevents
//     evicted channels with live sessions from inflating active demand and
//     driving self-reinforcing over-dialing.
//  2. Read the latest ChannelPoolConfiguration snapshot fed via
//     OnConfig (minServerCount/maxServerCount/perServerSessionCount).
//  3. Compute target = ceil((activeSessions * SessionAwareHeadroom) /
//     perServerSessionCount), clamped to [minServerCount, maxServerCount].
//  4. Grow immediately when target > have, capped so active + draining does
//     not exceed maxServerCount (while still ensuring at least minFloor
//     active connections). Shrink gradually via removeLeastStreamedConnections
//     after defaultDownscaleTicksRequired consecutive ticks with target < have,
//     removing at most maxRemovePerTick channels per shrink step.
//
// Threading model:
//   - OnConfig races with the tick — snapshot is stored atomically.
//   - pool methods and downscaleStreak are accessed from the tick goroutine only.
//   - Start and Stop are serialized via mu; Stop blocks on goroutine
//     exit via the done channel so callers can rely on "no more
//     mutations after Stop returns".
type SessionAwareScaleMonitor struct {
	// TODO: Support DirectAccess fallback pool sizing per
	// ChannelPoolConfiguration.Mode (DirectAccessWithFallback /
	// DirectAccessOnly / CloudPathOnly) in a follow-up.
	pool            sessionScalePool
	config          atomic.Pointer[channelPoolConfigSnapshot]
	tickInterval    time.Duration
	downscaleStreak int

	mu              sync.Mutex
	started         bool
	cancel          context.CancelFunc
	done            chan struct{}
	tickHookEnabled bool
}

// channelPoolConfigSnapshot is the immutable triple loaded on every
// tick, mirroring ChannelPoolConfiguration's sizing fields. Kept together in a
// pointer so the tick reads the tuple atomically — otherwise a config update
// mid-formula could feed a half-old / half-new
// (minServerCount, maxServerCount, perServerSessionCount) into clamp and
// produce a nonsense target.
//
// TODO: Also enforce perServerSessionCount per channel/AFE during session
// stream placement and opportunistic scale-up (matching Java's
// ChannelPoolDpImpl.newStream) in a follow-up; today it drives periodic pool
// sizing here.
type channelPoolConfigSnapshot struct {
	minServerCount        int
	maxServerCount        int
	perServerSessionCount int
}

// NewSessionAwareScaleMonitor constructs a monitor bound to pool.
// Reads pool.ActiveStreamCount() and pool.DrainingCount() on every tick — no
// cross-package closure needed because sessions register as streaming RPCs on
// the pool naturally when they open (bidi stream = one streamingLoad increment
// on the picked connEntry).
func NewSessionAwareScaleMonitor(pool *BigtableChannelPool) *SessionAwareScaleMonitor {
	var sp sessionScalePool
	if pool != nil {
		sp = pool
	}
	return newSessionAwareScaleMonitor(sp)
}

func newSessionAwareScaleMonitor(pool sessionScalePool) *SessionAwareScaleMonitor {
	return &SessionAwareScaleMonitor{
		pool:         pool,
		tickInterval: SessionAwareTickInterval,
		done:         make(chan struct{}),
	}
}

// OnConfig validates and applies a ChannelPoolConfiguration update —
// designed for registration with ClientConfigurationManager.
// AddChannelPoolConfigListener. Unset (zero) fields fall back to
// defaultClientConfig's ChannelConfiguration; if any resolved value is
// non-positive or maxServerCount < minServerCount, OnConfig returns an
// error and leaves any previously stored snapshot untouched.
func (m *SessionAwareScaleMonitor) OnConfig(cfg *spb.SessionClientConfiguration_ChannelPoolConfiguration) error {
	if cfg == nil {
		return fmt.Errorf("bigtable_connpool: ChannelPoolConfiguration cannot be nil")
	}
	defaults := defaultClientConfig.GetSessionConfiguration().GetChannelConfiguration()
	minServers := int(cfg.GetMinServerCount())
	maxServers := int(cfg.GetMaxServerCount())
	perServerSessions := int(cfg.GetPerServerSessionCount())
	if defaults != nil {
		if minServers == 0 {
			minServers = int(defaults.GetMinServerCount())
		}
		if maxServers == 0 {
			maxServers = int(defaults.GetMaxServerCount())
		}
		if perServerSessions == 0 {
			perServerSessions = int(defaults.GetPerServerSessionCount())
		}
	}
	if minServers <= 0 || maxServers <= 0 || perServerSessions <= 0 {
		return fmt.Errorf(
			"bigtable_connpool: ChannelPoolConfiguration values must be positive (min_server_count=%d, max_server_count=%d, per_server_session_count=%d)",
			minServers, maxServers, perServerSessions,
		)
	}
	if maxServers < minServers {
		return fmt.Errorf(
			"bigtable_connpool: ChannelPoolConfiguration max_server_count (%d) must not be less than min_server_count (%d)",
			maxServers, minServers,
		)
	}
	m.config.Store(&channelPoolConfigSnapshot{
		minServerCount:        minServers,
		maxServerCount:        maxServers,
		perServerSessionCount: perServerSessions,
	})
	return nil
}

// Start begins the tick loop under ctx. The goroutine exits when ctx
// is cancelled or Stop is called (both routes close the done channel).
// Safe to call multiple times; subsequent calls after the first are no-ops.
func (m *SessionAwareScaleMonitor) Start(ctx context.Context) {
	m.mu.Lock()
	if m.started {
		m.mu.Unlock()
		return
	}
	m.started = true
	loopCtx, cancel := context.WithCancel(ctx)
	m.cancel = cancel
	tickHook := m.tickHookEnabled
	m.mu.Unlock()

	if tickHook {
		// Test mode: no timer, tests drive tick via TickForTest.
		// Still spawn a small goroutine so Stop / cancel semantics stay
		// uniform with the production path.
		go func() {
			<-loopCtx.Done()
			close(m.done)
		}()
		return
	}
	go m.loop(loopCtx)
}

// Stop cancels the tick goroutine and blocks until it returns. Safe to
// call before Start or more than once (subsequent calls are no-ops).
func (m *SessionAwareScaleMonitor) Stop() {
	m.mu.Lock()
	if !m.started {
		m.mu.Unlock()
		return
	}
	cancel := m.cancel
	m.mu.Unlock()

	cancel()
	<-m.done
}

// TickForTest runs one tick synchronously. Only meaningful for
// instances constructed via NewSessionAwareScaleMonitorForTest — the
// production Start path drives ticks off a timer.
func (m *SessionAwareScaleMonitor) TickForTest() {
	m.tick()
}

// NewSessionAwareScaleMonitorForTest is the test-only constructor that
// disables the internal timer so tests can call TickForTest to drive
// the loop deterministically. Production code should always use
// NewSessionAwareScaleMonitor.
func NewSessionAwareScaleMonitorForTest(pool *BigtableChannelPool) *SessionAwareScaleMonitor {
	m := NewSessionAwareScaleMonitor(pool)
	m.tickHookEnabled = true
	return m
}

func newSessionAwareScaleMonitorForTest(pool sessionScalePool) *SessionAwareScaleMonitor {
	m := newSessionAwareScaleMonitor(pool)
	m.tickHookEnabled = true
	return m
}

// ComputeTarget is the pure sizing function extracted so tests can
// assert the formula in isolation without wiring a real pool. Public
// so external harnesses (e.g. simulators) can call it with the same
// inputs the production monitor sees.
//
//	target = ceil((sessions * SessionAwareHeadroom) / softMax)
//	target = clamp(target, minConns, maxConns)
//
// Non-positive softMax or maxConns, or inverted bounds (minConns > maxConns),
// return 0 — signaling "config not usable yet".
func ComputeTarget(sessions, softMax, minConns, maxConns int) int {
	if softMax <= 0 || maxConns <= 0 || minConns > maxConns {
		return 0
	}
	if minConns < 1 {
		minConns = 1
	}
	if sessions < 0 {
		sessions = 0
	}
	target := (sessions*SessionAwareHeadroom + softMax - 1) / softMax
	if target > maxConns {
		target = maxConns
	}
	if target < minConns {
		target = minConns
	}
	return target
}

func (m *SessionAwareScaleMonitor) loop(ctx context.Context) {
	defer close(m.done)
	ticker := time.NewTicker(m.tickInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.tick()
		}
	}
}

func (m *SessionAwareScaleMonitor) tick() {
	cfg := m.config.Load()
	if cfg == nil || m.pool == nil {
		btopt.Debugf(nil, "bigtable_connpool: SessionAwareScaleMonitor tick: no config yet, skip\n")
		return
	}
	sessions := m.pool.ActiveStreamCount()
	draining := m.pool.DrainingCount()
	target := ComputeTarget(sessions, cfg.perServerSessionCount, cfg.minServerCount, cfg.maxServerCount)
	have := m.pool.Num()

	if target <= 0 {
		m.downscaleStreak = 0
		btopt.Debugf(nil, "bigtable_connpool: SessionAwareScaleMonitor tick: activeStreams=%d draining=%d perServerSessionCount=%d min=%d max=%d target=%d have=%d action=no-op\n",
			sessions, draining, cfg.perServerSessionCount, cfg.minServerCount, cfg.maxServerCount, target, have)
		return
	}

	minFloor := max(cfg.minServerCount, 1)
	action := "no-op"
	var (
		addDelta    int
		growCap     int
		removeDelta int
	)

	switch {
	case target > have:
		m.downscaleStreak = 0
		growCap = max(cfg.maxServerCount-draining, minFloor)
		cappedTarget := min(target, growCap)
		if cappedTarget > have {
			addDelta = cappedTarget - have
			action = "grow"
		} else {
			action = "grow-capped"
		}
	case target < have:
		m.downscaleStreak++
		if m.downscaleStreak >= defaultDownscaleTicksRequired {
			removeDelta = have - target
			action = "shrink"
		} else {
			action = "shrink-pending"
		}
	default:
		m.downscaleStreak = 0
	}

	// One line per tick: inputs + decision. Operators tailing the debug
	// log see the sizer's reasoning without a separate metric.
	btopt.Debugf(nil, "bigtable_connpool: SessionAwareScaleMonitor tick: activeStreams=%d draining=%d perServerSessionCount=%d min=%d max=%d target=%d have=%d downscaleStreak=%d/%d action=%s\n",
		sessions, draining, cfg.perServerSessionCount, cfg.minServerCount, cfg.maxServerCount, target, have, m.downscaleStreak, defaultDownscaleTicksRequired, action)

	switch action {
	case "grow":
		m.pool.addConnections(addDelta, growCap)
	case "shrink":
		m.downscaleStreak = 0
		m.pool.removeLeastStreamedConnections(removeDelta, minFloor, maxRemovePerTick)
	}
}
