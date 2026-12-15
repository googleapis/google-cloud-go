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

package stream

import (
	"fmt"
	"slices"
	"testing"

	sppb "cloud.google.com/go/spanner/apiv1/spannerpb"
)

func TestPartialResultQueueRingAndRelease(t *testing.T) {
	t.Parallel()

	var q PartialResultQueue
	if !q.Empty() {
		t.Fatalf("Empty() on zero queue\nGot:  false\nWant: true")
	}
	if q.Len() != 0 {
		t.Fatalf("Len() on zero queue\nGot:  %d\nWant: 0", q.Len())
	}
	if _, ok := q.PeekLast(); ok {
		t.Fatalf("PeekLast() on empty queue\nGot:  ok=true\nWant: ok=false")
	}
	if got := q.Pop(); got != nil {
		t.Fatalf("Pop() on empty queue\nGot:  %v\nWant: nil", got)
	}
	if got := q.Dump(); got != nil {
		t.Fatalf("Dump() on empty queue\nGot:  %v\nWant: nil", got)
	}

	// Push 8 items (fills initial cap=8 so q.last wraps to 0), exercise PeekLast at wrap boundary.
	for i := 0; i < 8; i++ {
		q.Push(chunkPRS(fmt.Sprintf("v%d", i), "", false))
	}
	last, ok := q.PeekLast()
	if !ok || last.(*sppb.PartialResultSet).Values[0].GetStringValue() != "v7" {
		t.Fatalf("PeekLast() at wrap boundary\nGot:  (%v, %v)\nWant: (\"v7\", true)", last, ok)
	}

	// Pop 5 items so q.first=5, then push 6 more items to wrap around and trigger doubling growth.
	for i := 0; i < 5; i++ {
		item := q.Pop()
		want := fmt.Sprintf("v%d", i)
		if got := item.(*sppb.PartialResultSet).Values[0].GetStringValue(); got != want {
			t.Fatalf("Pop()[%d] mismatch\nGot:  %q\nWant: %q", i, got, want)
		}
	}
	for i := 8; i < 14; i++ {
		q.Push(chunkPRS(fmt.Sprintf("v%d", i), "", false))
	}

	wantOrder := []string{"v5", "v6", "v7", "v8", "v9", "v10", "v11", "v12", "v13"}
	if q.Len() != len(wantOrder) {
		t.Fatalf("Len() after growth mismatch\nGot:  %d\nWant: %d", q.Len(), len(wantOrder))
	}
	dump := q.Dump()
	gotOrder := make([]string, len(dump))
	for i, item := range dump {
		gotOrder[i] = item.(*sppb.PartialResultSet).Values[0].GetStringValue()
	}
	if !slices.Equal(gotOrder, wantOrder) {
		t.Fatalf("Dump() FIFO order mismatch\nGot:  %v\nWant: %v", gotOrder, wantOrder)
	}
	if last, ok := q.PeekLast(); !ok || last.(*sppb.PartialResultSet).Values[0].GetStringValue() != "v13" {
		t.Fatalf("PeekLast() after growth\nGot:  (%v, %v)\nWant: (\"v13\", true)", last, ok)
	}

	released := 0
	q.Clear(func(ReceivedPartialResultSet) { released++ })
	if released != len(wantOrder) {
		t.Fatalf("Clear() release count mismatch\nGot:  %d\nWant: %d", released, len(wantOrder))
	}
	if !q.Empty() {
		t.Fatalf("Empty() after Clear()\nGot:  false\nWant: true")
	}
}
