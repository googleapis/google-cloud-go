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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	spb "cloud.google.com/go/bigtable/apiv2/bigtablepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// newStubStreamFactory returns a streamFactory that hands out fresh
// fakeStreams and a closeAll function that closes every stream the
// factory produced. Tests that use SessionPoolImpl.CheckoutSession end
// up triggering Tick → createSession → Session.Start, which
// spawns a readLoop parked on fakeStream.Recv forever unless the recv
// channel is closed. Wire closeAll into t.Cleanup so those readLoops
// exit at end of test instead of accumulating across -count=N runs.
func newStubStreamFactory() (factory func(context.Context) (Stream, error), closeAll func()) {
	var mu sync.Mutex
	var streams []*fakeStream
	var closed bool
	factory = func(ctx context.Context) (Stream, error) {
		mu.Lock()
		defer mu.Unlock()
		if closed {
			// After closeAll ran, refuse new streams so a fire-and-forget
			// createSession spawned by (e.g.) onClosing → spawnTickOnce
			// after cleanup can't produce a fresh unblocked fakeStream
			// that leaks its readLoop past p.Close.
			return nil, errors.New("newStubStreamFactory: closed")
		}
		// Bind the dial ctx into the stream so its Recv unblocks with
		// ctx.Err() when the caller cancels dialCtx — matching real gRPC
		// stream cancellation semantics. Without this, a Close/cancel
		// race where the poolCtx.Done→closeStreams bridge hasn't run yet
		// leaves the stream's Recv parked and Close's Phase-5 spawns.Wait
		// deadlocks. dialCtx in production is derived from poolCtx, so
		// this makes readLoop always unblock on Close regardless of the
		// bridge's scheduling.
		s := newFakeStream().bindCtx(ctx)
		streams = append(streams, s)
		return s, nil
	}
	closeAll = func() {
		mu.Lock()
		defer mu.Unlock()
		closed = true
		for _, s := range streams {
			s.Close()
		}
	}
	return factory, closeAll
}

// injectActiveSession builds a fakeStream-backed Session in StateReady,
// wraps it in a SessionHandle, and registers it with the pool's
// sessionList. Bypasses the real Start/handshake path so tests can
// exercise pool-level logic in milliseconds. Since sl is now the sole
// store of active handles, this mirrors createSession + onActive's
// minimum required state: build sh, wire hook closures, register into
// sl. PeerInfo stays nil, so the handle lands in the AfeID=0 bucket —
// fine for pool-level tests that don't care about AFE fanout.
//
// sh.activated is stamped true to match production's onActive path,
// which is the "session reached StateReady" signal noteAbnormalCloseIfAny
// keys off of. Tests that want a "never activated" (FailedToStart-style)
// handle should use injectStartingSession instead.
func injectActiveSession(t testing.TB, p *SessionPoolImpl, name string, createdAt time.Time) *SessionHandle {
	t.Helper()
	stream := newFakeStream()
	sh := newSessionHandle(nil, createdAt)
	s := NewSession(name, stream, SessionHooks{
		OnStart:       p.onStart,
		OnActive:      func(_ *Session) { p.onActive(sh) },
		OnSlotDrained: func() { p.releaseOrHandoff(sh) },
		OnClosing:     func(_ *Session) { p.onClosing(sh) },
		OnClose:       func(_ *Session, err error) { p.onClose(sh, err) },
	}, SessionTypeTable)
	s.state.Store(int32(StateReady))
	sh.session = s
	sh.activated.Store(true)

	p.sl.OnSessionStarted(sh)
	return sh
}

// injectStartingSession builds a fakeStream-backed Session that has NOT
// yet reached StateReady (StateStarting), registers it in the pool's
// startingSessions set, and returns the handle. Used by consecutive-
// failure tests to drive the state-based abnormal-close classification
// (`sh.activated == false` → abnormal). Does NOT register the handle
// with sl — mirrors production's createSession failure window between
// startingSessions insert and onActive.
func injectStartingSession(t testing.TB, p *SessionPoolImpl, name string) *SessionHandle {
	t.Helper()
	stream := newFakeStream()
	sh := newSessionHandle(nil, time.Now())
	s := NewSession(name, stream, SessionHooks{
		OnStart:       p.onStart,
		OnActive:      func(_ *Session) { p.onActive(sh) },
		OnSlotDrained: func() { p.releaseOrHandoff(sh) },
		OnClosing:     func(_ *Session) { p.onClosing(sh) },
		OnClose:       func(_ *Session, err error) { p.onClose(sh, err) },
	}, SessionTypeTable)
	s.state.Store(int32(StateStarting))
	sh.session = s

	p.mu.Lock()
	p.startingSessions[sh] = struct{}{}
	p.syncStartingCountLocked()
	p.mu.Unlock()
	return sh
}

func newTestPool(t testing.TB, min, max int) *SessionPoolImpl {
	t.Helper()
	factory, closeStreams := newStubStreamFactory()
	p := NewSessionPoolImpl(
		uint64(1),
		"test-pool",
		factory,
		&spb.OpenSessionRequest{ProtocolVersion: 1},
		nil,
		SessionTypeTable, true,
	)
	// Configure min/max via the sizer directly instead of pool.UpdateConfig.
	// pool.UpdateConfig fires spawnTickOnce as its last step; under the
	// full-suite run that async Tick has time to (a) record a scaling
	// event into p.m.scalingHistory (breaking TestRecordScaling_RingCaps'
	// assertion that snap[0].Before starts at 3, not 4), and (b) spawn a
	// createSession whose readLoop parks on fakeStream.Recv forever —
	// fakeStream.Recv is a channel receive that does NOT observe ctx
	// cancellation, so p.Close's Phase-5 spawns.Wait deadlocks past the
	// 30s timeout in TestPoolClose_DrainsParkedWaitersWithSentinel.
	// Tests that specifically exercise pool.UpdateConfig (e.g.
	// TestConsecutiveFailures_UpdateConfigHonoredByTrip) still call it
	// explicitly in-body; their cleanup's closeStreams-before-Close
	// order unblocks any tick-spawned createSession.
	p.sizer.UpdateConfig(&spb.SessionClientConfiguration_SessionPoolConfiguration{
		MinSessionCount: int32(min), MaxSessionCount: int32(max),
	})
	// Bridge poolCtx cancellation to closeStreams so a test that calls
	// p.Close() in-body (rather than relying on cleanup ordering) still
	// unblocks any parked readLoops: Close's Phase-4 cancels poolCtx,
	// which then wakes this goroutine, which closes every fakeStream and
	// lets readLoop's Recv return so spawns.Wait can complete.
	go func() {
		<-p.poolCtx.Done()
		closeStreams()
	}()
	// Close streams before closing the pool: the pool's Close waits for
	// per-session teardown, which requires the readLoop goroutines to
	// exit — and they won't while parked on fakeStream.Recv.
	t.Cleanup(func() {
		closeStreams()
		_ = p.Close()
	})
	return p
}

// TestSessionPool_Close_CompletesWithIdleSessions verifies that Close()
// returns promptly when sessions have nothing in flight, well within the 30s
// internal budget, and that poolCtx is cancelled after.
func TestSessionPool_Close_CompletesWithIdleSessions(t *testing.T) {
	p := newTestPool(t, 1, 10)

	// Three idle sessions registered with the pool. None have in-flight
	// VRPCs, so Session.Close should flip them to Closing and signal
	// quiescent immediately, letting the pool drain fast.
	for i := 0; i < 3; i++ {
		injectActiveSession(t, p, "idle", time.Now())
	}

	done := make(chan error, 1)
	go func() { done <- p.Close() }()

	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Close returned err = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not return within 5s for idle sessions (budget is 30s)")
	}

	// poolCtx must be cancelled after Close.
	select {
	case <-p.poolCtx.Done():
	default:
		t.Error("poolCtx not cancelled after Close()")
	}
}

// TestSessionPool_Close_BoundedByTimeout is skipped: constructing a stuck
// session that ignores Close() requires real readLoop/Send plumbing that
// blocks unrecoverably, which is hard to do safely in a unit test. The 30s
// timeout path is exercised in integration tests.
func TestSessionPool_Close_BoundedByTimeout(t *testing.T) {
	t.Skip("requires a session that ignores Close — see integration tests")
}

// TestTick_NoLongerPrunesOverprovisioned verifies the passive-
// shrink design: Tick with a scale-down delta must be a no-op
// — the pool shrinks only via OnClose's replace-on-death gate, not via a
// periodic prune. Regression guard against re-introducing the burst-then-
// lull oscillation that the earlier active-scale-down design produced.
func TestTick_NoLongerPrunesOverprovisioned(t *testing.T) {
	p := newTestPool(t, 1, 20)
	// 10 idle sessions, none in-flight → sizer will compute
	// desired ≈ minSessions (5-ish) and delta will be negative.
	// Tick must observe the negative delta and NOT shrink
	// the pool — regression guard for the removed active-scale-down.
	for i := 0; i < 10; i++ {
		sh := injectActiveSession(t, p, "idle", time.Now().Add(-time.Hour))
		_ = sh
	}

	before := p.sl.ReadyCount()
	p.Tick(context.Background())
	after := p.sl.ReadyCount()

	if after != before {
		t.Errorf("Tick pruned sessions: before=%d after=%d — scale-down must be advisory, not proactive", before, after)
	}
}

// TestSizer_ScaleDownIsAdvisory confirms the sizer still RETURNS a
// negative delta on overprovision (so ScalingHistory / callers can see
// the intent) but the calling site (Tick) must not act on it.
// The paired assertion above proves the caller is well-behaved; this one
// pins the sizer contract.
func TestSizer_ScaleDownIsAdvisory(t *testing.T) {
	// InUse=1, Pending=0, Ready=10 → desired ≈ 2, immediate=10.
	// Expect delta = 2 - 10 = -8 with Branch = "scale-down".
	stats := &PoolStats{ReadyCount: 10, InUseCount: 1}
	sizer := NewPoolSizer(func() *PoolStats { return stats }, 1, 20, 0.5)
	d := sizer.Decide()
	if d.Branch != "scale-down" {
		t.Fatalf("Branch = %q, want scale-down", d.Branch)
	}
	if d.Delta >= 0 {
		t.Errorf("Delta = %d, want negative (advisory scale-down)", d.Delta)
	}
}

// TestSessionPool_Invoke_RecordsSlowCheckoutFailure pins the fix for the
// pool-exhaustion blind spot: if CheckoutSession errors out (typically ctx
// deadline while parked waiting on freeSignal), Invoke must still push a
// row into the slow-vRPC ring — otherwise the exact incident an operator
// opens sessionz to debug ("pool saturated, everything timing out") leaves
// no evidence in the debug UI.
func TestSessionPool_Invoke_RecordsSlowCheckoutFailure(t *testing.T) {
	// Dial that blocks until its own ctx (poolCtx, wrapped) fires. No
	// session ever lands, so CheckoutSession is forced to park on
	// freeSignal until the caller's ctx cancels.
	neverDialing := func(ctx context.Context) (Stream, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	p := NewSessionPoolImpl(
		uint64(1),
		"test-pool",
		neverDialing,
		&spb.OpenSessionRequest{ProtocolVersion: 1},
		nil,
		SessionTypeTable, true,
	)
	p.UpdateConfig(&spb.SessionClientConfiguration_SessionPoolConfiguration{
		MinSessionCount: 0, MaxSessionCount: 1,
	})
	defer p.Close()

	// 50ms ctx budget vs the 10ms defaultSlowThreshold means the checkout
	// wait will comfortably exceed the slow-vRPC record threshold even on
	// slow CI, so the record path fires deterministically.
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := p.Invoke(ctx, newRoundTripDesc(), "hello")
	if err == nil {
		t.Fatal("Invoke on a pool that cannot dial succeeded; want ctx deadline error")
	}

	events := p.snapshotSlowVRpcs()
	if len(events) != 1 {
		t.Fatalf("snapshotSlowVRpcs len = %d, want 1 — checkout failure was not recorded", len(events))
	}
	ev := events[0]
	if ev.Method != "RoundTrip" {
		t.Errorf("Method = %q, want RoundTrip", ev.Method)
	}
	if ev.Success {
		t.Error("Success = true, want false (checkout failed)")
	}
	if ev.PoolWait <= 0 {
		t.Errorf("PoolWait = %v, want > 0", ev.PoolWait)
	}
	if ev.Latency != ev.PoolWait {
		t.Errorf("Latency = %v, PoolWait = %v — must match when all time was in checkout", ev.Latency, ev.PoolWait)
	}
	if ev.Session != "" {
		t.Errorf("Session = %q, want empty (no handle was ever returned)", ev.Session)
	}
	if ev.ErrCode != "DeadlineExceeded" {
		t.Errorf("ErrCode = %q, want DeadlineExceeded", ev.ErrCode)
	}
}

// TestCheckoutSession_ParkedWaiter_DeadlineExceeded pins the ctx-done
// unwind for a caller that made it into the waiter queue: the returned
// error must unwrap to context.DeadlineExceeded, and the waiter must be
// dequeued cleanly (no ghost entry left for a later signalFree to burn
// on). Together these are the contract callers rely on when their
// per-request deadline shorter than session-open time expires while
// they're parked — the shape of pool-side backpressure.
func TestCheckoutSession_ParkedWaiter_DeadlineExceeded(t *testing.T) {
	// Dial that blocks until its own ctx (poolCtx, wrapped) fires. No
	// session ever lands, so any CheckoutSession caller is forced to
	// park on the waiter queue until their ctx cancels.
	neverDialing := func(ctx context.Context) (Stream, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	p := NewSessionPoolImpl(
		uint64(1),
		"test-pool",
		neverDialing,
		&spb.OpenSessionRequest{ProtocolVersion: 1},
		nil,
		SessionTypeTable, true,
	)
	p.UpdateConfig(&spb.SessionClientConfiguration_SessionPoolConfiguration{
		MinSessionCount: 0, MaxSessionCount: 1,
	})
	defer p.Close()

	// Short deadline so the test doesn't loiter, long enough that the
	// caller is definitely parked before it fires. Kept as a named
	// const so the wall-time floor below stays coupled to it.
	const parkDeadline = 50 * time.Millisecond

	// Positive parking assertion: observer goroutine watches
	// waitersCount and closes `parked` the moment the caller enqueues.
	// Direct evidence of the waiter path — doesn't rely on timing to
	// infer that we parked. Stopped after CheckoutSession returns so
	// it can't outlive the test if parking never happened.
	parked := make(chan struct{})
	stop := make(chan struct{})
	go func() {
		tick := time.NewTicker(time.Millisecond)
		defer tick.Stop()
		for {
			if p.waitersCount.Load() > 0 {
				close(parked)
				return
			}
			select {
			case <-stop:
				return
			case <-tick.C:
			}
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), parkDeadline)
	defer cancel()

	start := time.Now()
	sh, err := p.CheckoutSession(ctx)
	waited := time.Since(start)
	close(stop)

	if err == nil {
		t.Fatalf("CheckoutSession succeeded (handle=%v); want ctx deadline error", sh)
	}
	if sh != nil {
		t.Errorf("handle = %v, want nil on error", sh)
	}
	if !errors.Is(err, ErrNoSessionsAvailable) {
		t.Errorf("err = %v (type %T), want unwrappable to ErrNoSessionsAvailable (was the pool-exhaustion sentinel dropped?)", err, err)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v (type %T), want unwrappable to context.DeadlineExceeded (was the ctx cause dropped?)", err, err)
	}
	if got := status.Code(err); got != codes.DeadlineExceeded {
		t.Errorf("status.Code(err) = %v, want codes.DeadlineExceeded", got)
	}
	if got := ClassifyErr(err).State; got != StateUncommitted {
		t.Errorf("ClassifyErr(err).State = %v, want StateUncommitted", got)
	}
	// Positive proof we parked (independent of timing).
	select {
	case <-parked:
	default:
		t.Error("waitersCount never observed > 0 — CheckoutSession may have fast-failed before enqueuing")
	}
	// Wall-time sanity: floor derived from parkDeadline (80%) so
	// scaling the deadline auto-scales the floor. Kept as a soft
	// diagnostic — if the observer above missed a very brief parking
	// window, a much-less-than-deadline wall time would still surface
	// the fast-fail regression here.
	if minPark := parkDeadline * 8 / 10; waited < minPark {
		t.Errorf("CheckoutSession returned after %v; want ≥ %v (parkDeadline=%v)", waited, minPark, parkDeadline)
	}

	// waitersCount must have been decremented on the ctx-done path.
	if got := p.waitersCount.Load(); got != 0 {
		t.Errorf("waitersCount = %d after cancelled checkout, want 0", got)
	}
	// Direct queue inspection — belt-and-suspenders since the counter
	// and the list are updated separately. A leftover entry here is the
	// "ghost waiter" bug: a subsequent signalFree would consume a wake
	// token on a caller that already returned.
	p.waitersMu.Lock()
	qlen := p.waiters.Len()
	p.waitersMu.Unlock()
	if qlen != 0 {
		t.Errorf("waiter queue length = %d, want 0 (ghost waiter left after ctx cancel)", qlen)
	}
}

// waitUntilParked blocks until at least one caller is enqueued on the
// pool's waiter queue, or fails the test after a generous timeout. Direct
// evidence of the waiter path so create-failure wake tests don't rely on
// timing to infer that the caller parked.
func waitUntilParked(t testing.TB, p *SessionPoolImpl) {
	t.Helper()
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		if p.waitersCount.Load() > 0 {
			return
		}
		select {
		case <-deadline.C:
			t.Fatal("caller never parked on the waiter queue")
		case <-tick.C:
		}
	}
}

// newDyingStreamFactory returns a streamFactory whose every stream dies in
// Starting: the stream's first Recv yields dieErr, so the session's
// readLoop drives handleClose before an OpenSessionResponse ever arrives —
// exactly what happens when the vRPC OpenSession API is not served and the
// server returns an error on the stream. closeAll closes every stream and
// refuses new ones (mirrors newStubStreamFactory) so the pool's
// replace-on-death re-drive loop stops once teardown begins.
func newDyingStreamFactory(dieErr error) (factory func(context.Context) (Stream, error), closeAll func()) {
	var mu sync.Mutex
	var streams []*fakeStream
	var closed bool
	factory = func(_ context.Context) (Stream, error) {
		mu.Lock()
		defer mu.Unlock()
		if closed {
			return nil, errors.New("newDyingStreamFactory: closed")
		}
		s := newFakeStream()
		// Pre-load the terminal error so readLoop's first Recv returns it.
		// recv is buffered, so this never blocks the factory.
		s.recv <- recvOp{err: dieErr}
		streams = append(streams, s)
		return s, nil
	}
	closeAll = func() {
		mu.Lock()
		defer mu.Unlock()
		closed = true
		for _, s := range streams {
			s.Close()
		}
	}
	return factory, closeAll
}

// newDyingPool builds a pool whose every session dies in Starting with
// dieErr. Cleanup mirrors newTestPool: bridge poolCtx cancellation to
// closeStreams and close streams before Close so no readLoop leaks.
func newDyingPool(t testing.TB, min, max int, dieErr error) *SessionPoolImpl {
	t.Helper()
	factory, closeStreams := newDyingStreamFactory(dieErr)
	p := NewSessionPoolImpl(
		uint64(1),
		"dying-pool",
		factory,
		&spb.OpenSessionRequest{ProtocolVersion: 1},
		nil,
		SessionTypeTable, true,
	)
	p.sizer.UpdateConfig(&spb.SessionClientConfiguration_SessionPoolConfiguration{
		MinSessionCount: int32(min), MaxSessionCount: int32(max),
	})
	go func() {
		<-p.poolCtx.Done()
		closeStreams()
	}()
	t.Cleanup(func() {
		closeStreams()
		_ = p.Close()
	})
	return p
}

// TestConsecutiveFailures_StartingDeathsReDriveUntilBreakerTrips is the
// regression test for the deadline-less CheckoutSession hang. Every
// session dies in Starting (vRPC OpenSession not served → Unimplemented),
// so no session ever activates. The fix is that each never-activated close
// re-drives creation, letting the consecutive-failure counter climb past
// the MinSessionCount cohort to ConsecutiveSessionFailureThreshold; the
// breaker then trips and wakes the parked caller with ErrConsecutiveFailures
// carrying the underlying Unimplemented code. Before the fix the counter
// froze at the cold-start cohort, the breaker was unreachable, and a caller
// on context.Background() parked forever.
func TestConsecutiveFailures_StartingDeathsReDriveUntilBreakerTrips(t *testing.T) {
	dieErr := status.Error(codes.Unimplemented, "OpenSession API not served")
	p := newDyingPool(t, 1, 5, dieErr)
	// Threshold 3 exceeds the MinSessionCount(1) cold-start cohort, so the
	// breaker is reachable ONLY because each starting-death re-drives
	// creation. This is the exact gap the fix closes.
	p.consecutiveFailureThreshold.Store(3)

	done := make(chan error, 1)
	go func() {
		// context.Background(): no deadline can rescue this caller — only
		// the breaker trip does. CheckoutSession parks AND kicks the first
		// Tick, seeding the cohort that dies and re-drives.
		_, err := p.CheckoutSession(context.Background())
		done <- err
	}()

	select {
	case err := <-done:
		if !errors.Is(err, ErrConsecutiveFailures) {
			t.Fatalf("CheckoutSession err = %v, want ErrConsecutiveFailures", err)
		}
		if got := status.Code(err); got != codes.Unimplemented {
			t.Fatalf("status.Code(err) = %v, want Unimplemented (underlying cause must propagate through the trip)", got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("CheckoutSession never returned — starting-deaths did not re-drive creation to the breaker (deadline-less hang regressed)")
	}
}

// TestConsecutiveFailures_SingleStartingCloseDoesNotWakeWaiters pins the
// corrected semantics against the reverted first-failure behavior: a single
// never-activated close increments the counter but must NOT wake parked
// waiters. Only the breaker trip (X consecutive failures) may fail them.
func TestConsecutiveFailures_SingleStartingCloseDoesNotWakeWaiters(t *testing.T) {
	p := newTestPool(t, 0, 1)
	// High threshold so one abnormal close can't trip the breaker.
	p.consecutiveFailureThreshold.Store(100)
	// Freeze scaling so onClose's replace-on-death re-drive can't spawn a
	// phantom createSession that muddies the assertion.
	p.mu.Lock()
	p.scalingInProgress = true
	p.mu.Unlock()

	w := &waiter{ready: make(chan struct{})}
	p.waitersMu.Lock()
	w.elem = p.waiters.PushBack(w)
	p.waitersMu.Unlock()
	p.waitersCount.Add(1)

	// A single session dies in Starting.
	sh := injectStartingSession(t, p, "s1")
	p.onClose(sh, nil)

	select {
	case <-w.ready:
		t.Fatal("waiter woken by a single starting-close; only the breaker trip may wake parked waiters")
	case <-time.After(100 * time.Millisecond):
		// Still parked — correct.
	}
	if got := p.consecutiveFailures.Load(); got != 1 {
		t.Fatalf("counter = %d, want 1 (single abnormal close increments but does not trip)", got)
	}

	// Drain the waiter so cleanup's Close doesn't race a live parker.
	p.drainWaitersWithErr(ErrPoolClosed)
	<-w.ready
}

// TestRecordPickDecision_RingWrap verifies the O(1) circular-buffer
// implementation of pickHistory: pre-wrap events are in insertion order,
// post-wrap events preserve oldest-first ordering, and the ring keeps
// exactly maxPickHistory entries. Regression guard against the previous
// shift-based implementation that memmoved the whole buffer per record
// (~24µs p99 CheckoutSession regression at moderate QPS).
func TestRecordPickDecision_RingWrap(t *testing.T) {
	p := newTestPool(t, 1, 10)

	// Phase 1: fill up to cap-1 → snapshot should be insertion-ordered.
	for i := 0; i < maxPickHistory-1; i++ {
		p.recordPickDecision(PickDecision{Reason: "phase1", Winner: AfeID(i + 1)}, "test")
	}
	snap := p.snapshotPickHistory()
	if len(snap) != maxPickHistory-1 {
		t.Fatalf("pre-wrap snapshot len = %d, want %d", len(snap), maxPickHistory-1)
	}
	if snap[0].Decision.Winner != AfeID(1) || snap[len(snap)-1].Decision.Winner != AfeID(maxPickHistory-1) {
		t.Errorf("pre-wrap ordering broken: first=%d last=%d",
			snap[0].Decision.Winner, snap[len(snap)-1].Decision.Winner)
	}

	// Phase 2: overshoot cap by 100 → ring wraps.
	for i := maxPickHistory - 1; i < maxPickHistory+100; i++ {
		p.recordPickDecision(PickDecision{Reason: "phase2", Winner: AfeID(i + 1)}, "test")
	}
	snap = p.snapshotPickHistory()
	if len(snap) != maxPickHistory {
		t.Fatalf("post-wrap snapshot len = %d, want %d (ring must cap)", len(snap), maxPickHistory)
	}
	// After 100 overshoots, the oldest surviving Winner is 101; newest is
	// maxPickHistory+100.
	wantOldest := AfeID(101)
	wantNewest := AfeID(maxPickHistory + 100)
	if snap[0].Decision.Winner != wantOldest {
		t.Errorf("post-wrap oldest = %d, want %d", snap[0].Decision.Winner, wantOldest)
	}
	if snap[len(snap)-1].Decision.Winner != wantNewest {
		t.Errorf("post-wrap newest = %d, want %d", snap[len(snap)-1].Decision.Winner, wantNewest)
	}
	// Ordering must be monotonic (oldest-first).
	for i := 1; i < len(snap); i++ {
		if snap[i].Decision.Winner <= snap[i-1].Decision.Winner {
			t.Fatalf("ordering broken at i=%d: snap[i-1].Winner=%d snap[i].Winner=%d",
				i, snap[i-1].Decision.Winner, snap[i].Decision.Winner)
		}
	}
}

// --- core pool setters + hot-path helpers (session_pool.go) ----------------

func TestNewSessionPoolImpl_Identity(t *testing.T) {
	factory, closeStreams := newStubStreamFactory()
	t.Cleanup(closeStreams)

	p := NewSessionPoolImpl(
		uint64(42),
		"test-pool", factory, &spb.OpenSessionRequest{ProtocolVersion: 1}, nil, SessionTypeTable, true,
	)
	if p.poolID != 42 {
		t.Errorf("poolID = %d, want 42", p.poolID)
	}
	p.Close()
}

// TestSignalFree_NoWaitersIsNoOp verifies the queue-based signalFree
// exits fast when no CheckoutSession caller is parked (nothing to
// wake). Regression guard against re-introducing a cap-1 channel or
// any other "buffer a spare wake-up" scheme.
func TestSignalFree_NoWaitersIsNoOp(t *testing.T) {
	p := newTestPool(t, 1, 10)
	done := make(chan struct{})
	go func() {
		p.signalFree()
		p.signalFree()
		p.signalFree()
		close(done)
	}()
	select {
	case <-done:
		// expected — no blocking
	case <-time.After(100 * time.Millisecond):
		t.Fatal("signalFree blocked with empty waiter queue")
	}
	// No accumulated tokens: signalFree with no waiters is truly a no-op.
	p.waitersMu.Lock()
	remaining := p.waiters.Len()
	p.waitersMu.Unlock()
	if remaining != 0 {
		t.Errorf("waiters queue = %d, want 0 (signalFree must not add anything)", remaining)
	}
}

// TestSignalFree_WakesHeadWaiter parks two waiters directly on the
// queue and verifies the first signalFree wakes exactly the first one
// (FIFO), and a second signalFree wakes the second. Expected
// pendingRpcs.removeFirst semantic.
func TestSignalFree_WakesHeadWaiter(t *testing.T) {
	p := newTestPool(t, 1, 10)

	w1 := &waiter{ready: make(chan struct{})}
	w2 := &waiter{ready: make(chan struct{})}
	p.waitersMu.Lock()
	w1.elem = p.waiters.PushBack(w1)
	w2.elem = p.waiters.PushBack(w2)
	p.waitersMu.Unlock()

	p.signalFree()
	select {
	case <-w1.ready:
		// expected
	case <-time.After(100 * time.Millisecond):
		t.Fatal("head waiter not woken by first signalFree")
	}
	select {
	case <-w2.ready:
		t.Error("second waiter woken by first signalFree — FIFO broken")
	default:
	}

	p.signalFree()
	select {
	case <-w2.ready:
		// expected
	case <-time.After(100 * time.Millisecond):
		t.Fatal("second waiter not woken by second signalFree")
	}
}

// TestRemoveWaiter_IdempotentWithSignalFree verifies the concurrency
// contract: signalFree and removeWaiter never double-close w.ready.
// signalFree removes+closes; if the caller subsequently ctx-cancels,
// removeWaiter checks w.elem == nil and skips the close.
func TestRemoveWaiter_IdempotentWithSignalFree(t *testing.T) {
	p := newTestPool(t, 1, 10)

	w := &waiter{ready: make(chan struct{})}
	p.waitersMu.Lock()
	w.elem = p.waiters.PushBack(w)
	p.waitersMu.Unlock()

	// signalFree removes and closes.
	p.signalFree()
	select {
	case <-w.ready:
	case <-time.After(100 * time.Millisecond):
		t.Fatal("waiter not woken by signalFree")
	}

	// removeWaiter called AFTER signalFree must not panic (would
	// double-close if it re-issued close on an already-closed channel).
	p.removeWaiter(w)
	// Sanity: w.elem stays nil.
	p.waitersMu.Lock()
	elem := w.elem
	p.waitersMu.Unlock()
	if elem != nil {
		t.Errorf("w.elem = %p, want nil after signalFree", elem)
	}
}

func TestStats_CountsReadyInUsePending(t *testing.T) {
	p := newTestPool(t, 1, 10)
	// Two ready sessions; one has outstanding=1 (in-use), other is idle.
	sh1 := injectActiveSession(t, p, "s1", time.Now())
	sh2 := injectActiveSession(t, p, "s2", time.Now())
	sh1.IncOutstanding()
	_ = sh2 // idle

	// Fake three parked waiters via waitersCount (the real path is inside
	// CheckoutSession's select; we bracket it directly here).
	p.waitersCount.Add(3)

	st := p.Stats()
	if st.ReadyCount != 2 {
		t.Errorf("ReadyCount = %d, want 2", st.ReadyCount)
	}
	if st.InUseCount != 1 {
		t.Errorf("InUseCount = %d, want 1", st.InUseCount)
	}
	if st.PendingCount != 3 {
		t.Errorf("PendingCount = %d, want 3 (must be waitersCount, not sum of outstanding)", st.PendingCount)
	}
	if st.StartingCount != 0 {
		t.Errorf("StartingCount = %d, want 0", st.StartingCount)
	}
}

// TestStats_StartingCountIncludesPendingStarts guards the sizer
// double-count regression introduced by removing wg.Wait() in Tick
// (commit 203aa07ecf). Tick reserves pendingStarts BEFORE spawning
// fire-and-forget goroutines; createSession transfers each reservation
// into startingSessions once streamFactory succeeds. During the
// streamFactory window Stats().StartingCount MUST see the reservation
// so a burst of Ticks doesn't re-request the same delta.
func TestStats_StartingCountIncludesPendingStarts(t *testing.T) {
	p := newTestPool(t, 1, 10)

	// Simulate Tick's pre-spawn reservation for delta=3.
	p.mu.Lock()
	p.pendingStarts = 3
	p.mu.Unlock()

	if got := p.Stats().StartingCount; got != 3 {
		t.Errorf("StartingCount with pendingStarts=3, startingSessions=empty: got %d, want 3", got)
	}

	// Simulate one goroutine reaching the transfer point: reservation
	// consumed, session added to startingSessions. Sum must be unchanged.
	sh := newSessionHandle(nil, time.Now())
	p.mu.Lock()
	p.pendingStarts--
	p.startingSessions[sh] = struct{}{}
	p.mu.Unlock()

	if got := p.Stats().StartingCount; got != 3 {
		t.Errorf("StartingCount after transfer (pendingStarts=2, startingSessions=1): got %d, want 3", got)
	}
}

func TestUpdateConfig_SwapsPickerAndBounds(t *testing.T) {
	p := newTestPool(t, 1, 10)
	// Default picker is LeastInFlight.
	if got := p.picker.Name(); got != "least-inflight" {
		t.Errorf("default picker = %q, want least-inflight", got)
	}

	// Switch to Random.
	p.UpdateConfig(&spb.SessionClientConfiguration_SessionPoolConfiguration{
		MinSessionCount: 4,
		MaxSessionCount: 40,
		LoadBalancingOptions: &spb.LoadBalancingOptions{
			LoadBalancingStrategy: &spb.LoadBalancingOptions_Random_{
				Random: &spb.LoadBalancingOptions_Random{},
			},
		},
	})
	if got := p.picker.Name(); got != "simple" {
		t.Errorf("after Random swap, picker = %q, want simple", got)
	}
	if p.sizer.MinSessions() != 4 || p.sizer.MaxSessions() != 40 {
		t.Errorf("min/max = %d/%d, want 4/40", p.sizer.MinSessions(), p.sizer.MaxSessions())
	}

	// Switch to PeakEwma with an explicit subset size.
	p.UpdateConfig(&spb.SessionClientConfiguration_SessionPoolConfiguration{
		MinSessionCount: 1,
		MaxSessionCount: 10,
		LoadBalancingOptions: &spb.LoadBalancingOptions{
			LoadBalancingStrategy: &spb.LoadBalancingOptions_PeakEwma_{
				PeakEwma: &spb.LoadBalancingOptions_PeakEwma{RandomSubsetSize: 3},
			},
		},
	})
	if got := p.picker.Name(); got != "least-latency" {
		t.Errorf("after PeakEwma swap, picker = %q, want least-latency", got)
	}
	// listenerFires counter bumps once per pool.UpdateConfig call.
	// newTestPool now configures min/max via sizer.UpdateConfig directly
	// (to avoid the async spawnTickOnce that produced flakes in the
	// full-suite run), so only the two in-body UpdateConfig calls count.
	if got := p.m.listenerFires.Load(); got != 2 {
		t.Errorf("listenerFires = %d, want 2 (one per UpdateConfig)", got)
	}
}

// TestUpdateConfig_HonorsRandomSubsetSize is a regression guard against the
// bug where UpdateConfig's LeastInFlight branch ignored its own
// RandomSubsetSize (only PeakEwma read it). Server-driven K must reach the
// picker for both K-choice strategies.
func TestUpdateConfig_HonorsRandomSubsetSize(t *testing.T) {
	cases := []struct {
		name string
		lbo  *spb.LoadBalancingOptions
		want int
	}{
		{
			name: "LeastInFlight with K=5",
			lbo: &spb.LoadBalancingOptions{
				LoadBalancingStrategy: &spb.LoadBalancingOptions_LeastInFlight_{
					LeastInFlight: &spb.LoadBalancingOptions_LeastInFlight{RandomSubsetSize: 5},
				},
			},
			want: 5,
		},
		{
			name: "PeakEwma with K=7",
			lbo: &spb.LoadBalancingOptions{
				LoadBalancingStrategy: &spb.LoadBalancingOptions_PeakEwma_{
					PeakEwma: &spb.LoadBalancingOptions_PeakEwma{RandomSubsetSize: 7},
				},
			},
			want: 7,
		},
		{
			name: "LeastInFlight with omitted K falls back to default",
			lbo: &spb.LoadBalancingOptions{
				LoadBalancingStrategy: &spb.LoadBalancingOptions_LeastInFlight_{
					LeastInFlight: &spb.LoadBalancingOptions_LeastInFlight{}, // K=0 → fallback
				},
			},
			want: defaultAfeRandomSubsetSize,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := newTestPool(t, 1, 10)
			p.UpdateConfig(&spb.SessionClientConfiguration_SessionPoolConfiguration{
				MinSessionCount:      1,
				MaxSessionCount:      10,
				LoadBalancingOptions: tc.lbo,
			})
			var gotK int
			switch pk := p.picker.(type) {
			case *LeastInFlightAfePicker:
				gotK = pk.RandomSubsetSize
			case *LeastLatencyAfePicker:
				gotK = pk.RandomSubsetSize
			default:
				t.Fatalf("unexpected picker type %T", p.picker)
			}
			if gotK != tc.want {
				t.Errorf("picker RandomSubsetSize = %d, want %d", gotK, tc.want)
			}
		})
	}
}

// TestPickerFromLoadBalancing_NilFallback verifies the constructor's
// bootstrap path — a nil LoadBalancingOptions gives the default
// (LeastInFlight with K=defaultAfeRandomSubsetSize).
func TestPickerFromLoadBalancing_NilFallback(t *testing.T) {
	picker := pickerFromLoadBalancing(nil, true)
	li, ok := picker.(*LeastInFlightAfePicker)
	if !ok {
		t.Fatalf("nil LBO → %T, want *LeastInFlightAfePicker", picker)
	}
	if li.RandomSubsetSize != defaultAfeRandomSubsetSize {
		t.Errorf("K = %d, want %d", li.RandomSubsetSize, defaultAfeRandomSubsetSize)
	}
}

// TestTickOnce_RerunsWhenKickedDuringActiveTick verifies that a kick
// arriving while a Tick pass is already in flight (after Stats() was
// sampled) marks tickPending=2 and forces a trailing Tick pass instead
// of dropping the kick.
func TestTickOnce_RerunsWhenKickedDuringActiveTick(t *testing.T) {
	p := newTestPool(t, 2, 2)
	t.Cleanup(func() { _ = p.Close() })

	// Inject two ready sessions so an initial Tick would see ReadyCount=2
	// (Delta=0). Hold p.mu to pause a background tickOnce inside Tick's
	// entry lock while we simulate a concurrent kick + session death.
	sh1 := injectActiveSession(t, p, "s1", time.Now())
	sh2 := injectActiveSession(t, p, "s2", time.Now())

	// Simulate an active Tick runner holding tickPending=1 that already
	// sampled Stats() before s1/s2 closed: a concurrent tickOnce must
	// flip tickPending from 1 -> 2 rather than dropping the kick.
	p.tickPending.Store(1)
	p.tickOnce(p.poolCtx)
	if got := p.tickPending.Load(); got != 2 {
		t.Fatalf("tickPending after concurrent kick = %d, want 2 (rerun requested)", got)
	}

	// Reset to 0 and verify a real end-to-end tickOnce scales back up
	// when a kick arrives while Tick is blocked on p.mu.
	p.tickPending.Store(0)
	p.mu.Lock()
	tickDone := make(chan struct{})
	go func() {
		defer close(tickDone)
		p.tickOnce(p.poolCtx)
	}()

	// Wait until the goroutine has acquired tickPending=1.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && p.tickPending.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	// Fire a concurrent kick while Tick #1 is in flight, and drop both
	// sessions so the trailing Tick sees ReadyCount=0, Delta=2.
	p.tickOnce(p.poolCtx)
	p.sl.OnSessionClosing(sh1)
	p.sl.OnSessionClosed(sh1)
	p.sl.OnSessionClosing(sh2)
	p.sl.OnSessionClosed(sh2)
	p.mu.Unlock()

	select {
	case <-tickDone:
	case <-time.After(2 * time.Second):
		t.Fatal("tickOnce did not complete within 2s")
	}

	// Wait briefly for the spawned createSession goroutines to enter
	// startingSessions (or pendingStarts).
	deadline = time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if p.Stats().StartingCount >= 2 {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	if got := p.Stats().StartingCount; got < 2 {
		t.Errorf("StartingCount after trailing Tick = %d, want >= 2", got)
	}
}

// TestCheckoutSession_NoLostWakeupOnConcurrentSessionReady verifies that
// CheckoutSession never parks indefinitely when a session enters ReadyAfes
// concurrently with slow-path waiter registration.
func TestCheckoutSession_NoLostWakeupOnConcurrentSessionReady(t *testing.T) {
	p := newTestPool(t, 0, 1)
	t.Cleanup(func() { _ = p.Close() })

	for i := 0; i < 100; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		done := make(chan error, 1)
		go func() {
			sh, err := p.CheckoutSession(ctx)
			if err == nil && sh != nil {
				sh.DecOutstanding()
				p.sl.OnSessionClosing(sh)
				p.sl.OnSessionClosed(sh)
			}
			done <- err
		}()

		// Concurrently register an active session and fire signalFree,
		// racing CheckoutSession's ReadyAfes check and waiter PushBack.
		sh := injectActiveSession(t, p, "race-s", time.Now())
		_ = sh
		p.signalFree()

		select {
		case err := <-done:
			cancel()
			if err != nil {
				t.Fatalf("iter %d: CheckoutSession returned err=%v; want nil", i, err)
			}
		case <-time.After(time.Second):
			cancel()
			t.Fatalf("iter %d: CheckoutSession hung (lost wakeup)", i)
		}
	}
}

// TestCheckoutSession_ProactiveFastPathScaleUpBeforeIdleZero verifies that
// CheckoutSession kicks Tick proactively on the fast path as soon as idle
// sessions dip below the desired idle cushion — while plenty of idle sessions
// still remain (well before idle hits 0).
func TestCheckoutSession_ProactiveFastPathScaleUpBeforeIdleZero(t *testing.T) {
	p := newTestPool(t, 15, 400)
	p.sizer.UpdateConfig(&spb.SessionClientConfiguration_SessionPoolConfiguration{
		MinSessionCount: 15,
		MaxSessionCount: 400,
		Headroom:        0.50,
	})

	// Seed 15 idle sessions: at InUse=0, Idle=15 >= MinIdleSessions(15).
	for i := 0; i < 15; i++ {
		injectActiveSession(t, p, fmt.Sprintf("s%d", i), time.Now())
	}
	if got := p.sl.IdleCount(); got != 15 {
		t.Fatalf("initial IdleCount = %d, want 15", got)
	}

	// Check out a single session: 14 sessions remain idle, yet idle(14) < 15,
	// so the fast path must proactively trigger Tick to open 1 new session.
	sh, err := p.CheckoutSession(context.Background())
	if err != nil {
		t.Fatalf("CheckoutSession failed: %v", err)
	}
	defer func() {
		sh.DecOutstanding()
		p.releaseOrHandoff(sh)
	}()

	if got := p.sl.IdleCount(); got != 14 {
		t.Fatalf("IdleCount after 1 checkout = %d, want 14 (still plenty idle)", got)
	}

	// Wait for the proactively spawned Tick to reserve/start the new session.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if p.Stats().StartingCount >= 1 {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	if got := p.Stats().StartingCount; got < 1 {
		t.Fatalf("StartingCount after fast-path checkout with 14 idle = %d, want >= 1 (proactive scale-up did not fire)", got)
	}
}

// TestCheckoutSession_SlowPathDecouplesTickFromHasReady verifies that when a
// caller falls into the slow path, a session concurrently becoming idle does
// NOT suppress spawnTickOnce while ReadyCount < MaxSessions.
func TestCheckoutSession_SlowPathDecouplesTickFromHasReady(t *testing.T) {
	p := newTestPool(t, 5, 20)

	// Start with 0 ready sessions, park a caller, and concurrently release a
	// single ready session. Even if HasReady() turns true on the re-check,
	// Tick must still fire to grow toward MinSessions=5.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	done := make(chan *SessionHandle, 1)
	errCh := make(chan error, 1)
	go func() {
		sh, err := p.CheckoutSession(ctx)
		if err != nil {
			errCh <- err
			return
		}
		done <- sh
	}()

	waitUntilParked(t, p)
	sh := injectActiveSession(t, p, "seed", time.Now())
	p.signalFree()

	select {
	case got := <-done:
		if got != sh {
			t.Fatalf("CheckoutSession returned %p, want %p", got, sh)
		}
		got.DecOutstanding()
		p.releaseOrHandoff(got)
	case err := <-errCh:
		t.Fatalf("CheckoutSession failed: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("CheckoutSession did not complete")
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if p.Stats().StartingCount >= 1 {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("StartingCount = %d, want >= 1 (slow-path Tick was suppressed)", p.Stats().StartingCount)
}

// TestCheckoutSession_DirectHandoffPreventsBargeInStarvation verifies that
// releaseOrHandoff transfers a freed session directly to a parked FIFO waiter
// without exposing it in afe.sessions for fast-path callers to steal.
func TestCheckoutSession_DirectHandoffPreventsBargeInStarvation(t *testing.T) {
	p := newTestPool(t, 1, 1)
	sh := injectActiveSession(t, p, "only-session", time.Now())

	// Exhaust the sole session so subsequent callers must park.
	held, err := p.CheckoutSession(context.Background())
	if err != nil {
		t.Fatalf("initial CheckoutSession failed: %v", err)
	}
	if held != sh {
		t.Fatalf("got %p, want %p", held, sh)
	}

	// Park the target waiter at the head of the FIFO queue.
	waiterCtx, waiterCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer waiterCancel()
	waiterGot := make(chan *SessionHandle, 1)
	waiterErr := make(chan error, 1)
	go func() {
		got, err := p.CheckoutSession(waiterCtx)
		if err != nil {
			waiterErr <- err
			return
		}
		waiterGot <- got
	}()
	waitUntilParked(t, p)

	// Launch racing fast-path barge-in callers that continuously attempt
	// non-blocking / short-timeout checkouts while we release `held`.
	stopBargers := make(chan struct{})
	var bargerSteals atomic.Int32
	var bargerWG sync.WaitGroup
	for i := 0; i < 4; i++ {
		bargerWG.Add(1)
		go func() {
			defer bargerWG.Done()
			for {
				select {
				case <-stopBargers:
					return
				default:
				}
				// Attempt fast-path pick directly via CheckoutWithPicker, which
				// mirrors a fresh CheckoutSession entering the fast path before
				// parking. Because direct handoff never puts `held` into
				// afe.sessions while a waiter is parked, this must never steal it.
				if stolen, _ := p.sl.CheckoutWithPicker(p.picker); stolen != nil {
					bargerSteals.Add(1)
					p.releaseOrHandoff(stolen)
				}
			}
		}()
	}

	// Release the sole session via direct handoff.
	held.DecOutstanding()
	p.releaseOrHandoff(held)

	select {
	case got := <-waiterGot:
		if got != sh {
			t.Errorf("parked waiter got %p, want %p", got, sh)
		}
		if got.outstanding.Load() != 1 {
			t.Errorf("handed-off handle outstanding = %d, want 1", got.outstanding.Load())
		}
		close(stopBargers)
		bargerWG.Wait()
		got.DecOutstanding()
		p.releaseOrHandoff(got)
	case err := <-waiterErr:
		close(stopBargers)
		bargerWG.Wait()
		t.Fatalf("parked waiter failed: %v", err)
	case <-time.After(2 * time.Second):
		close(stopBargers)
		bargerWG.Wait()
		t.Fatal("parked waiter timed out — direct handoff did not deliver session")
	}

	if steals := bargerSteals.Load(); steals != 0 {
		t.Errorf("fast-path bargers stole session %d times; want 0 (direct handoff must bypass idle queue)", steals)
	}
	checkInvariants(t, p.sl)
}

// TestCheckoutSession_DirectHandoffRelaysOnConcurrentCancel verifies that when
// the head waiter's ctx cancels concurrently with releaseOrHandoff / signalFree
// popping it, neither the handed-off session nor the wake token is lost — the
// next live waiter in the queue receives the session immediately.
func TestCheckoutSession_DirectHandoffRelaysOnConcurrentCancel(t *testing.T) {
	p := newTestPool(t, 1, 1)
	sh := injectActiveSession(t, p, "relay-session", time.Now())

	// Repeat across many iterations to exercise both select outcomes and
	// concurrent removeWaiter vs handoffToWaiter interleavings.
	for iter := 0; iter < 100; iter++ {
		held, err := p.CheckoutSession(context.Background())
		if err != nil {
			t.Fatalf("iter %d: initial CheckoutSession: %v", iter, err)
		}

		// Park waiter 1 (which will cancel concurrently with release).
		ctx1, cancel1 := context.WithCancel(context.Background())
		done1 := make(chan *SessionHandle, 1)
		err1 := make(chan error, 1)
		go func() {
			got, err := p.CheckoutSession(ctx1)
			if err != nil {
				err1 <- err
				return
			}
			done1 <- got
		}()
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) && p.waitersCount.Load() < 1 {
			time.Sleep(time.Millisecond)
		}

		// Park waiter 2 (live) behind waiter 1.
		ctx2, cancel2 := context.WithTimeout(context.Background(), 2*time.Second)
		done2 := make(chan *SessionHandle, 1)
		err2 := make(chan error, 1)
		go func() {
			got, err := p.CheckoutSession(ctx2)
			if err != nil {
				err2 <- err
				return
			}
			done2 <- got
		}()
		deadline = time.Now().Add(time.Second)
		for time.Now().Before(deadline) && p.waitersCount.Load() < 2 {
			time.Sleep(time.Millisecond)
		}

		// Race cancel1 against releaseOrHandoff(held).
		held.DecOutstanding()
		go cancel1()
		p.releaseOrHandoff(held)

		// Either waiter 1 won right before cancel (in which case it releases
		// to waiter 2), or waiter 1 cancelled and relayed directly to waiter 2.
		// In BOTH cases waiter 2 must receive `sh` without timing out.
		select {
		case got1 := <-done1:
			got1.DecOutstanding()
			p.releaseOrHandoff(got1)
		case err := <-err1:
			if !errors.Is(err, context.Canceled) {
				cancel2()
				t.Fatalf("iter %d: waiter 1 err = %v, want context.Canceled", iter, err)
			}
		case <-time.After(2 * time.Second):
			cancel2()
			t.Fatalf("iter %d: waiter 1 hung", iter)
		}

		select {
		case got2 := <-done2:
			cancel2()
			if got2 != sh {
				t.Fatalf("iter %d: waiter 2 got %p, want %p", iter, got2, sh)
			}
			got2.DecOutstanding()
			p.releaseOrHandoff(got2)
		case err := <-err2:
			cancel2()
			t.Fatalf("iter %d: waiter 2 failed (lost handoff/wake): %v", iter, err)
		case <-time.After(2 * time.Second):
			cancel2()
			t.Fatalf("iter %d: waiter 2 hung (lost handoff/wake)", iter)
		}
	}

	if got := p.sl.IdleCount(); got != 1 {
		t.Errorf("IdleCount after relay stress = %d, want 1 (session leaked?)", got)
	}
	if got := p.waitersCount.Load(); got != 0 {
		t.Errorf("waitersCount after relay stress = %d, want 0", got)
	}
	checkInvariants(t, p.sl)
}

// TestCheckoutSession_ReleaseOrHandoffSkipsExpiredWaiters verifies that
// releaseOrHandoff drains already-expired waiters from the front of the queue
// and delivers the session directly to the first live waiter on a single call.
func TestCheckoutSession_ReleaseOrHandoffSkipsExpiredWaiters(t *testing.T) {
	p := newTestPool(t, 1, 1)
	sh := injectActiveSession(t, p, "s1", time.Now())

	// Take the session out of the idle queue so it is InFlight.
	held, err := p.CheckoutSession(context.Background())
	if err != nil {
		t.Fatalf("CheckoutSession: %v", err)
	}

	// Manually enqueue two already-expired waiters ahead of a live waiter so
	// they are guaranteed to sit at the front when releaseOrHandoff runs.
	expiredCtx1, cancel1 := context.WithCancel(context.Background())
	cancel1()
	expiredCtx2, cancel2 := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel2()

	wExp1 := &waiter{ctx: expiredCtx1, ready: make(chan struct{})}
	wExp2 := &waiter{ctx: expiredCtx2, ready: make(chan struct{})}
	wLive := &waiter{ctx: context.Background(), ready: make(chan struct{})}

	p.waitersMu.Lock()
	wExp1.elem = p.waiters.PushBack(wExp1)
	wExp2.elem = p.waiters.PushBack(wExp2)
	wLive.elem = p.waiters.PushBack(wLive)
	p.waitersCount.Add(3)
	p.waitersMu.Unlock()

	held.DecOutstanding()
	p.releaseOrHandoff(held)

	// Expired waiters must have been failed with ErrNoSessionsAvailable wrapping
	// their ctx error, with sh == nil.
	for i, tc := range []struct {
		w       *waiter
		wantErr error
	}{
		{wExp1, context.Canceled},
		{wExp2, context.DeadlineExceeded},
	} {
		select {
		case <-tc.w.ready:
		case <-time.After(time.Second):
			t.Fatalf("expired waiter %d not woken", i)
		}
		if tc.w.sh != nil {
			t.Errorf("expired waiter %d got sh=%p, want nil", i, tc.w.sh)
		}
		if !errors.Is(tc.w.err, ErrNoSessionsAvailable) || !errors.Is(tc.w.err, tc.wantErr) {
			t.Errorf("expired waiter %d err = %v, want ErrNoSessionsAvailable wrapping %v", i, tc.w.err, tc.wantErr)
		}
	}

	// The live waiter behind them must have received the direct handoff.
	select {
	case <-wLive.ready:
	case <-time.After(time.Second):
		t.Fatal("live waiter not woken")
	}
	if wLive.err != nil {
		t.Fatalf("live waiter err = %v, want nil", wLive.err)
	}
	if wLive.sh != sh {
		t.Fatalf("live waiter sh = %p, want %p", wLive.sh, sh)
	}

	p.waitersCount.Add(-3)
	p.releaseOrHandoff(wLive.sh)
	if got := p.sl.IdleCount(); got != 1 {
		t.Errorf("IdleCount after returning handed-off handle = %d, want 1", got)
	}
	checkInvariants(t, p.sl)
}

// TestCheckoutSession_OnActiveDirectHandoff verifies that onActive registers a
// newly active session directly in InFlight and hands it straight to a parked
// waiter without exposing it in afe.sessions, and falls back to ReleaseToPool
// when no waiter is parked.
func TestCheckoutSession_OnActiveDirectHandoff(t *testing.T) {
	p := newTestPool(t, 1, 2)
	// Prevent Tick from racing our manual onActive injection.
	p.mu.Lock()
	p.scalingInProgress = true
	p.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	gotCh := make(chan *SessionHandle, 1)
	errCh := make(chan error, 1)
	go func() {
		got, err := p.CheckoutSession(ctx)
		if err != nil {
			errCh <- err
			return
		}
		gotCh <- got
	}()
	waitUntilParked(t, p)

	makeFresh := func(name string) *SessionHandle {
		stream := newFakeStream()
		sh := newSessionHandle(nil, time.Now())
		s := NewSession(name, stream, SessionHooks{
			OnStart:       p.onStart,
			OnActive:      func(_ *Session) { p.onActive(sh) },
			OnSlotDrained: func() { p.releaseOrHandoff(sh) },
			OnClosing:     func(_ *Session) { p.onClosing(sh) },
			OnClose:       func(_ *Session, err error) { p.onClose(sh, err) },
		}, SessionTypeTable)
		s.state.Store(int32(StateReady))
		sh.session = s
		return sh
	}

	// First session becomes active while a waiter is parked -> direct handoff.
	sh1 := makeFresh("s1")
	p.onActive(sh1)

	select {
	case got := <-gotCh:
		if got != sh1 {
			t.Fatalf("parked waiter received %p, want %p", got, sh1)
		}
		if p.sl.IdleCount() != 0 {
			t.Errorf("IdleCount while sh1 in flight = %d, want 0", p.sl.IdleCount())
		}
		got.DecOutstanding()
		p.releaseOrHandoff(got)
	case err := <-errCh:
		t.Fatalf("parked waiter failed: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("parked waiter did not receive onActive session")
	}

	// Second session becomes active with no waiters -> lands in idle queue.
	sh2 := makeFresh("s2")
	p.onActive(sh2)
	if got := p.sl.ReadyCount(); got != 2 {
		t.Errorf("ReadyCount = %d, want 2", got)
	}
	if got := p.sl.IdleCount(); got != 2 {
		t.Errorf("IdleCount = %d, want 2", got)
	}
	checkInvariants(t, p.sl)
}

// TestCheckoutSession_HighConcurrencyStress stresses CheckoutSession,
// releaseOrHandoff, ctx cancellation, onActive, onClosing, onClose, and Close
// concurrently under -race to catch deadlocks, data races, lost wakes, or
// sessionList invariant drift.
func TestCheckoutSession_HighConcurrencyStress(t *testing.T) {
	p := newTestPool(t, 4, 16)
	// Disable background Tick dials so the test drives lifecycle directly.
	p.mu.Lock()
	p.scalingInProgress = true
	p.mu.Unlock()

	makeFresh := func(name string, afe AfeID) *SessionHandle {
		stream := newFakeStream()
		sh := newSessionHandle(nil, time.Now())
		s := NewSession(name, stream, SessionHooks{
			OnStart:       p.onStart,
			OnActive:      func(_ *Session) { p.onActive(sh) },
			OnSlotDrained: func() { p.releaseOrHandoff(sh) },
			OnClosing:     func(_ *Session) { p.onClosing(sh) },
			OnClose:       func(_ *Session, err error) { p.onClose(sh, err) },
		}, SessionTypeTable)
		s.peerInfo.Store(&spb.PeerInfo{ApplicationFrontendId: int64(afe)})
		s.state.Store(int32(StateReady))
		sh.session = s
		return sh
	}

	// Seed 4 sessions across 2 AFEs.
	for i := 0; i < 4; i++ {
		p.onActive(makeFresh(fmt.Sprintf("init-%d", i), AfeID(1+i%2)))
	}

	const (
		numWorkers    = 16
		opsPerWorker  = 150
		numChurnPairs = 12
	)

	var (
		wg        sync.WaitGroup
		succeeded atomic.Int64
	)

	// Checkout/release workers with a mix of generous and tight deadlines.
	wg.Add(numWorkers)
	for w := 0; w < numWorkers; w++ {
		go func(id int) {
			defer wg.Done()
			for i := 0; i < opsPerWorker; i++ {
				timeout := 200 * time.Millisecond
				if (id+i)%5 == 0 {
					timeout = 200 * time.Microsecond // trigger frequent ctx cancellations
				}
				ctx, cancel := context.WithTimeout(context.Background(), timeout)
				sh, err := p.CheckoutSession(ctx)
				cancel()
				if err != nil {
					if !errors.Is(err, ErrNoSessionsAvailable) && !errors.Is(err, ErrPoolClosed) {
						t.Errorf("worker %d op %d: unexpected err = %v", id, i, err)
					}
					continue
				}
				succeeded.Add(1)
				if i%7 == 0 {
					time.Sleep(50 * time.Microsecond)
				}
				sh.DecOutstanding()
				p.releaseOrHandoff(sh)
			}
		}(w)
	}

	// Lifecycle churn goroutine: opens fresh sessions via onActive and retires
	// them via onClosing -> onClose while workers hammer CheckoutSession.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < numChurnPairs; i++ {
			sh := makeFresh(fmt.Sprintf("churn-%d", i), AfeID(1+i%3))
			p.onActive(sh)
			time.Sleep(time.Millisecond)
			sh.session.state.Store(int32(StateClosing))
			p.onClosing(sh)
			sh.session.prevStateAtClose.Store(int32(StateWaitServerClose))
			sh.session.state.Store(int32(StateClosed))
			p.onClose(sh, nil)
		}
	}()

	wg.Wait()

	if succeeded.Load() == 0 {
		t.Fatal("zero checkouts succeeded during stress test")
	}
	if got := p.waitersCount.Load(); got != 0 {
		t.Errorf("waitersCount after stress quiesce = %d, want 0", got)
	}
	if got := p.sl.ReadyCount(); got != 4 {
		t.Errorf("ReadyCount after stress quiesce = %d, want 4", got)
	}
	if got := p.sl.IdleCount(); got != 4 {
		t.Errorf("IdleCount after stress quiesce = %d, want 4 (session leaked?)", got)
	}
	checkInvariants(t, p.sl)

	// Verify Close() drains cleanly even after heavy churn.
	if err := p.Close(); err != nil {
		t.Fatalf("Close after stress: %v", err)
	}
	checkInvariants(t, p.sl)
}
