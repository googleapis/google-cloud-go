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
	"context"
	"testing"
	"time"

	"cloud.google.com/go/bigtable"
	v2pb "cloud.google.com/go/bigtable/apiv2/bigtablepb"
	"cloud.google.com/go/bigtable/internal/accelerator/adapters"
	"cloud.google.com/go/bigtable/internal/session"
	"google.golang.org/api/option"
)

func TestIdleTracker(t *testing.T) {
	now := time.Unix(1000, 0)
	tr := idleTracker{now: func() time.Time { return now }}
	a := clientKey{project: "p", instance: "a"}
	b := clientKey{project: "p", instance: "b"}

	tr.touch(a) // untracked: ignored, and must not start tracking
	if got := tr.takeIdle(0); len(got) != 0 {
		t.Fatalf("takeIdle on empty tracker = %v; want none", got)
	}

	tr.track(a)
	tr.track(b)
	now = now.Add(30 * time.Minute)
	tr.touch(b)
	now = now.Add(31 * time.Minute)

	got := tr.takeIdle(time.Hour)
	if len(got) != 1 || got[0] != a {
		t.Fatalf("takeIdle = %v; want [%v]", got, a)
	}
	if got := tr.takeIdle(time.Hour); len(got) != 0 {
		t.Errorf("second takeIdle = %v; want none (a is no longer tracked)", got)
	}
	tr.forget(b)
	now = now.Add(2 * time.Hour)
	if got := tr.takeIdle(time.Hour); len(got) != 0 {
		t.Errorf("takeIdle after forget = %v; want none", got)
	}
}

// An idle client and its table handles are closed, a recently used one is
// kept, and the next RPC for the evicted key dials a new client.
func TestChannel_EvictIdleClients(t *testing.T) {
	orig := newSessionClient
	dialed := make(map[string][]*mockSessionClient)
	tableCloses := make(map[string]int)
	newSessionClient = func(_ context.Context, project, _, _, _ string, _ ...option.ClientOption) (session.Client, error) {
		sc := &mockSessionClient{table: &mockSessionTableAPI{
			closeFn: func() error { tableCloses[project]++; return nil },
		}}
		dialed[project] = append(dialed[project], sc)
		return sc, nil
	}
	t.Cleanup(func() { newSessionClient = orig })

	ch, err := NewChannel(context.Background(), "", "", "", "")
	if err != nil {
		t.Fatalf("NewChannel: %v", err)
	}
	t.Cleanup(func() { _ = ch.Close() })
	now := time.Unix(1000, 0)
	ch.mu.Lock()
	ch.idle.now = func() time.Time { return now }
	ch.mu.Unlock()

	invoke := func(project string) {
		t.Helper()
		req := &v2pb.MutateRowRequest{TableName: "projects/" + project + "/instances/i/tables/t", RowKey: []byte("k")}
		if err := ch.Invoke(context.Background(), v2pb.Bigtable_MutateRow_FullMethodName, req, &v2pb.MutateRowResponse{}); err != nil {
			t.Fatalf("MutateRow(%s): %v", project, err)
		}
	}
	invoke("p1")
	invoke("p2")
	now = now.Add(30 * time.Minute)
	invoke("p2")
	now = now.Add(31 * time.Minute)

	ch.evictIdleClients(time.Hour)

	if got := dialed["p1"][0].closeCalled; got != 1 {
		t.Errorf("idle p1 client closeCalled = %d; want 1", got)
	}
	if got := tableCloses["p1"]; got != 1 {
		t.Errorf("idle p1 table handle closes = %d; want 1", got)
	}
	if got := dialed["p2"][0].closeCalled; got != 0 {
		t.Errorf("active p2 client closeCalled = %d; want 0", got)
	}
	if got := tableCloses["p2"]; got != 0 {
		t.Errorf("active p2 table handle closes = %d; want 0", got)
	}

	invoke("p1")
	if got := len(dialed["p1"]); got != 2 {
		t.Fatalf("p1 dials = %d; want 2 (redial after eviction)", got)
	}
	if got := dialed["p1"][1].newTableCalled; got != 1 {
		t.Errorf("redialed p1 client OpenTable calls = %d; want 1 (stale handle must not be reused)", got)
	}
	if got := len(dialed["p2"]); got != 1 {
		t.Errorf("p2 dials = %d; want 1", got)
	}
}

// The client pinned at construction is never evicted, however long it is idle.
func TestChannel_EvictIdleClients_KeepsPinnedClient(t *testing.T) {
	orig := newSessionClient
	sc := &mockSessionClient{table: &mockSessionTableAPI{}}
	newSessionClient = func(_ context.Context, _, _, _, _ string, _ ...option.ClientOption) (session.Client, error) {
		return sc, nil
	}
	t.Cleanup(func() { newSessionClient = orig })

	ch, err := NewChannel(context.Background(), "p", "i", "", "")
	if err != nil {
		t.Fatalf("NewChannel: %v", err)
	}
	t.Cleanup(func() { _ = ch.Close() })

	ch.evictIdleClients(-time.Hour) // negative ttl: every tracked client is idle
	if sc.closeCalled != 0 {
		t.Errorf("pinned client closeCalled = %d; want 0", sc.closeCalled)
	}
}

func TestClassicFallback_EvictIdleClients(t *testing.T) {
	orig := newClassicClient
	dialed := make(map[string][]*mockClassicClient)
	newClassicClient = func(_ context.Context, project, _ string, _ bigtable.ClientConfig, _ ...option.ClientOption) (classicClient, error) {
		mc := &mockClassicClient{table: &mockTableAPI{}}
		dialed[project] = append(dialed[project], mc)
		return mc, nil
	}
	t.Cleanup(func() { newClassicClient = orig })

	cf, err := newClassicFallback(context.Background(), "", "", "")
	if err != nil {
		t.Fatalf("newClassicFallback: %v", err)
	}
	t.Cleanup(func() { _ = cf.Close() })
	now := time.Unix(1000, 0)
	cf.mu.Lock()
	cf.idle.now = func() time.Time { return now }
	cf.mu.Unlock()

	mutate := func(project string) {
		t.Helper()
		res := adapters.Resource{Kind: adapters.ResourceTable, Name: "projects/" + project + "/instances/i/tables/t"}
		if err := cf.MutateRow(context.Background(), res, &v2pb.MutateRowRequest{RowKey: []byte("k")}); err != nil {
			t.Fatalf("MutateRow(%s): %v", project, err)
		}
	}
	mutate("p1")
	mutate("p2")
	now = now.Add(30 * time.Minute)
	mutate("p2") // served from the table cache; must still count as use
	now = now.Add(31 * time.Minute)

	cf.evictIdleClients(time.Hour)

	if got := dialed["p1"][0].closeCalled; got != 1 {
		t.Errorf("idle p1 client closeCalled = %d; want 1", got)
	}
	if got := dialed["p2"][0].closeCalled; got != 0 {
		t.Errorf("active p2 client closeCalled = %d; want 0", got)
	}
	cf.mu.RLock()
	_, p1Cached := cf.tables["projects/p1/instances/i/tables/t"]
	_, p2Cached := cf.tables["projects/p2/instances/i/tables/t"]
	cf.mu.RUnlock()
	if p1Cached || !p2Cached {
		t.Errorf("cached tables: p1=%v p2=%v; want p1 dropped and p2 kept", p1Cached, p2Cached)
	}

	mutate("p1")
	if got := len(dialed["p1"]); got != 2 {
		t.Errorf("p1 dials = %d; want 2 (redial after eviction)", got)
	}
	if got := len(dialed["p2"]); got != 1 {
		t.Errorf("p2 dials = %d; want 1", got)
	}
}
