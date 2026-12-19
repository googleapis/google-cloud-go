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
	"strings"
	"sync"
	"testing"
	"time"

	spb "cloud.google.com/go/bigtable/apiv2/bigtablepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
)

// stampCloseReason sets a Session's close reason directly. Bypasses
// handleClose so tests can drive the reason-recorded path without
// wiring a fake stream teardown. (No longer required by the trip
// gate — kept for close-reason-histogram tests.)
func stampCloseReason(s *Session, reason string) {
	s.setCloseReason(reason)
}

// abnormalOnCloseFor drives one iteration of the abnormal-close counter
// path. The trip gate is now state-based: sh.activated == false is the
// exact "session never reached StateReady" signal. `abnormal=true`
// injects a starting-set handle (never activated, mirrors a
// createSession that died before onActive fires); `abnormal=false`
// injects an activated handle, which the state-based gate correctly
// treats as a healthy open regardless of the close reason.
func abnormalOnCloseFor(t testing.TB, p *SessionPoolImpl, abnormal bool) {
	t.Helper()
	if abnormal {
		sh := injectStartingSession(t, p, "starting")
		p.onClose(sh, nil)
		return
	}
	sh := injectActiveSession(t, p, "active", time.Now())
	// Simulate the state history that real session.Close() → handleClose
	// produces: Ready → Closing → WSC → Closed, so prevStateAtClose = WSC.
	// The fixture bypasses that path (calls onClose directly), so stamp
	// prevStateAtClose here to match what noteAbnormalCloseIfAny expects
	// on a client-initiated clean close.
	sh.session.prevStateAtClose.Store(int32(StateWaitServerClose))
	p.onClose(sh, nil)
}

func TestConsecutiveFailures_AbnormalOnCloseIncrements(t *testing.T) {
	p := newTestPool(t, 1, 10)

	if got := p.consecutiveFailures.Load(); got != 0 {
		t.Fatalf("initial consecutiveFailures = %d, want 0", got)
	}

	// Two abnormal closes below the default threshold of 10.
	abnormalOnCloseFor(t, p, true)
	abnormalOnCloseFor(t, p, true)

	if got := p.consecutiveFailures.Load(); got != 2 {
		t.Fatalf("after 2 abnormal closes = %d, want 2", got)
	}
}

func TestConsecutiveFailures_CleanCloseDoesNotIncrement(t *testing.T) {
	p := newTestPool(t, 1, 10)
	abnormalOnCloseFor(t, p, false)
	if got := p.consecutiveFailures.Load(); got != 0 {
		t.Fatalf("clean close bumped counter to %d, want 0", got)
	}
}

// TestConsecutiveFailures_UserReasonNotAbnormal pins the fix that keeps
// pool-driven teardown from tripping the consecutive-failure circuit
// breaker. Pool.Close's Phase-2 fires s.Close on already-activated
// sessions; state-based classification treats sh.activated=true as a
// healthy open regardless of close reason, so a 100-session Pool.Close
// cannot trip the breaker. Without the state-based gate a leaked
// reason-string classification would fire on every teardown and drain
// any late-arriving waiters with ErrConsecutiveFailures instead of
// ErrPoolClosed.
func TestConsecutiveFailures_UserReasonNotAbnormal(t *testing.T) {
	p := newTestPool(t, 1, 10)

	// Drop threshold to 2 so a leaked-classification bug would trip on
	// the second close instead of needing 10.
	p.consecutiveFailureThreshold.Store(2)

	// Fire "User" close-reason twice on ACTIVATED sessions that also
	// went through WSC — the closest fixture to Pool.Close's Phase-2
	// (session.Close() transitions through WSC, then onClose fires).
	// State-history gate must NOT count them.
	for i := 0; i < 2; i++ {
		sh := injectActiveSession(t, p, "user-close", time.Now())
		// Matches the state history real session.Close() → handleClose
		// produces: prevStateAtClose = WSC when the WSC → Closed step ran.
		sh.session.prevStateAtClose.Store(int32(StateWaitServerClose))
		stampCloseReason(sh.session, "User")
		p.onClose(sh, nil)
	}

	if got := p.consecutiveFailures.Load(); got != 0 {
		t.Fatalf("consecutiveFailures after 2 User closes = %d, want 0 (state-based gate must skip activated sessions; Pool.Close would otherwise trip the breaker on every teardown)", got)
	}
}

// TestConsecutiveFailures_ResetOnSessionOpen pins Java-parity reset
// semantics: a successful session-open (onActive) clears the
// consecutive-failure counter — NOT a successful vRPC. Under sustained
// failures no session reaches Ready, so the counter grows toward the
// trip threshold; a fresh session opening is the only "sustained
// transport health" signal that clears it.
func TestConsecutiveFailures_ResetOnSessionOpen(t *testing.T) {
	p := newTestPool(t, 1, 10)
	abnormalOnCloseFor(t, p, true)
	abnormalOnCloseFor(t, p, true)
	if got := p.consecutiveFailures.Load(); got != 2 {
		t.Fatalf("precondition: counter = %d, want 2", got)
	}

	// Fire onActive on a fresh handle — mirrors production's
	// createSession → hooks.onActive → p.onActive(sh) chain.
	sh := newSessionHandle(nil, time.Now())
	stream := newFakeStream()
	s := NewSession("healthy", stream, SessionHooks{
		OnStart:  p.onStart,
		OnActive: func(_ *Session) { p.onActive(sh) },
		OnClose:  func(_ *Session, err error) { p.onClose(sh, err) },
	}, SessionTypeTable)
	s.state.Store(int32(StateReady))
	sh.session = s
	p.onActive(sh)

	if got := p.consecutiveFailures.Load(); got != 0 {
		t.Fatalf("after successful session-open = %d, want 0", got)
	}
}

// TestConsecutiveFailures_VRpcOutcomeDoesNotReset pins the flip side
// of ResetOnSessionOpen: neither an OK nor a failed vRPC affects the
// counter. Only session-open events (onActive) reset it.
func TestConsecutiveFailures_VRpcOutcomeDoesNotReset(t *testing.T) {
	p := newTestPool(t, 1, 10)
	abnormalOnCloseFor(t, p, true)
	abnormalOnCloseFor(t, p, true)
	if got := p.consecutiveFailures.Load(); got != 2 {
		t.Fatalf("precondition: counter = %d, want 2", got)
	}

	sh := injectActiveSession(t, p, "healthy", time.Now())
	// OK vRPC — must NOT clear the counter.
	p.noteVRpcOutcome(sh, time.Millisecond, time.Millisecond, true)
	if got := p.consecutiveFailures.Load(); got != 2 {
		t.Errorf("counter after OK vRPC = %d, want 2 (only onActive resets)", got)
	}
	// Failed vRPC — also must NOT touch the counter (increment happens
	// via onClose's noteAbnormalCloseIfAny, not via vRPC outcome).
	p.noteVRpcOutcome(sh, time.Millisecond, time.Millisecond, false)
	if got := p.consecutiveFailures.Load(); got != 2 {
		t.Errorf("counter after failed vRPC = %d, want 2 (vRPC outcome must not touch the counter)", got)
	}
}

func TestConsecutiveFailures_UpdateConfigHonoredByTrip(t *testing.T) {
	p := newTestPool(t, 1, 10)

	// Drop the threshold to 3 via UpdateConfig — same code path
	// ClientConfigurationManager would take.
	p.UpdateConfig(&spb.SessionClientConfiguration_SessionPoolConfiguration{
		MinSessionCount:                    1,
		MaxSessionCount:                    10,
		ConsecutiveSessionFailureThreshold: 3,
		NewSessionCreationBudget:           50,
		NewSessionCreationPenalty:          durationpb.New(60 * time.Second),
	})
	if got := p.consecutiveFailureThreshold.Load(); got != 3 {
		t.Fatalf("threshold after UpdateConfig = %d, want 3", got)
	}

	// Two abnormal closes stay under the trip.
	abnormalOnCloseFor(t, p, true)
	abnormalOnCloseFor(t, p, true)
	if got := p.consecutiveFailures.Load(); got != 2 {
		t.Fatalf("pre-trip counter = %d, want 2", got)
	}

	// Third abnormal close crosses the threshold and resets.
	abnormalOnCloseFor(t, p, true)
	if got := p.consecutiveFailures.Load(); got != 0 {
		t.Fatalf("post-trip counter = %d, want 0 (reset by trip)", got)
	}
}

func TestConsecutiveFailures_TripWakesParkedWaitersWithSentinel(t *testing.T) {
	p := newTestPool(t, 1, 10)

	// Drop threshold to 2 for a snappy test. Any live handles the pool
	// might have from setup are irrelevant to the waiter path: we park
	// callers directly on the waiter queue via drainWaitersWithErr's
	// wake channel semantics, which is what the trip actually calls.
	p.consecutiveFailureThreshold.Store(2)

	// Two goroutines block in the waiter queue. Rather than call
	// CheckoutSession (which would race with any auto-scaling scheduled
	// off the pool ctx), enqueue directly — the test exercises the
	// wake/err contract, and CheckoutSession is separately covered.
	const nWaiters = 3
	results := make(chan error, nWaiters)
	var wg sync.WaitGroup
	waiters := make([]*waiter, 0, nWaiters)
	for i := 0; i < nWaiters; i++ {
		w := &waiter{ready: make(chan struct{})}
		p.waitersMu.Lock()
		w.elem = p.waiters.PushBack(w)
		p.waitersMu.Unlock()
		p.waitersCount.Add(1)
		waiters = append(waiters, w)

		wg.Add(1)
		go func(w *waiter) {
			defer wg.Done()
			<-w.ready
			p.waitersCount.Add(-1)
			results <- w.err
		}(w)
	}

	// Trip the threshold.
	abnormalOnCloseFor(t, p, true)
	abnormalOnCloseFor(t, p, true)

	// All waiters must wake with ErrConsecutiveFailures within a
	// generous but bounded window (no polling — direct chan wait
	// backed by drainWaitersWithErr closing every ready chan).
	waitCh := make(chan struct{})
	go func() { wg.Wait(); close(waitCh) }()
	select {
	case <-waitCh:
	case <-time.After(2 * time.Second):
		t.Fatal("waiters not woken after trip")
	}

	close(results)
	got := 0
	for err := range results {
		if !errors.Is(err, ErrConsecutiveFailures) {
			t.Fatalf("waiter err = %v, want ErrConsecutiveFailures", err)
		}
		got++
	}
	if got != nWaiters {
		t.Fatalf("woke %d waiters, want %d", got, nWaiters)
	}

	// Counter must have been reset by the trip.
	if got := p.consecutiveFailures.Load(); got != 0 {
		t.Fatalf("counter after trip = %d, want 0", got)
	}

	// After the trip, drainWaitersWithErr has emptied the queue.
	p.waitersMu.Lock()
	remaining := p.waiters.Len()
	p.waitersMu.Unlock()
	if remaining != 0 {
		t.Fatalf("waiter queue after trip has %d entries, want 0", remaining)
	}
	_ = waiters // silence unused when the test is trimmed
}

// TestConsecutiveFailures_TripCarriesLastCauseAndGRPCStatus pins the
// error propagation contract added alongside the abnormal-close
// counter: when the breaker trips, waiters wake with an error that
// (a) satisfies errors.Is(err, ErrConsecutiveFailures) — retry paths
// still work; (b) unwraps to the last session's raw Recv error — the
// operator sees WHY the trip happened; (c) inherits the underlying
// gRPC status code via GRPCStatus so status.Code(err) returns the
// server's rejection code (e.g. FailedPrecondition) instead of Unknown.
// Without this, a still-being-created MV manifests as
// "session pool tripped consecutive-failure threshold" with code
// Unknown — masking the actionable server signal.
func TestConsecutiveFailures_TripCarriesLastCauseAndGRPCStatus(t *testing.T) {
	p := newTestPool(t, 1, 10)
	p.consecutiveFailureThreshold.Store(2)

	// The last abnormal close will carry a synthetic FailedPrecondition
	// mirroring the shape the server emits when MV backfill is running.
	const wantMsg = "materialized view is still being created"
	serverErr := status.Error(codes.FailedPrecondition, wantMsg)

	// One waiter is enough to observe the drain-time wrap.
	w := &waiter{ready: make(chan struct{})}
	p.waitersMu.Lock()
	w.elem = p.waiters.PushBack(w)
	p.waitersMu.Unlock()
	p.waitersCount.Add(1)

	done := make(chan error, 1)
	go func() {
		<-w.ready
		p.waitersCount.Add(-1)
		done <- w.err
	}()

	// First bump: benign cause, doesn't trip. Starting-set handle
	// (never activated) so the state-based gate counts it as abnormal.
	sh1 := injectStartingSession(t, p, "s1")
	sh1.session.setCloseErr(errors.New("transient"))
	p.onClose(sh1, nil)

	// Second bump: the cause we want propagated to the waiter.
	sh2 := injectStartingSession(t, p, "s2")
	sh2.session.setCloseErr(serverErr)
	p.onClose(sh2, nil)

	var got error
	select {
	case got = <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("waiter not woken after trip")
	}

	if !errors.Is(got, ErrConsecutiveFailures) {
		t.Fatalf("errors.Is(err, ErrConsecutiveFailures) = false; err = %v", got)
	}
	if code := status.Code(got); code != codes.FailedPrecondition {
		t.Fatalf("status.Code(err) = %v, want FailedPrecondition; err = %v", code, got)
	}
	if !strings.Contains(got.Error(), wantMsg) {
		t.Fatalf("err text %q missing underlying cause %q", got.Error(), wantMsg)
	}
}

func TestConsecutiveFailures_CheckoutSessionReturnsSentinelOnTrip(t *testing.T) {
	p := newTestPool(t, 1, 10)
	p.consecutiveFailureThreshold.Store(1)

	// No idle sessions, no scaling wired to make one — CheckoutSession
	// will park immediately. Give it a long-ish ctx so the ctx path
	// doesn't win the race with the trip.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	got := make(chan error, 1)
	go func() {
		_, err := p.CheckoutSession(ctx)
		got <- err
	}()

	// Wait until the caller is parked, then trip.
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if p.waitersCount.Load() > 0 {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	if p.waitersCount.Load() == 0 {
		t.Fatal("CheckoutSession did not park within 500ms")
	}

	abnormalOnCloseFor(t, p, true)

	select {
	case err := <-got:
		if !errors.Is(err, ErrConsecutiveFailures) {
			t.Fatalf("CheckoutSession err = %v, want ErrConsecutiveFailures", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("CheckoutSession did not return after trip")
	}
}

func TestConsecutiveFailures_EstablishedReadyEOF_DoesNotIncrement(t *testing.T) {
	p := newTestPool(t, 1, 10)
	p.consecutiveFailureThreshold.Store(1)

	stream := newFakeStream()
	sh := newSessionHandle(nil, time.Now())
	s := NewSession("ready-eof", stream, SessionHooks{
		OnStart:   p.onStart,
		OnActive:  func(_ *Session) { p.onActive(sh) },
		OnClosing: func(_ *Session) { p.onClosing(sh) },
		OnClose:   func(_ *Session, err error) { p.onClose(sh, err) },
	}, SessionTypeTable)
	sh.session = s

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := s.Start(ctx, &spb.OpenSessionRequest{}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	stream.recv <- recvOp{resp: &spb.SessionResponse{
		Payload: &spb.SessionResponse_OpenSession{OpenSession: &spb.OpenSessionResponse{}},
	}}
	waitFor(t, time.Second, func() bool { return s.State() == StateReady && sh.activated.Load() }, "StateReady")

	// Park a waiter AFTER onActive (which calls signalFree) so any wake
	// below could only come from a false breaker trip.
	w := &waiter{ready: make(chan struct{})}
	p.waitersMu.Lock()
	w.elem = p.waiters.PushBack(w)
	p.waitersMu.Unlock()
	p.waitersCount.Add(1)
	defer func() {
		p.drainWaitersWithErr(ErrPoolClosed)
		<-w.ready
		p.waitersCount.Add(-1)
	}()

	// Freeze scaling so onClosing's replace-on-death kick doesn't spawn
	// unrelated sessions during the assertion.
	p.mu.Lock()
	p.scalingInProgress = true
	p.mu.Unlock()

	// Drop the established stream directly with EOF (e.g. AFE restart).
	stream.Close()
	s.WaitGoroutines()

	if got := State(s.prevStateAtClose.Load()); got != StateReady {
		t.Fatalf("prevStateAtClose = %v, want %v", got, StateReady)
	}
	if got := p.consecutiveFailures.Load(); got != 0 {
		t.Fatalf("consecutiveFailures = %d, want 0 (established Ready EOF must not increment breaker)", got)
	}
	select {
	case <-w.ready:
		t.Fatal("parked waiter was woken by established Ready EOF drop")
	default:
	}
}

func TestConsecutiveFailures_GoAwayClosingEOFBeforeWSC_DoesNotIncrement(t *testing.T) {
	p := newTestPool(t, 1, 10)
	p.consecutiveFailureThreshold.Store(1)

	stream := newFakeStream()
	sh := newSessionHandle(nil, time.Now())
	s := NewSession("goaway-closing-eof", stream, SessionHooks{
		OnStart:   p.onStart,
		OnActive:  func(_ *Session) { p.onActive(sh) },
		OnClosing: func(_ *Session) { p.onClosing(sh) },
		OnClose:   func(_ *Session, err error) { p.onClose(sh, err) },
	}, SessionTypeTable)
	sh.session = s

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := s.Start(ctx, &spb.OpenSessionRequest{}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	stream.recv <- recvOp{resp: &spb.SessionResponse{
		Payload: &spb.SessionResponse_OpenSession{OpenSession: &spb.OpenSessionResponse{}},
	}}
	waitFor(t, time.Second, func() bool { return s.State() == StateReady && sh.activated.Load() }, "StateReady")

	// Park a waiter AFTER onActive (which calls signalFree) so any wake
	// below could only come from a false breaker trip.
	w := &waiter{ready: make(chan struct{})}
	p.waitersMu.Lock()
	w.elem = p.waiters.PushBack(w)
	p.waitersMu.Unlock()
	p.waitersCount.Add(1)
	defer func() {
		p.drainWaitersWithErr(ErrPoolClosed)
		<-w.ready
		p.waitersCount.Add(-1)
	}()

	p.mu.Lock()
	p.scalingInProgress = true
	p.mu.Unlock()

	// Hold an active vRPC slot so handleGoAway's async s.Close() parks on
	// s.quiescent in StateClosing and cannot advance to StateWaitServerClose
	// before the server EOF lands.
	rpc := &vrpcImpl{id: 1, method: "ReadRow", resultChan: make(chan vrpcResult, 1)}
	if !s.claimSlot(rpc) {
		t.Fatal("claimSlot failed on Ready session")
	}

	stream.recv <- recvOp{resp: &spb.SessionResponse{
		Payload: &spb.SessionResponse_GoAway{GoAway: &spb.GoAwayResponse{Reason: "drain"}},
	}}
	waitFor(t, time.Second, func() bool { return s.State() == StateClosing }, "StateClosing")

	// Server drops the stream with EOF while session is still in StateClosing.
	stream.Close()
	s.WaitGoroutines()

	if got := State(s.prevStateAtClose.Load()); got != StateClosing {
		t.Fatalf("prevStateAtClose = %v, want %v", got, StateClosing)
	}
	if got := p.consecutiveFailures.Load(); got != 0 {
		t.Fatalf("consecutiveFailures = %d, want 0 (GOAWAY Closing EOF before WaitServerClose must not increment breaker)", got)
	}
	select {
	case <-w.ready:
		t.Fatal("parked waiter was woken by GOAWAY Closing EOF drop")
	default:
	}
}

func TestConsecutiveFailures_StartingFailures_IncrementAndTripBreaker(t *testing.T) {
	p := newTestPool(t, 1, 10)
	p.consecutiveFailureThreshold.Store(2)

	// Freeze scaling so onClose's replace-on-death re-drive doesn't spawn
	// background sessions while we drive two explicit Starting failures.
	p.mu.Lock()
	p.scalingInProgress = true
	p.mu.Unlock()

	w := &waiter{ready: make(chan struct{})}
	p.waitersMu.Lock()
	w.elem = p.waiters.PushBack(w)
	p.waitersMu.Unlock()
	p.waitersCount.Add(1)

	done := make(chan error, 1)
	go func() {
		<-w.ready
		p.waitersCount.Add(-1)
		done <- w.err
	}()

	failStarting := func(name string, recvErr error) *Session {
		if err := p.budget.Acquire(context.Background()); err != nil {
			t.Fatalf("budget.Acquire(%s): %v", name, err)
		}
		stream := newFakeStream()
		sh := newSessionHandle(nil, time.Now())
		s := NewSession(name, stream, SessionHooks{
			OnStart:   p.onStart,
			OnActive:  func(_ *Session) { p.onActive(sh) },
			OnClosing: func(_ *Session) { p.onClosing(sh) },
			OnClose:   func(_ *Session, err error) { p.onClose(sh, err) },
		}, SessionTypeTable)
		sh.session = s
		p.mu.Lock()
		p.startingSessions[sh] = struct{}{}
		p.mu.Unlock()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if err := s.Start(ctx, &spb.OpenSessionRequest{}); err != nil {
			t.Fatalf("Start(%s): %v", name, err)
		}
		stream.recv <- recvOp{err: recvErr}
		s.WaitGoroutines()
		return s
	}

	s1 := failStarting("start-fail-1", status.Error(codes.Unavailable, "open failed 1"))
	if got := State(s1.prevStateAtClose.Load()); got != StateStarting {
		t.Fatalf("s1 prevStateAtClose = %v, want %v", got, StateStarting)
	}
	if got := p.consecutiveFailures.Load(); got != 1 {
		t.Fatalf("consecutiveFailures after 1 Starting failure = %d, want 1", got)
	}
	select {
	case err := <-done:
		t.Fatalf("waiter woken early on 1st failure: %v", err)
	default:
	}

	s2 := failStarting("start-fail-2", status.Error(codes.FailedPrecondition, "open failed 2"))
	if got := State(s2.prevStateAtClose.Load()); got != StateStarting {
		t.Fatalf("s2 prevStateAtClose = %v, want %v", got, StateStarting)
	}

	select {
	case err := <-done:
		if !errors.Is(err, ErrConsecutiveFailures) {
			t.Fatalf("waiter err = %v, want ErrConsecutiveFailures", err)
		}
		if code := status.Code(err); code != codes.FailedPrecondition {
			t.Fatalf("status.Code(err) = %v, want FailedPrecondition", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waiter not woken after 2nd Starting failure tripped breaker")
	}

	if got := p.consecutiveFailures.Load(); got != 0 {
		t.Fatalf("consecutiveFailures after trip = %d, want 0 (reset on trip)", got)
	}
}
