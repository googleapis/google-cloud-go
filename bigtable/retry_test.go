/*
Copyright 2016 Google LLC

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/
package bigtable

import (
	"context"
	"strings"
	"testing"
	"time"

	btpb "cloud.google.com/go/bigtable/apiv2/bigtablepb"
	"cloud.google.com/go/bigtable/bttest"
	metrics "cloud.google.com/go/bigtable/internal/metrics"
	"cloud.google.com/go/internal/testutil"
	"github.com/google/go-cmp/cmp"
	"google.golang.org/api/option"
	rpcpb "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

func setupFakeServer(project, instance string, config ClientConfig, opt ...grpc.ServerOption) (tbl *Table, cleanup func(), err error) {
	srv, err := bttest.NewServer("localhost:0", opt...)
	if err != nil {
		return nil, nil, err
	}
	conn, err := grpc.Dial(srv.Addr, grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithBlock(), grpc.WithStatsHandler(metrics.SharedStatsHandler))
	if err != nil {
		return nil, nil, err
	}

	// Built-in metrics need an explicit universe domain when a custom conn is used.
	client, err := NewClientWithConfig(context.Background(), project, instance, config, option.WithGRPCConn(conn), option.WithGRPCDialOption(grpc.WithBlock()), option.WithUniverseDomain("googleapis.com"))
	if err != nil {
		return nil, nil, err
	}

	adminClient, err := NewAdminClient(context.Background(), project, instance, option.WithGRPCConn(conn), option.WithGRPCDialOption(grpc.WithBlock()))
	if err != nil {
		return nil, nil, err
	}
	if err := adminClient.CreateTable(context.Background(), "table"); err != nil {
		return nil, nil, err
	}
	if err := adminClient.CreateColumnFamily(context.Background(), "table", "cf"); err != nil {
		return nil, nil, err
	}
	t := client.Open("table")

	cleanupFunc := func() {
		adminClient.Close()
		client.Close()
		srv.Close()
	}
	return t, cleanupFunc, nil
}

func setupDefaultFakeServer(opt ...grpc.ServerOption) (tbl *Table, cleanup func(), err error) {
	return setupFakeServer("client", "instance", ClientConfig{MetricsProvider: NoopMetricsProvider{}}, opt...)
}

func TestRetryApply(t *testing.T) {
	ctx := context.Background()

	var errCount int
	var code codes.Code
	var errMsg string

	// Intercept requests and return an error or defer to the underlying handler
	errInjector := func(ctx context.Context, req interface{}, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (interface{}, error) {
		// The test is designed to fail the first 3 calls to MutateRow or CheckAndMutateRow.
		if (strings.HasSuffix(info.FullMethod, "MutateRow") || strings.HasSuffix(info.FullMethod, "CheckAndMutateRow")) && errCount < 3 {
			errCount++
			return nil, status.Error(code, errMsg)
		}
		return handler(ctx, req)
	}
	tbl, cleanup, err := setupDefaultFakeServer(grpc.UnaryInterceptor(errInjector))
	if err != nil {
		t.Fatalf("fake server setup: %v", err)
	}
	defer cleanup()

	mut := NewMutation()
	mut.Set("cf", "col", 1000, []byte("val"))

	t.Run("SimpleRetry", func(t *testing.T) {
		errCount = 0
		code = codes.Unavailable // Will be retried
		errMsg = ""

		if err := tbl.Apply(ctx, "row-simple-retry", mut); err != nil {
			t.Errorf("applying single mutation with retries: %v", err)
		}
		row, err := tbl.ReadRow(ctx, "row-simple-retry")
		if err != nil {
			t.Errorf("reading single value with retries: %v", err)
		}
		if row == nil {
			t.Errorf("applying single mutation with retries: could not read back row")
		}
	})

	t.Run("NonRetryable", func(t *testing.T) {
		errCount = 0
		code = codes.FailedPrecondition // Won't be retried
		errMsg = ""

		if err := tbl.Apply(ctx, "row-non-retryable", mut); err == nil {
			t.Errorf("applying single mutation with no retries: got nil, want error")
		}
	})

	// Conditional mutations are idempotent if their true and false mutations are idempotent.
	// In this test, mutTrue (DeleteRow) and mutFalse (Set with fixed timestamp) are idempotent.
	mutTrue := NewMutation()
	mutTrue.DeleteRow()
	mutFalse := NewMutation()
	mutFalse.Set("cf", "col", 1000, []byte("val"))
	condMut := NewCondMutation(ValueFilter(".*"), mutTrue, mutFalse)

	t.Run("ConditionalNotRetried", func(t *testing.T) {
		errCount = 0
		code = codes.Unavailable // Won't be retried, as CheckAndMutateRow has no retry policy by default
		errMsg = ""

		if err := tbl.Apply(ctx, "row-cond-not-retried", condMut); err == nil {
			t.Errorf("conditionally mutating row with no retries: got nil, want error")
		}
	})

	t.Run("RetryableInternal", func(t *testing.T) {
		for _, msg := range retryableInternalErrMsgs {
			t.Run(msg, func(t *testing.T) {
				errCount = 0
				code = codes.Internal // Will be retried
				errMsg = msg
				if err := tbl.Apply(ctx, "row-retryable-internal", mut); err != nil {
					t.Errorf("applying single mutation with retries: %v, errMsg: %v", err, errMsg)
				}
				row, err := tbl.ReadRow(ctx, "row-retryable-internal")
				if err != nil {
					t.Errorf("reading single value with retries: %v, errMsg: %v", err, errMsg)
				}
				if row == nil {
					t.Errorf("applying single mutation with retries: could not read back row. errMsg: %v", errMsg)
				}
			})
		}
	})

	t.Run("ConditionalNonRetryableInternal", func(t *testing.T) {
		errCount = 0
		code = codes.Internal // Won't be retried for conditional mutation with non-retryable message
		errMsg = "Placeholder message"
		if err := tbl.Apply(ctx, "row-cond-non-retryable-internal", condMut); err == nil {
			t.Errorf("conditionally mutating row with no retries: got nil, want error")
		}
	})

	t.Run("ConditionalNonRetryableFailedPrecondition", func(t *testing.T) {
		errCount = 0
		code = codes.FailedPrecondition // Won't be retried
		errMsg = ""
		if err := tbl.Apply(ctx, "row-cond-non-retryable-failed-precondition", condMut); err == nil {
			t.Errorf("conditionally mutating row with no retries: got nil, want error")
		}
	})
}

// Test overall request failure and retries.
func TestRetryApplyBulk_OverallRequestFailure(t *testing.T) {
	ctx := context.Background()

	// Intercept requests and delegate to an interceptor defined by the test case
	errCount := 0
	errInjector := func(srv interface{}, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		if strings.HasSuffix(info.FullMethod, "MutateRows") {
			if errCount < 3 {
				errCount++
				return status.Errorf(codes.Aborted, "")
			}
			return handler(srv, ss)
		}
		return handler(srv, ss)
	}

	tbl, cleanup, err := setupDefaultFakeServer(grpc.StreamInterceptor(errInjector))
	defer cleanup()
	if err != nil {
		t.Fatalf("fake server setup: %v", err)
	}

	errCount = 0

	mut := NewMutation()
	mut.Set("cf", "col", 1, []byte{})
	errors, err := tbl.ApplyBulk(ctx, []string{"row2"}, []*Mutation{mut})
	if errors != nil || err != nil {
		t.Errorf("bulk with request failure: got: %v, %v, want: nil", errors, err)
	}
}

func TestRetryApplyBulk_FailuresAndRetriesInOneRequest(t *testing.T) {
	ctx := context.Background()

	// Intercept requests and delegate to an interceptor defined by the test case
	errCount := 0
	errInjector := func(srv interface{}, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		if strings.HasSuffix(info.FullMethod, "MutateRows") {
			return func(ss grpc.ServerStream) error {
				var err error
				req := new(btpb.MutateRowsRequest)
				must(ss.RecvMsg(req))
				switch errCount {
				case 0:
					// Retryable request failure
					err = status.Errorf(codes.Unavailable, "")
				case 1:
					// Two mutations fail
					must(writeMutateRowsResponse(ss, codes.Unavailable, codes.OK, codes.Aborted))
					err = nil
				case 2:
					// Two failures were retried. One will succeed.
					if want, got := 2, len(req.Entries); want != got {
						t.Fatalf("2 bulk retries, got: %d, want %d", got, want)
					}
					must(writeMutateRowsResponse(ss, codes.OK, codes.Aborted))
					err = nil
				case 3:
					// One failure was retried and will succeed.
					if want, got := 1, len(req.Entries); want != got {
						t.Fatalf("1 bulk retry, got: %d, want %d", got, want)
					}
					must(writeMutateRowsResponse(ss, codes.OK))
					err = nil
				}
				errCount++
				return err
			}(ss)
		}
		return handler(ctx, ss)
	}

	tbl, cleanup, err := setupDefaultFakeServer(grpc.StreamInterceptor(errInjector))
	defer cleanup()
	if err != nil {
		t.Fatalf("fake server setup: %v", err)
	}

	errCount = 0

	errCount = 0
	m1 := NewMutation()
	m1.Set("cf", "col", 1, []byte{})
	m2 := NewMutation()
	m2.Set("cf", "col2", 1, []byte{})
	m3 := NewMutation()
	m3.Set("cf", "col3", 1, []byte{})
	errors, err := tbl.ApplyBulk(ctx, []string{"row1", "row2", "row3"}, []*Mutation{m1, m2, m3})
	if errors != nil || err != nil {
		t.Errorf("bulk with retries: got: %v, %v, want: nil", errors, err)
	}
}

// TestRetryApplyBulk_MidStreamErrorNarrowsRetrySkipsServerTime verifies
// that when the MutateRows stream fails mid-way, the retry attempt
// re-sends only the entries that (a) did not already commit and
// (b) carry only retryable (idempotent) mutations. In particular an
// entry whose mutations include a SetCell at Timestamp=ServerTime must
// NOT be re-sent -- we cannot distinguish "server committed, response
// lost" from "server never processed", so a blind retry risks a
// duplicate cell at a new server timestamp. That entry instead surfaces
// to the caller with its per-entry stream error.
func TestRetryApplyBulk_MidStreamErrorNarrowsRetrySkipsServerTime(t *testing.T) {
	ctx := context.Background()

	attempts := 0
	var attempt2RowKeys []string
	errInjector := func(srv interface{}, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		if !strings.HasSuffix(info.FullMethod, "MutateRows") {
			return handler(srv, ss)
		}
		req := new(btpb.MutateRowsRequest)
		must(ss.RecvMsg(req))
		attempts++
		switch attempts {
		case 1:
			if got, want := len(req.Entries), 3; got != want {
				t.Errorf("attempt 1: req.Entries len = %d, want %d", got, want)
			}
			// Commit row1 (index 0), then fail mid-stream.
			must(writeMutateRowsResponse(ss, codes.OK))
			return status.Errorf(codes.Unavailable, "injected mid-stream failure")
		case 2:
			for _, e := range req.Entries {
				attempt2RowKeys = append(attempt2RowKeys, string(e.RowKey))
			}
			if got, want := len(req.Entries), 1; got != want {
				t.Fatalf("attempt 2: req.Entries len = %d, want %d; got rowKeys=%v (row1 committed, row2 is ServerTime)", got, want, attempt2RowKeys)
			}
			return writeMutateRowsResponse(ss, codes.OK)
		}
		t.Fatalf("unexpected extra attempt %d", attempts)
		return nil
	}

	tbl, cleanup, err := setupDefaultFakeServer(grpc.StreamInterceptor(errInjector))
	defer cleanup()
	if err != nil {
		t.Fatalf("fake server setup: %v", err)
	}

	m1 := NewMutation()
	m1.Set("cf", "c1", 1000, []byte("v1"))
	m2 := NewMutation()
	m2.Set("cf", "c2", ServerTime, []byte("v2")) // non-idempotent -- must not be retried
	m3 := NewMutation()
	m3.Set("cf", "c3", 3000, []byte("v3"))

	errs, topErr := tbl.ApplyBulk(ctx, []string{"row1", "row2", "row3"}, []*Mutation{m1, m2, m3})
	if topErr != nil {
		t.Fatalf("ApplyBulk returned top-level err: %v", topErr)
	}
	if len(errs) != 3 {
		t.Fatalf("errs len = %d, want 3 (errs=%v)", len(errs), errs)
	}
	if errs[0] != nil {
		t.Errorf("errs[0] = %v, want nil (committed on attempt 1)", errs[0])
	}
	if errs[1] == nil || status.Code(errs[1]) != codes.Unavailable {
		t.Errorf("errs[1] = %v, want Unavailable (ServerTime must not be retried; stream error surfaces per-entry)", errs[1])
	}
	if errs[2] != nil {
		t.Errorf("errs[2] = %v, want nil (retried on attempt 2)", errs[2])
	}
	if attempts != 2 {
		t.Errorf("attempts = %d, want 2", attempts)
	}
	if want, got := []string{"row3"}, attempt2RowKeys; !equalStrings(want, got) {
		t.Errorf("attempt 2 rowKeys = %v, want %v", got, want)
	}
}

// TestRetryApplyBulk_MidStreamErrorNoRetryableRemainderDoesNotRetryGroup
// covers the case where a mid-stream retryable RPC error leaves zero retryable
// entries (e.g. row1 already committed and row2 is SetCell at ServerTime).
// applyGroup must NOT return the retryable RPC error to gax, which would
// otherwise retry the entire un-narrowed group (re-sending committed entries
// and non-idempotent ServerTime entries).
func TestRetryApplyBulk_MidStreamErrorNoRetryableRemainderDoesNotRetryGroup(t *testing.T) {
	ctx := context.Background()

	attempts := 0
	errInjector := func(srv interface{}, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		if !strings.HasSuffix(info.FullMethod, "MutateRows") {
			return handler(srv, ss)
		}
		req := new(btpb.MutateRowsRequest)
		must(ss.RecvMsg(req))
		attempts++
		if attempts > 1 {
			t.Fatalf("unexpected retry attempt %d with %d entries (neither committed row1 nor ServerTime row2 may be retried)", attempts, len(req.Entries))
		}
		// Commit row1 (index 0), then fail mid-stream with a retryable status.
		must(writeMutateRowsResponse(ss, codes.OK))
		return status.Errorf(codes.Unavailable, "injected mid-stream failure")
	}

	tbl, cleanup, err := setupDefaultFakeServer(grpc.StreamInterceptor(errInjector))
	defer cleanup()
	if err != nil {
		t.Fatalf("fake server setup: %v", err)
	}

	m1 := NewMutation()
	m1.Set("cf", "c1", ServerTime, []byte("v1")) // committed on attempt 1
	m2 := NewMutation()
	m2.Set("cf", "c2", ServerTime, []byte("v2")) // unseen non-idempotent -- must not be retried

	errs, topErr := tbl.ApplyBulk(ctx, []string{"row1", "row2"}, []*Mutation{m1, m2})
	if topErr != nil {
		t.Fatalf("ApplyBulk returned top-level err: %v; want nil with per-entry errs", topErr)
	}
	if len(errs) != 2 {
		t.Fatalf("errs len = %d, want 2 (errs=%v)", len(errs), errs)
	}
	if errs[0] != nil {
		t.Errorf("errs[0] = %v, want nil (committed on attempt 1)", errs[0])
	}
	if errs[1] == nil || status.Code(errs[1]) != codes.Unavailable {
		t.Errorf("errs[1] = %v, want Unavailable", errs[1])
	}
	if attempts != 1 {
		t.Errorf("attempts = %d, want 1", attempts)
	}
}

// TestRetryApplyBulk_AllCommittedTrailingStreamErrorDoesNotRetry verifies that
// if every entry in a group already received an OK status before stream.Recv()
// fails with a retryable status (instead of io.EOF), gax does not re-send the
// already-committed group and ApplyBulk reports overall success.
func TestRetryApplyBulk_AllCommittedTrailingStreamErrorDoesNotRetry(t *testing.T) {
	ctx := context.Background()

	attempts := 0
	errInjector := func(srv interface{}, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		if !strings.HasSuffix(info.FullMethod, "MutateRows") {
			return handler(srv, ss)
		}
		req := new(btpb.MutateRowsRequest)
		must(ss.RecvMsg(req))
		attempts++
		if attempts > 1 {
			t.Fatalf("unexpected retry attempt %d after all entries already committed", attempts)
		}
		must(writeMutateRowsResponse(ss, codes.OK, codes.OK))
		return status.Errorf(codes.Unavailable, "trailing stream failure after all OKs")
	}

	tbl, cleanup, err := setupDefaultFakeServer(grpc.StreamInterceptor(errInjector))
	defer cleanup()
	if err != nil {
		t.Fatalf("fake server setup: %v", err)
	}

	m1 := NewMutation()
	m1.Set("cf", "c1", ServerTime, []byte("v1"))
	m2 := NewMutation()
	m2.Set("cf", "c2", 2000, []byte("v2"))

	errs, topErr := tbl.ApplyBulk(ctx, []string{"row1", "row2"}, []*Mutation{m1, m2})
	if topErr != nil {
		t.Fatalf("ApplyBulk returned top-level err: %v, want nil", topErr)
	}
	if errs != nil {
		t.Errorf("ApplyBulk errs = %v, want nil (all entries committed before stream closed)", errs)
	}
	if attempts != 1 {
		t.Errorf("attempts = %d, want 1", attempts)
	}
}

// TestRetryApplyBulk_AllServerTimeStreamErrorDoesNotRetry verifies that when a
// group consists solely of non-idempotent ServerTime mutations and the stream
// fails before any per-entry response arrives, gax does not retry the group
// and the RPC error surfaces as the top-level error.
func TestRetryApplyBulk_AllServerTimeStreamErrorDoesNotRetry(t *testing.T) {
	ctx := context.Background()

	attempts := 0
	errInjector := func(srv interface{}, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		if !strings.HasSuffix(info.FullMethod, "MutateRows") {
			return handler(srv, ss)
		}
		req := new(btpb.MutateRowsRequest)
		must(ss.RecvMsg(req))
		attempts++
		if attempts > 1 {
			t.Fatalf("unexpected retry attempt %d for non-idempotent ServerTime batch", attempts)
		}
		return status.Errorf(codes.Aborted, "stream aborted")
	}

	tbl, cleanup, err := setupDefaultFakeServer(grpc.StreamInterceptor(errInjector))
	defer cleanup()
	if err != nil {
		t.Fatalf("fake server setup: %v", err)
	}

	m1 := NewMutation()
	m1.Set("cf", "c1", ServerTime, []byte("v1"))
	m2 := NewMutation()
	m2.Set("cf", "c2", ServerTime, []byte("v2"))

	errs, topErr := tbl.ApplyBulk(ctx, []string{"row1", "row2"}, []*Mutation{m1, m2})
	if topErr == nil || status.Code(topErr) != codes.Aborted {
		t.Fatalf("ApplyBulk top-level err = %v, want Aborted", topErr)
	}
	if errs != nil {
		t.Errorf("ApplyBulk errs = %v, want nil on whole-group failure", errs)
	}
	if attempts != 1 {
		t.Errorf("attempts = %d, want 1", attempts)
	}
}

// TestRetryApplyBulk_MidStreamRSTStreamNarrowsRetrySkipsServerTime verifies
// that retryable Internal errors (e.g. HTTP/2 RST_STREAM matched by
// bigtableRetryer) are handled consistently with idempotentRetryCodes:
// uncommitted idempotent entries retry while committed and ServerTime entries
// are excluded.
func TestRetryApplyBulk_MidStreamRSTStreamNarrowsRetrySkipsServerTime(t *testing.T) {
	ctx := context.Background()

	attempts := 0
	var attempt2RowKeys []string
	errInjector := func(srv interface{}, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		if !strings.HasSuffix(info.FullMethod, "MutateRows") {
			return handler(srv, ss)
		}
		req := new(btpb.MutateRowsRequest)
		must(ss.RecvMsg(req))
		attempts++
		switch attempts {
		case 1:
			must(writeMutateRowsResponse(ss, codes.OK))
			return status.Error(codes.Internal, "stream terminated by RST_STREAM")
		case 2:
			for _, e := range req.Entries {
				attempt2RowKeys = append(attempt2RowKeys, string(e.RowKey))
			}
			if got, want := len(req.Entries), 1; got != want {
				t.Fatalf("attempt 2: req.Entries len = %d, want %d; got rowKeys=%v", got, want, attempt2RowKeys)
			}
			return writeMutateRowsResponse(ss, codes.OK)
		}
		t.Fatalf("unexpected extra attempt %d", attempts)
		return nil
	}

	tbl, cleanup, err := setupDefaultFakeServer(grpc.StreamInterceptor(errInjector))
	defer cleanup()
	if err != nil {
		t.Fatalf("fake server setup: %v", err)
	}

	m1 := NewMutation()
	m1.Set("cf", "c1", 1000, []byte("v1"))
	m2 := NewMutation()
	m2.Set("cf", "c2", ServerTime, []byte("v2"))
	m3 := NewMutation()
	m3.Set("cf", "c3", 3000, []byte("v3"))

	errs, topErr := tbl.ApplyBulk(ctx, []string{"row1", "row2", "row3"}, []*Mutation{m1, m2, m3})
	if topErr != nil {
		t.Fatalf("ApplyBulk returned top-level err: %v", topErr)
	}
	if len(errs) != 3 {
		t.Fatalf("errs len = %d, want 3", len(errs))
	}
	if errs[0] != nil {
		t.Errorf("errs[0] = %v, want nil", errs[0])
	}
	if errs[1] == nil || status.Code(errs[1]) != codes.Internal {
		t.Errorf("errs[1] = %v, want Internal (RST_STREAM)", errs[1])
	}
	if errs[2] != nil {
		t.Errorf("errs[2] = %v, want nil", errs[2])
	}
	if attempts != 2 {
		t.Errorf("attempts = %d, want 2", attempts)
	}
	if want, got := []string{"row3"}, attempt2RowKeys; !equalStrings(want, got) {
		t.Errorf("attempt 2 rowKeys = %v, want %v", got, want)
	}
}

// TestRetryApplyBulk_MidStreamErrorNarrowsRetryIdempotent verifies that
// an all-idempotent batch still retries after a mid-stream failure, but
// the retry is narrowed to just the uncommitted entries -- committed
// entries are not re-sent (the server would otherwise be asked to
// re-write them for no benefit).
func TestRetryApplyBulk_MidStreamErrorNarrowsRetryIdempotent(t *testing.T) {
	ctx := context.Background()

	attempts := 0
	errInjector := func(srv interface{}, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		if !strings.HasSuffix(info.FullMethod, "MutateRows") {
			return handler(srv, ss)
		}
		req := new(btpb.MutateRowsRequest)
		must(ss.RecvMsg(req))
		attempts++
		switch attempts {
		case 1:
			must(writeMutateRowsResponse(ss, codes.OK))
			return status.Errorf(codes.Unavailable, "injected mid-stream failure")
		case 2:
			if got, want := len(req.Entries), 2; got != want {
				t.Errorf("attempt 2: req.Entries len = %d, want %d (row1 already committed, only row2+row3 should re-send)", got, want)
			}
			return writeMutateRowsResponse(ss, codes.OK, codes.OK)
		}
		t.Fatalf("unexpected extra attempt %d", attempts)
		return nil
	}

	tbl, cleanup, err := setupDefaultFakeServer(grpc.StreamInterceptor(errInjector))
	defer cleanup()
	if err != nil {
		t.Fatalf("fake server setup: %v", err)
	}

	m1 := NewMutation()
	m1.Set("cf", "c1", 1000, []byte("v1"))
	m2 := NewMutation()
	m2.Set("cf", "c2", 2000, []byte("v2"))
	m3 := NewMutation()
	m3.Set("cf", "c3", 3000, []byte("v3"))

	errs, topErr := tbl.ApplyBulk(ctx, []string{"row1", "row2", "row3"}, []*Mutation{m1, m2, m3})
	if topErr != nil {
		t.Fatalf("ApplyBulk returned top-level err: %v (errs=%v)", topErr, errs)
	}
	if errs != nil {
		t.Errorf("errs = %v, want nil (all entries OK after narrowed retry)", errs)
	}
	if attempts != 2 {
		t.Errorf("attempts = %d, want 2 (idempotent batch retries, narrowed)", attempts)
	}
}

// TestRetryApplyBulk_PreservesContextError guards against masking a
// caller's context cancellation / deadline. Callers that drive graceful
// shutdown off ctx cancellation need to see Canceled, not any synthetic
// retry error.
func TestRetryApplyBulk_PreservesContextError(t *testing.T) {
	tbl, cleanup, err := setupDefaultFakeServer()
	defer cleanup()
	if err != nil {
		t.Fatalf("fake server setup: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // pre-cancel so the RPC fails with Canceled immediately

	m := NewMutation()
	m.Set("cf", "c1", ServerTime, []byte("v"))

	_, topErr := tbl.ApplyBulk(ctx, []string{"row1"}, []*Mutation{m})
	if topErr == nil {
		t.Fatalf("ApplyBulk returned nil top-level err; want Canceled")
	}
	if got, want := status.Code(topErr), codes.Canceled; got != want {
		t.Errorf("ApplyBulk top-level err code = %v, want %v (must not mask ctx cancellation)", got, want)
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestRetryApplyBulk_UnretryableErrors(t *testing.T) {
	ctx := context.Background()

	// Intercept requests and delegate to an interceptor defined by the test case
	errCount := 0
	errInjector := func(srv interface{}, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		if strings.HasSuffix(info.FullMethod, "MutateRows") {
			return func(ss grpc.ServerStream) error {
				var err error
				req := new(btpb.MutateRowsRequest)
				must(ss.RecvMsg(req))
				switch errCount {
				case 0:
					// Give non-idempotent mutation a retryable error code.
					// Nothing should be retried.
					must(writeMutateRowsResponse(ss, codes.FailedPrecondition, codes.Aborted))
					err = nil
				case 1:
					t.Fatalf("unretryable errors: got one retry, want no retries")
				}
				errCount++
				return err
			}(ss)
		}
		return handler(ctx, ss)
	}

	tbl, cleanup, err := setupDefaultFakeServer(grpc.StreamInterceptor(errInjector))
	defer cleanup()
	if err != nil {
		t.Fatalf("fake server setup: %v", err)
	}

	errCount = 0

	m1 := NewMutation()
	m1.Set("cf", "col", 1, []byte{})
	m2 := NewMutation()
	m2.Set("cf", "col2", 1, []byte{})
	m3 := NewMutation()
	m3.Set("cf", "col3", 1, []byte{})

	niMut := NewMutation()
	niMut.Set("cf", "col", ServerTime, []byte{}) // Non-idempotent
	errCount = 0
	errors, err := tbl.ApplyBulk(ctx, []string{"row1", "row2"}, []*Mutation{m1, niMut})
	if err != nil {
		t.Fatalf("unretryable errors: request failed %v", err)
	}
	want := []error{
		status.Errorf(codes.FailedPrecondition, ""),
		status.Errorf(codes.Aborted, ""),
	}
	if !testutil.Equal(want, errors,
		cmp.Comparer(func(x, y error) bool {
			return x == y || (x != nil && y != nil && x.Error() == y.Error())
		}),
	) {
		t.Errorf("unretryable errors: got: %v, want: %v", errors, want)
	}
}

func TestRetryApplyBulk_IndividualErrorsAndDeadlineExceeded(t *testing.T) {
	ctx := context.Background()

	// Intercept requests and delegate to an interceptor defined by the test case
	errInjector := func(srv interface{}, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		if strings.HasSuffix(info.FullMethod, "MutateRows") {
			return func(ss grpc.ServerStream) error {
				return writeMutateRowsResponse(ss, codes.FailedPrecondition, codes.OK, codes.Aborted)
			}(ss)
		}
		return handler(ctx, ss)
	}

	tbl, cleanup, err := setupDefaultFakeServer(grpc.StreamInterceptor(errInjector))
	defer cleanup()
	if err != nil {
		t.Fatalf("fake server setup: %v", err)
	}

	m1 := NewMutation()
	m1.Set("cf", "col", 1, []byte{})
	m2 := NewMutation()
	m2.Set("cf", "col2", 1, []byte{})
	m3 := NewMutation()
	m3.Set("cf", "col3", 1, []byte{})

	// This should cause a deadline exceeded error.
	ctx, cancel := context.WithTimeout(ctx, -10*time.Millisecond)
	defer cancel()
	errors, err := tbl.ApplyBulk(ctx, []string{"row1", "row2", "row3"}, []*Mutation{m1, m2, m3})
	wantErr := status.Error(codes.DeadlineExceeded, context.DeadlineExceeded.Error())
	if !equalErrs(wantErr, err) {
		t.Fatalf("deadline exceeded error: got: %v, want: %v", err, wantErr)
	}
	if errors != nil {
		t.Errorf("deadline exceeded errors: got: %v, want: nil", err)
	}
}

func writeMutateRowsResponse(ss grpc.ServerStream, codes ...codes.Code) error {
	res := &btpb.MutateRowsResponse{Entries: make([]*btpb.MutateRowsResponse_Entry, len(codes))}
	for i, code := range codes {
		res.Entries[i] = &btpb.MutateRowsResponse_Entry{
			Index:  int64(i),
			Status: &rpcpb.Status{Code: int32(code), Message: ""},
		}
	}
	return ss.SendMsg(res)
}

func TestRetainRowsAfter(t *testing.T) {
	prevRowRange := NewRange("a", "z")
	prevRowKey := "m"
	want := NewOpenRange("m", "z")
	got := prevRowRange.retainRowsAfter(prevRowKey)
	if !testutil.Equal(want, got, cmp.AllowUnexported(RowRange{})) {
		t.Errorf("range retry: got %v, want %v", got, want)
	}

	prevRowRangeList := RowRangeList{NewRange("a", "d"), NewRange("e", "g"), NewRange("h", "l")}
	prevRowKey = "f"
	wantRowRangeList := RowRangeList{NewOpenRange("f", "g"), NewRange("h", "l")}
	got = prevRowRangeList.retainRowsAfter(prevRowKey)
	if !testutil.Equal(wantRowRangeList, got, cmp.AllowUnexported(RowRange{})) {
		t.Errorf("range list retry: got %v, want %v", got, wantRowRangeList)
	}

	prevRowList := RowList{"a", "b", "c", "d", "e", "f"}
	prevRowKey = "b"
	wantList := RowList{"c", "d", "e", "f"}
	got = prevRowList.retainRowsAfter(prevRowKey)
	if !testutil.Equal(wantList, got) {
		t.Errorf("list retry: got %v, want %v", got, wantList)
	}
}

// TestRetainRowsBefore verifies the sentinel behavior of each
// RowSet implementation's retainRowsBefore when called with the
// empty-string lastRowKey -- which happens on a reversed-scan retry
// that errored before any row chunk was received. All three
// implementations must return the full set unchanged; filtering with
// `key < ""` would otherwise drop every row and the ReadRows retry
// closure's `!arg.valid()` short-circuit would silently return 0 rows.
func TestRetainRowsBefore(t *testing.T) {
	t.Run("RowRange empty lastRowKey", func(t *testing.T) {
		r := NewRange("a", "z")
		got := r.retainRowsBefore("")
		if !testutil.Equal(r, got, cmp.AllowUnexported(RowRange{})) {
			t.Errorf("RowRange: got %v, want %v (unchanged)", got, r)
		}
	})
	t.Run("RowRangeList empty lastRowKey", func(t *testing.T) {
		r := RowRangeList{NewRange("a", "d"), NewRange("e", "g")}
		got := r.retainRowsBefore("")
		if !testutil.Equal(r, got, cmp.AllowUnexported(RowRange{})) {
			t.Errorf("RowRangeList: got %v, want %v (unchanged)", got, r)
		}
	})
	t.Run("RowList empty lastRowKey", func(t *testing.T) {
		r := RowList{"a", "b", "c"}
		got := r.retainRowsBefore("")
		// Prior to the fix this returned an empty RowList, which the
		// retry site at bigtable.go:243 would treat as a "no API call
		// needed" short-circuit -- silently losing every row the caller
		// asked for.
		if !testutil.Equal(r, got) {
			t.Errorf("RowList: got %v, want %v (unchanged -- silent data loss on reversed-scan pre-first-row retry)", got, r)
		}
	})
	t.Run("RowList non-empty lastRowKey still filters", func(t *testing.T) {
		r := RowList{"a", "b", "c", "d"}
		got := r.retainRowsBefore("c")
		want := RowList{"a", "b"}
		if !testutil.Equal(want, got) {
			t.Errorf("RowList: got %v, want %v", got, want)
		}
	})
}

// TestRetryReverseScanRowListPreFirstRowFailure exercises the data-loss
// regression end-to-end: a reversed ReadRows over a RowList that errors
// with a retryable code BEFORE any row chunk is delivered must retry
// with the original row set, NOT with an empty RowList that short-
// circuits past the server and returns 0 rows with a nil error.
func TestRetryReverseScanRowListPreFirstRowFailure(t *testing.T) {
	ctx := context.Background()

	attempts := 0
	var attempt2Keys []string
	errInjector := func(srv interface{}, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		if !strings.HasSuffix(info.FullMethod, "ReadRows") {
			return handler(srv, ss)
		}
		req := new(btpb.ReadRowsRequest)
		must(ss.RecvMsg(req))
		attempts++
		switch attempts {
		case 1:
			if !req.Reversed {
				t.Errorf("attempt 1: req.Reversed = false, want true")
			}
			if got, want := len(req.Rows.RowKeys), 3; got != want {
				t.Fatalf("attempt 1: req.Rows.RowKeys len = %d, want %d", got, want)
			}
			// Fail BEFORE sending any row chunk.
			return status.Errorf(codes.Unavailable, "injected pre-first-row failure")
		case 2:
			for _, k := range req.Rows.RowKeys {
				attempt2Keys = append(attempt2Keys, string(k))
			}
			must(writeReadRowsResponse(ss, "c", "b", "a"))
			return nil
		}
		t.Fatalf("unexpected extra attempt %d", attempts)
		return nil
	}

	tbl, cleanup, err := setupDefaultFakeServer(grpc.StreamInterceptor(errInjector))
	defer cleanup()
	if err != nil {
		t.Fatalf("fake server setup: %v", err)
	}

	var got []string
	if err := tbl.ReadRows(ctx, RowList{"a", "b", "c"}, func(r Row) bool {
		got = append(got, r.Key())
		return true
	}, ReverseScan()); err != nil {
		t.Fatalf("ReadRows returned err: %v", err)
	}
	if attempts != 2 {
		t.Errorf("attempts = %d, want 2 (retry must actually hit the server)", attempts)
	}
	want := []string{"c", "b", "a"}
	if !testutil.Equal(got, want) {
		t.Errorf("rows seen = %v, want %v (silent data loss if empty)", got, want)
	}
	wantKeys := []string{"a", "b", "c"}
	if !testutil.Equal(attempt2Keys, wantKeys) {
		t.Errorf("attempt 2 req.Rows.RowKeys = %v, want %v (full RowList must survive the retry narrow when no row seen yet)", attempt2Keys, wantKeys)
	}
}

// TestRetryForwardScanRowListPreFirstRowFailure is the forward-direction
// counterpart to TestRetryReverseScanRowListPreFirstRowFailure. It
// exercises the forward-scan RowList retry path, which this fix does
// NOT touch, to confirm the pre-existing behavior is preserved:
// retainRowsAfter("") on a RowList accidentally works because `key > ""`
// is true for every non-empty key, so the retry retains the full set.
func TestRetryForwardScanRowListPreFirstRowFailure(t *testing.T) {
	ctx := context.Background()

	attempts := 0
	var attempt2Keys []string
	errInjector := func(srv interface{}, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		if !strings.HasSuffix(info.FullMethod, "ReadRows") {
			return handler(srv, ss)
		}
		req := new(btpb.ReadRowsRequest)
		must(ss.RecvMsg(req))
		attempts++
		switch attempts {
		case 1:
			if req.Reversed {
				t.Errorf("attempt 1: req.Reversed = true, want false")
			}
			if got, want := len(req.Rows.RowKeys), 3; got != want {
				t.Fatalf("attempt 1: req.Rows.RowKeys len = %d, want %d", got, want)
			}
			return status.Errorf(codes.Unavailable, "injected pre-first-row failure")
		case 2:
			for _, k := range req.Rows.RowKeys {
				attempt2Keys = append(attempt2Keys, string(k))
			}
			must(writeReadRowsResponse(ss, "a", "b", "c"))
			return nil
		}
		t.Fatalf("unexpected extra attempt %d", attempts)
		return nil
	}

	tbl, cleanup, err := setupDefaultFakeServer(grpc.StreamInterceptor(errInjector))
	defer cleanup()
	if err != nil {
		t.Fatalf("fake server setup: %v", err)
	}

	var got []string
	if err := tbl.ReadRows(ctx, RowList{"a", "b", "c"}, func(r Row) bool {
		got = append(got, r.Key())
		return true
	}); err != nil {
		t.Fatalf("ReadRows returned err: %v", err)
	}
	if attempts != 2 {
		t.Errorf("attempts = %d, want 2", attempts)
	}
	wantRows := []string{"a", "b", "c"}
	if !testutil.Equal(got, wantRows) {
		t.Errorf("rows seen = %v, want %v", got, wantRows)
	}
	if !testutil.Equal(attempt2Keys, wantRows) {
		t.Errorf("attempt 2 req.Rows.RowKeys = %v, want %v (full RowList must survive forward retry too)", attempt2Keys, wantRows)
	}
}

func TestRetryReadRows(t *testing.T) {
	ctx := context.Background()

	// Intercept requests and delegate to an interceptor defined by the test case
	errCount := 0
	var f func(grpc.ServerStream) error
	errInjector := func(srv interface{}, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		if strings.HasSuffix(info.FullMethod, "ReadRows") {
			return f(ss)
		}
		return handler(ctx, ss)
	}

	tbl, cleanup, err := setupDefaultFakeServer(grpc.StreamInterceptor(errInjector))
	defer cleanup()
	if err != nil {
		t.Fatalf("fake server setup: %v", err)
	}

	errCount = 0
	// Test overall request failure and retries
	f = func(ss grpc.ServerStream) error {
		var err error
		req := new(btpb.ReadRowsRequest)
		must(ss.RecvMsg(req))
		switch errCount {
		case 0:
			// Retryable request failure
			err = status.Errorf(codes.Unavailable, "")
		case 1:
			// Write two rows then error
			if want, got := "a", string(req.Rows.RowRanges[0].GetStartKeyClosed()); want != got {
				t.Errorf("first retry, no data received yet: got %q, want %q", got, want)
			}
			must(writeReadRowsResponse(ss, "a", "b"))
			err = status.Errorf(codes.Unavailable, "")
		case 2:
			// Retryable request failure
			if want, got := "b", string(req.Rows.RowRanges[0].GetStartKeyOpen()); want != got {
				t.Errorf("2 range retries: got %q, want %q", got, want)
			}
			err = status.Errorf(codes.Unavailable, "")
		case 3:
			// Write two more rows
			must(writeReadRowsResponse(ss, "c", "d"))
			err = status.Errorf(codes.Unavailable, "")
		case 4:
			must(ss.SendMsg(&btpb.ReadRowsResponse{LastScannedRowKey: []byte("e")}))
			err = status.Errorf(codes.Unavailable, "")
		case 5:
			if want, got := "e", string(req.Rows.RowRanges[0].GetStartKeyOpen()); want != got {
				t.Errorf("3 range retries: got %q, want %q", got, want)
			}
			must(writeReadRowsResponse(ss, "f", "g"))
			err = nil
		}
		errCount++
		return err
	}

	var got []string
	must(tbl.ReadRows(ctx, NewRange("a", "z"), func(r Row) bool {
		got = append(got, r.Key())
		return true
	}))
	want := []string{"a", "b", "c", "d", "f", "g"}
	if !testutil.Equal(got, want) {
		t.Errorf("retry range integration: got %v, want %v", got, want)
	}
}

func TestRetryReadRowsLimit(t *testing.T) {
	ctx := context.Background()

	// Intercept requests and delegate to an interceptor defined by the test case
	errCount := 0
	var f func(grpc.ServerStream) error
	errInjector := func(srv interface{}, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		if strings.HasSuffix(info.FullMethod, "ReadRows") {
			return f(ss)
		}
		return handler(ctx, ss)
	}

	tbl, cleanup, err := setupDefaultFakeServer(grpc.StreamInterceptor(errInjector))
	defer cleanup()
	if err != nil {
		t.Fatalf("fake server setup: %v", err)
	}

	initialRowLimit := int64(3)

	errCount = 0
	// Test overall request failure and retries
	f = func(ss grpc.ServerStream) error {
		var err error
		req := new(btpb.ReadRowsRequest)
		must(ss.RecvMsg(req))
		switch errCount {
		case 0:
			if want, got := initialRowLimit, req.RowsLimit; want != got {
				t.Errorf("RowsLimit: got %v, want %v", got, want)
			}
			must(writeReadRowsResponse(ss, "a", "b"))
			err = status.Errorf(codes.Unavailable, "")
		case 1:
			if want, got := initialRowLimit-2, req.RowsLimit; want != got {
				t.Errorf("RowsLimit: got %v, want %v", got, want)
			}
			must(writeReadRowsResponse(ss, "c"))
			err = nil
		}
		errCount++
		return err
	}

	var got []string
	must(tbl.ReadRows(ctx, NewRange("a", "z"), func(r Row) bool {
		got = append(got, r.Key())
		return true
	}, LimitRows(initialRowLimit)))
	want := []string{"a", "b", "c"}
	if !testutil.Equal(got, want) {
		t.Errorf("retry range integration: got %v, want %v", got, want)
	}
}

func TestRetryReverseReadRows(t *testing.T) {
	ctx := context.Background()

	// Intercept requests and delegate to an interceptor defined by the test case
	errCount := 0
	var f func(grpc.ServerStream) error
	errInjector := func(srv interface{}, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		if strings.HasSuffix(info.FullMethod, "ReadRows") {
			return f(ss)
		}
		return handler(ctx, ss)
	}

	tbl, cleanup, err := setupDefaultFakeServer(grpc.StreamInterceptor(errInjector))
	defer cleanup()
	if err != nil {
		t.Fatalf("fake server setup: %v", err)
	}

	errCount = 0
	// Test overall request failure and retries
	f = func(ss grpc.ServerStream) error {
		var err error
		req := new(btpb.ReadRowsRequest)
		must(ss.RecvMsg(req))
		switch errCount {
		case 0:
			// Retryable request failure
			err = status.Errorf(codes.Unavailable, "")
		case 1:
			// Write two rows then error
			if want, got := "z", string(req.Rows.RowRanges[0].GetEndKeyClosed()); want != got {
				t.Errorf("first retry, no data received yet: got %q, want %q", got, want)
			}
			must(writeReadRowsResponse(ss, "g", "f"))
			err = status.Errorf(codes.Unavailable, "")
		case 2:
			// Retryable request failure
			if want, got := "f", string(req.Rows.RowRanges[0].GetEndKeyOpen()); want != got {
				t.Errorf("2 range retries: got %q, want %q", got, want)
			}
			err = status.Errorf(codes.Unavailable, "")
		case 3:
			must(ss.SendMsg(&btpb.ReadRowsResponse{LastScannedRowKey: []byte("e")}))
			err = status.Errorf(codes.Unavailable, "")
		case 4:
			if want, got := "e", string(req.Rows.RowRanges[0].GetEndKeyOpen()); want != got {
				t.Errorf("3 range retries: got %q, want %q", got, want)
			}
			// Write two more rows
			must(writeReadRowsResponse(ss, "d", "c"))
			err = status.Errorf(codes.Unavailable, "")
		case 5:
			if want, got := "c", string(req.Rows.RowRanges[0].GetEndKeyOpen()); want != got {
				t.Errorf("3 range retries: got %q, want %q", got, want)
			}
			must(writeReadRowsResponse(ss, "b", "a"))
			err = nil
		}
		errCount++
		return err
	}

	var got []string
	must(tbl.ReadRows(ctx, NewClosedRange("a", "z"), func(r Row) bool {
		got = append(got, r.Key())
		return true
	}, ReverseScan()))
	want := []string{"g", "f", "d", "c", "b", "a"}
	if !testutil.Equal(got, want) {
		t.Errorf("retry range integration: got %v, want %v", got, want)
	}
}

func TestReadRows_EmptyLastScannedRowKey_ForwardRangeRetry(t *testing.T) {
	var attempt int
	errInjector := func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, next grpc.StreamHandler) error {
		if !strings.HasSuffix(info.FullMethod, "ReadRows") {
			return next(srv, ss)
		}
		req := new(btpb.ReadRowsRequest)
		if err := ss.RecvMsg(req); err != nil {
			return err
		}
		attempt++
		switch attempt {
		case 1:
			if err := writeReadRowsResponse(ss, "a", "b"); err != nil {
				return err
			}
			// A non-nil empty []byte{} LastScannedRowKey must not overwrite prevRowKey to "".
			if err := ss.SendMsg(&btpb.ReadRowsResponse{LastScannedRowKey: []byte{}}); err != nil {
				return err
			}
			return status.Error(codes.Unavailable, "transient failure")
		case 2:
			if got := string(req.GetRows().GetRowRanges()[0].GetStartKeyOpen()); got != "b" {
				t.Errorf("retry StartKeyOpen = %q, want %q", got, "b")
			}
			return writeReadRowsResponse(ss, "c", "d")
		default:
			return status.Errorf(codes.Internal, "unexpected attempt %d", attempt)
		}
	}

	tbl, cleanup, err := setupDefaultFakeServer(grpc.StreamInterceptor(errInjector))
	if err != nil {
		t.Fatalf("setupDefaultFakeServer() failed: %v", err)
	}
	t.Cleanup(cleanup)

	var got []string
	if err := tbl.ReadRows(t.Context(), NewRange("a", "z"), func(r Row) bool {
		got = append(got, r.Key())
		return true
	}); err != nil {
		t.Fatalf("ReadRows(NewRange(\"a\", \"z\")) unexpected error: %v", err)
	}
	want := []string{"a", "b", "c", "d"}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("ReadRows(NewRange(\"a\", \"z\")) keys diff (-want +got):\n%s", diff)
	}
}

func TestReadRows_EmptyLastScannedRowKey_ReverseRowListRetry(t *testing.T) {
	var attempt int
	errInjector := func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, next grpc.StreamHandler) error {
		if !strings.HasSuffix(info.FullMethod, "ReadRows") {
			return next(srv, ss)
		}
		req := new(btpb.ReadRowsRequest)
		if err := ss.RecvMsg(req); err != nil {
			return err
		}
		attempt++
		switch attempt {
		case 1:
			if err := writeReadRowsResponse(ss, "d", "c"); err != nil {
				return err
			}
			// A non-nil empty []byte{} must not wipe prevRowKey to "", which would make
			// RowList.retainRowsBefore("") drop all remaining keys.
			if err := ss.SendMsg(&btpb.ReadRowsResponse{LastScannedRowKey: []byte{}}); err != nil {
				return err
			}
			return status.Error(codes.Unavailable, "transient failure")
		case 2:
			var gotKeys []string
			for _, k := range req.GetRows().GetRowKeys() {
				gotKeys = append(gotKeys, string(k))
			}
			wantKeys := []string{"a", "b"}
			if diff := cmp.Diff(wantKeys, gotKeys); diff != "" {
				t.Errorf("retry RowKeys diff (-want +got):\n%s", diff)
			}
			return writeReadRowsResponse(ss, "b", "a")
		default:
			return status.Errorf(codes.Internal, "unexpected attempt %d", attempt)
		}
	}

	tbl, cleanup, err := setupDefaultFakeServer(grpc.StreamInterceptor(errInjector))
	if err != nil {
		t.Fatalf("setupDefaultFakeServer() failed: %v", err)
	}
	t.Cleanup(cleanup)

	var got []string
	if err := tbl.ReadRows(t.Context(), RowList{"a", "b", "c", "d"}, func(r Row) bool {
		got = append(got, r.Key())
		return true
	}, ReverseScan()); err != nil {
		t.Fatalf("ReadRows(RowList, ReverseScan) unexpected error: %v", err)
	}
	want := []string{"d", "c", "b", "a"}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("ReadRows(RowList, ReverseScan) keys diff (-want +got):\n%s", diff)
	}
}

func TestReadRows_OutOfOrderAcrossRetryFails(t *testing.T) {
	var attempt int
	errInjector := func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, next grpc.StreamHandler) error {
		if !strings.HasSuffix(info.FullMethod, "ReadRows") {
			return next(srv, ss)
		}
		req := new(btpb.ReadRowsRequest)
		if err := ss.RecvMsg(req); err != nil {
			return err
		}
		attempt++
		switch attempt {
		case 1:
			if err := writeReadRowsResponse(ss, "m"); err != nil {
				return err
			}
			return status.Error(codes.Unavailable, "transient failure")
		case 2:
			// Send an out-of-order LastScannedRowKey <= "m" on the retry stream.
			return ss.SendMsg(&btpb.ReadRowsResponse{LastScannedRowKey: []byte("d")})
		default:
			return status.Errorf(codes.Internal, "unexpected attempt %d", attempt)
		}
	}

	tbl, cleanup, err := setupDefaultFakeServer(grpc.StreamInterceptor(errInjector))
	if err != nil {
		t.Fatalf("setupDefaultFakeServer() failed: %v", err)
	}
	t.Cleanup(cleanup)

	var got []string
	err = tbl.ReadRows(t.Context(), NewRange("a", "z"), func(r Row) bool {
		got = append(got, r.Key())
		return true
	})
	if err == nil {
		t.Errorf("ReadRows(NewRange(\"a\", \"z\")) = nil, want non-nil out-of-order error")
	}
	if attempt != 2 {
		t.Errorf("ReadRows(NewRange(\"a\", \"z\")) attempts = %d, want 2", attempt)
	}
	want := []string{"m"}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("ReadRows(NewRange(\"a\", \"z\")) yielded keys diff (-want +got):\n%s", diff)
	}
}

func TestReadRows_OutOfOrderLastScannedRowKeyFailsWithoutRetry(t *testing.T) {
	tests := []struct {
		name      string
		reversed  bool
		responses []*btpb.ReadRowsResponse
		wantYield []string
	}{
		{
			name:     "forward_out_of_order_scanned_key",
			reversed: false,
			responses: []*btpb.ReadRowsResponse{
				readRowsChunkResponse("m"),
				{LastScannedRowKey: []byte("d")},
			},
			wantYield: []string{"m"},
		},
		{
			name:     "forward_chunk_out_of_order_after_scanned_key",
			reversed: false,
			responses: []*btpb.ReadRowsResponse{
				readRowsChunkResponse("b"),
				{LastScannedRowKey: []byte("m")},
				readRowsChunkResponse("f"),
			},
			wantYield: []string{"b"},
		},
		{
			name:     "reverse_out_of_order_scanned_key",
			reversed: true,
			responses: []*btpb.ReadRowsResponse{
				readRowsChunkResponse("f"),
				{LastScannedRowKey: []byte("m")},
			},
			wantYield: []string{"f"},
		},
		{
			name:     "reverse_chunk_out_of_order_after_scanned_key",
			reversed: true,
			responses: []*btpb.ReadRowsResponse{
				readRowsChunkResponse("m"),
				{LastScannedRowKey: []byte("f")},
				readRowsChunkResponse("h"),
			},
			wantYield: []string{"m"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			attempts := 0
			errInjector := func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, next grpc.StreamHandler) error {
				if !strings.HasSuffix(info.FullMethod, "ReadRows") {
					return next(srv, ss)
				}
				req := new(btpb.ReadRowsRequest)
				if err := ss.RecvMsg(req); err != nil {
					return err
				}
				attempts++
				for _, resp := range tc.responses {
					if err := ss.SendMsg(resp); err != nil {
						return err
					}
				}
				return nil
			}

			tbl, cleanup, err := setupDefaultFakeServer(grpc.StreamInterceptor(errInjector))
			if err != nil {
				t.Fatalf("setupDefaultFakeServer() failed: %v", err)
			}
			t.Cleanup(cleanup)

			var opts []ReadOption
			if tc.reversed {
				opts = append(opts, ReverseScan())
			}

			var gotYield []string
			err = tbl.ReadRows(t.Context(), NewClosedRange("a", "z"), func(r Row) bool {
				gotYield = append(gotYield, r.Key())
				return true
			}, opts...)
			if err == nil {
				t.Errorf("ReadRows(%s) = nil, want non-nil out-of-order error", tc.name)
			}
			if attempts != 1 {
				t.Errorf("ReadRows(%s) attempts = %d, want 1 (unretryable)", tc.name, attempts)
			}
			if diff := cmp.Diff(tc.wantYield, gotYield); diff != "" {
				t.Errorf("ReadRows(%s) yielded keys diff (-want +got):\n%s", tc.name, diff)
			}
		})
	}
}

func readRowsChunkResponse(rowKeys ...string) *btpb.ReadRowsResponse {
	chunks := make([]*btpb.ReadRowsResponse_CellChunk, 0, len(rowKeys))
	for _, key := range rowKeys {
		chunks = append(chunks, &btpb.ReadRowsResponse_CellChunk{
			RowKey:     []byte(key),
			FamilyName: &wrapperspb.StringValue{Value: "fm"},
			Qualifier:  &wrapperspb.BytesValue{Value: []byte("col")},
			RowStatus:  &btpb.ReadRowsResponse_CellChunk_CommitRow{CommitRow: true},
		})
	}
	return &btpb.ReadRowsResponse{Chunks: chunks}
}

func writeReadRowsResponse(ss grpc.ServerStream, rowKeys ...string) error {
	var chunks []*btpb.ReadRowsResponse_CellChunk
	for _, key := range rowKeys {
		chunks = append(chunks, &btpb.ReadRowsResponse_CellChunk{
			RowKey:     []byte(key),
			FamilyName: &wrapperspb.StringValue{Value: "fm"},
			Qualifier:  &wrapperspb.BytesValue{Value: []byte("col")},
			RowStatus:  &btpb.ReadRowsResponse_CellChunk_CommitRow{CommitRow: true},
		})
	}
	return ss.SendMsg(&btpb.ReadRowsResponse{Chunks: chunks})
}

func must(err error) {
	if err != nil {
		panic(err)
	}
}

func TestMutationsAreRetryable(t *testing.T) {
	explicitSet := &btpb.Mutation{
		Mutation: &btpb.Mutation_SetCell_{
			SetCell: &btpb.Mutation_SetCell{
				FamilyName:      "cf",
				ColumnQualifier: []byte("q"),
				TimestampMicros: 1000,
				Value:           []byte("v"),
			},
		},
	}
	serverTimeSet := &btpb.Mutation{
		Mutation: &btpb.Mutation_SetCell_{
			SetCell: &btpb.Mutation_SetCell{
				FamilyName:      "cf",
				ColumnQualifier: []byte("q"),
				TimestampMicros: int64(ServerTime),
				Value:           []byte("v"),
			},
		},
	}
	addToCell := &btpb.Mutation{
		Mutation: &btpb.Mutation_AddToCell_{
			AddToCell: &btpb.Mutation_AddToCell{
				FamilyName: "cf",
			},
		},
	}
	mergeToCell := &btpb.Mutation{
		Mutation: &btpb.Mutation_MergeToCell_{
			MergeToCell: &btpb.Mutation_MergeToCell{
				FamilyName: "cf",
			},
		},
	}
	deleteRow := &btpb.Mutation{
		Mutation: &btpb.Mutation_DeleteFromRow_{
			DeleteFromRow: &btpb.Mutation_DeleteFromRow{},
		},
	}

	tests := []struct {
		name string
		muts []*btpb.Mutation
		want bool
	}{
		{name: "explicit_set_cell", muts: []*btpb.Mutation{explicitSet}, want: true},
		{name: "delete_from_row", muts: []*btpb.Mutation{deleteRow}, want: true},
		{name: "server_time_set_cell", muts: []*btpb.Mutation{serverTimeSet}, want: false},
		{name: "add_to_cell", muts: []*btpb.Mutation{addToCell}, want: false},
		{name: "merge_to_cell", muts: []*btpb.Mutation{mergeToCell}, want: false},
		{name: "mixed_explicit_and_add_to_cell", muts: []*btpb.Mutation{explicitSet, addToCell}, want: false},
		{name: "mixed_explicit_and_merge_to_cell", muts: []*btpb.Mutation{explicitSet, mergeToCell}, want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := mutationsAreRetryable(tc.muts); got != tc.want {
				t.Errorf("mutationsAreRetryable(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}

func TestRetryApply_NonIdempotentAggregateNotRetried(t *testing.T) {
	tests := []struct {
		name         string
		buildMut     func() *Mutation
		wantAttempts int
	}{
		{
			name: "AddToCell",
			buildMut: func() *Mutation {
				m := NewMutation()
				m.AddIntToCell("cf", "q", 1000, 1)
				return m
			},
			wantAttempts: 1,
		},
		{
			name: "MergeToCell",
			buildMut: func() *Mutation {
				m := NewMutation()
				m.MergeBytesToCell("cf", "q", 1000, []byte{0, 0, 0, 0, 0, 0, 0, 1})
				return m
			},
			wantAttempts: 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			attempts := 0
			errInjector := func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
				if strings.HasSuffix(info.FullMethod, "MutateRow") {
					attempts++
					if attempts == 1 {
						return nil, status.Error(codes.Unavailable, "transient error after commit")
					}
					return &btpb.MutateRowResponse{}, nil
				}
				return handler(ctx, req)
			}

			tbl, cleanup, err := setupDefaultFakeServer(grpc.UnaryInterceptor(errInjector))
			if err != nil {
				t.Fatalf("setupDefaultFakeServer() failed: %v", err)
			}
			t.Cleanup(cleanup)

			err = tbl.Apply(t.Context(), "row1", tc.buildMut())
			if got := status.Code(err); got != codes.Unavailable {
				t.Errorf("Apply(%s) code = %v, want %v (err=%v)", tc.name, got, codes.Unavailable, err)
			}
			if attempts != tc.wantAttempts {
				t.Errorf("Apply(%s) attempts = %d, want %d (must not retry non-idempotent aggregate)", tc.name, attempts, tc.wantAttempts)
			}
		})
	}
}

func TestRetryApplyBulk_NonIdempotentAggregateNotRetried(t *testing.T) {
	attempts := 0
	errInjector := func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		if !strings.HasSuffix(info.FullMethod, "MutateRows") {
			return handler(srv, ss)
		}
		req := new(btpb.MutateRowsRequest)
		must(ss.RecvMsg(req))
		attempts++
		if attempts == 1 {
			must(writeMutateRowsResponse(ss, codes.Unavailable, codes.Unavailable))
			return nil
		}
		t.Errorf("unexpected retry attempt %d for non-idempotent aggregate entries", attempts)
		return status.Error(codes.Internal, "unexpected retry")
	}

	tbl, cleanup, err := setupDefaultFakeServer(grpc.StreamInterceptor(errInjector))
	if err != nil {
		t.Fatalf("setupDefaultFakeServer() failed: %v", err)
	}
	t.Cleanup(cleanup)

	m1 := NewMutation()
	m1.AddIntToCell("cf", "q1", 1000, 1)
	m2 := NewMutation()
	m2.MergeBytesToCell("cf", "q2", 1000, []byte{0, 0, 0, 0, 0, 0, 0, 1})

	errs, err := tbl.ApplyBulk(t.Context(), []string{"row1", "row2"}, []*Mutation{m1, m2})
	if err != nil {
		t.Fatalf("ApplyBulk top-level err = %v, want nil", err)
	}
	if attempts != 1 {
		t.Errorf("ApplyBulk attempts = %d, want 1", attempts)
	}
	for i, e := range errs {
		if got := status.Code(e); got != codes.Unavailable {
			t.Errorf("errs[%d] code = %v, want %v", i, got, codes.Unavailable)
		}
	}
}
