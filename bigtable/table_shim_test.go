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

package bigtable

import (
	"context"
	"errors"
	"reflect"
	"testing"

	btpb "cloud.google.com/go/bigtable/apiv2/bigtablepb"
	"cloud.google.com/go/bigtable/internal/session"
	btransport "cloud.google.com/go/bigtable/internal/transport"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// mockClassicTable stands in for a classic TableAPI (bigtable.Table
// wrapped in tableImpl). Records which method fired and forwards to
// per-method funcs.
type mockClassicTable struct {
	readRowFn   func(ctx context.Context, row string, opts ...ReadOption) (Row, error)
	applyFn     func(ctx context.Context, row string, m *Mutation, opts ...ApplyOption) error
	readRowsFn  func(ctx context.Context, arg RowSet, f func(Row) bool, opts ...ReadOption) error
	sampleFn    func(ctx context.Context) ([]string, error)
	applyBulkFn func(ctx context.Context, rowKeys []string, muts []*Mutation, opts ...ApplyOption) ([]error, error)
	rmwFn       func(ctx context.Context, row string, m *ReadModifyWrite) (Row, error)

	readRowCalls  int
	readRowsCalls int
	applyCalls    int
	rmwCalls      int
}

func (m *mockClassicTable) ReadRow(ctx context.Context, row string, opts ...ReadOption) (Row, error) {
	m.readRowCalls++
	if m.readRowFn != nil {
		return m.readRowFn(ctx, row, opts...)
	}
	return Row{"fam": []ReadItem{{Row: row}}}, nil
}
func (m *mockClassicTable) Apply(ctx context.Context, row string, mut *Mutation, opts ...ApplyOption) error {
	m.applyCalls++
	if m.applyFn != nil {
		return m.applyFn(ctx, row, mut, opts...)
	}
	return nil
}
func (m *mockClassicTable) ReadRows(ctx context.Context, arg RowSet, f func(Row) bool, opts ...ReadOption) error {
	m.readRowsCalls++
	if m.readRowsFn != nil {
		return m.readRowsFn(ctx, arg, f, opts...)
	}
	return nil
}
func (m *mockClassicTable) SampleRowKeys(ctx context.Context) ([]string, error) {
	if m.sampleFn != nil {
		return m.sampleFn(ctx)
	}
	return nil, nil
}
func (m *mockClassicTable) ApplyBulk(ctx context.Context, rowKeys []string, muts []*Mutation, opts ...ApplyOption) ([]error, error) {
	if m.applyBulkFn != nil {
		return m.applyBulkFn(ctx, rowKeys, muts, opts...)
	}
	return nil, nil
}
func (m *mockClassicTable) ApplyReadModifyWrite(ctx context.Context, row string, mut *ReadModifyWrite) (Row, error) {
	m.rmwCalls++
	if m.rmwFn != nil {
		return m.rmwFn(ctx, row, mut)
	}
	return nil, nil
}

// mockSessionTable is the proto-native session-side mock. Records
// which method fired and returns programmable responses.
type mockSessionTable struct {
	readRowFn            func(ctx context.Context, req *btpb.SessionReadRowRequest) (*btpb.SessionReadRowResponse, error)
	mutateRowFn          func(ctx context.Context, req *btpb.SessionMutateRowRequest) (*btpb.SessionMutateRowResponse, error)
	checkAndMutateRowFn  func(ctx context.Context, req *btpb.SessionCheckAndMutateRowRequest) (*btpb.SessionCheckAndMutateRowResponse, error)
	readModifyWriteRowFn func(ctx context.Context, req *btpb.SessionReadModifyWriteRowRequest) (*btpb.SessionReadModifyWriteRowResponse, error)

	readRowCalls            int
	mutateRowCalls          int
	checkAndMutateRowCalls  int
	readModifyWriteRowCalls int
}

func (m *mockSessionTable) ReadRow(ctx context.Context, req *btpb.SessionReadRowRequest) (*btpb.SessionReadRowResponse, error) {
	m.readRowCalls++
	if m.readRowFn != nil {
		return m.readRowFn(ctx, req)
	}
	// Return a proto Row with one cell so protoRowToRow produces a
	// non-empty map (Row.Key() reads from the first ReadItem's Row
	// field, not from proto.Key).
	return &btpb.SessionReadRowResponse{Row: &btpb.Row{
		Key: req.GetKey(),
		Families: []*btpb.Family{{
			Name: "fam",
			Columns: []*btpb.Column{{
				Qualifier: []byte("q"),
				Cells:     []*btpb.Cell{{Value: []byte("v")}},
			}},
		}},
	}}, nil
}
func (m *mockSessionTable) MutateRow(ctx context.Context, req *btpb.SessionMutateRowRequest) (*btpb.SessionMutateRowResponse, error) {
	m.mutateRowCalls++
	if m.mutateRowFn != nil {
		return m.mutateRowFn(ctx, req)
	}
	return &btpb.SessionMutateRowResponse{}, nil
}
func (m *mockSessionTable) CheckAndMutateRow(ctx context.Context, req *btpb.SessionCheckAndMutateRowRequest) (*btpb.SessionCheckAndMutateRowResponse, error) {
	m.checkAndMutateRowCalls++
	if m.checkAndMutateRowFn != nil {
		return m.checkAndMutateRowFn(ctx, req)
	}
	return &btpb.SessionCheckAndMutateRowResponse{PredicateMatched: true}, nil
}
func (m *mockSessionTable) ReadModifyWriteRow(ctx context.Context, req *btpb.SessionReadModifyWriteRowRequest) (*btpb.SessionReadModifyWriteRowResponse, error) {
	m.readModifyWriteRowCalls++
	if m.readModifyWriteRowFn != nil {
		return m.readModifyWriteRowFn(ctx, req)
	}
	return &btpb.SessionReadModifyWriteRowResponse{Row: &btpb.Row{
		Key: req.GetKey(),
		Families: []*btpb.Family{{
			Name: "fam",
			Columns: []*btpb.Column{{
				Qualifier: []byte("q"),
				Cells:     []*btpb.Cell{{Value: []byte("v")}},
			}},
		}},
	}}, nil
}
func (m *mockSessionTable) Close() error { return nil }

func newTestDiverter(load float64) *btransport.Diverter {
	d := btransport.NewDiverter()
	d.SetSessionLoad(load)
	return d
}

// TestTableShim_ReadRow_RoutesByDiverter verifies the diverter gates
// classic vs session routing on ReadRow.
func TestTableShim_ReadRow_RoutesByDiverter(t *testing.T) {
	t.Run("classic when SessionLoad=0.0", func(t *testing.T) {
		classic := &mockClassicTable{}
		sess := &mockSessionTable{}
		shim := NewTableShim(classic, sess, btransport.NewDiverter())

		row, err := shim.ReadRow(context.Background(), "r1")
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if row.Key() != "r1" {
			t.Errorf("row.Key() = %q, want r1", row.Key())
		}
		if classic.readRowCalls != 1 {
			t.Errorf("classic.readRowCalls = %d, want 1", classic.readRowCalls)
		}
		if sess.readRowCalls != 0 {
			t.Errorf("sess.readRowCalls = %d, want 0", sess.readRowCalls)
		}
	})

	t.Run("session when SessionLoad=1.0", func(t *testing.T) {
		classic := &mockClassicTable{}
		sess := &mockSessionTable{}
		shim := NewTableShim(classic, sess, newTestDiverter(1.0))

		row, err := shim.ReadRow(context.Background(), "r2")
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if row.Key() != "r2" {
			t.Errorf("row.Key() = %q, want r2 (from protoRowToRow)", row.Key())
		}
		if classic.readRowCalls != 0 {
			t.Errorf("classic.readRowCalls = %d, want 0", classic.readRowCalls)
		}
		if sess.readRowCalls != 1 {
			t.Errorf("sess.readRowCalls = %d, want 1", sess.readRowCalls)
		}
	})

	t.Run("classic fallback when session is nil", func(t *testing.T) {
		classic := &mockClassicTable{}
		shim := NewTableShim(classic, nil, newTestDiverter(1.0))

		_, err := shim.ReadRow(context.Background(), "r3")
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if classic.readRowCalls != 1 {
			t.Errorf("classic.readRowCalls = %d, want 1 (must fall back when session=nil even with SessionLoad=1.0)", classic.readRowCalls)
		}
	})

	t.Run("session error propagates", func(t *testing.T) {
		wantErr := errors.New("session read failed")
		sess := &mockSessionTable{
			readRowFn: func(ctx context.Context, req *btpb.SessionReadRowRequest) (*btpb.SessionReadRowResponse, error) {
				return nil, wantErr
			},
		}
		shim := NewTableShim(&mockClassicTable{}, sess, newTestDiverter(1.0))
		_, err := shim.ReadRow(context.Background(), "r4")
		if !errors.Is(err, wantErr) {
			t.Errorf("err = %v, want unwrap to %v", err, wantErr)
		}
	})
}

// TestTableShim_Apply_ConditionalRoutesByDiverter verifies that conditional
// mutations route to session CheckAndMutateRow when SessionLoad=1.0 and
// classic when SessionLoad=0.0, propagate GetCondMutationResult, reject
// nested conditional mutations, and fall back to classic on Unimplemented.
func TestTableShim_Apply_ConditionalRoutesByDiverter(t *testing.T) {
	t.Run("session when SessionLoad=1.0", func(t *testing.T) {
		classic := &mockClassicTable{}
		sess := &mockSessionTable{
			checkAndMutateRowFn: func(ctx context.Context, req *btpb.SessionCheckAndMutateRowRequest) (*btpb.SessionCheckAndMutateRowResponse, error) {
				if string(req.GetKey()) != "r" {
					t.Errorf("req.Key = %q, want r", req.GetKey())
				}
				if !req.GetPredicateFilter().GetPassAllFilter() {
					t.Errorf("PredicateFilter = %v, want PassAllFilter", req.GetPredicateFilter())
				}
				return &btpb.SessionCheckAndMutateRowResponse{PredicateMatched: true}, nil
			},
		}
		shim := NewTableShim(classic, sess, newTestDiverter(1.0))

		mtrue := NewMutation()
		mtrue.DeleteRow()
		cond := NewCondMutation(PassAllFilter(), mtrue, nil)
		var matched bool
		if err := shim.Apply(context.Background(), "r", cond, GetCondMutationResult(&matched)); err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !matched {
			t.Errorf("GetCondMutationResult matched = false, want true")
		}
		if classic.applyCalls != 0 {
			t.Errorf("classic.applyCalls = %d, want 0", classic.applyCalls)
		}
		if sess.checkAndMutateRowCalls != 1 {
			t.Errorf("sess.checkAndMutateRowCalls = %d, want 1", sess.checkAndMutateRowCalls)
		}
	})

	t.Run("classic when SessionLoad=0.0", func(t *testing.T) {
		classic := &mockClassicTable{}
		sess := &mockSessionTable{}
		shim := NewTableShim(classic, sess, btransport.NewDiverter())

		cond := NewCondMutation(PassAllFilter(), NewMutation(), nil)
		if err := shim.Apply(context.Background(), "r", cond); err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if classic.applyCalls != 1 || sess.checkAndMutateRowCalls != 0 {
			t.Errorf("classic=%d session=%d, want classic=1 session=0", classic.applyCalls, sess.checkAndMutateRowCalls)
		}
	})

	t.Run("nested conditional mutation rejected", func(t *testing.T) {
		shim := NewTableShim(&mockClassicTable{}, &mockSessionTable{}, newTestDiverter(1.0))
		for _, tc := range []struct {
			name  string
			outer *Mutation
		}{
			{
				name:  "non-nil filter in mtrue",
				outer: NewCondMutation(PassAllFilter(), NewCondMutation(PassAllFilter(), NewMutation(), nil), nil),
			},
			{
				name:  "nil filter in mtrue",
				outer: NewCondMutation(PassAllFilter(), NewCondMutation(nil, NewMutation(), nil), nil),
			},
			{
				name:  "nil filter in mfalse",
				outer: NewCondMutation(PassAllFilter(), nil, NewCondMutation(nil, NewMutation(), nil)),
			},
		} {
			if err := shim.Apply(context.Background(), "r", tc.outer); err == nil {
				t.Fatalf("%s: expected error for nested conditional mutation, got nil", tc.name)
			}
		}
	})

	t.Run("Unimplemented falls back to classic", func(t *testing.T) {
		classic := &mockClassicTable{}
		sess := &mockSessionTable{
			checkAndMutateRowFn: func(ctx context.Context, req *btpb.SessionCheckAndMutateRowRequest) (*btpb.SessionCheckAndMutateRowResponse, error) {
				return nil, status.Error(codes.Unimplemented, "not implemented")
			},
		}
		shim := NewTableShim(classic, sess, newTestDiverter(1.0))
		cond := NewCondMutation(PassAllFilter(), NewMutation(), nil)
		if err := shim.Apply(context.Background(), "r", cond); err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if sess.checkAndMutateRowCalls != 1 || classic.applyCalls != 1 {
			t.Errorf("sess=%d classic=%d, want 1 and 1", sess.checkAndMutateRowCalls, classic.applyCalls)
		}
	})
}

// TestTableShim_Apply_NonConditionalRoutesByDiverter verifies that
// non-conditional mutations follow the diverter.
func TestTableShim_Apply_NonConditionalRoutesByDiverter(t *testing.T) {
	t.Run("session when SessionLoad=1.0", func(t *testing.T) {
		classic := &mockClassicTable{}
		sess := &mockSessionTable{}
		shim := NewTableShim(classic, sess, newTestDiverter(1.0))

		mut := NewMutation()
		mut.Set("fam", "col", 1_000_000, []byte("v"))
		if err := shim.Apply(context.Background(), "r", mut); err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if classic.applyCalls != 0 || sess.mutateRowCalls != 1 {
			t.Errorf("classic=%d session=%d, want classic=0 session=1", classic.applyCalls, sess.mutateRowCalls)
		}
	})

	t.Run("classic when SessionLoad=0.0", func(t *testing.T) {
		classic := &mockClassicTable{}
		sess := &mockSessionTable{}
		shim := NewTableShim(classic, sess, btransport.NewDiverter())

		mut := NewMutation()
		mut.Set("fam", "col", 1_000_000, []byte("v"))
		if err := shim.Apply(context.Background(), "r", mut); err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if classic.applyCalls != 1 || sess.mutateRowCalls != 0 {
			t.Errorf("classic=%d session=%d, want classic=1 session=0", classic.applyCalls, sess.mutateRowCalls)
		}
	})
}

// TestTableShim_ReadRows_MultiRowStaysClassic — multi-row scans have
// no session equivalent and must always delegate to classic even when
// the diverter says session.
func TestTableShim_ReadRows_MultiRowStaysClassic(t *testing.T) {
	cases := []struct {
		name string
		arg  RowSet
	}{
		{"empty RowRange", RowRange{}},
		{"unbounded RowRange", InfiniteRange("")},
		{"prefix RowRange", PrefixRange("a")},
		{"RowRangeList", RowRangeList{PrefixRange("a"), PrefixRange("b")}},
		{"RowList len=0", RowList{}},
		{"RowList len=2", RowList{"a", "b"}},
		{"nil RowSet", nil},
		// A same-start/end range only covers one row when BOTH bounds are
		// closed. The other three bound shapes are all empty ranges and
		// must stay classic so their empty-result semantics don't change.
		{"NewRange(k,k) is empty [k,k)", NewRange("k", "k")},
		{"NewOpenRange(k,k) is empty (k,k)", NewOpenRange("k", "k")},
		{"NewOpenClosedRange(k,k) is empty (k,k]", NewOpenClosedRange("k", "k")},
		// RowRangeList of length != 1 stays classic even if every element
		// is individually a single-row range.
		{"RowRangeList len=0", RowRangeList{}},
		{"RowRangeList len=2 both single-row", RowRangeList{NewClosedRange("k", "k"), NewClosedRange("k2", "k2")}},
		// A single-row range wrapped alongside a wide range doesn't count
		// as single-row either.
		{"RowRangeList len=2 mixed", RowRangeList{NewClosedRange("k", "k"), PrefixRange("a")}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			classicCalled := 0
			classic := &mockClassicTable{
				readRowsFn: func(ctx context.Context, arg RowSet, f func(Row) bool, opts ...ReadOption) error {
					classicCalled++
					return nil
				},
			}
			sess := &mockSessionTable{}
			shim := NewTableShim(classic, sess, newTestDiverter(1.0))
			if err := shim.ReadRows(context.Background(), tc.arg, func(Row) bool { return true }); err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if classicCalled != 1 {
				t.Errorf("classic.ReadRows calls = %d, want 1 (non-single-key must stay classic)", classicCalled)
			}
			if sess.readRowCalls != 0 {
				t.Errorf("sess.readRowCalls = %d, want 0 (session ReadRow reserved for single-key case)", sess.readRowCalls)
			}
		})
	}
}

// TestTableShim_ReadRows_SingleRowRoutesToSession verifies the
// single-key RowList shape (what SingleRow(k) returns) is converted
// into a SessionReadRowRequest and dispatched through the session
// path, mirroring TableShim.ReadRow.
func TestTableShim_ReadRows_SingleRowRoutesToSession(t *testing.T) {
	t.Run("session when SessionLoad=1.0", func(t *testing.T) {
		var gotKey []byte
		sess := &mockSessionTable{
			readRowFn: func(ctx context.Context, req *btpb.SessionReadRowRequest) (*btpb.SessionReadRowResponse, error) {
				gotKey = req.GetKey()
				return &btpb.SessionReadRowResponse{Row: &btpb.Row{
					Key: req.GetKey(),
					Families: []*btpb.Family{{
						Name: "fam",
						Columns: []*btpb.Column{{
							Qualifier: []byte("q"),
							Cells:     []*btpb.Cell{{Value: []byte("session-value")}},
						}},
					}},
				}}, nil
			},
		}
		classic := &mockClassicTable{}
		shim := NewTableShim(classic, sess, newTestDiverter(1.0))

		var got Row
		err := shim.ReadRows(context.Background(), SingleRow("r1"), func(r Row) bool {
			got = r
			return true
		})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if sess.readRowCalls != 1 {
			t.Errorf("sess.readRowCalls = %d, want 1", sess.readRowCalls)
		}
		if string(gotKey) != "r1" {
			t.Errorf("session req.Key = %q, want %q", gotKey, "r1")
		}
		if got.Key() != "r1" {
			t.Errorf("callback row.Key() = %q, want r1", got.Key())
		}
		if classic.readRowsFn == nil && classic.readRowCalls != 0 {
			t.Errorf("classic.readRowCalls = %d, want 0 (single-key must go session)", classic.readRowCalls)
		}
	})

	t.Run("classic when SessionLoad=0.0 stays on classic.ReadRows", func(t *testing.T) {
		// With the diverter off the call must land on
		// classic.ReadRows, NOT classic.ReadRow: ReadRow buffers into a
		// return value, which drops rows already streamed to f when the
		// stream later fails. Only classic.ReadRows preserves the
		// deliver-then-error contract (see the ReadRows conformance
		// suite, e.g. "invalid - last row missing commit").
		classic := &mockClassicTable{
			readRowsFn: func(ctx context.Context, arg RowSet, f func(Row) bool, opts ...ReadOption) error {
				f(Row{"fam": []ReadItem{{Row: "r", Column: "fam:q", Value: []byte("classic")}}})
				return nil
			},
		}
		sess := &mockSessionTable{}
		shim := NewTableShim(classic, sess, btransport.NewDiverter())

		var got Row
		if err := shim.ReadRows(context.Background(), SingleRow("r"), func(r Row) bool {
			got = r
			return true
		}); err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if classic.readRowsCalls != 1 {
			t.Errorf("classic.readRowsCalls = %d, want 1 (single-key ReadRows must stay on classic.ReadRows when diverter=0)", classic.readRowsCalls)
		}
		if classic.readRowCalls != 0 {
			t.Errorf("classic.readRowCalls = %d, want 0 (must not degrade to the buffering ReadRow path)", classic.readRowCalls)
		}
		if sess.readRowCalls != 0 {
			t.Errorf("sess.readRowCalls = %d, want 0 (diverter=0)", sess.readRowCalls)
		}
		if got.Key() != "r" {
			t.Errorf("callback row.Key() = %q, want r", got.Key())
		}
	})

	t.Run("rows streamed before a classic error are still delivered", func(t *testing.T) {
		// Regression guard for the conformance failure: classic
		// ReadRows hands rows to f as they arrive and then returns the
		// stream error. A single-key dispatch must not swallow the row
		// just because the call ends in an error.
		wantErr := errors.New("stream broke after the first row")
		classic := &mockClassicTable{
			readRowsFn: func(ctx context.Context, arg RowSet, f func(Row) bool, opts ...ReadOption) error {
				f(Row{"fam": []ReadItem{{Row: "r", Column: "fam:q", Value: []byte("classic")}}})
				return wantErr
			},
		}
		shim := NewTableShim(classic, &mockSessionTable{}, btransport.NewDiverter())

		delivered := 0
		err := shim.ReadRows(context.Background(), SingleRow("r"), func(Row) bool {
			delivered++
			return true
		})
		if !errors.Is(err, wantErr) {
			t.Errorf("ReadRows err = %v, want %v", err, wantErr)
		}
		if delivered != 1 {
			t.Errorf("callback invoked %d times, want 1 (rows streamed before the error must reach f)", delivered)
		}
	})

	t.Run("row-not-found: callback not invoked", func(t *testing.T) {
		sess := &mockSessionTable{
			readRowFn: func(ctx context.Context, req *btpb.SessionReadRowRequest) (*btpb.SessionReadRowResponse, error) {
				return &btpb.SessionReadRowResponse{}, nil // no Row
			},
		}
		shim := NewTableShim(&mockClassicTable{}, sess, newTestDiverter(1.0))

		called := 0
		err := shim.ReadRows(context.Background(), SingleRow("missing"), func(Row) bool {
			called++
			return true
		})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if called != 0 {
			t.Errorf("callback invoked %d times, want 0 (row not found)", called)
		}
	})

	t.Run("RowFilter forwarded to session request", func(t *testing.T) {
		var gotFilter *btpb.RowFilter
		sess := &mockSessionTable{
			readRowFn: func(ctx context.Context, req *btpb.SessionReadRowRequest) (*btpb.SessionReadRowResponse, error) {
				gotFilter = req.GetFilter()
				return &btpb.SessionReadRowResponse{}, nil
			},
		}
		shim := NewTableShim(&mockClassicTable{}, sess, newTestDiverter(1.0))
		err := shim.ReadRows(context.Background(), SingleRow("r"), func(Row) bool { return true }, RowFilter(PassAllFilter()))
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if gotFilter == nil {
			t.Errorf("session req.Filter = nil, want RowFilter propagated from opts")
		}
	})

	t.Run("LimitRows(0) short-circuits to classic (no session dial)", func(t *testing.T) {
		classicCalled := 0
		classic := &mockClassicTable{
			readRowsFn: func(ctx context.Context, arg RowSet, f func(Row) bool, opts ...ReadOption) error {
				classicCalled++
				return nil
			},
		}
		sess := &mockSessionTable{}
		diverter := newTestDiverter(1.0)
		shim := NewTableShim(classic, sess, diverter)
		if err := shim.ReadRows(context.Background(), SingleRow("r"), func(Row) bool { return true }, LimitRows(0)); err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if classicCalled != 1 {
			t.Errorf("classic.ReadRows calls = %d, want 1 (LimitRows(0) must defer to classic short-circuit)", classicCalled)
		}
		if sess.readRowCalls != 0 {
			t.Errorf("sess.readRowCalls = %d, want 0 (LimitRows(0) must NOT dial session)", sess.readRowCalls)
		}
		snap := diverter.Snapshot()
		if snap.SessionPicks != 0 || snap.ClassicPicks != 0 {
			t.Errorf("diverter picks = (session=%d, classic=%d), want (0, 0) when LimitRows(0) defers to classic before diverter check", snap.SessionPicks, snap.ClassicPicks)
		}
	})

	t.Run("LimitRows(N>=1) still routes session", func(t *testing.T) {
		sess := &mockSessionTable{}
		shim := NewTableShim(&mockClassicTable{}, sess, newTestDiverter(1.0))
		if err := shim.ReadRows(context.Background(), SingleRow("r"), func(Row) bool { return true }, LimitRows(1)); err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if sess.readRowCalls != 1 {
			t.Errorf("sess.readRowCalls = %d, want 1 (LimitRows(1) leaves single-key session-eligible)", sess.readRowCalls)
		}
	})

	t.Run("session error propagates without classic retry", func(t *testing.T) {
		wantErr := errors.New("session read failed")
		classic := &mockClassicTable{}
		sess := &mockSessionTable{
			readRowFn: func(ctx context.Context, req *btpb.SessionReadRowRequest) (*btpb.SessionReadRowResponse, error) {
				return nil, wantErr
			},
		}
		shim := NewTableShim(classic, sess, newTestDiverter(1.0))
		err := shim.ReadRows(context.Background(), SingleRow("r"), func(Row) bool { return true })
		if !errors.Is(err, wantErr) {
			t.Errorf("err = %v, want unwrap to %v", err, wantErr)
		}
		if classic.readRowCalls != 0 {
			t.Errorf("classic.readRowCalls = %d, want 0 (non-Unimplemented must not retry on classic)", classic.readRowCalls)
		}
	})
}

// TestTableShim_ReadRows_EmptyKeyStillRoutesToSession pins the
// behavior for SingleRow("") — the classic path would send a
// SessionReadRowRequest with a zero-length Key, and so must the
// diverted path. Parity, not correctness of the empty-key request
// itself, is the point: whatever the server does with an empty key
// (accept, reject, treat as smallest), both paths must do the same.
func TestTableShim_ReadRows_EmptyKeyStillRoutesToSession(t *testing.T) {
	var gotKey []byte
	sess := &mockSessionTable{
		readRowFn: func(ctx context.Context, req *btpb.SessionReadRowRequest) (*btpb.SessionReadRowResponse, error) {
			gotKey = req.GetKey()
			return &btpb.SessionReadRowResponse{}, nil
		},
	}
	shim := NewTableShim(&mockClassicTable{}, sess, newTestDiverter(1.0))
	if err := shim.ReadRows(context.Background(), SingleRow(""), func(Row) bool { return true }); err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if sess.readRowCalls != 1 {
		t.Errorf("sess.readRowCalls = %d, want 1 (empty key must still route session — classic sends the same shape)", sess.readRowCalls)
	}
	if len(gotKey) != 0 {
		t.Errorf("session req.Key = %q, want empty bytes", gotKey)
	}
}

// TestTableShim_ReadRows_SingleRowUnimplementedFallsBackToClassic:
// session ReadRow returns codes.Unimplemented for a single-key
// ReadRows → the call transparently re-issues on classic.ReadRows.
// The fallback target is ReadRows, not ReadRow, so the streaming
// deliver-then-error contract survives the fallback too.
func TestTableShim_ReadRows_SingleRowUnimplementedFallsBackToClassic(t *testing.T) {
	classicRow := Row{"fam": []ReadItem{{Row: "r1", Column: "fam:q", Value: []byte("classic")}}}
	classic := &mockClassicTable{
		readRowsFn: func(ctx context.Context, arg RowSet, f func(Row) bool, opts ...ReadOption) error {
			f(classicRow)
			return nil
		},
	}
	sess := &mockSessionTable{
		readRowFn: func(ctx context.Context, req *btpb.SessionReadRowRequest) (*btpb.SessionReadRowResponse, error) {
			return nil, status.Error(codes.Unimplemented, "session backend not implemented on this AFE")
		},
	}
	shim := NewTableShim(classic, sess, newTestDiverter(1.0))

	var got Row
	err := shim.ReadRows(context.Background(), SingleRow("r1"), func(r Row) bool {
		got = r
		return true
	})
	if err != nil {
		t.Fatalf("ReadRows err = %v, want nil (classic path should succeed after Unimplemented fallback)", err)
	}
	if !reflect.DeepEqual(got, classicRow) {
		t.Errorf("callback got = %v, want classic row %v (fallback must surface classic's result)", got, classicRow)
	}
	if sess.readRowCalls != 1 {
		t.Errorf("sess.readRowCalls = %d, want 1 (single attempt before fallback)", sess.readRowCalls)
	}
	if classic.readRowsCalls != 1 {
		t.Errorf("classic.readRowsCalls = %d, want 1 (Unimplemented must fall back to classic.ReadRows)", classic.readRowsCalls)
	}
	if classic.readRowCalls != 0 {
		t.Errorf("classic.readRowCalls = %d, want 0 (fallback must not use the buffering ReadRow path)", classic.readRowCalls)
	}
}

// TestTableShim_SampleRowKeys_AlwaysClassic — spec #14: no vRPC equivalent.
func TestTableShim_SampleRowKeys_AlwaysClassic(t *testing.T) {
	classicCalled := 0
	classic := &mockClassicTable{
		sampleFn: func(ctx context.Context) ([]string, error) {
			classicCalled++
			return []string{"a", "b"}, nil
		},
	}
	shim := NewTableShim(classic, &mockSessionTable{}, newTestDiverter(1.0))
	if _, err := shim.SampleRowKeys(context.Background()); err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if classicCalled != 1 {
		t.Errorf("classic.SampleRowKeys calls = %d, want 1 (no vRPC equivalent)", classicCalled)
	}
}

// TestTableShim_ApplyBulk_AlwaysClassic — spec #14: no vRPC equivalent.
func TestTableShim_ApplyBulk_AlwaysClassic(t *testing.T) {
	classicCalled := 0
	classic := &mockClassicTable{
		applyBulkFn: func(ctx context.Context, rowKeys []string, muts []*Mutation, opts ...ApplyOption) ([]error, error) {
			classicCalled++
			return nil, nil
		},
	}
	shim := NewTableShim(classic, &mockSessionTable{}, newTestDiverter(1.0))
	if _, err := shim.ApplyBulk(context.Background(), []string{"r1"}, []*Mutation{NewMutation()}); err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if classicCalled != 1 {
		t.Errorf("classic.ApplyBulk calls = %d, want 1 (no vRPC equivalent)", classicCalled)
	}
}

// TestTableShim_ApplyReadModifyWrite_RoutesByDiverter verifies
// ApplyReadModifyWrite routing over session ReadModifyWriteRow vs classic,
// row decoding, nil Row handling, and Unimplemented fallback.
func TestTableShim_ApplyReadModifyWrite_RoutesByDiverter(t *testing.T) {
	t.Run("session when SessionLoad=1.0", func(t *testing.T) {
		classic := &mockClassicTable{}
		sess := &mockSessionTable{}
		shim := NewTableShim(classic, sess, newTestDiverter(1.0))

		rmw := NewReadModifyWrite()
		rmw.Increment("fam", "q", 1)
		row, err := shim.ApplyReadModifyWrite(context.Background(), "r1", rmw)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if row.Key() != "r1" {
			t.Errorf("row.Key() = %q, want r1", row.Key())
		}
		if sess.readModifyWriteRowCalls != 1 || classic.rmwCalls != 0 {
			t.Errorf("sess=%d classic=%d, want 1 and 0", sess.readModifyWriteRowCalls, classic.rmwCalls)
		}
	})

	t.Run("classic when SessionLoad=0.0", func(t *testing.T) {
		classic := &mockClassicTable{
			rmwFn: func(ctx context.Context, row string, m *ReadModifyWrite) (Row, error) {
				return Row{"fam": []ReadItem{{Row: row}}}, nil
			},
		}
		sess := &mockSessionTable{}
		shim := NewTableShim(classic, sess, btransport.NewDiverter())

		if _, err := shim.ApplyReadModifyWrite(context.Background(), "r1", NewReadModifyWrite()); err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if classic.rmwCalls != 1 || sess.readModifyWriteRowCalls != 0 {
			t.Errorf("classic=%d sess=%d, want 1 and 0", classic.rmwCalls, sess.readModifyWriteRowCalls)
		}
	})

	t.Run("nil Row in response returns error", func(t *testing.T) {
		sess := &mockSessionTable{
			readModifyWriteRowFn: func(ctx context.Context, req *btpb.SessionReadModifyWriteRowRequest) (*btpb.SessionReadModifyWriteRowResponse, error) {
				return &btpb.SessionReadModifyWriteRowResponse{Row: nil}, nil
			},
		}
		shim := NewTableShim(&mockClassicTable{}, sess, newTestDiverter(1.0))
		if _, err := shim.ApplyReadModifyWrite(context.Background(), "r1", NewReadModifyWrite()); err == nil {
			t.Fatal("expected error for nil Row in ReadModifyWriteRowResponse")
		}
	})

	t.Run("Unimplemented falls back to classic", func(t *testing.T) {
		classic := &mockClassicTable{
			rmwFn: func(ctx context.Context, row string, m *ReadModifyWrite) (Row, error) {
				return Row{"fam": []ReadItem{{Row: row}}}, nil
			},
		}
		sess := &mockSessionTable{
			readModifyWriteRowFn: func(ctx context.Context, req *btpb.SessionReadModifyWriteRowRequest) (*btpb.SessionReadModifyWriteRowResponse, error) {
				return nil, status.Error(codes.Unimplemented, "not implemented")
			},
		}
		shim := NewTableShim(classic, sess, newTestDiverter(1.0))
		if _, err := shim.ApplyReadModifyWrite(context.Background(), "r1", NewReadModifyWrite()); err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if sess.readModifyWriteRowCalls != 1 || classic.rmwCalls != 1 {
			t.Errorf("sess=%d classic=%d, want 1 and 1", sess.readModifyWriteRowCalls, classic.rmwCalls)
		}
	})
}

// TestTableShim_NilSession_AllMethodsFallBackToClassic verifies
// SESSION_SPEC.md #14's nil-safety contract across the full TableAPI
// surface. The existing subtest in TestTableShim_ReadRow_RoutesByDiverter
// only covers ReadRow — this test extends the assertion to Apply plus
// every non-vRPC method so a future TableAPI addition is caught by
// coverage of the shim's fallback path.
func TestTableShim_NilSession_AllMethodsFallBackToClassic(t *testing.T) {
	classic := &mockClassicTable{}
	// session=nil, diverter says session (1.0) — nil-safety MUST win.
	shim := NewTableShim(classic, nil, newTestDiverter(1.0))

	if _, err := shim.ReadRow(context.Background(), "r1"); err != nil {
		t.Fatalf("ReadRow: %v", err)
	}
	if err := shim.Apply(context.Background(), "r1", NewMutation()); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if err := shim.ReadRows(context.Background(), RowRange{}, func(Row) bool { return true }); err != nil {
		t.Fatalf("ReadRows: %v", err)
	}
	if _, err := shim.SampleRowKeys(context.Background()); err != nil {
		t.Fatalf("SampleRowKeys: %v", err)
	}
	if _, err := shim.ApplyBulk(context.Background(), []string{"r1"}, []*Mutation{NewMutation()}); err != nil {
		t.Fatalf("ApplyBulk: %v", err)
	}
	if _, err := shim.ApplyReadModifyWrite(context.Background(), "r1", NewReadModifyWrite()); err != nil {
		t.Fatalf("ApplyReadModifyWrite: %v", err)
	}

	// Every routable method must have gone classic (Apply=1, ReadRow=1);
	// non-routable methods are trivially classic. If session were nil-unsafe,
	// one of the two routable calls would nil-panic before reaching here.
	if classic.readRowCalls != 1 {
		t.Errorf("classic.readRowCalls = %d, want 1", classic.readRowCalls)
	}
	if classic.applyCalls != 1 {
		t.Errorf("classic.applyCalls = %d, want 1", classic.applyCalls)
	}
}

// TestTableShim_SessionErrorNotRetriedOnClassic verifies SESSION_SPEC.md
// #14's retry-safety contract: a session-path error MUST propagate as-is;
// the shim MUST NOT silently retry the failed op on the classic path.
// Doing so would violate the retry oracle (spec #9) — a session-side
// TransportFailure on a non-idempotent Apply is not automatically safe to
// re-run on classic.
//
// codes.Unimplemented is the sole exception (see
// TestTableShim_Apply_UnimplementedFallsBackToClassic). Here we use
// plain errors.New — status.Code returns Unknown — so the fallback
// branch does not fire and the retry-safety contract still holds.
func TestTableShim_SessionErrorNotRetriedOnClassic(t *testing.T) {
	wantErr := errors.New("session apply failed")
	classic := &mockClassicTable{}
	sess := &mockSessionTable{
		mutateRowFn: func(ctx context.Context, req *btpb.SessionMutateRowRequest) (*btpb.SessionMutateRowResponse, error) {
			return nil, wantErr
		},
	}
	shim := NewTableShim(classic, sess, newTestDiverter(1.0))

	mut := NewMutation()
	mut.Set("fam", "col", 1_000_000, []byte("v"))
	err := shim.Apply(context.Background(), "r1", mut)

	if !errors.Is(err, wantErr) {
		t.Errorf("err = %v, want unwrap to %v", err, wantErr)
	}
	if sess.mutateRowCalls != 1 {
		t.Errorf("sess.mutateRowCalls = %d, want 1 (single attempt)", sess.mutateRowCalls)
	}
	if classic.applyCalls != 0 {
		t.Errorf("classic.applyCalls = %d, want 0 — shim MUST NOT retry session failure on classic (spec #14 + #9)", classic.applyCalls)
	}
}

// TestProtoRowToRow pins the wire-shape → Row-map conversion contract
// against every branch in protoRowToRow, including the "no cells → nil"
// contract that matches classic Table.ReadRow (row-not-found is nil, not
// empty map — callers rely on `row == nil` for the not-found check).
func TestProtoRowToRow(t *testing.T) {
	cell := func(ts int64, v string, labels ...string) *btpb.Cell {
		return &btpb.Cell{TimestampMicros: ts, Value: []byte(v), Labels: labels}
	}
	col := func(q string, cells ...*btpb.Cell) *btpb.Column {
		return &btpb.Column{Qualifier: []byte(q), Cells: cells}
	}
	fam := func(name string, cols ...*btpb.Column) *btpb.Family {
		return &btpb.Family{Name: name, Columns: cols}
	}
	row := func(key string, fams ...*btpb.Family) *btpb.Row {
		return &btpb.Row{Key: []byte(key), Families: fams}
	}

	cases := []struct {
		name string
		in   *btpb.Row
		want Row
	}{
		{
			name: "nil input returns nil",
			in:   nil,
			want: nil,
		},
		{
			name: "empty Families returns nil (matches classic not-found)",
			in:   row("k"),
			want: nil,
		},
		{
			name: "family with no columns returns nil",
			in:   row("k", fam("cf")),
			want: nil,
		},
		{
			name: "column with zero cells is skipped (family drops out entirely)",
			in:   row("k", fam("cf", col("q"))),
			want: nil,
		},
		{
			name: "single family/column/cell — happy path",
			in:   row("k", fam("cf", col("q", cell(1000, "v")))),
			want: Row{"cf": []ReadItem{{Row: "k", Column: "cf:q", Timestamp: 1000, Value: []byte("v")}}},
		},
		{
			name: "multiple cells per column preserves order (versioning)",
			in:   row("k", fam("cf", col("q", cell(3000, "v3"), cell(2000, "v2"), cell(1000, "v1")))),
			want: Row{"cf": []ReadItem{
				{Row: "k", Column: "cf:q", Timestamp: 3000, Value: []byte("v3")},
				{Row: "k", Column: "cf:q", Timestamp: 2000, Value: []byte("v2")},
				{Row: "k", Column: "cf:q", Timestamp: 1000, Value: []byte("v1")},
			}},
		},
		{
			name: "multiple columns per family concatenate into same map key in wire order",
			in:   row("k", fam("cf", col("qA", cell(1, "vA")), col("qB", cell(2, "vB")))),
			want: Row{"cf": []ReadItem{
				{Row: "k", Column: "cf:qA", Timestamp: 1, Value: []byte("vA")},
				{Row: "k", Column: "cf:qB", Timestamp: 2, Value: []byte("vB")},
			}},
		},
		{
			name: "multiple families land as separate map keys",
			in:   row("k", fam("cfA", col("q", cell(1, "vA"))), fam("cfB", col("q", cell(2, "vB")))),
			want: Row{
				"cfA": []ReadItem{{Row: "k", Column: "cfA:q", Timestamp: 1, Value: []byte("vA")}},
				"cfB": []ReadItem{{Row: "k", Column: "cfB:q", Timestamp: 2, Value: []byte("vB")}},
			},
		},
		{
			name: "same family name appearing twice in Families is appended (wire-preserving, no dedup)",
			in:   row("k", fam("cf", col("qA", cell(1, "vA"))), fam("cf", col("qB", cell(2, "vB")))),
			want: Row{"cf": []ReadItem{
				{Row: "k", Column: "cf:qA", Timestamp: 1, Value: []byte("vA")},
				{Row: "k", Column: "cf:qB", Timestamp: 2, Value: []byte("vB")},
			}},
		},
		{
			name: "Labels propagate through to ReadItem",
			in:   row("k", fam("cf", col("q", cell(1000, "v", "L1", "L2")))),
			want: Row{"cf": []ReadItem{{Row: "k", Column: "cf:q", Timestamp: 1000, Value: []byte("v"), Labels: []string{"L1", "L2"}}}},
		},
		{
			name: "TimestampMicros=0 preserved (server-set-to-now semantic is caller's job)",
			in:   row("k", fam("cf", col("q", cell(0, "v")))),
			want: Row{"cf": []ReadItem{{Row: "k", Column: "cf:q", Timestamp: 0, Value: []byte("v")}}},
		},
		{
			name: "empty qualifier produces column name \"cf:\"",
			in:   row("k", fam("cf", col("", cell(1000, "v")))),
			want: Row{"cf": []ReadItem{{Row: "k", Column: "cf:", Timestamp: 1000, Value: []byte("v")}}},
		},
		{
			name: "empty Value ([]byte{}) preserved",
			in:   row("k", fam("cf", col("q", cell(1000, "")))),
			want: Row{"cf": []ReadItem{{Row: "k", Column: "cf:q", Timestamp: 1000, Value: []byte("")}}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := protoRowToRow(tc.in)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("protoRowToRow(%+v)\n got  = %#v\n want = %#v", tc.in, got, tc.want)
			}
		})
	}
}

// --- UNIMPLEMENTED → classic fallback ---------------------------------------

// TestTableShim_ReadRow_UnimplementedFallsBackToClassic: session
// ReadRow returns codes.Unimplemented → shim transparently re-issues
// on classic and returns classic's row. See BreakerTrippedSkipsSession
// for the sticky-breaker arm.
func TestTableShim_ReadRow_UnimplementedFallsBackToClassic(t *testing.T) {
	classicRow := Row{"fam": []ReadItem{{Row: "r1", Column: "fam:q", Value: []byte("classic")}}}
	classic := &mockClassicTable{
		readRowFn: func(ctx context.Context, row string, opts ...ReadOption) (Row, error) {
			return classicRow, nil
		},
	}
	sess := &mockSessionTable{
		readRowFn: func(ctx context.Context, req *btpb.SessionReadRowRequest) (*btpb.SessionReadRowResponse, error) {
			return nil, status.Error(codes.Unimplemented, "session backend not implemented on this AFE")
		},
	}
	shim := NewTableShim(classic, sess, newTestDiverter(1.0))

	got, err := shim.ReadRow(context.Background(), "r1")
	if err != nil {
		t.Fatalf("ReadRow err = %v, want nil (classic path should succeed after Unimplemented fallback)", err)
	}
	if !reflect.DeepEqual(got, classicRow) {
		t.Errorf("ReadRow returned %v, want classic row %v (fallback must surface classic's result, not session's error)", got, classicRow)
	}
	if sess.readRowCalls != 1 {
		t.Errorf("sess.readRowCalls = %d, want 1 (single attempt before fallback)", sess.readRowCalls)
	}
	if classic.readRowCalls != 1 {
		t.Errorf("classic.readRowCalls = %d, want 1 (fallback must dispatch to classic)", classic.readRowCalls)
	}
}

// TestTableShim_Apply_UnimplementedFallsBackToClassic — same shape
// for mutations. Non-conditional Apply is the only mutation
// entrypoint that reaches the session path.
func TestTableShim_Apply_UnimplementedFallsBackToClassic(t *testing.T) {
	classic := &mockClassicTable{}
	sess := &mockSessionTable{
		mutateRowFn: func(ctx context.Context, req *btpb.SessionMutateRowRequest) (*btpb.SessionMutateRowResponse, error) {
			return nil, status.Error(codes.Unimplemented, "session backend not implemented on this AFE")
		},
	}
	shim := NewTableShim(classic, sess, newTestDiverter(1.0))

	mut := NewMutation()
	mut.Set("fam", "col", 1_000_000, []byte("v"))
	if err := shim.Apply(context.Background(), "r1", mut); err != nil {
		t.Fatalf("Apply err = %v, want nil (classic path should succeed after Unimplemented fallback)", err)
	}
	if sess.mutateRowCalls != 1 {
		t.Errorf("sess.mutateRowCalls = %d, want 1 (single attempt before fallback)", sess.mutateRowCalls)
	}
	if classic.applyCalls != 1 {
		t.Errorf("classic.applyCalls = %d, want 1 (fallback must dispatch to classic)", classic.applyCalls)
	}
}

// TestTableShim_BreakerTrippedSkipsSession: once the counter hits
// the breaker's configured threshold, subsequent ReadRow /
// Apply skip the session path outright at useSessionForMethod. Threshold
// overridden to 1 so one Unimplemented trips.
func TestTableShim_BreakerTrippedSkipsSession(t *testing.T) {
	classic := &mockClassicTable{}
	sess := &mockSessionTable{
		readRowFn: func(ctx context.Context, req *btpb.SessionReadRowRequest) (*btpb.SessionReadRowResponse, error) {
			return nil, status.Error(codes.Unimplemented, "not implemented")
		},
	}
	shim := NewTableShim(classic, sess, newTestDiverter(1.0))
	withThreshold(t, shim, 1)

	// First ReadRow trips the breaker + falls back to classic.
	if _, err := shim.ReadRow(context.Background(), "r1"); err != nil {
		t.Fatalf("first ReadRow err = %v, want nil (classic fallback)", err)
	}
	if sess.readRowCalls != 1 {
		t.Fatalf("sess.readRowCalls after first call = %d, want 1", sess.readRowCalls)
	}

	// Nine more calls. If the breaker is working, sess.readRowCalls
	// stays at 1 (never re-attempted). classic.readRowCalls climbs.
	for i := 0; i < 9; i++ {
		if _, err := shim.ReadRow(context.Background(), "r"); err != nil {
			t.Fatalf("post-trip ReadRow #%d err = %v, want nil", i+2, err)
		}
	}
	if sess.readRowCalls != 1 {
		t.Errorf("sess.readRowCalls after 10 total calls = %d, want 1 (breaker must gate useSession)", sess.readRowCalls)
	}
	if classic.readRowCalls != 10 {
		t.Errorf("classic.readRowCalls after 10 total calls = %d, want 10", classic.readRowCalls)
	}
}

// withThreshold swaps shim's breaker for one with a smaller
// threshold so breaker-trip assertions don't have to iterate 30
// times. Accepts the TableAPI value returned by NewTableShim and
// casts to *TableShim internally. Caller must run this BEFORE
// issuing any requests through the shim (prior breaker state is
// dropped).
func withThreshold(t *testing.T, shim TableAPI, threshold int32) {
	t.Helper()
	shim.(*TableShim).breaker = session.NewUnimplementedBreaker(threshold)
}

// TestTableShim_UnimplementedTripsBreakerAtThreshold: N-1
// Unimplementeds don't trip; the Nth does. Threshold=3 to keep the
// transition boundary explicit.
func TestTableShim_UnimplementedTripsBreakerAtThreshold(t *testing.T) {
	classic := &mockClassicTable{}
	sess := &mockSessionTable{
		readRowFn: func(ctx context.Context, req *btpb.SessionReadRowRequest) (*btpb.SessionReadRowResponse, error) {
			return nil, status.Error(codes.Unimplemented, "not implemented")
		},
	}
	shim := NewTableShim(classic, sess, newTestDiverter(1.0)).(*TableShim)
	withThreshold(t, shim, 3)

	// Calls 1 and 2 hit session (still under threshold), fall back to
	// classic per-call. Breaker stays untripped.
	for i := 0; i < 2; i++ {
		if _, err := shim.ReadRow(context.Background(), "r"); err != nil {
			t.Fatalf("call #%d err = %v, want nil", i+1, err)
		}
		if shim.breaker.Bypass() {
			t.Fatalf("breaker tripped after %d/3 Unimplemented — expected trip only at threshold=3", i+1)
		}
	}

	// Call 3 hits session (still under, then increments to threshold)
	// AND flips the breaker.
	if _, err := shim.ReadRow(context.Background(), "r"); err != nil {
		t.Fatalf("call #3 err = %v, want nil", err)
	}
	if !shim.breaker.Bypass() {
		t.Errorf("breaker NOT tripped after 3/3 Unimplemented — recordSessionOutcome must flip sessionUnimplemented when count reaches threshold")
	}
	if sess.readRowCalls != 3 {
		t.Errorf("sess.readRowCalls = %d, want 3 (one attempt per call until trip)", sess.readRowCalls)
	}

	// Call 4 skips session outright (breaker gate at useSession).
	if _, err := shim.ReadRow(context.Background(), "r"); err != nil {
		t.Fatalf("call #4 err = %v, want nil (classic-only after trip)", err)
	}
	if sess.readRowCalls != 3 {
		t.Errorf("sess.readRowCalls after post-trip call = %d, want 3 (breaker must gate useSession)", sess.readRowCalls)
	}
	if classic.readRowCalls != 4 {
		t.Errorf("classic.readRowCalls = %d, want 4 (3 per-call fallbacks + 1 breaker-gated)", classic.readRowCalls)
	}
}

// TestTableShim_UnimplementedCounterResetsOnSuccess: a successful
// session response resets the count. 2 unimpl + 1 success + 2 unimpl
// is 4 total but never 3 consecutive, so the breaker must not trip.
func TestTableShim_UnimplementedCounterResetsOnSuccess(t *testing.T) {
	// Programmable session: first 2 calls Unimplemented, next 1 success,
	// next 2 Unimplemented — total 4 Unimplemented but never 3
	// consecutive, so breaker MUST NOT trip.
	callN := 0
	classic := &mockClassicTable{}
	sess := &mockSessionTable{
		readRowFn: func(ctx context.Context, req *btpb.SessionReadRowRequest) (*btpb.SessionReadRowResponse, error) {
			callN++
			switch callN {
			case 1, 2, 4, 5:
				return nil, status.Error(codes.Unimplemented, "unimpl")
			}
			// Call 3: session succeeds — resets counter.
			return &btpb.SessionReadRowResponse{Row: &btpb.Row{Key: req.GetKey()}}, nil
		},
	}
	shim := NewTableShim(classic, sess, newTestDiverter(1.0)).(*TableShim)
	withThreshold(t, shim, 3)

	for i := 0; i < 5; i++ {
		if _, err := shim.ReadRow(context.Background(), "r"); err != nil {
			t.Fatalf("call #%d err = %v, want nil", i+1, err)
		}
	}
	if shim.breaker.Bypass() {
		t.Errorf("breaker tripped after 4 non-consecutive Unimplemented (call 3 succeeded — counter must have reset)")
	}
	if got := shim.breaker.Count(); got != 2 {
		t.Errorf("unimplementedCount = %d, want 2 (calls 4 and 5, counting from post-reset)", got)
	}
}

// TestTableShim_UnimplementedCounterResetsOnNonUnimplementedError: a
// non-Unimplemented error (e.g. Unavailable) also resets the counter,
// because that response proves the wire understood the RPC.
func TestTableShim_UnimplementedCounterResetsOnNonUnimplementedError(t *testing.T) {
	unavail := status.Error(codes.Unavailable, "boom")

	callN := 0
	classic := &mockClassicTable{}
	sess := &mockSessionTable{
		readRowFn: func(ctx context.Context, req *btpb.SessionReadRowRequest) (*btpb.SessionReadRowResponse, error) {
			callN++
			switch callN {
			case 1, 2:
				return nil, status.Error(codes.Unimplemented, "unimpl")
			case 3:
				return nil, unavail // resets counter
			default:
				return nil, status.Error(codes.Unimplemented, "unimpl")
			}
		},
	}
	shim := NewTableShim(classic, sess, newTestDiverter(1.0)).(*TableShim)
	withThreshold(t, shim, 3)

	// Calls 1 and 2 fall back to classic transparently.
	for i := 0; i < 2; i++ {
		if _, err := shim.ReadRow(context.Background(), "r"); err != nil {
			t.Fatalf("call #%d err = %v, want nil", i+1, err)
		}
	}
	// Call 3 propagates Unavailable (non-Unimplemented — no fallback).
	if _, err := shim.ReadRow(context.Background(), "r"); !errors.Is(err, unavail) {
		t.Fatalf("call #3 err = %v, want unwrap to %v", err, unavail)
	}
	if got := shim.breaker.Count(); got != 0 {
		t.Fatalf("unimplementedCount after Unavailable = %d, want 0 (non-Unimplemented response must reset counter)", got)
	}
	// Calls 4 and 5 Unimplemented — counter climbs from 0 again, still
	// below threshold=3.
	for i := 0; i < 2; i++ {
		if _, err := shim.ReadRow(context.Background(), "r"); err != nil {
			t.Fatalf("call #%d err = %v, want nil", i+4, err)
		}
	}
	if shim.breaker.Bypass() {
		t.Errorf("breaker tripped after Unavailable reset — counter should be at 2, not threshold=3")
	}
}

// TestTableShim_NonUnimplementedError_DoesNotFallBack: for every gRPC
// code other than Unimplemented, the session error propagates
// unchanged and the breaker does not trip. Fallback is a
// capability-signal concession only.
func TestTableShim_NonUnimplementedError_DoesNotFallBack(t *testing.T) {
	nonFallbackCodes := []codes.Code{
		codes.Unavailable,
		codes.DeadlineExceeded,
		codes.PermissionDenied,
		codes.Canceled,
		codes.Internal,
		codes.ResourceExhausted,
		codes.FailedPrecondition,
	}

	for _, code := range nonFallbackCodes {
		t.Run(code.String(), func(t *testing.T) {
			sessErr := status.Error(code, "session err")
			classic := &mockClassicTable{}
			sess := &mockSessionTable{
				readRowFn: func(ctx context.Context, req *btpb.SessionReadRowRequest) (*btpb.SessionReadRowResponse, error) {
					return nil, sessErr
				},
				mutateRowFn: func(ctx context.Context, req *btpb.SessionMutateRowRequest) (*btpb.SessionMutateRowResponse, error) {
					return nil, sessErr
				},
			}
			shim := NewTableShim(classic, sess, newTestDiverter(1.0)).(*TableShim)

			// ReadRow: session err must propagate, no classic fallback.
			_, gotRead := shim.ReadRow(context.Background(), "r")
			if !errors.Is(gotRead, sessErr) {
				t.Errorf("ReadRow err = %v, want unwrap to %v", gotRead, sessErr)
			}
			if classic.readRowCalls != 0 {
				t.Errorf("classic.readRowCalls = %d, want 0 (only Unimplemented triggers fallback)", classic.readRowCalls)
			}

			// Apply: same contract for mutations.
			mut := NewMutation()
			mut.Set("fam", "col", 1_000_000, []byte("v"))
			gotApply := shim.Apply(context.Background(), "r", mut)
			if !errors.Is(gotApply, sessErr) {
				t.Errorf("Apply err = %v, want unwrap to %v", gotApply, sessErr)
			}
			if classic.applyCalls != 0 {
				t.Errorf("classic.applyCalls = %d, want 0 (only Unimplemented triggers fallback)", classic.applyCalls)
			}

			// Breaker must NOT have tripped — subsequent calls still route session.
			if shim.breaker.Bypass() {
				t.Errorf("sessionUnimplemented tripped after code=%v; only codes.Unimplemented may trip it", code)
			}
		})
	}
}

// TestTableShim_ReadRows_SingleRowRangeRoutesToSession pins the divert
// for closed single-row ranges: NewClosedRange("k","k") and a
// one-element RowRangeList wrapping the same. Both address exactly one
// row and are ReadRow in disguise, so under SessionLoad=1.0 they must
// funnel through TableShim.ReadRow → session and carry the requested
// key on the SessionReadRowRequest.
func TestTableShim_ReadRows_SingleRowRangeRoutesToSession(t *testing.T) {
	cases := []struct {
		name string
		arg  RowSet
	}{
		{"NewClosedRange(k,k)", NewClosedRange("k", "k")},
		{"RowRangeList{NewClosedRange(k,k)}", RowRangeList{NewClosedRange("k", "k")}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotKey []byte
			sess := &mockSessionTable{
				readRowFn: func(ctx context.Context, req *btpb.SessionReadRowRequest) (*btpb.SessionReadRowResponse, error) {
					gotKey = req.GetKey()
					return &btpb.SessionReadRowResponse{Row: &btpb.Row{
						Key: req.GetKey(),
						Families: []*btpb.Family{{
							Name: "fam",
							Columns: []*btpb.Column{{
								Qualifier: []byte("q"),
								Cells:     []*btpb.Cell{{Value: []byte("v")}},
							}},
						}},
					}}, nil
				},
			}
			classic := &mockClassicTable{}
			shim := NewTableShim(classic, sess, newTestDiverter(1.0))

			var got Row
			if err := shim.ReadRows(context.Background(), tc.arg, func(r Row) bool {
				got = r
				return true
			}); err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if sess.readRowCalls != 1 {
				t.Errorf("sess.readRowCalls = %d, want 1", sess.readRowCalls)
			}
			if string(gotKey) != "k" {
				t.Errorf("session req.Key = %q, want %q", gotKey, "k")
			}
			if got.Key() != "k" {
				t.Errorf("callback row.Key() = %q, want k", got.Key())
			}
			if classic.readRowsFn == nil && classic.readRowCalls != 0 {
				t.Errorf("classic.readRowCalls = %d, want 0 (single-row range must go session)", classic.readRowCalls)
			}
		})
	}
}

func TestApply_NestedCondMutationWithNilFilterRejected(t *testing.T) {
	leaf := NewMutation()
	leaf.Set("fam", "col", 1000, []byte("v"))
	innerNilCond := NewCondMutation(nil, leaf, nil)

	tests := []struct {
		name  string
		outer *Mutation
	}{
		{
			name:  "nested_in_mtrue",
			outer: NewCondMutation(PassAllFilter(), innerNilCond, nil),
		},
		{
			name:  "nested_in_mfalse",
			outer: NewCondMutation(PassAllFilter(), nil, innerNilCond),
		},
	}

	c := newBareClientForOpenTests(t, 0.0)
	tbl := c.Open("mytable")
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if err := tbl.apply(context.Background(), "r1", tc.outer); err == nil {
				t.Fatalf("apply(%s) = nil, want nested conditional mutation error", tc.name)
			}
		})
	}
}

func TestTableShim_Apply_ErrWriteNotSupportedPreservesBreakerCount(t *testing.T) {
	classic := &mockClassicTable{}
	sess := &mockSessionTable{
		readRowFn: func(ctx context.Context, req *btpb.SessionReadRowRequest) (*btpb.SessionReadRowResponse, error) {
			return nil, status.Error(codes.Unimplemented, "unimpl")
		},
		mutateRowFn: func(ctx context.Context, req *btpb.SessionMutateRowRequest) (*btpb.SessionMutateRowResponse, error) {
			return nil, session.ErrWriteNotSupported
		},
	}
	shim := NewTableShim(classic, sess, newTestDiverter(1.0)).(*TableShim)
	withThreshold(t, shim, 3)

	for i := 0; i < 2; i++ {
		if _, err := shim.ReadRow(context.Background(), "r"); err != nil {
			t.Fatalf("ReadRow #%d unexpected error: %v", i+1, err)
		}
	}
	if got := shim.breaker.Count(); got != 2 {
		t.Fatalf("breaker.Count() = %d, want 2", got)
	}

	mut := NewMutation()
	mut.Set("fam", "col", 1000, []byte("v"))
	err := shim.Apply(context.Background(), "r", mut)
	if !errors.Is(err, session.ErrWriteNotSupported) {
		t.Fatalf("Apply err = %v, want errors.Is(_, ErrWriteNotSupported)", err)
	}
	if classic.applyCalls != 0 {
		t.Errorf("classic.applyCalls = %d, want 0", classic.applyCalls)
	}
	if got := shim.breaker.Count(); got != 2 {
		t.Errorf("breaker.Count() after ErrWriteNotSupported = %d, want 2", got)
	}

	if _, err := shim.ReadRow(context.Background(), "r"); err != nil {
		t.Fatalf("ReadRow #3 unexpected error: %v", err)
	}
	if !shim.breaker.Bypass() {
		t.Errorf("breaker.Bypass() = false, want true after 3 Unimplemented reads")
	}
}

func TestMaterializedView_ClassicWriteMethodsRejectLocally(t *testing.T) {
	c := newBareClientForOpenTests(t, 0.0)
	mv := c.OpenMaterializedView("myview")

	mut := NewMutation()
	mut.Set("fam", "col", 1000, []byte("v"))

	if err := mv.Apply(context.Background(), "r1", mut); !errors.Is(err, session.ErrWriteNotSupported) {
		t.Errorf("Apply err = %v, want errors.Is(_, ErrWriteNotSupported)", err)
	}
	if _, err := mv.ApplyBulk(context.Background(), []string{"r1"}, []*Mutation{mut}); !errors.Is(err, session.ErrWriteNotSupported) {
		t.Errorf("ApplyBulk err = %v, want errors.Is(_, ErrWriteNotSupported)", err)
	}
	rmw := NewReadModifyWrite()
	rmw.Increment("fam", "col", 1)
	if _, err := mv.ApplyReadModifyWrite(context.Background(), "r1", rmw); !errors.Is(err, session.ErrWriteNotSupported) {
		t.Errorf("ApplyReadModifyWrite err = %v, want errors.Is(_, ErrWriteNotSupported)", err)
	}
}

// TestTableShim_PerScopeDiversion verifies that TableShim consults the
// Diverter's per-scope ("method:Bigtable.<Method>") session load for each
// RPC method independently.
func TestTableShim_PerScopeDiversion(t *testing.T) {
	diverter := btransport.NewDiverter()
	diverter.ApplySessionClientConfiguration(&btpb.SessionClientConfiguration{
		SessionDiversionConfiguration: &btpb.SessionDiversionConfiguration{
			DiversionStrategy: &btpb.SessionDiversionConfiguration_PerScopeDiversion_{
				PerScopeDiversion: &btpb.SessionDiversionConfiguration_PerScopeDiversion{
					ScopeDiversions: map[string]*btpb.SessionScopeDiversionConfiguration{
						btransport.ScopeMethodReadRow:           {SessionLoad: 1.0},
						btransport.ScopeMethodMutateRow:         {SessionLoad: 0.0},
						btransport.ScopeMethodCheckAndMutateRow: {SessionLoad: 1.0},
						// ReadModifyWriteRow omitted -> defaults to 0.0 (classic)
					},
				},
			},
		},
	})

	sess := &mockSessionTable{
		readRowFn: func(ctx context.Context, req *btpb.SessionReadRowRequest) (*btpb.SessionReadRowResponse, error) {
			return &btpb.SessionReadRowResponse{}, nil
		},
		checkAndMutateRowFn: func(ctx context.Context, req *btpb.SessionCheckAndMutateRowRequest) (*btpb.SessionCheckAndMutateRowResponse, error) {
			return &btpb.SessionCheckAndMutateRowResponse{PredicateMatched: true}, nil
		},
	}
	classic := &mockClassicTable{
		rmwFn: func(ctx context.Context, row string, m *ReadModifyWrite) (Row, error) {
			return Row{"f": []ReadItem{{Row: row, Column: "f:q", Value: []byte("classic")}}}, nil
		},
	}
	shim := NewTableShim(classic, sess, diverter)
	ctx := context.Background()

	// 1. ReadRow & single-row ReadRows have method:Bigtable.ReadRow = 1.0 -> session
	if _, err := shim.ReadRow(ctx, "rk1"); err != nil {
		t.Fatalf("ReadRow err = %v", err)
	}
	if err := shim.ReadRows(ctx, SingleRow("rk2"), func(Row) bool { return true }); err != nil {
		t.Fatalf("ReadRows(SingleRow) err = %v", err)
	}
	if sess.readRowCalls != 2 || classic.readRowCalls != 0 {
		t.Errorf("ReadRow/SingleRow ReadRows: sess.readRowCalls=%d classic.readRowCalls=%d, want 2 / 0", sess.readRowCalls, classic.readRowCalls)
	}

	// 2. Non-conditional Apply has method:Bigtable.MutateRow = 0.0 -> classic
	mut := NewMutation()
	mut.Set("f", "q", 1000, []byte("v"))
	if err := shim.Apply(ctx, "rk1", mut); err != nil {
		t.Fatalf("Apply(non-conditional) err = %v", err)
	}
	if sess.mutateRowCalls != 0 || classic.applyCalls != 1 {
		t.Errorf("Apply(non-conditional): sess.mutateRowCalls=%d classic.applyCalls=%d, want 0 / 1", sess.mutateRowCalls, classic.applyCalls)
	}

	// 3. Conditional Apply has method:Bigtable.CheckAndMutateRow = 1.0 -> session
	condMut := NewCondMutation(PassAllFilter(), mut, nil)
	if err := shim.Apply(ctx, "rk1", condMut); err != nil {
		t.Fatalf("Apply(conditional) err = %v", err)
	}
	if sess.checkAndMutateRowCalls != 1 || classic.applyCalls != 1 {
		t.Errorf("Apply(conditional): sess.checkAndMutateRowCalls=%d classic.applyCalls=%d, want 1 / 1", sess.checkAndMutateRowCalls, classic.applyCalls)
	}

	// 4. ApplyReadModifyWrite is omitted from ScopeDiversions (0.0) -> classic
	rmw := NewReadModifyWrite()
	rmw.AppendValue("f", "q", []byte("x"))
	if _, err := shim.ApplyReadModifyWrite(ctx, "rk1", rmw); err != nil {
		t.Fatalf("ApplyReadModifyWrite err = %v", err)
	}
	if sess.readModifyWriteRowCalls != 0 || classic.rmwCalls != 1 {
		t.Errorf("ApplyReadModifyWrite: sess.readModifyWriteRowCalls=%d classic.rmwCalls=%d, want 0 / 1", sess.readModifyWriteRowCalls, classic.rmwCalls)
	}
}

func TestTableShim_ReadRow_NonPositiveLimitDefersToClassic(t *testing.T) {
	tests := []struct {
		name        string
		opts        []ReadOption
		wantSession int
		wantClassic int
	}{
		{
			name:        "zero_limit_defers_to_classic",
			opts:        []ReadOption{LimitRows(0)},
			wantSession: 0,
			wantClassic: 1,
		},
		{
			name:        "negative_limit_defers_to_classic",
			opts:        []ReadOption{LimitRows(-1)},
			wantSession: 0,
			wantClassic: 1,
		},
		{
			name:        "trailing_non_positive_limit_wins",
			opts:        []ReadOption{LimitRows(5), LimitRows(0)},
			wantSession: 0,
			wantClassic: 1,
		},
		{
			name:        "positive_limit_uses_session",
			opts:        []ReadOption{LimitRows(1)},
			wantSession: 1,
			wantClassic: 0,
		},
		{
			name:        "trailing_positive_limit_wins",
			opts:        []ReadOption{LimitRows(0), LimitRows(1)},
			wantSession: 1,
			wantClassic: 0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			classic := &mockClassicTable{}
			sess := &mockSessionTable{}
			shim := NewTableShim(classic, sess, newTestDiverter(1.0))

			if _, err := shim.ReadRow(context.Background(), "r1", tc.opts...); err != nil {
				t.Fatalf("ReadRow(r1) unexpected error: %v", err)
			}
			if sess.readRowCalls != tc.wantSession {
				t.Errorf("sess.readRowCalls = %d, want %d", sess.readRowCalls, tc.wantSession)
			}
			if classic.readRowCalls != tc.wantClassic {
				t.Errorf("classic.readRowCalls = %d, want %d", classic.readRowCalls, tc.wantClassic)
			}
		})
	}
}

func TestTableShim_WithFullReadStatsDefersToClassic(t *testing.T) {
	noopStats := WithFullReadStats(func(*FullReadStats) {})

	t.Run("ReadRow", func(t *testing.T) {
		tests := []struct {
			name string
			opts []ReadOption
		}{
			{
				name: "stats_only",
				opts: []ReadOption{noopStats},
			},
			{
				name: "nil_stats_callback",
				opts: []ReadOption{WithFullReadStats(nil)},
			},
			{
				name: "stats_before_positive_limit",
				opts: []ReadOption{noopStats, LimitRows(1)},
			},
			{
				name: "stats_after_positive_limit_and_filter",
				opts: []ReadOption{RowFilter(PassAllFilter()), LimitRows(1), noopStats},
			},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				var gotStatsView btpb.ReadRowsRequest_RequestStatsView
				classic := &mockClassicTable{
					readRowFn: func(_ context.Context, _ string, opts ...ReadOption) (Row, error) {
						req := &btpb.ReadRowsRequest{}
						settings := makeReadSettings(req, 0)
						for _, opt := range opts {
							opt.set(&settings)
						}
						gotStatsView = req.RequestStatsView
						return nil, nil
					},
				}
				sess := &mockSessionTable{}
				shim := NewTableShim(classic, sess, newTestDiverter(1.0))

				if _, err := shim.ReadRow(context.Background(), "r1", tc.opts...); err != nil {
					t.Fatalf("ReadRow(r1) unexpected error: %v", err)
				}
				if sess.readRowCalls != 0 {
					t.Errorf("sess.readRowCalls = %d, want 0", sess.readRowCalls)
				}
				if classic.readRowCalls != 1 {
					t.Errorf("classic.readRowCalls = %d, want 1", classic.readRowCalls)
				}
				if gotStatsView != btpb.ReadRowsRequest_REQUEST_STATS_FULL {
					t.Errorf("classic RequestStatsView = %v, want REQUEST_STATS_FULL", gotStatsView)
				}
			})
		}
	})

	t.Run("ReadRows_single_row_shapes", func(t *testing.T) {
		shapes := []struct {
			name string
			rr   RowSet
		}{
			{name: "SingleRow", rr: SingleRow("r1")},
			{name: "NewClosedRange", rr: NewClosedRange("r1", "r1")},
			{name: "RowRangeList_single_closed", rr: RowRangeList{NewClosedRange("r1", "r1")}},
		}

		for _, tc := range shapes {
			t.Run(tc.name, func(t *testing.T) {
				var gotStatsView btpb.ReadRowsRequest_RequestStatsView
				classic := &mockClassicTable{
					readRowsFn: func(_ context.Context, _ RowSet, _ func(Row) bool, opts ...ReadOption) error {
						req := &btpb.ReadRowsRequest{}
						settings := makeReadSettings(req, 0)
						for _, opt := range opts {
							opt.set(&settings)
						}
						gotStatsView = req.RequestStatsView
						return nil
					},
				}
				sess := &mockSessionTable{}
				shim := NewTableShim(classic, sess, newTestDiverter(1.0))

				err := shim.ReadRows(context.Background(), tc.rr, func(Row) bool { return true }, noopStats)
				if err != nil {
					t.Fatalf("ReadRows(%s) unexpected error: %v", tc.name, err)
				}
				if sess.readRowCalls != 0 {
					t.Errorf("sess.readRowCalls = %d, want 0", sess.readRowCalls)
				}
				if classic.readRowsCalls != 1 {
					t.Errorf("classic.readRowsCalls = %d, want 1", classic.readRowsCalls)
				}
				if gotStatsView != btpb.ReadRowsRequest_REQUEST_STATS_FULL {
					t.Errorf("classic RequestStatsView = %v, want REQUEST_STATS_FULL", gotStatsView)
				}
			})
		}
	})
}
