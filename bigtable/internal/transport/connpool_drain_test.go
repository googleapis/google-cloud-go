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
		origTimeout := maxDrainingTimeout
		maxDrainingTimeout = 50 * time.Millisecond
		t.Cleanup(func() { maxDrainingTimeout = origTimeout })

		conn, err := dialBigtableserver(addr)
		if err != nil {
			t.Fatalf("dialBigtableserver: %v", err)
		}
		poolCtx, poolCancel := context.WithCancel(context.Background())
		defer poolCancel()
		var buf bytes.Buffer
		pool := &BigtableChannelPool{
			poolCtx:    poolCtx,
			poolCancel: poolCancel,
			logger:     log.New(&buf, "", 0),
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
