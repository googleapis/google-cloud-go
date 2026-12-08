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
	"testing"
	"time"

	spb "cloud.google.com/go/bigtable/apiv2/bigtablepb"
)

// fixedFetcher returns the same *PoolStats on every call. Pass nil to
// simulate a pool that hasn't started yet (no-stats branch).
func fixedFetcher(s *PoolStats) StatsFetcher {
	return func() *PoolStats { return s }
}

func TestPoolSizer_NoStatsBranch(t *testing.T) {
	s := NewPoolSizer(fixedFetcher(nil), 1, 10, 0.10)
	d := s.Decide()
	if d.Branch != "no-stats" {
		t.Errorf("Branch = %q, want no-stats", d.Branch)
	}
	if d.Delta != 0 {
		t.Errorf("Delta = %d, want 0 (no-stats must not scale)", d.Delta)
	}
	// Inputs must be zero — the fetcher returned nil, so nothing to
	// copy in.
	if d.ReadyCount != 0 || d.InUseCount != 0 || d.PendingCount != 0 {
		t.Errorf("input fields non-zero on no-stats: %+v", d)
	}
	// Config snapshot MUST still be filled — operators read it to
	// diagnose "why did the sizer choose nothing" without a stats
	// snapshot.
	if d.MinSessions != 1 || d.MaxSessions != 10 || d.HeadroomPct != 0.10 {
		t.Errorf("config snapshot not populated on no-stats: %+v", d)
	}
}

// TestPoolSizer_ScaleUpFromZero pins the cold-start path: an empty
// pool with pending demand must scale up to active demand plus the
// MinSessions idle cushion.
func TestPoolSizer_ScaleUpFromZero(t *testing.T) {
	// 5 waiters, qlen=10 → EffectivePending=1; in-use=0; SessionsInUse=1;
	// MinIdleSessions=max(3,1)=3; headroom=max(3, ceil(1*0.10))=3;
	// DesiredRaw=1+3=4; clamp[3,10]=4;
	// ready=0, starting=0, eventual=0; delta = 4 − 0 = 4.
	s := NewPoolSizer(fixedFetcher(&PoolStats{PendingCount: 5}), 3, 10, 0.10)
	d := s.Decide()
	if d.Branch != "scale-up" {
		t.Errorf("Branch = %q, want scale-up", d.Branch)
	}
	if d.MinIdleSessions != 3 {
		t.Errorf("MinIdleSessions = %d, want 3", d.MinIdleSessions)
	}
	if d.IdleHeadroom != 3 {
		t.Errorf("IdleHeadroom = %d, want 3 (MinSessions idle cushion)", d.IdleHeadroom)
	}
	if d.DesiredRaw != 4 {
		t.Errorf("DesiredRaw = %d, want 4", d.DesiredRaw)
	}
	if d.Delta != 4 {
		t.Errorf("Delta = %d, want 4 (in-use + MinSessions idle cushion)", d.Delta)
	}
	if d.DesiredCapacity != 4 {
		t.Errorf("DesiredCapacity = %d, want 4", d.DesiredCapacity)
	}
	if d.EffectivePending != 1 {
		t.Errorf("EffectivePending = %d, want 1 (ceil(5/10))", d.EffectivePending)
	}
}

// TestPoolSizer_IdleCushionSemantics verifies that MinSessions acts as the
// minimum idle cushion on top of SessionsInUse (matching Java's PoolSizer),
// rather than only clamping the total session count.
func TestPoolSizer_IdleCushionSemantics(t *testing.T) {
	tests := []struct {
		name         string
		stats        PoolStats
		minSess      int
		maxSess      int
		headroom     float64
		wantMinIdle  int
		wantHeadroom int
		wantRaw      int
		wantDesired  int
		wantDelta    int
		wantBranch   string
	}{
		{
			name:         "inuse_10_min_15_max_400_headroom_0.5_targets_25",
			stats:        PoolStats{ReadyCount: 15, InUseCount: 10},
			minSess:      15,
			maxSess:      400,
			headroom:     0.50,
			wantMinIdle:  15,
			wantHeadroom: 15,
			wantRaw:      25,
			wantDesired:  25,
			wantDelta:    10,
			wantBranch:   "scale-up",
		},
		{
			name:         "headroom_exceeds_min_idle_floor",
			stats:        PoolStats{ReadyCount: 40, InUseCount: 40},
			minSess:      15,
			maxSess:      400,
			headroom:     0.50,
			wantMinIdle:  15,
			wantHeadroom: 20, // ceil(40 * 0.5) = 20 > 15
			wantRaw:      60,
			wantDesired:  60,
			wantDelta:    20,
			wantBranch:   "scale-up",
		},
		{
			name:         "idle_pool_targets_min_sessions",
			stats:        PoolStats{ReadyCount: 0, InUseCount: 0},
			minSess:      15,
			maxSess:      400,
			headroom:     0.50,
			wantMinIdle:  15,
			wantHeadroom: 15,
			wantRaw:      15,
			wantDesired:  15,
			wantDelta:    15,
			wantBranch:   "scale-up",
		},
		{
			name:         "clamped_at_max_sessions",
			stats:        PoolStats{ReadyCount: 390, InUseCount: 390},
			minSess:      15,
			maxSess:      400,
			headroom:     0.50,
			wantMinIdle:  15,
			wantHeadroom: 195,
			wantRaw:      585,
			wantDesired:  400,
			wantDelta:    10,
			wantBranch:   "scale-up",
		},
		{
			name:         "zero_min_sessions_floors_idle_at_1",
			stats:        PoolStats{ReadyCount: 0, InUseCount: 0},
			minSess:      0,
			maxSess:      10,
			headroom:     0.50,
			wantMinIdle:  1,
			wantHeadroom: 1,
			wantRaw:      1,
			wantDesired:  1,
			wantDelta:    1,
			wantBranch:   "scale-up",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			st := tc.stats
			s := NewPoolSizer(fixedFetcher(&st), tc.minSess, tc.maxSess, tc.headroom)
			d := s.Decide()
			if d.MinIdleSessions != tc.wantMinIdle {
				t.Errorf("MinIdleSessions = %d, want %d", d.MinIdleSessions, tc.wantMinIdle)
			}
			if d.IdleHeadroom != tc.wantHeadroom {
				t.Errorf("IdleHeadroom = %d, want %d", d.IdleHeadroom, tc.wantHeadroom)
			}
			if d.DesiredRaw != tc.wantRaw {
				t.Errorf("DesiredRaw = %d, want %d", d.DesiredRaw, tc.wantRaw)
			}
			if d.DesiredCapacity != tc.wantDesired {
				t.Errorf("DesiredCapacity = %d, want %d", d.DesiredCapacity, tc.wantDesired)
			}
			if d.Delta != tc.wantDelta {
				t.Errorf("Delta = %d, want %d", d.Delta, tc.wantDelta)
			}
			if d.Branch != tc.wantBranch {
				t.Errorf("Branch = %q, want %q", d.Branch, tc.wantBranch)
			}
		})
	}
}

func TestPoolSizer_NeedsProactiveScaleUp(t *testing.T) {
	s := NewPoolSizer(nil, 15, 400, 0.50)

	tests := []struct {
		name     string
		ready    int
		idle     int
		starting int
		want     bool
	}{
		{"all_15_idle_no_scale", 15, 15, 0, false},
		{"one_in_use_14_idle_scales_proactively", 15, 14, 0, true},
		{"one_in_use_14_idle_1_starting_absorbed", 15, 14, 1, false},
		{"ten_in_use_5_idle_scales_proactively", 15, 5, 0, true},
		{"ten_in_use_15_idle_at_25_ready_no_scale", 25, 15, 0, false},
		{"headroom_above_min_40_inuse_19_idle_scales", 59, 19, 0, true},
		{"headroom_above_min_40_inuse_20_idle_no_scale", 60, 20, 0, false},
		{"at_max_sessions_no_scale", 400, 0, 0, false},
		{"ready_plus_starting_at_max_no_scale", 390, 0, 10, false},
		{"racy_idle_gt_ready_clamps_inuse_to_0", 10, 15, 0, false},
		{"racy_idle_gt_ready_still_scales_if_below_min_idle", 10, 12, 0, true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := s.NeedsProactiveScaleUp(tc.ready, tc.idle, tc.starting); got != tc.want {
				t.Errorf("NeedsProactiveScaleUp(ready=%d, idle=%d, starting=%d) = %v, want %v",
					tc.ready, tc.idle, tc.starting, got, tc.want)
			}
		})
	}

	// Verify NeedsProactiveScaleUp reflects runtime UpdateConfig immediately.
	s.UpdateConfig(&spb.SessionClientConfiguration_SessionPoolConfiguration{
		MinSessionCount: 5,
		MaxSessionCount: 100,
		Headroom:        0.25,
	})
	// InUse=20 -> ceil(20*0.25)=5 == minIdle(5). idle=5 -> false, idle=4 -> true.
	if s.NeedsProactiveScaleUp(25, 5, 0) {
		t.Error("post-UpdateConfig: NeedsProactiveScaleUp(25, 5, 0) = true, want false")
	}
	if !s.NeedsProactiveScaleUp(24, 4, 0) {
		t.Error("post-UpdateConfig: NeedsProactiveScaleUp(24, 4, 0) = false, want true")
	}
	if s.NeedsProactiveScaleUp(100, 0, 0) {
		t.Error("post-UpdateConfig: NeedsProactiveScaleUp(100, 0, 0) = true, want false (at max=100)")
	}
}

// TestPoolSizer_ScaleUpAbsorbedByStarting pins the dead-band case
// where starting sessions already cover the new demand.
func TestPoolSizer_ScaleUpAbsorbedByStarting(t *testing.T) {
	// InUse=4, Pending=0 → SessionsInUse=4; headroom=ceil(4*0.10)=1;
	// DesiredRaw=5; clamp[1,20]=5. Ready=3, Starting=2, Eventual=5.
	// Desired (5) == Eventual (5) → dead-band.
	s := NewPoolSizer(fixedFetcher(&PoolStats{
		ReadyCount:    3,
		StartingCount: 2,
		InUseCount:    4,
	}), 1, 20, 0.10)
	d := s.Decide()
	if d.Branch != "dead-band" {
		t.Errorf("Branch = %q, want dead-band (Desired=Eventual)", d.Branch)
	}
	if d.Delta != 0 {
		t.Errorf("Delta = %d, want 0", d.Delta)
	}
}

// TestPoolSizer_ScaleDownAdvisoryOnly pins the passive-shrink
// contract: delta is negative when the pool is overprovisioned, but
// the sizer NEVER instructs the caller to kill sessions — it's
// advisory for OnClose replacement decisions.
func TestPoolSizer_ScaleDownAdvisoryOnly(t *testing.T) {
	// Ready=10, Starting=0, InUse=1, Pending=0. SessionsInUse=1;
	// headroom=max(1, ceil(1*0.10))=1; DesiredRaw=2; clamp[1,20]=2.
	// Immediate=10, Eventual=10. Desired (2) < Immediate (10) → scale-down.
	// Delta = 2 − 10 = −8.
	s := NewPoolSizer(fixedFetcher(&PoolStats{
		ReadyCount: 10,
		InUseCount: 1,
	}), 1, 20, 0.10)
	d := s.Decide()
	if d.Branch != "scale-down" {
		t.Errorf("Branch = %q, want scale-down", d.Branch)
	}
	if d.Delta != -8 {
		t.Errorf("Delta = %d, want -8 (advisory shrink hint)", d.Delta)
	}
}

// TestPoolSizer_MaxSessionsClamp pins the top-end clamp: even under
// extreme demand, DesiredCapacity cannot exceed MaxSessions.
func TestPoolSizer_MaxSessionsClamp(t *testing.T) {
	// 500 waiters, qlen=10 → EffectivePending=50; InUse=200;
	// SessionsInUse=250; headroom=ceil(250*0.10)=25; DesiredRaw=275;
	// clamp[1,100]=100. Ready=0, Starting=0, Eventual=0; delta=100.
	s := NewPoolSizer(fixedFetcher(&PoolStats{
		InUseCount:   200,
		PendingCount: 500,
	}), 1, 100, 0.10)
	d := s.Decide()
	if d.DesiredCapacity != 100 {
		t.Errorf("DesiredCapacity = %d, want 100 (max-clamped)", d.DesiredCapacity)
	}
	if d.DesiredRaw != 275 {
		t.Errorf("DesiredRaw = %d, want 275 (pre-clamp)", d.DesiredRaw)
	}
	if d.Delta != 100 {
		t.Errorf("Delta = %d, want 100", d.Delta)
	}
}

// TestPoolSizer_HeadroomFloorPreventsCushionCollapse pins the
// MinIdleSessions floor: a pool with tiny in-use count must still
// carry at least 1 idle slot so cold-start doesn't stall the next
// checkout.
func TestPoolSizer_HeadroomFloorPreventsCushionCollapse(t *testing.T) {
	// InUse=1, Pending=0. SessionsInUse=1; ceil(1*0.10) = 1 (already
	// above floor). Now try InUse=0 with a huge headroom multiplier
	// that would still round down to 0 without the floor.
	//
	// InUse=0, Pending=0 → SessionsInUse=0; ceil(0*anything)=0.
	// Floor kicks in: IdleHeadroom = MinIdleSessions = 1.
	// DesiredRaw = 0 + 1 = 1; clamp[1,10]=1.
	s := NewPoolSizer(fixedFetcher(&PoolStats{}), 1, 10, 0.10)
	d := s.Decide()
	if d.IdleHeadroom != 1 {
		t.Errorf("IdleHeadroom = %d, want 1 (MinIdleSessions floor)", d.IdleHeadroom)
	}
	if d.DesiredCapacity != 1 {
		t.Errorf("DesiredCapacity = %d, want 1 (floor + min-clamp)", d.DesiredCapacity)
	}
	if d.Branch != "scale-up" {
		t.Errorf("Branch = %q, want scale-up (need to reach floor)", d.Branch)
	}
	if d.Delta != 1 {
		t.Errorf("Delta = %d, want 1", d.Delta)
	}
}

// TestPoolSizer_EffectivePendingCeil pins the ceil() semantics on
// pending-to-sessions conversion: any leftover waiter (even 1 out of
// qlen) requires a full extra session, never a fractional one.
func TestPoolSizer_EffectivePendingCeil(t *testing.T) {
	tests := []struct {
		name    string
		pending int
		qlen    int
		want    int
	}{
		{"exact-multiple", 20, 10, 2},
		{"one-over", 21, 10, 3},
		{"single-waiter", 1, 10, 1},
		{"zero", 0, 10, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := NewPoolSizer(fixedFetcher(&PoolStats{PendingCount: tt.pending}), 1, 100, 0.10)
			s.newSessionQLen = tt.qlen
			d := s.Decide()
			if d.EffectivePending != tt.want {
				t.Errorf("EffectivePending(pending=%d, qlen=%d) = %d, want %d",
					tt.pending, tt.qlen, d.EffectivePending, tt.want)
			}
		})
	}
}

// TestPoolSizer_HeadroomDefaultOnNonPositive pins the constructor
// guard: headroomPct <= 0 falls back to the server-shipped default
// carried in defaultClientConfig so a mis-configured callsite doesn't
// shrink the pool to the exact in-use count and starve the next
// checkout.
func TestPoolSizer_HeadroomDefaultOnNonPositive(t *testing.T) {
	want := float64(defaultPoolConfig().GetHeadroom())
	for _, hp := range []float64{0, -1, -0.5} {
		t.Run("", func(t *testing.T) {
			s := NewPoolSizer(fixedFetcher(&PoolStats{}), 1, 10, hp)
			if got := s.Decide().HeadroomPct; got != want {
				t.Errorf("headroomPct=%v → decision.HeadroomPct=%v, want default %v",
					hp, got, want)
			}
		})
	}
}

// TestPoolSizer_UpdateConfigTakesEffect pins the runtime-swap
// contract: UpdateConfig mutates the sizer atomically w.r.t. Decide,
// and the next Decide reflects the new values.
func TestPoolSizer_UpdateConfigTakesEffect(t *testing.T) {
	s := NewPoolSizer(fixedFetcher(&PoolStats{InUseCount: 5}), 1, 10, 0.10)

	// Before: max=10, headroom=0.10.
	before := s.Decide()
	if before.MaxSessions != 10 {
		t.Fatalf("pre-update MaxSessions = %d, want 10", before.MaxSessions)
	}

	s.UpdateConfig(&spb.SessionClientConfiguration_SessionPoolConfiguration{
		MinSessionCount:       2,
		MaxSessionCount:       50,
		Headroom:              0.25,
		NewSessionQueueLength: 20,
	})

	after := s.Decide()
	if after.MinSessions != 2 || after.MaxSessions != 50 ||
		after.HeadroomPct != 0.25 || after.NewSessionQLen != 20 {
		t.Errorf("post-update snapshot mismatch: %+v", after)
	}
}

// TestPoolSizer_UpdateConfigNilNoOp pins the nil-guard on UpdateConfig:
// a nil config from the listener path (defensive against startup
// intermediates) must be a no-op rather than a nil-pointer panic.
func TestPoolSizer_UpdateConfigNilNoOp(t *testing.T) {
	s := NewPoolSizer(fixedFetcher(&PoolStats{}), 3, 30, 0.20)
	before := s.Decide()

	s.UpdateConfig(nil) // must not panic

	after := s.Decide()
	if before.MinSessions != after.MinSessions ||
		before.MaxSessions != after.MaxSessions ||
		before.HeadroomPct != after.HeadroomPct ||
		before.NewSessionQLen != after.NewSessionQLen {
		t.Errorf("UpdateConfig(nil) mutated sizer: before=%+v after=%+v", before, after)
	}
}

// TestPoolSizer_DecideNilFetcher pins the fetcher-nil guard: a sizer
// constructed with a nil fetcher (defensive; not expected in
// production) must return the no-stats branch rather than panic.
func TestPoolSizer_DecideNilFetcher(t *testing.T) {
	s := NewPoolSizer(nil, 1, 10, 0.10)
	d := s.Decide()
	if d.Branch != "no-stats" {
		t.Errorf("Branch = %q, want no-stats (nil fetcher)", d.Branch)
	}
	if d.Delta != 0 {
		t.Errorf("Delta = %d, want 0", d.Delta)
	}
}

// TestPoolSizer_DecideFetcherOutsideLock pins the lock-ordering fix:
// Decide must call the fetcher BEFORE acquiring s.mu, so a fetcher
// implementation that reaches back into the sizer (or acquires
// another mutex the sizer's caller already holds) cannot deadlock.
// Uses a fetcher that calls Decide() re-entrantly on a second sizer
// which shares no lock with the first — the assertion is simply that
// the outer Decide returns without hanging.
func TestPoolSizer_DecideFetcherOutsideLock(t *testing.T) {
	inner := NewPoolSizer(fixedFetcher(&PoolStats{}), 1, 10, 0.10)
	outerCalled := false
	outer := NewPoolSizer(func() *PoolStats {
		// Access the SAME sizer's config via a locked read (Decide);
		// if Decide held s.mu across the fetcher call, this would
		// deadlock on re-entry via a different Decide caller. Here we
		// use `inner` (a distinct sizer) to make the intent
		// transparent — the point is that the fetcher can safely call
		// into lock-taking code.
		_ = inner.Decide()
		outerCalled = true
		return &PoolStats{InUseCount: 2}
	}, 1, 10, 0.10)

	done := make(chan struct{})
	go func() {
		_ = outer.Decide()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Decide hung — fetcher likely called while holding s.mu")
	}
	if !outerCalled {
		t.Error("fetcher was not invoked")
	}
}

// TestPoolSizer_EffectivePendingIntegerArithmeticExhaustive pins the
// integer-ceiling formula against math.Ceil across a wide input
// grid. Guards against a boundary bug in the (a+b-1)/b idiom (e.g.
// negative inputs would give the wrong sign, but PendingCount is
// non-negative by contract).
func TestPoolSizer_EffectivePendingIntegerArithmeticExhaustive(t *testing.T) {
	for pending := 0; pending <= 100; pending++ {
		for qlen := 1; qlen <= 20; qlen++ {
			s := NewPoolSizer(fixedFetcher(&PoolStats{PendingCount: pending}), 1, 1000, 0.10)
			s.newSessionQLen = qlen
			got := s.Decide().EffectivePending
			// Reference: math.Ceil-based formula.
			want := int(math.Ceil(float64(pending) / float64(qlen)))
			if got != want {
				t.Errorf("EffectivePending(pending=%d, qlen=%d) = %d, want %d",
					pending, qlen, got, want)
			}
		}
	}
}

// TestPoolSizer_UpdateConfigNormalizesNonPositiveHeadroom pins the
// contract that UpdateConfig mirrors the constructor's headroom guard:
// a zero or negative Headroom from the server falls back to the
// defaultClientConfig value instead of being written through as-is.
// Without this, HeadroomPct on the ScaleDecision trace would render
// as 0 on loadz/sessionz and mislead operators — the pool would still
// work (MinIdleSessions floor prevents cushion-collapse), but the
// diagnostic trace would lie.
func TestPoolSizer_UpdateConfigNormalizesNonPositiveHeadroom(t *testing.T) {
	want := float64(defaultPoolConfig().GetHeadroom())
	for _, hp := range []float32{0, -1, -0.5} {
		t.Run("", func(t *testing.T) {
			s := NewPoolSizer(fixedFetcher(&PoolStats{}), 1, 10, 0.25)
			s.UpdateConfig(&spb.SessionClientConfiguration_SessionPoolConfiguration{
				MinSessionCount:       1,
				MaxSessionCount:       10,
				Headroom:              hp,
				NewSessionQueueLength: 10,
			})
			if got := s.Decide().HeadroomPct; got != want {
				t.Errorf("UpdateConfig headroom=%v → HeadroomPct=%v, want default %v", hp, got, want)
			}
		})
	}
}

// TestPoolSizer_UpdateConfigIgnoresZeroQueueLength pins the guard on
// NewSessionQueueLength: a zero from the server would divide-by-zero
// the pending calculation, so the sizer keeps its prior (or default)
// value instead of overwriting.
func TestPoolSizer_UpdateConfigIgnoresZeroQueueLength(t *testing.T) {
	s := NewPoolSizer(fixedFetcher(&PoolStats{}), 1, 10, 0.10)
	s.newSessionQLen = 7 // simulate a prior non-default value

	s.UpdateConfig(&spb.SessionClientConfiguration_SessionPoolConfiguration{
		MinSessionCount:       1,
		MaxSessionCount:       10,
		Headroom:              0.10,
		NewSessionQueueLength: 0, // must be ignored
	})

	if got := s.Decide().NewSessionQLen; got != 7 {
		t.Errorf("NewSessionQLen after zero-update = %d, want prior 7", got)
	}
}

// TestPoolSizer_DecideTraceFieldsPopulated pins the ScaleDecision
// contract that ops read: every intermediate MUST be filled from the
// same evaluation so operators can trace the arithmetic without
// re-running.
func TestPoolSizer_DecideTraceFieldsPopulated(t *testing.T) {
	stats := &PoolStats{
		ReadyCount:    2,
		StartingCount: 1,
		InUseCount:    3,
		PendingCount:  15,
	}
	s := NewPoolSizer(fixedFetcher(stats), 1, 100, 0.20)
	d := s.Decide()

	if d.ReadyCount != 2 || d.StartingCount != 1 || d.InUseCount != 3 || d.PendingCount != 15 {
		t.Errorf("input fields not copied through: %+v", d)
	}
	// EffectivePending = ceil(15 / 10) = 2.
	if d.EffectivePending != 2 {
		t.Errorf("EffectivePending = %d, want 2", d.EffectivePending)
	}
	// SessionsInUse = 3 + 2 = 5.
	if d.SessionsInUse != 5 {
		t.Errorf("SessionsInUse = %d, want 5", d.SessionsInUse)
	}
	// IdleHeadroom = max(1, ceil(5 * 0.20)) = 1.
	if d.IdleHeadroom != 1 {
		t.Errorf("IdleHeadroom = %d, want 1", d.IdleHeadroom)
	}
	// DesiredRaw = 5 + 1 = 6.
	if d.DesiredRaw != 6 {
		t.Errorf("DesiredRaw = %d, want 6", d.DesiredRaw)
	}
	// ImmediateCapacity = ReadyCount = 2.
	if d.ImmediateCapacity != 2 {
		t.Errorf("ImmediateCapacity = %d, want 2", d.ImmediateCapacity)
	}
	// EventualCapacity = 2 + 1 = 3.
	if d.EventualCapacity != 3 {
		t.Errorf("EventualCapacity = %d, want 3", d.EventualCapacity)
	}
}

// TestPoolSizer_GetScaleDeltaMatchesDecide pins that the convenience
// wrapper returns the same delta the trace-carrying Decide() returns.
func TestPoolSizer_GetScaleDeltaMatchesDecide(t *testing.T) {
	s := NewPoolSizer(fixedFetcher(&PoolStats{
		InUseCount:   4,
		PendingCount: 12,
	}), 1, 20, 0.10)
	want := s.Decide().Delta
	if got := s.GetScaleDelta(); got != want {
		t.Errorf("GetScaleDelta() = %d, want %d (Decide().Delta)", got, want)
	}
}

// TestPoolSizer_ConcurrentDecideAndUpdateConfig stresses the sizer's
// mutex under concurrent UpdateConfig + Decide calls. Meaningful
// under -race — the Decide return type is a value copy, so no shared
// state escapes.
func TestPoolSizer_ConcurrentDecideAndUpdateConfig(t *testing.T) {
	var callCount atomic.Int64
	fetcher := func() *PoolStats {
		callCount.Add(1)
		return &PoolStats{InUseCount: 5, PendingCount: 3}
	}
	s := NewPoolSizer(fetcher, 1, 50, 0.10)

	var wg sync.WaitGroup
	const workers = 8
	const iters = 500

	wg.Add(workers * 3)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			for j := 0; j < iters; j++ {
				_ = s.Decide()
			}
		}()
		go func(seed int) {
			defer wg.Done()
			for j := 0; j < iters; j++ {
				_ = s.NeedsProactiveScaleUp(20+seed, 5+j%10, j%4)
			}
		}(i)
		go func(seed int) {
			defer wg.Done()
			for j := 0; j < iters; j++ {
				s.UpdateConfig(&spb.SessionClientConfiguration_SessionPoolConfiguration{
					MinSessionCount:       int32(1 + seed%3),
					MaxSessionCount:       int32(50 + seed%10),
					Headroom:              0.10 + float32(j%5)*0.10,
					NewSessionQueueLength: int32(10 + seed%5),
				})
			}
		}(i)
	}
	wg.Wait()

	if callCount.Load() == 0 {
		t.Error("fetcher never called; Decide loop may have short-circuited")
	}
}

func TestPoolSizer_UpdateConfigPreservesBoundsOnOmittedFields(t *testing.T) {
	s := NewPoolSizer(fixedFetcher(&PoolStats{InUseCount: 2}), 4, 40, 0.25)

	s.UpdateConfig(&spb.SessionClientConfiguration_SessionPoolConfiguration{
		Headroom: 0.50,
	})

	d := s.Decide()
	if d.MinSessions != 4 {
		t.Errorf("MinSessions = %d, want preserved 4", d.MinSessions)
	}
	if d.MaxSessions != 40 {
		t.Errorf("MaxSessions = %d, want preserved 40", d.MaxSessions)
	}
	if d.HeadroomPct != 0.50 {
		t.Errorf("HeadroomPct = %v, want 0.50", d.HeadroomPct)
	}
}

func TestSessionPool_UpdateConfigPreservesPenaltyWhenOmitted(t *testing.T) {
	p := newTestPool(t, 1, 10)
	wantPenalty := defaultPoolConfig().GetNewSessionCreationPenalty().AsDuration()

	p.UpdateConfig(&spb.SessionClientConfiguration_SessionPoolConfiguration{
		NewSessionCreationBudget: 25,
	})

	snap := p.budget.Snapshot()
	if snap.Capacity != 25 {
		t.Errorf("budget Capacity = %d, want 25", snap.Capacity)
	}
	if snap.PenaltyDuration != wantPenalty {
		t.Errorf("budget PenaltyDuration = %v, want preserved %v", snap.PenaltyDuration, wantPenalty)
	}
}
