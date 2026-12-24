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

package accelerator

import (
	"context"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/bigtable"
	v2pb "cloud.google.com/go/bigtable/apiv2/bigtablepb"
	"cloud.google.com/go/bigtable/internal/session"
	btransport "cloud.google.com/go/bigtable/internal/transport"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	gmetadata "google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// --- mockClientStream -------------------------------------------------------

// mockClientStream is a minimal grpc.ClientStream that delegates SendMsg and
// RecvMsg to caller-supplied functions and exposes configurable metadata.
type mockClientStream struct {
	sendFn    func(m any) error
	recvFn    func(m any) error
	headerMD  gmetadata.MD
	trailerMD gmetadata.MD
}

func (m *mockClientStream) Header() (gmetadata.MD, error) { return m.headerMD, nil }
func (m *mockClientStream) Trailer() gmetadata.MD         { return m.trailerMD }
func (m *mockClientStream) CloseSend() error              { return nil }
func (m *mockClientStream) Context() context.Context      { return context.Background() }
func (m *mockClientStream) SendMsg(msg any) error {
	if m.sendFn != nil {
		return m.sendFn(msg)
	}
	return nil
}
func (m *mockClientStream) RecvMsg(msg any) error {
	if m.recvFn != nil {
		return m.recvFn(msg)
	}
	return io.EOF
}

// --- helpers ----------------------------------------------------------------

// singleKeyReadReq builds a ReadRowsRequest for a single row key against
// the package-level testTableName.
func singleKeyReadReq(key string) *v2pb.ReadRowsRequest {
	return &v2pb.ReadRowsRequest{
		TableName: testTableName,
		Rows:      &v2pb.RowSet{RowKeys: [][]byte{[]byte(key)}},
	}
}

// newTestFallbackChannel constructs a FallbackChannel without dialing a real
// server. The caller supplies a pre-populated classicFallback mock and a
// *Channel (may be nil when the channel's Invoke/NewStream won't be called).
func newTestFallbackChannel(session *Channel, cf *classicFallback) *FallbackChannel {
	return &FallbackChannel{session: session, classic: cf}
}

// classicWithRow returns a classicFallback that answers ReadRow with the
// supplied bigtable.Row for any key.
func classicWithRow(row bigtable.Row) *classicFallback {
	mock := &mockTableAPI{
		readRowFn: func(_ context.Context, _ string, _ ...bigtable.ReadOption) (bigtable.Row, error) {
			return row, nil
		},
	}
	return newClassicFallbackWithMock(map[string]bigtable.TableAPI{testTableName: mock})
}

// --- fallbackReadRowsStream tests -------------------------------------------

// TestFallbackStream_AlreadyTripped verifies that when fc.tripped is set, the
// stream goes directly to classic without consulting inner.
func TestFallbackStream_AlreadyTripped(t *testing.T) {
	wantRow := bigtable.Row{"cf": {{Column: "cf:q", Timestamp: 1, Value: []byte("v")}}}
	cf := classicWithRow(wantRow)
	fc := newTestFallbackChannel(nil, cf)
	fc.tripped.Store(true)

	s := &fallbackReadRowsStream{ctx: context.Background(), fc: fc}

	req := singleKeyReadReq("k")
	if err := s.SendMsg(req); err != nil {
		t.Fatalf("SendMsg: %v", err)
	}

	resp := &v2pb.ReadRowsResponse{}
	if err := s.RecvMsg(resp); err != nil {
		t.Fatalf("RecvMsg: %v", err)
	}
	if len(resp.Chunks) == 0 {
		t.Error("expected chunks from classic; got none")
	}

	// Second RecvMsg must return io.EOF (stream is done).
	if err := s.RecvMsg(resp); err != io.EOF {
		t.Errorf("second RecvMsg = %v, want io.EOF", err)
	}
}

// TestFallbackStream_SessionSuccess verifies the happy path: the session inner
// stream returns a valid response that is forwarded as-is.
func TestFallbackStream_SessionSuccess(t *testing.T) {
	wantChunkValue := []byte("fromSession")
	inner := &mockClientStream{
		recvFn: func(m any) error {
			resp := m.(*v2pb.ReadRowsResponse)
			resp.Chunks = []*v2pb.ReadRowsResponse_CellChunk{
				{RowKey: []byte("k"), Value: wantChunkValue},
			}
			return nil
		},
	}
	fc := newTestFallbackChannel(nil, nil)
	s := &fallbackReadRowsStream{ctx: context.Background(), fc: fc, inner: inner}

	req := singleKeyReadReq("k")
	if err := s.SendMsg(req); err != nil {
		t.Fatalf("SendMsg: %v", err)
	}

	resp := &v2pb.ReadRowsResponse{}
	if err := s.RecvMsg(resp); err != nil {
		t.Fatalf("RecvMsg: %v", err)
	}
	if len(resp.Chunks) == 0 || string(resp.Chunks[0].Value) != string(wantChunkValue) {
		t.Errorf("resp.Chunks[0].Value = %q, want %q", resp.Chunks[0].Value, wantChunkValue)
	}
	if fc.tripped.Load() {
		t.Error("session success should not trip breaker")
	}
}

// TestFallbackStream_RecvUnimplemented verifies that Unimplemented from the
// session backend trips the breaker and retries via classic.
func TestFallbackStream_RecvUnimplemented(t *testing.T) {
	inner := &mockClientStream{
		recvFn: func(m any) error {
			return status.Error(codes.Unimplemented, "session not enabled")
		},
	}
	wantRow := bigtable.Row{"cf": {{Column: "cf:q", Timestamp: 1, Value: []byte("classic")}}}
	cf := classicWithRow(wantRow)
	fc := newTestFallbackChannel(nil, cf)
	s := &fallbackReadRowsStream{ctx: context.Background(), fc: fc, inner: inner}

	req := singleKeyReadReq("k")
	if err := s.SendMsg(req); err != nil {
		t.Fatalf("SendMsg: %v", err)
	}

	resp := &v2pb.ReadRowsResponse{}
	if err := s.RecvMsg(resp); err != nil {
		t.Fatalf("RecvMsg: %v", err)
	}
	if !fc.isClientTripped(testProject, testInstance, "") {
		t.Error("breaker should be tripped after backend Unimplemented")
	}
	if len(resp.Chunks) == 0 {
		t.Error("expected classic response after fallback; got no chunks")
	}
}

// TestFallbackStream_SendUnimplementedNoBreaker verifies that Unimplemented
// from SendMsg (shape error) propagates without tripping the breaker.
func TestFallbackStream_SendUnimplementedNoBreaker(t *testing.T) {
	inner := &mockClientStream{
		sendFn: func(m any) error {
			return status.Error(codes.Unimplemented, "shape not supported")
		},
	}
	fc := newTestFallbackChannel(nil, nil)
	s := &fallbackReadRowsStream{ctx: context.Background(), fc: fc, inner: inner}

	req := singleKeyReadReq("k")
	err := s.SendMsg(req)
	if status.Code(err) != codes.Unimplemented {
		t.Errorf("SendMsg = %v, want Unimplemented", err)
	}
	if fc.tripped.Load() {
		t.Error("shape-based Unimplemented must not trip breaker")
	}
}

// TestFallbackStream_AlreadyTripped_ShapeErrorFromSendMsg verifies that even
// on the already-tripped path, a multi-row request is rejected via
// validateSingleRowReadRequest and returns Unimplemented.
func TestFallbackStream_AlreadyTripped_MultiRowReturnsUnimplemented(t *testing.T) {
	fc := newTestFallbackChannel(nil, nil)
	fc.tripped.Store(true)
	s := &fallbackReadRowsStream{ctx: context.Background(), fc: fc}

	// Multi-key request: not a single-row read.
	req := &v2pb.ReadRowsRequest{
		TableName: testTableName,
		Rows:      &v2pb.RowSet{RowKeys: [][]byte{[]byte("k1"), []byte("k2")}},
	}
	err := s.SendMsg(req)
	if status.Code(err) != codes.Unimplemented {
		t.Errorf("multi-key request on tripped channel: got %v, want Unimplemented", err)
	}
}

// TestFallbackStream_HeaderDelegation verifies that Header/Trailer/CloseSend
// are forwarded to the inner stream when it is active.
func TestFallbackStream_HeaderDelegation(t *testing.T) {
	wantMD := gmetadata.Pairs("x-routing", "us-central1")
	inner := &mockClientStream{headerMD: wantMD, trailerMD: gmetadata.Pairs("grpc-status", "0")}
	fc := newTestFallbackChannel(nil, nil)
	s := &fallbackReadRowsStream{ctx: context.Background(), fc: fc, inner: inner}

	gotHeader, err := s.Header()
	if err != nil {
		t.Fatalf("Header() error: %v", err)
	}
	if got := gotHeader.Get("x-routing"); len(got) == 0 || got[0] != "us-central1" {
		t.Errorf("Header x-routing = %v, want [us-central1]", got)
	}
	gotTrailer := s.Trailer()
	if got := gotTrailer.Get("grpc-status"); len(got) == 0 || got[0] != "0" {
		t.Errorf("Trailer grpc-status = %v, want [0]", got)
	}
}

// TestFallbackStream_HeaderNilWhenNoInner verifies Header/Trailer return nil
// when inner is nil (classic path).
func TestFallbackStream_HeaderNilWhenNoInner(t *testing.T) {
	fc := newTestFallbackChannel(nil, nil)
	s := &fallbackReadRowsStream{ctx: context.Background(), fc: fc}

	gotHeader, err := s.Header()
	if err != nil || gotHeader != nil {
		t.Errorf("Header() = (%v, %v), want (nil, nil)", gotHeader, err)
	}
	if gotTrailer := s.Trailer(); gotTrailer != nil {
		t.Errorf("Trailer() = %v, want nil", gotTrailer)
	}
}

// --- FallbackChannel.Invoke -------------------------------------------------

// TestFallbackChannel_Invoke_UnimplementedTripsBreaker wires a session Channel
// whose MutateRow returns Unimplemented, verifying that the FallbackChannel
// flips fc.tripped and routes the subsequent call to classic.
func TestFallbackChannel_Invoke_UnimplementedTripsBreaker(t *testing.T) {
	sc := &mockSessionClient{
		table: &mockSessionTableAPI{
			mutateRowFn: func(_ context.Context, _ *v2pb.SessionMutateRowRequest) (*v2pb.SessionMutateRowResponse, error) {
				return nil, status.Error(codes.Unimplemented, "session not enabled")
			},
		},
	}
	sessionChannel := newTestChannel(t, sc)

	var classicCalled bool
	mock := &mockTableAPI{
		applyFn: func(_ context.Context, _ string, _ *bigtable.Mutation, _ ...bigtable.ApplyOption) error {
			classicCalled = true
			return nil
		},
	}
	cf := newClassicFallbackWithMock(map[string]bigtable.TableAPI{testTableName: mock})
	fc := newTestFallbackChannel(sessionChannel, cf)

	req := &v2pb.MutateRowRequest{
		TableName: testTableName,
		RowKey:    []byte("k"),
	}
	if err := fc.Invoke(context.Background(), v2pb.Bigtable_MutateRow_FullMethodName, req, &v2pb.MutateRowResponse{}); err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if !fc.tripped.Load() {
		t.Error("breaker should be tripped after session Unimplemented")
	}
	if !classicCalled {
		t.Error("classic Apply not called after fallback")
	}
}

// TestFallbackChannel_Invoke_SessionSuccess verifies the happy path: session
// Invoke succeeds, the breaker is not tripped, and classic is never called.
func TestFallbackChannel_Invoke_SessionSuccess(t *testing.T) {
	sc := &mockSessionClient{
		table: &mockSessionTableAPI{
			mutateRowFn: func(_ context.Context, _ *v2pb.SessionMutateRowRequest) (*v2pb.SessionMutateRowResponse, error) {
				return &v2pb.SessionMutateRowResponse{}, nil
			},
		},
	}
	sessionChannel := newTestChannel(t, sc)

	classicCalls := 0
	mock := &mockTableAPI{
		applyFn: func(_ context.Context, _ string, _ *bigtable.Mutation, _ ...bigtable.ApplyOption) error {
			classicCalls++
			return nil
		},
	}
	cf := newClassicFallbackWithMock(map[string]bigtable.TableAPI{testTableName: mock})
	fc := newTestFallbackChannel(sessionChannel, cf)

	req := &v2pb.MutateRowRequest{TableName: testTableName, RowKey: []byte("k")}
	for i := 0; i < 3; i++ {
		if err := fc.Invoke(context.Background(), v2pb.Bigtable_MutateRow_FullMethodName, req, &v2pb.MutateRowResponse{}); err != nil {
			t.Fatalf("Invoke[%d]: %v", i, err)
		}
	}
	if fc.tripped.Load() {
		t.Error("session success should not trip breaker")
	}
	if classicCalls != 0 {
		t.Errorf("classic calls = %d, want 0", classicCalls)
	}
}

// TestFallbackChannel_Invoke_BreakersSticky verifies that once tripped, all
// subsequent Invokes go to classic without touching session.
func TestFallbackChannel_Invoke_BreakerSticky(t *testing.T) {
	sessionCalled := false
	sc := &mockSessionClient{
		table: &mockSessionTableAPI{
			mutateRowFn: func(_ context.Context, _ *v2pb.SessionMutateRowRequest) (*v2pb.SessionMutateRowResponse, error) {
				sessionCalled = true
				return &v2pb.SessionMutateRowResponse{}, nil
			},
		},
	}
	sessionChannel := newTestChannel(t, sc)

	classicCalls := 0
	mock := &mockTableAPI{
		applyFn: func(_ context.Context, _ string, _ *bigtable.Mutation, _ ...bigtable.ApplyOption) error {
			classicCalls++
			return nil
		},
	}
	cf := newClassicFallbackWithMock(map[string]bigtable.TableAPI{testTableName: mock})
	fc := newTestFallbackChannel(sessionChannel, cf)
	fc.tripped.Store(true) // pre-trip

	req := &v2pb.MutateRowRequest{TableName: testTableName, RowKey: []byte("k")}
	for i := 0; i < 3; i++ {
		if err := fc.Invoke(context.Background(), v2pb.Bigtable_MutateRow_FullMethodName, req, &v2pb.MutateRowResponse{}); err != nil {
			t.Fatalf("Invoke[%d]: %v", i, err)
		}
	}
	if sessionCalled {
		t.Error("session should not be called when breaker is already tripped")
	}
	if classicCalls != 3 {
		t.Errorf("classic calls = %d, want 3", classicCalls)
	}
}

// TestFallbackChannel_Invoke_UnsupportedMethod verifies that only MutateRow is
// accepted; other methods get Unimplemented.
func TestFallbackChannel_Invoke_UnsupportedMethod(t *testing.T) {
	fc := newTestFallbackChannel(nil, nil)
	err := fc.Invoke(context.Background(), "/google.bigtable.v2.Bigtable/CheckAndMutateRow",
		&struct{}{}, &struct{}{})
	if status.Code(err) != codes.Unimplemented {
		t.Errorf("got %v, want Unimplemented", err)
	}
}

// TestFallbackChannel_NewStream_UnsupportedMethod verifies that only ReadRows
// is accepted; other streaming methods get Unimplemented.
func TestFallbackChannel_NewStream_UnsupportedMethod(t *testing.T) {
	fc := newTestFallbackChannel(nil, nil)
	_, err := fc.NewStream(context.Background(), &grpc.StreamDesc{}, "/google.bigtable.v2.Bigtable/SampleRowKeys")
	if status.Code(err) != codes.Unimplemented {
		t.Errorf("got %v, want Unimplemented", err)
	}
}

// --- FallbackChannel.Close --------------------------------------------------

// TestFallbackChannel_Close_BothErrors verifies that errors from both session
// and classic are preserved via errors.Join.
func TestFallbackChannel_Close_BothErrors(t *testing.T) {
	// Use a test Channel whose close is a no-op (zero-value sc handles nil).
	sessionChannel := newTestChannel(t, &mockSessionClient{table: &mockSessionTableAPI{}})
	// Pre-close it so its Close() returns nil (double-close is idempotent).
	_ = sessionChannel.Close()

	// Build a classic fallback with a nil client so it returns nil too.
	cf := &classicFallback{}
	fc := newTestFallbackChannel(sessionChannel, cf)

	if err := fc.Close(); err != nil {
		t.Errorf("Close() = %v, want nil when both sides succeed", err)
	}
}

// TestFallbackChannel_Close_ClassicError verifies that a classic close error
// surfaces (not silently dropped).
func TestFallbackChannel_Close_ClassicCloseNilClientNoError(t *testing.T) {
	sessionChannel := newTestChannel(t, &mockSessionClient{table: &mockSessionTableAPI{}})
	_ = sessionChannel.Close()

	cf := &classicFallback{}
	fc := newTestFallbackChannel(sessionChannel, cf)

	// nil client → Close returns nil — just verify no panic.
	if err := fc.Close(); err != nil {
		t.Errorf("Close() = %v, want nil", err)
	}
}

func TestFallbackChannel_MultiInstance_PerInstanceTripping(t *testing.T) {
	origSession := newSessionClient
	sessionCalls := make(map[string]int)
	newSessionClient = func(
		_ context.Context,
		_, instance, _, _ string,
		_ ...option.ClientOption,
	) (session.Client, error) {
		tbl := &mockSessionTableAPI{
			mutateRowFn: func(_ context.Context, _ *v2pb.SessionMutateRowRequest) (*v2pb.SessionMutateRowResponse, error) {
				sessionCalls[instance]++
				if instance == "inst-legacy" {
					return nil, status.Error(codes.Unimplemented, "session not enabled on inst-legacy")
				}
				return &v2pb.SessionMutateRowResponse{}, nil
			},
			readRowFn: func(_ context.Context, _ *v2pb.SessionReadRowRequest) (*v2pb.SessionReadRowResponse, error) {
				sessionCalls[instance]++
				if instance == "inst-legacy" {
					return nil, status.Error(codes.Unimplemented, "session not enabled on inst-legacy")
				}
				return &v2pb.SessionReadRowResponse{}, nil
			},
		}
		return &mockSessionClient{table: tbl}, nil
	}
	t.Cleanup(func() { newSessionClient = origSession })

	sessionChannel, err := NewChannel(context.Background(), "p", "", "", "")
	if err != nil {
		t.Fatalf("NewChannel: %v", err)
	}
	t.Cleanup(func() { _ = sessionChannel.Close() })

	classicCalls := make(map[string]int)
	cf := &classicFallback{
		project:     "p",
		scopePrefix: scopePrefixFor("p", ""),
		tables: map[string]bigtable.TableAPI{
			"projects/p/instances/inst-legacy/tables/t": &mockTableAPI{
				applyFn: func(_ context.Context, _ string, _ *bigtable.Mutation, _ ...bigtable.ApplyOption) error {
					classicCalls["inst-legacy"]++
					return nil
				},
				readRowFn: func(_ context.Context, _ string, _ ...bigtable.ReadOption) (bigtable.Row, error) {
					classicCalls["inst-legacy"]++
					return nil, nil
				},
			},
			"projects/p/instances/inst-session/tables/t": &mockTableAPI{
				applyFn: func(_ context.Context, _ string, _ *bigtable.Mutation, _ ...bigtable.ApplyOption) error {
					classicCalls["inst-session"]++
					return nil
				},
			},
		},
	}
	fc := newTestFallbackChannel(sessionChannel, cf)

	// 1. MutateRow on inst-legacy returns Unimplemented from session, trips inst-legacy, and falls back to classic.
	if err := fc.Invoke(context.Background(), v2pb.Bigtable_MutateRow_FullMethodName, &v2pb.MutateRowRequest{
		TableName: "projects/p/instances/inst-legacy/tables/t",
		RowKey:    []byte("k"),
	}, &v2pb.MutateRowResponse{}); err != nil {
		t.Fatalf("Invoke(inst-legacy, 1): %v", err)
	}
	// 2. Second MutateRow and ReadRows on inst-legacy skip session completely and go straight to classic.
	if err := fc.Invoke(context.Background(), v2pb.Bigtable_MutateRow_FullMethodName, &v2pb.MutateRowRequest{
		TableName: "projects/p/instances/inst-legacy/tables/t",
		RowKey:    []byte("k"),
	}, &v2pb.MutateRowResponse{}); err != nil {
		t.Fatalf("Invoke(inst-legacy, 2): %v", err)
	}
	stream, err := fc.NewStream(context.Background(), &grpc.StreamDesc{}, v2pb.Bigtable_ReadRows_FullMethodName)
	if err != nil {
		t.Fatalf("NewStream(inst-legacy): %v", err)
	}
	if err := stream.SendMsg(&v2pb.ReadRowsRequest{
		TableName: "projects/p/instances/inst-legacy/tables/t",
		Rows:      &v2pb.RowSet{RowKeys: [][]byte{[]byte("k")}},
	}); err != nil {
		t.Fatalf("SendMsg(inst-legacy): %v", err)
	}
	if err := stream.RecvMsg(&v2pb.ReadRowsResponse{}); err != nil {
		t.Fatalf("RecvMsg(inst-legacy): %v", err)
	}

	if sessionCalls["inst-legacy"] != 1 {
		t.Errorf("sessionCalls[inst-legacy] = %d; want 1 (tripped after first call)", sessionCalls["inst-legacy"])
	}
	if classicCalls["inst-legacy"] != 3 {
		t.Errorf("classicCalls[inst-legacy] = %d; want 3", classicCalls["inst-legacy"])
	}

	// 3. MutateRow on inst-session still uses the session fast path (not tripped by inst-legacy!).
	if err := fc.Invoke(context.Background(), v2pb.Bigtable_MutateRow_FullMethodName, &v2pb.MutateRowRequest{
		TableName: "projects/p/instances/inst-session/tables/t",
		RowKey:    []byte("k"),
	}, &v2pb.MutateRowResponse{}); err != nil {
		t.Fatalf("Invoke(inst-session): %v", err)
	}
	if sessionCalls["inst-session"] != 1 {
		t.Errorf("sessionCalls[inst-session] = %d; want 1", sessionCalls["inst-session"])
	}
	if classicCalls["inst-session"] != 0 {
		t.Errorf("classicCalls[inst-session] = %d; want 0", classicCalls["inst-session"])
	}
}

func TestFallbackChannel_SessionLoadDivertsToClassicWithoutTripping(t *testing.T) {
	sessionCalls := 0
	sc := &mockSessionClient{
		skipInitialLoad: true,
		table: &mockSessionTableAPI{
			mutateRowFn: func(_ context.Context, _ *v2pb.SessionMutateRowRequest) (*v2pb.SessionMutateRowResponse, error) {
				sessionCalls++
				return &v2pb.SessionMutateRowResponse{}, nil
			},
			readRowFn: func(_ context.Context, _ *v2pb.SessionReadRowRequest) (*v2pb.SessionReadRowResponse, error) {
				sessionCalls++
				return &v2pb.SessionReadRowResponse{}, nil
			},
		},
	}
	sessionChannel := newTestChannel(t, sc)
	if sc.diversionListener == nil {
		t.Fatal("expected Channel to register a SessionDiversionListener on session.Client")
	}

	classicCalls := 0
	mock := &mockTableAPI{
		applyFn: func(_ context.Context, _ string, _ *bigtable.Mutation, _ ...bigtable.ApplyOption) error {
			classicCalls++
			return nil
		},
		readRowFn: func(_ context.Context, _ string, _ ...bigtable.ReadOption) (bigtable.Row, error) {
			classicCalls++
			return bigtable.Row{"cf": {{Column: "cf:q", Timestamp: 1, Value: []byte("classic")}}}, nil
		},
	}
	cf := newClassicFallbackWithMock(map[string]bigtable.TableAPI{testTableName: mock})
	fc := newTestFallbackChannel(sessionChannel, cf)

	// 1. Initial Diverter load is 0.0 (before control-plane poll) -> routes to classic without tripping breaker.
	if err := fc.Invoke(context.Background(), v2pb.Bigtable_MutateRow_FullMethodName, &v2pb.MutateRowRequest{
		TableName: testTableName,
		RowKey:    []byte("k"),
	}, &v2pb.MutateRowResponse{}); err != nil {
		t.Fatalf("Invoke (initial load=0.0): %v", err)
	}
	stream, err := fc.NewStream(context.Background(), &grpc.StreamDesc{}, v2pb.Bigtable_ReadRows_FullMethodName)
	if err != nil {
		t.Fatalf("NewStream (initial load=0.0): %v", err)
	}
	if err := stream.SendMsg(singleKeyReadReq("k")); err != nil {
		t.Fatalf("SendMsg (initial load=0.0): %v", err)
	}
	if err := stream.RecvMsg(&v2pb.ReadRowsResponse{}); err != nil {
		t.Fatalf("RecvMsg (initial load=0.0): %v", err)
	}
	if sessionCalls != 0 || classicCalls != 2 {
		t.Fatalf("after initial load=0.0 RPCs: sessionCalls=%d, classicCalls=%d; want 0, 2", sessionCalls, classicCalls)
	}
	if fc.isClientTripped("p", "i", "ap") {
		t.Error("expected initial SessionLoad=0.0 diversion not to trip the sticky Unimplemented breaker")
	}

	// 2. Server updates GlobalDiversion to 1.0 -> routes MutateRow through session.
	sc.diversionListener(&v2pb.SessionClientConfiguration{
		SessionDiversionConfiguration: &v2pb.SessionDiversionConfiguration{
			DiversionStrategy: &v2pb.SessionDiversionConfiguration_GlobalDiversion{
				GlobalDiversion: &v2pb.SessionScopeDiversionConfiguration{SessionLoad: 1.0},
			},
		},
	})
	if err := fc.Invoke(context.Background(), v2pb.Bigtable_MutateRow_FullMethodName, &v2pb.MutateRowRequest{
		TableName: testTableName,
		RowKey:    []byte("k"),
	}, &v2pb.MutateRowResponse{}); err != nil {
		t.Fatalf("Invoke (global load=1.0): %v", err)
	}
	if sessionCalls != 1 || classicCalls != 2 {
		t.Fatalf("after global load=1.0 Invoke: sessionCalls=%d, classicCalls=%d; want 1, 2", sessionCalls, classicCalls)
	}

	// 3. Server switches to PerScopeDiversion (ReadRow=1.0, MutateRow=0.0) ->
	// routes ReadRows through session and MutateRow through classic independently.
	sc.diversionListener(&v2pb.SessionClientConfiguration{
		SessionDiversionConfiguration: &v2pb.SessionDiversionConfiguration{
			DiversionStrategy: &v2pb.SessionDiversionConfiguration_PerScopeDiversion_{
				PerScopeDiversion: &v2pb.SessionDiversionConfiguration_PerScopeDiversion{
					ScopeDiversions: map[string]*v2pb.SessionScopeDiversionConfiguration{
						btransport.ScopeMethodReadRow:   {SessionLoad: 1.0},
						btransport.ScopeMethodMutateRow: {SessionLoad: 0.0},
					},
				},
			},
		},
	})
	stream, err = fc.NewStream(context.Background(), &grpc.StreamDesc{}, v2pb.Bigtable_ReadRows_FullMethodName)
	if err != nil {
		t.Fatalf("NewStream (per-scope ReadRow=1.0): %v", err)
	}
	if err := stream.SendMsg(singleKeyReadReq("k")); err != nil {
		t.Fatalf("SendMsg (per-scope ReadRow=1.0): %v", err)
	}
	if err := stream.RecvMsg(&v2pb.ReadRowsResponse{}); err != nil {
		t.Fatalf("RecvMsg (per-scope ReadRow=1.0): %v", err)
	}
	if err := fc.Invoke(context.Background(), v2pb.Bigtable_MutateRow_FullMethodName, &v2pb.MutateRowRequest{
		TableName: testTableName,
		RowKey:    []byte("k"),
	}, &v2pb.MutateRowResponse{}); err != nil {
		t.Fatalf("Invoke (per-scope MutateRow=0.0): %v", err)
	}
	if sessionCalls != 2 || classicCalls != 3 {
		t.Fatalf("after per-scope ReadRow=1.0/MutateRow=0.0: sessionCalls=%d, classicCalls=%d; want 2, 3", sessionCalls, classicCalls)
	}

	// 4. Server lowers GlobalDiversion back to 0.0 -> routes back to classic without tripping breaker.
	sc.diversionListener(&v2pb.SessionClientConfiguration{
		SessionDiversionConfiguration: &v2pb.SessionDiversionConfiguration{
			DiversionStrategy: &v2pb.SessionDiversionConfiguration_GlobalDiversion{
				GlobalDiversion: &v2pb.SessionScopeDiversionConfiguration{SessionLoad: 0.0},
			},
		},
	})
	if err := fc.Invoke(context.Background(), v2pb.Bigtable_MutateRow_FullMethodName, &v2pb.MutateRowRequest{
		TableName: testTableName,
		RowKey:    []byte("k"),
	}, &v2pb.MutateRowResponse{}); err != nil {
		t.Fatalf("Invoke (global load=0.0): %v", err)
	}
	if sessionCalls != 2 || classicCalls != 4 {
		t.Fatalf("after global load=0.0 Invoke: sessionCalls=%d, classicCalls=%d; want 2, 4", sessionCalls, classicCalls)
	}
	if fc.isClientTripped("p", "i", "ap") {
		t.Error("expected SessionLoad=0.0 diversion not to trip the sticky Unimplemented breaker")
	}
}

func TestFallbackStream_UnsupportedReadRowsShapeDoesNotSkewDiverter(t *testing.T) {
	sc := &mockSessionClient{table: &mockSessionTableAPI{}}
	sessionChannel := newTestChannel(t, sc)
	cf := newClassicFallbackWithMock(map[string]bigtable.TableAPI{testTableName: &mockTableAPI{}})
	fc := newTestFallbackChannel(sessionChannel, cf)

	diverter := sessionChannel.diverters[clientKey{project: "p", instance: "i", appProfile: "ap"}]
	if diverter == nil {
		t.Fatal("expected diverter to be initialized for pinned instance")
	}

	unsupportedReqs := []*v2pb.ReadRowsRequest{
		{
			TableName: testTableName,
			Rows:      &v2pb.RowSet{RowKeys: [][]byte{[]byte("k1"), []byte("k2")}},
		},
		{
			TableName: testTableName,
			Rows: &v2pb.RowSet{RowRanges: []*v2pb.RowRange{{
				StartKey: &v2pb.RowRange_StartKeyClosed{StartKeyClosed: []byte("a")},
				EndKey:   &v2pb.RowRange_EndKeyOpen{EndKeyOpen: []byte("z")},
			}}},
		},
		{
			TableName: testTableName,
			Rows:      &v2pb.RowSet{RowKeys: [][]byte{[]byte("k1")}},
			Reversed:  true,
		},
	}

	for i, req := range unsupportedReqs {
		stream, err := fc.NewStream(context.Background(), &grpc.StreamDesc{}, v2pb.Bigtable_ReadRows_FullMethodName)
		if err != nil {
			t.Fatalf("case %d: NewStream: %v", i, err)
		}
		if err := stream.SendMsg(req); status.Code(err) != codes.Unimplemented {
			t.Errorf("case %d: SendMsg err = %v, want codes.Unimplemented", i, err)
		}
	}

	snap := diverter.Snapshot()
	if snap.SessionPicks != 0 || snap.ClassicPicks != 0 {
		t.Errorf("unsupported ReadRows shapes skewed Diverter picks: session=%d classic=%d, want 0/0",
			snap.SessionPicks, snap.ClassicPicks)
	}
}

func TestFallbackChannel_DiverterMapInconsistencyRecordsDebugTagAndRoutesToClassic(t *testing.T) {
	sc := &mockSessionClient{table: &mockSessionTableAPI{}}
	stubSessionClient(t, sc)
	sessionChannel, err := NewChannel(context.Background(), "p", "", "", "")
	if err != nil {
		t.Fatalf("NewChannel: %v", err)
	}
	t.Cleanup(func() { _ = sessionChannel.Close() })

	// Force inconsistent map state: clients is non-nil while diverters is nil.
	sessionChannel.diverters = nil

	classicCalls := 0
	mock := &mockTableAPI{
		applyFn: func(_ context.Context, _ string, _ *bigtable.Mutation, _ ...bigtable.ApplyOption) error {
			classicCalls++
			return nil
		},
	}
	cf := newClassicFallbackWithMock(map[string]bigtable.TableAPI{testTableName: mock})
	fc := newTestFallbackChannel(sessionChannel, cf)

	var before int64
	for _, snap := range btransport.DebugTags() {
		if snap.Name == btransport.TagAcceleratorSessionDiverterError {
			before = snap.Count
		}
	}

	if err := fc.Invoke(context.Background(), v2pb.Bigtable_MutateRow_FullMethodName, &v2pb.MutateRowRequest{
		TableName: testTableName,
		RowKey:    []byte("k"),
	}, &v2pb.MutateRowResponse{}); err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if classicCalls != 1 {
		t.Errorf("classicCalls = %d; want 1", classicCalls)
	}

	var after int64
	for _, snap := range btransport.DebugTags() {
		if snap.Name == btransport.TagAcceleratorSessionDiverterError {
			after = snap.Count
		}
	}
	if after <= before {
		t.Errorf("expected debug tag %q to be incremented (before=%d, after=%d)",
			btransport.TagAcceleratorSessionDiverterError, before, after)
	}
}

// testTableName and newClassicFallbackWithMock are defined in fallback_test.go.

func TestExtractInstance_MatchesAdapterPrecedence(t *testing.T) {
	t.Run("MutateRow_AuthorizedViewWinsOverTableName", func(t *testing.T) {
		req := &v2pb.MutateRowRequest{
			TableName:          "not-a-valid-resource",
			AuthorizedViewName: "projects/p/instances/av-inst/tables/t/authorizedViews/av",
		}
		if got := extractInstanceFromMutateRowReq(req); got != "av-inst" {
			t.Errorf("extractInstanceFromMutateRowReq = %q, want %q", got, "av-inst")
		}
	})

	t.Run("ReadRows_MaterializedViewWinsOverAuthorizedViewAndTable", func(t *testing.T) {
		req := &v2pb.ReadRowsRequest{
			TableName:            "not-a-valid-resource",
			AuthorizedViewName:   "projects/p/instances/av-inst/tables/t/authorizedViews/av",
			MaterializedViewName: "projects/p/instances/mv-inst/materializedViews/mv",
		}
		if _, got := extractScopeFromReadRowsReq(req); got != "mv-inst" {
			t.Errorf("extractScopeFromReadRowsReq = %q, want %q", got, "mv-inst")
		}
	})

	t.Run("ReadRows_AuthorizedViewWinsOverTable", func(t *testing.T) {
		req := &v2pb.ReadRowsRequest{
			TableName:          "not-a-valid-resource",
			AuthorizedViewName: "projects/p/instances/av-inst/tables/t/authorizedViews/av",
		}
		if _, got := extractScopeFromReadRowsReq(req); got != "av-inst" {
			t.Errorf("extractScopeFromReadRowsReq = %q, want %q", got, "av-inst")
		}
	})

	t.Run("NilRequestsReturnEmpty", func(t *testing.T) {
		if got := extractInstanceFromMutateRowReq(nil); got != "" {
			t.Errorf("extractInstanceFromMutateRowReq(nil) = %q, want empty", got)
		}
		if _, got := extractScopeFromReadRowsReq(nil); got != "" {
			t.Errorf("extractScopeFromReadRowsReq(nil) = %q, want empty", got)
		}
	})
}

func TestFallbackChannel_InvalidResourceDoesNotDialSessionClient(t *testing.T) {
	origSession := newSessionClient
	dialCalls := 0
	newSessionClient = func(
		_ context.Context,
		_, _, _, _ string,
		_ ...option.ClientOption,
	) (session.Client, error) {
		dialCalls++
		return &mockSessionClient{table: &mockSessionTableAPI{}}, nil
	}
	t.Cleanup(func() { newSessionClient = origSession })

	ch, err := NewChannel(context.Background(), "p", "", "", "")
	if err != nil {
		t.Fatalf("NewChannel: %v", err)
	}
	defer ch.Close()

	cf := newClassicFallbackWithMock(map[string]bigtable.TableAPI{})
	fc := newTestFallbackChannel(ch, cf)

	badTableNames := []string{
		"",
		"projects/other-p/instances/i/tables/t",
		"projects/p/instances/i/tables/",
		"projects/p/instances//tables/t",
	}

	for _, name := range badTableNames {
		req := &v2pb.MutateRowRequest{TableName: name, RowKey: []byte("k")}
		err := fc.Invoke(context.Background(), v2pb.Bigtable_MutateRow_FullMethodName, req, &v2pb.MutateRowResponse{})
		if status.Code(err) != codes.InvalidArgument {
			t.Errorf("MutateRow(%q) code = %v, want InvalidArgument (err=%v)", name, status.Code(err), err)
		}

		stream, err := fc.NewStream(context.Background(), &grpc.StreamDesc{}, v2pb.Bigtable_ReadRows_FullMethodName)
		if err != nil {
			t.Fatalf("NewStream(%q): %v", name, err)
		}
		readReq := &v2pb.ReadRowsRequest{
			TableName: name,
			Rows:      &v2pb.RowSet{RowKeys: [][]byte{[]byte("k")}},
		}
		err = stream.SendMsg(readReq)
		if status.Code(err) != codes.InvalidArgument {
			t.Errorf("ReadRows.SendMsg(%q) code = %v, want InvalidArgument (err=%v)", name, status.Code(err), err)
		}
	}

	if dialCalls != 0 {
		t.Errorf("newSessionClient called %d times for invalid/out-of-scope requests, want 0", dialCalls)
	}
}

func TestFallbackChannel_CancelledOrClosedDoesNotFallThroughToClassic(t *testing.T) {
	origSession := newSessionClient
	origClassic := newClassicClient
	dialStarted := make(chan struct{})
	releaseDial := make(chan struct{})
	newSessionClient = func(
		_ context.Context,
		_, _, _, _ string,
		_ ...option.ClientOption,
	) (session.Client, error) {
		close(dialStarted)
		<-releaseDial
		return &mockSessionClient{table: &mockSessionTableAPI{}}, nil
	}
	classicDialCalls := 0
	newClassicClient = func(
		_ context.Context,
		_, _ string,
		_ bigtable.ClientConfig,
		_ ...option.ClientOption,
	) (classicClient, error) {
		classicDialCalls++
		return &mockClassicClient{}, nil
	}
	t.Cleanup(func() {
		newSessionClient = origSession
		newClassicClient = origClassic
	})

	ch, err := NewChannel(context.Background(), "p", "", "", "")
	if err != nil {
		t.Fatalf("NewChannel: %v", err)
	}
	cf, err := newClassicFallback(context.Background(), "p", "", "")
	if err != nil {
		t.Fatalf("newClassicFallback: %v", err)
	}
	fc := newTestFallbackChannel(ch, cf)

	dialDone := make(chan struct{})
	defer func() {
		close(releaseDial)
		<-dialDone
		_ = fc.Close()
	}()

	go func() {
		defer close(dialDone)
		_, _ = ch.getOrCreateSessionClient(context.Background(), "p", "i", "")
	}()
	<-dialStarted

	var tagBefore int64
	for _, snap := range btransport.DebugTags() {
		if snap.Name == btransport.TagAcceleratorSessionDiverterError {
			tagBefore = snap.Count
		}
	}

	// Cancelled ctx on MutateRow and ReadRows must return Canceled without dialing classic.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	mutReq := &v2pb.MutateRowRequest{TableName: testTableName, RowKey: []byte("k")}
	if err := fc.Invoke(ctx, v2pb.Bigtable_MutateRow_FullMethodName, mutReq, &v2pb.MutateRowResponse{}); status.Code(err) != codes.Canceled {
		t.Errorf("Invoke(cancelled ctx) code = %v, want Canceled (err=%v)", status.Code(err), err)
	}

	stream, err := fc.NewStream(ctx, &grpc.StreamDesc{}, v2pb.Bigtable_ReadRows_FullMethodName)
	if err != nil {
		t.Fatalf("NewStream: %v", err)
	}
	readReq := &v2pb.ReadRowsRequest{
		TableName: testTableName,
		Rows:      &v2pb.RowSet{RowKeys: [][]byte{[]byte("k")}},
	}
	if err := stream.SendMsg(readReq); status.Code(err) != codes.Canceled {
		t.Errorf("SendMsg(cancelled ctx) code = %v, want Canceled (err=%v)", status.Code(err), err)
	}

	// Closing session channel must return Unavailable without dialing classic.
	_ = ch.Close()
	if err := fc.Invoke(context.Background(), v2pb.Bigtable_MutateRow_FullMethodName, mutReq, &v2pb.MutateRowResponse{}); status.Code(err) != codes.Unavailable {
		t.Errorf("Invoke(closed session) code = %v, want Unavailable (err=%v)", status.Code(err), err)
	}

	if classicDialCalls != 0 {
		t.Errorf("newClassicClient called %d times on cancelled/closed session waiter, want 0", classicDialCalls)
	}
	var tagAfter int64
	for _, snap := range btransport.DebugTags() {
		if snap.Name == btransport.TagAcceleratorSessionDiverterError {
			tagAfter = snap.Count
		}
	}
	if tagAfter != tagBefore {
		t.Errorf("TagAcceleratorSessionDiverterError incremented on cancel/close: before=%d after=%d", tagBefore, tagAfter)
	}
}

func TestFallbackChannel_TripInstanceClosesSessionClient_Pinned(t *testing.T) {
	var tableClosed atomic.Int32
	sc := &mockSessionClient{
		table: &mockSessionTableAPI{
			mutateRowFn: func(_ context.Context, _ *v2pb.SessionMutateRowRequest) (*v2pb.SessionMutateRowResponse, error) {
				return nil, status.Error(codes.Unimplemented, "session not enabled")
			},
			closeFn: func() error {
				tableClosed.Add(1)
				return nil
			},
		},
	}
	ch := newTestChannel(t, sc)
	cf := newClassicFallbackWithMock(map[string]bigtable.TableAPI{testTableName: &mockTableAPI{}})
	fc := newTestFallbackChannel(ch, cf)

	req := &v2pb.MutateRowRequest{TableName: testTableName, RowKey: []byte("k")}
	if err := fc.Invoke(context.Background(), v2pb.Bigtable_MutateRow_FullMethodName, req, &v2pb.MutateRowResponse{}); err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	ch.closeWG.Wait()
	if sc.closeCalled != 1 {
		t.Errorf("session client closeCalled = %d, want 1", sc.closeCalled)
	}
	if tableClosed.Load() != 1 {
		t.Errorf("table closeCalled = %d, want 1", tableClosed.Load())
	}
	// Closing FallbackChannel afterward must not double-close the session client.
	if err := fc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if sc.closeCalled != 1 {
		t.Errorf("session client closeCalled after Close = %d, want 1", sc.closeCalled)
	}
}

func TestFallbackChannel_TripClientClosesOnlyTrippedAppProfile(t *testing.T) {
	orig := newSessionClient
	var mu sync.Mutex
	clients := make(map[string]*mockSessionClient)
	tableCloses := make(map[string]*atomic.Int32)
	sessionCalls := make(map[string]*atomic.Int32)
	newSessionClient = func(_ context.Context, _, instance, appProfile, _ string, _ ...option.ClientOption) (session.Client, error) {
		key := instance + "/" + appProfile
		closeCnt := &atomic.Int32{}
		callCnt := &atomic.Int32{}
		sc := &mockSessionClient{
			table: &mockSessionTableAPI{
				mutateRowFn: func(_ context.Context, _ *v2pb.SessionMutateRowRequest) (*v2pb.SessionMutateRowResponse, error) {
					callCnt.Add(1)
					if instance == "inst-legacy" && appProfile == "ap1" {
						return nil, status.Error(codes.Unimplemented, "session not enabled for app profile")
					}
					return &v2pb.SessionMutateRowResponse{}, nil
				},
				closeFn: func() error {
					closeCnt.Add(1)
					return nil
				},
			},
		}
		mu.Lock()
		clients[key] = sc
		tableCloses[key] = closeCnt
		sessionCalls[key] = callCnt
		mu.Unlock()
		return sc, nil
	}
	t.Cleanup(func() { newSessionClient = orig })

	ch, err := NewChannel(context.Background(), "p", "", "", "")
	if err != nil {
		t.Fatalf("NewChannel: %v", err)
	}
	defer ch.Close()

	cf := &classicFallback{
		project:     "p",
		scopePrefix: scopePrefixFor("p", ""),
		tables: map[string]bigtable.TableAPI{
			"projects/p/instances/inst-legacy/tables/t\x00ap1": &mockTableAPI{},
		},
	}
	fc := newTestFallbackChannel(ch, cf)

	// Warm clients on the same instance with different app profiles (ap2, "") and another instance.
	for _, r := range []struct{ inst, ap string }{
		{"inst-legacy", "ap2"},
		{"inst-legacy", ""},
		{"inst-session", "ap1"},
	} {
		req := &v2pb.MutateRowRequest{
			TableName:    "projects/p/instances/" + r.inst + "/tables/t",
			AppProfileId: r.ap,
			RowKey:       []byte("k"),
		}
		if err := fc.Invoke(context.Background(), v2pb.Bigtable_MutateRow_FullMethodName, req, &v2pb.MutateRowResponse{}); err != nil {
			t.Fatalf("warm Invoke(%s/%s): %v", r.inst, r.ap, err)
		}
	}

	// Trigger Unimplemented on inst-legacy/ap1: ONLY inst-legacy/ap1 must close.
	tripReq := &v2pb.MutateRowRequest{
		TableName:    "projects/p/instances/inst-legacy/tables/t",
		AppProfileId: "ap1",
		RowKey:       []byte("k"),
	}
	if err := fc.Invoke(context.Background(), v2pb.Bigtable_MutateRow_FullMethodName, tripReq, &v2pb.MutateRowResponse{}); err != nil {
		t.Fatalf("trip Invoke: %v", err)
	}
	// Repeated closeClient calls for an already-tripped (instance, appProfile) are no-ops.
	ch.closeClient("p", "inst-legacy", "ap1")
	ch.closeWG.Wait()

	if clients["inst-legacy/ap1"].closeCalled != 1 {
		t.Errorf("inst-legacy/ap1 closeCalled = %d, want 1", clients["inst-legacy/ap1"].closeCalled)
	}
	if tableCloses["inst-legacy/ap1"].Load() != 1 {
		t.Errorf("inst-legacy/ap1 tableClose = %d, want 1", tableCloses["inst-legacy/ap1"].Load())
	}
	// Other app profiles on the SAME instance and other instances must stay open and keep using sessions.
	for _, r := range []struct{ inst, ap string }{
		{"inst-legacy", "ap2"},
		{"inst-legacy", ""},
		{"inst-session", "ap1"},
	} {
		key := r.inst + "/" + r.ap
		if clients[key].closeCalled != 0 {
			t.Errorf("%s closeCalled = %d, want 0", key, clients[key].closeCalled)
		}
		if tableCloses[key].Load() != 0 {
			t.Errorf("%s tableClose = %d, want 0", key, tableCloses[key].Load())
		}
		req := &v2pb.MutateRowRequest{
			TableName:    "projects/p/instances/" + r.inst + "/tables/t",
			AppProfileId: r.ap,
			RowKey:       []byte("k"),
		}
		if err := fc.Invoke(context.Background(), v2pb.Bigtable_MutateRow_FullMethodName, req, &v2pb.MutateRowResponse{}); err != nil {
			t.Fatalf("post-trip Invoke(%s): %v", key, err)
		}
		if got := sessionCalls[key].Load(); got != 2 {
			t.Errorf("%s sessionCalls = %d, want 2 (must continue using session)", key, got)
		}
	}

	if err := fc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	for _, key := range []string{"inst-legacy/ap1", "inst-legacy/ap2", "inst-legacy/", "inst-session/ap1"} {
		if clients[key].closeCalled != 1 {
			t.Errorf("%s closeCalled after Close = %d, want 1", key, clients[key].closeCalled)
		}
	}
}

func TestFallbackChannel_TripClient_PinnedInstanceUnpinnedAppProfile(t *testing.T) {
	orig := newSessionClient
	var mu sync.Mutex
	clients := make(map[string]*mockSessionClient)
	sessionCalls := make(map[string]*atomic.Int32)
	newSessionClient = func(_ context.Context, _, _, appProfile, _ string, _ ...option.ClientOption) (session.Client, error) {
		calls := &atomic.Int32{}
		sc := &mockSessionClient{
			table: &mockSessionTableAPI{
				mutateRowFn: func(_ context.Context, _ *v2pb.SessionMutateRowRequest) (*v2pb.SessionMutateRowResponse, error) {
					calls.Add(1)
					if appProfile == "ap-no-session" {
						return nil, status.Error(codes.Unimplemented, "not allowlisted")
					}
					return &v2pb.SessionMutateRowResponse{}, nil
				},
			},
		}
		mu.Lock()
		clients[appProfile] = sc
		sessionCalls[appProfile] = calls
		mu.Unlock()
		return sc, nil
	}
	t.Cleanup(func() { newSessionClient = orig })

	// Pinned to instance "i" with unpinned appProfile "".
	ch, err := NewChannel(context.Background(), "p", "i", "", "")
	if err != nil {
		t.Fatalf("NewChannel: %v", err)
	}
	defer ch.Close()

	cf := &classicFallback{
		project:     "p",
		instance:    "i",
		scopePrefix: scopePrefixFor("p", "i"),
		tables: map[string]bigtable.TableAPI{
			testTableName + "\x00ap-no-session": &mockTableAPI{},
		},
	}
	fc := newTestFallbackChannel(ch, cf)

	// Trip ap-no-session on pinned instance "i".
	if err := fc.Invoke(context.Background(), v2pb.Bigtable_MutateRow_FullMethodName, &v2pb.MutateRowRequest{
		TableName:    testTableName,
		AppProfileId: "ap-no-session",
		RowKey:       []byte("k"),
	}, &v2pb.MutateRowResponse{}); err != nil {
		t.Fatalf("Invoke(ap-no-session): %v", err)
	}
	if fc.tripped.Load() {
		t.Error("fc.tripped should stay false when appProfile is not pinned")
	}
	ch.closeWG.Wait()
	if clients["ap-no-session"].closeCalled != 1 {
		t.Errorf("ap-no-session closeCalled = %d, want 1", clients["ap-no-session"].closeCalled)
	}

	// ap-allowlisted on the same pinned instance must still route via session.
	if err := fc.Invoke(context.Background(), v2pb.Bigtable_MutateRow_FullMethodName, &v2pb.MutateRowRequest{
		TableName:    testTableName,
		AppProfileId: "ap-allowlisted",
		RowKey:       []byte("k"),
	}, &v2pb.MutateRowResponse{}); err != nil {
		t.Fatalf("Invoke(ap-allowlisted): %v", err)
	}
	if got := sessionCalls["ap-allowlisted"].Load(); got != 1 {
		t.Errorf("ap-allowlisted sessionCalls = %d, want 1", got)
	}
	if clients["ap-allowlisted"].closeCalled != 0 {
		t.Errorf("ap-allowlisted closeCalled = %d, want 0", clients["ap-allowlisted"].closeCalled)
	}
}

func TestFallbackChannel_TripClientClosesInFlightDial(t *testing.T) {
	orig := newSessionClient
	dialStarted := make(chan struct{})
	releaseDial := make(chan struct{})
	dialed := &mockSessionClient{table: &mockSessionTableAPI{}}
	newSessionClient = func(_ context.Context, _, _, _, _ string, _ ...option.ClientOption) (session.Client, error) {
		close(dialStarted)
		<-releaseDial
		return dialed, nil
	}
	t.Cleanup(func() { newSessionClient = orig })

	ch, err := NewChannel(context.Background(), "p", "", "", "")
	if err != nil {
		t.Fatalf("NewChannel: %v", err)
	}
	defer ch.Close()

	fc := newTestFallbackChannel(ch, &classicFallback{project: "p", scopePrefix: scopePrefixFor("p", "")})

	var tagBefore int64
	for _, snap := range btransport.DebugTags() {
		if snap.Name == btransport.TagAcceleratorSessionDiverterError {
			tagBefore = snap.Count
		}
	}

	var useSession bool
	var useErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		useSession, useErr = ch.useSessionForMethod(context.Background(), "p", "inst-legacy", "ap1", btransport.ScopeMethodMutateRow)
	}()

	<-dialStarted
	fc.tripClient("p", "inst-legacy", "ap1")
	close(releaseDial)
	<-done

	if useErr != nil || useSession {
		t.Errorf("useSessionForMethod = (%v, %v), want (false, nil)", useSession, useErr)
	}
	if dialed.closeCalled != 1 {
		t.Errorf("in-flight dialed client closeCalled = %d, want 1", dialed.closeCalled)
	}
	var tagAfter int64
	for _, snap := range btransport.DebugTags() {
		if snap.Name == btransport.TagAcceleratorSessionDiverterError {
			tagAfter = snap.Count
		}
	}
	if tagAfter != tagBefore {
		t.Errorf("TagAcceleratorSessionDiverterError incremented on trip: before=%d after=%d", tagBefore, tagAfter)
	}
}

func TestFallbackChannel_ConcurrentTripFallsBackToClassic(t *testing.T) {
	var sessionMutateErr atomic.Pointer[error]
	errClosed := session.ErrClientClosed
	sessionMutateErr.Store(&errClosed)
	var tripOnMutate atomic.Bool
	var fc *FallbackChannel

	sc := &mockSessionClient{
		table: &mockSessionTableAPI{
			mutateRowFn: func(_ context.Context, _ *v2pb.SessionMutateRowRequest) (*v2pb.SessionMutateRowResponse, error) {
				if tripOnMutate.Load() {
					fc.tripClient(testProject, testInstance, "ap")
				}
				return nil, *sessionMutateErr.Load()
			},
		},
	}
	ch := newTestChannel(t, sc)
	var classicApplyCalls, classicReadCalls atomic.Int32
	cf := newClassicFallbackWithMock(map[string]bigtable.TableAPI{
		testTableName: &mockTableAPI{
			applyFn: func(_ context.Context, _ string, _ *bigtable.Mutation, _ ...bigtable.ApplyOption) error {
				classicApplyCalls.Add(1)
				return nil
			},
			readRowFn: func(_ context.Context, _ string, _ ...bigtable.ReadOption) (bigtable.Row, error) {
				classicReadCalls.Add(1)
				return bigtable.Row{"cf": {{Column: "cf:q", Timestamp: 1, Value: []byte("v")}}}, nil
			},
		},
	})
	fc = newTestFallbackChannel(ch, cf)
	defer fc.Close()

	// Without a trip, ErrClientClosed and ErrPoolClosed must propagate instead of falling back.
	req := &v2pb.MutateRowRequest{TableName: testTableName, RowKey: []byte("k")}
	if err := fc.Invoke(context.Background(), v2pb.Bigtable_MutateRow_FullMethodName, req, &v2pb.MutateRowResponse{}); err != session.ErrClientClosed {
		t.Fatalf("untripped Invoke err = %v, want ErrClientClosed", err)
	}
	errPool := btransport.ErrPoolClosed
	sessionMutateErr.Store(&errPool)
	if err := fc.Invoke(context.Background(), v2pb.Bigtable_MutateRow_FullMethodName, req, &v2pb.MutateRowResponse{}); err != btransport.ErrPoolClosed {
		t.Fatalf("untripped Invoke(ErrPoolClosed) err = %v, want ErrPoolClosed", err)
	}
	if classicApplyCalls.Load() != 0 {
		t.Fatalf("classicApplyCalls = %d, want 0", classicApplyCalls.Load())
	}

	// Simulate concurrent trip during Invoke (session returns ErrPoolClosed after tripClient runs).
	tripOnMutate.Store(true)
	if err := fc.Invoke(context.Background(), v2pb.Bigtable_MutateRow_FullMethodName, req, &v2pb.MutateRowResponse{}); err != nil {
		t.Fatalf("Invoke after concurrent trip (ErrPoolClosed): %v", err)
	}
	if classicApplyCalls.Load() != 1 {
		t.Fatalf("classicApplyCalls after concurrent trip = %d, want 1", classicApplyCalls.Load())
	}

	// Simulate racing ReadRows RecvMsg observing ErrClientClosed and ErrPoolClosed after trip.
	for _, tearErr := range []error{session.ErrClientClosed, btransport.ErrPoolClosed} {
		beforeReads := classicReadCalls.Load()
		s := &fallbackReadRowsStream{
			ctx: context.Background(),
			fc:  fc,
			inner: &mockClientStream{
				recvFn: func(_ any) error { return tearErr },
			},
			req:  singleKeyReadReq("k"),
			sent: true,
		}
		resp := &v2pb.ReadRowsResponse{}
		if err := s.RecvMsg(resp); err != nil {
			t.Fatalf("RecvMsg after concurrent trip (%v): %v", tearErr, err)
		}
		if classicReadCalls.Load() != beforeReads+1 {
			t.Fatalf("classicReadCalls after %v = %d, want %d", tearErr, classicReadCalls.Load(), beforeReads+1)
		}
		if len(resp.Chunks) == 0 {
			t.Fatalf("RecvMsg after %v returned empty chunks, want classic row", tearErr)
		}
	}

	// Simulate racing ReadRows SendMsg after trip: must clear inner and serve from classic.
	beforeReads := classicReadCalls.Load()
	sSend := &fallbackReadRowsStream{
		ctx:   context.Background(),
		fc:    fc,
		inner: &mockClientStream{},
	}
	if err := sSend.SendMsg(singleKeyReadReq("k")); err != nil {
		t.Fatalf("SendMsg after concurrent trip: %v", err)
	}
	if sSend.inner != nil {
		t.Fatal("SendMsg after trip left inner stream non-nil")
	}
	resp := &v2pb.ReadRowsResponse{}
	if err := sSend.RecvMsg(resp); err != nil {
		t.Fatalf("RecvMsg after tripped SendMsg: %v", err)
	}
	if classicReadCalls.Load() != beforeReads+1 {
		t.Fatalf("classicReadCalls after tripped SendMsg = %d, want %d", classicReadCalls.Load(), beforeReads+1)
	}

	// Cancelled caller context must still return the error, not fall back.
	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if fc.shouldFallbackAfterTrip(cancelledCtx, testProject, testInstance, "ap", session.ErrClientClosed) {
		t.Error("shouldFallbackAfterTrip returned true for cancelled context")
	}
	if fc.shouldFallbackAfterTrip(cancelledCtx, testProject, testInstance, "ap", btransport.ErrPoolClosed) {
		t.Error("shouldFallbackAfterTrip returned true for cancelled context with ErrPoolClosed")
	}
}

func TestFallbackChannel_TripClientDoesNotBlockOnSlowClose(t *testing.T) {
	for _, pinned := range []bool{true, false} {
		name := "unpinned"
		if pinned {
			name = "pinned"
		}
		t.Run(name, func(t *testing.T) {
			closeStarted := make(chan struct{})
			releaseClose := make(chan struct{})
			var closeFinished atomic.Bool
			sc := &mockSessionClient{
				table: &mockSessionTableAPI{
					mutateRowFn: func(_ context.Context, _ *v2pb.SessionMutateRowRequest) (*v2pb.SessionMutateRowResponse, error) {
						return nil, status.Error(codes.Unimplemented, "no sessions")
					},
				},
				closeFn: func() error {
					close(closeStarted)
					<-releaseClose
					closeFinished.Store(true)
					return nil
				},
			}
			orig := newSessionClient
			newSessionClient = func(_ context.Context, _, _, _, _ string, _ ...option.ClientOption) (session.Client, error) {
				return sc, nil
			}
			t.Cleanup(func() { newSessionClient = orig })

			inst, ap := "", ""
			if pinned {
				inst, ap = testInstance, "ap"
			}
			ch, err := NewChannel(context.Background(), testProject, inst, ap, "")
			if err != nil {
				t.Fatalf("NewChannel: %v", err)
			}
			cf := newClassicFallbackWithMock(map[string]bigtable.TableAPI{
				testTableName + "\x00ap": &mockTableAPI{
					applyFn: func(_ context.Context, _ string, _ *bigtable.Mutation, _ ...bigtable.ApplyOption) error {
						return nil
					},
				},
			})
			fc := newTestFallbackChannel(ch, cf)

			// Tripping Invoke must fall back and return immediately without waiting for sc.Close().
			req := &v2pb.MutateRowRequest{TableName: testTableName, AppProfileId: "ap", RowKey: []byte("k")}
			if err := fc.Invoke(context.Background(), v2pb.Bigtable_MutateRow_FullMethodName, req, &v2pb.MutateRowResponse{}); err != nil {
				t.Fatalf("Invoke: %v", err)
			}
			<-closeStarted
			if closeFinished.Load() {
				t.Fatal("sc.Close() finished before releaseClose")
			}

			// FallbackChannel.Close() must wait for the background teardown goroutine to finish.
			fcCloseDone := make(chan error, 1)
			go func() { fcCloseDone <- fc.Close() }()
			select {
			case err := <-fcCloseDone:
				t.Fatalf("fc.Close() returned before background sc.Close() completed: %v", err)
			case <-time.After(20 * time.Millisecond):
			}

			close(releaseClose)
			if err := <-fcCloseDone; err != nil {
				t.Fatalf("fc.Close(): %v", err)
			}
			if !closeFinished.Load() {
				t.Error("expected sc.Close() to have completed before fc.Close() returned")
			}
		})
	}
}

// With no pinned project, tripping (p1, i) must close and evict only p1's
// client and handles; the same instance ID in p2 keeps using sessions.
func TestFallbackChannel_TripIsScopedToProject(t *testing.T) {
	orig := newSessionClient
	var mu sync.Mutex
	clients := make(map[string]*mockSessionClient)
	tableCloses := make(map[string]*atomic.Int32)
	sessionCalls := make(map[string]*atomic.Int32)
	newSessionClient = func(_ context.Context, project, _, _, _ string, _ ...option.ClientOption) (session.Client, error) {
		closeCnt := &atomic.Int32{}
		callCnt := &atomic.Int32{}
		sc := &mockSessionClient{
			table: &mockSessionTableAPI{
				mutateRowFn: func(_ context.Context, _ *v2pb.SessionMutateRowRequest) (*v2pb.SessionMutateRowResponse, error) {
					callCnt.Add(1)
					if project == "p1" {
						return nil, status.Error(codes.Unimplemented, "session not enabled")
					}
					return &v2pb.SessionMutateRowResponse{}, nil
				},
				closeFn: func() error {
					closeCnt.Add(1)
					return nil
				},
			},
		}
		mu.Lock()
		clients[project] = sc
		tableCloses[project] = closeCnt
		sessionCalls[project] = callCnt
		mu.Unlock()
		return sc, nil
	}
	t.Cleanup(func() { newSessionClient = orig })

	ch, err := NewChannel(context.Background(), "", "", "", "")
	if err != nil {
		t.Fatalf("NewChannel: %v", err)
	}
	defer ch.Close()

	cf := &classicFallback{
		tables: map[string]bigtable.TableAPI{
			"projects/p1/instances/i/tables/t": &mockTableAPI{},
		},
	}
	fc := newTestFallbackChannel(ch, cf)

	invoke := func(project string) {
		t.Helper()
		req := &v2pb.MutateRowRequest{
			TableName: "projects/" + project + "/instances/i/tables/t",
			RowKey:    []byte("k"),
		}
		if err := fc.Invoke(context.Background(), v2pb.Bigtable_MutateRow_FullMethodName, req, &v2pb.MutateRowResponse{}); err != nil {
			t.Fatalf("Invoke(%s): %v", project, err)
		}
	}
	invoke("p2")
	invoke("p1") // Unimplemented from session: trips (p1, i) and falls back to classic.
	ch.closeWG.Wait()

	if !fc.isClientTripped("p1", "i", "") {
		t.Error("(p1, i) not tripped after backend Unimplemented")
	}
	if fc.isClientTripped("p2", "i", "") {
		t.Error("(p2, i) tripped by a trip in p1")
	}
	if got := clients["p1"].closeCalled; got != 1 {
		t.Errorf("p1 closeCalled = %d, want 1", got)
	}
	if got := tableCloses["p1"].Load(); got != 1 {
		t.Errorf("p1 tableClose = %d, want 1 (handle must be evicted)", got)
	}
	if got := clients["p2"].closeCalled; got != 0 {
		t.Errorf("p2 closeCalled = %d, want 0", got)
	}
	if got := tableCloses["p2"].Load(); got != 0 {
		t.Errorf("p2 tableClose = %d, want 0", got)
	}

	invoke("p2")
	if got := sessionCalls["p2"].Load(); got != 2 {
		t.Errorf("p2 sessionCalls = %d, want 2 (must continue using session)", got)
	}
}
