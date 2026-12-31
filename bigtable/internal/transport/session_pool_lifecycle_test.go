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
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	spb "cloud.google.com/go/bigtable/apiv2/bigtablepb"
)

// --- close-reason ledger ---------------------------------------------------

func TestBumpCloseReason_Increments(t *testing.T) {
	p := newTestPool(t, 1, 10)
	p.bumpCloseReason("GoAway")
	p.bumpCloseReason("GoAway")
	p.bumpCloseReason("MissedHeartbeat")
	got := p.snapshotCloseReasons()
	if got["GoAway"] != 2 {
		t.Errorf("GoAway count = %d, want 2", got["GoAway"])
	}
	if got["MissedHeartbeat"] != 1 {
		t.Errorf("MissedHeartbeat count = %d, want 1", got["MissedHeartbeat"])
	}
}

func TestBumpCloseReason_EmptyLabelBecomesUnspecified(t *testing.T) {
	p := newTestPool(t, 1, 10)
	p.bumpCloseReason("")
	if got := p.snapshotCloseReasons()["Unspecified"]; got != 1 {
		t.Errorf("Unspecified count = %d, want 1 (empty label must fold here)", got)
	}
}

func TestRecordSessionClose_OnceFlag(t *testing.T) {
	p := newTestPool(t, 1, 10)
	sh := injectActiveSession(t, p, "s1", time.Now())
	s := sh.session

	// Multiple calls dedupe via s.poolCloseRecorded.
	p.recordSessionClose(s, "First")
	p.recordSessionClose(s, "SecondShouldNotFire")
	p.recordSessionClose(s, "ThirdShouldNotFire")

	if got := p.m.sessionsClosed.Load(); got != 1 {
		t.Errorf("sessionsClosed = %d, want 1 (once-flag violated)", got)
	}
	reasons := p.snapshotCloseReasons()
	if reasons["First"] != 1 {
		t.Errorf("First count = %d, want 1", reasons["First"])
	}
	if _, ok := reasons["SecondShouldNotFire"]; ok {
		t.Errorf("second-call fallback leaked into ledger: %+v", reasons)
	}
}

func TestRecordSessionClose_UsesSessionReasonOverFallback(t *testing.T) {
	p := newTestPool(t, 1, 10)
	sh := injectActiveSession(t, p, "s1", time.Now())
	sh.session.setCloseReason("GoAway")

	p.recordSessionClose(sh.session, "IgnoredFallback")
	if got := p.snapshotCloseReasons()["GoAway"]; got != 1 {
		t.Errorf("GoAway count = %d, want 1 (session's own reason should win)", got)
	}
	if _, ok := p.snapshotCloseReasons()["IgnoredFallback"]; ok {
		t.Errorf("fallback leaked despite session reason set: %+v", p.snapshotCloseReasons())
	}
}

func TestRecordSessionClose_NilSessionIsNoOp(t *testing.T) {
	p := newTestPool(t, 1, 10)
	p.recordSessionClose(nil, "Anything")
	if got := p.m.sessionsClosed.Load(); got != 0 {
		t.Errorf("sessionsClosed = %d, want 0 for nil session", got)
	}
}

func TestBumpStartingClose_UsesFailedToStart(t *testing.T) {
	p := newTestPool(t, 1, 10)
	sh := injectActiveSession(t, p, "s1", time.Now())
	p.bumpStartingClose(sh.session)
	if got := p.snapshotCloseReasons()["FailedToStart"]; got != 1 {
		t.Errorf("FailedToStart count = %d, want 1", got)
	}
}

// --- OnActive / OnClose ---------------------------------------------------

func TestOnActive_DuplicateSessionSkipped(t *testing.T) {
	p := newTestPool(t, 1, 10)
	sh := injectActiveSession(t, p, "s1", time.Now())
	before := p.sl.ReadyCount()
	// Firing onActive on a handle already activated must not
	// double-register (sh.activated CAS gate catches it).
	p.onActive(sh)
	if got := p.sl.ReadyCount(); got != before {
		t.Errorf("sl.ReadyCount = %d, want %d (duplicate register)", got, before)
	}
}

func TestOnActive_SignalsFree(t *testing.T) {
	p := newTestPool(t, 1, 10)
	// Park a waiter directly on the queue. onActive should wake it.
	w := &waiter{ready: make(chan struct{})}
	p.waitersMu.Lock()
	w.elem = p.waiters.PushBack(w)
	p.waitersMu.Unlock()

	// Craft a fresh session + handle and fire onActive — must wake the
	// parked waiter.
	sh := newSessionHandle(nil, time.Now())
	stream := newFakeStream()
	s := NewSession("s-fresh", stream, SessionHooks{
		OnStart:  p.onStart,
		OnActive: func(_ *Session) { p.onActive(sh) },
		OnClose:  func(_ *Session, err error) { p.onClose(sh, err) },
	}, SessionTypeTable)
	s.state.Store(int32(StateReady))
	sh.session = s
	p.onActive(sh)
	select {
	case <-w.ready:
		// expected
	case <-time.After(100 * time.Millisecond):
		t.Error("onActive did not wake the parked waiter within 100ms")
	}
}

func TestOnClose_StartingSessionBumpsFailedToStart(t *testing.T) {
	p := newTestPool(t, 1, 10)
	// Handle in startingSessions but never activated.
	stream := newFakeStream()
	sh := newSessionHandle(nil, time.Time{})
	s := NewSession("s-starting", stream, SessionHooks{
		OnClose: func(_ *Session, err error) { p.onClose(sh, err) },
	}, SessionTypeTable)
	sh.session = s
	p.mu.Lock()
	p.startingSessions[sh] = struct{}{}
	p.mu.Unlock()

	p.onClose(sh, nil)

	p.mu.Lock()
	_, stillThere := p.startingSessions[sh]
	p.mu.Unlock()
	if stillThere {
		t.Error("handle still in startingSessions after onClose")
	}
	if got := p.snapshotCloseReasons()["FailedToStart"]; got != 1 {
		t.Errorf("FailedToStart count = %d, want 1", got)
	}
}

// --- OnClosing ------------------------------------------------------------

func TestOnClosing_DropsFromReadyCountAndRecordsLifetime(t *testing.T) {
	p := newTestPool(t, 1, 10)
	sh := injectActiveSession(t, p, "s1", time.Now().Add(-time.Second))
	if p.sl.ReadyCount() != 1 {
		t.Fatalf("ReadyCount before onClosing = %d, want 1", p.sl.ReadyCount())
	}

	p.onClosing(sh)

	if got := p.sl.ReadyCount(); got != 0 {
		t.Errorf("ReadyCount after onClosing = %d, want 0 (dying sessions must free the budget)", got)
	}
	if got := len(p.snapshotLifetimes()); got != 1 {
		t.Errorf("lifetimes len = %d, want 1 (createdAt was set → recordLifetime should fire)", got)
	}
}

func TestOnClosing_StartingSessionIsNoOp(t *testing.T) {
	p := newTestPool(t, 1, 10)
	stream := newFakeStream()
	sh := newSessionHandle(nil, time.Time{})
	s := NewSession("s-starting", stream, SessionHooks{
		OnClosing: func(_ *Session) { p.onClosing(sh) },
	}, SessionTypeTable)
	sh.session = s
	p.mu.Lock()
	p.startingSessions[sh] = struct{}{}
	p.mu.Unlock()

	p.onClosing(sh)

	// Starting-branch short-circuits — closingRecorded stays unset so a
	// later onClosing (once promoted) could still run.
	if sh.closingRecorded.Load() {
		t.Error("sh.closingRecorded set for starting-only handle; starting-branch must not consume the flag")
	}
}

func TestOnClosing_ThenOnClose_UsesHandleDirectly(t *testing.T) {
	p := newTestPool(t, 1, 10)
	sh := injectActiveSession(t, p, "s1", time.Now().Add(-time.Second))

	p.onClosing(sh)
	p.onClose(sh, nil)

	if got := p.m.sessionsClosed.Load(); got != 1 {
		t.Errorf("sessionsClosed = %d, want 1", got)
	}
}

// TestPoolClose_DrainsParkedWaitersWithSentinel pins Close's contract
// to unblock every FIFO-parked CheckoutSession caller with
// ErrPoolClosed. Without the drain in Phase-1, long-poll callers whose
// ctx is context.Background hang past Close forever — the in-flight
// vRPC teardown fires signalFree for only the N in-flight calls, not
// the M > N parked waiters typical under saturation.
//
// Enqueue directly on the waiter queue (mirroring
// TestConsecutiveFailures_TripWakesParkedWaitersWithSentinel) so the
// test exercises the wake/err contract without racing auto-scaling.
func TestPoolClose_DrainsParkedWaitersWithSentinel(t *testing.T) {
	p := newTestPool(t, 1, 10)

	const nWaiters = 3
	results := make(chan error, nWaiters)
	var wg sync.WaitGroup
	for i := 0; i < nWaiters; i++ {
		w := &waiter{ready: make(chan struct{})}
		p.waitersMu.Lock()
		w.elem = p.waiters.PushBack(w)
		p.waitersMu.Unlock()
		p.waitersCount.Add(1)

		wg.Add(1)
		go func(w *waiter) {
			defer wg.Done()
			<-w.ready
			p.waitersCount.Add(-1)
			results <- w.err
		}(w)
	}

	done := make(chan error, 1)
	go func() { done <- p.Close() }()

	// Waiters must wake within a bounded window driven by Phase-1
	// drainWaitersWithErr — NOT by the in-flight-vRPC signalFree wave
	// (there are no in-flight vRPCs in this test).
	waitCh := make(chan struct{})
	go func() { wg.Wait(); close(waitCh) }()
	select {
	case <-waitCh:
	case <-time.After(5 * time.Second):
		t.Fatal("parked waiters not woken by Close within 5s — Close doesn't drain the FIFO queue")
	}

	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Close err = %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Close did not return within 30s")
	}

	close(results)
	for err := range results {
		if !errors.Is(err, ErrPoolClosed) {
			t.Errorf("waiter err = %v, want ErrPoolClosed", err)
		}
	}

	// After the drain, waiter queue must be empty.
	p.waitersMu.Lock()
	remaining := p.waiters.Len()
	p.waitersMu.Unlock()
	if remaining != 0 {
		t.Errorf("waiter queue after Close has %d entries, want 0", remaining)
	}
}

func TestPoolClose_RecordsLifetimeOncePerSession(t *testing.T) {
	// Regression: Phase-1 of Pool.Close records lifetime up-front for every
	// snapshotted handle. Phase-2 then fires s.Close per session, which
	// drives notifyClosing → p.onClosing → recordLifetime again unless
	// Phase-1 has tripped sh.closingRecorded. Without the flag, the
	// lifetimes ring double-counts every session torn down during pool
	// teardown.
	p := newTestPool(t, 1, 10)
	const n = 3
	for i := 0; i < n; i++ {
		injectActiveSession(t, p, fmt.Sprintf("s%d", i), time.Now().Add(-time.Second))
	}

	if err := p.Close(); err != nil {
		t.Fatalf("Close returned err = %v", err)
	}

	// Pool.Close waits on wg for all Phase-2 s.Close goroutines, and s.Close
	// fires notifyClosing synchronously → onClosing has run by return.
	if got := len(p.snapshotLifetimes()); got != n {
		t.Errorf("lifetimes len = %d, want %d (one per session, not double-counted)", got, n)
	}
}

// TestPoolClose_OnClosingBeforePhase1_NoDoubleLifetime pins the reverse
// race ordering to TestPoolClose_RecordsLifetimeOncePerSession: a
// notifyClosing (GOAWAY / heartbeat trip) that fires BEFORE Pool.Close's
// Phase-1 loop must still leave exactly one lifetime recorded.
// Previously Phase-1 did `sh.closingRecorded.Store(true)` unconditionally,
// so the racing onClosing (which already recorded lifetime under its own
// CAS) followed by Phase-1's Store meant Phase-1 also called
// recordLifetime — double-count. Fix uses CompareAndSwap in Phase-1 too.
func TestPoolClose_OnClosingBeforePhase1_NoDoubleLifetime(t *testing.T) {
	p := newTestPool(t, 1, 10)
	sh := injectActiveSession(t, p, "raced", time.Now().Add(-time.Second))

	// Simulate the race: onClosing wins before Pool.Close's Phase-1
	// snapshot loop reaches this handle.
	p.onClosing(sh)
	if got := len(p.snapshotLifetimes()); got != 1 {
		t.Fatalf("precondition: onClosing should have recorded 1 lifetime, got %d", got)
	}

	if err := p.Close(); err != nil {
		t.Fatalf("Close returned err = %v", err)
	}

	if got := len(p.snapshotLifetimes()); got != 1 {
		t.Errorf("lifetimes len after Close = %d, want 1 (Phase-1 must CAS-guard recordLifetime; racing onClosing already recorded it)", got)
	}
}

func TestOnClosing_FiresBeforeOnClose_ViaSessionClose(t *testing.T) {
	// End-to-end: driving Session.ForceClose() must fire OnClosing
	// (dropping the session from sl.ReadyCount) and the eventual
	// notifyClosed must fire OnClose.
	p := newTestPool(t, 1, 10)
	sh := injectActiveSession(t, p, "s1", time.Now().Add(-time.Second))

	// Session.Close transitions to Closing and eventually the fakeStream
	// close hooks flush through to notifyClosed. Use ForceClose so we
	// don't wait on the server-side CloseSession round-trip.
	sh.session.ForceClose(nil)

	// Wait briefly for the async close path to complete.
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if p.sl.ReadyCount() == 0 && p.m.sessionsClosed.Load() == 1 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}

	t.Errorf("after ForceClose: sl.ReadyCount=%d (want 0), sessionsClosed=%d (want 1)",
		p.sl.ReadyCount(), p.m.sessionsClosed.Load())
}

// --- OnClose --------------------------------------------------------------

func TestOnClose_IdxNotFoundStillRecords(t *testing.T) {
	p := newTestPool(t, 1, 10)
	// A handle neither in sl nor startingSessions — the "already
	// proactively removed" path (onClosing already ran, or a bare-metal
	// caller invoked onClose directly). recordSessionClose still fires
	// so the ledger reflects reality.
	stream := newFakeStream()
	sh := newSessionHandle(nil, time.Time{})
	s := NewSession("s-ghost", stream, SessionHooks{}, SessionTypeTable)
	sh.session = s

	p.onClose(sh, nil)
	if got := p.m.sessionsClosed.Load(); got != 1 {
		t.Errorf("sessionsClosed = %d, want 1", got)
	}
}

// --- sweepStuckSessions ---------------------------------------------------

func TestSweepStuckSessions_LeavesFreshAlone(t *testing.T) {
	p := newTestPool(t, 1, 10)
	sh := injectActiveSession(t, p, "s1", time.Now())
	// Transition into WaitServerClose but keep the last-state-change
	// stamp fresh — should be skipped.
	sh.session.state.Store(int32(StateWaitServerClose))
	sh.session.lastStateChangeNano.Store(time.Now().UnixNano())

	p.sweepStuckSessions()

	if State(sh.session.state.Load()) != StateWaitServerClose {
		t.Errorf("fresh WaitServerClose session was swept; state = %v", State(sh.session.state.Load()))
	}
}

func TestSweepStuckSessions_ForceClosesStale(t *testing.T) {
	p := newTestPool(t, 1, 10)
	sh := injectActiveSession(t, p, "s1", time.Now())
	// Fake a session that's been in WaitServerClose past the grace window.
	sh.session.state.Store(int32(StateWaitServerClose))
	stale := time.Now().Add(-waitServerCloseGrace - time.Second).UnixNano()
	sh.session.lastStateChangeNano.Store(stale)

	p.sweepStuckSessions()

	if State(sh.session.state.Load()) != StateClosed {
		t.Errorf("stale WaitServerClose session state = %v, want Closed (ForceClose should have fired)",
			State(sh.session.state.Load()))
	}
}

func TestSweepStuckSessions_LeavesFreshStartingAlone(t *testing.T) {
	p := newTestPool(t, 1, 10)
	sh := injectStartingSession(t, p, "s-starting-fresh")
	sh.session.lastStateChangeNano.Store(time.Now().UnixNano())

	p.sweepStuckSessions()

	if got := sh.session.State(); got != StateStarting {
		t.Errorf("fresh Starting session was swept; state = %v", got)
	}
	p.mu.Lock()
	_, stillStarting := p.startingSessions[sh]
	p.mu.Unlock()
	if !stillStarting {
		t.Error("fresh Starting session removed from startingSessions")
	}
}

func TestSweepStuckSessions_ForceClosesStaleStarting(t *testing.T) {
	baseFactory, closeStreams := newStubStreamFactory()
	var dials atomic.Int32
	factory := func(ctx context.Context) (Stream, error) {
		dials.Add(1)
		return baseFactory(ctx)
	}

	p := NewSessionPoolImpl(
		uint64(1),
		"sweep-starting-pool",
		factory,
		&spb.OpenSessionRequest{ProtocolVersion: 1},
		nil,
		SessionTypeTable, true,
	)
	p.sizer.UpdateConfig(&spb.SessionClientConfiguration_SessionPoolConfiguration{
		MinSessionCount: 1, MaxSessionCount: 2,
	})
	// Capacity 2 + 5s penalty lets us assert that the swept session released
	// its slot WITH a penalty while still giving the re-driven Tick a free
	// slot to dial a replacement.
	p.budget.UpdateConfig(2, 5*time.Second)

	go func() {
		<-p.poolCtx.Done()
		closeStreams()
	}()
	t.Cleanup(func() {
		closeStreams()
		_ = p.Close()
	})

	// Seed one hung session (fakeStream never replies to OpenSession).
	p.Tick(p.poolCtx)

	var sh *SessionHandle
	waitFor(t, 2*time.Second, func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		for h := range p.startingSessions {
			if h.session != nil && h.session.State() == StateStarting {
				sh = h
				return true
			}
		}
		return false
	}, "hung session enters startingSessions in StateStarting")

	if got := dials.Load(); got != 1 {
		t.Fatalf("dials before sweep = %d, want 1", got)
	}

	tr := p.budget.(*AdaptiveSessionThrottler)
	tr.mu.Lock()
	inUseBefore, penBefore := tr.inUse, len(tr.penalties)
	tr.mu.Unlock()
	if inUseBefore != 1 || penBefore != 0 {
		t.Fatalf("budget before sweep: inUse=%d penalties=%d, want 1 and 0", inUseBefore, penBefore)
	}

	// Backdate state change past startingSessionGrace so sweepStuckSessions
	// treats the handshake as hung without sleeping 30s.
	sh.session.lastStateChangeNano.Store(time.Now().Add(-startingSessionGrace - time.Second).UnixNano())

	p.sweepStuckSessions()

	if got := sh.session.State(); got != StateClosed {
		t.Fatalf("stale Starting session state = %v, want %v", got, StateClosed)
	}
	if got := State(sh.session.prevStateAtClose.Load()); got != StateStarting {
		t.Errorf("prevStateAtClose = %v, want %v", got, StateStarting)
	}

	p.mu.Lock()
	_, stillStarting := p.startingSessions[sh]
	p.mu.Unlock()
	if stillStarting {
		t.Error("swept Starting session still present in startingSessions")
	}

	if got := p.consecutiveFailures.Load(); got != 1 {
		t.Errorf("consecutiveFailures after swept Starting session = %d, want 1", got)
	}

	// Verify budget slot was released with failure penalty.
	tr.mu.Lock()
	penAfter := len(tr.penalties)
	tr.mu.Unlock()
	if penAfter != 1 {
		t.Errorf("budget penalties after sweep = %d, want 1 (Release(false) must apply penalty)", penAfter)
	}

	// ForceClose must have cancelled sessionCtx so readLoop/heartbeatLoop unwind.
	unwound := make(chan struct{})
	go func() {
		sh.session.WaitGoroutines()
		close(unwound)
	}()
	select {
	case <-unwound:
	case <-time.After(2 * time.Second):
		t.Fatal("swept Starting session goroutines did not unwind after ForceClose")
	}

	// onClose's starting branch must re-drive spawnTickOnce to dial a replacement.
	waitFor(t, 2*time.Second, func() bool { return dials.Load() >= 2 }, "spawnTickOnce re-drives dial")
}

func TestSweepStuckSessions_ForceClosesStaleNew(t *testing.T) {
	p := newTestPool(t, 1, 10)
	sh := injectStartingSession(t, p, "s-new-stale")
	sh.session.state.Store(int32(StateNew))
	sh.session.lastStateChangeNano.Store(time.Now().Add(-startingSessionGrace - time.Second).UnixNano())

	p.sweepStuckSessions()

	if got := sh.session.State(); got != StateClosed {
		t.Errorf("stale StateNew starting session state = %v, want %v", got, StateClosed)
	}
	p.mu.Lock()
	_, stillStarting := p.startingSessions[sh]
	p.mu.Unlock()
	if stillStarting {
		t.Error("swept StateNew session still present in startingSessions")
	}
}

// --- OnStart no-op --------------------------------------------------------

func TestOnStart_NoOp(t *testing.T) {
	p := newTestPool(t, 1, 10)
	// OnStart takes a ctx and does nothing. Just verify it doesn't
	// panic and doesn't touch any counters.
	before := p.m.sessionsOpened.Load()
	p.onStart(nil)
	if got := p.m.sessionsOpened.Load(); got != before {
		t.Errorf("OnStart mutated sessionsOpened: %d → %d", before, got)
	}
}

// --- maintenance-loop lifetime ---------------------------------------------

// countMaintenanceLoops reports how many startMaintenanceLoop goroutines are
// currently alive process-wide. Matching on the frame name rather than a raw
// runtime.NumGoroutine delta keeps the assertion immune to unrelated
// goroutines (readLoops, OTel exporters) that other tests leave running.
func countMaintenanceLoops() int {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	return strings.Count(string(buf), "(*SessionPoolImpl).startMaintenanceLoop.func")
}

// awaitMaintenanceLoops polls countMaintenanceLoops until it reaches want,
// returning the last observed value. Close cancels the loops but does not
// join them, and Start launches them asynchronously, so both directions
// need a settle window.
func awaitMaintenanceLoops(t *testing.T, want int) int {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	got := countMaintenanceLoops()
	for got != want && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
		got = countMaintenanceLoops()
	}
	return got
}

// TestPoolClose_UnwindsMaintenanceLoops is the regression test for the
// pool-eviction goroutine leak.
//
// Start's three maintenance loops (AFE prune, WaitServerClose sweep, slow
// metrics) used to select on a ctx handed in by the caller — in production the
// session Client's process-lifetime BackgroundCtx — while Close only cancelled
// the pool's own poolCtx. Nothing ever cancelled the loops, so every pool
// teardown leaked three goroutines, and because each loop closure captures p,
// each leaked goroutine pinned an entire SessionPoolImpl (metrics ring
// buffers, sessionList) on the heap. session.TableCache TTL eviction Closes
// pools continuously, so the leak grew without bound over a process's life.
//
// Closing pools in a loop here means a regression shows up as growth, not just
// a single stuck goroutine.
func TestPoolClose_UnwindsMaintenanceLoops(t *testing.T) {
	const (
		wantPerPool = 3 // prune + stuck-session sweep + slow metrics
		iterations  = 3
	)

	baseline := countMaintenanceLoops()

	for i := 0; i < iterations; i++ {
		factory, closeStreams := newStubStreamFactory()
		p := NewSessionPoolImpl(
			uint64(i+1),
			"maint-loop-pool",
			factory,
			&spb.OpenSessionRequest{ProtocolVersion: 1},
			nil,
			SessionTypeTable, true,
		)

		p.Start()
		if got := awaitMaintenanceLoops(t, baseline+wantPerPool); got != baseline+wantPerPool {
			t.Fatalf("iteration %d: after Start, %d maintenance goroutines, want %d "+
				"(test is only meaningful if Start actually launches them)", i, got, baseline+wantPerPool)
		}

		// Unblock any readLoop parked on fakeStream.Recv first, or Close's
		// Phase-5 spawns.Wait never returns.
		closeStreams()
		if err := p.Close(); err != nil {
			t.Fatalf("iteration %d: Close returned err = %v", i, err)
		}

		// Close does not wait on the maintenance loops, so we poll here
		// to allow them to finish unwinding.
		if got := awaitMaintenanceLoops(t, baseline); got != baseline {
			t.Fatalf("iteration %d: after Close, %d maintenance goroutines, want %d "+
				"— pool maintenance loops outlived Close (leak)", i, got, baseline)
		}
	}
}

// TestPoolClose_UnblocksReadLoopsViaCtxCancel is the regression test for the
// 44-minute Close deadlock on TestPool_LeastInFlight_FansOutAcrossAFEs and
// its siblings — surfaced in CI as a `spawns.Wait` stack parked on
// `Session.WaitGoroutines → readLoop → fakeStream.Recv (chan receive)`.
//
// In the failure, a Tick-spawned createSession had a readLoop parked on
// fakeStream.Recv (a plain <-f.recv), which does not observe context
// cancellation. When Close reached Phase-5 spawns.Wait, its Phase-4
// poolCancel had already fired — but the newTestPool poolCtx.Done →
// closeStreams bridge is asynchronous, and any timing where its close hadn't
// reached every stream still had readLoops parked forever. Result: 44 min
// hang until the test framework killed the process.
//
// The fix binds dialCtx (derived from poolCtx) into every fakeStream and
// makes fakeStream.Recv select on that ctx alongside its recv chan — so a
// poolCancel synchronously unblocks every readLoop regardless of whether
// the bridge has scheduled yet. This test forces the exact CI scenario:
// a real Tick-spawned createSession + readLoop, then Close called
// WITHOUT the newTestPool cleanup bridge in the loop, and asserts Close
// returns well under the pool's 30-second internal budget.
func TestPoolClose_UnblocksReadLoopsViaCtxCancel(t *testing.T) {
	factory, closeStreams := newStubStreamFactory()
	// Cleanup on error / t.Fatal path — the happy path proves Close alone
	// is sufficient.
	t.Cleanup(closeStreams)

	p := NewSessionPoolImpl(
		uint64(1),
		"ctx-unblock-pool",
		factory,
		&spb.OpenSessionRequest{ProtocolVersion: 1},
		nil,
		SessionTypeTable, true,
	)
	// Configure a small pool so Tick fires createSessions we can wait for.
	p.sizer.UpdateConfig(&spb.SessionClientConfiguration_SessionPoolConfiguration{
		MinSessionCount: 3, MaxSessionCount: 10,
	})

	// Kick Tick synchronously so we know its spawns have been Added
	// before Close begins.
	p.Tick(p.poolCtx)

	// Wait until at least one createSession has entered startingSessions —
	// that means s.Start returned, which means readLoop is spawned and
	// parked on fakeStream.Recv. Sessions never reach Ready in this test
	// (nothing feeds an OpenSessionResponse into the fake), so we key on
	// the starting-set, not sl.
	countStarting := func() int {
		p.mu.Lock()
		defer p.mu.Unlock()
		return len(p.startingSessions)
	}
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if countStarting() >= 1 {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	if got := countStarting(); got == 0 {
		t.Fatalf("no session reached startingSessions within 500ms — Tick did not spawn a readLoop, test is vacuous")
	}

	// Close with a tight timeout: pre-fix this parks for the pool's full
	// 30s Phase-3 budget and then hangs indefinitely on Phase-5. Post-fix
	// it returns essentially immediately.
	done := make(chan error, 1)
	go func() { done <- p.Close() }()

	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Close returned err = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("Close did not return within 5s — poolCancel failed to unblock readLoops parked on fakeStream.Recv")
	}
}

// TestPoolStart_AfterClose_LoopsExitImmediately guards the Start-after-Close
// order. maintCtx is already cancelled by then, so any loop Start launches
// must fall out on its first select rather than tick against a torn-down
// pool — leaving the count back at baseline.
func TestPoolStart_AfterClose_LoopsExitImmediately(t *testing.T) {
	baseline := countMaintenanceLoops()

	factory, closeStreams := newStubStreamFactory()
	p := NewSessionPoolImpl(
		uint64(1),
		"start-after-close-pool",
		factory,
		&spb.OpenSessionRequest{ProtocolVersion: 1},
		nil,
		SessionTypeTable, true,
	)
	closeStreams()
	if err := p.Close(); err != nil {
		t.Fatalf("Close returned err = %v", err)
	}

	p.Start()
	if got := awaitMaintenanceLoops(t, baseline); got != baseline {
		t.Errorf("Start after Close launched maintenance loops: %d goroutines, want %d", got, baseline)
	}
}
