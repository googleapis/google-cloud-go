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
	"bytes"
	"context"
	"log"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	btopt "cloud.google.com/go/bigtable/internal/option"
)

func TestWaitForDrainAndCloseDebugLog(t *testing.T) {
	if os.Getenv("CBT_ENABLE_DEBUG") != "true" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestWaitForDrainAndCloseDebugLog$")
		cmd.Env = append(os.Environ(), "CBT_ENABLE_DEBUG=true")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("subprocess failed: %v\n%s", err, out)
		}
		return
	}

	fake := &fakeService{}
	addr := setupTestServer(t, fake)

	t.Run("PoolCanceled", func(t *testing.T) {
		conn, err := dialBigtableserver(addr)
		if err != nil {
			t.Fatalf("dialBigtableserver: %v", err)
		}
		poolCtx, poolCancel := context.WithCancel(context.Background())
		var buf bytes.Buffer
		pool := &BigtableChannelPool{
			poolCtx:    poolCtx,
			poolCancel: poolCancel,
			logger:     log.New(&buf, "", 0),
		}
		entry := &connEntry{conn: conn}
		entry.unaryLoad.Store(1)

		poolCancel()
		pool.waitForDrainAndClose(entry)

		got := buf.String()
		if !strings.Contains(got, "Draining connection canceled (context canceled) with load 1. Closing.") {
			t.Errorf("debug log = %q, want canceled message", got)
		}
		if strings.Contains(got, "timed out") {
			t.Errorf("debug log = %q, must not report timeout on cancel", got)
		}
	})

	t.Run("DrainTimedOut", func(t *testing.T) {
		conn, err := dialBigtableserver(addr)
		if err != nil {
			t.Fatalf("dialBigtableserver: %v", err)
		}
		poolCtx, poolCancel := context.WithCancel(context.Background())
		defer poolCancel()
		var buf bytes.Buffer
		pool := &BigtableChannelPool{
			poolCtx:      poolCtx,
			poolCancel:   poolCancel,
			logger:       log.New(&buf, "", 0),
			drainTimeout: 50 * time.Millisecond,
		}
		entry := &connEntry{conn: conn}
		entry.unaryLoad.Store(1)

		pool.waitForDrainAndClose(entry)

		got := buf.String()
		if !strings.Contains(got, "Draining connection timed out after 50ms with load 1. Force closing.") {
			t.Errorf("debug log = %q, want timeout message", got)
		}
		if strings.Contains(got, "canceled") {
			t.Errorf("debug log = %q, must not report canceled on timeout", got)
		}
	})
}

func TestWithDrainWaitUntilIdle(t *testing.T) {
	fake := &fakeService{}
	addr := setupTestServer(t, fake)
	dial := func() (*BigtableConn, error) { return dialBigtableserver(addr) }

	t.Run("WaitsPastDrainTimeoutThenClosesWhenIdle", func(t *testing.T) {
		pool, err := NewBigtableChannelPool(
			context.Background(),
			2,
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

		// Configure a very short drainTimeout; WithDrainWaitUntilIdle must ignore it.
		pool.drainTimeout = 50 * time.Millisecond

		conns := pool.getConns()
		drainingConn := conns[0]
		keepConn := conns[1]
		drainingConn.streamingLoad.Store(1)
		keepConn.streamingLoad.Store(2)
		defer keepConn.streamingLoad.Store(0)

		if !pool.removeLeastStreamedConnections(1, 1, 1) {
			t.Fatal("removeLeastStreamedConnections returned false, want true")
		}
		if !drainingConn.isDraining() {
			t.Fatal("expected least-streamed connection to be marked draining")
		}

		// Wait well past drainTimeout while streamingLoad > 0: connection must stay open.
		time.Sleep(200 * time.Millisecond)
		if isConnClosed(drainingConn.conn.ClientConn) {
			t.Fatal("draining connection was force-closed after drainTimeout despite WithDrainWaitUntilIdle and live stream")
		}
		if got := pool.DrainingCount(); got != 1 {
			t.Fatalf("DrainingCount while stream live = %d, want 1", got)
		}

		// Once streamingLoad hits 0, waitForDrainAndClose must close and deregister promptly.
		drainingConn.streamingLoad.Store(0)
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if isConnClosed(drainingConn.conn.ClientConn) && pool.DrainingCount() == 0 {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("draining connection did not close after idle: closed=%v drainingCount=%d",
			isConnClosed(drainingConn.conn.ClientConn), pool.DrainingCount())
	})

	t.Run("ClosesPromptlyOnPoolClose", func(t *testing.T) {
		pool, err := NewBigtableChannelPool(
			context.Background(),
			2,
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
		pool.drainTimeout = 50 * time.Millisecond

		conns := pool.getConns()
		drainingConn := conns[0]
		keepConn := conns[1]
		drainingConn.streamingLoad.Store(1)
		keepConn.streamingLoad.Store(2)

		if !pool.removeLeastStreamedConnections(1, 1, 1) {
			t.Fatal("removeLeastStreamedConnections returned false, want true")
		}

		time.Sleep(100 * time.Millisecond)
		if isConnClosed(drainingConn.conn.ClientConn) {
			t.Fatal("draining connection closed before pool.Close()")
		}

		if err := pool.Close(); err != nil {
			t.Fatalf("pool.Close: %v", err)
		}

		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if isConnClosed(drainingConn.conn.ClientConn) {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("draining connection did not close promptly on pool.Close()")
	})
}
