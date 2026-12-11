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
	"sync/atomic"
	"testing"
	"time"

	spb "cloud.google.com/go/bigtable/apiv2/bigtablepb"
	btopt "cloud.google.com/go/bigtable/internal/option"
)

// TestComputeTarget_FormulaAndClamps exercises the pure sizing function
// across the corner cases the monitor relies on: cold-start (0 sessions
// -> min), typical scale-up (crosses softMax boundary), overflow clamp
// (target > max), and unusable configs (softMax<=0, max<=0, min>max).
func TestComputeTarget_FormulaAndClamps(t *testing.T) {
	cases := []struct {
		name              string
		sessions          int
		softMax, min, max int
		want              int
	}{
		{"cold-start-min", 0, 4, 2, 8, 2},
		{"one-session-min", 1, 4, 2, 8, 2},
		{"headroom-boundary", 4, 4, 2, 8, 2},
		{"crosses-softmax", 8, 4, 2, 8, 4},
		{"grows-to-mid", 12, 4, 2, 8, 6},
		{"clamps-at-max", 32, 4, 2, 8, 8},
		{"clamps-at-max-way-over", 1000, 4, 2, 8, 8},
		{"softmax-zero-returns-zero", 100, 0, 2, 8, 0},
		{"softmax-negative-returns-zero", 100, -1, 2, 8, 0},
		{"max-zero-returns-zero", 10, 4, 0, 0, 0},
		{"inverted-bounds-returns-zero", 10, 4, 8, 2, 0},
		{"zero-min-floors-at-one", 0, 4, 0, 8, 1},
		{"softmax-one-headroom-scales", 3, 1, 1, 10, 6},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ComputeTarget(tc.sessions, tc.softMax, tc.min, tc.max)
			if got != tc.want {
				t.Errorf("ComputeTarget(sessions=%d, softMax=%d, min=%d, max=%d) = %d, want %d",
					tc.sessions, tc.softMax, tc.min, tc.max, got, tc.want)
			}
		})
	}
}

// TestComputeTarget_HeadroomMatchesConstant guards against a silent
// change to SessionAwareHeadroom — the sizing behavior is documented
// as HEADROOM=2 across languages, so any bump needs to be intentional
// (and this test forces it into the PR).
func TestComputeTarget_HeadroomMatchesConstant(t *testing.T) {
	if got := SessionAwareHeadroom; got != 2 {
		t.Errorf("SessionAwareHeadroom = %d, want 2 (cross-language contract)", got)
	}
}

// fakeSessionScalePool implements sessionScalePool for deterministic unit
// tests of SessionAwareScaleMonitor.tick() without dialing network sockets.
type fakeSessionScalePool struct {
	have          int
	activeStreams int
	draining      int
	addCalls      int
	removeCalls   int
	lastAddDelta  int
	lastAddMax    int
	lastRemDelta  int
	lastRemMin    int
	lastRemCap    int
}

func (f *fakeSessionScalePool) ActiveStreamCount() int { return f.activeStreams }
func (f *fakeSessionScalePool) DrainingCount() int     { return f.draining }
func (f *fakeSessionScalePool) Num() int               { return f.have }

func (f *fakeSessionScalePool) addConnections(increaseDelta, maxConns int) bool {
	f.addCalls++
	f.lastAddDelta = increaseDelta
	f.lastAddMax = maxConns
	capped := min(increaseDelta, maxConns-f.have)
	if capped <= 0 {
		return false
	}
	f.have += capped
	return true
}

func (f *fakeSessionScalePool) removeLeastStreamedConnections(decreaseDelta, minConns, maxRemoveConns int) bool {
	f.removeCalls++
	f.lastRemDelta = decreaseDelta
	f.lastRemMin = minConns
	f.lastRemCap = maxRemoveConns
	capped := min(maxRemoveConns, min(decreaseDelta, f.have-minConns))
	if capped <= 0 {
		return false
	}
	f.have -= capped
	return true
}

// TestSessionAwareScaleMonitor_ScaleUpOnSessionRamp drives session count
// upward through SessionAwareScaleMonitor.TickForTest and asserts the pool
// reaches maxServerCount immediately as sessions grow.
func TestSessionAwareScaleMonitor_ScaleUpOnSessionRamp(t *testing.T) {
	fp := &fakeSessionScalePool{have: 2}
	m := newSessionAwareScaleMonitorForTest(fp)
	if err := m.OnConfig(&spb.SessionClientConfiguration_ChannelPoolConfiguration{
		MinServerCount:        2,
		MaxServerCount:        8,
		PerServerSessionCount: 4,
	}); err != nil {
		t.Fatalf("OnConfig: %v", err)
	}

	// softMax=4 min=2 max=8. Ramp session count 0..32 and assert the
	// pool reaches 8 (ceiling) by ramp end.
	for sessions := 0; sessions <= 32; sessions += 4 {
		fp.activeStreams = sessions
		m.TickForTest()
	}
	if fp.have != 8 {
		t.Errorf("final pool size = %d, want 8 (should reach max)", fp.have)
	}
	if fp.addCalls == 0 {
		t.Error("addCalls = 0, want > 0 (never grew)")
	}
}

// TestSessionAwareScaleMonitor_ScaleDownOnSessionRetire drives session count
// downward from a saturated state and asserts gradual downscaling back to the
// floor once enough consecutive downscale ticks accumulate.
func TestSessionAwareScaleMonitor_ScaleDownOnSessionRetire(t *testing.T) {
	fp := &fakeSessionScalePool{have: 8}
	m := newSessionAwareScaleMonitorForTest(fp)
	if err := m.OnConfig(&spb.SessionClientConfiguration_ChannelPoolConfiguration{
		MinServerCount:        2,
		MaxServerCount:        8,
		PerServerSessionCount: 4,
	}); err != nil {
		t.Fatalf("OnConfig: %v", err)
	}

	// Drive sessions down to 0 and tick enough times for 3 steps of 2 removals
	// (each requiring defaultDownscaleTicksRequired consecutive ticks).
	fp.activeStreams = 0
	for i := 0; i < 3*defaultDownscaleTicksRequired; i++ {
		m.TickForTest()
	}
	if fp.have != 2 {
		t.Errorf("final pool size = %d, want 2 (should reach min floor)", fp.have)
	}
	if fp.removeCalls != 3 {
		t.Errorf("removeCalls = %d, want 3 (8->6->4->2 capped at 2/step)", fp.removeCalls)
	}
}

// TestSessionAwareScaleMonitor_ConfigUpdateResizes fixes session count
// and changes softMax mid-run; growth fires immediately while shrinking obeys
// downscale hysteresis and per-tick removal cap.
func TestSessionAwareScaleMonitor_ConfigUpdateResizes(t *testing.T) {
	fp := &fakeSessionScalePool{have: 2, activeStreams: 20}
	m := newSessionAwareScaleMonitorForTest(fp)

	// sessions=20, softMax=4 -> target=ceil(40/4)=10, clamped to max=8.
	if err := m.OnConfig(&spb.SessionClientConfiguration_ChannelPoolConfiguration{
		MinServerCount:        2,
		MaxServerCount:        8,
		PerServerSessionCount: 4,
	}); err != nil {
		t.Fatalf("OnConfig: %v", err)
	}
	m.TickForTest()
	if fp.have != 8 {
		t.Fatalf("after first tick: pool=%d, want 8", fp.have)
	}

	// softMax doubles to 8 -> target=ceil(40/8)=5. Shrinking from 8->5 takes
	// two downscale steps (8->6 capped at 2, then 6->5), 3 ticks each.
	if err := m.OnConfig(&spb.SessionClientConfiguration_ChannelPoolConfiguration{
		MinServerCount:        2,
		MaxServerCount:        8,
		PerServerSessionCount: 8,
	}); err != nil {
		t.Fatalf("OnConfig(bump): %v", err)
	}
	for i := 0; i < defaultDownscaleTicksRequired-1; i++ {
		m.TickForTest()
		if fp.have != 8 {
			t.Fatalf("tick %d: shrunk prematurely to %d, want 8", i+1, fp.have)
		}
	}
	m.TickForTest()
	if fp.have != 6 {
		t.Fatalf("after first shrink step: pool=%d, want 6", fp.have)
	}
	for i := 0; i < defaultDownscaleTicksRequired; i++ {
		m.TickForTest()
	}
	if fp.have != 5 {
		t.Errorf("after second shrink step: pool=%d, want 5", fp.have)
	}
}

// TestSessionAwareScaleMonitor_TransientDipsDoNotShrink verifies that 1–2 tick
// dips below the current pool size do not trigger channel removal, and that
// returning to target >= have resets the downscale streak to 0.
func TestSessionAwareScaleMonitor_TransientDipsDoNotShrink(t *testing.T) {
	fp := &fakeSessionScalePool{have: 6}
	m := newSessionAwareScaleMonitorForTest(fp)
	if err := m.OnConfig(&spb.SessionClientConfiguration_ChannelPoolConfiguration{
		MinServerCount:        2,
		MaxServerCount:        8,
		PerServerSessionCount: 4,
	}); err != nil {
		t.Fatalf("OnConfig: %v", err)
	}

	// 2 consecutive ticks with target=2 < have=6 -> must NOT shrink.
	fp.activeStreams = 0
	m.TickForTest()
	m.TickForTest()
	if fp.have != 6 || fp.removeCalls != 0 {
		t.Fatalf("after 2-tick dip: have=%d removeCalls=%d, want 6 and 0", fp.have, fp.removeCalls)
	}

	// Load recovers so target == have (12*2/4 = 6) -> streak must reset to 0.
	fp.activeStreams = 12
	m.TickForTest()
	if fp.have != 6 || fp.removeCalls != 0 {
		t.Fatalf("after recovery tick: have=%d removeCalls=%d, want 6 and 0", fp.have, fp.removeCalls)
	}

	// Another 2-tick dip must again NOT shrink because the streak reset.
	fp.activeStreams = 0
	m.TickForTest()
	m.TickForTest()
	if fp.have != 6 || fp.removeCalls != 0 {
		t.Fatalf("after second 2-tick dip: have=%d removeCalls=%d, want 6 and 0", fp.have, fp.removeCalls)
	}

	// Growth tick (target=8 > have=6) also resets streak to 0.
	fp.activeStreams = 16
	m.TickForTest()
	if fp.have != 8 {
		t.Fatalf("after growth tick: have=%d, want 8", fp.have)
	}
	fp.activeStreams = 0
	m.TickForTest()
	m.TickForTest()
	if fp.have != 8 || fp.removeCalls != 0 {
		t.Fatalf("after growth + 2-tick dip: have=%d removeCalls=%d, want 8 and 0", fp.have, fp.removeCalls)
	}
}

// TestSessionAwareScaleMonitor_DownscaleCappedAtMaxRemovePerTick verifies that
// 3 consecutive downscale ticks shrink by at most maxRemovePerTick (2), and
// further shrinking requires another 3 consecutive ticks.
func TestSessionAwareScaleMonitor_DownscaleCappedAtMaxRemovePerTick(t *testing.T) {
	fp := &fakeSessionScalePool{have: 8, activeStreams: 0}
	m := newSessionAwareScaleMonitorForTest(fp)
	if err := m.OnConfig(&spb.SessionClientConfiguration_ChannelPoolConfiguration{
		MinServerCount:        2,
		MaxServerCount:        8,
		PerServerSessionCount: 4,
	}); err != nil {
		t.Fatalf("OnConfig: %v", err)
	}

	// Ticks 1 & 2: pending.
	m.TickForTest()
	m.TickForTest()
	if fp.have != 8 || fp.removeCalls != 0 {
		t.Fatalf("ticks 1-2: have=%d removeCalls=%d, want 8 and 0", fp.have, fp.removeCalls)
	}

	// Tick 3: shrink fires, capped at 2 (8 -> 6).
	m.TickForTest()
	if fp.have != 6 || fp.removeCalls != 1 || fp.lastRemCap != maxRemovePerTick {
		t.Fatalf("tick 3: have=%d removeCalls=%d lastRemCap=%d, want 6, 1, %d",
			fp.have, fp.removeCalls, fp.lastRemCap, maxRemovePerTick)
	}

	// Ticks 4 & 5: streak restarted, still 6.
	m.TickForTest()
	m.TickForTest()
	if fp.have != 6 || fp.removeCalls != 1 {
		t.Fatalf("ticks 4-5: have=%d removeCalls=%d, want 6 and 1", fp.have, fp.removeCalls)
	}

	// Tick 6: shrink fires again, capped at 2 (6 -> 4).
	m.TickForTest()
	if fp.have != 4 || fp.removeCalls != 2 {
		t.Fatalf("tick 6: have=%d removeCalls=%d, want 4 and 2", fp.have, fp.removeCalls)
	}
}

// TestSessionAwareScaleMonitor_DrainingCapAndMinFloor verifies growth caps
// when draining connections exist: active + draining never exceeds
// maxServerCount, growth-capped ticks do not shrink, and active pool still
// recovers to minFloor even if all channels are draining.
func TestSessionAwareScaleMonitor_DrainingCapAndMinFloor(t *testing.T) {
	cases := []struct {
		name          string
		have          int
		draining      int
		activeStreams int
		wantHave      int
		wantAdds      int
		wantRemoves   int
	}{
		{
			name:          "at_physical_cap_no_overdial_and_no_shrink",
			have:          4,
			draining:      2,
			activeStreams: 12, // target=6 > have=4, but have+draining == max=6
			wantHave:      4,
			wantAdds:      0,
			wantRemoves:   0,
		},
		{
			name:          "over_physical_cap_high_demand_no_overdial_and_no_shrink",
			have:          4,
			draining:      3,
			activeStreams: 12, // target=6 > have=4, growCap=3 < have=4 -> must not shrink
			wantHave:      4,
			wantAdds:      0,
			wantRemoves:   0,
		},
		{
			name:          "partial_headroom_grows_up_to_max_minus_draining",
			have:          3,
			draining:      2,
			activeStreams: 12, // target=6, growCap=4 -> dials 1 so active+draining == 6
			wantHave:      4,
			wantAdds:      1,
			wantRemoves:   0,
		},
		{
			name:          "all_draining_still_ensures_min_floor",
			have:          0,
			draining:      6,
			activeStreams: 0, // target=2, max-draining=0 -> growCap floors at min=2
			wantHave:      2,
			wantAdds:      1,
			wantRemoves:   0,
		},
		{
			name:          "all_draining_high_demand_caps_at_min_floor",
			have:          1,
			draining:      6,
			activeStreams: 20, // target=6, max-draining=0 -> growCap floors at min=2
			wantHave:      2,
			wantAdds:      1,
			wantRemoves:   0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fp := &fakeSessionScalePool{
				have:          tc.have,
				draining:      tc.draining,
				activeStreams: tc.activeStreams,
			}
			m := newSessionAwareScaleMonitorForTest(fp)
			if err := m.OnConfig(&spb.SessionClientConfiguration_ChannelPoolConfiguration{
				MinServerCount:        2,
				MaxServerCount:        6,
				PerServerSessionCount: 4,
			}); err != nil {
				t.Fatalf("OnConfig: %v", err)
			}

			// Run multiple ticks to verify grow-capped never accumulates a downscale streak.
			for i := 0; i < defaultDownscaleTicksRequired; i++ {
				m.TickForTest()
			}
			if fp.have != tc.wantHave {
				t.Errorf("have = %d, want %d", fp.have, tc.wantHave)
			}
			if fp.addCalls != tc.wantAdds {
				t.Errorf("addCalls = %d, want %d", fp.addCalls, tc.wantAdds)
			}
			if fp.removeCalls != tc.wantRemoves {
				t.Errorf("removeCalls = %d, want %d", fp.removeCalls, tc.wantRemoves)
			}
		})
	}
}

// TestSessionAwareScaleMonitor_OnConfigStoresSnapshot exercises the
// OnConfig callback: the atomic snapshot is loadable and reflects
// every field. Runs against a real monitor instance so any drift in
// the OnConfig<->tick contract is caught.
func TestSessionAwareScaleMonitor_OnConfigStoresSnapshot(t *testing.T) {
	m := NewSessionAwareScaleMonitor(nil)

	// Nil config returns an error — no snapshot stored, no panic.
	if err := m.OnConfig(nil); err == nil {
		t.Error("OnConfig(nil) = nil, want error")
	}
	if got := m.config.Load(); got != nil {
		t.Errorf("OnConfig(nil) stored %+v, want no store", got)
	}

	// Valid config populates all three fields.
	if err := m.OnConfig(&spb.SessionClientConfiguration_ChannelPoolConfiguration{
		MinServerCount:        3,
		MaxServerCount:        12,
		PerServerSessionCount: 6,
	}); err != nil {
		t.Fatalf("OnConfig(valid) unexpected error: %v", err)
	}
	snap := m.config.Load()
	if snap == nil {
		t.Fatal("OnConfig(valid) stored nil")
	}
	if snap.minServerCount != 3 || snap.maxServerCount != 12 || snap.perServerSessionCount != 6 {
		t.Errorf("snapshot = {minServerCount=%d maxServerCount=%d perServerSessionCount=%d}, want {3 12 6}",
			snap.minServerCount, snap.maxServerCount, snap.perServerSessionCount)
	}

	// Unset (zero) fields fall back to defaultClientConfig's ChannelConfiguration.
	defaults := defaultClientConfig.GetSessionConfiguration().GetChannelConfiguration()
	if err := m.OnConfig(&spb.SessionClientConfiguration_ChannelPoolConfiguration{}); err != nil {
		t.Fatalf("OnConfig(empty) unexpected error: %v", err)
	}
	snap = m.config.Load()
	if snap == nil {
		t.Fatal("OnConfig(empty) stored nil")
	}
	if snap.minServerCount != int(defaults.GetMinServerCount()) ||
		snap.maxServerCount != int(defaults.GetMaxServerCount()) ||
		snap.perServerSessionCount != int(defaults.GetPerServerSessionCount()) {
		t.Errorf("snapshot from empty proto = %+v, want defaults {%d %d %d}",
			snap, defaults.GetMinServerCount(), defaults.GetMaxServerCount(), defaults.GetPerServerSessionCount())
	}

	// Negative values or max < min return an error and leave the prior valid snapshot intact.
	invalidConfigs := []struct {
		name string
		cfg  *spb.SessionClientConfiguration_ChannelPoolConfiguration
	}{
		{
			name: "negative_min",
			cfg:  &spb.SessionClientConfiguration_ChannelPoolConfiguration{MinServerCount: -1, MaxServerCount: 10, PerServerSessionCount: 4},
		},
		{
			name: "negative_max",
			cfg:  &spb.SessionClientConfiguration_ChannelPoolConfiguration{MinServerCount: 2, MaxServerCount: -5, PerServerSessionCount: 4},
		},
		{
			name: "negative_per_server_sessions",
			cfg:  &spb.SessionClientConfiguration_ChannelPoolConfiguration{MinServerCount: 2, MaxServerCount: 10, PerServerSessionCount: -2},
		},
		{
			name: "max_less_than_min",
			cfg:  &spb.SessionClientConfiguration_ChannelPoolConfiguration{MinServerCount: 10, MaxServerCount: 4, PerServerSessionCount: 4},
		},
		{
			name: "min_exceeds_default_max",
			cfg:  &spb.SessionClientConfiguration_ChannelPoolConfiguration{MinServerCount: defaults.GetMaxServerCount() + 5},
		},
	}
	for _, tc := range invalidConfigs {
		t.Run(tc.name, func(t *testing.T) {
			if err := m.OnConfig(tc.cfg); err == nil {
				t.Errorf("OnConfig(%+v) = nil, want validation error", tc.cfg)
			}
			if got := m.config.Load(); got != snap {
				t.Errorf("invalid OnConfig overwrote previous valid snapshot: got %+v, want %+v", got, snap)
			}
		})
	}
}

// TestSessionAwareScaleMonitor_StartStopExitsCleanly verifies the
// production Start/Stop lifecycle: Start spawns the tick goroutine,
// Stop cancels the context and blocks on the goroutine's exit via
// the done channel. If either half were racy, Stop would either
// deadlock (goroutine never exits) or return before the goroutine
// finishes (Stop returning while the tick is mid-formula).
func TestSessionAwareScaleMonitor_StartStopExitsCleanly(t *testing.T) {
	m := NewSessionAwareScaleMonitor(nil)
	m.tickInterval = 10 * time.Millisecond
	// No config set — tick short-circuits, so a nil pool is safe.
	m.Start(context.Background())

	// Let a couple of ticks land.
	time.Sleep(30 * time.Millisecond)

	// Stop must return promptly (< 1s is generous) and the done
	// channel must be closed by the goroutine's defer.
	stopDone := make(chan struct{})
	go func() {
		m.Stop()
		close(stopDone)
	}()
	select {
	case <-stopDone:
	case <-time.After(time.Second):
		t.Fatal("Stop did not return within 1s (goroutine leak)")
	}

	// Double-Stop must be a no-op, not a panic.
	m.Stop()
}

// TestSessionAwareScaleMonitor_StopBeforeStartIsNoOp ensures calling
// Stop on an unstarted monitor returns immediately instead of
// deadlocking on <-m.done.
func TestSessionAwareScaleMonitor_StopBeforeStartIsNoOp(t *testing.T) {
	m := NewSessionAwareScaleMonitor(nil)
	done := make(chan struct{})
	go func() {
		m.Stop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Stop before Start blocked")
	}
}

// TestSessionAwareScaleMonitor_TickForTest_NoConfigIsNoOp asserts the
// tick short-circuits before touching the pool when no config has been
// received. Uses the test-only constructor so the ticker is disabled
// and we can drive tick manually. A nil pool must be safe here —
// tick() returns before calling pool.TotalStreamCount, so no panic.
func TestSessionAwareScaleMonitor_TickForTest_NoConfigIsNoOp(t *testing.T) {
	m := NewSessionAwareScaleMonitorForTest(nil)
	m.Start(context.Background())
	defer m.Stop()

	// If tick didn't short-circuit on nil config, this would panic on
	// pool.TotalStreamCount(). The test passing means short-circuit
	// works.
	m.TickForTest()
}

// TestSessionAwareScaleMonitor_RealPoolScaleUpAndDown drives a real
// BigtableChannelPool backed by an in-process gRPC server through
// scale-up and scale-down ticks, verifying TotalStreamCount + addConnections
// + removeConnections end-to-end.
func TestSessionAwareScaleMonitor_RealPoolScaleUpAndDown(t *testing.T) {
	addr := setupTestServer(t, &fakeService{})
	dial := func() (*BigtableConn, error) { return dialBigtableserver(addr) }

	pool, err := NewBigtableChannelPool(
		context.Background(),
		2,
		btopt.RoundRobin,
		dial,
		time.Now(),
		WithChannelPrimer(NoOpChannelPrimer{}),
		WithDirectAccessChecker(newDisabledDirectAccessChecker(nil, nil)),
	)
	if err != nil {
		t.Fatalf("NewBigtableChannelPool: %v", err)
	}
	defer pool.Close()

	m := NewSessionAwareScaleMonitorForTest(pool)
	m.Start(context.Background())
	defer m.Stop()

	m.OnConfig(&spb.SessionClientConfiguration_ChannelPoolConfiguration{
		MinServerCount:        2,
		MaxServerCount:        6,
		PerServerSessionCount: 4,
	})

	// Put 6 streams on each of the 2 conns -> 12 streams total.
	// target = ceil(12*2 / 4) = 6 -> grows pool from 2 to 6.
	setConnLoads(pool.getConns(), 0, 6)
	if got := pool.TotalStreamCount(); got != 12 {
		t.Fatalf("TotalStreamCount = %d, want 12", got)
	}
	m.TickForTest()
	if got := pool.Num(); got != 6 {
		t.Fatalf("after scale-up tick: pool.Num() = %d, want 6", got)
	}

	// Clear all streams -> 0 streams -> target = min = 2.
	// Downscale requires defaultDownscaleTicksRequired consecutive ticks and
	// removes at most maxRemovePerTick (2) per shrink step: 6 -> 4 -> 2.
	setConnLoads(pool.getConns(), 0, 0)
	for i := 0; i < defaultDownscaleTicksRequired-1; i++ {
		m.TickForTest()
		if got := pool.Num(); got != 6 {
			t.Fatalf("downscale tick %d: pool.Num() = %d, want 6 (hysteresis)", i+1, got)
		}
	}
	m.TickForTest()
	if got := pool.Num(); got != 4 {
		t.Fatalf("after first scale-down step: pool.Num() = %d, want 4", got)
	}
	for i := 0; i < defaultDownscaleTicksRequired-1; i++ {
		m.TickForTest()
		if got := pool.Num(); got != 4 {
			t.Fatalf("second downscale step tick %d: pool.Num() = %d, want 4", i+1, got)
		}
	}
	m.TickForTest()
	if got := pool.Num(); got != 2 {
		t.Fatalf("after second scale-down step: pool.Num() = %d, want 2", got)
	}
}

// TestSessionAwareScaleMonitor_ShrinkPrefersIdleAndLeastStreamedConns verifies
// that shrinking drains idle (0 active streams) and least-streamed channels
// first rather than evicting older channels that carry active sessions.
func TestSessionAwareScaleMonitor_ShrinkPrefersIdleAndLeastStreamedConns(t *testing.T) {
	addr := setupTestServer(t, &fakeService{})
	dial := func() (*BigtableConn, error) { return dialBigtableserver(addr) }

	pool, err := NewBigtableChannelPool(
		context.Background(),
		4,
		btopt.RoundRobin,
		dial,
		time.Now(),
		WithChannelPrimer(NoOpChannelPrimer{}),
		WithDirectAccessChecker(newDisabledDirectAccessChecker(nil, nil)),
	)
	if err != nil {
		t.Fatalf("NewBigtableChannelPool: %v", err)
	}
	defer pool.Close()

	// Make the first two (oldest) connections carry active sessions (3 and 1),
	// while the two newer connections have 0 active streams.
	conns := pool.getConns()
	if len(conns) != 4 {
		t.Fatalf("initial pool size = %d, want 4", len(conns))
	}
	busyOldest := conns[0]
	busySecond := conns[1]
	idleThird := conns[2]
	idleFourth := conns[3]
	busyOldest.streamingLoad.Store(3)
	busySecond.streamingLoad.Store(1)
	idleThird.streamingLoad.Store(0)
	idleFourth.streamingLoad.Store(0)

	m := NewSessionAwareScaleMonitorForTest(pool)
	m.Start(context.Background())
	defer m.Stop()

	// total streams = 4, perServerSessionCount = 4 -> target = ceil(4*2 / 4) = 2.
	// Shrinking from 4 -> 2 after defaultDownscaleTicksRequired ticks must drain
	// the 2 idle connections and keep the 2 busy ones.
	m.OnConfig(&spb.SessionClientConfiguration_ChannelPoolConfiguration{
		MinServerCount:        2,
		MaxServerCount:        6,
		PerServerSessionCount: 4,
	})
	for i := 0; i < defaultDownscaleTicksRequired; i++ {
		m.TickForTest()
	}

	remaining := pool.getConns()
	if len(remaining) != 2 {
		t.Fatalf("remaining conns = %d, want 2", len(remaining))
	}
	keepSet := map[*connEntry]bool{remaining[0]: true, remaining[1]: true}
	if !keepSet[busyOldest] || !keepSet[busySecond] {
		t.Errorf("shrink evicted busy connections; kept streamingLoads=[%d, %d], want busy conns (3, 1)",
			remaining[0].streamingLoad.Load(), remaining[1].streamingLoad.Load())
	}
	if !idleThird.isDraining() || !idleFourth.isDraining() {
		t.Errorf("idle connections not marked draining: third=%v fourth=%v",
			idleThird.isDraining(), idleFourth.isDraining())
	}
	// Reset simulated loads so pool.Close() drains cleanly without waiting on phantom streams.
	busyOldest.streamingLoad.Store(0)
	busySecond.streamingLoad.Store(0)
}

// TestSessionAwareScaleMonitor_RealPoolDrainingStreamsDoNotCauseOverDial
// verifies end-to-end against a real BigtableChannelPool that streams riding
// draining connections neither inflate ActiveStreamCount nor allow dialing
// physical connections past maxServerCount while draining channels remain live.
func TestSessionAwareScaleMonitor_RealPoolDrainingStreamsDoNotCauseOverDial(t *testing.T) {
	addr := setupTestServer(t, &fakeService{})
	dial := func() (*BigtableConn, error) { return dialBigtableserver(addr) }

	pool, err := NewBigtableChannelPool(
		context.Background(),
		6,
		btopt.RoundRobin,
		dial,
		time.Now(),
		WithChannelPrimer(NoOpChannelPrimer{}),
		WithDirectAccessChecker(newDisabledDirectAccessChecker(nil, nil)),
		WithDrainWaitUntilIdle(),
	)
	if err != nil {
		t.Fatalf("NewBigtableChannelPool: %v", err)
	}
	defer pool.Close()

	conns := pool.getConns()
	// 10 total streams across 6 conns -> target = ceil(10*2 / 4) = 5.
	loads := []int32{2, 2, 2, 2, 1, 1}
	for i, c := range conns {
		c.streamingLoad.Store(loads[i])
	}
	drainingConn := conns[4] // least-streamed oldest (1 stream)

	m := NewSessionAwareScaleMonitorForTest(pool)
	m.Start(context.Background())
	defer m.Stop()
	if err := m.OnConfig(&spb.SessionClientConfiguration_ChannelPoolConfiguration{
		MinServerCount:        2,
		MaxServerCount:        6,
		PerServerSessionCount: 4,
	}); err != nil {
		t.Fatalf("OnConfig: %v", err)
	}

	// 3 consecutive ticks shrink 6 -> 5, moving a 1-stream channel to drainingConns.
	for i := 0; i < defaultDownscaleTicksRequired; i++ {
		m.TickForTest()
	}
	if got := pool.Num(); got != 5 {
		t.Fatalf("pool.Num() after shrink = %d, want 5", got)
	}
	if got := pool.DrainingCount(); got != 1 {
		t.Fatalf("pool.DrainingCount() after shrink = %d, want 1", got)
	}
	if got := pool.ActiveStreamCount(); got != 9 {
		t.Fatalf("pool.ActiveStreamCount() = %d, want 9", got)
	}
	if got := pool.TotalStreamCount(); got != 10 {
		t.Fatalf("pool.TotalStreamCount() = %d, want 10", got)
	}

	// Add 1 active stream (active=10, draining=1, total=11). Previously
	// TotalStreamCount=11 drove target=ceil(22/4)=6 and dialed a 7th physical
	// connection. With ActiveStreamCount=10, target=5 == have -> no over-dial.
	pool.getConns()[0].streamingLoad.Add(1)
	m.TickForTest()
	if got := pool.Num(); got != 5 {
		t.Fatalf("pool.Num() with 10 active + 1 draining stream = %d, want 5 (no over-dial)", got)
	}

	// Even when active demand rises to 12 streams (target=6), have+draining is
	// already at maxServerCount=6 so no extra physical connection may be dialed.
	pool.getConns()[0].streamingLoad.Add(2)
	m.TickForTest()
	if got := pool.Num(); got != 5 {
		t.Fatalf("pool.Num() at physical cap (5 active + 1 draining == max 6) = %d, want 5", got)
	}

	// Once the draining connection finishes its stream and closes, the monitor
	// can grow the active pool to 6 without exceeding maxServerCount.
	if !drainingConn.isDraining() {
		// Tie-breaking by createdAt may pick conns[4] or conns[5]; clear whichever drained.
		drainingConn = conns[5]
	}
	drainingConn.streamingLoad.Store(0)
	deadline := time.Now().Add(2 * time.Second)
	for pool.DrainingCount() > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("DrainingCount still %d after draining stream finished", pool.DrainingCount())
		}
		time.Sleep(10 * time.Millisecond)
	}

	m.TickForTest()
	if got := pool.Num(); got != 6 {
		t.Fatalf("pool.Num() after draining finished = %d, want 6", got)
	}

	setConnLoads(pool.getConns(), 0, 0)
}

// TestTotalStreamCount_IncludesDrainingConnections verifies that connections
// removed from p.conns while draining still contribute their active
// streamingLoad to TotalStreamCount until waitForDrainAndClose finishes.
func TestTotalStreamCount_IncludesDrainingConnections(t *testing.T) {
	addr := setupTestServer(t, &fakeService{})
	dial := func() (*BigtableConn, error) { return dialBigtableserver(addr) }

	pool, err := NewBigtableChannelPool(
		context.Background(),
		3,
		btopt.RoundRobin,
		dial,
		time.Now(),
		WithChannelPrimer(NoOpChannelPrimer{}),
		WithDirectAccessChecker(newDisabledDirectAccessChecker(nil, nil)),
	)
	if err != nil {
		t.Fatalf("NewBigtableChannelPool: %v", err)
	}
	defer pool.Close()

	conns := pool.getConns()
	conns[0].streamingLoad.Store(4)
	conns[1].streamingLoad.Store(3)
	drainingConn := conns[2]
	drainingConn.streamingLoad.Store(2)

	if got := pool.TotalStreamCount(); got != 9 {
		t.Fatalf("initial TotalStreamCount = %d, want 9", got)
	}

	// Shrink from 3 -> 2: drainingConn (least-streamed with 2 streams) is
	// removed from p.getConns() immediately while its 2 streams are still live.
	if !pool.removeLeastStreamedConnections(1, 1, 1) {
		t.Fatal("removeLeastStreamedConnections returned false, want true")
	}
	if got := pool.Num(); got != 2 {
		t.Fatalf("pool.Num() after shrink = %d, want 2", got)
	}
	if !drainingConn.isDraining() {
		t.Fatal("expected evicted connection to be marked draining")
	}
	if got := pool.TotalStreamCount(); got != 9 {
		t.Fatalf("TotalStreamCount while connection is draining = %d, want 9 (must include 2 draining streams)", got)
	}
	if got := pool.ActiveStreamCount(); got != 7 {
		t.Fatalf("ActiveStreamCount while connection is draining = %d, want 7 (must exclude 2 draining streams)", got)
	}
	if got := pool.DrainingCount(); got != 1 {
		t.Fatalf("DrainingCount while connection is draining = %d, want 1", got)
	}

	// Finish the 2 streams on the draining connection and wait for
	// waitForDrainAndClose (250ms tick) to close and deregister it.
	drainingConn.streamingLoad.Store(0)
	deadline := time.Now().Add(2 * time.Second)
	for {
		pool.drainingMu.Lock()
		nDraining := len(pool.drainingConns)
		pool.drainingMu.Unlock()
		if nDraining == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("drainingConns still has %d entries after streams drained", nDraining)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := pool.TotalStreamCount(); got != 7 {
		t.Errorf("TotalStreamCount after draining conn closed = %d, want 7", got)
	}

	conns[0].streamingLoad.Store(0)
	conns[1].streamingLoad.Store(0)
}

func TestTotalStreamCount_ReplaceConnectionTracksDrainingAndFailedRedialDoesNotLeak(t *testing.T) {
	addr := setupTestServer(t, &fakeService{})
	var dialFail atomic.Bool
	dial := func() (*BigtableConn, error) {
		if dialFail.Load() {
			return nil, errors.New("simulated redial failure")
		}
		return dialBigtableserver(addr)
	}

	pool, err := NewBigtableChannelPool(
		context.Background(),
		2,
		btopt.RoundRobin,
		dial,
		time.Now(),
		WithChannelPrimer(NoOpChannelPrimer{}),
		WithDirectAccessChecker(newDisabledDirectAccessChecker(nil, nil)),
	)
	if err != nil {
		t.Fatalf("NewBigtableChannelPool: %v", err)
	}
	defer pool.Close()

	conns := pool.getConns()
	oldEntry := conns[0]
	oldEntry.streamingLoad.Store(3)
	conns[1].streamingLoad.Store(4)

	// 1. Failed redial must not mark oldEntry draining or leak it into drainingConns.
	dialFail.Store(true)
	pool.replaceConnection(oldEntry)
	if oldEntry.isDraining() {
		t.Fatal("oldEntry marked draining after failed replaceConnection")
	}
	pool.drainingMu.Lock()
	leakedDraining := len(pool.drainingConns)
	pool.drainingMu.Unlock()
	if leakedDraining != 0 {
		t.Fatalf("drainingConns len after failed replaceConnection = %d, want 0", leakedDraining)
	}
	if got := pool.TotalStreamCount(); got != 7 {
		t.Fatalf("TotalStreamCount after failed replaceConnection = %d, want 7", got)
	}

	// 2. Successful replacement registers oldEntry in drainingConns until its streams finish.
	dialFail.Store(false)
	pool.replaceConnection(oldEntry)
	if !oldEntry.isDraining() {
		t.Fatal("oldEntry should be marked draining after successful replaceConnection")
	}
	if got := pool.TotalStreamCount(); got != 7 {
		t.Fatalf("TotalStreamCount while replaced connection drains = %d, want 7", got)
	}

	oldEntry.streamingLoad.Store(0)
	deadline := time.Now().Add(2 * time.Second)
	for {
		pool.drainingMu.Lock()
		nDraining := len(pool.drainingConns)
		pool.drainingMu.Unlock()
		if nDraining == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("drainingConns still has %d entries after replaced conn drained", nDraining)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := pool.TotalStreamCount(); got != 4 {
		t.Errorf("TotalStreamCount after replaced conn closed = %d, want 4", got)
	}

	conns[1].streamingLoad.Store(0)
}
