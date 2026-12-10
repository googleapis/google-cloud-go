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

package spanner

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sppb "cloud.google.com/go/spanner/apiv1/spannerpb"
	"cloud.google.com/go/spanner/internal/requestid"
	"cloud.google.com/go/spanner/internal/sharedcore"
	"cloud.google.com/go/spanner/internal/transport"
	"github.com/googleapis/gax-go/v2"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	proto3 "google.golang.org/protobuf/types/known/structpb"
)

var defaultSQLReqBytes, _ = proto.Marshal(&sppb.ExecuteSqlRequest{Sql: "SELECT c"})

type mockSharedCoreStreamServer struct {
	sppb.UnimplementedSpannerServer
	handler func(*sppb.ExecuteSqlRequest, sppb.Spanner_ExecuteStreamingSqlServer) error
}

func (m *mockSharedCoreStreamServer) ExecuteStreamingSql(req *sppb.ExecuteSqlRequest, s sppb.Spanner_ExecuteStreamingSqlServer) error {
	return m.handler(req, s)
}

func startMockStreamingTransport(t *testing.T, handler func(*sppb.ExecuteSqlRequest, sppb.Spanner_ExecuteStreamingSqlServer) error, cfgFn func(*sharedcore.ClientConfig)) *sharedcore.Transport {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	srv := grpc.NewServer()
	sppb.RegisterSpannerServer(srv, &mockSharedCoreStreamServer{handler: handler})
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(func() { srv.Stop(); _ = lis.Close() })
	cfg := sharedcore.ClientConfig{Endpoint: lis.Addr().String(), NumChannels: 1, PlainText: true}
	if cfgFn != nil {
		cfgFn(&cfg)
	}
	tr, err := sharedcore.NewTransport(context.Background(), cfg)
	if err != nil {
		t.Fatalf("NewTransport: %v", err)
	}
	t.Cleanup(func() { _ = tr.Close() })
	return tr
}

func startMockStream(t *testing.T, fn func(sppb.Spanner_ExecuteStreamingSqlServer) error) *sharedcore.Transport {
	t.Helper()
	return startMockStreamingTransport(t, func(_ *sppb.ExecuteSqlRequest, s sppb.Spanner_ExecuteStreamingSqlServer) error { return fn(s) }, nil)
}

func testMeta(name string, txID []byte) *sppb.ResultSetMetadata {
	meta := &sppb.ResultSetMetadata{RowType: &sppb.StructType{Fields: []*sppb.StructType_Field{{Name: name, Type: &sppb.Type{Code: sppb.TypeCode_STRING}}}}}
	if len(txID) > 0 {
		meta.Transaction = &sppb.Transaction{Id: txID}
	}
	return meta
}

func strVals(ss ...string) []*proto3.Value {
	out := make([]*proto3.Value, len(ss))
	for i, s := range ss {
		out[i] = proto3.NewStringValue(s)
	}
	return out
}

func decodeAttempts(t *testing.T, raw []byte, wantLen int) []attemptTelemetry {
	t.Helper()
	var got []attemptTelemetry
	if err := json.Unmarshal(raw, &got); err != nil || len(got) != wantLen {
		t.Fatalf("AttemptsJSON(%q) = (%d, %v), want (%d, nil)", raw, len(got), err, wantLen)
	}
	return got
}

type interceptStream struct {
	sharedcore.ChannelClient
	sppb.Spanner_ExecuteStreamingSqlClient
	onRecv func(int, error)
	n      int
}

func (s *interceptStream) ExecuteStreamingSql(ctx context.Context, req *sppb.ExecuteSqlRequest, opts ...gax.CallOption) (sppb.Spanner_ExecuteStreamingSqlClient, error) {
	var err error
	s.Spanner_ExecuteStreamingSqlClient, err = s.ChannelClient.ExecuteStreamingSql(ctx, req, opts...)
	return s, err
}

func (s *interceptStream) Recv() (*sppb.PartialResultSet, error) {
	res, err := s.Spanner_ExecuteStreamingSqlClient.Recv()
	s.n++
	s.onRecv(s.n, err)
	return res, err
}

func TestSharedCoreHelpers(t *testing.T) {
	t.Parallel()
	f1 := func(dst []byte, s string) []byte {
		return protowire.AppendString(protowire.AppendTag(dst, 1, protowire.BytesType), s)
	}
	outOfOrder := f1(protowire.AppendString(protowire.AppendTag(nil, 2, protowire.BytesType), "SELECT 1"), "sess-2")
	for _, tc := range []struct {
		b    []byte
		want string
	}{
		{nil, ""},
		{outOfOrder, "sess-2"},
		{f1(f1(nil, "old"), "new"), "new"},
		{f1(f1(nil, "old"), ""), ""},
		{append(f1(nil, "ok"), 0xff), ""},
	} {
		if got := extractSessionFromRequestBytes(tc.b); got != tc.want {
			t.Fatalf("extractSession(%x) = %q, want %q", tc.b, got, tc.want)
		}
	}

	canceledCtx, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	for _, tc := range []struct {
		ctx      context.Context
		retry    sharedcore.RetrySettings
		wantCode codes.Code
		wantDL   bool
	}{
		{context.Background(), sharedcore.RetrySettings{}, codes.OK, true},
		{context.Background(), sharedcore.RetrySettings{HasTimeout: true}, codes.OK, false},
		{context.Background(), sharedcore.RetrySettings{HasTimeout: true, Timeout: time.Second}, codes.OK, true},
		{context.Background(), sharedcore.RetrySettings{HasTimeout: true, Timeout: -time.Second}, codes.DeadlineExceeded, false},
		{canceledCtx, sharedcore.RetrySettings{HasTimeout: true, Timeout: -time.Second}, codes.Canceled, false},
	} {
		outCtx, cancel, err := applyStreamTimeout(tc.ctx, tc.retry)
		if cancel != nil {
			cancel()
		}
		if _, hasDL := outCtx.Deadline(); status.Code(err) != tc.wantCode || (tc.wantCode == codes.OK && hasDL != tc.wantDL) {
			t.Fatalf("timeout(%+v) = (%v, dl=%v), want (%v, %v)", tc.retry, status.Code(err), hasDL, tc.wantCode, tc.wantDL)
		}
	}

	const sess = "projects/p/instances/i/databases/d/sessions/s1"
	defParams := "session=" + url.QueryEscape(sess)
	if out, id := buildOutgoingContext(context.Background(), nil, sharedcore.StreamRequest{RequestID: "r1"}, sess); out != context.Background() || id != "r1" {
		t.Fatalf("empty fast path = (%v, %q)", out, id)
	}
	parentCtx := metadata.NewOutgoingContext(context.Background(), metadata.MD{
		"authorization": {"Bearer old"}, "x-keep": {"1"},
		requestid.Header: {"", "ctx-req-1", "ctx-req-2"}, requestParamsHeader: {defParams, "database=d"},
	})
	sessionMD := metadata.Pairs(transport.RequestsCompressionHeader, "gzip")
	req := sharedcore.StreamRequest{OutgoingMD: metadata.MD{
		"Authorization": {"Bearer new"}, transport.RequestsCompressionHeader: {"gzip"},
		requestParamsHeader: {defParams}, requestid.Header: {"md-lower"},
	}}
	outCtx, reqID := buildOutgoingContext(parentCtx, sessionMD, req, sess)
	md, _ := metadata.FromOutgoingContext(outCtx)
	if reqID != "md-lower" || len(md.Get(requestid.Header)) != 0 {
		t.Fatalf("reqID=%q stripped=%v", reqID, md.Get(requestid.Header))
	}
	for k, want := range map[string][]string{"authorization": {"Bearer new"}, transport.RequestsCompressionHeader: {"gzip"}, requestParamsHeader: {"database=d"}, "x-keep": {"1"}} {
		if got := md.Get(k); !slices.Equal(got, want) {
			t.Fatalf("md[%q] = %v, want %v", k, got, want)
		}
	}
	onlyReqCtx := metadata.NewOutgoingContext(context.Background(), metadata.MD{"X-Goog-Spanner-Request-Id": {"", "from-ctx"}})
	clearedCtx, ctxID := buildOutgoingContext(onlyReqCtx, nil, sharedcore.StreamRequest{}, sess)
	if clearedMD, _ := metadata.FromOutgoingContext(clearedCtx); ctxID != "from-ctx" || len(clearedMD) != 0 {
		t.Fatalf("cleared context = (%q, %v)", ctxID, clearedMD)
	}

	b, t0 := retryBudget{limit: 10 * time.Millisecond}, time.Unix(1, 0)
	if b.exceeded(t0) || b.exceeded(t0.Add(5*time.Millisecond)) || !b.exceeded(t0.Add(10*time.Millisecond)) {
		t.Fatal("retryBudget window check failed")
	}
	if b.reset(); b.exceeded(t0.Add(100 * time.Millisecond)) {
		t.Fatal("first failure after reset must start new window")
	}

	mre := &sharedCoreMaxRetriesError{cause: status.Error(codes.Unavailable, "drop")}
	if _, shouldRetry := onCodes(DefaultRetryBackoff, codes.Unavailable, codes.Internal, codes.ResourceExhausted).Retry(mre); status.Code(mre) != codes.Unknown || shouldRetry {
		t.Fatalf("sharedCoreMaxRetriesError must stop retries: code=%v retry=%v", status.Code(mre), shouldRetry)
	}
}

func TestSharedCoreStreaming_Attempt1RawBytesAndRoutingHeaders(t *testing.T) {
	t.Parallel()
	const sess = "projects/p/instances/i/databases/d/sessions/s1"
	wantReqParams := "session=" + url.QueryEscape(sess)
	var mu sync.Mutex
	var gotMD metadata.MD
	var gotSQL, gotPVal string
	tr := startMockStreamingTransport(t, func(req *sppb.ExecuteSqlRequest, s sppb.Spanner_ExecuteStreamingSqlServer) error {
		md, _ := metadata.FromIncomingContext(s.Context())
		mu.Lock()
		gotMD, gotSQL, gotPVal = md.Copy(), req.GetSql(), req.GetParams().GetFields()["p"].GetStringValue()
		mu.Unlock()
		return s.Send(&sppb.PartialResultSet{Metadata: testMeta("c", nil), Values: strVals("r1", "r2"), ResumeToken: []byte("rt-1")})
	}, func(cfg *sharedcore.ClientConfig) { cfg.Compression = "gzip" })

	reqBytes, _ := proto.Marshal(&sppb.ExecuteSqlRequest{Session: sess, Sql: "SELECT @p", Params: &proto3.Struct{Fields: map[string]*proto3.Value{"p": proto3.NewStringValue("v1")}}})
	ctx := metadata.NewOutgoingContext(context.Background(), metadata.Pairs("x-caller-hdr", "keep-me"))
	var batches []sharedcore.RawBatch
	tel, err := tr.ExecuteStreamingSQL(ctx, sharedcore.StreamRequest{
		RequestBytes: reqBytes, OutgoingMD: metadata.Pairs(requestParamsHeader, wantReqParams, transport.RequestsCompressionHeader, "gzip"),
		Batch: sharedcore.StreamBatchConfig{BatchRowSize: 2},
	}, func(b sharedcore.RawBatch) error { batches = append(batches, b); return nil })
	if err != nil {
		t.Fatalf("ExecuteStreamingSQL: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	for k, want := range map[string]string{"content-type": "application/grpc", "x-caller-hdr": "keep-me", transport.RequestsCompressionHeader: "gzip", requestParamsHeader: wantReqParams} {
		if got := gotMD.Get(k); !slices.Equal(got, []string{want}) {
			t.Fatalf("header %q = %v, want [%s]", k, got, want)
		}
	}
	if gotSQL != "SELECT @p" || gotPVal != "v1" || tel.AttemptCount != 1 || !strings.HasSuffix(tel.RequestID, ".1") {
		t.Fatalf("wire/telemetry mismatch: sql=%q p=%q tel=%+v", gotSQL, gotPVal, tel)
	}
	if len(batches) != 2 || len(batches[0].Rows) != 2 || batches[0].IsLast || !batches[1].IsLast || batches[1].Telemetry == nil {
		t.Fatalf("batches mismatch: %+v", batches)
	}
}

func TestSharedCoreStreaming_TokenlessEOFRequestID(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var wireIDs, telIDs []string
	tr := startMockStream(t, func(s sppb.Spanner_ExecuteStreamingSqlServer) error {
		md, _ := metadata.FromIncomingContext(s.Context())
		mu.Lock()
		wireIDs = append(wireIDs, md.Get(requestid.Header)...)
		mu.Unlock()
		return s.Send(&sppb.PartialResultSet{Metadata: testMeta("c", nil), Stats: &sppb.ResultSetStats{RowCount: &sppb.ResultSetStats_RowCountExact{RowCountExact: 1}}})
	})
	for i := range 2 {
		tel, err := tr.ExecuteStreamingSQL(context.Background(), sharedcore.StreamRequest{RequestBytes: defaultSQLReqBytes}, nil)
		if err != nil {
			t.Fatalf("stream %d: %v", i, err)
		}
		telIDs = append(telIDs, tel.RequestID)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(wireIDs) != 2 || !slices.Equal(telIDs, wireIDs) {
		t.Fatalf("wireIDs=%v telIDs=%v", wireIDs, telIDs)
	}
}

func TestSharedCoreStreaming_ChunkedResumeRetryAndAttemptsJSON(t *testing.T) {
	t.Parallel()
	const sess = "projects/p/instances/i/databases/d/sessions/s-dcp"
	var mu sync.Mutex
	var attempts int
	var reqIDs []string
	var att2Req *sppb.ExecuteSqlRequest
	tr := startMockStreamingTransport(t, func(req *sppb.ExecuteSqlRequest, s sppb.Spanner_ExecuteStreamingSqlServer) error {
		md, _ := metadata.FromIncomingContext(s.Context())
		_ = s.SendHeader(metadata.Pairs(transport.ServerTimingHeaderKey, "gfet4t7; dur=0, afe; dur=0"))
		mu.Lock()
		attempts++
		att := attempts
		reqIDs = append(reqIDs, md.Get(requestid.Header)...)
		if att == 2 {
			att2Req = proto.CloneOf(req)
		}
		mu.Unlock()
		if att == 1 {
			_ = s.Send(&sppb.PartialResultSet{
				Metadata: testMeta("msg", []byte("tx-42")), Values: strVals("hello-"), ChunkedValue: true, ResumeToken: []byte("rt-1"),
				PrecommitToken: &sppb.MultiplexedSessionPrecommitToken{SeqNum: 2, PrecommitToken: []byte("tok2")},
			})
			_ = s.Send(&sppb.PartialResultSet{Values: strVals("discard-me")})
			return status.Error(codes.Unavailable, "transient drop")
		}
		return s.Send(&sppb.PartialResultSet{
			Metadata: testMeta("msg", nil), Values: strVals("world"), ResumeToken: []byte("rt-2"), Last: true,
			PrecommitToken: &sppb.MultiplexedSessionPrecommitToken{SeqNum: 1, PrecommitToken: []byte("stale")},
			Stats:          &sppb.ResultSetStats{RowCount: &sppb.ResultSetStats_RowCountExact{RowCountExact: 1}},
		})
	}, func(cfg *sharedcore.ClientConfig) {
		cfg.DynamicChannelPoolConfig = sharedcore.DynamicChannelPoolConfig{DCPEnabled: true, DCPInitialChannels: 1, DCPMinChannels: 1, DCPMaxChannels: 2}
	})

	reqBytes, _ := proto.Marshal(&sppb.ExecuteSqlRequest{
		Session: sess, Sql: "SELECT msg FROM t",
		Transaction: &sppb.TransactionSelector{Selector: &sppb.TransactionSelector_Begin{Begin: &sppb.TransactionOptions{Mode: &sppb.TransactionOptions_ReadWrite_{ReadWrite: &sppb.TransactionOptions_ReadWrite{}}}}},
	})
	var gotRows []string
	var metaCount int
	var lastBatch sharedcore.RawBatch
	tel, err := tr.ExecuteStreamingSQL(context.Background(), sharedcore.StreamRequest{RequestBytes: reqBytes}, func(b sharedcore.RawBatch) error {
		if b.Metadata != nil {
			metaCount++
		}
		for _, r := range b.Rows {
			gotRows = append(gotRows, r[0].GetStringValue())
		}
		lastBatch = b
		return nil
	})
	if err != nil {
		t.Fatalf("ExecuteStreamingSQL: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(gotRows, []string{"hello-world"}) || metaCount != 1 {
		t.Fatalf("rows=%v metaCount=%d", gotRows, metaCount)
	}
	if att2Req == nil || att2Req.GetSession() != sess || string(att2Req.GetResumeToken()) != "rt-1" ||
		string(att2Req.GetTransaction().GetId()) != "tx-42" || att2Req.GetTransaction().GetBegin() != nil {
		t.Fatalf("attempt 2 rewrite mismatch: %v", att2Req)
	}
	if len(reqIDs) != 2 || !strings.HasSuffix(reqIDs[0], ".1") || !strings.HasSuffix(reqIDs[1], ".2") ||
		requestid.RequestID(reqIDs[0]).LogicalRequestKey() != requestid.RequestID(reqIDs[1]).LogicalRequestKey() || tel.RequestID != reqIDs[1] {
		t.Fatalf("request IDs mismatch: wire=%v tel=%q", reqIDs, tel.RequestID)
	}
	if lastBatch.Stats.GetRowCountExact() != 1 || lastBatch.PrecommitToken.GetSeqNum() != 2 || !lastBatch.IsLast ||
		tel.AttemptCount != 2 || !tel.HasGFELatency || tel.GFELatencyMs != 0 || !tel.HasAFELatency || tel.AFELatencyMs != 0 {
		t.Fatalf("batch/telemetry mismatch: stats=%d precomm=%d tel=%+v", lastBatch.Stats.GetRowCountExact(), lastBatch.PrecommitToken.GetSeqNum(), tel)
	}
	got := decodeAttempts(t, tel.AttemptsJSON, 2)
	if got[0].Code != int32(codes.Unavailable) || got[0].GFELatencyMs == nil || *got[0].GFELatencyMs != 0 || got[0].AFELatencyMs == nil || *got[0].AFELatencyMs != 0 {
		t.Fatalf("attempt 0 mismatch: %+v", got[0])
	}
	if got[1].Code != int32(codes.OK) || got[1].ResumeToken != "rt-1" || got[1].GFELatencyMs == nil || *got[1].GFELatencyMs != 0 {
		t.Fatalf("attempt 1 mismatch: %+v", got[1])
	}
}

func TestSharedCoreStreaming_RetryBudgetAndFlushing(t *testing.T) {
	t.Parallel()
	budgetRetry := sharedcore.RetrySettings{HasTimeout: true, UntimedRetryBudget: time.Nanosecond}

	for _, tc := range []struct {
		name     string
		wantCode codes.Code
		wantAtt  int64
		wantRows []string
		serve    func(int32, sppb.Spanner_ExecuteStreamingSqlServer) error
	}{
		{"uncheckpointed", codes.Unavailable, 2, nil, func(_ int32, s sppb.Spanner_ExecuteStreamingSqlServer) error {
			_ = s.Send(&sppb.PartialResultSet{Metadata: testMeta("c", nil)})
			return status.Error(codes.Unavailable, "drop")
		}},
		{"duplicate token", codes.Unavailable, 2, []string{"r1"}, func(att int32, s sppb.Spanner_ExecuteStreamingSqlServer) error {
			p := &sppb.PartialResultSet{ResumeToken: []byte("rt-1")}
			if att == 1 {
				p.Metadata, p.Values = testMeta("c", nil), strVals("r1")
			}
			_ = s.Send(p)
			return status.Error(codes.Unavailable, "drop")
		}},
		{"checkpoint resets", codes.OK, 3, []string{"r1", "r2"}, func(att int32, s sppb.Spanner_ExecuteStreamingSqlServer) error {
			switch att {
			case 1:
				return status.Error(codes.Unavailable, "fail 1")
			case 2:
				_ = s.Send(&sppb.PartialResultSet{Metadata: testMeta("c", nil), Values: strVals("r1"), ResumeToken: []byte("rt-1")})
				return status.Error(codes.Unavailable, "fail 2")
			default:
				return s.Send(&sppb.PartialResultSet{Values: strVals("r2"), ResumeToken: []byte("rt-2"), Last: true})
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var attempts atomic.Int32
			tr := startMockStream(t, func(s sppb.Spanner_ExecuteStreamingSqlServer) error { return tc.serve(attempts.Add(1), s) })
			var rows []string
			tel, err := tr.ExecuteStreamingSQL(context.Background(), sharedcore.StreamRequest{RequestBytes: defaultSQLReqBytes, Retry: budgetRetry}, func(b sharedcore.RawBatch) error {
				for _, r := range b.Rows {
					rows = append(rows, r[0].GetStringValue())
				}
				return nil
			})
			if ErrCode(err) != tc.wantCode || tel.AttemptCount != tc.wantAtt || !slices.Equal(rows, tc.wantRows) {
				t.Fatalf("got (%v, %d, %v), want (%v, %d, %v)", ErrCode(err), tel.AttemptCount, rows, tc.wantCode, tc.wantAtt, tc.wantRows)
			}
		})
	}

	for _, tc := range []struct {
		name      string
		batch     sharedcore.StreamBatchConfig
		before    []*sppb.PartialResultSet
		after     *sppb.PartialResultSet
		wantSizes []int
	}{
		{"MaxUncheckpointedChunks", sharedcore.StreamBatchConfig{BatchRowSize: 2, MaxUncheckpointedChunks: 2},
			[]*sppb.PartialResultSet{{Metadata: testMeta("c", nil), Values: strVals("r1")}, {Values: strVals("r2")}, {Values: strVals("r3")}},
			&sppb.PartialResultSet{Last: true}, []int{2, 1}},
		{"FlushOnChunkBoundary rows", sharedcore.StreamBatchConfig{BatchRowSize: 100, FlushOnChunkBoundary: true},
			[]*sppb.PartialResultSet{{Metadata: testMeta("c", nil), Values: strVals("r1", "r2"), ResumeToken: []byte("rt-1")}},
			&sppb.PartialResultSet{Values: strVals("r3"), ResumeToken: []byte("rt-2"), Last: true}, []int{2, 1}},
		{"FlushOnChunkBoundary metadata-only", sharedcore.StreamBatchConfig{BatchRowSize: 100, FlushOnChunkBoundary: true},
			[]*sppb.PartialResultSet{{Metadata: testMeta("c", []byte("tx-1")), ResumeToken: []byte("rt-1")}},
			&sppb.PartialResultSet{Values: strVals("r1"), ResumeToken: []byte("rt-2"), Last: true}, []int{0, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			flushed := make(chan struct{})
			var closeOnce sync.Once
			tr := startMockStream(t, func(s sppb.Spanner_ExecuteStreamingSqlServer) error {
				for _, c := range tc.before {
					_ = s.Send(c)
				}
				select {
				case <-flushed:
				case <-s.Context().Done():
					return s.Context().Err()
				}
				return s.Send(tc.after)
			})
			var sizes []int
			_, err := tr.ExecuteStreamingSQL(context.Background(), sharedcore.StreamRequest{RequestBytes: defaultSQLReqBytes, Batch: tc.batch}, func(b sharedcore.RawBatch) error {
				sizes = append(sizes, len(b.Rows))
				if !b.IsLast {
					closeOnce.Do(func() { close(flushed) })
				}
				return nil
			})
			if err != nil || !slices.Equal(sizes, tc.wantSizes) {
				t.Fatalf("%s: err=%v sizes=%v want=%v", tc.name, err, sizes, tc.wantSizes)
			}
		})
	}
}

func TestSharedCoreStreaming_PostLastAsyncDrain(t *testing.T) {
	t.Parallel()
	tr := startMockStream(t, func(s sppb.Spanner_ExecuteStreamingSqlServer) error {
		_ = s.Send(&sppb.PartialResultSet{Metadata: testMeta("c", nil), Values: strVals("r1"), ResumeToken: []byte("rt-1"), Last: true})
		<-s.Context().Done()
		return nil
	})
	start := time.Now()
	if _, err := tr.ExecuteStreamingSQL(context.Background(), sharedcore.StreamRequest{RequestBytes: defaultSQLReqBytes, Retry: sharedcore.RetrySettings{HasTimeout: true}}, nil); err != nil || time.Since(start) > time.Second {
		t.Fatalf("post-Last drain: err=%v elapsed=%v", err, time.Since(start))
	}
}

func TestSharedCoreStreaming_ErrorAndTelemetryPaths(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, callerReqID string
		skipTel           bool
		termCode          codes.Code
		wantTrailer       string
	}{
		{"caller RequestID and SkipTelemetry", "custom.10.1", true, codes.PermissionDenied, ""},
		{"stale stream cleared and DeadlineExceeded trailers", "", false, codes.DeadlineExceeded, "boom"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var mu sync.Mutex
			var wireIDs []string
			tr := startMockStream(t, func(s sppb.Spanner_ExecuteStreamingSqlServer) error {
				md, _ := metadata.FromIncomingContext(s.Context())
				mu.Lock()
				wireIDs = append(wireIDs, md.Get(requestid.Header)...)
				n := len(wireIDs)
				mu.Unlock()
				if n == 1 {
					_ = s.SendHeader(metadata.Pairs(transport.ServerTimingHeaderKey, "gfet4t7; dur=42"))
					s.SetTrailer(metadata.Pairs("x-stale", "attempt1"))
					return status.Error(codes.Unavailable, "retry")
				}
				if tc.wantTrailer != "" {
					s.SetTrailer(metadata.Pairs("x-err-detail", tc.wantTrailer))
				}
				return status.Error(tc.termCode, "terminal")
			})
			tel, err := tr.ExecuteStreamingSQL(context.Background(), sharedcore.StreamRequest{RequestBytes: defaultSQLReqBytes, RequestID: tc.callerReqID, Options: sharedcore.StreamOptions{SkipTelemetry: tc.skipTel}}, nil)
			var se *Error
			var unknownTx *TransactionOutcomeUnknownError
			if !errors.As(err, &se) || se.Code != tc.termCode || errors.As(err, &unknownTx) {
				t.Fatalf("err = %v, want plain %v", err, tc.termCode)
			}
			mu.Lock()
			defer mu.Unlock()
			if se.RequestID == "" || tel.RequestID != se.RequestID || tel.HasGFELatency || len(tel.ErrorTrailers["x-stale"]) != 0 {
				t.Fatalf("telemetry mismatch: se=%q tel=%+v", se.RequestID, tel)
			}
			gotAtt := decodeAttempts(t, tel.AttemptsJSON, 2)
			if tc.skipTel {
				if !slices.Equal(wireIDs, []string{"custom.10.1", "custom.10.2"}) || se.RequestID != "custom.10.2" || gotAtt[0].GFELatencyMs != nil || gotAtt[0].LatencyMs < 0 {
					t.Fatalf("wire=%v se=%q att0=%+v", wireIDs, se.RequestID, gotAtt[0])
				}
			} else if !slices.Equal(tel.ErrorTrailers["x-err-detail"], []string{tc.wantTrailer}) {
				t.Fatalf("ErrorTrailers = %v, want [%s]", tel.ErrorTrailers, tc.wantTrailer)
			}
		})
	}

	for _, tc := range []struct {
		name        string
		wantFlushed int
		batchSize   int
		cbErr       error
		wantCode    codes.Code
		chunks      []*sppb.PartialResultSet
	}{
		{"decode error", 0, 0, nil, codes.FailedPrecondition, []*sppb.PartialResultSet{
			{Metadata: testMeta("c", nil), Values: strVals("a"), ChunkedValue: true, ResumeToken: []byte("rt-1")},
			{Values: []*proto3.Value{proto3.NewNumberValue(1)}, ResumeToken: []byte("rt-2"), Last: true},
		}},
		{"early read end", 1, 0, nil, codes.FailedPrecondition, []*sppb.PartialResultSet{
			{Metadata: testMeta("c", nil), Values: strVals("r1", "inc"), ChunkedValue: true, ResumeToken: []byte("rt-1")},
		}},
		{"onBatch error after retry", 0, 1, errors.New("callback failed"), codes.Unknown, []*sppb.PartialResultSet{
			{Metadata: testMeta("c", nil), Values: strVals("r1"), ResumeToken: []byte("rt-1")},
		}},
		{"onBatch last-batch canceled", 0, 0, context.Canceled, codes.Canceled, []*sppb.PartialResultSet{
			{Metadata: testMeta("c", nil), Values: strVals("r1"), ResumeToken: []byte("rt-1"), Last: true},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var n atomic.Int32
			tr := startMockStream(t, func(s sppb.Spanner_ExecuteStreamingSqlServer) error {
				if n.Add(1) == 1 {
					return status.Error(codes.Unavailable, "retry")
				}
				for _, c := range tc.chunks {
					_ = s.Send(c)
				}
				return nil
			})
			req := sharedcore.StreamRequest{RequestBytes: defaultSQLReqBytes, Batch: sharedcore.StreamBatchConfig{BatchRowSize: tc.batchSize}}
			var flushed int
			tel, err := tr.ExecuteStreamingSQL(context.Background(), req, func(b sharedcore.RawBatch) error {
				flushed += len(b.Rows)
				return tc.cbErr
			})
			gotAtt := decodeAttempts(t, tel.AttemptsJSON, 2)
			if tc.cbErr != nil {
				if !errors.Is(err, tc.cbErr) || gotAtt[1].Code != int32(tc.wantCode) || (tel.RequestID == "") != errors.Is(tc.cbErr, context.Canceled) {
					t.Fatalf("onBatch error = (%v, att1=%+v, tel=%+v)", err, gotAtt[1], tel)
				}
				return
			}
			var se *Error
			if !errors.As(err, &se) || se.Code != tc.wantCode || flushed != tc.wantFlushed || se.RequestID == "" || tel.RequestID != se.RequestID {
				t.Fatalf("err=%v flushed=%d tel=%+v", err, flushed, tel)
			}
		})
	}
}

func TestSharedCoreStreaming_AbortedQueueTrailingToken(t *testing.T) {
	t.Parallel()
	tr := startMockStream(t, func(s sppb.Spanner_ExecuteStreamingSqlServer) error {
		_ = s.Send(&sppb.PartialResultSet{Metadata: testMeta("c", []byte("tx-aborted")), Values: strVals("r1"), ChunkedValue: true})
		_ = s.Send(&sppb.PartialResultSet{Values: []*proto3.Value{proto3.NewNumberValue(1)}})
		_ = s.Send(&sppb.PartialResultSet{PrecommitToken: &sppb.MultiplexedSessionPrecommitToken{SeqNum: 7, PrecommitToken: []byte("tok7")}})
		return status.Error(codes.Aborted, "tx aborted")
	})
	var got sharedcore.RawBatch
	_, err := tr.ExecuteStreamingSQL(context.Background(), sharedcore.StreamRequest{RequestBytes: defaultSQLReqBytes},
		func(b sharedcore.RawBatch) error { got = b; return nil })
	if ErrCode(err) != codes.Aborted || string(got.Metadata.GetTransaction().GetId()) != "tx-aborted" || got.PrecommitToken.GetSeqNum() != 7 {
		t.Fatalf("abortedQueue: code=%v tx=%q seq=%d", ErrCode(err), got.Metadata.GetTransaction().GetId(), got.PrecommitToken.GetSeqNum())
	}
}

func TestSharedCoreStreaming_CancelDropsPendingAndAbortedQueue(t *testing.T) {
	t.Parallel()
	retry5s, _ := status.New(codes.Unavailable, "retry").WithDetails(&errdetails.RetryInfo{RetryDelay: durationpb.New(5 * time.Second)})
	for _, tc := range []struct {
		name    string
		midRecv bool
	}{
		{"sleep cancel", false},
		{"mid-Recv cancel", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			tr := startMockStream(t, func(s sppb.Spanner_ExecuteStreamingSqlServer) error {
				_ = s.SendHeader(metadata.Pairs(transport.ServerTimingHeaderKey, "gfet4t7; dur=15"))
				s.SetTrailer(metadata.Pairs("x-stale", "att1"))
				_ = s.Send(&sppb.PartialResultSet{Metadata: testMeta("c", nil), Values: strVals("buffered"), ResumeToken: []byte("rt-1")})
				_ = s.Send(&sppb.PartialResultSet{Values: strVals("uncheckpointed")})
				if tc.midRecv {
					<-s.Context().Done()
					return s.Context().Err()
				}
				return retry5s.Err()
			})
			pickedClient, err := tr.PickClient(context.Background())
			if err != nil {
				t.Fatalf("PickClient: %v", err)
			}
			wrapped := &interceptStream{ChannelClient: pickedClient, onRecv: func(n int, recvErr error) {
				if (tc.midRecv && n == 2) || (!tc.midRecv && recvErr != nil) {
					cancel()
				}
			}}
			var leaked int
			tel, err := executeSharedCoreStreamingSQLWithClient(ctx, tr, wrapped, sharedcore.StreamRequest{RequestBytes: defaultSQLReqBytes},
				func(sharedcore.RawBatch) error { leaked++; return nil })
			if ErrCode(err) != codes.Canceled || leaked != 0 || tel.RequestID != "" || (!tc.midRecv && (tel.HasGFELatency || len(tel.ErrorTrailers) != 0)) {
				t.Fatalf("cancel leaked: err=%v tel=%+v batches=%d", err, tel, leaked)
			}
		})
	}
}

func TestSharedCoreStreaming_MidStreamCloseAndMalformedRetry(t *testing.T) {
	t.Parallel()
	inRecv := make(chan struct{})
	tr := startMockStream(t, func(s sppb.Spanner_ExecuteStreamingSqlServer) error {
		_ = s.SendHeader(metadata.Pairs(transport.ServerTimingHeaderKey, "gfet4t7; dur=9"))
		close(inRecv)
		<-s.Context().Done()
		return s.Context().Err()
	})
	go func() { <-inRecv; _ = tr.Close() }()
	start := time.Now()
	tel, err := tr.ExecuteStreamingSQL(context.Background(), sharedcore.StreamRequest{RequestBytes: defaultSQLReqBytes}, nil)
	if ErrCode(err) != codes.FailedPrecondition || tel.HasGFELatency || time.Since(start) > time.Second {
		t.Fatalf("mid-Recv Close: err=%v tel=%+v elapsed=%v", err, tel, time.Since(start))
	}
	if _, err := (&sharedCoreExecState{transport: &sharedcore.Transport{}, requestBytes: []byte{0xff, 0xff}}).openAttemptStream(context.Background(), []byte("rt-1")); ErrCode(err) != codes.InvalidArgument {
		t.Fatalf("malformed retry bytes code = %v, want InvalidArgument", ErrCode(err))
	}
}
