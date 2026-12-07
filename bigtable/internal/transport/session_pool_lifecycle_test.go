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
	"testing"
	"time"

	spb "cloud.google.com/go/bigtable/apiv2/bigtablepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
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

// countGoroutinesMatching reports how many live goroutine stacks contain substr.
func countGoroutinesMatching(substr string) int {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	return strings.Count(string(buf), substr)
}

// countMaintenanceLoops reports how many startMaintenanceLoop goroutines are
// currently alive process-wide. Matching on the frame name rather than a raw
// runtime.NumGoroutine delta keeps the assertion immune to unrelated
// goroutines (readLoops, OTel exporters) that other tests leave running.
func countMaintenanceLoops() int {
	return countGoroutinesMatching("(*SessionPoolImpl).startMaintenanceLoop.func")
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
	if got := countGoroutinesMatching("(*SessionPoolImpl).startHeartbeatWatchdogLoop.func"); got != 0 {
		t.Errorf("Start after Close launched %d heartbeat watchdog goroutines, want 0", got)
	}
}

// TestPool_LiveSessionsGoroutineBudget verifies that pooled sessions use only
// 1 session-owned goroutine (readLoop) — no parked createSession worker, no
// per-session cancel-supervisor goroutine, and no per-session heartbeatLoop —
// plus 1 shared pool-level heartbeat watchdog, and that Close() synchronously
// joins every session goroutine and the pool watchdog before returning.
func TestPool_LiveSessionsGoroutineBudget(t *testing.T) {
	const numSessions = 50

	factory := func(ctx context.Context) (Stream, error) {
		fs := newFakeStream().bindCtx(ctx)
		fs.recv <- recvOp{resp: &spb.SessionResponse{
			Payload: &spb.SessionResponse_OpenSession{OpenSession: &spb.OpenSessionResponse{}},
		}}
		return fs, nil
	}

	baselineMaint := countMaintenanceLoops()
	baselineReadLoops := countGoroutinesMatching("(*Session).readLoop")
	baselineHeartbeatLoops := countGoroutinesMatching("(*Session).heartbeatLoop")
	baselineCreateSessions := countGoroutinesMatching("(*SessionPoolImpl).createSession")
	baselineWatchdogs := countGoroutinesMatching("(*SessionPoolImpl).startHeartbeatWatchdogLoop.func")
	baselineTotal := runtime.NumGoroutine()

	p := NewSessionPoolImpl(
		uint64(42),
		"goroutine-budget-pool",
		factory,
		&spb.OpenSessionRequest{ProtocolVersion: 1},
		nil,
		SessionTypeTable, false,
	)
	p.budget.UpdateConfig(numSessions*2, 10*time.Millisecond)
	p.sizer.UpdateConfig(&spb.SessionClientConfiguration_SessionPoolConfiguration{
		MinSessionCount: numSessions,
		MaxSessionCount: numSessions,
	})

	p.Start()
	waitFor(t, 5*time.Second, func() bool {
		return p.sl.ReadyCount() == numSessions
	}, fmt.Sprintf("%d ready sessions", numSessions))
	waitFor(t, 5*time.Second, func() bool {
		return countGoroutinesMatching("(*SessionPoolImpl).createSession") == baselineCreateSessions
	}, "createSession workers exit immediately after Start")

	gotReadLoops := countGoroutinesMatching("(*Session).readLoop") - baselineReadLoops
	gotHeartbeatLoops := countGoroutinesMatching("(*Session).heartbeatLoop") - baselineHeartbeatLoops
	gotWatchdogs := countGoroutinesMatching("(*SessionPoolImpl).startHeartbeatWatchdogLoop.func") - baselineWatchdogs
	deltaTotal := runtime.NumGoroutine() - baselineTotal
	t.Logf("50 live pooled sessions: total goroutine delta=%d (readLoops=%d, heartbeatLoops=%d, poolWatchdogs=%d)",
		deltaTotal, gotReadLoops, gotHeartbeatLoops, gotWatchdogs)

	if gotReadLoops != numSessions {
		t.Errorf("live readLoop goroutines = %d, want %d", gotReadLoops, numSessions)
	}
	if gotHeartbeatLoops != 0 {
		t.Errorf("live per-session heartbeatLoop goroutines = %d, want 0 (pooled sessions use pool watchdog)", gotHeartbeatLoops)
	}
	if gotWatchdogs != 1 {
		t.Errorf("live pool heartbeat watchdog goroutines = %d, want 1", gotWatchdogs)
	}
	// Expected: 50 readLoops + 3 maintenance loops + 1 pool watchdog = 54.
	// Before this change: 4*50 + 3 = 203. Allow small slack for runtime noise.
	if deltaTotal > numSessions+15 {
		t.Errorf("total goroutine delta for %d live sessions = %d, want <= %d (expected ~%d)",
			numSessions, deltaTotal, numSessions+15, numSessions+4)
	}

	if err := p.Close(); err != nil {
		t.Fatalf("Close returned err = %v", err)
	}

	// Close Phase 5/6 must have synchronously joined every readLoop and the
	// pool heartbeat watchdog before returning — no polling needed here.
	if got := countGoroutinesMatching("(*Session).readLoop"); got != baselineReadLoops {
		t.Errorf("after Close, readLoop goroutines = %d, want %d (leak)", got, baselineReadLoops)
	}
	if got := countGoroutinesMatching("(*SessionPoolImpl).startHeartbeatWatchdogLoop.func"); got != baselineWatchdogs {
		t.Errorf("after Close, heartbeat watchdog goroutines = %d, want %d (leak)", got, baselineWatchdogs)
	}
	if got := awaitMaintenanceLoops(t, baselineMaint); got != baselineMaint {
		t.Errorf("after Close, maintenance loops = %d, want %d", got, baselineMaint)
	}
}

// TestPool_HeartbeatWatchdog_ForceClosesStalledVRPCWithFastKeepAlive proves
// the pool-level heartbeat watchdog reacts to fast server-negotiated KeepAlive
// values via SessionParametersResponse and force-closes a session whose
// in-flight vRPC stalls without heartbeats.
func TestPool_HeartbeatWatchdog_ForceClosesStalledVRPCWithFastKeepAlive(t *testing.T) {
	factory := func(ctx context.Context) (Stream, error) {
		fs := newFakeStream().bindCtx(ctx)
		fs.recv <- recvOp{resp: &spb.SessionResponse{
			Payload: &spb.SessionResponse_OpenSession{OpenSession: &spb.OpenSessionResponse{}},
		}}
		fs.recv <- recvOp{resp: &spb.SessionResponse{
			Payload: &spb.SessionResponse_SessionParameters{
				SessionParameters: &spb.SessionParametersResponse{
					KeepAlive: durationpb.New(20 * time.Millisecond),
				},
			},
		}}
		return fs, nil
	}

	p := NewSessionPoolImpl(
		uint64(43),
		"watchdog-missed-hb-pool",
		factory,
		&spb.OpenSessionRequest{ProtocolVersion: 1},
		nil,
		SessionTypeTable, true,
	)
	p.sizer.UpdateConfig(&spb.SessionClientConfiguration_SessionPoolConfiguration{
		MinSessionCount: 1,
		MaxSessionCount: 1,
	})
	t.Cleanup(func() { _ = p.Close() })

	p.Start()
	waitFor(t, 2*time.Second, func() bool { return p.sl.ReadyCount() == 1 }, "session ready")

	// Start a vRPC that receives no reply and no heartbeats. Caller ctx is
	// much longer (2s) than the negotiated 20ms KeepAlive.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	start := time.Now()
	_, err := p.Invoke(ctx, newRoundTripDesc(), "stalled-req")
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("Invoke succeeded on stalled stream, want ErrUnavailableHeartBeatMissed")
	}
	if !errors.Is(err, ErrUnavailableHeartBeatMissed) {
		t.Errorf("Invoke err = %v, want errors.Is(_, ErrUnavailableHeartBeatMissed)", err)
	}
	if code := status.Code(err); code != codes.Unavailable {
		t.Errorf("status.Code(err) = %v, want Unavailable", code)
	}
	if elapsed > 500*time.Millisecond {
		t.Errorf("watchdog detection took %v for 20ms KeepAlive, want <= 500ms", elapsed)
	}
	waitFor(t, time.Second, func() bool {
		return p.snapshotCloseReasons()["MissedHeartbeat"] >= 1
	}, "MissedHeartbeat close reason recorded")
}

// TestPool_HeartbeatWatchdog_IdleSessionsNotClosed verifies that idle pooled
// sessions (no active vRPC) are never falsely force-closed by the pool-level
// heartbeat watchdog even well past their negotiated KeepAlive interval.
func TestPool_HeartbeatWatchdog_IdleSessionsNotClosed(t *testing.T) {
	const numSessions = 5
	factory := func(ctx context.Context) (Stream, error) {
		fs := newFakeStream().bindCtx(ctx)
		fs.recv <- recvOp{resp: &spb.SessionResponse{
			Payload: &spb.SessionResponse_OpenSession{OpenSession: &spb.OpenSessionResponse{}},
		}}
		fs.recv <- recvOp{resp: &spb.SessionResponse{
			Payload: &spb.SessionResponse_SessionParameters{
				SessionParameters: &spb.SessionParametersResponse{
					KeepAlive: durationpb.New(20 * time.Millisecond),
				},
			},
		}}
		return fs, nil
	}

	p := NewSessionPoolImpl(
		uint64(44),
		"watchdog-idle-pool",
		factory,
		&spb.OpenSessionRequest{ProtocolVersion: 1},
		nil,
		SessionTypeTable, true,
	)
	p.sizer.UpdateConfig(&spb.SessionClientConfiguration_SessionPoolConfiguration{
		MinSessionCount: numSessions,
		MaxSessionCount: numSessions,
	})
	t.Cleanup(func() { _ = p.Close() })

	p.Start()
	waitFor(t, 2*time.Second, func() bool { return p.sl.ReadyCount() == numSessions }, "idle sessions ready")

	// Sleep well past multiple 20ms KeepAlive intervals with no vRPCs.
	time.Sleep(150 * time.Millisecond)

	if got := p.sl.ReadyCount(); got != numSessions {
		t.Errorf("ReadyCount after idle wait = %d, want %d (idle sessions must not be closed)", got, numSessions)
	}
	if got := p.m.sessionsClosed.Load(); got != 0 {
		t.Errorf("sessionsClosed after idle wait = %d, want 0", got)
	}
}

// TestPoolClose_LateOnActiveTrackedOnSessionLoops exercises the race where
// OpenSessionResponse delivers onActive concurrently with Pool.Close setting
// p.closed=true. Tracking the async ForceClose on p.sessionLoops (instead of
// p.spawns) must remain race-free under -race and join cleanly before Close
// returns.
func TestPoolClose_LateOnActiveTrackedOnSessionLoops(t *testing.T) {
	const numSessions = 16
	baselineReadLoops := countGoroutinesMatching("(*Session).readLoop")

	var (
		mu      sync.Mutex
		streams []*fakeStream
	)
	factory := func(ctx context.Context) (Stream, error) {
		fs := newFakeStream().bindCtx(ctx)
		mu.Lock()
		streams = append(streams, fs)
		mu.Unlock()
		return fs, nil
	}

	p := NewSessionPoolImpl(
		uint64(45),
		"late-onactive-pool",
		factory,
		&spb.OpenSessionRequest{ProtocolVersion: 1},
		nil,
		SessionTypeTable, false,
	)
	p.budget.UpdateConfig(numSessions*2, 10*time.Millisecond)
	p.sizer.UpdateConfig(&spb.SessionClientConfiguration_SessionPoolConfiguration{
		MinSessionCount: numSessions,
		MaxSessionCount: numSessions,
	})

	p.Tick(p.poolCtx)
	waitFor(t, 2*time.Second, func() bool {
		p.mu.Lock()
		n := len(p.startingSessions)
		p.mu.Unlock()
		return n == numSessions
	}, "all sessions in startingSessions")

	// Race OpenSessionResponse delivery (triggering onActive) against Close.
	var sendWG sync.WaitGroup
	mu.Lock()
	snap := append([]*fakeStream(nil), streams...)
	mu.Unlock()
	sendWG.Add(1)
	go func() {
		defer sendWG.Done()
		for _, fs := range snap {
			fs.recv <- recvOp{resp: &spb.SessionResponse{
				Payload: &spb.SessionResponse_OpenSession{OpenSession: &spb.OpenSessionResponse{}},
			}}
		}
	}()

	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	sendWG.Wait()

	if got := countGoroutinesMatching("(*Session).readLoop"); got != baselineReadLoops {
		t.Errorf("after Close, readLoop goroutines = %d, want %d (leak)", got, baselineReadLoops)
	}
}
