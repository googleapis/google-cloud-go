// Copyright 2022 Google LLC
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

package firestore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	pb "cloud.google.com/go/firestore/apiv1/firestorepb"
	"cloud.google.com/go/internal/testutil"
	"golang.org/x/time/rate"
	"google.golang.org/api/option"
	"google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/genproto/googleapis/type/latlng"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	grpcstatus "google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

type bulkwriterTestCase struct {
	name            string
	test            func(*BulkWriter) (*BulkWriterJob, error)
	setupMockServer func(c *Client, docPrefix string, srv *mockServer)
	wantErrorCode   codes.Code
}

// setupMockServer adds expected write requests and correct mocked responses
// to the mockServer.
func setupMockServer(c *Client, docPrefix string, srv *mockServer) {
	// Create
	srv.addRPC(
		&pb.BatchWriteRequest{
			Database: c.path(),
			Writes: []*pb.Write{
				{
					Operation: &pb.Write_Update{
						Update: &pb.Document{
							Name:   docPrefix + "a",
							Fields: testFields,
						},
					},
					CurrentDocument: &pb.Precondition{
						ConditionType: &pb.Precondition_Exists{
							Exists: false,
						},
					},
				},
			},
		},
		&pb.BatchWriteResponse{
			WriteResults: []*pb.WriteResult{
				{UpdateTime: aTimestamp},
			},
			Status: []*status.Status{
				{
					Code:    int32(codes.OK),
					Message: "create test successful",
				},
			},
		},
	)

	// Set
	srv.addRPC(
		&pb.BatchWriteRequest{
			Database: c.path(),
			Writes: []*pb.Write{
				{
					Operation: &pb.Write_Update{
						Update: &pb.Document{
							Name:   docPrefix + "b",
							Fields: testFields,
						},
					},
				},
			},
		},
		&pb.BatchWriteResponse{
			WriteResults: []*pb.WriteResult{
				{UpdateTime: aTimestamp2},
			},
			Status: []*status.Status{
				{
					Code:    int32(codes.OK),
					Message: "set test successful",
				},
			},
		},
	)

	// Delete
	srv.addRPC(
		&pb.BatchWriteRequest{
			Database: c.path(),
			Writes: []*pb.Write{
				{
					Operation: &pb.Write_Delete{
						Delete: docPrefix + "c",
					},
				},
			},
		},
		&pb.BatchWriteResponse{
			WriteResults: []*pb.WriteResult{
				{UpdateTime: aTimestamp3},
			},
			Status: []*status.Status{
				{
					Code:    int32(codes.OK),
					Message: "delete test successful",
				},
			},
		},
	)

	// Update
	srv.addRPC(
		&pb.BatchWriteRequest{
			Database: c.path(),
			Writes: []*pb.Write{
				{
					Operation: &pb.Write_Update{
						Update: &pb.Document{
							Name:   docPrefix + "f",
							Fields: map[string]*pb.Value{"*": intval(3)},
						},
					},
					UpdateMask: &pb.DocumentMask{FieldPaths: []string{"`*`"}},
					CurrentDocument: &pb.Precondition{
						ConditionType: &pb.Precondition_Exists{
							Exists: true,
						},
					},
				},
			},
		},
		&pb.BatchWriteResponse{
			WriteResults: []*pb.WriteResult{
				{UpdateTime: aTimestamp3},
			},
			Status: []*status.Status{
				{
					Code:    int32(codes.OK),
					Message: "update test successful",
				},
			},
		},
	)
}

func TestBulkWriter(t *testing.T) {
	c, srv, cleanup := newMock(t)
	defer cleanup()

	docPrefix := c.Collection("C").Path + "/"

	setupMockServer(c, docPrefix, srv)

	ctx := context.Background()
	bw := c.BulkWriter(ctx)
	wantWRs := []*WriteResult{{aTime}, {aTime2}, {aTime3}, {aTime3}}
	tcs := []bulkwriterTestCase{
		{
			name: "Create()",
			test: func(b *BulkWriter) (*BulkWriterJob, error) {
				return b.Create(c.Doc("C/a"), testData)
			},
		},
		{
			name: "Set()",
			test: func(b *BulkWriter) (*BulkWriterJob, error) { return b.Set(c.Doc("C/b"), testData) },
		},
		{
			name: "Delete()",
			test: func(b *BulkWriter) (*BulkWriterJob, error) {
				return b.Delete(c.Doc("C/c"))
			},
		},
		{
			name: "Update()",
			test: func(b *BulkWriter) (*BulkWriterJob, error) {
				return b.Update(c.Doc("C/f"), []Update{{FieldPath: []string{"*"}, Value: 3}})
			},
		},
	}

	for i, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			j, err := tc.test(bw)
			if err != nil {
				t.Errorf("bulkwriter: cannot call %s for document\n", tc.name)
			}
			if j == nil {
				t.Fatalf("bulkwriter: got nil WriteResult for call to %s\n", tc.name)
			}

			bw.Flush()

			wr, err := j.Results()
			if err != nil {
				t.Errorf("bulkwriter:\nwanted %v,\n, got error: %v", wantWRs[i], err)
			}

			if !testEqual(wr, wantWRs[i]) {
				t.Errorf("bulkwriter:\nwanted %v,\n got %v\n", wantWRs[i], wr)
			}
		})
	}
}

func TestBulkWriterErrors(t *testing.T) {
	c, _, cleanup := newMock(t)
	defer cleanup()
	ctx, cancel := context.WithCancel(context.Background())
	b := c.BulkWriter(ctx)

	tcs := []bulkwriterTestCase{
		{
			name: "empty document reference",
			test: func(b *BulkWriter) (*BulkWriterJob, error) {
				return b.Delete(nil)
			},
		},
		{
			name: "cannot write to same document twice",
			test: func(b *BulkWriter) (*BulkWriterJob, error) {
				b.Create(c.Doc("C/a"), testData)
				return b.Delete(c.Doc("C/a"))
			},
		},
		{
			name: "cannot ask a closed BulkWriter to write",
			test: func(b *BulkWriter) (*BulkWriterJob, error) {
				cancel()
				b.End()
				return b.Delete(c.Doc("C/b"))
			},
		},
		{
			name: "cannot write with cancelled context",
			test: func(ignored *BulkWriter) (*BulkWriterJob, error) {
				ctx, cancel := context.WithCancel(context.Background())
				bw := c.BulkWriter(ctx)
				cancel()
				return bw.Delete(c.Doc("C/c"))
			},
		},
	}

	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tc.test(b)
			if err == nil {
				t.Fatalf("wanted error, got nil value")
			}
		})
	}
}

func TestBulkWriterRetries(t *testing.T) {
	c, srv, cleanup := newMock(t)
	defer cleanup()

	docPrefix := c.Collection("C").Path + "/"

	ctx := context.Background()

	tcs := []bulkwriterTestCase{
		{
			name: "should not retry non-retryable error codes",
			test: func(b *BulkWriter) (*BulkWriterJob, error) {
				return b.Create(c.Doc("C/a"), testData)
			},
			wantErrorCode: codes.Internal,
			setupMockServer: func(c *Client, docPrefix string, srv *mockServer) {
				srv.reset()
				srv.addRPC(
					&pb.BatchWriteRequest{
						Database: c.path(),
						Writes: []*pb.Write{
							{
								Operation: &pb.Write_Update{
									Update: &pb.Document{
										Name:   docPrefix + "a",
										Fields: testFields,
									},
								},
								CurrentDocument: &pb.Precondition{
									ConditionType: &pb.Precondition_Exists{
										Exists: false,
									},
								},
							},
						},
					},
					&pb.BatchWriteResponse{
						WriteResults: []*pb.WriteResult{
							{UpdateTime: aTimestamp},
						},
						Status: []*status.Status{
							{
								Code: int32(codes.Internal),
							},
						},
					},
				)
			},
		},
		{
			name: "should retry retryable error codes",
			test: func(bw *BulkWriter) (*BulkWriterJob, error) {
				return bw.Create(c.Doc("C/a"), testData)
			},
			setupMockServer: func(c *Client, docPrefix string, srv *mockServer) {
				srv.reset()
				srv.addRPC(
					&pb.BatchWriteRequest{
						Database: c.path(),
						Writes: []*pb.Write{
							{
								Operation: &pb.Write_Update{
									Update: &pb.Document{
										Name:   docPrefix + "a",
										Fields: testFields,
									},
								},
								CurrentDocument: &pb.Precondition{
									ConditionType: &pb.Precondition_Exists{
										Exists: false,
									},
								},
							},
						},
					},
					&pb.BatchWriteResponse{
						WriteResults: []*pb.WriteResult{
							{UpdateTime: aTimestamp},
						},
						Status: []*status.Status{
							{
								Code: int32(codes.Aborted),
							},
						},
					})
				srv.addRPC(
					&pb.BatchWriteRequest{
						Database: c.path(),
						Writes: []*pb.Write{
							{
								Operation: &pb.Write_Update{
									Update: &pb.Document{
										Name:   docPrefix + "a",
										Fields: testFields,
									},
								},
								CurrentDocument: &pb.Precondition{
									ConditionType: &pb.Precondition_Exists{
										Exists: false,
									},
								},
							},
						},
					},
					&pb.BatchWriteResponse{
						WriteResults: []*pb.WriteResult{
							{UpdateTime: aTimestamp},
						},
						Status: []*status.Status{
							{
								Code:    int32(codes.OK),
								Message: "create test successful",
							},
						},
					},
				)
			},
		},
	}

	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			tc.setupMockServer(c, docPrefix, srv)
			bw := c.BulkWriter(ctx)
			j, err := tc.test(bw)
			if err != nil {
				t.Errorf("bulkwriter: cannot call %s for document\n", tc.name)
			}
			if j == nil {
				t.Fatalf("bulkwriter: got nil WriteResult for call to %s\n", tc.name)
			}

			bw.Flush()

			_, err = j.Results()

			errStatus, _ := grpcstatus.FromError(err)
			if (tc.wantErrorCode == 0 && err != nil) ||
				(tc.wantErrorCode != 0 && err == nil) ||
				(tc.wantErrorCode != 0 && err != nil && errStatus.Code() != tc.wantErrorCode) {
				t.Errorf("bulkwriter err: want %v, got %v", tc.wantErrorCode, err)
			}
		})
	}
}

// TestBulkWriterConcurrent checks for race conditions when adding writes
// from multiple goroutines.
func TestBulkWriterConcurrent(t *testing.T) {
	c, srv, cleanup := newMock(t)
	defer cleanup()

	const numWrites = 100
	const batchSize = 20
	const numBatches = numWrites / batchSize

	// 1. Setup the mock server to accept 5 batches (100 / 20 = 5).
	// We use `nil` for the request to avoid flaky order-dependent checks.
	// We are testing for a client-side race, not server-side request generation.
	for range numBatches {
		resp := &pb.BatchWriteResponse{}
		// Create a full batch of 20 successful responses
		for range batchSize {
			resp.WriteResults = append(resp.WriteResults, &pb.WriteResult{UpdateTime: aTimestamp})
			resp.Status = append(resp.Status, &status.Status{Code: int32(codes.OK)})
		}
		srv.addRPC(nil, resp)
	}

	ctx := context.Background()
	bw := c.BulkWriter(ctx)

	var wg sync.WaitGroup
	jobs := make([]*BulkWriterJob, numWrites)
	// Use a channel to safely report errors from goroutines
	errChan := make(chan error, numWrites)

	// 2. Launch 100 goroutines to add writes concurrently.
	for i := range numWrites {
		wg.Add(1)
		go func(docNum int) {
			defer wg.Done()

			docID := fmt.Sprintf("C/doc%d", docNum)

			docRef := c.Doc(docID)
			job, err := bw.Create(docRef, testData)
			if err != nil {
				errChan <- fmt.Errorf("bw.Create failed for doc %s: %v", docID, err)
				return
			}
			jobs[docNum] = job
		}(i)
	}

	// 3. Wait for all goroutines to finish adding their writes
	wg.Wait()
	close(errChan)

	// Check for any errors during the "add" phase
	for err := range errChan {
		t.Error(err)
	}

	// 4. Flush all writes to the server
	bw.Flush()

	// 5. Check all results
	for i, job := range jobs {
		if job == nil {
			t.Errorf("job %d is nil", i)
			continue
		}
		wr, err := job.Results()
		if err != nil {
			t.Errorf("job %d returned error: %v", i, err)
		}
		if wr == nil && err == nil {
			t.Errorf("job %d returned nil WriteResult and nil error", i)
		}
	}
}

func TestBulkWriterSendCancelled(t *testing.T) {
	c, _, cleanup := newMock(t)
	defer cleanup()

	ctx, cancel := context.WithCancel(context.Background())
	bw := c.BulkWriter(ctx)

	j, err := bw.Create(c.Doc("C/a"), testData)
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	cancel() // Cancel context before Flush/send can complete successfully

	bw.Flush()

	_, err = j.Results()
	if err == nil {
		t.Fatal("wanted error, got nil")
	}
	if err != context.Canceled {
		t.Errorf("want context.Canceled, got %v", err)
	}
}

func TestBulkWriterBackpressure(t *testing.T) {
	c, _, cleanup := newMock(t)
	defer cleanup()

	ctx := context.Background()
	ctxTimeout, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()

	bw := c.BulkWriter(ctxTimeout)

	w, err := c.Doc("C/a").newCreateWrites(testData)
	if err != nil {
		t.Fatalf("newCreateWrites failed: %v", err)
	}
	// Set the limit to exactly the size of the first write request.
	bw.batcher.bufferedByteLimit = proto.Size(w[0])

	// First write adds successfully as the buffer is initially empty.
	_, err = bw.Create(c.Doc("C/a"), testData)
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	// Second write blocks because the limit is exceeded, eventually timing out.
	_, err = bw.Create(c.Doc("C/b"), testData)
	if err == nil {
		t.Error("wanted error due to timeout from backpressure, got nil")
	}
	if err != context.DeadlineExceeded {
		t.Errorf("wanted context.DeadlineExceeded, got %v", err)
	}
}

func TestBulkWriterBackpressureThrottling(t *testing.T) {
	c, srv, cleanup := newMock(t)
	defer cleanup()

	// Use wildcard RPC matching so that Flush works correctly
	srv.reset()
	for range 2 {
		srv.addRPC(nil, &pb.BatchWriteResponse{
			WriteResults: []*pb.WriteResult{{UpdateTime: aTimestamp}},
			Status:       []*status.Status{{Code: int32(codes.OK)}},
		})
	}

	ctx := context.Background()
	bw := c.BulkWriter(ctx)

	w, err := c.Doc("C/a").newCreateWrites(testData)
	if err != nil {
		t.Fatalf("newCreateWrites failed: %v", err)
	}
	// Set the limit to exactly the size of the first write request.
	bw.batcher.bufferedByteLimit = proto.Size(w[0])

	// First write adds successfully as the buffer is initially empty.
	_, err = bw.Create(c.Doc("C/a"), testData)
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	// The second write will block since the buffer is already at limit.
	doneChan := make(chan struct{})
	var secondJob *BulkWriterJob
	var secondErr error

	go func() {
		secondJob, secondErr = bw.Create(c.Doc("C/b"), testData)
		close(doneChan)
	}()

	// Wait for a short duration to let the goroutine run and block
	select {
	case <-doneChan:
		t.Fatal("Create() unblocked before Flush(), expected it to block due to backpressure")
	case <-time.After(200 * time.Millisecond):
		// Good, it's blocked as expected.
	}

	// Now Flush the first write so that the buffer empties and makes room.
	bw.Flush()

	// The second Create() should unblock immediately and finish successfully.
	select {
	case <-doneChan:
		// Success, it unblocked!
	case <-time.After(1 * time.Second):
		t.Fatal("Create() timed out after Flush, expected it to unblock")
	}

	if secondErr != nil {
		t.Fatalf("Second Create() returned error: %v", secondErr)
	}
	if secondJob == nil {
		t.Fatal("Second Create() returned nil BulkWriterJob")
	}
}

type recordedBatch struct {
	wireBytes int
	docNames  []string
}

type recordingBatchWriteServer struct {
	pb.UnimplementedFirestoreServer

	mu      sync.Mutex
	batches []recordedBatch
	handle  func(ctx context.Context, req *pb.BatchWriteRequest) (*pb.BatchWriteResponse, error)
}

func (s *recordingBatchWriteServer) BatchWrite(ctx context.Context, req *pb.BatchWriteRequest) (*pb.BatchWriteResponse, error) {
	rec := recordedBatch{
		wireBytes: proto.Size(req),
		docNames:  writeDocNames(req.GetWrites()),
	}
	s.mu.Lock()
	s.batches = append(s.batches, rec)
	h := s.handle
	s.mu.Unlock()

	if h != nil {
		return h(ctx, req)
	}
	return okBatchWriteResponse(len(req.GetWrites())), nil
}

func (s *recordingBatchWriteServer) recordedBatches() []recordedBatch {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]recordedBatch, len(s.batches))
	copy(out, s.batches)
	return out
}

func writeDocNames(writes []*pb.Write) []string {
	names := make([]string, len(writes))
	for i, w := range writes {
		switch op := w.GetOperation().(type) {
		case *pb.Write_Update:
			names[i] = op.Update.GetName()
		case *pb.Write_Delete:
			names[i] = op.Delete
		case *pb.Write_Transform:
			names[i] = op.Transform.GetDocument()
		}
	}
	return names
}

func okBatchWriteResponse(n int) *pb.BatchWriteResponse {
	resp := &pb.BatchWriteResponse{
		WriteResults: make([]*pb.WriteResult, n),
		Status:       make([]*status.Status, n),
	}
	for i := range n {
		resp.WriteResults[i] = &pb.WriteResult{UpdateTime: aTimestamp}
		resp.Status[i] = &status.Status{Code: int32(codes.OK)}
	}
	return resp
}

func newLargeMockClient(t *testing.T, handle func(ctx context.Context, req *pb.BatchWriteRequest) (*pb.BatchWriteResponse, error)) (*Client, *recordingBatchWriteServer, func()) {
	t.Helper()
	t.Setenv("FIRESTORE_EMULATOR_HOST", "")
	srv, err := testutil.NewServerWithAddress(
		"127.0.0.1:0",
		grpc.MaxRecvMsgSize(math.MaxInt32),
		grpc.MaxSendMsgSize(math.MaxInt32),
	)
	if err != nil {
		t.Fatal(err)
	}
	rec := &recordingBatchWriteServer{handle: handle}
	pb.RegisterFirestoreServer(srv.Gsrv, rec)
	srv.Start()

	conn, err := grpc.NewClient(
		srv.Addr,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(
			grpc.MaxCallRecvMsgSize(math.MaxInt32),
			grpc.MaxCallSendMsgSize(math.MaxInt32),
		),
	)
	if err != nil {
		srv.Close()
		t.Fatal(err)
	}
	client, err := NewClient(context.Background(), "projectID", option.WithGRPCConn(conn))
	if err != nil {
		conn.Close()
		srv.Close()
		t.Fatal(err)
	}
	cleanup := func() {
		client.Close()
		conn.Close()
		srv.Close()
	}
	return client, rec, cleanup
}

func validateBatchesBudget(batches []recordedBatch, wantTotalWrites int) error {
	totalWrites := 0
	for i, b := range batches {
		if len(b.docNames) == 0 {
			return fmt.Errorf("batch %d has 0 writes", i)
		}
		if len(b.docNames) > maxBatchSize {
			return fmt.Errorf("batch %d has %d writes, want <= %d", i, len(b.docNames), maxBatchSize)
		}
		if len(b.docNames) > 1 && b.wireBytes > maxBatchPayloadBytes {
			return fmt.Errorf("multi-write batch %d has %d wire bytes (%d writes), exceeds %d byte budget",
				i, b.wireBytes, len(b.docNames), maxBatchPayloadBytes)
		}
		totalWrites += len(b.docNames)
	}
	if wantTotalWrites >= 0 && totalWrites != wantTotalWrites {
		return fmt.Errorf("total writes across %d batches = %d, want %d", len(batches), totalWrites, wantTotalWrites)
	}
	return nil
}

func TestBulkWriterWireSizeExactness(t *testing.T) {
	for _, tc := range []struct {
		name       string
		databaseID string
		isREST     bool
	}{
		{name: "gRPC default db", databaseID: DefaultDatabaseID, isREST: false},
		{name: "gRPC named db", databaseID: "enterprise-db", isREST: false},
		{name: "REST default db", databaseID: DefaultDatabaseID, isREST: true},
		{name: "REST named db", databaseID: "enterprise-db", isREST: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &Client{
				projectID:    "projectID",
				databaseID:   tc.databaseID,
				readSettings: &readSettings{},
				isREST:       tc.isREST,
			}
			bw := newBulkWriter(context.Background(), c, c.path())

			denseInts := make([]int, 50)
			for i := range denseInts {
				denseInts[i] = i*1000 - 25000
			}
			richDoc := map[string]any{
				"ints":    denseInts,
				"blob":    []byte{0, 1, 2, 253, 254, 255},
				"text":    "hello \"world\"\n\t\u2603\U0001f680",
				"ts":      aTime,
				"tsExact": time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
				"nested": map[string]any{
					"flag":   true,
					"empty":  nil,
					"double": 3.141592653589793,
					"geo":    &latlng.LatLng{Latitude: 37.422, Longitude: -122.084},
					"ref":    c.Doc("other/target"),
				},
			}

			wCreate, err := c.Doc("C/d1").newCreateWrites(richDoc)
			if err != nil {
				t.Fatalf("newCreateWrites: %v", err)
			}
			wSet, err := c.Doc("C/d2").newSetWrites(map[string]any{"k": "v", "ts": ServerTimestamp}, []SetOption{MergeAll})
			if err != nil {
				t.Fatalf("newSetWrites: %v", err)
			}
			wUpdate, err := c.Doc("C/d3").newUpdatePathWrites([]Update{
				{Path: "counter", Value: Increment(5)},
				{Path: "updatedAt", Value: ServerTimestamp},
			}, nil)
			if err != nil {
				t.Fatalf("newUpdatePathWrites: %v", err)
			}
			wDelete, err := c.Doc("C/d4").newDeleteWrites([]Precondition{Exists})
			if err != nil {
				t.Fatalf("newDeleteWrites: %v", err)
			}

			allWrites := []*pb.Write{wCreate[0], wSet[0], wUpdate[0], wDelete[0]}
			bu := &bulkWriterBatch{wireBytes: bw.batcher.baseBytes}
			for i, w := range allWrites {
				wireSize, _, err := bw.measureWrite(w)
				if err != nil {
					t.Fatalf("measureWrite(%d): %v", i, err)
				}
				bw.batcher.appendToBatch(bu, &BulkWriterJob{write: w, wireSize: wireSize})

				// Verify single-write and prefix multi-write exactness via bulkWriterBatcher.
				req := &pb.BatchWriteRequest{
					Database: bw.database,
					Writes:   allWrites[:i+1],
				}
				got := bu.wireBytes
				var want int
				if tc.isREST {
					b, err := restBatchWriteMarshalOpts.Marshal(req)
					if err != nil {
						t.Fatalf("protojson.Marshal: %v", err)
					}
					want = len(b)
				} else {
					want = proto.Size(req)
				}
				if got != want {
					t.Errorf("prefix len %d: bulkWriterBatch.wireBytes = %d, want exact %d (diff %d)",
						i+1, got, want, got-want)
				}
			}
		})
	}
}

func TestBulkWriterByteBudgetBoundaryGRPC(t *testing.T) {
	t.Run("2x6MiB splits into 2 batches", func(t *testing.T) {
		c, srv, cleanup := newLargeMockClient(t, nil)
		defer cleanup()

		bw := c.BulkWriter(context.Background())
		payload := strings.Repeat("a", 6*1024*1024)
		j1, err := bw.Set(c.Doc("C/d1"), map[string]any{"p": payload})
		if err != nil {
			t.Fatalf("Set d1: %v", err)
		}
		j2, err := bw.Set(c.Doc("C/d2"), map[string]any{"p": payload})
		if err != nil {
			t.Fatalf("Set d2: %v", err)
		}
		bw.End()

		for i, j := range []*BulkWriterJob{j1, j2} {
			if _, err := j.Results(); err != nil {
				t.Fatalf("job %d failed: %v", i, err)
			}
		}
		batches := srv.recordedBatches()
		if len(batches) != 2 {
			t.Fatalf("got %d batches, want 2: %+v", len(batches), batches)
		}
		if err := validateBatchesBudget(batches, 2); err != nil {
			t.Error(err)
		}
	})

	t.Run("11x1MiB splits under 10MiB", func(t *testing.T) {
		c, srv, cleanup := newLargeMockClient(t, nil)
		defer cleanup()

		bw := c.BulkWriter(context.Background())
		payload := strings.Repeat("b", 1024*1024)
		var jobs []*BulkWriterJob
		for i := range 11 {
			j, err := bw.Set(c.Doc(fmt.Sprintf("C/d%02d", i)), map[string]any{"p": payload})
			if err != nil {
				t.Fatalf("Set %d: %v", i, err)
			}
			jobs = append(jobs, j)
		}
		bw.End()

		for i, j := range jobs {
			if _, err := j.Results(); err != nil {
				t.Fatalf("job %d failed: %v", i, err)
			}
		}
		batches := srv.recordedBatches()
		if len(batches) != 2 {
			t.Fatalf("got %d batches, want 2: %+v", len(batches), batches)
		}
		if err := validateBatchesBudget(batches, 11); err != nil {
			t.Error(err)
		}
	})

	t.Run("20 small docs pack into 1 batch", func(t *testing.T) {
		c, srv, cleanup := newLargeMockClient(t, nil)
		defer cleanup()

		bw := c.BulkWriter(context.Background())
		var jobs []*BulkWriterJob
		for i := range maxBatchSize {
			j, err := bw.Set(c.Doc(fmt.Sprintf("C/small%02d", i)), map[string]any{"n": i})
			if err != nil {
				t.Fatalf("Set %d: %v", i, err)
			}
			jobs = append(jobs, j)
		}
		bw.End()

		for i, j := range jobs {
			if _, err := j.Results(); err != nil {
				t.Fatalf("job %d failed: %v", i, err)
			}
		}
		batches := srv.recordedBatches()
		if len(batches) != 1 || len(batches[0].docNames) != maxBatchSize {
			t.Fatalf("got batches %+v, want 1 batch of %d", batches, maxBatchSize)
		}
		if err := validateBatchesBudget(batches, maxBatchSize); err != nil {
			t.Error(err)
		}
	})

	t.Run("exact 10MiB boundary including database overhead", func(t *testing.T) {
		c, srv, cleanup := newLargeMockClient(t, nil)
		defer cleanup()

		doc1 := c.Doc("C/exact1")
		doc2 := c.Doc("C/exact2")
		p1 := strings.Repeat("x", 5*1024*1024)
		w1, err := doc1.newSetWrites(map[string]any{"p": p1}, nil)
		if err != nil {
			t.Fatalf("newSetWrites doc1: %v", err)
		}

		// Calibrate doc2 payload length so the combined BatchWriteRequest is
		// exactly maxBatchPayloadBytes (10 MiB).
		p2Len := 5 * 1024 * 1024
		w2, err := doc2.newSetWrites(map[string]any{"p": strings.Repeat("y", p2Len)}, nil)
		if err != nil {
			t.Fatalf("newSetWrites doc2: %v", err)
		}
		initialTotal := proto.Size(&pb.BatchWriteRequest{
			Database: c.path(),
			Writes:   []*pb.Write{w1[0], w2[0]},
		})
		p2Len += maxBatchPayloadBytes - initialTotal

		// Verify exact calibration before running BulkWriter.
		w2Exact, err := doc2.newSetWrites(map[string]any{"p": strings.Repeat("y", p2Len)}, nil)
		if err != nil {
			t.Fatalf("newSetWrites exact: %v", err)
		}
		exactSize := proto.Size(&pb.BatchWriteRequest{
			Database: c.path(),
			Writes:   []*pb.Write{w1[0], w2Exact[0]},
		})
		if exactSize != maxBatchPayloadBytes {
			t.Fatalf("calibration error: got %d bytes, want %d", exactSize, maxBatchPayloadBytes)
		}

		// Exact 10 MiB -> must pack into 1 batch.
		bwExact := c.BulkWriter(context.Background())
		j1, err := bwExact.Set(doc1, map[string]any{"p": p1})
		if err != nil {
			t.Fatalf("Set doc1: %v", err)
		}
		j2, err := bwExact.Set(doc2, map[string]any{"p": strings.Repeat("y", p2Len)})
		if err != nil {
			t.Fatalf("Set doc2: %v", err)
		}
		bwExact.End()
		for _, j := range []*BulkWriterJob{j1, j2} {
			if _, err := j.Results(); err != nil {
				t.Fatalf("exact job failed: %v", err)
			}
		}
		batches := srv.recordedBatches()
		if len(batches) != 1 || batches[0].wireBytes != maxBatchPayloadBytes {
			t.Fatalf("exact 10 MiB: got %+v, want 1 batch of exactly %d bytes", batches, maxBatchPayloadBytes)
		}

		// Exact 10 MiB + 1 byte -> must split into 2 batches.
		srv.mu.Lock()
		srv.batches = nil
		srv.mu.Unlock()

		bwOver := c.BulkWriter(context.Background())
		j3, err := bwOver.Set(doc1, map[string]any{"p": p1})
		if err != nil {
			t.Fatalf("Set doc1 over: %v", err)
		}
		j4, err := bwOver.Set(doc2, map[string]any{"p": strings.Repeat("y", p2Len+1)})
		if err != nil {
			t.Fatalf("Set doc2 over: %v", err)
		}
		bwOver.End()
		for _, j := range []*BulkWriterJob{j3, j4} {
			if _, err := j.Results(); err != nil {
				t.Fatalf("over job failed: %v", err)
			}
		}
		batchesOver := srv.recordedBatches()
		if len(batchesOver) != 2 {
			t.Fatalf("10 MiB + 1 B: got %d batches (%+v), want 2", len(batchesOver), batchesOver)
		}
		if err := validateBatchesBudget(batchesOver, 2); err != nil {
			t.Error(err)
		}
	})

	t.Run("uncontended 900KiB + 12MiB splits into 2 batches", func(t *testing.T) {
		c, srv, cleanup := newLargeMockClient(t, nil)
		defer cleanup()

		bw := c.BulkWriter(context.Background())
		j1, err := bw.Set(c.Doc("C/small900k"), map[string]any{"p": strings.Repeat("s", 900*1024)})
		if err != nil {
			t.Fatalf("Set 900KiB: %v", err)
		}
		j2, err := bw.Set(c.Doc("C/big12m"), map[string]any{"p": strings.Repeat("b", 12*1024*1024)})
		if err != nil {
			t.Fatalf("Set 12MiB: %v", err)
		}
		bw.End()

		for _, j := range []*BulkWriterJob{j1, j2} {
			if _, err := j.Results(); err != nil {
				t.Fatalf("job failed: %v", err)
			}
		}
		batches := srv.recordedBatches()
		if len(batches) != 2 {
			t.Fatalf("got %d batches (%+v), want 2", len(batches), batches)
		}
		if err := validateBatchesBudget(batches, 2); err != nil {
			t.Error(err)
		}
	})
}

func TestBulkWriterSoloOversizedDoc(t *testing.T) {
	t.Run("solo 16MiB on initial send, retry, and Flush and End", func(t *testing.T) {
		var attempts atomic.Int32
		c, srv, cleanup := newLargeMockClient(t, func(ctx context.Context, req *pb.BatchWriteRequest) (*pb.BatchWriteResponse, error) {
			if attempts.Add(1) == 1 {
				return &pb.BatchWriteResponse{
					WriteResults: []*pb.WriteResult{{UpdateTime: aTimestamp}},
					Status:       []*status.Status{{Code: int32(codes.Aborted), Message: "retry me"}},
				}, nil
			}
			return okBatchWriteResponse(len(req.GetWrites())), nil
		})
		defer cleanup()

		bw := c.BulkWriter(context.Background())
		j, err := bw.Set(c.Doc("C/solo16m"), map[string]any{"p": strings.Repeat("z", 16*1024*1024)})
		if err != nil {
			t.Fatalf("Set solo 16MiB: %v", err)
		}
		bw.Flush()
		if got := attempts.Load(); got != 2 {
			t.Fatalf("after Flush(), attempts = %d, want 2", got)
		}
		if _, err := j.Results(); err != nil {
			t.Fatalf("solo 16MiB job failed: %v", err)
		}

		// Also verify a solo 16 MiB doc settled via End().
		jEnd, err := bw.Set(c.Doc("C/solo16m_end"), map[string]any{"p": strings.Repeat("q", 16*1024*1024)})
		if err != nil {
			t.Fatalf("Set solo 16MiB end: %v", err)
		}
		bw.End()
		if _, err := jEnd.Results(); err != nil {
			t.Fatalf("solo 16MiB End job failed: %v", err)
		}

		batches := srv.recordedBatches()
		if len(batches) != 3 {
			t.Fatalf("got %d RPCs, want 3 (initial + retry + End)", len(batches))
		}
		for i, b := range batches {
			if len(b.docNames) != 1 || b.wireBytes <= maxBatchPayloadBytes {
				t.Errorf("batch %d: len=%d bytes=%d, want solo > %d", i, len(b.docNames), b.wireBytes, maxBatchPayloadBytes)
			}
		}
	})

	t.Run("sandwiched 5MiB + 12MiB + 5MiB sends 3 batches", func(t *testing.T) {
		c, srv, cleanup := newLargeMockClient(t, nil)
		defer cleanup()

		bw := c.BulkWriter(context.Background())
		p5 := strings.Repeat("a", 5*1024*1024)
		p12 := strings.Repeat("b", 12*1024*1024)
		j1, err := bw.Set(c.Doc("C/s1"), map[string]any{"p": p5})
		if err != nil {
			t.Fatalf("Set s1: %v", err)
		}
		j2, err := bw.Set(c.Doc("C/big"), map[string]any{"p": p12})
		if err != nil {
			t.Fatalf("Set big: %v", err)
		}
		j3, err := bw.Set(c.Doc("C/s2"), map[string]any{"p": p5})
		if err != nil {
			t.Fatalf("Set s2: %v", err)
		}
		bw.End()

		for i, j := range []*BulkWriterJob{j1, j2, j3} {
			if _, err := j.Results(); err != nil {
				t.Fatalf("job %d failed: %v", i, err)
			}
		}
		batches := srv.recordedBatches()
		if len(batches) != 3 {
			t.Fatalf("got %d batches (%+v), want 3", len(batches), batches)
		}
		if err := validateBatchesBudget(batches, 3); err != nil {
			t.Error(err)
		}
	})

	t.Run("single write exceeding bufferedByteLimit does not deadlock", func(t *testing.T) {
		c, _, cleanup := newLargeMockClient(t, nil)
		defer cleanup()

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		bw := c.BulkWriter(ctx)
		bw.batcher.bufferedByteLimit = 1024 // 1 KiB limit < 64 KiB write

		j, err := bw.Set(c.Doc("C/overlimit"), map[string]any{"p": strings.Repeat("k", 64*1024)})
		if err != nil {
			t.Fatalf("Set overlimit: %v", err)
		}
		bw.End()
		if _, err := j.Results(); err != nil {
			t.Fatalf("overlimit job failed: %v", err)
		}
	})
}

func TestBulkWriterQueuedTailAndConcurrency(t *testing.T) {
	t.Run("queued tail coalesces within 10MiB and rejects overflow under handler saturation", func(t *testing.T) {
		firstStarted := make(chan struct{})
		releaseFirst := make(chan struct{})
		var firstOnce sync.Once

		c, srv, cleanup := newLargeMockClient(t, func(ctx context.Context, req *pb.BatchWriteRequest) (*pb.BatchWriteResponse, error) {
			firstOnce.Do(func() {
				close(firstStarted)
				<-releaseFirst
			})
			return okBatchWriteResponse(len(req.GetWrites())), nil
		})
		defer cleanup()

		bw := c.BulkWriter(context.Background())
		bw.batcher.handlerLimit = 1
		bw.batcher.delayThreshold = time.Hour

		p11 := strings.Repeat("a", 11*1024*1024)
		p6 := strings.Repeat("b", 6*1024*1024)
		p3 := strings.Repeat("c", 3*1024*1024)

		var jobs []*BulkWriterJob
		// Saturate the single worker with a solo >10 MiB batch.
		j0, err := bw.Set(c.Doc("C/blocker"), map[string]any{"p": p11})
		if err != nil {
			t.Fatalf("Set blocker: %v", err)
		}
		jobs = append(jobs, j0)
		<-firstStarted

		// Stage a 6 MiB batch on b.tail with curBatch == nil.
		jTail6, err := bw.Set(c.Doc("C/tail6"), map[string]any{"p": p6})
		if err != nil {
			t.Fatalf("Set tail6: %v", err)
		}
		jobs = append(jobs, jTail6)
		bw.batcher.mu.Lock()
		bw.batcher.enqueueCurBatchLocked()
		if bw.batcher.tail == nil || bw.batcher.curBatch != nil {
			bw.batcher.mu.Unlock()
			t.Fatal("expected partial batch queued on b.tail with curBatch == nil")
		}
		bw.batcher.mu.Unlock()

		// A 3 MiB write must coalesce onto b.tail (6 MiB + 3 MiB = 9 MiB <= 10 MiB).
		jCoal3, err := bw.Set(c.Doc("C/coal3"), map[string]any{"p": p3})
		if err != nil {
			t.Fatalf("Set coal3: %v", err)
		}
		jobs = append(jobs, jCoal3)

		// Stage a fresh 6 MiB batch on b.tail with curBatch == nil.
		jNoCoal6, err := bw.Set(c.Doc("C/nocoal6"), map[string]any{"p": p6})
		if err != nil {
			t.Fatalf("Set nocoal6: %v", err)
		}
		jobs = append(jobs, jNoCoal6)
		bw.batcher.mu.Lock()
		bw.batcher.enqueueCurBatchLocked()
		if bw.batcher.tail == nil || bw.batcher.curBatch != nil {
			bw.batcher.mu.Unlock()
			t.Fatal("expected second partial batch queued on b.tail with curBatch == nil")
		}
		bw.batcher.mu.Unlock()

		// A 6 MiB write must NOT coalesce onto the 6 MiB b.tail (12 MiB > 10 MiB).
		jOver6, err := bw.Set(c.Doc("C/over6"), map[string]any{"p": p6})
		if err != nil {
			t.Fatalf("Set over6: %v", err)
		}
		jobs = append(jobs, jOver6)

		// Also enqueue a solo 11 MiB write while saturated to verify it never coalesces.
		jSolo11, err := bw.Set(c.Doc("C/solo11"), map[string]any{"p": p11})
		if err != nil {
			t.Fatalf("Set solo11: %v", err)
		}
		jobs = append(jobs, jSolo11)

		close(releaseFirst)
		bw.End()

		for i, j := range jobs {
			if _, err := j.Results(); err != nil {
				t.Fatalf("job %d failed: %v", i, err)
			}
		}
		batches := srv.recordedBatches()
		if err := validateBatchesBudget(batches, len(jobs)); err != nil {
			t.Error(err)
		}
		// Expect exact batch layout: [blocker], [tail6, coal3], [nocoal6], [over6], [solo11].
		wantCounts := []int{1, 2, 1, 1, 1}
		if len(batches) != len(wantCounts) {
			t.Fatalf("got %d batches (%+v), want %d", len(batches), batches, len(wantCounts))
		}
		for i, want := range wantCounts {
			if len(batches[i].docNames) != want {
				t.Errorf("batch %d has %d writes (%v), want %d", i, len(batches[i].docNames), batches[i].docNames, want)
			}
		}
	})

	t.Run("large docs dispatch concurrently across workers", func(t *testing.T) {
		var inFlight atomic.Int32
		twoConcurrent := make(chan struct{})
		var once sync.Once

		c, srv, cleanup := newLargeMockClient(t, func(ctx context.Context, req *pb.BatchWriteRequest) (*pb.BatchWriteResponse, error) {
			if inFlight.Add(1) >= 2 {
				once.Do(func() { close(twoConcurrent) })
			}
			defer inFlight.Add(-1)
			select {
			case <-twoConcurrent:
			case <-time.After(2 * time.Second):
				return nil, grpcstatus.Error(codes.DeadlineExceeded, "workers did not run concurrently")
			}
			return okBatchWriteResponse(len(req.GetWrites())), nil
		})
		defer cleanup()

		bw := c.BulkWriter(context.Background())
		p6 := strings.Repeat("c", 6*1024*1024)
		var wg sync.WaitGroup
		jobs := make([]*BulkWriterJob, 4)
		errs := make([]error, 4)
		for i := range 4 {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				jobs[idx], errs[idx] = bw.Set(c.Doc(fmt.Sprintf("C/par_%d", idx)), map[string]any{"p": p6})
			}(i)
		}
		wg.Wait()
		for i, err := range errs {
			if err != nil {
				t.Fatalf("Set par_%d: %v", i, err)
			}
		}
		bw.End()

		for i, j := range jobs {
			if _, err := j.Results(); err != nil {
				t.Fatalf("job %d failed: %v", i, err)
			}
		}
		if err := validateBatchesBudget(srv.recordedBatches(), 4); err != nil {
			t.Error(err)
		}
	})
}

func TestBulkWriterRetryByteBudget(t *testing.T) {
	t.Run("retried large docs split under 10MiB", func(t *testing.T) {
		var mu sync.Mutex
		seen := make(map[string]int)
		r4RetriesSeen := 0
		preEndRetriesDispatched := make(chan struct{})
		var preEndOnce sync.Once
		retryCodes := []codes.Code{codes.Aborted, codes.ResourceExhausted, codes.Unavailable}

		c, srv, cleanup := newLargeMockClient(t, func(ctx context.Context, req *pb.BatchWriteRequest) (*pb.BatchWriteResponse, error) {
			names := writeDocNames(req.GetWrites())
			resp := &pb.BatchWriteResponse{
				WriteResults: make([]*pb.WriteResult, len(names)),
				Status:       make([]*status.Status, len(names)),
			}
			mu.Lock()
			defer mu.Unlock()
			for i, name := range names {
				seen[name]++
				resp.WriteResults[i] = &pb.WriteResult{UpdateTime: aTimestamp}
				if seen[name] == 1 {
					code := retryCodes[len(seen)%len(retryCodes)]
					resp.Status[i] = &status.Status{Code: int32(code), Message: "transient"}
				} else {
					resp.Status[i] = &status.Status{Code: int32(codes.OK)}
					if strings.Contains(name, "/r4_") {
						r4RetriesSeen++
						if r4RetriesSeen >= 4 {
							preEndOnce.Do(func() { close(preEndRetriesDispatched) })
						}
					}
				}
			}
			return resp, nil
		})
		defer cleanup()

		bw := c.BulkWriter(context.Background())
		// Disable timer dispatch so pre-End retries can only split and dispatch
		// via the 10 MiB wire byte budget while activeFlushes == 0.
		bw.batcher.delayThreshold = time.Hour
		p4 := strings.Repeat("r", 4*1024*1024)
		p11 := strings.Repeat("x", 11*1024*1024)

		var jobs []*BulkWriterJob
		for i := range 6 {
			j, err := bw.Set(c.Doc(fmt.Sprintf("C/r4_%d", i)), map[string]any{"p": p4})
			if err != nil {
				t.Fatalf("Set r4_%d: %v", i, err)
			}
			jobs = append(jobs, j)
		}
		for i := range 2 {
			j, err := bw.Set(c.Doc(fmt.Sprintf("C/r11_%d", i)), map[string]any{"p": p11})
			if err != nil {
				t.Fatalf("Set r11_%d: %v", i, err)
			}
			jobs = append(jobs, j)
		}

		// With 6x4MiB retries and activeFlushes == 0, at most 2x4MiB (8 MiB) can
		// remain in curBatch; at least 4 retries must auto-split and dispatch
		// before End() is called.
		select {
		case <-preEndRetriesDispatched:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for pre-End retries to split and dispatch under 10 MiB budget")
		}

		bw.End()

		for i, j := range jobs {
			if _, err := j.Results(); err != nil {
				t.Fatalf("job %d failed: %v", i, err)
			}
		}
		// Every initial AND retry RPC must obey the 10 MiB wire budget (unless solo).
		batches := srv.recordedBatches()
		if err := validateBatchesBudget(batches, 16); err != nil { // 8 docs * 2 attempts each
			t.Error(err)
		}
	})

	t.Run("retry exhaustion settles at maxRetryAttempts", func(t *testing.T) {
		var attempts atomic.Int32
		c, _, cleanup := newLargeMockClient(t, func(ctx context.Context, req *pb.BatchWriteRequest) (*pb.BatchWriteResponse, error) {
			attempts.Add(1)
			return &pb.BatchWriteResponse{
				WriteResults: []*pb.WriteResult{{UpdateTime: aTimestamp}},
				Status:       []*status.Status{{Code: int32(codes.Unavailable), Message: "still unavailable"}},
			}, nil
		})
		defer cleanup()

		bw := c.BulkWriter(context.Background())
		bw.batcher.delayThreshold = 5 * time.Second
		j, err := bw.Create(c.Doc("C/exhaust"), testData)
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		start := time.Now()
		bw.Flush()
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Errorf("Flush took %v, expected prompt retry exhaustion without DelayThreshold stalls", elapsed)
		}
		if got := attempts.Load(); got != maxRetryAttempts {
			t.Fatalf("attempts = %d, want %d", got, maxRetryAttempts)
		}
		_, err = j.Results()
		if grpcstatus.Code(err) != codes.Unavailable {
			t.Fatalf("Results err = %v, want Unavailable", err)
		}
	})
}

func TestBulkWriterFlushAndEndWaitForRetries(t *testing.T) {
	t.Run("Flush waits for multi-attempt retries promptly", func(t *testing.T) {
		var rpcCount atomic.Int32
		c, _, cleanup := newLargeMockClient(t, func(ctx context.Context, req *pb.BatchWriteRequest) (*pb.BatchWriteResponse, error) {
			n := rpcCount.Add(1)
			if n < 3 {
				return &pb.BatchWriteResponse{
					WriteResults: []*pb.WriteResult{{UpdateTime: aTimestamp}},
					Status:       []*status.Status{{Code: int32(codes.Aborted)}},
				}, nil
			}
			return okBatchWriteResponse(len(req.GetWrites())), nil
		})
		defer cleanup()

		bw := c.BulkWriter(context.Background())
		bw.batcher.delayThreshold = 5 * time.Second
		j, err := bw.Create(c.Doc("C/flush_retry"), testData)
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		start := time.Now()
		bw.Flush()
		elapsed := time.Since(start)

		if got := rpcCount.Load(); got != 3 {
			t.Fatalf("immediately after Flush(), rpcCount = %d, want 3", got)
		}
		if elapsed > 2*time.Second {
			t.Errorf("Flush() took %v, want < 2s", elapsed)
		}
		if _, err := j.Results(); err != nil {
			t.Fatalf("Results: %v", err)
		}
	})

	t.Run("End waits for multi-attempt retries and closes writer", func(t *testing.T) {
		var rpcCount atomic.Int32
		c, _, cleanup := newLargeMockClient(t, func(ctx context.Context, req *pb.BatchWriteRequest) (*pb.BatchWriteResponse, error) {
			n := rpcCount.Add(1)
			if n < 3 {
				return &pb.BatchWriteResponse{
					WriteResults: []*pb.WriteResult{{UpdateTime: aTimestamp}},
					Status:       []*status.Status{{Code: int32(codes.Aborted)}},
				}, nil
			}
			return okBatchWriteResponse(len(req.GetWrites())), nil
		})
		defer cleanup()

		bw := c.BulkWriter(context.Background())
		j, err := bw.Create(c.Doc("C/end_retry"), testData)
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		bw.End()
		if got := rpcCount.Load(); got != 3 {
			t.Fatalf("immediately after End(), rpcCount = %d, want 3", got)
		}
		if _, err := j.Results(); err != nil {
			t.Fatalf("Results: %v", err)
		}
		if _, err := bw.Create(c.Doc("C/after_end"), testData); err == nil {
			t.Fatal("expected error writing after End(), got nil")
		}
	})

	t.Run("Flush does not wait on post-flush concurrent writers", func(t *testing.T) {
		preStarted := make(chan struct{})
		postStarted := make(chan struct{})
		releasePre := make(chan struct{})
		releasePost := make(chan struct{})
		var preOnce, postOnce sync.Once

		c, _, cleanup := newLargeMockClient(t, func(ctx context.Context, req *pb.BatchWriteRequest) (*pb.BatchWriteResponse, error) {
			names := writeDocNames(req.GetWrites())
			isPre := false
			for _, n := range names {
				if strings.HasSuffix(n, "/pre") {
					isPre = true
				}
			}
			if isPre {
				preOnce.Do(func() { close(preStarted) })
				<-releasePre
			} else {
				postOnce.Do(func() { close(postStarted) })
				<-releasePost
			}
			return okBatchWriteResponse(len(names)), nil
		})
		defer cleanup()

		bw := c.BulkWriter(context.Background())
		// Disable timer dispatch so ONLY bw.Flush() can dispatch C/pre,
		// proving curFlush rotated before <-preStarted unblocks.
		bw.batcher.delayThreshold = time.Hour

		jPre, err := bw.Create(c.Doc("C/pre"), testData)
		if err != nil {
			t.Fatalf("Create pre: %v", err)
		}

		flushDone := make(chan struct{})
		go func() {
			bw.Flush()
			close(flushDone)
		}()

		<-preStarted

		// Enqueue a >10 MiB post-flush write so it dispatches immediately and
		// blocks in flight on releasePost before we release pre.
		jPost, err := bw.Set(c.Doc("C/post"), map[string]any{"p": strings.Repeat("p", 11*1024*1024)})
		if err != nil {
			t.Fatalf("Set post: %v", err)
		}
		<-postStarted

		// Releasing pre must let Flush() finish even while post is actively blocked in flight.
		close(releasePre)
		select {
		case <-flushDone:
		case <-time.After(2 * time.Second):
			close(releasePost)
			t.Fatal("Flush() blocked on post-flush write")
		}
		if _, err := jPre.Results(); err != nil {
			t.Fatalf("pre job failed: %v", err)
		}

		close(releasePost)
		bw.End()
		if _, err := jPost.Results(); err != nil {
			t.Fatalf("post job failed: %v", err)
		}
	})

	t.Run("End does not deadlock when a producer is blocked on backpressure", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			c := &Client{
				projectID:    "projectID",
				databaseID:   DefaultDatabaseID,
				readSettings: &readSettings{},
			}
			bw := newBulkWriter(context.Background(), c, c.path())
			bw.limiter.SetLimit(rate.Inf)
			bw.batcher.delayThreshold = time.Hour
			bw.batcher.handler = func(batch []*BulkWriterJob) {
				for _, j := range batch {
					bw.batcher.finishJob(j, &pb.WriteResult{UpdateTime: aTimestamp}, nil)
				}
			}

			w, err := c.Doc("C/bp1").newCreateWrites(testData)
			if err != nil {
				t.Fatalf("newCreateWrites: %v", err)
			}
			bw.batcher.bufferedByteLimit = proto.Size(w[0])

			j1, err := bw.Create(c.Doc("C/bp1"), testData)
			if err != nil {
				t.Fatalf("Create bp1: %v", err)
			}

			stalledErr := make(chan error, 1)
			go func() {
				_, err := bw.Create(c.Doc("C/bp2"), testData)
				stalledErr <- err
			}()

			// Wait deterministically until bp2 is durably blocked in semaphore.Acquire.
			synctest.Wait()
			select {
			case err := <-stalledErr:
				t.Fatalf("bp2 returned before End(): %v", err)
			default:
			}

			bw.End()

			if _, err := j1.Results(); err != nil {
				t.Fatalf("bp1 failed: %v", err)
			}
			err = <-stalledErr
			if err == nil || !strings.Contains(err.Error(), "closed") {
				t.Fatalf("stalled producer err = %v, want closed BulkWriter error", err)
			}
		})
	})
}

func TestBulkWriterBackpressureHeldAcrossRetries(t *testing.T) {
	retryInFlight := make(chan struct{})
	releaseRetry := make(chan struct{})
	var attempt atomic.Int32

	c, _, cleanup := newLargeMockClient(t, func(ctx context.Context, req *pb.BatchWriteRequest) (*pb.BatchWriteResponse, error) {
		n := attempt.Add(1)
		if n == 1 {
			return &pb.BatchWriteResponse{
				WriteResults: []*pb.WriteResult{{UpdateTime: aTimestamp}},
				Status:       []*status.Status{{Code: int32(codes.Aborted)}},
			}, nil
		}
		if n == 2 {
			close(retryInFlight)
			<-releaseRetry
		}
		return okBatchWriteResponse(len(req.GetWrites())), nil
	})
	defer cleanup()

	bw := c.BulkWriter(context.Background())
	bw.batcher.delayThreshold = 10 * time.Millisecond

	w, err := c.Doc("C/hold1").newCreateWrites(testData)
	if err != nil {
		t.Fatalf("newCreateWrites: %v", err)
	}
	bw.batcher.bufferedByteLimit = proto.Size(w[0])

	j1, err := bw.Create(c.Doc("C/hold1"), testData)
	if err != nil {
		t.Fatalf("Create hold1: %v", err)
	}

	// Wait until attempt 1 failed with Aborted and attempt 2 is blocked in flight.
	<-retryInFlight

	// A second write must remain blocked on backpressure while hold1 is retrying.
	secondDone := make(chan struct{})
	var j2 *BulkWriterJob
	var err2 error
	go func() {
		j2, err2 = bw.Create(c.Doc("C/hold2"), testData)
		close(secondDone)
	}()

	select {
	case <-secondDone:
		close(releaseRetry)
		t.Fatal("second write unblocked while first write was still retrying")
	case <-time.After(150 * time.Millisecond):
		// Expected: backpressure semaphore remained held across retry.
	}

	close(releaseRetry)
	select {
	case <-secondDone:
	case <-time.After(2 * time.Second):
		t.Fatal("second write did not unblock after retry completed")
	}
	if err2 != nil {
		t.Fatalf("Create hold2: %v", err2)
	}
	bw.End()
	for i, j := range []*BulkWriterJob{j1, j2} {
		if _, err := j.Results(); err != nil {
			t.Fatalf("job %d failed: %v", i, err)
		}
	}
}

func TestBulkWriterRESTByteBudgetAndRetries(t *testing.T) {
	type recordedRESTRequest struct {
		bodyBytes int
		docNames  []string
	}
	type restBatchReqMeta struct {
		Writes []struct {
			Update *struct {
				Name string `json:"name"`
			} `json:"update"`
			Delete    string `json:"delete"`
			Transform *struct {
				Document string `json:"document"`
			} `json:"transform"`
		} `json:"writes"`
	}

	newRESTTestClient := func(t *testing.T, handler func(bodyBytes int, docNames []string) *pb.BatchWriteResponse) (*Client, *[]recordedRESTRequest, *sync.Mutex, func()) {
		t.Helper()
		t.Setenv("FIRESTORE_EMULATOR_HOST", "")
		var mu sync.Mutex
		var recorded []recordedRESTRequest

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			var meta restBatchReqMeta
			if err := json.Unmarshal(body, &meta); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			docNames := make([]string, len(meta.Writes))
			for i, wr := range meta.Writes {
				switch {
				case wr.Update != nil:
					docNames[i] = wr.Update.Name
				case wr.Delete != "":
					docNames[i] = wr.Delete
				case wr.Transform != nil:
					docNames[i] = wr.Transform.Document
				}
			}
			mu.Lock()
			recorded = append(recorded, recordedRESTRequest{
				bodyBytes: len(body),
				docNames:  docNames,
			})
			mu.Unlock()

			var pbResp *pb.BatchWriteResponse
			if handler != nil {
				pbResp = handler(len(body), docNames)
			} else {
				pbResp = okBatchWriteResponse(len(docNames))
			}
			out, err := (protojson.MarshalOptions{UseEnumNumbers: true}).Marshal(pbResp)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(out)
		}))

		c, err := NewRESTClient(
			context.Background(),
			"projectID",
			option.WithEndpoint(srv.URL),
			option.WithHTTPClient(srv.Client()),
		)
		if err != nil {
			srv.Close()
			t.Fatalf("NewRESTClient with WithHTTPClient failed: %v", err)
		}
		if !c.isREST {
			c.Close()
			srv.Close()
			t.Fatal("NewRESTClient did not set Client.isREST = true")
		}
		return c, &recorded, &mu, func() {
			c.Close()
			srv.Close()
		}
	}

	t.Run("exact 1-byte parity against real HTTP request body across Firestore types", func(t *testing.T) {
		c, recorded, mu, cleanup := newRESTTestClient(t, nil)
		defer cleanup()

		bw := c.BulkWriter(context.Background())

		denseInts := make([]int, 100)
		for i := range denseInts {
			denseInts[i] = i - 50
		}
		j1, err := bw.Create(c.Doc("C/types1"), map[string]any{
			"ints":   denseInts,
			"blob":   bytes.Repeat([]byte{0x00, 0x7f, 0xff}, 100),
			"text":   "unicode \u2603 \"quoted\" \\slash\nline",
			"ts":     aTime,
			"nested": map[string]any{"ref": c.Doc("other/doc1"), "bool": true},
		})
		if err != nil {
			t.Fatalf("Create types1: %v", err)
		}
		j2, err := bw.Update(c.Doc("C/types2"), []Update{
			{Path: "updatedAt", Value: ServerTimestamp},
			{Path: "label", Value: "value"},
		})
		if err != nil {
			t.Fatalf("Update types2: %v", err)
		}
		bu := &bulkWriterBatch{wireBytes: bw.batcher.baseBytes}
		bw.batcher.appendToBatch(bu, j1)
		bw.batcher.appendToBatch(bu, j2)
		wantBytes := bu.wireBytes
		bw.End()

		for i, j := range []*BulkWriterJob{j1, j2} {
			if _, err := j.Results(); err != nil {
				t.Fatalf("job %d failed: %v", i, err)
			}
		}

		mu.Lock()
		defer mu.Unlock()
		if len(*recorded) != 1 {
			t.Fatalf("got %d HTTP requests, want 1", len(*recorded))
		}
		if got := (*recorded)[0].bodyBytes; got != wantBytes {
			t.Fatalf("HTTP body bytes = %d, want exact bulkWriterBatch.wireBytes = %d (diff %d)", got, wantBytes, got-wantBytes)
		}
	})

	t.Run("exact 10MiB REST boundary including separator bytes", func(t *testing.T) {
		c, recorded, mu, cleanup := newRESTTestClient(t, nil)
		defer cleanup()

		doc1 := c.Doc("C/rest_exact1")
		doc2 := c.Doc("C/rest_exact2")
		p1 := strings.Repeat("a", 5*1024*1024)
		w1, err := doc1.newSetWrites(map[string]any{"p": p1}, nil)
		if err != nil {
			t.Fatalf("newSetWrites doc1: %v", err)
		}

		// Calibrate doc2 payload length so the combined REST JSON BatchWriteRequest
		// (including database envelope and inter-write separator) is exactly 10 MiB.
		p2Len := 5 * 1024 * 1024
		w2, err := doc2.newSetWrites(map[string]any{"p": strings.Repeat("b", p2Len)}, nil)
		if err != nil {
			t.Fatalf("newSetWrites doc2: %v", err)
		}
		rawInitial, err := restBatchWriteMarshalOpts.Marshal(&pb.BatchWriteRequest{
			Database: c.path(),
			Writes:   []*pb.Write{w1[0], w2[0]},
		})
		if err != nil {
			t.Fatalf("protojson.Marshal initial: %v", err)
		}
		p2Len += maxBatchPayloadBytes - len(rawInitial)

		w2Exact, err := doc2.newSetWrites(map[string]any{"p": strings.Repeat("b", p2Len)}, nil)
		if err != nil {
			t.Fatalf("newSetWrites exact: %v", err)
		}
		rawExact, err := restBatchWriteMarshalOpts.Marshal(&pb.BatchWriteRequest{
			Database: c.path(),
			Writes:   []*pb.Write{w1[0], w2Exact[0]},
		})
		if err != nil {
			t.Fatalf("protojson.Marshal exact: %v", err)
		}
		if len(rawExact) != maxBatchPayloadBytes {
			t.Fatalf("REST calibration error: got %d bytes, want %d", len(rawExact), maxBatchPayloadBytes)
		}

		// Exact 10 MiB -> must pack into 1 HTTP request of exact maxBatchPayloadBytes.
		bwExact := c.BulkWriter(context.Background())
		j1, err := bwExact.Set(doc1, map[string]any{"p": p1})
		if err != nil {
			t.Fatalf("Set doc1: %v", err)
		}
		j2, err := bwExact.Set(doc2, map[string]any{"p": strings.Repeat("b", p2Len)})
		if err != nil {
			t.Fatalf("Set doc2: %v", err)
		}
		bwExact.End()
		for i, j := range []*BulkWriterJob{j1, j2} {
			if _, err := j.Results(); err != nil {
				t.Fatalf("exact REST job %d failed: %v", i, err)
			}
		}

		mu.Lock()
		if len(*recorded) != 1 || (*recorded)[0].bodyBytes != maxBatchPayloadBytes {
			got := *recorded
			mu.Unlock()
			t.Fatalf("exact 10 MiB REST: got %+v, want 1 HTTP request of exactly %d bytes", got, maxBatchPayloadBytes)
		}
		*recorded = nil
		mu.Unlock()

		// Exact 10 MiB + 1 byte -> must split into 2 HTTP requests (fails if sepBytes is omitted).
		bwOver := c.BulkWriter(context.Background())
		j3, err := bwOver.Set(doc1, map[string]any{"p": p1})
		if err != nil {
			t.Fatalf("Set doc1 over: %v", err)
		}
		j4, err := bwOver.Set(doc2, map[string]any{"p": strings.Repeat("b", p2Len+1)})
		if err != nil {
			t.Fatalf("Set doc2 over: %v", err)
		}
		bwOver.End()
		for i, j := range []*BulkWriterJob{j3, j4} {
			if _, err := j.Results(); err != nil {
				t.Fatalf("over REST job %d failed: %v", i, err)
			}
		}

		mu.Lock()
		defer mu.Unlock()
		if len(*recorded) != 2 {
			t.Fatalf("10 MiB + 1 B REST: got %d HTTP requests (%+v), want 2", len(*recorded), *recorded)
		}
		for i, req := range *recorded {
			if req.bodyBytes > maxBatchPayloadBytes {
				t.Errorf("HTTP request %d size = %d, exceeds %d", i, req.bodyBytes, maxBatchPayloadBytes)
			}
		}
	})

	t.Run("dense primitive arrays split under REST 10MiB budget when protobuf is well under 10MiB", func(t *testing.T) {
		c, recorded, mu, cleanup := newRESTTestClient(t, nil)
		defer cleanup()

		// 260,000 ints: ~1.0 MiB protobuf per doc (~2.1 MiB combined < 10 MiB),
		// but ~5.5 MiB JSON per doc (~11.0 MiB combined > 10 MiB).
		dense := make([]int, 260_000)
		for i := range dense {
			dense[i] = 1
		}

		bw := c.BulkWriter(context.Background())
		bw.batcher.delayThreshold = time.Hour
		j1, err := bw.Set(c.Doc("C/arr1"), map[string]any{"a": dense})
		if err != nil {
			t.Fatalf("Set arr1: %v", err)
		}
		j2, err := bw.Set(c.Doc("C/arr2"), map[string]any{"a": dense})
		if err != nil {
			t.Fatalf("Set arr2: %v", err)
		}
		if pbCombined := proto.Size(j1.write) + proto.Size(j2.write); pbCombined >= maxBatchPayloadBytes {
			t.Fatalf("expected combined protobuf size < 10 MiB, got %d", pbCombined)
		}
		bw.End()

		for i, j := range []*BulkWriterJob{j1, j2} {
			if _, err := j.Results(); err != nil {
				t.Fatalf("job %d failed: %v", i, err)
			}
		}

		mu.Lock()
		defer mu.Unlock()
		if len(*recorded) != 2 {
			t.Fatalf("got %d HTTP requests (%+v), want 2", len(*recorded), *recorded)
		}
		for i, req := range *recorded {
			if req.bodyBytes > maxBatchPayloadBytes {
				t.Errorf("HTTP request %d size = %d, exceeds %d", i, req.bodyBytes, maxBatchPayloadBytes)
			}
		}
	})

	t.Run("binary Base64 payloads and REST retries obey 10MiB budget plus solo >10MiB doc", func(t *testing.T) {
		var seenMu sync.Mutex
		seen := make(map[string]int)

		c, recorded, mu, cleanup := newRESTTestClient(t, func(bodyBytes int, names []string) *pb.BatchWriteResponse {
			resp := &pb.BatchWriteResponse{
				WriteResults: make([]*pb.WriteResult, len(names)),
				Status:       make([]*status.Status, len(names)),
			}
			seenMu.Lock()
			defer seenMu.Unlock()
			for i, name := range names {
				seen[name]++
				resp.WriteResults[i] = &pb.WriteResult{UpdateTime: aTimestamp}
				if seen[name] == 1 {
					resp.Status[i] = &status.Status{Code: int32(codes.Aborted), Message: "retry on rest"}
				} else {
					resp.Status[i] = &status.Status{Code: int32(codes.OK)}
				}
			}
			return resp
		})
		defer cleanup()

		// 4.5 MiB raw bytes -> ~4.5 MiB protobuf (2 docs ~9 MiB < 10 MiB on gRPC),
		// but ~6 MiB Base64 JSON per doc (2 docs ~12 MiB > 10 MiB on REST).
		blob45 := bytes.Repeat([]byte{0xab}, 4_500_000)
		// 2.65 MiB raw bytes -> ~3.53 MiB Base64 JSON (2 fit in <=10 MiB; 3 exceed 10 MiB and must split on initial + retry).
		blob265 := bytes.Repeat([]byte{0xef}, 2_650_000)
		// 8.5 MiB raw bytes -> ~11.3 MiB Base64 JSON (> 10 MiB solo on REST).
		blob85 := bytes.Repeat([]byte{0xcd}, 8_500_000)

		bw := c.BulkWriter(context.Background())
		var jobs []*BulkWriterJob
		for i, payload := range [][]byte{blob45, blob45, blob265, blob265, blob265, blob85} {
			j, err := bw.Set(c.Doc(fmt.Sprintf("C/b%d", i)), map[string]any{"b": payload})
			if err != nil {
				t.Fatalf("Set b%d: %v", i, err)
			}
			jobs = append(jobs, j)
		}
		bw.End()

		for i, j := range jobs {
			if _, err := j.Results(); err != nil {
				t.Fatalf("job %d failed: %v", i, err)
			}
		}

		mu.Lock()
		defer mu.Unlock()
		totalWrites := 0
		soloOverCount := 0
		for i, req := range *recorded {
			if len(req.docNames) > 1 && req.bodyBytes > maxBatchPayloadBytes {
				t.Errorf("multi-write REST request %d has %d bytes (%d writes), exceeds %d",
					i, req.bodyBytes, len(req.docNames), maxBatchPayloadBytes)
			}
			if len(req.docNames) == 1 && req.bodyBytes > maxBatchPayloadBytes {
				soloOverCount++
			}
			totalWrites += len(req.docNames)
		}
		if totalWrites != len(jobs)*2 {
			t.Errorf("total REST writes across attempts = %d, want %d", totalWrites, len(jobs)*2)
		}
		if soloOverCount != 2 {
			t.Errorf("got %d solo >10MiB REST requests (initial + retry), want 2", soloOverCount)
		}
	})

	t.Run("REST invalid UTF-8 encode failure does not poison docUpdatePaths", func(t *testing.T) {
		c, _, _, cleanup := newRESTTestClient(t, nil)
		defer cleanup()

		bw := c.BulkWriter(context.Background())
		doc := c.Doc("C/utf8_poison")

		// Invalid UTF-8 string passes newCreateWrites but fails protojson.Marshal in measureWrite.
		if _, err := bw.Create(doc, map[string]any{"bad": string([]byte{0xff, 0xfe})}); err == nil {
			t.Fatal("expected error marshaling invalid UTF-8 on REST client, got nil")
		}

		// Subsequent valid write to the same doc must succeed.
		j, err := bw.Create(doc, map[string]any{"ok": "valid"})
		if err != nil {
			t.Fatalf("valid Create after invalid UTF-8 failure returned error: %v", err)
		}
		bw.End()
		if _, err := j.Results(); err != nil {
			t.Fatalf("Results: %v", err)
		}
	})
}

func TestBulkWriterLatentBugRegressions(t *testing.T) {
	t.Run("failed write build does not poison docUpdatePaths", func(t *testing.T) {
		c, _, cleanup := newLargeMockClient(t, nil)
		defer cleanup()

		bw := c.BulkWriter(context.Background())
		doc := c.Doc("C/poison")

		// Invalid datum fails encoding during Create/Set/Update.
		if _, err := bw.Create(doc, func() {}); err == nil {
			t.Fatal("expected error creating with func datum, got nil")
		}
		if _, err := bw.Set(doc, nil); err == nil {
			t.Fatal("expected error setting nil datum, got nil")
		}
		if _, err := bw.Update(doc, nil); err == nil {
			t.Fatal("expected error updating with empty updates, got nil")
		}

		// Subsequent valid write to the same document must succeed.
		j, err := bw.Create(doc, testData)
		if err != nil {
			t.Fatalf("valid Create after failed builds returned error: %v", err)
		}
		bw.End()
		if _, err := j.Results(); err != nil {
			t.Fatalf("Results: %v", err)
		}
	})

	t.Run("mismatched WriteResults or Status length fails all jobs without panic or hang", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			resp *pb.BatchWriteResponse
		}{
			{
				name: "short WriteResults",
				resp: &pb.BatchWriteResponse{
					WriteResults: []*pb.WriteResult{{UpdateTime: aTimestamp}},
					Status:       []*status.Status{{Code: 0}, {Code: 0}},
				},
			},
			{
				name: "short Status",
				resp: &pb.BatchWriteResponse{
					WriteResults: []*pb.WriteResult{{UpdateTime: aTimestamp}, {UpdateTime: aTimestamp}},
					Status:       []*status.Status{{Code: 0}},
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				c, _, cleanup := newLargeMockClient(t, func(ctx context.Context, req *pb.BatchWriteRequest) (*pb.BatchWriteResponse, error) {
					return tc.resp, nil
				})
				defer cleanup()

				bw := c.BulkWriter(context.Background())
				j1, err := bw.Create(c.Doc("C/m1"), testData)
				if err != nil {
					t.Fatalf("Create m1: %v", err)
				}
				j2, err := bw.Create(c.Doc("C/m2"), testData)
				if err != nil {
					t.Fatalf("Create m2: %v", err)
				}
				bw.End()

				for i, j := range []*BulkWriterJob{j1, j2} {
					if _, err := j.Results(); err == nil || !strings.Contains(err.Error(), "mismatch") {
						t.Errorf("job %d err = %v, want mismatch error", i, err)
					}
				}
			})
		}
	})

	t.Run("whole-RPC failure settles all jobs and releases backpressure semaphore", func(t *testing.T) {
		var rpcNum atomic.Int32
		rpcErr := grpcstatus.Error(codes.PermissionDenied, "permission denied")

		c, _, cleanup := newLargeMockClient(t, func(ctx context.Context, req *pb.BatchWriteRequest) (*pb.BatchWriteResponse, error) {
			if rpcNum.Add(1) == 1 {
				return nil, rpcErr
			}
			return okBatchWriteResponse(len(req.GetWrites())), nil
		})
		defer cleanup()

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		bw := c.BulkWriter(ctx)

		w, err := c.Doc("C/f1").newCreateWrites(testData)
		if err != nil {
			t.Fatalf("newCreateWrites: %v", err)
		}
		bw.batcher.bufferedByteLimit = proto.Size(w[0]) * 2

		j1, err := bw.Create(c.Doc("C/f1"), testData)
		if err != nil {
			t.Fatalf("Create f1: %v", err)
		}
		j2, err := bw.Create(c.Doc("C/f2"), testData)
		if err != nil {
			t.Fatalf("Create f2: %v", err)
		}
		bw.Flush()

		for i, j := range []*BulkWriterJob{j1, j2} {
			if _, err := j.Results(); !errors.Is(err, rpcErr) && grpcstatus.Code(err) != codes.PermissionDenied {
				t.Errorf("failed batch job %d err = %v, want PermissionDenied", i, err)
			}
		}

		// Semaphore tokens must have been released so 2 more docs fit immediately.
		j3, err := bw.Create(c.Doc("C/f3"), testData)
		if err != nil {
			t.Fatalf("Create f3 after RPC error: %v", err)
		}
		j4, err := bw.Create(c.Doc("C/f4"), testData)
		if err != nil {
			t.Fatalf("Create f4 after RPC error: %v", err)
		}
		bw.End()

		for i, j := range []*BulkWriterJob{j3, j4} {
			if _, err := j.Results(); err != nil {
				t.Errorf("followup job %d failed: %v", i, err)
			}
		}
	})
}

func TestBulkWriterConcurrentMixedSizesRace(t *testing.T) {
	var seenMu sync.Mutex
	seen := make(map[string]int)

	c, srv, cleanup := newLargeMockClient(t, func(ctx context.Context, req *pb.BatchWriteRequest) (*pb.BatchWriteResponse, error) {
		names := writeDocNames(req.GetWrites())
		resp := &pb.BatchWriteResponse{
			WriteResults: make([]*pb.WriteResult, len(names)),
			Status:       make([]*status.Status, len(names)),
		}
		seenMu.Lock()
		defer seenMu.Unlock()
		for i, name := range names {
			seen[name]++
			resp.WriteResults[i] = &pb.WriteResult{UpdateTime: aTimestamp}
			// Fail ~1/3 of docs on first attempt to stress concurrent retries + packing.
			if seen[name] == 1 && len(seen)%3 == 0 {
				resp.Status[i] = &status.Status{Code: int32(codes.Aborted), Message: "injected retry"}
			} else {
				resp.Status[i] = &status.Status{Code: int32(codes.OK)}
			}
		}
		return resp, nil
	})
	defer cleanup()

	bw := c.BulkWriter(context.Background())

	payloads := []string{
		strings.Repeat("a", 128),
		strings.Repeat("b", 1500*1024),
		strings.Repeat("c", 4*1024*1024),
		strings.Repeat("d", 6*1024*1024),
		strings.Repeat("e", 11*1024*1024),
	}

	const totalDocs = 25
	jobs := make([]*BulkWriterJob, totalDocs)
	errs := make([]error, totalDocs)

	var wg sync.WaitGroup
	for i := range totalDocs {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			payload := payloads[idx%len(payloads)]
			jobs[idx], errs[idx] = bw.Set(c.Doc(fmt.Sprintf("C/mix_%02d", idx)), map[string]any{"p": payload})
			if idx%7 == 0 {
				bw.Flush()
			}
		}(i)
	}
	wg.Wait()
	bw.End()

	for i := range totalDocs {
		if errs[i] != nil {
			t.Fatalf("Set mix_%02d failed: %v", i, errs[i])
		}
		if _, err := jobs[i].Results(); err != nil {
			t.Fatalf("job mix_%02d failed: %v", i, err)
		}
	}

	if err := validateBatchesBudget(srv.recordedBatches(), totalDocs+totalDocs/3); err != nil {
		t.Error(err)
	}
}
