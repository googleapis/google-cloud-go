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
	"math"
	"sync"
	"sync/atomic"

	spb "cloud.google.com/go/bigtable/apiv2/bigtablepb"
)

// PoolStats is a snapshot of a session pool's current state, sufficient
// to drive one PoolSizer decision. Values are integers taken at a single
// instant — no windowing, no averaging.
type PoolStats struct {
	ReadyCount    int // sessions handshake-complete and available for checkout
	StartingCount int // sessions mid-open (OpenSession in flight)
	InUseCount    int // sessions with an active vRPC
	PendingCount  int // callers parked at the pool boundary waiting for a session
}

// StatsFetcher returns the current PoolStats. Returning nil signals
// "pool not started yet" and PoolSizer.Decide short-circuits to the
// no-stats branch (no decision made).
type StatsFetcher func() *PoolStats

// PoolSizer calculates the optimal session pool size from a snapshot
// of workload metrics. Decisions are stateless — no windowed peak
// tracking, no scale-down cooldown, no historical state.
//
// The client only ever GROWS the pool proactively: growth fires when
// CheckoutSession sees idle headroom dip below target (proactive fast-path
// scale-up) or when a caller has to park on an empty queue. Shrinkage is
// passive — sessions die when the server closes them (GoAway, maxAge, error)
// and the pool's OnClose decides whether to replace based on the sizer's
// current delta. When the pool is overprovisioned the sizer returns delta < 0,
// OnClose declines the replacement, and the pool shrinks by exactly one.
// Convergence rate is bounded by server-driven session churn.
//
// This design cannot oscillate: the client never proactively kills a
// healthy session, so a burst-then-lull traffic wave whose trough sits
// outside any peak-window cannot trigger a mass prune followed by a
// cold-start scale-up on the next crest.
type PoolSizer struct {
	mu      sync.Mutex
	fetcher StatsFetcher
	// minSessions / maxSessions / headroomPctBits are the authoritative
	// pool-size bounds and headroom ratio. Stored as atomics so hot-path
	// readers (CheckoutSession proactive headroom check, onClosing
	// replace-check, createSession cap) can Load without taking s.mu.
	minSessions     atomic.Int32
	maxSessions     atomic.Int32
	headroomPctBits atomic.Uint64 // math.Float64bits of idle headroom fraction (e.g., 0.50 = 50%)
	newSessionQLen  int           // server-driven per-session pending queue length; divides PendingCount
	minIdleSessions int           // floor on the idle cushion when MinSessions <= 0
}

// defaultMinIdleSessions is the only knob without a matching field on
// the SessionPoolConfiguration proto — a purely client-side cushion
// floor that prevents ceil(0 * HeadroomPct)==0 from starving the
// warmup path. All other fallbacks read from defaultClientConfig so
// there's one place to update when a proto default moves.
const defaultMinIdleSessions = 1

// defaultPoolConfig returns the server-shipped pool configuration
// defaults (headroom, min/max session count, per-session queue length,
// etc.) from defaultClientConfig. Kept as a helper so both NewPoolSizer
// and UpdateConfig read the same table when the server hasn't yet
// supplied a value.
func defaultPoolConfig() *spb.SessionClientConfiguration_SessionPoolConfiguration {
	return defaultClientConfig.GetSessionConfiguration().GetSessionPoolConfiguration()
}

// NewPoolSizer creates a new PoolSizer. headroomPct <= 0 falls back to
// the server-shipped default carried in defaultClientConfig. The
// per-session queue length and MinIdleSessions use the same source /
// built-in floor; UpdateConfig can override any of these once the
// server config lands.
func NewPoolSizer(fetcher StatsFetcher, minSessions, maxSessions int, headroomPct float64) *PoolSizer {
	if headroomPct <= 0 {
		headroomPct = float64(defaultPoolConfig().GetHeadroom())
	}
	s := &PoolSizer{
		fetcher:         fetcher,
		newSessionQLen:  int(defaultPoolConfig().GetNewSessionQueueLength()),
		minIdleSessions: defaultMinIdleSessions,
	}
	s.minSessions.Store(int32(minSessions))
	s.maxSessions.Store(int32(maxSessions))
	s.headroomPctBits.Store(math.Float64bits(headroomPct))
	return s
}

// MinSessions returns the current pool-floor session count. Atomic load;
// safe from any goroutine without taking the sizer lock. Callers that
// need min/max/headroom as a consistent triple should use Decide instead.
func (s *PoolSizer) MinSessions() int { return int(s.minSessions.Load()) }

// MaxSessions returns the current pool-ceiling session count. Atomic
// load; same non-locking contract as MinSessions.
func (s *PoolSizer) MaxSessions() int { return int(s.maxSessions.Load()) }

// UpdateConfig dynamically adjusts the sizer's capacity bounds,
// headroom cushion, and per-session queue length at runtime. Called
// from the server-config listener path; safe against concurrent
// Decide calls via the sizer's own mutex. A nil config is a no-op —
// the listener path is defensive about intermediate zero-valued
// updates during startup.
func (s *PoolSizer) UpdateConfig(config *spb.SessionClientConfiguration_SessionPoolConfiguration) {
	if config == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	// min/max are atomic so hot-path readers (pool gate + snapshot) see
	// the new bound the moment UpdateConfig returns; s.mu still brackets
	// the write with headroom/qlen so a Decide walking the sizer sees a
	// coherent config triple. Omitted/non-positive bounds preserve the
	// current values rather than collapsing MaxSessions to 0.
	minCnt := s.minSessions.Load()
	if config.MinSessionCount > 0 {
		minCnt = config.MinSessionCount
	}
	maxCnt := s.maxSessions.Load()
	if config.MaxSessionCount > 0 {
		maxCnt = config.MaxSessionCount
	}
	if maxCnt < minCnt {
		maxCnt = minCnt
	}
	s.minSessions.Store(minCnt)
	s.maxSessions.Store(maxCnt)
	// Mirror the constructor guard: a zero or negative headroom from
	// the server would render as HeadroomPct=0 on the loadz trace and
	// collapse IdleHeadroom to the MinIdleSessions floor — the pool
	// still works but operators would see a confusing decision trace.
	// Fall back to the same default the constructor uses.
	if hp := float64(config.Headroom); hp > 0 {
		s.headroomPctBits.Store(math.Float64bits(hp))
	} else {
		s.headroomPctBits.Store(math.Float64bits(float64(defaultPoolConfig().GetHeadroom())))
	}
	if nsql := int(config.GetNewSessionQueueLength()); nsql > 0 {
		s.newSessionQLen = nsql
	}
}

// NeedsProactiveScaleUp is a lock-free fast-path predicate mirroring Decide's
// scale-up branch when PendingCount == 0. Callers pass the current ready,
// idle, and starting session counts; it returns true when desired capacity
// exceeds eventual capacity (ready + starting), signaling that Tick should be
// kicked proactively before idle sessions drop to zero.
func (s *PoolSizer) NeedsProactiveScaleUp(ready, idle, starting int) bool {
	if starting < 0 {
		starting = 0
	}
	maxSess := int(s.maxSessions.Load())
	if ready+starting >= maxSess {
		return false
	}
	inUse := ready - idle
	if inUse < 0 {
		inUse = 0
	}
	minIdle := int(s.minSessions.Load())
	if minIdle < s.minIdleSessions {
		minIdle = s.minIdleSessions
	}
	headroom := math.Float64frombits(s.headroomPctBits.Load())
	wantIdle := int(math.Ceil(float64(inUse) * headroom))
	if wantIdle < minIdle {
		wantIdle = minIdle
	}
	return idle+starting < wantIdle
}

// ScaleDecision is the full trace from one Decide() evaluation. Every
// input, every intermediate, plus the final delta and the branch it
// landed in — surfaced in ScalingEvent so operators can answer "WHY
// did the sizer choose this?" without re-running the math by hand.
type ScaleDecision struct {
	// Inputs (copy of PoolStats at the moment of decision)
	ReadyCount    int
	StartingCount int
	InUseCount    int
	PendingCount  int // pool-boundary waiters

	// Sizer config snapshot
	MinSessions     int
	MaxSessions     int
	HeadroomPct     float64
	NewSessionQLen  int
	MinIdleSessions int

	// Intermediates
	EffectivePending  int // ceil(PendingCount / NewSessionQLen)
	SessionsInUse     int // InUseCount + EffectivePending
	IdleHeadroom      int // max(MinIdleSessions, ceil(SessionsInUse * HeadroomPct))
	DesiredRaw        int // SessionsInUse + IdleHeadroom (pre-clamp)
	DesiredCapacity   int // clamped to [MinSessions, MaxSessions]
	ImmediateCapacity int // ReadyCount
	EventualCapacity  int // ReadyCount + StartingCount

	// Final decision
	Delta  int    // desired − eventual (scale-up) or desired − immediate (scale-down); 0 otherwise
	Branch string // "scale-up" | "scale-down" | "dead-band" | "no-stats"
}

// GetScaleDelta is a thin wrapper around Decide() that returns only
// the final delta — for callers that don't need the trace.
func (s *PoolSizer) GetScaleDelta() int {
	return s.Decide().Delta
}

// Decide computes a full ScaleDecision from the current snapshot.
//
// Branch semantics:
//   - scale-up   (Delta > 0): desired capacity exceeds what will be
//     available once starting sessions finish. Caller SHOULD create
//     Delta new sessions.
//   - scale-down (Delta < 0): desired capacity is below what's already
//     ready. Caller MUST NOT proactively kill sessions to close the
//     gap — that's the whole point of the passive-shrink design. This
//     branch is advisory: OnClose reads the delta and lets the pool
//     shrink by one (per closed session) when the sign is negative.
//   - dead-band  (Delta == 0): desired sits between immediate and
//     eventual capacity — do nothing; in-flight starts will absorb any
//     pending demand.
//   - no-stats:  the StatsFetcher returned nil (pool not started yet).
func (s *PoolSizer) Decide() ScaleDecision {
	// Call the fetcher BEFORE acquiring s.mu — the fetcher runs
	// pool-owned code that may take the pool's own mutex, and holding
	// two mutexes across a callback is a lock-inversion trap. Fetcher
	// is read-only after construction so this races nothing. A nil
	// fetcher short-circuits to no-stats (defensive; production
	// always passes one).
	var stats *PoolStats
	if s.fetcher != nil {
		stats = s.fetcher()
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	headroom := math.Float64frombits(s.headroomPctBits.Load())
	minSessions := int(s.minSessions.Load())
	minIdle := minSessions
	if minIdle < s.minIdleSessions {
		minIdle = s.minIdleSessions
	}
	d := ScaleDecision{
		MinSessions:     minSessions,
		MaxSessions:     int(s.maxSessions.Load()),
		HeadroomPct:     headroom,
		NewSessionQLen:  s.newSessionQLen,
		MinIdleSessions: minIdle,
	}

	if stats == nil {
		d.Branch = "no-stats"
		return d
	}
	d.ReadyCount = stats.ReadyCount
	d.StartingCount = stats.StartingCount
	d.InUseCount = stats.InUseCount
	d.PendingCount = stats.PendingCount

	// effectivePending = ceil(PendingCount / NewSessionQueueLength) via
	// integer arithmetic: (a + b - 1) / b for non-negative a. Waiters
	// at the pool boundary become the number of *sessions* we'd need
	// to open to drain them (each new session can absorb up to
	// NewSessionQLen concurrent vRPCs).
	divisor := s.newSessionQLen
	if divisor <= 0 {
		divisor = int(defaultPoolConfig().GetNewSessionQueueLength())
	}
	d.EffectivePending = (stats.PendingCount + divisor - 1) / divisor
	d.SessionsInUse = stats.InUseCount + d.EffectivePending

	// Idle headroom as a fraction of in-use, floored at MinIdleSessions
	// (= max(MinSessions, defaultMinIdleSessions)) so MinSessionCount acts
	// as the minimum idle cushion on top of active demand. Kept as math.Ceil
	// on a float multiply — HeadroomPct is a fraction (e.g. 0.50), not a
	// discrete count, so the integer-ceil trick doesn't apply cleanly.
	d.IdleHeadroom = int(math.Ceil(float64(d.SessionsInUse) * headroom))
	if d.IdleHeadroom < minIdle {
		d.IdleHeadroom = minIdle
	}
	d.DesiredRaw = d.SessionsInUse + d.IdleHeadroom
	d.DesiredCapacity = clamp(d.DesiredRaw, d.MinSessions, d.MaxSessions)

	d.ImmediateCapacity = stats.ReadyCount
	d.EventualCapacity = stats.ReadyCount + stats.StartingCount

	switch {
	case d.DesiredCapacity > d.EventualCapacity:
		d.Delta = d.DesiredCapacity - d.EventualCapacity
		d.Branch = "scale-up"
	case d.DesiredCapacity < d.ImmediateCapacity:
		d.Delta = d.DesiredCapacity - d.ImmediateCapacity // negative; ADVISORY
		d.Branch = "scale-down"
	default:
		d.Branch = "dead-band"
	}
	return d
}

func clamp(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
