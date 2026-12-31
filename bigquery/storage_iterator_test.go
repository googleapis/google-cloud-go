// Copyright 2023 Google LLC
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

package bigquery

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"cloud.google.com/go/bigquery/storage/apiv1/storagepb"
	gax "github.com/googleapis/gax-go/v2"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestStorageIteratorRetry(t *testing.T) {
	settings := defaultReadClientSettings()
	randomErrors := []error{} // generate more errors than the # of workers
	for i := 0; i < settings.maxWorkerCount+2; i++ {
		randomErrors = append(randomErrors, fmt.Errorf("random error %d", i))
	}
	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	testCases := []struct {
		ctx      context.Context
		desc     string
		errors   []error
		wantFail bool
	}{
		{
			desc:     "no error",
			errors:   []error{},
			wantFail: false,
		},
		{
			desc: "transient failures",
			errors: []error{
				status.Errorf(codes.DeadlineExceeded, "try 1"),
				status.Errorf(codes.Unavailable, "try 2"),
				status.Errorf(codes.Canceled, "try 3"),
				status.Errorf(codes.Internal, "try 4"),
				status.Errorf(codes.Aborted, "try 5"),
			},
			wantFail: false,
		},
		{
			desc: "expired session",
			errors: []error{
				status.Errorf(codes.FailedPrecondition, "read session expired"),
			},
			wantFail: true,
		},
		{
			desc: "not enough permission",
			errors: []error{
				status.Errorf(codes.PermissionDenied, "the user does not have 'bigquery.readsessions.getData' permission"),
			},
			wantFail: true,
		},
		{
			desc: "permanent error",
			errors: []error{
				status.Errorf(codes.InvalidArgument, "invalid args"),
			},
			wantFail: true,
		},
		{
			ctx:  cancelledCtx,
			desc: "context cancelled/deadline exceeded",
			errors: []error{
				fmt.Errorf("random error"),
				fmt.Errorf("another random error"),
				fmt.Errorf("yet another random error"),
			},
			wantFail: true,
		},
		{
			desc:     "filled with non-retryable errors and context cancelled",
			errors:   randomErrors,
			wantFail: true,
		},
	}
	for _, tc := range testCases {
		rrc := &testReadRowsClient{
			errors: tc.errors,
		}
		readRowsFuncs := map[string]func(context.Context, *storagepb.ReadRowsRequest, ...gax.CallOption) (storagepb.BigQueryRead_ReadRowsClient, error){
			"readRows fail on first call": func(ctx context.Context, req *storagepb.ReadRowsRequest, opts ...gax.CallOption) (storagepb.BigQueryRead_ReadRowsClient, error) {
				if len(tc.errors) == 0 {
					return &testReadRowsClient{}, nil
				}
				err := tc.errors[0]
				tc.errors = tc.errors[1:]
				if err != nil {
					return nil, err
				}
				return &testReadRowsClient{}, nil
			},
			"readRows fails on Recv": func(ctx context.Context, req *storagepb.ReadRowsRequest, opts ...gax.CallOption) (storagepb.BigQueryRead_ReadRowsClient, error) {
				return rrc, nil
			},
		}
		for readRowsFuncType, readRowsFunc := range readRowsFuncs {
			baseCtx := tc.ctx
			if baseCtx == nil {
				baseCtx = context.Background()
			}
			ctx, cancel := context.WithTimeout(baseCtx, 5*time.Second)
			defer cancel()

			it, err := newRawStorageRowIterator(&readSession{
				ctx:          ctx,
				settings:     settings,
				bqSession:    &storagepb.ReadSession{},
				readRowsFunc: readRowsFunc,
			}, Schema{})
			if err != nil {
				t.Fatalf("case %s: newRawStorageRowIterator: %v", tc.desc, err)
			}

			if err := it.processStream("test-stream"); err != nil && !errors.Is(err, ctx.Err()) {
				t.Fatalf("case %s(%s): unexpected stream error: %v", tc.desc, readRowsFuncType, err)
			}

			if errors.Is(it.rs.ctx.Err(), context.Canceled) ||
				errors.Is(it.rs.ctx.Err(), context.DeadlineExceeded) {
				if tc.wantFail {
					continue
				}
				t.Fatalf("case %s(%s): deadline exceeded", tc.desc, readRowsFuncType)
			}
			if tc.wantFail && len(it.errs) == 0 {
				t.Fatalf("case %s(%s):want test to fail, but found no errors", tc.desc, readRowsFuncType)
			}
			if !tc.wantFail && len(it.errs) > 0 {
				t.Fatalf("case %s(%s):test should not fail, but found %d errors", tc.desc, readRowsFuncType, len(it.errs))
			}
		}
	}
}

type testReadRowsClient struct {
	storagepb.BigQueryRead_ReadRowsClient
	responses []*storagepb.ReadRowsResponse
	errors    []error
}

func (trrc *testReadRowsClient) Recv() (*storagepb.ReadRowsResponse, error) {
	if len(trrc.errors) > 0 {
		err := trrc.errors[0]
		trrc.errors = trrc.errors[1:]
		return nil, err
	}
	if len(trrc.responses) > 0 {
		r := trrc.responses[0]
		trrc.responses = trrc.responses[:1]
		return r, nil
	}
	return nil, io.EOF
}

func TestStorageIteratorWorkersExitOnCancel(t *testing.T) {
	settings := defaultReadClientSettings()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	streams := make([]*storagepb.ReadStream, settings.maxWorkerCount)
	for i := range streams {
		streams[i] = &storagepb.ReadStream{Name: fmt.Sprintf("stream-%d", i)}
	}
	it, err := newRawStorageRowIterator(&readSession{
		ctx:       ctx,
		settings:  settings,
		bqSession: &storagepb.ReadSession{Streams: streams},
		readRowsFunc: func(context.Context, *storagepb.ReadRowsRequest, ...gax.CallOption) (storagepb.BigQueryRead_ReadRowsClient, error) {
			return &endlessReadRowsClient{}, nil
		},
	}, Schema{})
	if err != nil {
		t.Fatalf("newRawStorageRowIterator: %v", err)
	}
	if _, err := it.Next(); err != nil {
		t.Fatalf("Next: %v", err)
	}

	// Stop reading once the buffer is full, so that every worker blocks sending a batch.
	deadline := time.Now().Add(5 * time.Second)
	for len(it.records) < cap(it.records) {
		if time.Now().After(deadline) {
			t.Fatalf("records buffer never filled: %d of %d", len(it.records), cap(it.records))
		}
		time.Sleep(time.Millisecond)
	}
	cancel()

	deadline = time.Now().Add(5 * time.Second)
	for !it.isDone() {
		if time.Now().After(deadline) {
			t.Fatal("workers did not exit after the context was canceled")
		}
		time.Sleep(time.Millisecond)
	}

	// The read is incomplete, so it must end with the context error and not iterator.Done.
	for i := 0; i < cap(it.records); i++ {
		if _, err := it.Next(); err != nil {
			t.Fatalf("buffered batch %d: %v", i, err)
		}
	}
	if _, err := it.Next(); !errors.Is(err, context.Canceled) {
		t.Fatalf("Next after cancel: got %v, want %v", err, context.Canceled)
	}
	if _, err := NewArrowIteratorReader(it).Read(make([]byte, 1)); !errors.Is(err, context.Canceled) {
		t.Fatalf("Read after cancel: got %v, want %v", err, context.Canceled)
	}
}

func TestStorageIteratorCancelAfterDone(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	it, err := newStorageRowIterator(&readSession{
		ctx:       ctx,
		settings:  defaultReadClientSettings(),
		bqSession: &storagepb.ReadSession{Streams: []*storagepb.ReadStream{{Name: "stream"}}},
		readRowsFunc: func(context.Context, *storagepb.ReadRowsRequest, ...gax.CallOption) (storagepb.BigQueryRead_ReadRowsClient, error) {
			return &testReadRowsClient{}, nil
		},
	}, Schema{})
	if err != nil {
		t.Fatal(err)
	}
	var row []Value
	if err := it.Next(&row); err != iterator.Done {
		t.Fatalf("Next: got %v, want iterator.Done", err)
	}
	cancel()
	if err := it.Next(&row); err != iterator.Done {
		t.Fatalf("Next after completion and cancellation: got %v, want iterator.Done", err)
	}
}

// endlessReadRowsClient returns a batch on every Recv and never reaches the end of the stream.
type endlessReadRowsClient struct {
	storagepb.BigQueryRead_ReadRowsClient
}

func (*endlessReadRowsClient) Recv() (*storagepb.ReadRowsResponse, error) {
	return &storagepb.ReadRowsResponse{
		RowCount: 1,
		Rows: &storagepb.ReadRowsResponse_ArrowRecordBatch{
			ArrowRecordBatch: &storagepb.ArrowRecordBatch{},
		},
	}, nil
}
