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

// ReceivedPartialResultSet is a PartialResultSet received from a stream.
// It is normally *sppb.PartialResultSet, or a vtprotobuf-backed wrapper when
// built with the spanner_vtproto build tag.
type ReceivedPartialResultSet interface {
	GetResumeToken() []byte
	GetLast() bool
}

// PartialResultQueue implements a FIFO ring buffer of received partial results.
// The zero value is an empty queue ready to use.
type PartialResultQueue struct {
	q     []ReceivedPartialResultSet
	first int
	last  int
	n     int
}

// Empty reports whether q contains no items.
func (q *PartialResultQueue) Empty() bool {
	return q.n == 0
}

// Len returns the number of queued items.
func (q *PartialResultQueue) Len() int {
	return q.n
}

// PeekLast returns the most recently pushed item and true, or (nil, false) if q is empty.
func (q *PartialResultQueue) PeekLast() (ReceivedPartialResultSet, bool) {
	if q.Empty() {
		return nil, false
	}
	return q.q[(q.last+cap(q.q)-1)%cap(q.q)], true
}

// Push appends r to the tail of q.
func (q *PartialResultQueue) Push(r ReceivedPartialResultSet) {
	if q.q == nil {
		q.q = make([]ReceivedPartialResultSet, 8 /* arbitrary */)
	}
	if q.n == cap(q.q) {
		buf := make([]ReceivedPartialResultSet, cap(q.q)*2)
		for i := 0; i < q.n; i++ {
			buf[i] = q.q[(q.first+i)%cap(q.q)]
		}
		q.q = buf
		q.first = 0
		q.last = q.n
	}
	q.q[q.last] = r
	q.last = (q.last + 1) % cap(q.q)
	q.n++
}

// Pop removes and returns the head item of q, or nil if q is empty.
func (q *PartialResultQueue) Pop() ReceivedPartialResultSet {
	if q.n == 0 {
		return nil
	}
	r := q.q[q.first]
	q.q[q.first] = nil
	q.first = (q.first + 1) % cap(q.q)
	q.n--
	return r
}

// Clear empties q, calling release (when non-nil) on each discarded item.
func (q *PartialResultQueue) Clear(release func(ReceivedPartialResultSet)) {
	for !q.Empty() {
		item := q.Pop()
		if release != nil {
			release(item)
		}
	}
	*q = PartialResultQueue{}
}

// Dump returns all queued items in FIFO order without removing them.
func (q *PartialResultQueue) Dump() []ReceivedPartialResultSet {
	if q.n == 0 {
		return nil
	}
	dq := make([]ReceivedPartialResultSet, 0, q.n)
	for i := q.first; len(dq) < q.n; i = (i + 1) % cap(q.q) {
		dq = append(dq, q.q[i])
	}
	return dq
}
