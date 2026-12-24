// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package accelerator

import (
	"strings"
	"sync/atomic"
	"time"

	"cloud.google.com/go/bigtable/internal/session"
)

// Idle eviction of lazily dialed clients.
//
// A daemon with no pinned project or instance dials one client per (project,
// instance, appProfile) its callers name. Without eviction a long-lived daemon
// keeps every client it ever dialed. Channel and classicFallback each run a
// sweeper that closes clients unused for clientIdleTTL; the next RPC for that
// key dials a new one. A client pinned at construction is never tracked, so it
// is never evicted.

// Vars (not consts) so tests can shorten them. Both match the TableCache
// defaults, so a client and its table handles age out together.
var (
	clientIdleTTL       = session.DefaultTableCacheTTL
	clientSweepInterval = session.DefaultTableCacheSweepInterval
)

// idleTracker records when each lazily dialed client was last used. It has no
// lock of its own: the owner's mutex guards the map. touch needs at least the
// read lock; track, forget and takeIdle need the write lock. Because touch runs
// under the read lock and takeIdle under the write lock, a client handed to a
// caller is never evicted in the same instant.
type idleTracker struct {
	now      func() time.Time // nil means time.Now; tests inject a fake clock
	lastUsed map[clientKey]*atomic.Int64
}

func (t *idleTracker) nowNano() int64 {
	if t.now != nil {
		return t.now().UnixNano()
	}
	return time.Now().UnixNano()
}

// track starts tracking key as just used.
func (t *idleTracker) track(key clientKey) {
	if t.lastUsed == nil {
		t.lastUsed = make(map[clientKey]*atomic.Int64)
	}
	last := &atomic.Int64{}
	last.Store(t.nowNano())
	t.lastUsed[key] = last
}

// touch marks key as just used. Untracked keys (pinned clients) are ignored.
func (t *idleTracker) touch(key clientKey) {
	if last := t.lastUsed[key]; last != nil {
		last.Store(t.nowNano())
	}
}

// forget stops tracking key.
func (t *idleTracker) forget(key clientKey) {
	delete(t.lastUsed, key)
}

// takeIdle stops tracking and returns every key unused for longer than ttl.
func (t *idleTracker) takeIdle(ttl time.Duration) []clientKey {
	cutoff := t.nowNano() - ttl.Nanoseconds()
	var idle []clientKey
	for key, last := range t.lastUsed {
		if last.Load() < cutoff {
			idle = append(idle, key)
			delete(t.lastUsed, key)
		}
	}
	return idle
}

// tableKeyMatcher matches the table-cache keys that belong to key. Cache keys
// are the full V2 resource name, plus "\x00<appProfile>" when one is set.
func tableKeyMatcher(key clientKey) func(string) bool {
	prefix := "projects/" + key.project + "/instances/" + key.instance + "/"
	return func(k string) bool {
		if !strings.HasPrefix(k, prefix) {
			return false
		}
		_, ap, _ := strings.Cut(k, "\x00")
		return ap == key.appProfile
	}
}

// runSweeper calls sweep every interval until stop is closed.
func runSweeper(interval time.Duration, stop <-chan struct{}, sweep func()) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			sweep()
		}
	}
}
