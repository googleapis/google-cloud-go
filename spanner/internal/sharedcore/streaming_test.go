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

package sharedcore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sppb "cloud.google.com/go/spanner/apiv1/spannerpb"
	"cloud.google.com/go/spanner/internal/requestid"
	"cloud.google.com/go/spanner/internal/stream"
	"cloud.google.com/go/spanner/internal/transport"
	"github.com/googleapis/gax-go/v2"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/alts"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	proto3 "google.golang.org/protobuf/types/known/structpb"
)

const testStreamSession = "projects/p/instances/i/databases/d/sessions/s-stream"

func mustMarshalSQLReq(t testing.TB, req *sppb.ExecuteSqlRequest) []byte {
	t.Helper()

	b, err := proto.Marshal(req)
	if err != nil {
		t.Fatalf("proto.Marshal(ExecuteSqlRequest) failed: %v", err)
	}
	return b
}

func mustRetryInfoErr(t testing.TB, code codes.Code, msg string, delay time.Duration) error {
	t.Helper()

	st, err := status.New(code, msg).WithDetails(&errdetails.RetryInfo{
		RetryDelay: durationpb.New(delay),
	})
	if err != nil {
		t.Fatalf("WithDetails(RetryInfo) failed: %v", err)
	}
	return st.Err()
}

func makeStreamMetadata(cols ...string) *sppb.ResultSetMetadata {
	fields := make([]*sppb.StructType_Field, len(cols))
	for i, name := range cols {
		fields[i] = &sppb.StructType_Field{
			Name: name,
			Type: &sppb.Type{Code: sppb.TypeCode_STRING},
		}
	}
	return &sppb.ResultSetMetadata{
		RowType: &sppb.StructType{Fields: fields},
	}
}

func newTestTransport(t testing.TB, addr string, numChannels int) *Transport {
	t.Helper()

	tr, err := NewTransport(context.Background(), ClientConfig{
		Endpoint:    addr,
		NumChannels: numChannels,
		PlainText:   true,
	})
	if err != nil {
		t.Fatalf("NewTransport failed: %v", err)
	}
	t.Cleanup(func() {
		if err := tr.Close(); err != nil {
			t.Errorf("Transport.Close failed: %v", err)
		}
	})
	return tr
}

type fakeStreamItem struct {
	prs *sppb.PartialResultSet
	err error
}

type fakeExecuteStreamingClient struct {
	grpc.ClientStream
	ctx      context.Context
	headerMD metadata.MD
	trailer  metadata.MD
	onHeader func()
	onRecv   func(index int)
	items    []fakeStreamItem
	idx      int
	mu       sync.Mutex
}

func (f *fakeExecuteStreamingClient) Context() context.Context { return f.ctx }

func (f *fakeExecuteStreamingClient) Header() (metadata.MD, error) {
	if f.onHeader != nil {
		f.onHeader()
	}
	return f.headerMD, nil
}

func (f *fakeExecuteStreamingClient) Trailer() metadata.MD { return f.trailer }
func (f *fakeExecuteStreamingClient) CloseSend() error     { return nil }
func (f *fakeExecuteStreamingClient) SendMsg(any) error    { return nil }
func (f *fakeExecuteStreamingClient) RecvMsg(any) error    { return nil }

func (f *fakeExecuteStreamingClient) Recv() (*sppb.PartialResultSet, error) {
	f.mu.Lock()
	i := f.idx
	if i >= len(f.items) {
		f.mu.Unlock()
		return nil, io.EOF
	}
	item := f.items[i]
	f.idx++
	onRecv := f.onRecv
	f.mu.Unlock()
	if onRecv != nil {
		onRecv(i)
	}
	return item.prs, item.err
}

type fakeChannelClient struct {
	injectorFn func(context.Context) (*requestid.Wrap, error)
	streamFn   func(context.Context, *sppb.ExecuteSqlRequest, ...gax.CallOption) (sppb.Spanner_ExecuteStreamingSqlClient, error)
	nth        atomic.Uint32
}

func (c *fakeChannelClient) RequestIDHeaderInjector(ctx context.Context) (*requestid.Wrap, error) {
	if c.injectorFn != nil {
		return c.injectorFn(ctx)
	}
	return requestid.NewTracker(1, 1, &c.nth).NewWrap(), nil
}

func (c *fakeChannelClient) ExecuteSql(context.Context, *sppb.ExecuteSqlRequest, ...gax.CallOption) (*sppb.ResultSet, error) {
	return nil, status.Error(codes.Unimplemented, "unused in streaming tests")
}

func (c *fakeChannelClient) ExecuteStreamingSql(ctx context.Context, req *sppb.ExecuteSqlRequest, opts ...gax.CallOption) (sppb.Spanner_ExecuteStreamingSqlClient, error) {
	return c.streamFn(ctx, req, opts...)
}

func newStaticStreamClient(items ...fakeStreamItem) *fakeChannelClient {
	return &fakeChannelClient{
		streamFn: func(ctx context.Context, _ *sppb.ExecuteSqlRequest, _ ...gax.CallOption) (sppb.Spanner_ExecuteStreamingSqlClient, error) {
			return &fakeExecuteStreamingClient{ctx: ctx, items: items}, nil
		},
	}
}

type testALTSAuthInfo struct{ alts.AuthInfo }

func (testALTSAuthInfo) AuthType() string { return "alts" }

func TestRawProtoCodecCopiesRequestBuffer(t *testing.T) {
	t.Parallel()

	orig := mustMarshalSQLReq(t, &sppb.ExecuteSqlRequest{Session: testStreamSession, Sql: "SELECT 1"})
	input := bytes.Clone(orig)

	bufs, err := (rawProtoCodec{raw: input}).Marshal(&sppb.ExecuteSqlRequest{Session: testStreamSession})
	if err != nil {
		t.Fatalf("Marshal() unexpected error: %v", err)
	}
	defer bufs.Free()

	// Mutating caller-owned RequestBytes after Marshal must not alter the ref-counted gRPC buffer.
	for i := range input {
		input[i] ^= 0xff
	}
	got := bufs.Materialize()
	if !bytes.Equal(got, orig) {
		t.Fatalf("Marshal() aliased caller RequestBytes buffer\n Want: %x\n  Got: %x", orig, got)
	}
}

func TestExtractSessionFromRequestBytes(t *testing.T) {
	t.Parallel()

	req1 := mustMarshalSQLReq(t, &sppb.ExecuteSqlRequest{Session: testStreamSession, Sql: "SELECT 1"})
	req2 := mustMarshalSQLReq(t, &sppb.ExecuteSqlRequest{Session: "projects/p/instances/i/databases/d/sessions/s2"})

	tests := []struct {
		name string
		raw  []byte
		want string
	}{
		{name: "single session field", raw: req1, want: testStreamSession},
		{name: "last-wins duplicate session field", raw: append(bytes.Clone(req1), req2...), want: "projects/p/instances/i/databases/d/sessions/s2"},
		{name: "empty bytes", raw: nil, want: ""},
		{name: "truncated varint", raw: []byte{0xff}, want: ""},
		{name: "truncated length-delimited field", raw: []byte{0x0a, 0x10, 'a'}, want: ""},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if got := extractSessionFromRequestBytes(tc.raw); got != tc.want {
				t.Fatalf("extractSessionFromRequestBytes() mismatch\n Want: %q\n  Got: %q", tc.want, got)
			}
		})
	}
}

func TestShallowCopyExecuteSqlRequestPreservesAllFields(t *testing.T) {
	t.Parallel()

	params, err := proto3.NewStruct(map[string]any{"p1": "large-param"})
	if err != nil {
		t.Fatalf("NewStruct failed: %v", err)
	}
	paramTypes := map[string]*sppb.Type{"p1": {Code: sppb.TypeCode_STRING}}
	base := &sppb.ExecuteSqlRequest{
		Session:             testStreamSession,
		Transaction:         &sppb.TransactionSelector{Selector: &sppb.TransactionSelector_SingleUse{SingleUse: &sppb.TransactionOptions{}}},
		Sql:                 "SELECT @p1",
		Params:              params,
		ParamTypes:          paramTypes,
		ResumeToken:         []byte("rt-0"),
		QueryMode:           sppb.ExecuteSqlRequest_PROFILE,
		PartitionToken:      []byte("part-1"),
		Seqno:               42,
		QueryOptions:        &sppb.ExecuteSqlRequest_QueryOptions{OptimizerVersion: "6"},
		RequestOptions:      &sppb.RequestOptions{RequestTag: "tag-1"},
		DirectedReadOptions: &sppb.DirectedReadOptions{},
		DataBoostEnabled:    true,
		LastStatement:       true,
		RoutingHint:         &sppb.RoutingHint{OperationUid: 7},
	}
	// Populate an unknown field (field 999 varint=7) to verify forward compatibility.
	var unknown []byte
	unknown = protowire.AppendTag(unknown, 999, protowire.VarintType)
	unknown = protowire.AppendVarint(unknown, 7)
	base.ProtoReflect().SetUnknown(unknown)

	cp := shallowCopyExecuteSqlRequest(base)
	if !proto.Equal(cp, base) {
		t.Fatalf("shallowCopyExecuteSqlRequest() proto mismatch\n Want: %v\n  Got: %v", base, cp)
	}
	if cp.Params != base.Params {
		t.Fatalf("expected Params pointer to be shared without deep clone")
	}
	if gotUnk := cp.ProtoReflect().GetUnknown(); !bytes.Equal(gotUnk, unknown) {
		t.Fatalf("unknown protobuf fields mismatch\n Want: %x\n  Got: %x", unknown, gotUnk)
	}

	// Ensure every exported struct field on sppb.ExecuteSqlRequest is populated and copied.
	rvBase := reflect.ValueOf(base).Elem()
	rvCopy := reflect.ValueOf(cp).Elem()
	rt := rvBase.Type()
	for i := 0; i < rt.NumField(); i++ {
		f := rt.Field(i)
		if !f.IsExported() {
			continue
		}
		if rvBase.Field(i).IsZero() {
			t.Fatalf("test fixture must populate exported field ExecuteSqlRequest.%s", f.Name)
		}
		if !reflect.DeepEqual(rvCopy.Field(i).Interface(), rvBase.Field(i).Interface()) {
			t.Fatalf("field ExecuteSqlRequest.%s was not copied", f.Name)
		}
	}
}

func TestBuildOutgoingContext_DeterministicMixedCaseAndClearing(t *testing.T) {
	t.Parallel()

	escapedSessionParam := "session=" + url.QueryEscape(testStreamSession)
	unescapedSessionParam := "session=" + testStreamSession

	baseCtx := metadata.NewOutgoingContext(context.Background(), metadata.MD{
		"x-keep":            []string{"ctx-keep"},
		"x-override":        []string{"ctx-old"},
		"x-clear":           []string{"ctx-clear"},
		requestid.Header:    []string{"1.ctx.1.1.1.1"},
		requestParamsHeader: []string{unescapedSessionParam, "custom=1"},
	})
	sessionMD := metadata.MD{
		"x-session-clear": []string{"sess-val"},
		"x-override":      []string{"sess-mid"},
	}
	req := StreamRequest{
		OutgoingMD: metadata.MD{
			"X-Case":            []string{"upper"},
			"x-case":            []string{"lower"},
			"x-clear":           []string{},
			"x-session-clear":   nil,
			"x-override":        []string{"req-new"},
			requestParamsHeader: []string{escapedSessionParam, unescapedSessionParam + "&route=1", "custom=1"},
		},
	}

	// Run repeatedly to ensure map iteration order never alters the result.
	for i := 0; i < 20; i++ {
		outCtx, reqID := buildOutgoingContext(baseCtx, sessionMD, req, testStreamSession)
		if reqID != "1.ctx.1.1.1.1" {
			t.Fatalf("reqID mismatch\n Want: %q\n  Got: %q", "1.ctx.1.1.1.1", reqID)
		}
		md, ok := metadata.FromOutgoingContext(outCtx)
		if !ok {
			t.Fatal("expected outgoing metadata on context")
		}
		if got := md.Get("x-keep"); !slices.Equal(got, []string{"ctx-keep"}) {
			t.Fatalf("x-keep mismatch\n Want: [ctx-keep]\n  Got: %v", got)
		}
		if _, exists := md["x-clear"]; exists {
			t.Fatalf("empty OutgoingMD slice did not clear ctx key x-clear: %v", md["x-clear"])
		}
		if _, exists := md["x-session-clear"]; exists {
			t.Fatalf("nil OutgoingMD slice did not clear sessionMD key x-session-clear: %v", md["x-session-clear"])
		}
		if got := md.Get("x-case"); !slices.Equal(got, []string{"lower"}) {
			t.Fatalf("mixed-case key resolution mismatch\n Want: [lower]\n  Got: %v", got)
		}
		if got := md.Get("x-override"); !slices.Equal(got, []string{"req-new"}) {
			t.Fatalf("override precedence mismatch\n Want: [req-new]\n  Got: %v", got)
		}
		if got := md.Get(requestParamsHeader); !slices.Equal(got, []string{"custom=1", "route=1"}) {
			t.Fatalf("x-goog-request-params dedup mismatch\n Want: [custom=1 route=1]\n  Got: %v", got)
		}
		if got := md.Get(requestid.Header); len(got) != 0 {
			t.Fatalf("expected requestid.Header to be stripped from outgoing MD, got %v", got)
		}
	}
}

func TestBuildOutgoingContext_RequestIDPrecedence(t *testing.T) {
	t.Parallel()

	baseCtx := metadata.NewOutgoingContext(context.Background(), metadata.Pairs(requestid.Header, "1.ctx.1.1.1.1"))
	_, gotID := buildOutgoingContext(baseCtx, nil, StreamRequest{
		RequestID:  "1.explicit.1.1.1.1",
		OutgoingMD: metadata.Pairs(requestid.Header, "1.md.1.1.1.1"),
	}, testStreamSession)
	if gotID != "1.explicit.1.1.1.1" {
		t.Fatalf("reqID precedence mismatch\n Want: %q\n  Got: %q", "1.explicit.1.1.1.1", gotID)
	}
}

func TestBuildOutgoingContext_EmptyRequestIDClearsContext(t *testing.T) {
	t.Parallel()

	baseCtx := metadata.NewOutgoingContext(context.Background(), metadata.Pairs(requestid.Header, "1.ctx.1.1.1.1"))
	_, gotID := buildOutgoingContext(baseCtx, nil, StreamRequest{
		OutgoingMD: metadata.MD{requestid.Header: []string{}},
	}, testStreamSession)
	if gotID != "" {
		t.Fatalf("reqID mismatch\n Want: %q\n  Got: %q", "", gotID)
	}
}

func TestApplyStreamTimeout_NegativeFailsWithDeadlineExceeded(t *testing.T) {
	t.Parallel()

	_, _, err := applyStreamTimeout(context.Background(), RetrySettings{HasTimeout: true, Timeout: -time.Millisecond})
	if status.Code(err) != codes.DeadlineExceeded {
		t.Fatalf("error code mismatch\n Want: %v\n  Got: %v", codes.DeadlineExceeded, status.Code(err))
	}
}

func TestApplyStreamTimeout_CanceledContextFailsFast(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err := applyStreamTimeout(ctx, RetrySettings{})
	if status.Code(err) != codes.Canceled {
		t.Fatalf("error code mismatch\n Want: %v\n  Got: %v", codes.Canceled, status.Code(err))
	}
}

func TestApplyStreamTimeout_ZeroDisablesDefaultDeadline(t *testing.T) {
	t.Parallel()

	outCtx, cancel, err := applyStreamTimeout(context.Background(), RetrySettings{HasTimeout: true, Timeout: 0})
	if err != nil {
		t.Fatalf("applyStreamTimeout() unexpected error: %v", err)
	}
	defer cancel()
	if _, hasDeadline := outCtx.Deadline(); hasDeadline {
		t.Fatal("expected no deadline when HasTimeout=true and Timeout=0")
	}
}

func TestApplyStreamTimeout_UnsetAppliesDefaultDeadline(t *testing.T) {
	t.Parallel()

	outCtx, cancel, err := applyStreamTimeout(context.Background(), RetrySettings{})
	if err != nil {
		t.Fatalf("applyStreamTimeout() unexpected error: %v", err)
	}
	defer cancel()
	if _, hasDeadline := outCtx.Deadline(); !hasDeadline {
		t.Fatal("expected DefaultStreamingTimeout deadline to be applied")
	}
}

func TestExecuteStreamingSQL_MultiColumnMidRowSplitAndDrainExit(t *testing.T) {
	t.Parallel()

	mock, addr := startMockServer(t)
	mock.setHandler(func(_ *sppb.ExecuteSqlRequest, srv sppb.Spanner_ExecuteStreamingSqlServer) error {
		if err := srv.SendHeader(metadata.Pairs("server-timing", "gfet4t7; dur=7.5, afe; dur=2.25")); err != nil {
			return err
		}
		chunks := []*sppb.PartialResultSet{
			{
				Metadata: makeStreamMetadata("c0", "c1"),
				Values: []*proto3.Value{
					proto3.NewStringValue("r0c0"),
					proto3.NewStringValue("r0c1"),
					proto3.NewStringValue("r1"),
				},
				ChunkedValue: true,
			},
			{
				Values: []*proto3.Value{
					proto3.NewStringValue("c0"),
					proto3.NewStringValue("r1c1"),
					proto3.NewStringValue("r2c0"),
				},
				ResumeToken: []byte("tok-1"),
			},
			{
				Values: []*proto3.Value{proto3.NewStringValue("r2c1")},
				Last:   true,
			},
		}
		for _, c := range chunks {
			if err := srv.Send(c); err != nil {
				return err
			}
		}
		return nil
	})

	tr := newTestTransport(t, addr, 1)
	rawReq := mustMarshalSQLReq(t, &sppb.ExecuteSqlRequest{Session: testStreamSession, Sql: "SELECT c0, c1"})

	drainDone := make(chan struct{})
	var gotRows [][2]string
	var sawLast bool
	tel, err := tr.executeStreamingSQL(context.Background(), nil, StreamRequest{
		RequestBytes: rawReq,
		Batch:        StreamBatchConfig{BatchRowSize: 2},
	}, func(b RawBatch) error {
		for _, r := range b.Rows {
			gotRows = append(gotRows, [2]string{r[0].GetStringValue(), r[1].GetStringValue()})
		}
		if b.IsLast {
			sawLast = true
			if b.Telemetry == nil {
				t.Error("expected non-nil Telemetry on final batch")
			}
		}
		return nil
	}, func() {
		close(drainDone)
	})
	if err != nil {
		t.Fatalf("executeStreamingSQL() unexpected error: %v", err)
	}
	<-drainDone

	wantRows := [][2]string{{"r0c0", "r0c1"}, {"r1c0", "r1c1"}, {"r2c0", "r2c1"}}
	if !slices.Equal(gotRows, wantRows) {
		t.Fatalf("decoded rows mismatch\n Want: %v\n  Got: %v", wantRows, gotRows)
	}
	if !sawLast {
		t.Fatal("expected final batch with IsLast=true")
	}
	if tel.AttemptCount != 1 {
		t.Fatalf("AttemptCount mismatch\n Want: 1\n  Got: %d", tel.AttemptCount)
	}
	if !tel.HasGFELatency || tel.GFELatencyMs != 7.5 {
		t.Fatalf("GFELatency mismatch\n Want: (true, 7.5)\n  Got: (%v, %v)", tel.HasGFELatency, tel.GFELatencyMs)
	}
	if !tel.HasAFELatency || tel.AFELatencyMs != 2.25 {
		t.Fatalf("AFELatency mismatch\n Want: (true, 2.25)\n  Got: (%v, %v)", tel.HasAFELatency, tel.AFELatencyMs)
	}
	if tel.RequestID == "" {
		t.Fatal("expected non-empty RequestID")
	}
}

func TestExecuteStreamingSQL_EmptyStream(t *testing.T) {
	t.Parallel()

	mock, addr := startMockServer(t)
	mock.setHandler(func(_ *sppb.ExecuteSqlRequest, srv sppb.Spanner_ExecuteStreamingSqlServer) error {
		return srv.Send(&sppb.PartialResultSet{
			Metadata: makeStreamMetadata("c0"),
			Last:     true,
		})
	})

	tr := newTestTransport(t, addr, 1)
	var batches []RawBatch
	_, err := tr.ExecuteStreamingSQL(context.Background(), StreamRequest{
		RequestBytes: mustMarshalSQLReq(t, &sppb.ExecuteSqlRequest{Session: testStreamSession, Sql: "SELECT 1 WHERE FALSE"}),
	}, func(b RawBatch) error {
		batches = append(batches, b)
		return nil
	})
	if err != nil {
		t.Fatalf("ExecuteStreamingSQL() unexpected error: %v", err)
	}
	if len(batches) != 1 {
		t.Fatalf("batch count mismatch\n Want: 1\n  Got: %d", len(batches))
	}
	if !batches[0].IsLast {
		t.Fatal("expected final batch with IsLast=true")
	}
	if len(batches[0].Rows) != 0 {
		t.Fatalf("row count mismatch\n Want: 0\n  Got: %d", len(batches[0].Rows))
	}
	if batches[0].Metadata == nil {
		t.Fatal("expected non-nil Metadata on empty stream")
	}
}

func TestExecuteStreamingSQL_DMLStats(t *testing.T) {
	t.Parallel()

	mock, addr := startMockServer(t)
	mock.setHandler(func(_ *sppb.ExecuteSqlRequest, srv sppb.Spanner_ExecuteStreamingSqlServer) error {
		return srv.Send(&sppb.PartialResultSet{
			Metadata: &sppb.ResultSetMetadata{
				Transaction: &sppb.Transaction{Id: []byte("dml-tx")},
			},
			Stats: &sppb.ResultSetStats{
				RowCount: &sppb.ResultSetStats_RowCountExact{RowCountExact: 5},
			},
			Last: true,
		})
	})

	tr := newTestTransport(t, addr, 1)
	var gotStats *sppb.ResultSetStats
	var gotTxID []byte
	_, err := tr.ExecuteStreamingSQL(context.Background(), StreamRequest{
		RequestBytes: mustMarshalSQLReq(t, &sppb.ExecuteSqlRequest{
			Session: testStreamSession,
			Sql:     "UPDATE T SET x = 1 WHERE TRUE",
			Seqno:   1,
		}),
	}, func(b RawBatch) error {
		if b.Stats != nil {
			gotStats = b.Stats
		}
		if b.Metadata != nil && b.Metadata.Transaction != nil {
			gotTxID = b.Metadata.Transaction.Id
		}
		return nil
	})
	if err != nil {
		t.Fatalf("ExecuteStreamingSQL(DML) unexpected error: %v", err)
	}
	if gotStats == nil || gotStats.GetRowCountExact() != 5 {
		t.Fatalf("DML stats mismatch\n Want: RowCountExact=5\n  Got: %v", gotStats)
	}
	if string(gotTxID) != "dml-tx" {
		t.Fatalf("DML transaction ID mismatch\n Want: %q\n  Got: %q", "dml-tx", string(gotTxID))
	}
}

func TestExecuteStreamingSQL_EOFTerminatedStreamWithoutLastFlag(t *testing.T) {
	t.Parallel()

	tr := &Transport{}
	client := newStaticStreamClient(
		fakeStreamItem{prs: &sppb.PartialResultSet{
			Metadata: makeStreamMetadata("c0"),
			Values:   []*proto3.Value{proto3.NewStringValue("r1")},
		}},
		fakeStreamItem{err: io.EOF},
	)

	var got []string
	var sawLast bool
	tel, err := tr.executeStreamingSQL(context.Background(), client, StreamRequest{}, func(b RawBatch) error {
		for _, r := range b.Rows {
			got = append(got, r[0].GetStringValue())
		}
		if b.IsLast {
			sawLast = true
		}
		return nil
	}, nil)
	if err != nil {
		t.Fatalf("executeStreamingSQL() unexpected error: %v", err)
	}
	if !sawLast {
		t.Fatal("expected IsLast=true on EOF final flush")
	}
	if !slices.Equal(got, []string{"r1"}) {
		t.Fatalf("rows mismatch\n Want: [r1]\n  Got: %v", got)
	}
	if tel.AttemptCount != 1 {
		t.Fatalf("AttemptCount mismatch\n Want: 1\n  Got: %d", tel.AttemptCount)
	}
}

func TestExecuteStreamingSQL_DoesNotEndCallerOTelSpanOnLast(t *testing.T) {
	t.Parallel()

	exporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	t.Cleanup(func() {
		if err := tp.Shutdown(context.Background()); err != nil {
			t.Errorf("TracerProvider.Shutdown failed: %v", err)
		}
	})

	ctx, span := tp.Tracer("test").Start(context.Background(), "caller-op")
	defer span.End()

	mock, addr := startMockServer(t)
	mock.setHandler(func(_ *sppb.ExecuteSqlRequest, srv sppb.Spanner_ExecuteStreamingSqlServer) error {
		return srv.Send(&sppb.PartialResultSet{
			Metadata: makeStreamMetadata("c0"),
			Values:   []*proto3.Value{proto3.NewStringValue("ok")},
			Last:     true,
		})
	})

	tr := newTestTransport(t, addr, 1)
	if _, err := tr.ExecuteStreamingSQL(ctx, StreamRequest{
		RequestBytes: mustMarshalSQLReq(t, &sppb.ExecuteSqlRequest{Session: testStreamSession, Sql: "SELECT 'ok'"}),
	}, nil); err != nil {
		t.Fatalf("ExecuteStreamingSQL() unexpected error: %v", err)
	}

	if !span.IsRecording() {
		t.Fatal("ExecuteStreamingSQL ended the caller's active OpenTelemetry span")
	}
	if ended := exporter.GetSpans(); len(ended) != 0 {
		t.Fatalf("exported spans before caller ends span\n Want: 0\n  Got: %d", len(ended))
	}
}

func TestExecuteStreamingSQL_BinaryResumeTokenBase64InAttemptsJSON(t *testing.T) {
	t.Parallel()

	binaryToken := []byte{0xff, 0xfe, 0x00, 0x80, 0xab}
	var attempts atomic.Int32
	var secondReq *sppb.ExecuteSqlRequest
	var mu sync.Mutex

	mock, addr := startMockServer(t)
	mock.setHandler(func(req *sppb.ExecuteSqlRequest, srv sppb.Spanner_ExecuteStreamingSqlServer) error {
		if attempts.Add(1) == 1 {
			if err := srv.SendHeader(metadata.Pairs("server-timing", "gfet4t7; dur=0, afe; dur=1.5")); err != nil {
				return err
			}
			if err := srv.Send(&sppb.PartialResultSet{
				Metadata: &sppb.ResultSetMetadata{
					RowType:     makeStreamMetadata("c0").RowType,
					Transaction: &sppb.Transaction{Id: []byte("inline-tx-9")},
				},
				Values:      []*proto3.Value{proto3.NewStringValue("r1")},
				ResumeToken: binaryToken,
			}); err != nil {
				return err
			}
			return status.Error(codes.Unavailable, "transient blip")
		}
		mu.Lock()
		secondReq = proto.CloneOf(req)
		mu.Unlock()
		return srv.Send(&sppb.PartialResultSet{
			Values: []*proto3.Value{proto3.NewStringValue("r2")},
			Last:   true,
		})
	})

	tr := newTestTransport(t, addr, 1)
	rawReq := mustMarshalSQLReq(t, &sppb.ExecuteSqlRequest{
		Session: testStreamSession,
		Sql:     "SELECT c0",
		Transaction: &sppb.TransactionSelector{
			Selector: &sppb.TransactionSelector_Begin{Begin: &sppb.TransactionOptions{}},
		},
	})

	tel, err := tr.ExecuteStreamingSQL(context.Background(), StreamRequest{
		RequestID:    "1.caller.1.1.5.1",
		RequestBytes: rawReq,
	}, nil)
	if err != nil {
		t.Fatalf("ExecuteStreamingSQL() unexpected error: %v", err)
	}
	if tel.AttemptCount != 2 {
		t.Fatalf("AttemptCount mismatch\n Want: 2\n  Got: %d", tel.AttemptCount)
	}
	if tel.RequestID != "1.caller.1.1.5.2" {
		t.Fatalf("RequestID mismatch\n Want: %q\n  Got: %q", "1.caller.1.1.5.2", tel.RequestID)
	}

	mu.Lock()
	gotSecond := secondReq
	mu.Unlock()
	if !bytes.Equal(gotSecond.GetResumeToken(), binaryToken) {
		t.Fatalf("retry ResumeToken mismatch\n Want: %x\n  Got: %x", binaryToken, gotSecond.GetResumeToken())
	}
	if gotTx := gotSecond.GetTransaction().GetId(); string(gotTx) != "inline-tx-9" {
		t.Fatalf("retry Transaction.Id mismatch\n Want: %q\n  Got: %q", "inline-tx-9", string(gotTx))
	}

	var parsed []attemptTelemetry
	if err := json.Unmarshal(tel.AttemptsJSON, &parsed); err != nil {
		t.Fatalf("json.Unmarshal(AttemptsJSON) failed: %v (raw=%s)", err, tel.AttemptsJSON)
	}
	if len(parsed) != 2 {
		t.Fatalf("AttemptsJSON length mismatch\n Want: 2\n  Got: %d", len(parsed))
	}
	if parsed[0].GFELatencyMs == nil || *parsed[0].GFELatencyMs != 0 {
		t.Fatalf("attempt 1 GFE latency mismatch\n Want: 0\n  Got: %v", parsed[0].GFELatencyMs)
	}
	if parsed[0].AFELatencyMs == nil || *parsed[0].AFELatencyMs != 1.5 {
		t.Fatalf("attempt 1 AFE latency mismatch\n Want: 1.5\n  Got: %v", parsed[0].AFELatencyMs)
	}
	if parsed[1].GFELatencyMs != nil {
		t.Fatalf("attempt 2 absent GFE latency mismatch\n Want: nil\n  Got: %v", *parsed[1].GFELatencyMs)
	}
	if !bytes.Equal(parsed[1].ResumeToken, binaryToken) {
		t.Fatalf("AttemptsJSON binary ResumeToken mismatch\n Want: %x\n  Got: %x", binaryToken, parsed[1].ResumeToken)
	}
}

func TestExecuteStreamingSQL_DirectPathUsedAndSkipTelemetry(t *testing.T) {
	t.Parallel()

	dpCtx := peer.NewContext(context.Background(), &peer.Peer{AuthInfo: testALTSAuthInfo{}})
	headerMD := metadata.Pairs("server-timing", "gfet4t7; dur=4.5, afe; dur=1.5")

	makeClient := func() ChannelClient {
		return &fakeChannelClient{
			streamFn: func(context.Context, *sppb.ExecuteSqlRequest, ...gax.CallOption) (sppb.Spanner_ExecuteStreamingSqlClient, error) {
				return &fakeExecuteStreamingClient{
					ctx:      dpCtx,
					headerMD: headerMD,
					items: []fakeStreamItem{
						{prs: &sppb.PartialResultSet{Metadata: makeStreamMetadata("c0"), Values: []*proto3.Value{proto3.NewStringValue("ok")}, Last: true}},
					},
				}, nil
			},
		}
	}

	tr := &Transport{}

	tests := []struct {
		name           string
		skipTelemetry  bool
		wantDirectPath bool
		wantHasGFE     bool
		wantGFEMs      float64
		wantHasAFE     bool
		wantAFEMs      float64
	}{
		{
			name:           "records DirectPathUsed and server timing when enabled",
			wantDirectPath: true,
			wantHasGFE:     true,
			wantGFEMs:      4.5,
			wantHasAFE:     true,
			wantAFEMs:      1.5,
		},
		{
			name:          "omits DirectPathUsed and server timing when SkipTelemetry is true",
			skipTelemetry: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			tel, err := tr.executeStreamingSQL(context.Background(), makeClient(), StreamRequest{
				Options: StreamOptions{SkipTelemetry: tc.skipTelemetry},
			}, nil, nil)
			if err != nil {
				t.Fatalf("executeStreamingSQL() unexpected error: %v", err)
			}
			if tel.DirectPathUsed != tc.wantDirectPath {
				t.Fatalf("DirectPathUsed mismatch\n Want: %v\n  Got: %v", tc.wantDirectPath, tel.DirectPathUsed)
			}
			if tel.HasGFELatency != tc.wantHasGFE || tel.GFELatencyMs != tc.wantGFEMs {
				t.Fatalf("GFELatency mismatch\n Want: (%v, %v)\n  Got: (%v, %v)", tc.wantHasGFE, tc.wantGFEMs, tel.HasGFELatency, tel.GFELatencyMs)
			}
			if tel.HasAFELatency != tc.wantHasAFE || tel.AFELatencyMs != tc.wantAFEMs {
				t.Fatalf("AFELatency mismatch\n Want: (%v, %v)\n  Got: (%v, %v)", tc.wantHasAFE, tc.wantAFEMs, tel.HasAFELatency, tel.AFELatencyMs)
			}
		})
	}
}

func TestExecuteStreamingSQL_PrecommitTokenSeqNumRules(t *testing.T) {
	t.Parallel()

	tr := &Transport{}
	client := newStaticStreamClient(
		fakeStreamItem{prs: &sppb.PartialResultSet{
			Metadata:       makeStreamMetadata("c0"),
			PrecommitToken: &sppb.MultiplexedSessionPrecommitToken{PrecommitToken: []byte("seq0-first"), SeqNum: 0},
			ResumeToken:    []byte("t1"),
		}},
		fakeStreamItem{prs: &sppb.PartialResultSet{
			PrecommitToken: &sppb.MultiplexedSessionPrecommitToken{PrecommitToken: []byte("seq0-dup"), SeqNum: 0},
			ResumeToken:    []byte("t2"),
		}},
		fakeStreamItem{prs: &sppb.PartialResultSet{
			PrecommitToken: &sppb.MultiplexedSessionPrecommitToken{PrecommitToken: []byte("seq2"), SeqNum: 2},
			ResumeToken:    []byte("t3"),
		}},
		fakeStreamItem{prs: &sppb.PartialResultSet{
			PrecommitToken: &sppb.MultiplexedSessionPrecommitToken{PrecommitToken: []byte("seq1-older"), SeqNum: 1},
			Last:           true,
		}},
	)

	var tokens []*sppb.MultiplexedSessionPrecommitToken
	_, err := tr.executeStreamingSQL(context.Background(), client, StreamRequest{
		Batch: StreamBatchConfig{FlushOnChunkBoundary: true},
	}, func(b RawBatch) error {
		if b.PrecommitToken != nil {
			tokens = append(tokens, b.PrecommitToken)
		}
		return nil
	}, nil)
	if err != nil {
		t.Fatalf("executeStreamingSQL() unexpected error: %v", err)
	}
	if len(tokens) != 2 {
		t.Fatalf("emitted precommit token count mismatch\n Want: 2\n  Got: %d", len(tokens))
	}
	if string(tokens[0].GetPrecommitToken()) != "seq0-first" || tokens[0].GetSeqNum() != 0 {
		t.Fatalf("first token mismatch\n Want: (seq0-first, 0)\n  Got: (%q, %d)", tokens[0].GetPrecommitToken(), tokens[0].GetSeqNum())
	}
	if string(tokens[1].GetPrecommitToken()) != "seq2" || tokens[1].GetSeqNum() != 2 {
		t.Fatalf("second token mismatch\n Want: (seq2, 2)\n  Got: (%q, %d)", tokens[1].GetPrecommitToken(), tokens[1].GetSeqNum())
	}
}

func TestExecuteStreamingSQL_MaxUncheckpointedChunksRetriesAtLimitAndResetsOnNewToken(t *testing.T) {
	t.Parallel()

	var attempts atomic.Int32
	var thirdReqToken []byte
	client := &fakeChannelClient{
		streamFn: func(ctx context.Context, req *sppb.ExecuteSqlRequest, _ ...gax.CallOption) (sppb.Spanner_ExecuteStreamingSqlClient, error) {
			switch attempts.Add(1) {
			case 1:
				// 2 uncheckpointed chunks (== limit 2): must remain retryable.
				return &fakeExecuteStreamingClient{
					ctx: ctx,
					items: []fakeStreamItem{
						{prs: &sppb.PartialResultSet{Metadata: makeStreamMetadata("c0"), Values: []*proto3.Value{proto3.NewStringValue("a")}}},
						{prs: &sppb.PartialResultSet{Values: []*proto3.Value{proto3.NewStringValue("b")}}},
						{err: status.Error(codes.Unavailable, "retry at limit 2")},
					},
				}, nil
			case 2:
				// "t1" resets the counter; 2 more uncheckpointed chunks ("c", "d") must still be retryable.
				return &fakeExecuteStreamingClient{
					ctx: ctx,
					items: []fakeStreamItem{
						{prs: &sppb.PartialResultSet{Metadata: makeStreamMetadata("c0"), Values: []*proto3.Value{proto3.NewStringValue("a")}}},
						{prs: &sppb.PartialResultSet{Values: []*proto3.Value{proto3.NewStringValue("b")}, ResumeToken: []byte("t1")}},
						{prs: &sppb.PartialResultSet{Values: []*proto3.Value{proto3.NewStringValue("c")}}},
						{prs: &sppb.PartialResultSet{Values: []*proto3.Value{proto3.NewStringValue("d")}}},
						{err: status.Error(codes.Unavailable, "retry after token reset")},
					},
				}, nil
			default:
				thirdReqToken = bytes.Clone(req.GetResumeToken())
				return &fakeExecuteStreamingClient{
					ctx: ctx,
					items: []fakeStreamItem{
						{prs: &sppb.PartialResultSet{Values: []*proto3.Value{proto3.NewStringValue("c")}}},
						{prs: &sppb.PartialResultSet{Values: []*proto3.Value{proto3.NewStringValue("d")}}},
						{prs: &sppb.PartialResultSet{Values: []*proto3.Value{proto3.NewStringValue("e")}, ResumeToken: []byte("t2"), Last: true}},
					},
				}, nil
			}
		},
	}

	tr := &Transport{}
	var got []string
	tel, err := tr.executeStreamingSQL(context.Background(), client, StreamRequest{
		Batch: StreamBatchConfig{MaxUncheckpointedChunks: 2},
	}, func(b RawBatch) error {
		for _, r := range b.Rows {
			got = append(got, r[0].GetStringValue())
		}
		return nil
	}, nil)
	if err != nil {
		t.Fatalf("executeStreamingSQL() unexpected error: %v", err)
	}
	if tel.AttemptCount != 3 {
		t.Fatalf("AttemptCount mismatch\n Want: 3\n  Got: %d", tel.AttemptCount)
	}
	if string(thirdReqToken) != "t1" {
		t.Fatalf("attempt 3 ResumeToken mismatch\n Want: %q\n  Got: %q", "t1", string(thirdReqToken))
	}
	if want := []string{"a", "b", "c", "d", "e"}; !slices.Equal(got, want) {
		t.Fatalf("rows mismatch\n Want: %v\n  Got: %v", want, got)
	}
}

func TestExecuteStreamingSQL_MaxUncheckpointedChunksStopsRetryingPastLimit(t *testing.T) {
	t.Parallel()

	var attempts atomic.Int32
	client := &fakeChannelClient{
		streamFn: func(ctx context.Context, _ *sppb.ExecuteSqlRequest, _ ...gax.CallOption) (sppb.Spanner_ExecuteStreamingSqlClient, error) {
			attempts.Add(1)
			return &fakeExecuteStreamingClient{
				ctx: ctx,
				items: []fakeStreamItem{
					{prs: &sppb.PartialResultSet{Metadata: makeStreamMetadata("c0"), Values: []*proto3.Value{proto3.NewStringValue("a")}}},
					{prs: &sppb.PartialResultSet{Values: []*proto3.Value{proto3.NewStringValue("b")}}},
					{prs: &sppb.PartialResultSet{Values: []*proto3.Value{proto3.NewStringValue("c")}}},
					{err: status.Error(codes.Unavailable, "past limit 2")},
				},
			}, nil
		},
	}

	tr := &Transport{}
	tel, err := tr.executeStreamingSQL(context.Background(), client, StreamRequest{
		Batch: StreamBatchConfig{MaxUncheckpointedChunks: 2},
	}, nil, nil)
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("error code mismatch\n Want: %v\n  Got: %v", codes.Unavailable, status.Code(err))
	}
	if attempts.Load() != 1 || tel.AttemptCount != 1 {
		t.Fatalf("attempt count mismatch\n Want: (rpc=1, tel=1)\n  Got: (rpc=%d, tel=%d)", attempts.Load(), tel.AttemptCount)
	}
}

func TestExecuteStreamingSQL_UntimedRetryBudgetAbortsWhenRetryInfoExceedsBudget(t *testing.T) {
	t.Parallel()

	longRetryErr := mustRetryInfoErr(t, codes.Unavailable, "overloaded", 30*time.Second)
	var attempts atomic.Int32
	client := &fakeChannelClient{
		streamFn: func(context.Context, *sppb.ExecuteSqlRequest, ...gax.CallOption) (sppb.Spanner_ExecuteStreamingSqlClient, error) {
			attempts.Add(1)
			return nil, longRetryErr
		},
	}

	tr := &Transport{}
	tel, gotErr := tr.executeStreamingSQL(context.Background(), client, StreamRequest{
		Retry: RetrySettings{UntimedRetryBudget: time.Second},
	}, nil, nil)
	if status.Code(gotErr) != codes.Unavailable {
		t.Fatalf("error code mismatch\n Want: %v\n  Got: %v", codes.Unavailable, status.Code(gotErr))
	}
	if attempts.Load() != 1 || tel.AttemptCount != 1 {
		t.Fatalf("attempt count mismatch\n Want: (rpc=1, tel=1)\n  Got: (rpc=%d, tel=%d)", attempts.Load(), tel.AttemptCount)
	}
}

func TestExecuteStreamingSQL_UntimedRetryBudgetIgnoredWhenTimeoutSet(t *testing.T) {
	t.Parallel()

	shortRetryErr := mustRetryInfoErr(t, codes.Unavailable, "brief", 5*time.Millisecond)
	var attempts atomic.Int32
	client := &fakeChannelClient{
		streamFn: func(ctx context.Context, _ *sppb.ExecuteSqlRequest, _ ...gax.CallOption) (sppb.Spanner_ExecuteStreamingSqlClient, error) {
			if attempts.Add(1) == 1 {
				return nil, shortRetryErr
			}
			return &fakeExecuteStreamingClient{
				ctx: ctx,
				items: []fakeStreamItem{
					{prs: &sppb.PartialResultSet{Metadata: makeStreamMetadata("c0"), Values: []*proto3.Value{proto3.NewStringValue("ok")}, Last: true}},
				},
			}, nil
		},
	}

	tr := &Transport{}
	tel, gotErr := tr.executeStreamingSQL(context.Background(), client, StreamRequest{
		Retry: RetrySettings{
			HasTimeout:         true,
			Timeout:            5 * time.Second,
			UntimedRetryBudget: time.Nanosecond, // must be ignored because positive Timeout is set
		},
	}, nil, nil)
	if gotErr != nil {
		t.Fatalf("executeStreamingSQL() unexpected error: %v", gotErr)
	}
	if tel.AttemptCount != 2 {
		t.Fatalf("AttemptCount mismatch\n Want: 2\n  Got: %d", tel.AttemptCount)
	}
}

func TestExecuteStreamingSQL_DeadlineExpiryDuringRetryBackoff(t *testing.T) {
	t.Parallel()

	longRetryErr := mustRetryInfoErr(t, codes.Unavailable, "overloaded", 30*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	client := &fakeChannelClient{
		streamFn: func(rpcCtx context.Context, _ *sppb.ExecuteSqlRequest, _ ...gax.CallOption) (sppb.Spanner_ExecuteStreamingSqlClient, error) {
			return &fakeExecuteStreamingClient{
				ctx:      peer.NewContext(rpcCtx, &peer.Peer{AuthInfo: testALTSAuthInfo{}}),
				headerMD: metadata.Pairs("server-timing", "gfet4t7; dur=9.0"),
				trailer:  metadata.Pairs("x-stale-trailer", "attempt1"),
				items: []fakeStreamItem{
					{prs: &sppb.PartialResultSet{
						Metadata: &sppb.ResultSetMetadata{
							RowType:     makeStreamMetadata("c0").RowType,
							Transaction: &sppb.Transaction{Id: []byte("tx-before-timeout")},
						},
						PrecommitToken: &sppb.MultiplexedSessionPrecommitToken{PrecommitToken: []byte("pc-1"), SeqNum: 1},
						Values:         []*proto3.Value{proto3.NewStringValue("uncheckpointed-row")},
					}},
					{err: longRetryErr},
				},
			}, nil
		},
	}

	tr := &Transport{}
	var emittedRows int
	var sawTxID, sawToken []byte
	tel, gotErr := tr.executeStreamingSQL(ctx, client, StreamRequest{}, func(b RawBatch) error {
		emittedRows += len(b.Rows)
		if b.Metadata != nil && b.Metadata.Transaction != nil {
			sawTxID = b.Metadata.Transaction.Id
		}
		if b.PrecommitToken != nil {
			sawToken = b.PrecommitToken.GetPrecommitToken()
		}
		return nil
	}, nil)
	if status.Code(gotErr) != codes.DeadlineExceeded {
		t.Fatalf("error code mismatch\n Want: %v\n  Got: %v", codes.DeadlineExceeded, status.Code(gotErr))
	}
	if emittedRows != 0 {
		t.Fatalf("uncheckpointed rows must not be emitted on abort\n Want: 0\n  Got: %d", emittedRows)
	}
	if string(sawTxID) != "tx-before-timeout" {
		t.Fatalf("abort metadata tx ID mismatch\n Want: %q\n  Got: %q", "tx-before-timeout", string(sawTxID))
	}
	if string(sawToken) != "pc-1" {
		t.Fatalf("abort precommit token mismatch\n Want: %q\n  Got: %q", "pc-1", string(sawToken))
	}
	if len(tel.ErrorTrailers) != 0 {
		t.Fatalf("expected stale Attempt 1 trailers cleared on backoff timeout, got %v", tel.ErrorTrailers)
	}
	if tel.HasGFELatency {
		t.Fatal("expected stale Attempt 1 GFE latency cleared on backoff timeout")
	}
	if tel.DirectPathUsed {
		t.Fatal("expected stale Attempt 1 DirectPathUsed cleared on backoff timeout")
	}
}

func TestExecuteStreamingSQL_RemoteCanceledKeepsMetadataAndTrailers(t *testing.T) {
	t.Parallel()

	client := &fakeChannelClient{
		streamFn: func(ctx context.Context, _ *sppb.ExecuteSqlRequest, _ ...gax.CallOption) (sppb.Spanner_ExecuteStreamingSqlClient, error) {
			return &fakeExecuteStreamingClient{
				ctx:     ctx,
				trailer: metadata.Pairs("x-reason", "server-abort"),
				items: []fakeStreamItem{
					{prs: &sppb.PartialResultSet{
						Metadata: &sppb.ResultSetMetadata{
							RowType:     makeStreamMetadata("c0").RowType,
							Transaction: &sppb.Transaction{Id: []byte("remote-cancel-tx")},
						},
						Values: []*proto3.Value{proto3.NewStringValue("never-emit")},
					}},
					{err: status.Error(codes.Canceled, "server canceled")},
				},
			}, nil
		},
	}

	tr := &Transport{}
	var emittedRows int
	var gotTxID []byte
	tel, err := tr.executeStreamingSQL(context.Background(), client, StreamRequest{
		RequestID: "1.caller.1.1.9.1",
	}, func(b RawBatch) error {
		emittedRows += len(b.Rows)
		if b.Metadata != nil && b.Metadata.Transaction != nil {
			gotTxID = b.Metadata.Transaction.Id
		}
		return nil
	}, nil)
	if status.Code(err) != codes.Canceled {
		t.Fatalf("error code mismatch\n Want: %v\n  Got: %v", codes.Canceled, status.Code(err))
	}
	if tel.RequestID != "1.caller.1.1.9.1" {
		t.Fatalf("RequestID mismatch\n Want: %q\n  Got: %q", "1.caller.1.1.9.1", tel.RequestID)
	}
	if got := tel.ErrorTrailers["x-reason"]; !slices.Equal(got, []string{"server-abort"}) {
		t.Fatalf("ErrorTrailers mismatch\n Want: [server-abort]\n  Got: %v", got)
	}
	if emittedRows != 0 {
		t.Fatalf("emittedRows mismatch\n Want: 0\n  Got: %d", emittedRows)
	}
	if string(gotTxID) != "remote-cancel-tx" {
		t.Fatalf("abort tx ID mismatch\n Want: %q\n  Got: %q", "remote-cancel-tx", string(gotTxID))
	}
}

func TestExecuteStreamingSQL_LocalCanceledClearsRequestIDAndOmitsTrailers(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	client := &fakeChannelClient{
		streamFn: func(rpcCtx context.Context, _ *sppb.ExecuteSqlRequest, _ ...gax.CallOption) (sppb.Spanner_ExecuteStreamingSqlClient, error) {
			cancel()
			return &fakeExecuteStreamingClient{
				ctx:     rpcCtx,
				trailer: metadata.Pairs("x-reason", "should-omit"),
				items: []fakeStreamItem{
					{prs: &sppb.PartialResultSet{
						Metadata: &sppb.ResultSetMetadata{
							RowType:     makeStreamMetadata("c0").RowType,
							Transaction: &sppb.Transaction{Id: []byte("local-cancel-tx")},
						},
					}},
					{err: status.Error(codes.Canceled, "context canceled")},
				},
			}, nil
		},
	}

	tr := &Transport{}
	batchCalled := false
	tel, err := tr.executeStreamingSQL(ctx, client, StreamRequest{
		RequestID: "1.caller.1.1.9.1",
	}, func(RawBatch) error {
		batchCalled = true
		return nil
	}, nil)
	if status.Code(err) != codes.Canceled {
		t.Fatalf("error code mismatch\n Want: %v\n  Got: %v", codes.Canceled, status.Code(err))
	}
	if tel.RequestID != "" {
		t.Fatalf("RequestID mismatch on local cancel\n Want: %q\n  Got: %q", "", tel.RequestID)
	}
	if len(tel.ErrorTrailers) != 0 {
		t.Fatalf("expected no ErrorTrailers on local cancel, got %v", tel.ErrorTrailers)
	}
	if batchCalled {
		t.Fatal("expected onBatch not to be called on local cancel")
	}
}

func TestExecuteStreamingSQL_SyncRPCErrorPreservesStatusDetails(t *testing.T) {
	t.Parallel()

	wantSt, err := status.New(codes.PermissionDenied, "denied").WithDetails(&errdetails.ErrorInfo{Reason: "IAM_DENIED"})
	if err != nil {
		t.Fatalf("WithDetails failed: %v", err)
	}
	client := &fakeChannelClient{
		streamFn: func(context.Context, *sppb.ExecuteSqlRequest, ...gax.CallOption) (sppb.Spanner_ExecuteStreamingSqlClient, error) {
			return nil, wantSt.Err()
		},
	}

	tr := &Transport{}
	tel, gotErr := tr.executeStreamingSQL(context.Background(), client, StreamRequest{
		RequestID: "1.caller.1.1.2.1",
	}, nil, nil)
	if status.Code(gotErr) != codes.PermissionDenied {
		t.Fatalf("error code mismatch\n Want: %v\n  Got: %v", codes.PermissionDenied, status.Code(gotErr))
	}
	if details := status.Convert(gotErr).Details(); len(details) != 1 {
		t.Fatalf("expected lossless status.Details() on returned error\n Want: 1 detail\n  Got: %v", details)
	}
	if tel.RequestID != "1.caller.1.1.2.1" {
		t.Fatalf("RequestID mismatch\n Want: %q\n  Got: %q", "1.caller.1.1.2.1", tel.RequestID)
	}
}

func TestExecuteStreamingSQL_PreCanceledAndUninitializedTransport(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	var nilTr *Transport
	if _, err := nilTr.ExecuteStreamingSQL(ctx, StreamRequest{}, nil); !errors.Is(err, ErrTransportClosed) {
		t.Fatalf("nil Transport error mismatch\n Want: %v\n  Got: %v", ErrTransportClosed, err)
	}
	if _, err := (&Transport{}).ExecuteStreamingSQL(ctx, StreamRequest{}, nil); !errors.Is(err, ErrTransportClosed) {
		t.Fatalf("uninitialized Transport error mismatch\n Want: %v\n  Got: %v", ErrTransportClosed, err)
	}

	_, addr := startMockServer(t)
	tr := newTestTransport(t, addr, 1)
	if _, err := tr.ExecuteStreamingSQL(ctx, StreamRequest{}, nil); status.Code(err) != codes.Canceled {
		t.Fatalf("canceled ctx error code mismatch\n Want: %v\n  Got: %v", codes.Canceled, status.Code(err))
	}
}

func TestExecuteStreamingSQL_PickClientFailure(t *testing.T) {
	t.Parallel()

	_, addr := startMockServer(t)
	tr, err := NewTransport(context.Background(), ClientConfig{
		Endpoint:  addr,
		PlainText: true,
		DynamicChannelPoolConfig: DynamicChannelPoolConfig{
			DCPEnabled:         true,
			DCPInitialChannels: 1,
			DCPMinChannels:     1,
			DCPMaxChannels:     2,
		},
	})
	if err != nil {
		t.Fatalf("NewTransport failed: %v", err)
	}
	t.Cleanup(func() {
		if err := tr.Close(); err != nil {
			t.Errorf("Transport.Close failed: %v", err)
		}
	})
	tr.dcp.GetEntries()[0].State.Store(transport.DCPStateDraining)

	if _, err := tr.ExecuteStreamingSQL(context.Background(), StreamRequest{}, nil); !errors.Is(err, transport.ErrDCPNoEntries) {
		t.Fatalf("PickClient failure mismatch\n Want: %v\n  Got: %v", transport.ErrDCPNoEntries, err)
	}
}

func TestExecuteStreamingSQL_RequestIDHeaderInjectorFailures(t *testing.T) {
	t.Parallel()

	wantErr := status.Error(codes.Internal, "injector failed")
	tr := &Transport{}

	tel, err := tr.executeStreamingSQL(context.Background(), &fakeChannelClient{
		injectorFn: func(context.Context) (*requestid.Wrap, error) { return nil, wantErr },
	}, StreamRequest{}, nil, nil)
	if !errors.Is(err, wantErr) {
		t.Fatalf("injector error mismatch\n Want: %v\n  Got: %v", wantErr, err)
	}
	if tel.RequestID != "" {
		t.Fatalf("RequestID mismatch\n Want: %q\n  Got: %q", "", tel.RequestID)
	}

	_, nilErr := tr.executeStreamingSQL(context.Background(), &fakeChannelClient{
		injectorFn: func(context.Context) (*requestid.Wrap, error) { return nil, nil },
	}, StreamRequest{}, nil, nil)
	if status.Code(nilErr) != codes.Internal {
		t.Fatalf("nil injector error code mismatch\n Want: %v\n  Got: %v", codes.Internal, status.Code(nilErr))
	}
}

func TestExecuteStreamingSQL_MidRecvTransportClose(t *testing.T) {
	t.Parallel()

	tr := &Transport{}
	var attempts atomic.Int32
	client := &fakeChannelClient{
		streamFn: func(ctx context.Context, _ *sppb.ExecuteSqlRequest, _ ...gax.CallOption) (sppb.Spanner_ExecuteStreamingSqlClient, error) {
			attempts.Add(1)
			return &fakeExecuteStreamingClient{
				ctx: ctx,
				onRecv: func(int) {
					if err := tr.Close(); err != nil {
						t.Errorf("Transport.Close failed: %v", err)
					}
				},
				items: []fakeStreamItem{{err: status.Error(codes.Unavailable, "connection closing")}},
			}, nil
		},
	}

	tel, gotErr := tr.executeStreamingSQL(context.Background(), client, StreamRequest{
		RequestID: "1.caller.1.1.6.1",
	}, nil, nil)
	if !errors.Is(gotErr, ErrTransportClosed) {
		t.Fatalf("error mismatch\n Want: %v\n  Got: %v", ErrTransportClosed, gotErr)
	}
	if tel.RequestID != "" {
		t.Fatalf("RequestID mismatch on mid-Recv Close\n Want: %q\n  Got: %q", "", tel.RequestID)
	}
	if attempts.Load() != 1 || tel.AttemptCount != 1 {
		t.Fatalf("attempt count mismatch\n Want: (rpc=1, tel=1)\n  Got: (rpc=%d, tel=%d)", attempts.Load(), tel.AttemptCount)
	}
}

func TestExecuteStreamingSQL_MidRetryTransportCloseAbortsBackoffImmediately(t *testing.T) {
	t.Parallel()

	tr := &Transport{}
	longRetryErr := mustRetryInfoErr(t, codes.Unavailable, "retry later", 30*time.Second)
	var closedOnce atomic.Bool
	client := &fakeChannelClient{
		streamFn: func(ctx context.Context, _ *sppb.ExecuteSqlRequest, _ ...gax.CallOption) (sppb.Spanner_ExecuteStreamingSqlClient, error) {
			return &fakeExecuteStreamingClient{
				ctx:   ctx,
				items: []fakeStreamItem{{err: longRetryErr}},
				onHeader: func() {
					// Close right after Attempt 1 fails (before 30s backoff sleep completes);
					// Transport.Close must interrupt backoff immediately without sleeping 30s.
					if closedOnce.CompareAndSwap(false, true) {
						if err := tr.Close(); err != nil {
							t.Errorf("Transport.Close failed: %v", err)
						}
					}
				},
			}, nil
		},
	}

	tel, gotErr := tr.executeStreamingSQL(context.Background(), client, StreamRequest{
		RequestID: "1.caller.1.1.7.1",
	}, nil, nil)
	if !errors.Is(gotErr, ErrTransportClosed) {
		t.Fatalf("error mismatch\n Want: %v\n  Got: %v", ErrTransportClosed, gotErr)
	}
	if tel.RequestID != "" {
		t.Fatalf("mid-retry Close must not stamp Attempt 1 RequestID\n Want: %q\n  Got: %q", "", tel.RequestID)
	}
	if tel.AttemptCount != 1 {
		t.Fatalf("AttemptCount mismatch\n Want: 1\n  Got: %d", tel.AttemptCount)
	}
}

func TestExecuteStreamingSQL_MidStreamOnBatchErrorPropagatesAndStopsStream(t *testing.T) {
	t.Parallel()

	wantErr := errors.New("consumer stopped early")
	client := newStaticStreamClient(
		fakeStreamItem{prs: &sppb.PartialResultSet{
			Metadata:    makeStreamMetadata("c0"),
			Values:      []*proto3.Value{proto3.NewStringValue("r1")},
			ResumeToken: []byte("t1"),
		}},
		fakeStreamItem{prs: &sppb.PartialResultSet{
			Values: []*proto3.Value{proto3.NewStringValue("r2")},
			Last:   true,
		}},
	)

	tr := &Transport{}
	tel, gotErr := tr.executeStreamingSQL(context.Background(), client, StreamRequest{
		RequestID: "1.caller.1.1.8.1",
		Batch:     StreamBatchConfig{BatchRowSize: 1},
	}, func(RawBatch) error {
		return wantErr
	}, nil)
	if !errors.Is(gotErr, wantErr) {
		t.Fatalf("onBatch error mismatch\n Want: %v\n  Got: %v", wantErr, gotErr)
	}
	if tel.RequestID != "1.caller.1.1.8.1" {
		t.Fatalf("RequestID mismatch\n Want: %q\n  Got: %q", "1.caller.1.1.8.1", tel.RequestID)
	}
}

func TestExecuteStreamingSQL_MidStreamOnBatchCanceledClearsRequestID(t *testing.T) {
	t.Parallel()

	client := newStaticStreamClient(
		fakeStreamItem{prs: &sppb.PartialResultSet{
			Metadata: makeStreamMetadata("c0"),
			Values:   []*proto3.Value{proto3.NewStringValue("r1")},
			Last:     true,
		}},
	)

	tr := &Transport{}
	tel, gotErr := tr.executeStreamingSQL(context.Background(), client, StreamRequest{
		RequestID: "1.caller.1.1.8.1",
	}, func(RawBatch) error {
		return context.Canceled
	}, nil)
	if !errors.Is(gotErr, context.Canceled) {
		t.Fatalf("error mismatch\n Want: %v\n  Got: %v", context.Canceled, gotErr)
	}
	if tel.RequestID != "" {
		t.Fatalf("RequestID mismatch on canceled onBatch\n Want: %q\n  Got: %q", "", tel.RequestID)
	}
}

func TestExecuteStreamingSQL_PostLoopEOFOnBatchError(t *testing.T) {
	t.Parallel()

	wantErr := errors.New("consumer callback failed at EOF")
	client := newStaticStreamClient(
		fakeStreamItem{prs: &sppb.PartialResultSet{
			Metadata: makeStreamMetadata("c0"),
			Values:   []*proto3.Value{proto3.NewStringValue("r1")},
		}},
		fakeStreamItem{err: io.EOF},
	)

	tr := &Transport{}
	_, gotErr := tr.executeStreamingSQL(context.Background(), client, StreamRequest{}, func(b RawBatch) error {
		if !b.IsLast {
			t.Error("expected final EOF flush to have IsLast=true")
		}
		return wantErr
	}, nil)
	if !errors.Is(gotErr, wantErr) {
		t.Fatalf("post-loop onBatch error mismatch\n Want: %v\n  Got: %v", wantErr, gotErr)
	}
}

func TestExecuteStreamingSQL_DecodeErrorFlushesPendingMetadataWithoutBrokenStats(t *testing.T) {
	t.Parallel()

	client := newStaticStreamClient(
		fakeStreamItem{prs: &sppb.PartialResultSet{
			Metadata: &sppb.ResultSetMetadata{
				RowType:     makeStreamMetadata("c0").RowType,
				Transaction: &sppb.Transaction{Id: []byte("tx-before-decode-err")},
			},
			PrecommitToken: &sppb.MultiplexedSessionPrecommitToken{PrecommitToken: []byte("pc-ok"), SeqNum: 1},
			Values:         []*proto3.Value{proto3.NewStringValue("ok-part")},
			ChunkedValue:   true,
			ResumeToken:    []byte("t1"),
		}},
		// Incompatible null continuation for a chunked string value with Stats attached.
		fakeStreamItem{prs: &sppb.PartialResultSet{
			Values: []*proto3.Value{proto3.NewNullValue()},
			Stats:  &sppb.ResultSetStats{RowCount: &sppb.ResultSetStats_RowCountExact{RowCountExact: 99}},
			Last:   true,
		}},
	)

	tr := &Transport{}
	var gotTxID, gotToken []byte
	var gotStats *sppb.ResultSetStats
	_, gotErr := tr.executeStreamingSQL(context.Background(), client, StreamRequest{}, func(b RawBatch) error {
		if b.Metadata != nil && b.Metadata.Transaction != nil {
			gotTxID = b.Metadata.Transaction.Id
		}
		if b.PrecommitToken != nil {
			gotToken = b.PrecommitToken.GetPrecommitToken()
		}
		if b.Stats != nil {
			gotStats = b.Stats
		}
		return nil
	}, nil)
	if status.Code(gotErr) != codes.FailedPrecondition {
		t.Fatalf("error code mismatch\n Want: %v\n  Got: %v", codes.FailedPrecondition, status.Code(gotErr))
	}
	if string(gotTxID) != "tx-before-decode-err" {
		t.Fatalf("flushed metadata tx ID mismatch\n Want: %q\n  Got: %q", "tx-before-decode-err", string(gotTxID))
	}
	if string(gotToken) != "pc-ok" {
		t.Fatalf("flushed precommit token mismatch\n Want: %q\n  Got: %q", "pc-ok", string(gotToken))
	}
	if gotStats != nil {
		t.Fatalf("broken chunk Stats must not be flushed on decode error, got %v", gotStats)
	}
}

func TestExecuteStreamingSQL_MalformedRequestBytesOnRetry(t *testing.T) {
	t.Parallel()

	var attempts atomic.Int32
	client := &fakeChannelClient{
		streamFn: func(ctx context.Context, _ *sppb.ExecuteSqlRequest, _ ...gax.CallOption) (sppb.Spanner_ExecuteStreamingSqlClient, error) {
			if attempts.Add(1) == 1 {
				return &fakeExecuteStreamingClient{
					ctx: ctx,
					items: []fakeStreamItem{
						{prs: &sppb.PartialResultSet{Metadata: makeStreamMetadata("c0"), ResumeToken: []byte("t1")}},
						{err: status.Error(codes.Unavailable, "trigger retry")},
					},
				}, nil
			}
			t.Fatal("ExecuteStreamingSql should not be called when unmarshaling RequestBytes fails")
			return nil, nil
		},
	}

	tr := &Transport{}
	tel, gotErr := tr.executeStreamingSQL(context.Background(), client, StreamRequest{
		RequestID:    "1.caller.1.1.3.1",
		RequestBytes: []byte{0xff, 0xff, 0xff},
	}, nil, nil)
	if status.Code(gotErr) != codes.InvalidArgument {
		t.Fatalf("error code mismatch\n Want: %v\n  Got: %v", codes.InvalidArgument, status.Code(gotErr))
	}
	// Pre-attempt unmarshal failure must not inflate AttemptCount or stamp Attempt 2's RequestID.
	if tel.AttemptCount != 1 {
		t.Fatalf("AttemptCount mismatch\n Want: 1\n  Got: %d", tel.AttemptCount)
	}
	if tel.RequestID != "" {
		t.Fatalf("RequestID mismatch on pre-attempt unmarshal error\n Want: %q\n  Got: %q", "", tel.RequestID)
	}
}

func TestExecuteStreamingSQL_EarlyEOFMidRow(t *testing.T) {
	t.Parallel()

	client := newStaticStreamClient(
		fakeStreamItem{prs: &sppb.PartialResultSet{
			Metadata: makeStreamMetadata("c0", "c1"),
			Values:   []*proto3.Value{proto3.NewStringValue("only-col0")},
		}},
		fakeStreamItem{err: io.EOF},
	)

	tr := &Transport{}
	_, gotErr := tr.executeStreamingSQL(context.Background(), client, StreamRequest{}, nil, nil)
	if !errors.Is(gotErr, stream.ErrEarlyReadEnd) {
		t.Fatalf("early EOF error mismatch\n Want: %v\n  Got: %v", stream.ErrEarlyReadEnd, gotErr)
	}
}

func TestExecuteStreamingSQL_ConcurrentStreamsOnSharedTransport(t *testing.T) {
	t.Parallel()

	mock, addr := startMockServer(t)
	mock.setHandler(func(req *sppb.ExecuteSqlRequest, srv sppb.Spanner_ExecuteStreamingSqlServer) error {
		return srv.Send(&sppb.PartialResultSet{
			Metadata: makeStreamMetadata("sql"),
			Values:   []*proto3.Value{proto3.NewStringValue(req.GetSql())},
			Last:     true,
		})
	})

	tr := newTestTransport(t, addr, 2)
	const concurrency = 16
	var wg sync.WaitGroup
	wg.Add(concurrency)
	for i := 0; i < concurrency; i++ {
		wantSQL := fmt.Sprintf("SELECT %d", i)
		rawReq := mustMarshalSQLReq(t, &sppb.ExecuteSqlRequest{Session: testStreamSession, Sql: wantSQL})
		go func(id int, wantSQL string, rawReq []byte) {
			defer wg.Done()
			var gotSQL string
			_, err := tr.ExecuteStreamingSQL(context.Background(), StreamRequest{
				RequestBytes: rawReq,
			}, func(b RawBatch) error {
				if len(b.Rows) == 1 {
					gotSQL = b.Rows[0][0].GetStringValue()
				}
				return nil
			})
			if err != nil {
				t.Errorf("stream %d failed: %v", id, err)
				return
			}
			if gotSQL != wantSQL {
				t.Errorf("stream %d SQL mismatch\n Want: %q\n  Got: %q", id, wantSQL, gotSQL)
			}
		}(i, wantSQL, rawReq)
	}
	wg.Wait()
}

func benchmarkExecuteStreamingSQL(b *testing.B, items []fakeStreamItem, wantRows int) {
	b.Helper()

	rawReq := mustMarshalSQLReq(b, &sppb.ExecuteSqlRequest{Session: testStreamSession, Sql: "SELECT id, payload"})
	tr := &Transport{}
	client := newStaticStreamClient(items...)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rows := 0
		if _, err := tr.executeStreamingSQL(context.Background(), client, StreamRequest{
			RequestBytes: rawReq,
			Options:      StreamOptions{SkipTelemetry: true},
		}, func(batch RawBatch) error {
			rows += len(batch.Rows)
			return nil
		}, nil); err != nil {
			b.Fatal(err)
		}
		if rows != wantRows {
			b.Fatalf("rows mismatch\n Want: %d\n  Got: %d", wantRows, rows)
		}
	}
}

func makeBenchmarkRowValues(numRows int) []*proto3.Value {
	vals := make([]*proto3.Value, numRows*2)
	for i := 0; i < numRows; i++ {
		vals[2*i] = proto3.NewStringValue("id")
		vals[2*i+1] = proto3.NewStringValue("payload")
	}
	return vals
}

func BenchmarkExecuteStreamingSQL_SingleChunk(b *testing.B) {
	const numRows = 100
	items := []fakeStreamItem{{
		prs: &sppb.PartialResultSet{
			Metadata: makeStreamMetadata("id", "payload"),
			Values:   makeBenchmarkRowValues(numRows),
			Last:     true,
		},
	}}
	benchmarkExecuteStreamingSQL(b, items, numRows)
}

func BenchmarkExecuteStreamingSQL_MidRowSplits(b *testing.B) {
	// 2 columns per row, split across 3 chunks ending mid-row (51, 50, 99 values = 100 rows).
	const numRows = 100
	all := makeBenchmarkRowValues(numRows)
	items := []fakeStreamItem{
		{prs: &sppb.PartialResultSet{Metadata: makeStreamMetadata("id", "payload"), Values: all[:51], ResumeToken: []byte("t1")}},
		{prs: &sppb.PartialResultSet{Values: all[51:101], ResumeToken: []byte("t2")}},
		{prs: &sppb.PartialResultSet{Values: all[101:], Last: true}},
	}
	benchmarkExecuteStreamingSQL(b, items, numRows)
}
