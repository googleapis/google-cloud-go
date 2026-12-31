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

package spanner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/spanner/internal"
	. "cloud.google.com/go/spanner/internal/testutil"
	"cloud.google.com/go/spanner/internal/transport"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"google.golang.org/api/option"
	gtransport "google.golang.org/api/transport/grpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/alts"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

const (
	getSessionMethod  = "/google.spanner.v1.Spanner/GetSession"
	recoveryTestDB    = "projects/p/instances/i/databases/d"
	recoveryTestSess  = recoveryTestDB + "/sessions/s1"
	recoveryProbeIntv = 5 * time.Millisecond
)

// stubPool is an in-process ConnPool that counts calls and captures GetSession probe metadata.
type stubPool struct {
	closeCountingPool
	conn  *grpc.ClientConn
	calls atomic.Int32

	mu       sync.Mutex
	probeMDs []metadata.MD
	onInvoke func(context.Context, string) error
}

func newStubPool() *stubPool               { return &stubPool{conn: new(grpc.ClientConn)} }
func (p *stubPool) Conn() *grpc.ClientConn { return p.conn }
func (p *stubPool) setInvoke(fn func(context.Context, string) error) {
	p.mu.Lock()
	p.onInvoke = fn
	p.mu.Unlock()
}
func (p *stubPool) setErr(err error) {
	if err == nil {
		p.setInvoke(nil)
		return
	}
	p.setInvoke(func(context.Context, string) error { return err })
}
func (p *stubPool) Invoke(ctx context.Context, method string, _, _ any, _ ...grpc.CallOption) error {
	p.calls.Add(1)
	p.mu.Lock()
	if method == getSessionMethod {
		if md, ok := metadata.FromOutgoingContext(ctx); ok {
			p.probeMDs = append(p.probeMDs, md.Copy())
		}
	}
	fn := p.onInvoke
	p.mu.Unlock()
	if fn != nil {
		return fn(ctx, method)
	}
	return nil
}

func setRecoveryTestPeerCheck(t *testing.T, fn func(*peer.Peer) bool) {
	t.Helper()
	old := defaultDirectPathRecoveryConfig.isDirectPathPeer
	defaultDirectPathRecoveryConfig.isDirectPathPeer = fn
	t.Cleanup(func() { defaultDirectPathRecoveryConfig.isDirectPathPeer = old })
}

func newTestRecoveryFallback(t *testing.T, mp metric.MeterProvider, dialCloud func(context.Context) (gtransport.ConnPool, error), interval time.Duration, minProbes int) *directPathFallback {
	t.Helper()
	f := newDirectPathFallback(mp, log.New(io.Discard, "", 0), dialCloud, time.Hour, directPathFallbackRecoveryConfig{
		probeMD:           newDirectPathProbeMetadata(recoveryTestDB, false),
		enabled:           true,
		probeInterval:     interval,
		maxProbeInterval:  15 * time.Minute,
		probeRPCTimeout:   2 * time.Second,
		minRecoveryProbes: minProbes,
		isDirectPathPeer:  defaultDirectPathRecoveryConfig.isDirectPathPeer,
	})
	f.setProbeSession(recoveryTestSess)
	t.Cleanup(f.close)
	return f
}

func stubCloudDial(cloud *stubPool) func(context.Context) (gtransport.ConnPool, error) {
	return func(context.Context) (gtransport.ConnPool, error) { return borrowedPool{cloud}, nil }
}

func newStubSlot(t *testing.T, f *directPathFallback) (*stubPool, *channelSlot) {
	t.Helper()
	direct := newStubPool()
	slot := newChannelSlot(direct, f)
	t.Cleanup(func() { slot.Close() })
	return direct, slot
}

func stubInvoke(t *testing.T, slot *channelSlot) {
	t.Helper()
	if err := slot.Invoke(context.Background(), createSessionMethod, nil, nil); err != nil {
		t.Fatalf("slot.Invoke() failed: %v", err)
	}
}

func hasProbeLoop(slot *channelSlot) bool {
	slot.mu.Lock()
	defer slot.mu.Unlock()
	return slot.probeCancel != nil
}

func blockUntilDone(started chan<- struct{}) func(context.Context) error {
	return func(ctx context.Context) error {
		select {
		case started <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return ctx.Err()
	}
}

func assertCloseUnblocks(t *testing.T, started <-chan struct{}, slot *channelSlot) {
	t.Helper()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for blocked operation to start")
	}
	done := make(chan error, 1)
	go func() { done <- slot.Close() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("slot.Close() failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("slot.Close() blocked while operation was in flight")
	}
}

func TestDirectPathFallbackRecoveryEnvGateAndPeriod(t *testing.T) {
	skipDialectRerun(t)
	if directPathFallbackPeriod != 3*time.Minute {
		t.Fatalf("directPathFallbackPeriod = %v, want 3m", directPathFallbackPeriod)
	}
	for _, tt := range []struct {
		val  string
		want bool
	}{
		{"", false},
		{"not-a-bool", false},
		{"true", true},
	} {
		t.Setenv(directPathFallbackRecoveryEnv, tt.val)
		f := newPoolFallback(true, recoveryTestDB, ClientConfig{Logger: log.New(io.Discard, "", 0)}, transport.PoolConfig{}, nil, func(gtransport.ConnPool) bool { return false })
		f.close()
		if isDirectPathFallbackRecoveryEnabled() != tt.want || f.recovery.enabled != tt.want || f.period != directPathFallbackPeriod {
			t.Fatalf("env=%q: got enabled=%v period=%v, want %v %v", tt.val, f.recovery.enabled, f.period, tt.want, directPathFallbackPeriod)
		}
	}

	t.Setenv(directPathFallbackRecoveryEnv, "true")
	if got := newPoolFallback(true, recoveryTestDB, ClientConfig{}, transport.PoolConfig{}, []option.ClientOption{option.WithGRPCConn(new(grpc.ClientConn))}, func(gtransport.ConnPool) bool { return false }); got != nil {
		got.close()
		t.Fatal("newPoolFallback with WithGRPCConn returned non-nil fallback")
	}

	f := newDirectPathFallback(nil, log.New(io.Discard, "", 0), nil, time.Hour, directPathFallbackRecoveryConfig{})
	t.Cleanup(f.close)
	slot := newChannelSlot(nil, f)
	t.Cleanup(func() { slot.Close() })
	f.setProbeSession(recoveryTestSess)
	forceDirectPathFallback(t, f)
	if sid, _ := f.probeSession.Load().(string); sid != "" || !slot.isInFallback() || hasProbeLoop(slot) || len(f.slots) != 0 {
		t.Fatalf("disabled recovery state: sid=%q inFallback=%v loop=%v slots=%d", sid, slot.isInFallback(), hasProbeLoop(slot), len(f.slots))
	}
}

func TestDirectPathFallbackRecoveryThresholdsAndJitter(t *testing.T) {
	skipDialectRerun(t)
	setRecoveryTestPeerCheck(t, func(*peer.Peer) bool { return true })

	t.Run("startup jitter and exact Nth-probe fencepost after initial failure", func(t *testing.T) {
		const (
			interval  = 15 * time.Millisecond
			jitter    = 25 * time.Millisecond
			minProbes = 3
		)
		var jitterCalls, probeCalls atomic.Int32
		var firstProbeAt atomic.Int64
		f := newTestRecoveryFallback(t, nil, nil, interval, minProbes)
		f.recovery.probeJitter = func(time.Duration) time.Duration {
			jitterCalls.Add(1)
			return jitter
		}
		direct, slot := newStubSlot(t, f)
		direct.setInvoke(func(context.Context, string) error {
			firstProbeAt.CompareAndSwap(0, time.Now().UnixNano())
			if probeCalls.Add(1) == 1 {
				return status.Error(codes.Unavailable, "initial failure")
			}
			return nil
		})
		started := time.Now()
		forceDirectPathFallback(t, f)
		waitFor(t, func() error {
			if slot.isInFallback() {
				return errors.New("waiting for recovery")
			}
			return nil
		})
		if jitterCalls.Load() < 1 || probeCalls.Load() != minProbes+1 {
			t.Fatalf("jitterCalls=%d probes=%d, want >= 1 and %d", jitterCalls.Load(), probeCalls.Load(), minProbes+1)
		}
		if delay := time.Unix(0, firstProbeAt.Load()).Sub(started); delay < interval+jitter-5*time.Millisecond {
			t.Fatalf("first probe delay = %v, want >= %v", delay, interval+jitter-5*time.Millisecond)
		}
	})
}

func TestDirectPathFallbackRecoveryResetsPostRecoveryWindow(t *testing.T) {
	skipDialectRerun(t)
	const period = 200 * time.Millisecond
	f := newDirectPathFallback(nil, log.New(io.Discard, "", 0), nil, period, directPathFallbackRecoveryConfig{enabled: true, probeInterval: time.Hour})
	t.Cleanup(f.close)

	forceDirectPathFallback(t, f)
	time.Sleep(150 * time.Millisecond)

	var reFallbackAt atomic.Int64
	f.addSwitchHook(func() {
		reFallbackAt.CompareAndSwap(0, time.Now().UnixNano())
	})
	allowed, reset, _ := f.tryRecoverSlot(nil, f.current().generation)
	recoveredAt := time.Now()
	if !allowed || !reset || f.current().fallback {
		t.Fatalf("tryRecoverSlot() = (%v, %v), fallback=%v; want (true, true), false", allowed, reset, f.current().fallback)
	}

	f.recordSlotAttempt(context.Background(), f.current(), false, status.Error(codes.Unavailable, "transient"))
	if res := f.closeWindow(f.current().start); res.switched || f.current().fallback {
		t.Fatalf("closeWindow at w.start switched: res=%+v fallback=%v", res, f.current().fallback)
	}
	if res := f.closeWindow(f.current().start.Add(-time.Millisecond)); res.switched || f.current().fallback {
		t.Fatalf("closeWindow before w.start switched: res=%+v fallback=%v", res, f.current().fallback)
	}

	// The post-recovery window must receive a full period rather than the ~50ms remaining from the prior tick.
	waitFor(t, func() error {
		if !f.current().fallback || reFallbackAt.Load() == 0 {
			return errors.New("waiting for full post-recovery window to close")
		}
		return nil
	})
	if elapsed := time.Unix(0, reFallbackAt.Load()).Sub(recoveredAt); elapsed < period-15*time.Millisecond {
		t.Fatalf("post-recovery window closed after %v, want >= %v", elapsed, period-15*time.Millisecond)
	}
}

func TestDirectPathFallbackRecoveryProbeFailures(t *testing.T) {
	skipDialectRerun(t)
	var altsOK atomic.Bool
	setRecoveryTestPeerCheck(t, func(*peer.Peer) bool { return altsOK.Load() })

	f := newTestRecoveryFallback(t, nil, nil, time.Hour, 3)
	f.probeSession.Store("")
	direct, slot := newStubSlot(t, f)

	forceDirectPathFallback(t, f)
	fallbackGen := f.current().generation

	slot.probeOnce(context.Background())
	if !slot.isInFallback() {
		t.Fatal("slot left fallback without a session ID")
	}

	f.setProbeSession(recoveryTestSess)
	altsOK.Store(true)
	for _, applyFault := range []func(bool){
		func(on bool) { altsOK.Store(!on) },
		func(on bool) {
			if on {
				direct.setErr(status.Error(codes.Unavailable, "transient"))
			} else {
				direct.setErr(nil)
			}
		},
	} {
		slot.probeOnce(context.Background())
		slot.probeOnce(context.Background())
		if !slot.isInFallback() {
			t.Fatal("slot recovered before minRecoveryProbes")
		}
		applyFault(true)
		slot.probeOnce(context.Background())
		if !slot.isInFallback() {
			t.Fatal("slot recovered on failing probe")
		}
		applyFault(false)
	}
	slot.probeOnce(context.Background())
	slot.probeOnce(context.Background())
	if !slot.isInFallback() {
		t.Fatal("slot recovered before 3 consecutive successes after reset")
	}
	slot.probeOnce(context.Background())
	if slot.isInFallback() || f.current().fallback {
		t.Fatal("slot did not recover on 3rd consecutive success")
	}

	slot.enterFallback(fallbackGen)
	if slot.isInFallback() {
		t.Fatal("stale enterFallback(oldGen) re-entered fallback on recovered slot")
	}
}

func TestDirectPathFallbackRecoveryProbeHeaders(t *testing.T) {
	skipDialectRerun(t)
	setRecoveryTestPeerCheck(t, func(*peer.Peer) bool { return true })
	t.Setenv(directPathFallbackRecoveryEnv, "true")

	for _, disableLeader := range []bool{false, true} {
		f := newPoolFallback(true, recoveryTestDB, ClientConfig{
			DisableRouteToLeader: disableLeader,
			Logger:               log.New(io.Discard, "", 0),
		}, transport.PoolConfig{}, nil, func(gtransport.ConnPool) bool { return false })
		f.recovery.probeInterval, f.recovery.minRecoveryProbes = time.Hour, 1
		f.setProbeSession(recoveryTestSess)
		direct, slot := newStubSlot(t, f)
		forceDirectPathFallback(t, f)
		slot.probeOnce(context.Background())
		f.close()

		if len(direct.probeMDs) != 1 {
			t.Fatalf("disableLeader=%v: captured probe MDs = %d, want 1", disableLeader, len(direct.probeMDs))
		}
		md := direct.probeMDs[0]
		if got := md.Get(resourcePrefixHeader); len(got) != 1 || got[0] != recoveryTestDB {
			t.Fatalf("%s = %v, want [%q]", resourcePrefixHeader, got, recoveryTestDB)
		}
		if got := md.Get(routeToLeaderHeader); (disableLeader && len(got) != 0) || (!disableLeader && (len(got) != 1 || got[0] != "true")) {
			t.Fatalf("disableLeader=%v: %s = %v", disableLeader, routeToLeaderHeader, got)
		}
		if got, want := md.Get("x-goog-request-params"), "name="+url.QueryEscape(recoveryTestSess); len(got) != 1 || got[0] != want {
			t.Fatalf("x-goog-request-params = %v, want [%q]", got, want)
		}
		if got := md.Get("x-goog-api-client"); len(got) != 1 || !strings.Contains(got[0], "gl-go/") || !strings.Contains(got[0], "gccl/"+internal.Version) {
			t.Fatalf("x-goog-api-client = %v, want gl-go/ and gccl/%s", got, internal.Version)
		}
	}
}

func TestDirectPathFallbackRecoveryMultiSlotAndReFallback(t *testing.T) {
	skipDialectRerun(t)
	setRecoveryTestPeerCheck(t, func(*peer.Peer) bool { return true })

	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { provider.Shutdown(context.Background()) })
	cloud := newStubPool()
	f := newTestRecoveryFallback(t, provider, stubCloudDial(cloud), time.Hour, 3)

	var switchHooks atomic.Int32
	f.addSwitchHook(func() { switchHooks.Add(1) })
	direct1, slot1 := newStubSlot(t, f)
	direct2, slot2 := newStubSlot(t, f)
	direct2.setErr(status.Error(codes.Unavailable, "slot2 down"))

	forceDirectPathFallback(t, f)
	for range 3 {
		slot2.probeOnce(context.Background())
		slot1.probeOnce(context.Background())
	}
	if slot1.isInFallback() || f.current().fallback || !slot2.isInFallback() || switchHooks.Load() != 1 {
		t.Fatalf("partial recovery: slot1=%v slot2=%v window=%v hooks=%d",
			slot1.isInFallback(), slot2.isInFallback(), f.current().fallback, switchHooks.Load())
	}

	stubInvoke(t, slot2)
	if cloud.calls.Load() != 1 || slot2.Conn() != cloud.Conn() {
		t.Fatalf("slot2 CloudPath calls=%d connMatch=%v", cloud.calls.Load(), slot2.Conn() == cloud.Conn())
	}
	cloud.setErr(status.Error(codes.Unavailable, "cloudpath blip"))
	if err := slot2.Invoke(context.Background(), createSessionMethod, nil, nil); status.Code(err) != codes.Unavailable {
		t.Fatalf("slot2 CloudPath error = %v, want Unavailable", err)
	}
	cloud.setErr(nil)
	if failures, successes := unpackFallbackOutcomes(f.current().outcomes.Load()); failures != 0 || successes != 0 {
		t.Fatalf("CloudPath calls polluted DirectPath window: (%d, %d)", failures, successes)
	}

	direct1Before := direct1.calls.Load()
	stubInvoke(t, slot1)
	if failures, successes := unpackFallbackOutcomes(f.current().outcomes.Load()); direct1.calls.Load() != direct1Before+1 || failures != 0 || successes != 1 {
		t.Fatalf("slot1 DirectPath calls=%d outcomes=(%d, %d)", direct1.calls.Load()-direct1Before, failures, successes)
	}

	direct2.setErr(nil)
	slot2.probeOnce(context.Background())
	slot2.probeOnce(context.Background())
	if !slot2.isInFallback() {
		t.Fatal("slot2 recovered prematurely")
	}

	f.closeWindow(f.current().start.Add(time.Millisecond))
	direct1.setErr(status.Error(codes.Unavailable, "outage 2"))
	if err := slot1.Invoke(context.Background(), createSessionMethod, nil, nil); status.Code(err) != codes.Unavailable {
		t.Fatalf("slot1 Invoke() err = %v, want Unavailable", err)
	}
	if res := f.closeWindow(f.current().start.Add(time.Millisecond)); !res.switched || !slot1.isInFallback() || !slot2.isInFallback() {
		t.Fatalf("second fallback failed: res=%+v slot1=%v slot2=%v", res, slot1.isInFallback(), slot2.isInFallback())
	}

	slot2.mu.Lock()
	gotConsec, gotGen := slot2.consecutiveProbes, slot2.fallbackGen
	slot2.mu.Unlock()
	if gotConsec != 0 || gotGen != f.current().generation {
		t.Fatalf("slot2 after re-fallback = (%d, gen=%d), want (0, gen=%d)",
			gotConsec, gotGen, f.current().generation)
	}
	if allowed, reset, _ := f.tryRecoverSlot(nil, 2); allowed || reset || !f.current().fallback {
		t.Fatalf("tryRecoverSlot(nil, 2) = (%v, %v), fallback=%v; want (false, false), true", allowed, reset, f.current().fallback)
	}

	slot2.probeOnce(context.Background())
	slot2.probeOnce(context.Background())
	if !slot2.isInFallback() || !f.current().fallback {
		t.Fatal("slot2 recovered before 3 fresh consecutive probes after re-fallback")
	}
	slot2.probeOnce(context.Background())
	if slot2.isInFallback() || f.current().fallback {
		t.Fatal("slot2 did not recover on 3rd fresh consecutive probe after re-fallback")
	}
	stubInvoke(t, slot2)
	direct1.setErr(nil)
	for range 3 {
		slot1.probeOnce(context.Background())
	}
	if slot1.isInFallback() {
		t.Fatal("slot1 did not recover after healing")
	}

	metrics := map[string]int64{}
	for _, sm := range collectTestMetrics(t, reader).ScopeMetrics {
		for _, m := range sm.Metrics {
			if sum, ok := m.Data.(metricdata.Sum[int64]); ok {
				for _, p := range sum.DataPoints {
					metrics[m.Name+"|"+attrString(p.Attributes)] += p.Value
				}
			}
		}
	}
	for k, want := range map[string]int64{
		metricNameEEFCallStatus + "|channel_name=fallback,status_code=OK":                  1,
		metricNameEEFCallStatus + "|channel_name=fallback,status_code=Unavailable":         1,
		metricNameEEFFallbackCount + "|from_channel_name=primary,to_channel_name=fallback": 2,
		metricNameEEFFallbackCount + "|from_channel_name=fallback,to_channel_name=primary": 2,
	} {
		if got := metrics[k]; got != want {
			t.Fatalf("metric %q = %d, want %d; all=%v", k, got, want, metrics)
		}
	}
}

func TestDirectPathFallbackRecoveryCanaryGate(t *testing.T) {
	skipDialectRerun(t)
	setRecoveryTestPeerCheck(t, func(*peer.Peer) bool { return true })

	t.Run("holds remaining slots until canary DirectPath RPC succeeds without resetting streak", func(t *testing.T) {
		cloud := newStubPool()
		f := newTestRecoveryFallback(t, nil, stubCloudDial(cloud), time.Hour, 3)
		direct1, slot1 := newStubSlot(t, f)
		_, slot2 := newStubSlot(t, f)
		_, slot3 := newStubSlot(t, f)

		preFallbackWin := f.current()
		forceDirectPathFallback(t, f)

		var failData1 atomic.Bool
		failData1.Store(true)
		direct1.setInvoke(func(_ context.Context, method string) error {
			if method != getSessionMethod && failData1.Load() {
				return status.Error(codes.Unavailable, "data plane still broken")
			}
			return nil
		})
		for range 3 {
			slot1.probeOnce(context.Background())
		}
		if slot1.isInFallback() || f.current().fallback {
			t.Fatalf("slot1 canary did not recover: slot1=%v window=%v", slot1.isInFallback(), f.current().fallback)
		}

		if err := slot1.Invoke(context.Background(), createSessionMethod, nil, nil); status.Code(err) != codes.Unavailable {
			t.Fatalf("slot1 data RPC err = %v, want Unavailable", err)
		}

		for range 4 {
			slot2.probeOnce(context.Background())
		}
		if !slot2.isInFallback() {
			t.Fatal("slot2 recovered while canary gen 2 had zero DirectPath successes")
		}
		slot2.mu.Lock()
		gotConsec := slot2.consecutiveProbes
		slot2.mu.Unlock()
		if gotConsec < 3 {
			t.Fatalf("slot2 streak was reset while waiting for canary: consecutiveProbes=%d", gotConsec)
		}
		stubInvoke(t, slot2)
		if cloud.calls.Load() != 1 {
			t.Fatalf("slot2 CloudPath calls = %d, want 1", cloud.calls.Load())
		}

		f.recordSlotAttempt(context.Background(), preFallbackWin, false, nil)
		slot2.probeOnce(context.Background())
		if !slot2.isInFallback() {
			t.Fatal("stale pre-fallback generation success unlocked slot2")
		}

		failData1.Store(false)
		stubInvoke(t, slot1)
		slot2.probeOnce(context.Background())
		if slot2.isInFallback() {
			t.Fatal("slot2 did not recover on next probe after canary DirectPath success")
		}

		if res := f.closeWindow(f.current().start.Add(time.Millisecond)); res.switched {
			t.Fatalf("unexpected switch on verified window rollover: %+v", res)
		}
		for range 3 {
			slot3.probeOnce(context.Background())
		}
		if slot3.isInFallback() {
			t.Fatal("slot3 did not recover after non-fallback window rollover on verified generation")
		}
	})

	t.Run("re-fallback before canary success never routes remaining slots to DirectPath", func(t *testing.T) {
		cloud := newStubPool()
		f := newTestRecoveryFallback(t, nil, stubCloudDial(cloud), time.Hour, 3)
		direct1, slot1 := newStubSlot(t, f)
		direct2, slot2 := newStubSlot(t, f)

		var slot2DirectDataCalls atomic.Int32
		direct1.setInvoke(func(_ context.Context, method string) error {
			if method != getSessionMethod {
				return status.Error(codes.Unavailable, "data plane broken")
			}
			return nil
		})
		direct2.setInvoke(func(_ context.Context, method string) error {
			if method != getSessionMethod {
				slot2DirectDataCalls.Add(1)
			}
			return nil
		})

		forceDirectPathFallback(t, f)

		for range 3 {
			slot1.probeOnce(context.Background())
		}
		if slot1.isInFallback() || f.current().fallback {
			t.Fatalf("slot1 canary did not recover: slot1=%v window=%v", slot1.isInFallback(), f.current().fallback)
		}
		for range 4 {
			slot2.probeOnce(context.Background())
		}
		if !slot2.isInFallback() {
			t.Fatal("slot2 left CloudPath before canary verified DirectPath")
		}
		stubInvoke(t, slot2)
		if cloud.calls.Load() != 1 {
			t.Fatalf("slot2 CloudPath calls = %d, want 1", cloud.calls.Load())
		}

		if err := slot1.Invoke(context.Background(), createSessionMethod, nil, nil); status.Code(err) != codes.Unavailable {
			t.Fatalf("slot1 Invoke() err = %v, want Unavailable", err)
		}
		if res := f.closeWindow(f.current().start.Add(time.Millisecond)); !res.switched || !slot1.isInFallback() || !slot2.isInFallback() {
			t.Fatalf("re-fallback failed: res=%+v slot1=%v slot2=%v", res, slot1.isInFallback(), slot2.isInFallback())
		}
		if slot2DirectDataCalls.Load() != 0 {
			t.Fatalf("slot2 sent %d data RPCs to DirectPath before re-fallback, want 0", slot2DirectDataCalls.Load())
		}
	})

	t.Run("closing unverified canary promotes next slot without deadlock", func(t *testing.T) {
		cloud := newStubPool()
		f := newTestRecoveryFallback(t, nil, stubCloudDial(cloud), time.Hour, 2)
		_, slot1 := newStubSlot(t, f)
		_, slot2 := newStubSlot(t, f)
		_, slot3 := newStubSlot(t, f)

		forceDirectPathFallback(t, f)

		for range 2 {
			slot1.probeOnce(context.Background())
		}
		if slot1.isInFallback() || f.current().fallback {
			t.Fatalf("slot1 canary did not recover: slot1=%v window=%v", slot1.isInFallback(), f.current().fallback)
		}
		if err := slot1.Close(); err != nil {
			t.Fatalf("slot1.Close() failed: %v", err)
		}

		for range 2 {
			slot2.probeOnce(context.Background())
			slot3.probeOnce(context.Background())
		}
		if slot2.isInFallback() {
			t.Fatal("slot2 was not promoted as replacement canary after slot1 closed")
		}
		if !slot3.isInFallback() {
			t.Fatal("slot3 recovered before replacement canary verified DirectPath")
		}
		stubInvoke(t, slot2)
		slot3.probeOnce(context.Background())
		if slot3.isInFallback() {
			t.Fatal("slot3 did not recover after replacement canary DirectPath success")
		}
	})

	t.Run("non-OK non-fallback errors do not unlock canary gate", func(t *testing.T) {
		cloud := newStubPool()
		f := newTestRecoveryFallback(t, nil, stubCloudDial(cloud), time.Hour, 2)
		direct1, slot1 := newStubSlot(t, f)
		_, slot2 := newStubSlot(t, f)

		forceDirectPathFallback(t, f)
		slot1.probeOnce(context.Background())
		slot1.probeOnce(context.Background())
		if slot1.isInFallback() || !f.isInCanary(f.current()) {
			t.Fatalf("slot1 did not enter canary: inFallback=%v isInCanary=%v", slot1.isInFallback(), f.isInCanary(f.current()))
		}

		for _, code := range []codes.Code{codes.Internal, codes.PermissionDenied, codes.Unknown, codes.Canceled} {
			direct1.setErr(status.Error(code, "non-ok"))
			_ = slot1.Invoke(context.Background(), createSessionMethod, nil, nil)
			if !f.isInCanary(f.current()) {
				t.Fatalf("error code %v unlocked canary gate", code)
			}
			slot2.probeOnce(context.Background())
			slot2.probeOnce(context.Background())
			if !slot2.isInFallback() {
				t.Fatalf("slot2 recovered after non-OK canary error %v", code)
			}
		}

		direct1.setErr(nil)
		stubInvoke(t, slot1)
		if f.isInCanary(f.current()) {
			t.Fatal("codes.OK on canary did not verify generation")
		}
		slot2.probeOnce(context.Background())
		if slot2.isInFallback() {
			t.Fatal("slot2 did not recover after canary verified with codes.OK")
		}
	})

	t.Run("scale-up during unverified canary dials CloudPath and recovers", func(t *testing.T) {
		cloud := newStubPool()
		f := newTestRecoveryFallback(t, nil, stubCloudDial(cloud), time.Hour, 2)
		_, slot1 := newStubSlot(t, f)
		forceDirectPathFallback(t, f)

		slot1.probeOnce(context.Background())
		slot1.probeOnce(context.Background())
		if !f.isInCanary(f.current()) {
			t.Fatal("expected pool to be in canary state")
		}

		var directDials atomic.Int32
		scaledDirect := newStubPool()
		scaledSlot, err := dialChannelSlot(context.Background(), func(context.Context) (gtransport.ConnPool, error) {
			directDials.Add(1)
			return scaledDirect, nil
		}, f, time.Second)
		if err != nil {
			t.Fatalf("dialChannelSlot during canary failed: %v", err)
		}
		t.Cleanup(func() { scaledSlot.Close() })
		if directDials.Load() != 0 || !scaledSlot.isInFallback() {
			t.Fatalf("slot dialed during canary bypassed canary gate: directDials=%d inFallback=%v", directDials.Load(), scaledSlot.isInFallback())
		}

		stubInvoke(t, slot1)
		scaledSlot.probeOnce(context.Background())
		scaledSlot.probeOnce(context.Background())
		if scaledSlot.isInFallback() || directDials.Load() != 1 {
			t.Fatalf("slot dialed during canary failed to recover: inFallback=%v directDials=%d", scaledSlot.isInFallback(), directDials.Load())
		}
	})

	t.Run("draining unverified canary promotes next slot immediately before Close", func(t *testing.T) {
		cloud := newStubPool()
		f := newTestRecoveryFallback(t, nil, stubCloudDial(cloud), time.Hour, 2)
		_, slot1 := newStubSlot(t, f)
		_, slot2 := newStubSlot(t, f)

		forceDirectPathFallback(t, f)
		slot1.probeOnce(context.Background())
		slot1.probeOnce(context.Background())
		if !f.isInCanary(f.current()) || !slot2.isInFallback() {
			t.Fatal("expected slot1 to hold unverified canary while slot2 stays in fallback")
		}

		slot1.beginDrain()
		slot2.probeOnce(context.Background())
		slot2.probeOnce(context.Background())
		if slot2.isInFallback() {
			t.Fatal("slot2 was not promoted to canary after slot1 began draining")
		}
	})

	t.Run("channel_pool built-in metrics report per-slot lane during canary", func(t *testing.T) {
		cloud := newStubPool()
		f := newTestRecoveryFallback(t, nil, stubCloudDial(cloud), time.Hour, 2)
		p, _ := newDCPRefTestPool(t, 2)
		entries := p.GetEntries()
		_, slot1 := newStubSlot(t, f)
		_, slot2 := newStubSlot(t, f)
		entries[0].Pool = slot1
		entries[1].Pool = slot2

		reader, mp := newDCPManualReader()
		m := newPoolBuiltinMetricsForTest(t, p, channelPoolBuiltinMetricsConfig{meterProvider: mp, lane: laneDirectPath}, f)

		forceDirectPathFallback(t, f)
		slot1.probeOnce(context.Background())
		slot1.probeOnce(context.Background())
		m.recordChannelLoad(context.Background(), entries[0], 2)
		m.recordChannelLoad(context.Background(), entries[1], 5)

		rm := collectDCPMetrics(t, reader)
		countMetric := requireDCPMetric(t, rm, channelCountMetricName).Data.(metricdata.Sum[int64])
		activeByLane := map[string]int64{}
		for _, dp := range countMetric.DataPoints {
			state, _ := dp.Attributes.Value(attribute.Key(metricLabelKeyState))
			if state.AsString() == channelStateActive {
				lane, _ := dp.Attributes.Value(attribute.Key(metricLabelKeyLane))
				activeByLane[lane.AsString()] = dp.Value
			}
		}
		if activeByLane[laneDirectPath] != 1 || activeByLane[laneCloudPath] != 1 {
			t.Fatalf("per-lane active channel_count mismatch: %v, want directpath=1 cloudpath=1", activeByLane)
		}
		hist := requireDCPMetric(t, rm, channelLoadMetricName).Data.(metricdata.Histogram[float64])
		loadSums := map[string]float64{}
		for _, dp := range hist.DataPoints {
			lane, _ := dp.Attributes.Value(attribute.Key(metricLabelKeyLane))
			loadSums[lane.AsString()] += dp.Sum
		}
		if loadSums[laneDirectPath] != 2 || loadSums[laneCloudPath] != 5 {
			t.Fatalf("per-lane channel_load sums = %v, want directpath=2 cloudpath=5", loadSums)
		}
	})
}

func TestDirectPathFallbackRecoverySlotEdgeCases(t *testing.T) {
	skipDialectRerun(t)
	setRecoveryTestPeerCheck(t, func(*peer.Peer) bool { return true })

	t.Run("DCP scale-up CloudPath-only slot lazily dials DirectPath and recovers", func(t *testing.T) {
		direct, cloud := newStubPool(), newStubPool()
		f := newTestRecoveryFallback(t, nil, stubCloudDial(cloud), time.Hour, 1)
		forceDirectPathFallback(t, f)

		noDialer := newCloudPathSlot(nil, f, nil, f.current().generation)
		t.Cleanup(func() { noDialer.Close() })
		if !noDialer.isInFallback() || hasProbeLoop(noDialer) {
			t.Fatalf("no-dialer slot: inFallback=%v hasLoop=%v", noDialer.isInFallback(), hasProbeLoop(noDialer))
		}

		var dialFailing atomic.Bool
		dialFailing.Store(true)
		var dialDirectCtx atomic.Pointer[context.Context]
		slot, err := dialChannelSlot(context.Background(), func(ctx context.Context) (gtransport.ConnPool, error) {
			if dialFailing.Load() {
				return nil, status.Error(codes.Unavailable, "directpath unreachable")
			}
			dialDirectCtx.Store(&ctx)
			return direct, nil
		}, f, time.Second)
		if err != nil {
			t.Fatalf("dialChannelSlot() failed: %v", err)
		}
		t.Cleanup(func() { slot.Close() })
		slot.probeOnce(context.Background())
		if slot.direct.Load() != nil || !slot.isInFallback() {
			t.Fatal("CloudPath-only slot should stay in fallback until lazy direct dial succeeds")
		}
		stubInvoke(t, slot)
		if cloud.calls.Load() != 1 {
			t.Fatalf("CloudPath calls = %d, want 1", cloud.calls.Load())
		}

		dialFailing.Store(false)
		slot.probeOnce(context.Background())
		if slot.isInFallback() {
			t.Fatal("CloudPath-only slot did not recover after lazy direct dial succeeded")
		}
		dctxPtr := dialDirectCtx.Load()
		if dctxPtr == nil || (*dctxPtr).Err() != nil {
			t.Fatalf("lazy direct dial context canceled prematurely: %v", dctxPtr)
		}
		directBefore := direct.calls.Load()
		stubInvoke(t, slot)
		if direct.calls.Load() != directBefore+1 {
			t.Fatal("slot did not route over DirectPath after recovery")
		}
		if err := slot.Close(); err != nil || (*dctxPtr).Err() == nil {
			t.Fatalf("slot.Close() err=%v dialCtxErr=%v", err, (*dctxPtr).Err())
		}
		f.slotsMu.Lock()
		_, stillRegistered := f.slots[slot]
		f.slotsMu.Unlock()
		if stillRegistered {
			t.Fatal("closed slot remained registered in directPathFallback")
		}
	})

	t.Run("errNoCloudPath disables probing pool-wide and upfront in dialChannelSlot", func(t *testing.T) {
		noCloudDial := func(context.Context) (gtransport.ConnPool, error) {
			return nil, errNoCloudPath
		}
		f := newTestRecoveryFallback(t, nil, noCloudDial, time.Hour, 3)
		direct1, slot1 := newStubSlot(t, f)
		direct2, slot2 := newStubSlot(t, f)
		forceDirectPathFallback(t, f)

		stubInvoke(t, slot1)
		slot1.probeOnce(context.Background())
		slot2.probeOnce(context.Background())
		if !f.probingDisabled.Load() {
			t.Fatal("errNoCloudPath did not disable probing pool-wide")
		}
		if direct1.calls.Load() != 1 || direct2.calls.Load() != 0 {
			t.Fatalf("unexpected probe calls after errNoCloudPath: direct1=%d direct2=%d", direct1.calls.Load(), direct2.calls.Load())
		}

		f2 := newTestRecoveryFallback(t, nil, noCloudDial, time.Hour, 3)
		forceDirectPathFallback(t, f2)
		direct3 := newStubPool()
		slot3, err := dialChannelSlot(context.Background(), func(context.Context) (gtransport.ConnPool, error) {
			return direct3, nil
		}, f2, time.Second)
		if err != nil {
			t.Fatalf("dialChannelSlot() failed: %v", err)
		}
		t.Cleanup(func() { slot3.Close() })
		slot3.probeOnce(context.Background())
		if !f2.probingDisabled.Load() || hasProbeLoop(slot3) || direct3.calls.Load() != 0 {
			t.Fatal("dialChannelSlot with errNoCloudPath did not disable probing upfront")
		}
	})
}

func TestDirectPathFallbackRecoveryCloseRaces(t *testing.T) {
	skipDialectRerun(t)
	setRecoveryTestPeerCheck(t, func(*peer.Peer) bool { return true })

	t.Run("close during blocked GetSession probe", func(t *testing.T) {
		f := newTestRecoveryFallback(t, nil, nil, recoveryProbeIntv, 3)
		direct, slot := newStubSlot(t, f)
		started := make(chan struct{}, 1)
		block := blockUntilDone(started)
		direct.setInvoke(func(ctx context.Context, _ string) error { return block(ctx) })
		forceDirectPathFallback(t, f)
		assertCloseUnblocks(t, started, slot)
	})

	t.Run("close during blocked lazy direct dial", func(t *testing.T) {
		f := newTestRecoveryFallback(t, nil, stubCloudDial(newStubPool()), recoveryProbeIntv, 3)
		forceDirectPathFallback(t, f)

		started := make(chan struct{}, 1)
		block := blockUntilDone(started)
		slot, err := dialChannelSlot(context.Background(), func(ctx context.Context) (gtransport.ConnPool, error) {
			return nil, block(ctx)
		}, f, time.Second)
		if err != nil {
			t.Fatalf("dialChannelSlot() failed: %v", err)
		}
		t.Cleanup(func() { slot.Close() })
		assertCloseUnblocks(t, started, slot)
	})

	t.Run("closing slot racing with final probe cannot clear shared fallback window", func(t *testing.T) {
		f := newTestRecoveryFallback(t, nil, nil, time.Hour, 1)
		direct, slot := newStubSlot(t, f)
		inRPC, releaseRPC := make(chan struct{}, 1), make(chan struct{})
		direct.setInvoke(func(context.Context, string) error {
			select {
			case inRPC <- struct{}{}:
			default:
			}
			<-releaseRPC
			return nil
		})
		forceDirectPathFallback(t, f)

		probeDone := make(chan struct{})
		go func() {
			defer close(probeDone)
			slot.probeOnce(context.Background())
		}()
		<-inRPC
		if err := slot.Close(); err != nil {
			t.Fatalf("slot.Close() failed: %v", err)
		}
		close(releaseRPC)
		<-probeDone
		if !f.current().fallback {
			t.Fatal("closed slot cleared shared fallback window")
		}
	})

	t.Run("CloudPath-only slot created after fallback.close() stays in fallback without nil panic", func(t *testing.T) {
		cloud := newStubPool()
		f := newTestRecoveryFallback(t, nil, nil, recoveryProbeIntv, 3)
		forceDirectPathFallback(t, f)
		gen := f.current().generation
		f.close()

		slot := newCloudPathSlot(cloud, f, func(context.Context) (gtransport.ConnPool, error) {
			return newStubPool(), nil
		}, gen)
		t.Cleanup(func() { slot.Close() })
		if !slot.isInFallback() || slot.Conn() != cloud.Conn() || hasProbeLoop(slot) {
			t.Fatalf("post-close slot state: inFallback=%v conn=%v hasLoop=%v", slot.isInFallback(), slot.Conn(), hasProbeLoop(slot))
		}
		stubInvoke(t, slot)
		if cloud.calls.Load() != 1 {
			t.Fatalf("CloudPath calls = %d, want 1", cloud.calls.Load())
		}
	})
}

func TestDirectPathFallbackRecoveryRejectsNonALTSPeer(t *testing.T) {
	skipDialectRerun(t)
	enableDirectPathForTest(t)
	t.Setenv(directPathFallbackRecoveryEnv, "true")

	oldCfg := defaultDirectPathRecoveryConfig
	defaultDirectPathRecoveryConfig = directPathFallbackRecoveryConfig{
		probeInterval:     time.Hour,
		probeRPCTimeout:   2 * time.Second,
		minRecoveryProbes: 1,
	}
	t.Cleanup(func() { defaultDirectPathRecoveryConfig = oldCfg })

	paths := newSharedBackendPaths(t)
	client := newDirectPathFallbackTestClient(t, ClientConfig{NumChannels: 1}, paths.opts...)
	p := fixedPoolOf(t, client)
	f := poolFallback(p)
	slot := p.GetEntries()[0].Pool.(*channelSlot)

	forceDirectPathFallback(t, f)
	slot.probeOnce(context.Background())
	if !slot.isInFallback() || !f.current().fallback {
		t.Fatalf("non-ALTS probe recovered slot: inFallback=%v windowFallback=%v", slot.isInFallback(), f.current().fallback)
	}
	if got := paths.direct.count(getSessionMethod); got != 1 {
		t.Fatalf("DirectPath GetSession probes = %d, want 1", got)
	}
}

func TestDirectPathFallbackRecoveryStaleInFlightProbeDiscarded(t *testing.T) {
	skipDialectRerun(t)
	setRecoveryTestPeerCheck(t, func(*peer.Peer) bool { return true })

	f := newTestRecoveryFallback(t, nil, nil, time.Hour, 1)
	_, slot1 := newStubSlot(t, f)
	direct2, slot2 := newStubSlot(t, f)
	forceDirectPathFallback(t, f)

	slot1.probeOnce(context.Background())
	if slot1.isInFallback() || f.current().fallback {
		t.Fatalf("slot1 did not recover: slot1=%v window=%v", slot1.isInFallback(), f.current().fallback)
	}

	inProbe := make(chan struct{})
	releaseProbe := make(chan struct{})
	direct2.setInvoke(func(context.Context, string) error {
		close(inProbe)
		<-releaseProbe
		return nil
	})
	probeDone := make(chan struct{})
	go func() {
		defer close(probeDone)
		slot2.probeOnce(context.Background())
	}()
	<-inProbe

	forceDirectPathFallback(t, f)
	close(releaseProbe)
	<-probeDone

	if !slot2.isInFallback() || !f.current().fallback {
		t.Fatalf("stale in-flight probe recovered slot2 in newer generation: slot2=%v window=%v", slot2.isInFallback(), f.current().fallback)
	}
}

func TestDirectPathFallbackRecoveryLogsProbeFailureOnTransition(t *testing.T) {
	skipDialectRerun(t)
	setRecoveryTestPeerCheck(t, func(*peer.Peer) bool { return true })

	var buf bytes.Buffer
	f := newDirectPathFallback(nil, log.New(&buf, "", 0), nil, time.Hour, directPathFallbackRecoveryConfig{
		enabled:           true,
		probeInterval:     time.Hour,
		probeRPCTimeout:   time.Second,
		minRecoveryProbes: 2,
	})
	t.Cleanup(f.close)
	f.setProbeSession(recoveryTestSess)
	direct, slot := newStubSlot(t, f)
	forceDirectPathFallback(t, f)

	direct.setErr(status.Error(codes.PermissionDenied, "denied"))
	slot.probeOnce(context.Background())
	slot.probeOnce(context.Background())
	if got := strings.Count(buf.String(), "PermissionDenied"); got != 1 {
		t.Fatalf("PermissionDenied log count = %d, want 1; log=%q", got, buf.String())
	}

	direct.setErr(status.Error(codes.Unavailable, "down"))
	slot.probeOnce(context.Background())
	slot.probeOnce(context.Background())
	if got := strings.Count(buf.String(), "Unavailable"); got != 1 {
		t.Fatalf("Unavailable log count = %d, want 1; log=%q", got, buf.String())
	}

	direct.setErr(nil)
	slot.probeOnce(context.Background())
	direct.setErr(status.Error(codes.Unavailable, "down again"))
	slot.probeOnce(context.Background())
	if got := strings.Count(buf.String(), "Unavailable"); got != 2 {
		t.Fatalf("Unavailable log count after success = %d, want 2; log=%q", got, buf.String())
	}
}

type fakeALTSAuthInfo struct {
	alts.AuthInfo
}

func (fakeALTSAuthInfo) AuthType() string { return "alts" }

func TestIsDirectPathALTSPeer(t *testing.T) {
	skipDialectRerun(t)
	if isDirectPathALTSPeer(nil) {
		t.Fatal("expected nil peer to return false")
	}
	if isDirectPathALTSPeer(&peer.Peer{}) {
		t.Fatal("expected peer without AuthInfo to return false")
	}
	if isDirectPathALTSPeer(&peer.Peer{AuthInfo: credentials.TLSInfo{}}) {
		t.Fatal("expected peer with TLSInfo to return false")
	}
	if !isDirectPathALTSPeer(&peer.Peer{AuthInfo: fakeALTSAuthInfo{}}) {
		t.Fatal("expected peer with alts.AuthInfo to return true")
	}
}

func TestDirectPathFallbackRecoveryRealOutageAndHealingE2E(t *testing.T) {
	skipDialectRerun(t)
	oldPeriod := directPathFallbackPeriod
	directPathFallbackPeriod = 50 * time.Millisecond
	t.Cleanup(func() { directPathFallbackPeriod = oldPeriod })

	oldCfg := defaultDirectPathRecoveryConfig
	defaultDirectPathRecoveryConfig = directPathFallbackRecoveryConfig{
		probeInterval:     10 * time.Millisecond,
		maxProbeInterval:  40 * time.Millisecond,
		probeRPCTimeout:   2 * time.Second,
		minRecoveryProbes: 3,
		isDirectPathPeer:  func(*peer.Peer) bool { return true },
	}
	t.Cleanup(func() { defaultDirectPathRecoveryConfig = oldCfg })

	for _, dynamic := range []bool{false, true} {
		t.Run(fmt.Sprintf("dynamic=%v", dynamic), func(t *testing.T) {
			enableDirectPathForTest(t)
			t.Setenv(directPathFallbackRecoveryEnv, "true")

			reader := sdkmetric.NewManualReader()
			mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
			t.Cleanup(func() { mp.Shutdown(context.Background()) })
			defaultDirectPathRecoveryConfig.meterProvider = mp
			t.Cleanup(func() { defaultDirectPathRecoveryConfig.meterProvider = nil })

			paths := newSharedBackendPaths(t)
			addSelect1Result(paths.backend)
			cfg := ClientConfig{
				NumChannels: 2,
			}
			if dynamic {
				dcpCfg := dcpFallbackTestConfig()
				dcpCfg.DCPInitialChannels = 2
				dcpCfg.DCPMinChannels = 2
				dcpCfg.DCPMaxChannels = 3
				cfg.DynamicChannelPoolConfig = dcpCfg
			}
			client := newDirectPathFallbackTestClient(t, cfg, paths.opts...)
			p := client.sc.dynamicPool
			f := poolFallback(p)

			// Healthy DirectPath baseline: both unary and streaming hit DirectPath.
			queryFooFromBar(t, client)
			if _, err := client.ReadWriteTransaction(context.Background(), func(ctx context.Context, tx *ReadWriteTransaction) error {
				_, err := tx.Update(ctx, NewStatement(UpdateBarSetFoo))
				return err
			}); err != nil {
				t.Fatalf("baseline ReadWriteTransaction failed: %v", err)
			}
			if paths.direct.count(executeStreamingSQLMethod) == 0 || paths.cloud.count(executeStreamingSQLMethod) != 0 {
				t.Fatalf("baseline routing mismatch: direct=%d cloud=%d", paths.direct.count(executeStreamingSQLMethod), paths.cloud.count(executeStreamingSQLMethod))
			}

			// Inject a real DirectPath outage (unary + streaming + GetSession probes).
			paths.direct.setOutage(status.Error(codes.Unavailable, "directpath outage"))
			waitFor(t, func() error {
				if f.current().fallback {
					return nil
				}
				// Trigger failing DirectPath RPCs so the evaluation window trips naturally.
				ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
				defer cancel()
				iter := client.Single().Query(ctx, NewStatement(SelectFooFromBar))
				_, _ = iter.Next()
				iter.Stop()
				return errors.New("waiting for natural fallback")
			})

			// Traffic must now shift to CloudPath for both streaming and unary RPCs.
			cloudStreamBefore := paths.cloud.count(executeStreamingSQLMethod)
			cloudUnaryBefore := paths.cloud.count(executeSQLMethod)
			queryFooFromBar(t, client)
			if _, err := client.ReadWriteTransaction(context.Background(), func(ctx context.Context, tx *ReadWriteTransaction) error {
				_, err := tx.Update(ctx, NewStatement(UpdateBarSetFoo))
				return err
			}); err != nil {
				t.Fatalf("fallback ReadWriteTransaction failed: %v", err)
			}
			if paths.cloud.count(executeStreamingSQLMethod) <= cloudStreamBefore || paths.cloud.count(executeSQLMethod) <= cloudUnaryBefore {
				t.Fatalf("traffic did not shift to CloudPath: stream=%d->%d unary=%d->%d",
					cloudStreamBefore, paths.cloud.count(executeStreamingSQLMethod),
					cloudUnaryBefore, paths.cloud.count(executeSQLMethod))
			}

			// For DCP, scale up during fallback and verify the new slot dials CloudPath.
			if dynamic {
				cloudDialsBefore := paths.cloudDials.Load()
				addPrimedDCPEntry(t, client)
				if p.Num() != 3 || paths.cloudDials.Load() <= cloudDialsBefore {
					t.Fatalf("DCP scale-up during fallback: num=%d cloudDials=%d->%d", p.Num(), cloudDialsBefore, paths.cloudDials.Load())
				}
			}

			// Heal DirectPath while concurrent transactions run across canary verification and slot recovery.
			// Stop with an atomic flag (not context cancel) so every in-flight RPC finishes on the mock
			// server before taking post-recovery RPC snapshots.
			var loadWG sync.WaitGroup
			var stopLoad atomic.Bool
			var loadErr atomic.Pointer[error]
			defer func() {
				stopLoad.Store(true)
				loadWG.Wait()
			}()
			for range 4 {
				loadWG.Add(1)
				go func() {
					defer loadWG.Done()
					for !stopLoad.Load() {
						if _, err := client.ReadWriteTransaction(context.Background(), func(ctx context.Context, tx *ReadWriteTransaction) error {
							_, err := tx.Update(ctx, NewStatement(UpdateBarSetFoo))
							return err
						}); err != nil {
							loadErr.CompareAndSwap(nil, &err)
							return
						}
					}
				}()
			}

			paths.direct.setOutage(nil)
			waitFor(t, func() error {
				if f.current().fallback || f.isInCanary(f.current()) {
					return errors.New("waiting for canary verification")
				}
				for _, e := range p.GetEntries() {
					if e.Pool.(*channelSlot).isInFallback() {
						return fmt.Errorf("entry %d still in fallback", e.ID)
					}
				}
				return nil
			})
			stopLoad.Store(true)
			loadWG.Wait()
			if errPtr := loadErr.Load(); errPtr != nil {
				t.Fatalf("concurrent transaction failed during recovery: %v", *errPtr)
			}

			// Post-recovery traffic (both unary and streaming) must return to DirectPath
			// and preserve transaction channel affinity with non-zero channel IDs.
			directStreamBefore := paths.direct.count(executeStreamingSQLMethod)
			directRecBefore := len(paths.direct.recorded())
			cloudStreamAfter := paths.cloud.count(executeStreamingSQLMethod)
			cloudRecBefore := len(paths.cloud.recorded())
			queryFooFromBar(t, client)
			if _, err := client.ReadWriteTransaction(context.Background(), func(ctx context.Context, tx *ReadWriteTransaction) error {
				if _, err := tx.Update(ctx, NewStatement(UpdateBarSetFoo)); err != nil {
					return err
				}
				_, err := tx.Update(ctx, NewStatement(UpdateBarSetFoo))
				return err
			}); err != nil {
				t.Fatalf("post-recovery ReadWriteTransaction failed: %v", err)
			}
			if paths.direct.count(executeStreamingSQLMethod) <= directStreamBefore {
				t.Fatalf("post-recovery streaming query did not return to DirectPath")
			}
			if paths.cloud.count(executeStreamingSQLMethod) != cloudStreamAfter || len(paths.cloud.recorded()) != cloudRecBefore {
				t.Fatalf("post-recovery traffic leaked to CloudPath")
			}
			var txRPCs []frontDoorRPC
			for _, rpc := range paths.direct.recorded()[directRecBefore:] {
				if rpc.method == executeSQLMethod || rpc.method == commitMethod {
					txRPCs = append(txRPCs, rpc)
				}
			}
			if len(txRPCs) != 3 || txRPCs[0].channelID == 0 {
				t.Fatalf("post-recovery DirectPath tx RPCs = %+v, want 3 RPCs with non-zero channelID", txRPCs)
			}
			for _, rpc := range txRPCs[1:] {
				if rpc.channelID != txRPCs[0].channelID {
					t.Fatalf("post-recovery transaction hopped channels: %s used %d, want %d", rpc.method, rpc.channelID, txRPCs[0].channelID)
				}
			}

			// Verify GetSession probes reached the mock DirectPath server with expected headers.
			sid, _ := f.probeSession.Load().(string)
			var probeRPC *frontDoorRPC
			for _, rpc := range paths.direct.recorded() {
				if rpc.method == getSessionMethod {
					r := rpc
					probeRPC = &r
					break
				}
			}
			if probeRPC == nil {
				t.Fatal("expected GetSession recovery probes to reach DirectPath server")
			}
			if got := probeRPC.md.Get(resourcePrefixHeader); len(got) != 1 || got[0] != recoveryTestDB {
				t.Fatalf("server probe %s = %v, want [%s]", resourcePrefixHeader, got, recoveryTestDB)
			}
			if got := probeRPC.md.Get(routeToLeaderHeader); len(got) != 1 || got[0] != "true" {
				t.Fatalf("server probe %s = %v, want [true]", routeToLeaderHeader, got)
			}
			if got := probeRPC.md.Get("x-goog-request-params"); len(got) != 1 || got[0] != "name="+url.QueryEscape(sid) {
				t.Fatalf("server probe x-goog-request-params = %v, want [name=%s]", got, url.QueryEscape(sid))
			}

			// Run a second outage -> fallback -> recovery cycle end-to-end.
			paths.direct.setOutage(status.Error(codes.Unavailable, "directpath outage 2"))
			waitFor(t, func() error {
				if f.current().fallback {
					return nil
				}
				ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
				defer cancel()
				iter := client.Single().Query(ctx, NewStatement(SelectFooFromBar))
				_, _ = iter.Next()
				iter.Stop()
				return errors.New("waiting for second fallback")
			})
			paths.direct.setOutage(nil)
			waitFor(t, func() error {
				queryFooFromBar(t, client)
				if f.current().fallback || f.isInCanary(f.current()) {
					return errors.New("waiting for second canary verification")
				}
				for _, e := range p.GetEntries() {
					if e.Pool.(*channelSlot).isInFallback() {
						return fmt.Errorf("entry %d still in fallback after second cycle", e.ID)
					}
				}
				return nil
			})

			// Verify E2E eef.fallback_count metrics recorded both primary->fallback and fallback->primary cycles.
			var rm metricdata.ResourceMetrics
			if err := reader.Collect(context.Background(), &rm); err != nil {
				t.Fatalf("Collect() failed: %v", err)
			}
			if got := fallbackCountValue(rm, directPathFallbackPrimaryChannelName, directPathFallbackFallbackChannelName); got != 2 {
				t.Fatalf("eef.fallback_count primary->fallback = %d, want 2", got)
			}
			if got := fallbackCountValue(rm, directPathFallbackFallbackChannelName, directPathFallbackPrimaryChannelName); got != 2 {
				t.Fatalf("eef.fallback_count fallback->primary = %d, want 2", got)
			}
		})
	}
}

func TestDirectPathFallbackRecoveryBackoffAndEdgeCases(t *testing.T) {
	skipDialectRerun(t)

	t.Run("default threshold recovers on 10th consecutive probe", func(t *testing.T) {
		if defaultDirectPathRecoveryConfig.minRecoveryProbes != 10 {
			t.Fatalf("minRecoveryProbes = %d, want 10", defaultDirectPathRecoveryConfig.minRecoveryProbes)
		}
		setRecoveryTestPeerCheck(t, func(*peer.Peer) bool { return true })
		f := newTestRecoveryFallback(t, nil, nil, time.Hour, 10)
		_, slot := newStubSlot(t, f)
		forceDirectPathFallback(t, f)

		for range 9 {
			slot.probeOnce(context.Background())
		}
		if !slot.isInFallback() {
			t.Fatal("recovered before 10th probe")
		}
		slot.probeOnce(context.Background())
		if slot.isInFallback() {
			t.Fatal("did not recover on 10th probe")
		}
	})

	t.Run("exponential backoff on failures and NOT_DIRECTPATH, skipped on no-session, reset on success", func(t *testing.T) {
		var altsOK atomic.Bool
		setRecoveryTestPeerCheck(t, func(*peer.Peer) bool { return altsOK.Load() })
		f := newDirectPathFallback(nil, log.New(io.Discard, "", 0), nil, time.Hour, directPathFallbackRecoveryConfig{
			probeMD:           newDirectPathProbeMetadata(recoveryTestDB, false),
			enabled:           true,
			probeInterval:     20 * time.Millisecond,
			maxProbeInterval:  80 * time.Millisecond,
			probeRPCTimeout:   time.Second,
			minRecoveryProbes: 2,
			isDirectPathPeer:  func(*peer.Peer) bool { return altsOK.Load() },
		})
		t.Cleanup(f.close)
		direct, slot := newStubSlot(t, f)

		var timesMu sync.Mutex
		var probeTimes []time.Time
		direct.setInvoke(func(context.Context, string) error {
			timesMu.Lock()
			probeTimes = append(probeTimes, time.Now())
			timesMu.Unlock()
			return nil // fails ALTS check -> NOT_DIRECTPATH
		})

		forceDirectPathFallback(t, f)
		// Before a multiplexed session is available, probes return probeOutcomeNoSession
		// and do not back off.
		if outcome := slot.probeOnce(context.Background()); outcome != probeOutcomeNoSession {
			t.Fatalf("probeOnce without session = %v, want probeOutcomeNoSession", outcome)
		}
		f.setProbeSession(recoveryTestSess)

		waitFor(t, func() error {
			timesMu.Lock()
			n := len(probeTimes)
			timesMu.Unlock()
			if n < 4 {
				return errors.New("waiting for backed-off probes")
			}
			return nil
		})
		timesMu.Lock()
		totalSpan := probeTimes[3].Sub(probeTimes[0])
		timesMu.Unlock()
		// 3 gaps with exponential backoff (40ms + 80ms + 80ms = 200ms) vs 60ms without backoff.
		if totalSpan < 140*time.Millisecond {
			t.Fatalf("total span across 4 backed-off probes = %v, want >= 140ms", totalSpan)
		}

		// Once ALTS succeeds, backoff resets and slot recovers.
		altsOK.Store(true)
		waitFor(t, func() error {
			if slot.isInFallback() {
				return errors.New("waiting for recovery after ALTS heals")
			}
			return nil
		})
	})

	t.Run("multiplexed session refresh recovers after NotFound", func(t *testing.T) {
		setRecoveryTestPeerCheck(t, func(*peer.Peer) bool { return true })
		f := newTestRecoveryFallback(t, nil, nil, time.Hour, 2)
		direct, slot := newStubSlot(t, f)
		newSess := recoveryTestDB + "/sessions/s2"
		direct.setInvoke(func(ctx context.Context, _ string) error {
			md, _ := metadata.FromOutgoingContext(ctx)
			if vals := md.Get("x-goog-request-params"); len(vals) == 1 && vals[0] == "name="+url.QueryEscape(newSess) {
				return nil
			}
			return status.Error(codes.NotFound, "session expired")
		})

		forceDirectPathFallback(t, f)
		slot.probeOnce(context.Background())
		if !slot.isInFallback() {
			t.Fatal("slot recovered while session returned NotFound")
		}
		f.setProbeSession(newSess)
		slot.probeOnce(context.Background())
		slot.probeOnce(context.Background())
		if slot.isInFallback() {
			t.Fatal("slot did not recover after multiplexed session refresh")
		}
	})

	t.Run("dialWithBoundCtx closes conn if fallback ctx is canceled concurrently", func(t *testing.T) {
		f := newTestRecoveryFallback(t, nil, nil, time.Hour, 2)
		dialed := &closeCountingPool{}
		f.close()
		conn, err := f.dialWithBoundCtx(context.Background(), time.Second, func(context.Context) (gtransport.ConnPool, error) {
			return dialed, nil
		}, errors.New("timeout"))
		if conn != nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("dialWithBoundCtx after f.close = (%v, %v), want (nil, context.Canceled)", conn, err)
		}
		if dialed.closes.Load() != 1 {
			t.Fatalf("dialed conn closes = %d, want 1", dialed.closes.Load())
		}
	})

	t.Run("route returns explicit error when both direct and fallback are nil", func(t *testing.T) {
		slot := newChannelSlot(nil, nil)
		_, _, _, err := slot.route(context.Background())
		if !errors.Is(err, errChannelSlotNoConn) {
			t.Fatalf("route() err = %v, want %v", err, errChannelSlotNoConn)
		}
	})

	t.Run("non-positive period and probeInterval exit cleanly without spinning", func(t *testing.T) {
		f := newDirectPathFallback(nil, log.New(io.Discard, "", 0), nil, 0, directPathFallbackRecoveryConfig{
			enabled:       true,
			probeInterval: 0,
		})
		t.Cleanup(f.close)
		_, slot := newStubSlot(t, f)
		forceDirectPathFallback(t, f)
		waitFor(t, func() error {
			if hasProbeLoop(slot) {
				return errors.New("probeLoop still running with zero interval")
			}
			return nil
		})
	})

	t.Run("probeRPCTimeout cancels hung GetSession probe", func(t *testing.T) {
		setRecoveryTestPeerCheck(t, func(*peer.Peer) bool { return true })
		f := newDirectPathFallback(nil, log.New(io.Discard, "", 0), nil, time.Hour, directPathFallbackRecoveryConfig{
			enabled:           true,
			probeInterval:     time.Hour,
			probeRPCTimeout:   30 * time.Millisecond,
			minRecoveryProbes: 1,
			isDirectPathPeer:  func(*peer.Peer) bool { return true },
		})
		t.Cleanup(f.close)
		f.setProbeSession(recoveryTestSess)
		direct, slot := newStubSlot(t, f)
		direct.setInvoke(func(ctx context.Context, _ string) error {
			<-ctx.Done()
			return status.FromContextError(ctx.Err()).Err()
		})
		forceDirectPathFallback(t, f)
		outcome := slot.probeOnce(context.Background())
		if outcome != probeOutcomeFailure || !slot.isInFallback() {
			t.Fatalf("timed-out probe outcome = %v, inFallback=%v; want failure, true", outcome, slot.isInFallback())
		}
	})

	t.Run("post-recovery registration of CloudPath-only slot still probes and recovers", func(t *testing.T) {
		setRecoveryTestPeerCheck(t, func(*peer.Peer) bool { return true })
		cloud := newStubPool()
		f := newTestRecoveryFallback(t, nil, stubCloudDial(cloud), time.Hour, 2)
		_, slot1 := newStubSlot(t, f)
		forceDirectPathFallback(t, f)
		slot1.probeOnce(context.Background())
		slot1.probeOnce(context.Background())
		stubInvoke(t, slot1) // canary verified -> direct (gen 3)

		// CloudPath-only slot registers after canary->direct already completed.
		lateDirect := newStubPool()
		lateSlot := newCloudPathSlot(cloud, f, func(context.Context) (gtransport.ConnPool, error) {
			return lateDirect, nil
		}, 2)
		t.Cleanup(func() { lateSlot.Close() })
		if !lateSlot.isInFallback() {
			t.Fatal("late CloudPath-only slot should start in fallback")
		}
		lateSlot.probeOnce(context.Background())
		lateSlot.probeOnce(context.Background())
		if lateSlot.isInFallback() {
			t.Fatal("late CloudPath-only slot did not recover")
		}
	})

	t.Run("stale directGen stays on CloudPath across newer canary and direct generations", func(t *testing.T) {
		setRecoveryTestPeerCheck(t, func(*peer.Peer) bool { return true })
		cloud := newStubPool()
		f := newTestRecoveryFallback(t, nil, stubCloudDial(cloud), time.Hour, 1)
		_, slot1 := newStubSlot(t, f)
		_, slot2 := newStubSlot(t, f)

		forceDirectPathFallback(t, f)
		slot1.probeOnce(context.Background()) // gen 3 canary
		// Simulate stale directGen from gen 1 on slot2: must still route over CloudPath.
		slot2.directGen.Store(1)
		if !slot2.isInFallback() {
			t.Fatal("slot2 with stale directGen=1 routed to DirectPath in gen 3")
		}
		// Stale fallbackGen during non-fallback window must be rejected.
		if allowed, reset, gen := f.tryRecoverSlot(slot2, 1); allowed || reset || gen != 0 {
			t.Fatalf("tryRecoverSlot with stale fallbackGen = (%v, %v, %d), want (false, false, 0)", allowed, reset, gen)
		}
	})

	t.Run("dialWithBoundCtx closes conn on timeout and caller cancellation", func(t *testing.T) {
		f := newTestRecoveryFallback(t, nil, nil, time.Hour, 1)
		timeoutErr := errors.New("dial timeout")

		dialed1 := &closeCountingPool{}
		conn, err := f.dialWithBoundCtx(context.Background(), 5*time.Millisecond, func(ctx context.Context) (gtransport.ConnPool, error) {
			<-ctx.Done()
			return dialed1, nil
		}, timeoutErr)
		if conn != nil || !errors.Is(err, timeoutErr) || dialed1.closes.Load() != 1 {
			t.Fatalf("timeout case: conn=%v err=%v closes=%d", conn, err, dialed1.closes.Load())
		}

		callerCtx, cancel := context.WithCancel(context.Background())
		cancel()
		dialed2 := &closeCountingPool{}
		conn, err = f.dialWithBoundCtx(callerCtx, time.Second, func(context.Context) (gtransport.ConnPool, error) {
			return dialed2, nil
		}, timeoutErr)
		if conn != nil || !errors.Is(err, context.Canceled) || dialed2.closes.Load() != 1 {
			t.Fatalf("caller cancel case: conn=%v err=%v closes=%d", conn, err, dialed2.closes.Load())
		}
	})

	t.Run("directConnForProbe closes dialed conn when slot drains or already has direct conn", func(t *testing.T) {
		f := newTestRecoveryFallback(t, nil, nil, time.Hour, 1)
		dialed := &closeCountingPool{}
		slot := newCloudPathSlot(newStubPool(), f, func(context.Context) (gtransport.ConnPool, error) {
			return dialed, nil
		}, 1)
		t.Cleanup(func() { slot.Close() })

		slot.beginDrain()
		if conn, err := slot.directConnForProbe(context.Background()); conn != nil || !errors.Is(err, errChannelSlotClosed) || dialed.closes.Load() != 1 {
			t.Fatalf("draining directConnForProbe = (%v, %v), closes=%d", conn, err, dialed.closes.Load())
		}

		existing := newStubPool()
		dialed2 := &closeCountingPool{}
		var slot2 *channelSlot
		slot2 = newCloudPathSlot(newStubPool(), f, func(context.Context) (gtransport.ConnPool, error) {
			slot2.direct.Store(&slotConn{existing})
			return dialed2, nil
		}, 1)
		t.Cleanup(func() { slot2.Close() })
		if conn, err := slot2.directConnForProbe(context.Background()); err != nil || conn != existing || dialed2.closes.Load() != 1 {
			t.Fatalf("existing-conn race = (%v, %v), closes=%d", conn, err, dialed2.closes.Load())
		}
	})

	t.Run("DCP RemoveEntries drains unverified canary and immediately promotes remaining slot", func(t *testing.T) {
		enableDirectPathForTest(t)
		t.Setenv(directPathFallbackRecoveryEnv, "true")

		oldCfg := defaultDirectPathRecoveryConfig
		defaultDirectPathRecoveryConfig = directPathFallbackRecoveryConfig{
			probeInterval:     time.Hour,
			probeRPCTimeout:   2 * time.Second,
			minRecoveryProbes: 1,
			isDirectPathPeer:  func(*peer.Peer) bool { return true },
		}
		t.Cleanup(func() { defaultDirectPathRecoveryConfig = oldCfg })

		paths := newSharedBackendPaths(t)
		dcpCfg := dcpFallbackTestConfig()
		dcpCfg.DCPInitialChannels = 2
		dcpCfg.DCPMinChannels = 1
		dcpCfg.DCPMaxChannels = 2
		dcpCfg.DCPDrainIdleGrace = time.Hour
		client := newDirectPathFallbackTestClient(t, ClientConfig{DynamicChannelPoolConfig: dcpCfg}, paths.opts...)
		p := dynamicPoolOf(t, client)
		f := poolFallback(p)
		entries := p.GetEntries()
		slot1 := entries[0].Pool.(*channelSlot)
		slot2 := entries[1].Pool.(*channelSlot)

		forceDirectPathFallback(t, f)
		// Put slot1 into unverified canary and keep load on slot2 so RemoveEntries drains slot1.
		slot1.probeOnce(context.Background())
		if !f.isInCanary(f.current()) || slot1.isInFallback() || !slot2.isInFallback() {
			t.Fatalf("expected slot1 as unverified canary: canary=%v slot1=%v slot2=%v", f.isInCanary(f.current()), slot1.isInFallback(), slot2.isInFallback())
		}
		entries[1].UnaryLoad.Add(1)
		p.RemoveEntries(1)
		entries[1].UnaryLoad.Add(-1)

		// slot1 is draining (1h idle grace) so Close has not run, but OnEntryDrain
		// released canary ownership immediately.
		slot2.probeOnce(context.Background())
		if slot2.isInFallback() {
			t.Fatal("slot2 was not promoted after DCP RemoveEntries drained unverified canary")
		}
	})
}

func fallbackCountValue(rm metricdata.ResourceMetrics, from, to string) int64 {
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != metricNameEEFFallbackCount {
				continue
			}
			sum, ok := m.Data.(metricdata.Sum[int64])
			if !ok {
				continue
			}
			for _, dp := range sum.DataPoints {
				fVal, _ := dp.Attributes.Value(attribute.Key(metricLabelKeyFromChannelName))
				tVal, _ := dp.Attributes.Value(attribute.Key(metricLabelKeyToChannelName))
				if fVal.AsString() == from && tVal.AsString() == to {
					return dp.Value
				}
			}
		}
	}
	return 0
}
