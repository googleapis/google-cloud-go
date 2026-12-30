// Copyright 2025 Google LLC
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

package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"log"
	"os"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/storage/internal/apiv2/storagepb"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	gax "github.com/googleapis/gax-go/v2"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/testing/protocmp"
	"google.golang.org/protobuf/types/known/emptypb"
)

func TestNewPartName(t *testing.T) {
	const (
		prefix     = "gcs-go-sdk-pu-tmp/"
		partNumber = 42
	)
	tests := []struct {
		name      string
		finalName string
	}{
		{
			name:      "simple_name",
			finalName: "my-object",
		},
		{
			name:      "dot_dot_segments",
			finalName: "tenant-a/../../../../other-prefix/target",
		},
		{
			name:      "max_length_object_name",
			finalName: strings.Repeat("a", 1024),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			partName := newPartName(prefix, tc.finalName, partNumber)
			wantPattern := fmt.Sprintf(`^gcs-go-sdk-pu-tmp/[0-9a-f]{%d}-[0-9a-f]{%d}-part-%d$`, 2*partNameRandBytes, 2*partNameDigestBytes, partNumber)
			if !regexp.MustCompile(wantPattern).MatchString(partName) {
				t.Errorf("newPartName() = %q, want match %q", partName, wantPattern)
			}
		})
	}
}

func TestParallelUploadConfig_defaults(t *testing.T) {
	// Calculate the expected dynamic worker count based on the machine's CPU
	expectedWorkers := min(baseWorkers+(runtime.NumCPU()/2), maxWorkers)
	customPool := &fakePool{Name: "custom"}

	tests := []struct {
		name string
		in   *ParallelUploadConfig
		want *ParallelUploadConfig
	}{
		{
			name: "all defaults",
			in:   &ParallelUploadConfig{},
			want: &ParallelUploadConfig{
				PartSize:       defaultPartSize,
				MaxConcurrency: expectedWorkers,
			},
		},
		{
			name: "user-provided values are respected",
			in: &ParallelUploadConfig{
				PartSize:       10 * 1024 * 1024, // 10 MiB
				MaxConcurrency: 10,
				BufferPool:     customPool,
			},
			want: &ParallelUploadConfig{
				PartSize:       10 * 1024 * 1024,
				MaxConcurrency: 10,
				BufferPool:     customPool,
			},
		},
		{
			name: "PartSize below minimum is adjusted",
			in: &ParallelUploadConfig{
				PartSize: 1024 * 1024, // 1 MiB, below the 8 MiB minimum.
			},
			want: &ParallelUploadConfig{
				PartSize:       minPartSize,
				MaxConcurrency: expectedWorkers,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := tt.in
			cfg.defaults()
			if diff := cmp.Diff(tt.want, cfg); diff != "" {
				t.Errorf("defaults() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestNewPCUSettings(t *testing.T) {
	MaxConcurrency := 8
	settings := newPCUSettings(MaxConcurrency)

	// Verify derived values.
	wantBufferPoolSize := MaxConcurrency + 1
	if settings.bufferPoolSize != wantBufferPoolSize {
		t.Errorf("bufferPoolSize = %d; want %d", settings.bufferPoolSize, wantBufferPoolSize)
	}
}

func TestPCUState_SetError(t *testing.T) {
	pCtx, cancel := context.WithCancel(context.Background())
	state := &pcuState{
		ctx:    pCtx,
		cancel: cancel,
	}

	err1 := fmt.Errorf("first error")
	state.setError(err1)

	// Verify firstErr is set and the error is added to the slice.
	if state.firstErr != err1 {
		t.Errorf("firstErr: got %v, want %v", state.firstErr, err1)
	}
	if len(state.errors) != 1 || state.errors[0] != err1 {
		t.Errorf("errors slice: got %v, want [%v]", state.errors, err1)
	}

	// Verify cancellation happens on the first error.
	select {
	case <-state.ctx.Done():
		if state.ctx.Err() != context.Canceled {
			t.Errorf("context error: got %v, want %v", state.ctx.Err(), context.Canceled)
		}
	default:
		t.Errorf("context not cancelled after first error")
	}

	// Verify context.Canceled is filtered out of the errors slice to avoid noise.
	state.setError(context.Canceled)
	if len(state.errors) != 1 {
		t.Errorf("errors slice after context.Canceled: got len %d, want 1", len(state.errors))
	}

	// Verify subsequent errors are collected but don't change firstErr.
	err2 := fmt.Errorf("second error")
	state.setError(err2)

	if state.firstErr != err1 {
		t.Errorf("firstErr after second error: got %v, want %v (should not change)", state.firstErr, err1)
	}
	if len(state.errors) != 2 || state.errors[1] != err2 {
		t.Errorf("errors slice after second error: got %v, want [%v, %v]", state.errors, err1, err2)
	}
}

func TestPCUState_ResultCollector(t *testing.T) {
	pCtx, cancel := context.WithCancel(context.Background())
	var progressSize int64
	w := &Writer{
		ProgressFunc: func(size int64) {
			progressSize = size
		},
	}
	state := &pcuState{
		ctx:      pCtx,
		w:        w,
		cancel:   cancel,
		resultCh: make(chan uploadResult, 4),
		partMap:  make(map[int]*ObjectHandle),
	}

	state.collectorWG.Add(1)
	go state.resultCollector()

	// Successful result with positive generation gets pinned.
	objHandle1 := &ObjectHandle{object: "part1", gen: defaultGen}
	state.resultCh <- uploadResult{partNumber: 1, handle: objHandle1, obj: &ObjectAttrs{Generation: 42}, err: nil, size: 50}

	// Zero generation and nil attrs stay unpinned (defaultGen).
	objHandle3 := &ObjectHandle{object: "part3", gen: defaultGen}
	state.resultCh <- uploadResult{partNumber: 3, handle: objHandle3, obj: &ObjectAttrs{Generation: 0}, err: nil, size: 10}
	objHandle4 := &ObjectHandle{object: "part4", gen: defaultGen}
	state.resultCh <- uploadResult{partNumber: 4, handle: objHandle4, obj: nil, err: nil, size: 10}

	// Error result.
	errResult := fmt.Errorf("upload failed")
	state.resultCh <- uploadResult{partNumber: 2, handle: nil, err: errResult}

	close(state.resultCh)
	state.collectorWG.Wait()

	if progressSize != 70 {
		t.Errorf("resultCollector: progressSize got %d, want 70", progressSize)
	}

	if handle, ok := state.partMap[1]; !ok || handle.object != objHandle1.object || handle.gen != 42 {
		t.Errorf("resultCollector: partMap[1] got (%v, %v), want (object=%q gen=42, true)", handle, ok, objHandle1.object)
	}
	if handle, ok := state.partMap[3]; !ok || handle.gen != defaultGen {
		t.Errorf("resultCollector: partMap[3] gen got %v (ok=%v), want %d", handle, ok, defaultGen)
	}
	if handle, ok := state.partMap[4]; !ok || handle.gen != defaultGen {
		t.Errorf("resultCollector: partMap[4] gen got %v (ok=%v), want %d", handle, ok, defaultGen)
	}
	if _, ok := state.partMap[2]; ok {
		t.Errorf("resultCollector: partMap[2] should not be present on error")
	}

	if state.firstErr == nil || state.firstErr.Error() != errResult.Error() {
		t.Errorf("resultCollector: firstErr got %v, want %v", state.firstErr, errResult)
	}

	// Check if context is cancelled.
	select {
	case <-state.ctx.Done():
		if state.ctx.Err() != context.Canceled {
			t.Errorf("resultCollector: context error got %v, want %v", state.ctx.Err(), context.Canceled)
		}
	default:
		t.Errorf("resultCollector: context should be cancelled on error")
	}
}

func TestPCUWorker_SuccessfulTask(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	buffer := make([]byte, 10)
	state := &pcuState{
		ctx:      ctx,
		cancel:   cancel,
		bufferCh: make(chan []byte, 1),
		uploadCh: make(chan uploadTask, 1),
		resultCh: make(chan uploadResult, 1),
		uploadPartFn: func(s *pcuState, task uploadTask) (*ObjectHandle, *ObjectAttrs, error) {
			return &ObjectHandle{object: "mockPart"}, &ObjectAttrs{Name: "mockPart"}, nil
		},
	}

	state.workerWG.Add(1)
	go state.worker()

	task := uploadTask{partNumber: 1, buffer: buffer, size: 10}
	state.uploadCh <- task

	// Wait for the worker to process the task and send the result.
	select {
	case result := <-state.resultCh:
		if result.err != nil {
			t.Errorf("worker unexpected error: %v", result.err)
		}
		if result.partNumber != 1 || result.handle == nil || result.handle.object != "mockPart" {
			t.Errorf("worker result mismatch: got %v", result)
		}
	// This safety timeout of 1 second prevents the test from hanging indefinitely
	// if the worker goroutine fails to respond.
	case <-time.After(1 * time.Second):
		t.Errorf("worker timeout waiting for result")
	}

	// Wait for the worker to return the buffer to the pool.
	select {
	case retBuffer := <-state.bufferCh:
		if len(retBuffer) != len(buffer) {
			t.Errorf("worker did not return the original buffer")
		}
	case <-time.After(1 * time.Second):
		t.Errorf("worker timeout waiting for buffer return")
	}

	close(state.uploadCh)
	state.workerWG.Wait()
}

func TestPCUWorker_FailedTask(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	buffer := make([]byte, 10)
	uploadErr := fmt.Errorf("upload failed")
	state := &pcuState{
		ctx:      ctx,
		cancel:   cancel,
		bufferCh: make(chan []byte, 1),
		uploadCh: make(chan uploadTask, 1),
		resultCh: make(chan uploadResult, 1),
		uploadPartFn: func(s *pcuState, task uploadTask) (*ObjectHandle, *ObjectAttrs, error) {
			return nil, nil, uploadErr
		},
	}

	state.workerWG.Add(1)
	go state.worker()

	task := uploadTask{partNumber: 1, buffer: buffer, size: 10}
	state.uploadCh <- task

	// Check for upload error.
	select {
	case result := <-state.resultCh:
		if result.err == nil || result.err.Error() != uploadErr.Error() {
			t.Errorf("worker error mismatch: got %v, want %v", result.err, uploadErr)
		}
		if result.partNumber != 1 {
			t.Errorf("worker partNumber mismatch: got %v", result.partNumber)
		}
	case <-time.After(1 * time.Second):
		t.Errorf("worker timeout waiting for result")
	}

	// Check if buffer is returned.
	select {
	case <-state.bufferCh:
	case <-time.After(1 * time.Second):
		t.Errorf("worker timeout waiting for buffer return on error")
	}

	close(state.uploadCh)
	state.workerWG.Wait()
}

func TestPCUWorker_ContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	uploadStarted := make(chan struct{}) // To signal when upload starts.

	buffer := make([]byte, 10)
	state := &pcuState{
		ctx:      ctx,
		cancel:   cancel,
		bufferCh: make(chan []byte, 1),
		uploadCh: make(chan uploadTask, 1),
		resultCh: make(chan uploadResult, 1),
		uploadPartFn: func(s *pcuState, task uploadTask) (*ObjectHandle, *ObjectAttrs, error) {
			close(uploadStarted)
			<-s.ctx.Done()
			return nil, nil, s.ctx.Err()
		},
	}

	state.workerWG.Add(1)
	go state.worker()

	task := uploadTask{partNumber: 1, buffer: buffer, size: 10}
	state.uploadCh <- task

	<-uploadStarted // Wait until upload starts.

	cancel()

	// Worker safely returns early on cancellation to avoid deadlocks.
	done := make(chan struct{})
	go func() {
		state.workerWG.Wait()
		close(done)
	}()

	select {
	case <-done:
		// Success: worker exited.
	case <-time.After(2 * time.Second):
		t.Errorf("worker did not exit after context cancellation")
	}

	// Verify the buffer was correctly returned to the channel.
	select {
	case buf := <-state.bufferCh:
		if len(buf) != 10 {
			t.Errorf("got buffer size %d, want 10", len(buf))
		}
	case <-time.After(2 * time.Second):
		t.Errorf("worker failed to return buffer to pool after cancellation")
	}
}

func TestPCUWorker_UploadChannelClose(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	state := &pcuState{
		ctx:      ctx,
		cancel:   cancel,
		bufferCh: make(chan []byte, 1),
		uploadCh: make(chan uploadTask),
		resultCh: make(chan uploadResult, 1),
		uploadPartFn: func(s *pcuState, task uploadTask) (*ObjectHandle, *ObjectAttrs, error) {
			return nil, nil, nil
		},
	}

	state.workerWG.Add(1)
	go state.worker()

	// Close the upload channel to signal workers to stop.
	close(state.uploadCh)
	state.workerWG.Wait() // Should not block indefinitely.

	select {
	case res := <-state.resultCh:
		t.Errorf("Unexpected result on closed channel: %v", res)
	default:
	}
}

func TestPCUWorker_WriteContextCancellation(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	uploadStarted := make(chan struct{}) // To signal when upload starts.

	state := &pcuState{
		ctx:      ctx,
		cancel:   cancel,
		started:  true,
		bufferCh: make(chan []byte, 2),
		uploadCh: make(chan uploadTask, 2),
		resultCh: make(chan uploadResult, 2),
		w: &Writer{
			ctx: ctx,
			o: &ObjectHandle{
				bucket: "b",
				object: "test-object",
				c:      &Client{},
			},
		},
		config:   &ParallelUploadConfig{PartSize: 10, MaxConcurrency: 1},
		settings: &pcuSettings{bufferPoolSize: 2},
		partMap:  make(map[int]*ObjectHandle),
		doCleanupFn: func(s *pcuState) {
			// Mock cleanup to prevent nil pointer dereference.
		},
		uploadPartFn: func(s *pcuState, task uploadTask) (*ObjectHandle, *ObjectAttrs, error) {
			close(uploadStarted)
			<-s.ctx.Done() // Block until context is canceled.
			return nil, nil, s.ctx.Err()
		},
	}

	state.workerWG.Add(1)
	go state.worker()

	state.collectorWG.Add(1)
	go state.resultCollector()

	// Pre-fill buffer pool.
	for i := 0; i < 2; i++ {
		state.bufferCh <- make([]byte, 10)
	}

	// Trigger a flush by writing exact part size.
	n, err := state.write([]byte("0123456789"))
	if err != nil {
		t.Fatalf("state.write failed: %v", err)
	}
	if n != 10 {
		t.Errorf("n = %d; want 10", n)
	}

	<-uploadStarted // Wait until upload starts.

	cancel() // Cancel context mid-upload.

	// This Write should return an error because the context is canceled.
	// We might need to wait slightly for the cancellation to propagate to the worker and set firstErr.
	var writeErr error
	for i := 0; i < 50; i++ {
		_, writeErr = state.write([]byte("abcd"))
		if writeErr != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	if writeErr == nil {
		t.Errorf("expected error on subsequent write after cancellation, got nil")
	}

	err = state.close()
	if err == nil {
		t.Errorf("expected error on close after cancellation, got nil")
	}

	// Ensure no goroutines leak.
	done := make(chan struct{})
	go func() {
		state.workerWG.Wait()
		state.collectorWG.Wait()
		close(done)
	}()

	select {
	case <-done:
		// Success: worker and collector exited.
	case <-time.After(2 * time.Second):
		t.Errorf("worker or collector did not exit after context cancellation")
	}
}

func TestNewPartName_Uniqueness(t *testing.T) {
	prefix := "gcs-go-sdk-pu-tmp/"
	finalName := "my-object"
	partNumber := 42

	name1 := newPartName(prefix, finalName, partNumber)
	name2 := newPartName(prefix, finalName, partNumber)

	if name1 == name2 {
		t.Errorf("NewPartName() returned the same name twice: %q", name1)
	}
}

func TestPCUState_Write(t *testing.T) {
	PartSize := 10 // bytes

	tests := []struct {
		name           string
		inputData      string
		expectDispatch int   // Tasks sent to uploadCh.
		expectBuffered int64 // Remaining bytes in state.
	}{
		{
			name:           "Buffer partial part",
			inputData:      "abc",
			expectDispatch: 0,
			expectBuffered: 3,
		},
		{
			name:           "Full part dispatch",
			inputData:      "0123456789",
			expectDispatch: 1,
			expectBuffered: 0,
		},
		{
			name:           "Multi-part overflow",
			inputData:      "0123456789extra", // 15 bytes.
			expectDispatch: 1,
			expectBuffered: 5,
		},
		{
			name:           "Exactly two parts",
			inputData:      "01234567890123456789",
			expectDispatch: 2,
			expectBuffered: 0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			state := &pcuState{
				ctx:      ctx,
				started:  true,
				bufferCh: make(chan []byte, 5),
				uploadCh: make(chan uploadTask, 5),
				config:   &ParallelUploadConfig{PartSize: PartSize},
				settings: &pcuSettings{bufferPoolSize: 5},
			}

			// Pre-fill buffer pool.
			for i := 0; i < 5; i++ {
				state.bufferCh <- make([]byte, PartSize)
			}

			// Execute.
			n, err := state.write([]byte(tc.inputData))

			// Assertions.
			if err != nil {
				t.Fatalf("write failed: %v", err)
			}
			if n != len(tc.inputData) {
				t.Errorf("n = %d; want %d", n, len(tc.inputData))
			}
			if len(state.uploadCh) != tc.expectDispatch {
				t.Errorf("dispatched %d tasks; want %d", len(state.uploadCh), tc.expectDispatch)
			}
			if state.bytesBuffered != tc.expectBuffered {
				t.Errorf("bytesBuffered = %d; want %d", state.bytesBuffered, tc.expectBuffered)
			}
		})
	}
}

func TestPCUState_WriteStopsOnError(t *testing.T) {
	writeErr := errors.New("simulated write error")
	state := &pcuState{
		started:  true,
		firstErr: writeErr,
	}

	n, err := state.write([]byte("payload"))
	if n != 0 || err == nil {
		t.Fatalf("expected 0 bytes and error; got n=%v, err=%v", n, err)
	}
	if !errors.Is(err, writeErr) {
		t.Errorf("expected error %v; got %v", writeErr, err)
	}
}

func TestPCUState_FlushCurrentBuffer(t *testing.T) {
	baseBuffer := make([]byte, 100)

	testCases := []struct {
		name              string
		setup             func() *pcuState // A function to create the specific state for the test case.
		expectTask        bool
		expectedPartNum   int
		expectedSize      int64
		expectErr         error
		checkBufferReturn bool
	}{
		{
			name: "should send task when buffer has data",
			setup: func() *pcuState {
				return &pcuState{
					ctx:           context.Background(),
					partNum:       0,
					bytesBuffered: 50,
					currentBuffer: baseBuffer,
					uploadCh:      make(chan uploadTask, 1),
					bufferCh:      make(chan []byte, 1),
					mu:            sync.Mutex{},
				}
			},
			expectTask:      true,
			expectedPartNum: 1,
			expectedSize:    50,
			expectErr:       nil,
		},
		{
			name: "should do nothing when buffer is empty",
			setup: func() *pcuState {
				return &pcuState{bytesBuffered: 0}
			},
			expectTask: false,
			expectErr:  nil,
		},
		{
			name: "should return error and buffer when context is canceled",
			setup: func() *pcuState {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return &pcuState{
					ctx:           ctx,
					bytesBuffered: 50,
					currentBuffer: baseBuffer,
					uploadCh:      make(chan uploadTask),
					bufferCh:      make(chan []byte, 1),
				}
			},
			expectTask:        false,
			expectErr:         context.Canceled,
			checkBufferReturn: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			s := tc.setup()

			// Execute.
			err := s.flushCurrentBuffer()

			// Assertions.
			if !errors.Is(err, tc.expectErr) {
				t.Fatalf("Expected error '%v', but got '%v'", tc.expectErr, err)
			}

			if tc.expectTask {
				select {
				case task := <-s.uploadCh:
					if task.partNumber != tc.expectedPartNum {
						t.Errorf("Expected part number %d, got %d", tc.expectedPartNum, task.partNumber)
					}
					if task.size != tc.expectedSize {
						t.Errorf("Expected size %d, got %d", tc.expectedSize, task.size)
					}
					if s.currentBuffer != nil {
						t.Error("Expected currentBuffer to be nil after flush")
					}
				default:
					t.Fatal("Expected an uploadTask to be sent to uploadCh")
				}
			}

			if tc.checkBufferReturn {
				select {
				case <-s.bufferCh:
					// Success: buffer was correctly returned to the pool.
				default:
					t.Fatal("Expected buffer to be returned to bufferCh on cancellation")
				}
			}
		})
	}
}

func TestPCUState_GetSortedParts(t *testing.T) {
	// Create dummy handles for testing. We can use the object name to identify them.
	handle1 := &ObjectHandle{object: "part-1"}
	handle2 := &ObjectHandle{object: "part-2"}
	handle3 := &ObjectHandle{object: "part-3"}
	handle4 := &ObjectHandle{object: "part-4"}

	testCases := []struct {
		name          string
		partMap       map[int]*ObjectHandle
		expectedOrder []*ObjectHandle
	}{
		{
			name:          "Empty map should return empty slice",
			partMap:       map[int]*ObjectHandle{},
			expectedOrder: []*ObjectHandle{},
		},
		{
			name: "Map with one item",
			partMap: map[int]*ObjectHandle{
				10: handle1,
			},
			expectedOrder: []*ObjectHandle{handle1},
		},
		{
			name: "Map with items in random order",
			partMap: map[int]*ObjectHandle{
				4: handle4,
				1: handle1,
				3: handle3,
				2: handle2,
			},
			expectedOrder: []*ObjectHandle{handle1, handle2, handle3, handle4},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			s := &pcuState{
				partMap: tc.partMap,
			}

			// Execute.
			sortedParts := s.getSortedParts()

			// Assertions.
			if len(sortedParts) != len(tc.expectedOrder) {
				t.Fatalf("Expected slice of length %d, but got %d", len(tc.expectedOrder), len(sortedParts))
			}

			for i, expectedHandle := range tc.expectedOrder {
				// We compare the pointers directly since they are unique dummy handles.
				if sortedParts[i] != expectedHandle {
					t.Errorf("At index %d: expected handle for object %q, but got %q",
						i, expectedHandle.object, sortedParts[i].object)
				}
			}
		})
	}
}

func TestPCUState_ComposeParts(t *testing.T) {
	csek := bytes.Repeat([]byte{0x24}, 32)
	const kmsKey = "projects/p/locations/us/keyRings/kr/cryptoKeys/k"

	tests := []struct {
		name     string
		numParts int
		// We'll simulate maxComposeComponents by checking how many calls occur.
		wantIntermediates int
		csek              []byte
		kmsKeyName        string
	}{
		{
			name:              "Under limit (Single Level)",
			numParts:          10,
			wantIntermediates: 0, // 10 < 32, direct to final.
		},
		{
			name:              "Exactly limit (Single Level)",
			numParts:          32,
			wantIntermediates: 0, // 32 = 32, direct to final.
		},
		{
			name:              "Over limit (Multi Level)",
			numParts:          46,
			wantIntermediates: 2, // 2 intermediate groups (32+14) merged in final.
		},
		{
			name:              "Over limit with CSEK",
			numParts:          46,
			wantIntermediates: 2,
			csek:              csek,
		},
		{
			name:              "Over limit with CMEK",
			numParts:          46,
			wantIntermediates: 2,
			kmsKeyName:        kmsKey,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			intermediateCount := 0
			var nextGen int64 = 100
			interGenByName := make(map[string]int64)

			partMap := make(map[int]*ObjectHandle)
			for i := 1; i <= tc.numParts; i++ {
				partMap[i] = &ObjectHandle{object: fmt.Sprintf("part-%03d", i)}
			}
			dummyClient := &Client{}
			state := &pcuState{
				ctx:             context.Background(),
				partMap:         partMap,
				intermediateMap: make(map[string]*ObjectHandle),
				w: &Writer{
					ObjectAttrs: ObjectAttrs{KMSKeyName: tc.kmsKeyName},
					o:           &ObjectHandle{c: dummyClient, object: "final-dest", bucket: "b", encryptionKey: tc.csek},
				},
				config: &ParallelUploadConfig{},
			}

			state.composeFn = func(ctx context.Context, c *Composer) (*ObjectAttrs, error) {
				mu.Lock()
				defer mu.Unlock()

				if !c.DeleteSourceObjects {
					t.Errorf("expected DeleteSourceObjects to be true, got false")
				}
				if !bytes.Equal(c.dst.encryptionKey, tc.csek) {
					t.Errorf("compose dst(%q) encryptionKey = %x, want %x", c.dst.object, c.dst.encryptionKey, tc.csek)
				}
				if c.KMSKeyName != tc.kmsKeyName {
					t.Errorf("compose dst(%q) KMSKeyName = %q, want %q", c.dst.object, c.KMSKeyName, tc.kmsKeyName)
				}

				nextGen++
				gen := nextGen
				// If the destination isn't the final object, it's an intermediate.
				if c.dst.object != "final-dest" {
					if c.dst.conds == nil || !c.dst.conds.DoesNotExist {
						t.Errorf("intermediate compose dst(%q) DoesNotExist = false, want true", c.dst.object)
					}
					intermediateCount++
					interGenByName[c.dst.object] = gen
				} else if tc.wantIntermediates > 0 {
					for _, src := range c.srcs {
						if src.conds != nil {
							t.Errorf("final compose source %q has unexpected conds %+v", src.object, src.conds)
						}
						wantGen, ok := interGenByName[src.object]
						if !ok {
							t.Errorf("final compose source %q was not created as an intermediate", src.object)
						} else if src.gen != wantGen {
							t.Errorf("final compose source %q gen = %d, want %d", src.object, src.gen, wantGen)
						}
					}
				}

				// Return the name and generation of the destination object as the "attribute".
				return &ObjectAttrs{Name: c.dst.object, Generation: gen}, nil
			}

			// Execute.
			err := state.composeParts()
			if err != nil {
				t.Fatalf("composeParts failed: %v", err)
			}

			// Assertions.
			if intermediateCount != tc.wantIntermediates {
				t.Errorf("expected %d intermediate composes, got %d", tc.wantIntermediates, intermediateCount)
			}

			if state.w.obj.Name != "final-dest" {
				t.Errorf("final object name mismatch: got %s, want final-dest", state.w.obj.Name)
			}

			if len(state.intermediateMap) != intermediateCount {
				t.Errorf("intermediate map count mismatch: got %d, want %d", len(state.intermediateMap), intermediateCount)
			}
			for name, h := range state.intermediateMap {
				if wantGen := interGenByName[name]; h.gen != wantGen {
					t.Errorf("intermediateMap[%q].gen = %d, want %d", name, h.gen, wantGen)
				}
			}
		})
	}
}

func TestPCUState_ComposePartsIntegrity(t *testing.T) {
	const manualHash uint32 = 0xDEADBEEF

	tests := []struct {
		name           string
		userSendCRC    bool
		userCRCValue   uint32
		expectSendCRC  bool
		expectCRCValue uint32
	}{
		{
			name:           "Default/Enabled (SDK calculates and verifies)",
			userSendCRC:    true,
			userCRCValue:   0,
			expectSendCRC:  true,
			expectCRCValue: 0,
		},
		{
			name:           "Explicit Bypass (No transport or server verification)",
			userSendCRC:    false,
			userCRCValue:   0,
			expectSendCRC:  false,
			expectCRCValue: 0,
		},
		{
			name:           "Manual Hash (Bypass transport, verify final object on GCS)",
			userSendCRC:    false,
			userCRCValue:   manualHash,
			expectSendCRC:  false,
			expectCRCValue: manualHash,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Setup dummy handles for parts.
			partMap := make(map[int]*ObjectHandle)
			for i := 1; i <= 3; i++ {
				partMap[i] = &ObjectHandle{object: fmt.Sprintf("part-%d", i)}
			}

			state := &pcuState{
				ctx:     context.Background(),
				partMap: partMap,
				w: &Writer{
					SendCRC32C: tc.userSendCRC,
					ObjectAttrs: ObjectAttrs{
						CRC32C: tc.userCRCValue,
					},
					o: &ObjectHandle{
						bucket: "test-bucket",
						object: "final-object",
						c:      &Client{},
					},
				},
				config: &ParallelUploadConfig{},
			}

			// Capture data from the final compose call.
			var capturedSendCRC bool
			var capturedCRCValue uint32

			state.composeFn = func(ctx context.Context, c *Composer) (*ObjectAttrs, error) {
				// We only verify the attributes on the final destination object.
				if c.dst.object == "final-object" {
					capturedSendCRC = c.SendCRC32C
					capturedCRCValue = c.ObjectAttrs.CRC32C
				}
				return &ObjectAttrs{Name: c.dst.object}, nil
			}

			// Execute.
			if err := state.composeParts(); err != nil {
				t.Fatalf("composeParts failed: %v", err)
			}

			// Assertions.
			if capturedSendCRC != tc.expectSendCRC {
				t.Errorf("SendCRC32C = %v; want %v", capturedSendCRC, tc.expectSendCRC)
			}
			if capturedCRCValue != tc.expectCRCValue {
				t.Errorf("CRC32C value = %v; want %v", capturedCRCValue, tc.expectCRCValue)
			}
		})
	}
}

func TestPCUState_DoCleanup(t *testing.T) {
	testCases := []struct {
		name                  string
		firstErr              error
		finalComposeSucceeded bool
		partsToCreate         int
		interimsToCreate      int
		failedPartsToCreate   int
		failDeletesFor        map[string]bool
		notExistFor           map[string]bool
		expectDeleteCalls     int
		// expectDeleted, if non-empty, asserts the exact sorted set of deleted object names.
		expectDeleted []string
		// expectLogged is the set of objects expected to be reported as failed deletes.
		expectLogged []string
	}{
		{
			name:              "CleanupAlways should clean up all",
			firstErr:          errors.New("upload failed"),
			partsToCreate:     2,
			interimsToCreate:  1,
			expectDeleteCalls: 3,
		},
		{
			name:             "CleanupAlways with failing deletes",
			partsToCreate:    2,
			interimsToCreate: 2,
			failDeletesFor: map[string]bool{
				"part-1":    true,
				"interim-0": true,
			},
			expectDeleteCalls: 4,
			expectLogged:      []string{"part-1", "interim-0"},
		},
		{
			// Parts consumed by a successful compose with DeleteSourceObjects are
			// already gone; cleanup should not report them.
			name:             "Already deleted objects are not logged",
			partsToCreate:    3,
			interimsToCreate: 1,
			notExistFor: map[string]bool{
				"part-0": true,
				"part-1": true,
			},
			failDeletesFor: map[string]bool{
				"part-2": true,
			},
			expectDeleteCalls: 4,
			expectLogged:      []string{"part-2"},
		},
		{
			// On final compose success, only failed part attempts are cleaned up;
			// winning parts and intermediates were deleted by DeleteSourceObjects.
			name:                  "final_compose_succeeded_cleans_only_failed_parts",
			finalComposeSucceeded: true,
			partsToCreate:         3,
			interimsToCreate:      1,
			failedPartsToCreate:   2,
			notExistFor: map[string]bool{
				"failed-0": true,
			},
			expectDeleteCalls: 2,
			expectDeleted:     []string{"failed-0", "failed-1"},
		},
		{
			// On upload failure, winning parts, intermediates, and failed part
			// attempts must all be cleaned up.
			name:                  "final_compose_failed_cleans_parts_interims_and_failed_parts",
			firstErr:              errors.New("upload failed"),
			finalComposeSucceeded: false,
			partsToCreate:         2,
			interimsToCreate:      1,
			failedPartsToCreate:   2,
			expectDeleteCalls:     5,
			expectDeleted:         []string{"failed-0", "failed-1", "interim-0", "part-0", "part-1"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			pCtx, cancel := context.WithCancel(context.Background())
			var mu sync.Mutex
			deleteCalls := 0
			var deleted []string

			// Prepare the pcuState for the test.
			state := &pcuState{
				ctx:                   pCtx,
				cancel:                cancel,
				config:                &ParallelUploadConfig{MaxConcurrency: 4},
				firstErr:              tc.firstErr,
				finalComposeSucceeded: tc.finalComposeSucceeded,
				partMap:               make(map[int]*ObjectHandle),
				intermediateMap:       make(map[string]*ObjectHandle),
			}

			state.deleteFn = func(ctx context.Context, h *ObjectHandle) error {
				mu.Lock()
				deleteCalls++
				deleted = append(deleted, h.object)
				mu.Unlock()

				// Simulate failure based on the object's dummy name.
				if tc.notExistFor[h.object] {
					return fmt.Errorf("mock: %w", ErrObjectNotExist)
				}
				if shouldFail, ok := tc.failDeletesFor[h.object]; ok && shouldFail {
					return errors.New("mock delete error")
				}
				return nil
			}

			// Populate state with dummy object handles.
			// The pointers can be simple because our mock deleteFn doesn't use them.
			for i := 0; i < tc.partsToCreate; i++ {
				state.partMap[i] = &ObjectHandle{object: fmt.Sprintf("part-%d", i)}
			}
			for i := 0; i < tc.interimsToCreate; i++ {
				name := fmt.Sprintf("interim-%d", i)
				state.intermediateMap[name] = &ObjectHandle{object: name}
			}
			for i := 0; i < tc.failedPartsToCreate; i++ {
				state.failedParts = append(state.failedParts, &ObjectHandle{object: fmt.Sprintf("failed-%d", i)})
			}

			// Capture cleanup logs.
			var logBuf bytes.Buffer
			log.SetOutput(&logBuf)
			defer log.SetOutput(os.Stderr)

			// Execute.
			state.doCleanup()

			// Assertions.
			if deleteCalls != tc.expectDeleteCalls {
				t.Errorf("Expected %d delete calls, but got %d", tc.expectDeleteCalls, deleteCalls)
			}
			if len(tc.expectDeleted) > 0 {
				slices.Sort(deleted)
				if diff := cmp.Diff(tc.expectDeleted, deleted); diff != "" {
					t.Errorf("doCleanup() deleted objects mismatch (-want +got):\n%s", diff)
				}
			}
			logs := logBuf.String()
			if got := strings.Count(logs, "failed to delete temporary part"); got != len(tc.expectLogged) {
				t.Errorf("got %d logged delete failures, want %d; logs:\n%s", got, len(tc.expectLogged), logs)
			}
			for _, name := range tc.expectLogged {
				if !strings.Contains(logs, fmt.Sprintf("%q", name)) {
					t.Errorf("expected delete failure for %q to be logged; logs:\n%s", name, logs)
				}
			}
		})
	}
}

func TestPCUState_Close(t *testing.T) {
	tests := []struct {
		name string
		// workerErr is set as firstErr before close, simulating a failed part upload.
		workerErr error
		// composeErr is returned by composeParts.
		composeErr error
		// finalComposeSucceeded simulates the final compose succeeding before
		// composeParts returns (e.g. a CRC32C mismatch detected afterwards).
		finalComposeSucceeded bool
		hasFailedParts        bool
		expectCompose         bool
		expectError           bool
		expectCleanup         bool
	}{
		{
			name:                  "Successful Upload",
			finalComposeSucceeded: true,
			expectCompose:         true,
		},
		{
			name:                  "successful_upload_with_failed_part_attempts",
			finalComposeSucceeded: true,
			hasFailedParts:        true,
			expectCompose:         true,
			expectCleanup:         true,
		},
		{
			name:          "Worker Error - Aborts Compose",
			workerErr:     fmt.Errorf("upload failed"),
			expectError:   true,
			expectCleanup: true,
		},
		{
			name:          "Compose Error",
			composeErr:    fmt.Errorf("compose failed"),
			expectCompose: true,
			expectError:   true,
			expectCleanup: true,
		},
		{
			// setError ignores context.Canceled, so firstErr stays nil; cleanup
			// must still run or the uploaded parts leak.
			name:          "Context Canceled During Compose",
			composeErr:    context.Canceled,
			expectCompose: true,
			expectError:   true,
			expectCleanup: true,
		},
		{
			name:          "Wrapped Context Canceled During Compose",
			composeErr:    fmt.Errorf("Post \"https://storage.googleapis.com\": %w", context.Canceled),
			expectCompose: true,
			expectError:   true,
			expectCleanup: true,
		},
		{
			// Sources were already deleted by the final compose.
			name:                  "Error After Final Compose Succeeded",
			composeErr:            fmt.Errorf("crc32c mismatch"),
			finalComposeSucceeded: true,
			expectCompose:         true,
			expectError:           true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			composeCalled := false
			cleanupCh := make(chan struct{}, 1)
			ctx := context.Background()
			objName := "test-object"

			state := &pcuState{
				ctx:      ctx,
				cancel:   func() {},
				started:  true,
				uploadCh: make(chan uploadTask, 10),
				resultCh: make(chan uploadResult, 10),
				partMap:  map[int]*ObjectHandle{1: {object: "tmp1"}, 2: {object: "tmp2"}},
				w: &Writer{
					ctx: ctx,
					ObjectAttrs: ObjectAttrs{
						Name: objName,
					},
					o: &ObjectHandle{
						bucket: "b",
						object: objName,
						c:      &Client{},
					},
				},
				composePartsFn: func(s *pcuState) error {
					composeCalled = true
					if tc.finalComposeSucceeded {
						s.mu.Lock()
						s.finalComposeSucceeded = true
						s.mu.Unlock()
					}
					return tc.composeErr
				},
				doCleanupFn: func(s *pcuState) {
					cleanupCh <- struct{}{}
				},
			}
			if tc.workerErr != nil {
				state.firstErr = tc.workerErr
			}
			if tc.hasFailedParts {
				state.failedParts = []*ObjectHandle{{object: "failed-attempt"}}
			}

			err := state.close()

			if (err != nil) != tc.expectError {
				t.Errorf("expectError %v, got err: %v", tc.expectError, err)
			}
			if composeCalled != tc.expectCompose {
				t.Errorf("expectCompose %v, but composeCalled was %v", tc.expectCompose, composeCalled)
			}

			// Cleanup runs in the background.
			if tc.expectCleanup {
				select {
				case <-cleanupCh:
				case <-time.After(time.Second):
					t.Errorf("cleanup was not executed; temporary parts would leak")
				}
			} else {
				select {
				case <-cleanupCh:
					t.Errorf("cleanup executed unexpectedly")
				case <-time.After(50 * time.Millisecond):
				}
			}
		})
	}
}

type pcuRecordedPartWrite struct {
	name              string
	kmsKey            string
	csekKeyBytes      []byte
	acl               []*storagepb.ObjectAccessControl
	predefinedACL     string
	assignedGen       int64
	ifGenMatch        *int64
	payloadSize       int64
	payloadCRC        uint32
	idempotencyTokens []string
	apiClientHeaders  []string
	failed            bool
	// Wire shape of the stream, checked by the direct BidiWriteObject tests.
	maxChunk      int
	offsetsOK     bool
	appendable    bool
	chunkCRCs     int
	chunkCRCsOK   bool
	objectCRC     *uint32
	requestParams []string
	userProject   []string
}

// Sentinel partWriteErrs values: errFakeNoResource ends the stream cleanly
// without a resource, and errFakeWrongSize returns a resource with a wrong size.
var (
	errFakeNoResource = errors.New("fake: no resource")
	errFakeWrongSize  = errors.New("fake: wrong size")
)

type pcuFakeGRPCServer struct {
	storagepb.UnimplementedStorageServer

	mu                    sync.Mutex
	nextGen               int64
	partWrites            []pcuRecordedPartWrite
	composeReqs           []*storagepb.ComposeObjectRequest
	deleteReqs            []*storagepb.DeleteObjectRequest
	deleteUserProjects    []string
	wantDeletes           int
	deletesDone           chan struct{}
	failFirstIntermediate bool
	failFinalCompose      bool
	// partWriteErrs specifies per-stream errors to inject on BidiWriteObject
	// in arrival order (nil entries succeed). Once exhausted, partWriteAlwaysErr
	// applies if non-nil.
	partWriteErrs        []error
	partWriteAlwaysErr   error
	failPartBeforeFinish bool
}

func (s *pcuFakeGRPCServer) nextPartWriteErrLocked() error {
	if len(s.partWriteErrs) > 0 {
		err := s.partWriteErrs[0]
		s.partWriteErrs = s.partWriteErrs[1:]
		return err
	}
	return s.partWriteAlwaysErr
}

func (s *pcuFakeGRPCServer) BidiWriteObject(stream storagepb.Storage_BidiWriteObjectServer) error {
	var spec *storagepb.WriteObjectSpec
	var csek *storagepb.CommonObjectRequestParams
	var totalSize int64
	var crc uint32
	var maxChunk, chunkCRCs int
	offsetsOK, chunkCRCsOK := true, true
	var objectCRC *uint32

	md, _ := metadata.FromIncomingContext(stream.Context())
	idempotencyTokens := append([]string(nil), md.Get(idempotencyHeaderKey)...)
	apiClientHeaders := append([]string(nil), md.Get(xGoogHeaderKey)...)
	requestParams := append([]string(nil), md.Get("x-goog-request-params")...)
	userProject := append([]string(nil), md.Get("x-goog-user-project")...)

	s.mu.Lock()
	injectErr := s.nextPartWriteErrLocked()
	failEarly := s.failPartBeforeFinish
	s.mu.Unlock()

	recordPartWriteLocked := func(gen int64, failed bool) {
		var ifGenMatch *int64
		if spec != nil {
			ifGenMatch = spec.IfGenerationMatch
		}
		s.partWrites = append(s.partWrites, pcuRecordedPartWrite{
			name:              spec.GetResource().GetName(),
			kmsKey:            spec.GetResource().GetKmsKey(),
			csekKeyBytes:      append([]byte(nil), csek.GetEncryptionKeyBytes()...),
			acl:               spec.GetResource().GetAcl(),
			predefinedACL:     spec.GetPredefinedAcl(),
			assignedGen:       gen,
			ifGenMatch:        ifGenMatch,
			payloadSize:       totalSize,
			payloadCRC:        crc,
			idempotencyTokens: idempotencyTokens,
			apiClientHeaders:  apiClientHeaders,
			failed:            failed,
			maxChunk:          maxChunk,
			offsetsOK:         offsetsOK,
			appendable:        spec.GetAppendable(),
			chunkCRCs:         chunkCRCs,
			chunkCRCsOK:       chunkCRCsOK,
			objectCRC:         objectCRC,
			requestParams:     requestParams,
			userProject:       userProject,
		})
	}

	for {
		req, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if ws := req.GetWriteObjectSpec(); ws != nil {
			spec = ws
			csek = req.GetCommonObjectRequestParams()
		}
		if data := req.GetChecksummedData().GetContent(); len(data) > 0 {
			if req.GetWriteOffset() != totalSize {
				offsetsOK = false
			}
			maxChunk = max(maxChunk, len(data))
			if c := req.GetChecksummedData().Crc32C; c != nil {
				chunkCRCs++
				chunkCRCsOK = chunkCRCsOK && *c == crc32.Checksum(data, crc32cTable)
			}
			totalSize += int64(len(data))
			crc = crc32.Update(crc, crc32cTable, data)
		}
		if oc := req.GetObjectChecksums(); oc != nil && oc.Crc32C != nil {
			objectCRC = oc.Crc32C
		}

		if injectErr != nil && failEarly {
			s.mu.Lock()
			recordPartWriteLocked(0, true)
			s.mu.Unlock()
			return injectErr
		}

		if req.GetFinishWrite() {
			if spec == nil {
				return status.Error(codes.InvalidArgument, "missing WriteObjectSpec")
			}
			s.mu.Lock()
			if errors.Is(injectErr, errFakeNoResource) {
				recordPartWriteLocked(0, true)
				s.mu.Unlock()
				return nil
			}
			size := totalSize
			failed := false
			if errors.Is(injectErr, errFakeWrongSize) {
				size, failed = totalSize+1, true
			} else if injectErr != nil {
				recordPartWriteLocked(0, true)
				s.mu.Unlock()
				return injectErr
			}
			s.nextGen++
			gen := s.nextGen
			recordPartWriteLocked(gen, failed)
			s.mu.Unlock()

			return stream.Send(&storagepb.BidiWriteObjectResponse{
				WriteStatus: &storagepb.BidiWriteObjectResponse_Resource{
					Resource: &storagepb.Object{
						Bucket:     spec.GetResource().GetBucket(),
						Name:       spec.GetResource().GetName(),
						Size:       size,
						Generation: gen,
						KmsKey:     spec.GetResource().GetKmsKey(),
					},
				},
			})
		}
	}
}

func (s *pcuFakeGRPCServer) ComposeObject(ctx context.Context, req *storagepb.ComposeObjectRequest) (*storagepb.Object, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.composeReqs = append(s.composeReqs, req)
	if s.failFirstIntermediate && strings.HasPrefix(req.GetDestination().GetName(), tmpObjectPrefix) {
		s.failFirstIntermediate = false
		return nil, status.Error(codes.Unavailable, "simulated transient intermediate compose failure")
	}
	if s.failFinalCompose && !strings.HasPrefix(req.GetDestination().GetName(), tmpObjectPrefix) {
		return nil, status.Error(codes.Aborted, "simulated final compose failure")
	}

	s.nextGen++
	gen := s.nextGen
	return &storagepb.Object{
		Bucket:     req.GetDestination().GetBucket(),
		Name:       req.GetDestination().GetName(),
		Generation: gen,
		KmsKey:     req.GetKmsKey(),
	}, nil
}

func (s *pcuFakeGRPCServer) DeleteObject(ctx context.Context, req *storagepb.DeleteObjectRequest) (*emptypb.Empty, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deleteReqs = append(s.deleteReqs, req)
	md, _ := metadata.FromIncomingContext(ctx)
	s.deleteUserProjects = append(s.deleteUserProjects, strings.Join(md.Get("x-goog-user-project"), ","))
	if s.deletesDone != nil && len(s.deleteReqs) == s.wantDeletes {
		close(s.deletesDone)
	}
	return &emptypb.Empty{}, nil
}

func TestPCU_PartEncryptionAndGenerationPinning(t *testing.T) {
	csek := bytes.Repeat([]byte{0x42}, 32)
	const kmsKey = "projects/p/locations/us/keyRings/kr/cryptoKeys/k"

	tests := []struct {
		name       string
		csek       []byte
		kmsKeyName string
	}{
		{
			name: "no_key",
		},
		{
			name: "csek",
			csek: csek,
		},
		{
			name:       "cmek",
			kmsKeyName: kmsKey,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := &pcuFakeGRPCServer{nextGen: 1000}
			client := newBufconnGRPCClient(t, srv)

			obj := client.Bucket("my-bucket").Object("tenant-a/../../dest-obj")
			if len(tc.csek) > 0 {
				obj = obj.Key(tc.csek)
			}
			w := obj.NewWriter(t.Context())
			w.EnableParallelUpload = true
			w.ParallelUploadConfig = ParallelUploadConfig{PartSize: minPartSize, MaxConcurrency: 2}
			w.KMSKeyName = tc.kmsKeyName

			// Write 2 parts (8 MiB + 1 MiB) so both part upload and compose run.
			payload := make([]byte, minPartSize+(1<<20))
			if _, err := w.Write(payload); err != nil {
				t.Fatalf("Writer.Write() failed: %v", err)
			}
			if err := w.Close(); err != nil {
				t.Fatalf("Writer.Close() failed: %v", err)
			}

			srv.mu.Lock()
			defer srv.mu.Unlock()

			if len(srv.partWrites) != 2 {
				t.Fatalf("partWrites count = %d, want 2", len(srv.partWrites))
			}
			wantGenByName := make(map[string]int64, len(srv.partWrites))
			for i, pw := range srv.partWrites {
				if !bytes.Equal(pw.csekKeyBytes, tc.csek) {
					t.Errorf("partWrites[%d] CSEK = %x, want %x", i, pw.csekKeyBytes, tc.csek)
				}
				if pw.kmsKey != tc.kmsKeyName {
					t.Errorf("partWrites[%d].kmsKey = %q, want %q", i, pw.kmsKey, tc.kmsKeyName)
				}
				wantGenByName[pw.name] = pw.assignedGen
			}

			if len(srv.composeReqs) != 1 {
				t.Fatalf("composeReqs count = %d, want 1", len(srv.composeReqs))
			}
			comp := srv.composeReqs[0]
			if comp.GetKmsKey() != tc.kmsKeyName {
				t.Errorf("ComposeObjectRequest.KmsKey = %q, want %q", comp.GetKmsKey(), tc.kmsKeyName)
			}
			if got := comp.GetCommonObjectRequestParams().GetEncryptionKeyBytes(); !bytes.Equal(got, tc.csek) {
				t.Errorf("ComposeObjectRequest CSEK = %x, want %x", got, tc.csek)
			}
			for _, src := range comp.GetSourceObjects() {
				wantGen, ok := wantGenByName[src.GetName()]
				if !ok {
					t.Errorf("compose source %q was never uploaded as a part", src.GetName())
				} else if src.GetGeneration() != wantGen {
					t.Errorf("compose source %q generation = %d, want %d", src.GetName(), src.GetGeneration(), wantGen)
				}
			}
		})
	}
}

func TestPCU_MultiLevelComposeEncryptionAndCleanupGenerations(t *testing.T) {
	csek := bytes.Repeat([]byte{0x24}, 32)
	const wantDeletes = 35 // 33 parts + 2 intermediates

	srv := &pcuFakeGRPCServer{
		nextGen:               5000,
		wantDeletes:           wantDeletes,
		deletesDone:           make(chan struct{}),
		failFirstIntermediate: true,
		failFinalCompose:      true,
	}
	client := newBufconnGRPCClient(t, srv)

	obj := client.Bucket("my-bucket").Object("multi-level-dest").Key(csek)
	w := obj.NewWriter(t.Context())
	w.EnableParallelUpload = true
	w.ParallelUploadConfig = ParallelUploadConfig{PartSize: minPartSize, MaxConcurrency: 4}

	// Write 33 parts (32*minPartSize + 1024 bytes) to trigger intermediate composition.
	chunk := make([]byte, minPartSize)
	for i := 0; i < 32; i++ {
		if _, err := w.Write(chunk); err != nil {
			t.Fatalf("Writer.Write(part %d) failed: %v", i+1, err)
		}
	}
	if _, err := w.Write(make([]byte, 1024)); err != nil {
		t.Fatalf("Writer.Write(tail) failed: %v", err)
	}
	if err := w.Close(); err == nil {
		t.Fatalf("Writer.Close() = nil, want simulated final compose error")
	}

	select {
	case <-srv.deletesDone:
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for cleanup deletes")
	}

	srv.mu.Lock()
	defer srv.mu.Unlock()

	if len(srv.composeReqs) != 4 { // 1 retried + 2 succeeded intermediates + 1 failed final
		t.Fatalf("composeReqs count = %d, want 4", len(srv.composeReqs))
	}
	for i, inter := range srv.composeReqs[:3] {
		if got := inter.GetCommonObjectRequestParams().GetEncryptionKeyBytes(); !bytes.Equal(got, csek) {
			t.Errorf("intermediate compose[%d] CSEK = %x, want %x", i, got, csek)
		}
		if inter.IfGenerationMatch == nil || inter.GetIfGenerationMatch() != 0 {
			t.Errorf("intermediate compose[%d] IfGenerationMatch = %v, want 0", i, inter.IfGenerationMatch)
		}
	}
	for i, src := range srv.composeReqs[3].GetSourceObjects() {
		if src.GetGeneration() == 0 {
			t.Errorf("final compose SourceObjects[%d] (%q) Generation = 0, want pinned intermediate generation", i, src.GetName())
		}
	}
	if len(srv.deleteReqs) != wantDeletes {
		t.Fatalf("deleteReqs count = %d, want %d", len(srv.deleteReqs), wantDeletes)
	}
	for i, del := range srv.deleteReqs {
		if del.GetGeneration() == 0 {
			t.Errorf("deleteReqs[%d] (%q) Generation = 0, want pinned generation", i, del.GetObject())
		}
	}
}

func TestPCU_PartAndIntermediateACLPropagation(t *testing.T) {
	wantACL := []ACLRule{{Entity: "user-alice@example.com", Role: RoleReader}}

	t.Run("parts_and_final_compose", func(t *testing.T) {
		tests := []struct {
			name          string
			acl           []ACLRule
			predefinedACL string
		}{
			{
				name:          "predefined_acl",
				predefinedACL: "private",
			},
			{
				name: "explicit_acl",
				acl:  wantACL,
			},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				srv := &pcuFakeGRPCServer{nextGen: 2000}
				client := newBufconnGRPCClient(t, srv)

				w := client.Bucket("my-bucket").Object("acl-dest").NewWriter(t.Context())
				w.EnableParallelUpload = true
				w.ParallelUploadConfig = ParallelUploadConfig{PartSize: minPartSize, MaxConcurrency: 2}
				w.ACL = tc.acl
				w.PredefinedACL = tc.predefinedACL

				if _, err := w.Write(make([]byte, minPartSize+(1<<20))); err != nil {
					t.Fatalf("Writer.Write() failed: %v", err)
				}
				if err := w.Close(); err != nil {
					t.Fatalf("Writer.Close() failed: %v", err)
				}

				srv.mu.Lock()
				defer srv.mu.Unlock()

				if len(srv.partWrites) != 2 {
					t.Fatalf("partWrites count = %d, want 2", len(srv.partWrites))
				}
				wantProtoACL := toProtoObjectACL(tc.acl)
				for i, pw := range srv.partWrites {
					if pw.predefinedACL != tc.predefinedACL {
						t.Errorf("partWrites[%d].predefinedACL = %q, want %q", i, pw.predefinedACL, tc.predefinedACL)
					}
					if diff := cmp.Diff(wantProtoACL, pw.acl, protocmp.Transform()); diff != "" {
						t.Errorf("partWrites[%d].acl mismatch (-want +got):\n%s", i, diff)
					}
				}

				if len(srv.composeReqs) != 1 {
					t.Fatalf("composeReqs count = %d, want 1", len(srv.composeReqs))
				}
				comp := srv.composeReqs[0]
				if comp.GetDestinationPredefinedAcl() != tc.predefinedACL {
					t.Errorf("ComposeObjectRequest.DestinationPredefinedAcl = %q, want %q", comp.GetDestinationPredefinedAcl(), tc.predefinedACL)
				}
				if diff := cmp.Diff(wantProtoACL, comp.GetDestination().GetAcl(), protocmp.Transform()); diff != "" {
					t.Errorf("ComposeObjectRequest.Destination.Acl mismatch (-want +got):\n%s", diff)
				}
			})
		}
	})

	t.Run("intermediate_compose", func(t *testing.T) {
		var mu sync.Mutex
		var captured []*Composer

		s := &pcuState{
			ctx: t.Context(),
			w: &Writer{
				o: &ObjectHandle{
					c:      &Client{},
					bucket: "my-bucket",
					object: "acl-multi-level",
				},
				ObjectAttrs: ObjectAttrs{
					ACL:           wantACL,
					PredefinedACL: "private",
				},
			},
			partMap:         make(map[int]*ObjectHandle, maxComposeComponents+1),
			intermediateMap: make(map[string]*ObjectHandle),
			composeFn: func(_ context.Context, c *Composer) (*ObjectAttrs, error) {
				mu.Lock()
				captured = append(captured, c)
				mu.Unlock()
				return &ObjectAttrs{Name: c.dst.object, Generation: 1}, nil
			},
		}
		for i := 1; i <= maxComposeComponents+1; i++ {
			s.partMap[i] = &ObjectHandle{bucket: "my-bucket", object: fmt.Sprintf("part-%d", i)}
		}

		if err := s.composeParts(); err != nil {
			t.Fatalf("composeParts() failed: %v", err)
		}
		if len(captured) != 3 { // 2 intermediate + 1 final
			t.Fatalf("compose calls = %d, want 3", len(captured))
		}
		for i, c := range captured {
			if c.PredefinedACL != "private" {
				t.Errorf("compose[%d] (%q) PredefinedACL = %q, want %q", i, c.dst.object, c.PredefinedACL, "private")
			}
			if diff := cmp.Diff(wantACL, c.ACL); diff != "" {
				t.Errorf("compose[%d] (%q) ACL mismatch (-want +got):\n%s", i, c.dst.object, diff)
			}
		}
	})
}

func TestPCU_PartUploadRetry(t *testing.T) {
	tests := []struct {
		name                 string
		payload              []byte
		maxConcurrency       int
		partWriteErrs        []error
		failPartBeforeFinish bool
		disableAutoChecksum  bool
		wantPartWrites       int
		wantWinningParts     int
	}{
		{
			name:             "transient_internal_on_tail_part",
			payload:          append(bytes.Repeat([]byte("a"), minPartSize), bytes.Repeat([]byte("b"), 2<<20)...),
			partWriteErrs:    []error{nil, status.Error(codes.Internal, "simulated transient internal error")},
			wantPartWrites:   3, // part 1 ok, part 2 attempt 1 failed, part 2 attempt 2 ok
			wantWinningParts: 2,
		},
		{
			name:                 "transient_internal_mid_write_full_part",
			payload:              bytes.Repeat([]byte("c"), minPartSize),
			partWriteErrs:        []error{status.Error(codes.Internal, "simulated mid-write internal error")},
			failPartBeforeFinish: true,
			wantPartWrites:       2, // part 1 attempt 1 failed mid-write, attempt 2 ok
			wantWinningParts:     1,
		},
		{
			name:             "concurrent_workers_retry",
			payload:          append(bytes.Repeat([]byte("d"), 2*minPartSize), bytes.Repeat([]byte("e"), 1<<20)...),
			maxConcurrency:   2,
			partWriteErrs:    []error{status.Error(codes.Internal, "transient 1"), status.Error(codes.Internal, "transient 2")},
			wantPartWrites:   5, // first two streams fail, then all 3 parts succeed
			wantWinningParts: 3,
		},
		{
			name:             "no_resource_retried",
			payload:          bytes.Repeat([]byte("f"), minPartSize),
			partWriteErrs:    []error{errFakeNoResource},
			wantPartWrites:   2, // stream ends without a resource, retry succeeds
			wantWinningParts: 1,
		},
		{
			name:                "disable_auto_checksum",
			payload:             bytes.Repeat([]byte("g"), minPartSize),
			partWriteErrs:       []error{status.Error(codes.Internal, "transient")},
			disableAutoChecksum: true,
			wantPartWrites:      2,
			wantWinningParts:    1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := &pcuFakeGRPCServer{
				nextGen:              3000,
				partWriteErrs:        append([]error(nil), tc.partWriteErrs...),
				failPartBeforeFinish: tc.failPartBeforeFinish,
			}
			cm, mr := newTestMetrics(t, false)
			_, streamInt := metricsInterceptors(cm)
			client := newBufconnGRPCClient(t, srv, option.WithGRPCDialOption(grpc.WithChainStreamInterceptor(streamInt)))
			client.tc = &metricsStorageClient{storageClient: client.tc, metrics: cm}

			// Default RetryIdempotent with no precondition on the final object:
			// temporary part uploads must still retry transient errors.
			obj := client.Bucket("my-bucket").UserProject("my-project").Object("retry-dest")
			w := newTestPCUWriter(t.Context(), obj)
			w.DisableAutoChecksum = tc.disableAutoChecksum
			if tc.maxConcurrency > 0 {
				w.ParallelUploadConfig.MaxConcurrency = tc.maxConcurrency
			}

			if _, err := w.Write(tc.payload); err != nil {
				t.Fatalf("Writer.Write() failed: %v", err)
			}

			waitCleanup := wrapPCUCleanup(t, w)

			if err := w.Close(); err != nil {
				t.Fatalf("Writer.Close() failed: %v", err)
			}

			waitCleanup()

			if defaultRetry.maxRetryDuration != 0 || defaultRetry.backoff != nil {
				t.Errorf("defaultRetry mutated: maxRetryDuration=%v, backoff=%v", defaultRetry.maxRetryDuration, defaultRetry.backoff)
			}

			// Each part records exactly one successful WriteObject operation and one
			// request body size, no matter how many attempts it took. Per-attempt
			// metrics come from the stream interceptor.
			wantFailed := tc.wantPartWrites - tc.wantWinningParts
			rpcErrs := 0
			for _, e := range tc.partWriteErrs {
				if e != nil && !errors.Is(e, errFakeNoResource) {
					rpcErrs++
				}
			}
			got := collectMetrics(t, mr)
			if diff := cmp.Diff(map[string]int64{"OK": int64(tc.wantWinningParts)}, writeObjectCounts(t, got, "gcp.storage.client.operations")); diff != "" {
				t.Errorf("WriteObject operations by error.type mismatch (-want +got):\n%s", diff)
			}
			sumCounts := func(m map[string]int64) (n int64) {
				for _, v := range m {
					n += v
				}
				return n
			}
			if n := sumCounts(writeObjectCounts(t, got, "gcp.storage.client.attempts")); n != int64(tc.wantPartWrites) {
				t.Errorf("WriteObject attempts = %d, want %d", n, tc.wantPartWrites)
			}
			if n := sumCounts(writeObjectCounts(t, got, "gcp.storage.client.errors")); n != int64(rpcErrs) {
				t.Errorf("WriteObject errors = %d, want %d", n, rpcErrs)
			}
			retries := writeObjectCounts(t, got, "gcp.storage.client.retries")
			if n := sumCounts(retries); n != int64(wantFailed) || retries["UNKNOWN"] != 0 {
				t.Errorf("WriteObject retries by error.type = %v, want %d total and none UNKNOWN", retries, wantFailed)
			}
			durations, ok := got["gcp.client.request.duration"].Data.(metricdata.Histogram[float64])
			if !ok {
				t.Fatalf("gcp.client.request.duration data = %T, want Histogram[float64]", got["gcp.client.request.duration"].Data)
			}
			for _, dp := range durations.DataPoints {
				if op, _ := dp.Attributes.Value(storageOperationAttr); op.AsString() == "WriteObject" {
					if m, _ := dp.Attributes.Value("rpc.method"); m.AsString() != "google.storage.v2.Storage/BidiWriteObject" {
						t.Errorf("WriteObject request.duration rpc.method = %q, want BidiWriteObject", m.AsString())
					}
				}
			}
			sizes, ok := got["gcp.storage.client.request.body.size"].Data.(metricdata.Histogram[int64])
			if !ok {
				t.Fatalf("request.body.size data = %T, want Histogram[int64]", got["gcp.storage.client.request.body.size"].Data)
			}
			var sizeCount uint64
			var sizeSum int64
			for _, dp := range sizes.DataPoints {
				if op, _ := dp.Attributes.Value(storageOperationAttr); op.AsString() == "WriteObject" {
					sizeCount += dp.Count
					sizeSum += dp.Sum
				}
			}
			if sizeCount != uint64(tc.wantWinningParts) || sizeSum != int64(len(tc.payload)) {
				t.Errorf("WriteObject request.body.size count/sum = %d/%d, want %d/%d", sizeCount, sizeSum, tc.wantWinningParts, len(tc.payload))
			}

			srv.mu.Lock()
			defer srv.mu.Unlock()

			if len(srv.partWrites) != tc.wantPartWrites {
				t.Fatalf("partWrites count = %d, want %d", len(srv.partWrites), tc.wantPartWrites)
			}

			seenNames := make(map[string]bool, len(srv.partWrites))
			// attemptsByToken collects gccl-attempt-count values per invocation ID.
			attemptsByToken := make(map[string][]int)
			var failedNames []string
			winning := make(map[string]pcuRecordedPartWrite)
			for i, pw := range srv.partWrites {
				if seenNames[pw.name] {
					t.Errorf("partWrites[%d].name = %q was reused across attempts, want fresh name per attempt", i, pw.name)
				}
				seenNames[pw.name] = true

				if pw.ifGenMatch == nil {
					t.Errorf("partWrites[%d].ifGenMatch = nil, want 0 (DoesNotExist)", i)
				} else if *pw.ifGenMatch != 0 {
					t.Errorf("partWrites[%d].ifGenMatch = %d, want 0 (DoesNotExist)", i, *pw.ifGenMatch)
				}
				// Exactly one invocation header per attempt, matching the idempotency
				// token (gapic may repeat the identical token value).
				if len(pw.apiClientHeaders) != 1 || len(pw.idempotencyTokens) == 0 {
					t.Fatalf("partWrites[%d] headers %s=%v %s=%v, want one invocation header and a token", i, xGoogHeaderKey, pw.apiClientHeaders, idempotencyHeaderKey, pw.idempotencyTokens)
				}
				for _, tok := range pw.idempotencyTokens[1:] {
					if tok != pw.idempotencyTokens[0] {
						t.Errorf("partWrites[%d] stacked distinct %s values %v, want one token", i, idempotencyHeaderKey, pw.idempotencyTokens)
					}
				}
				m := invocationHeaderRE.FindAllStringSubmatch(pw.apiClientHeaders[0], -1)
				if len(m) != 1 || m[0][1] != pw.idempotencyTokens[0] {
					t.Fatalf("partWrites[%d] %s = %q, want one invocation ID matching token %q", i, xGoogHeaderKey, pw.apiClientHeaders[0], pw.idempotencyTokens[0])
				}
				attempt, _ := strconv.Atoi(m[0][2])
				attemptsByToken[m[0][1]] = append(attemptsByToken[m[0][1]], attempt)

				// Wire shape of the direct BidiWriteObject stream.
				if pw.maxChunk > maxPerMessageWriteSize || !pw.offsetsOK || pw.appendable {
					t.Errorf("partWrites[%d] maxChunk=%d offsetsOK=%v appendable=%v, want <= %d, contiguous, false", i, pw.maxChunk, pw.offsetsOK, pw.appendable, maxPerMessageWriteSize)
				}
				if !strings.Contains(strings.Join(pw.requestParams, "&"), "bucket=projects/_/buckets/my-bucket") {
					t.Errorf("partWrites[%d] x-goog-request-params = %v, want bucket routing", i, pw.requestParams)
				}
				if !slices.Equal(pw.userProject, []string{"my-project"}) {
					t.Errorf("partWrites[%d] x-goog-user-project = %v, want [my-project]", i, pw.userProject)
				}
				if tc.disableAutoChecksum {
					if pw.chunkCRCs != 0 || pw.objectCRC != nil {
						t.Errorf("partWrites[%d] sent %d chunk CRCs and object CRC %v with DisableAutoChecksum, want none", i, pw.chunkCRCs, pw.objectCRC)
					}
				} else if !pw.chunkCRCsOK || pw.chunkCRCs == 0 {
					t.Errorf("partWrites[%d] chunk CRCs = %d (valid=%v), want all chunks checksummed", i, pw.chunkCRCs, pw.chunkCRCsOK)
				} else if !pw.failed && (pw.objectCRC == nil || *pw.objectCRC != pw.payloadCRC) {
					t.Errorf("partWrites[%d] object CRC = %v, want %#x", i, pw.objectCRC, pw.payloadCRC)
				}

				if pw.failed {
					failedNames = append(failedNames, pw.name)
				} else {
					winning[pw.name] = pw
				}
			}

			// Retries of a part share one invocation ID and count attempts 1..n.
			if len(attemptsByToken) != tc.wantWinningParts {
				t.Errorf("distinct invocation IDs = %d, want one per part (%d)", len(attemptsByToken), tc.wantWinningParts)
			}
			for tok, got := range attemptsByToken {
				slices.Sort(got)
				for j, a := range got {
					if a != j+1 {
						t.Errorf("invocation %q attempt counts = %v, want 1..%d", tok, got, len(got))
						break
					}
				}
			}

			if len(failedNames) != wantFailed {
				t.Fatalf("failed part writes = %d, want %d", len(failedNames), wantFailed)
			}
			if len(winning) != tc.wantWinningParts {
				t.Fatalf("winning part writes = %d, want %d", len(winning), tc.wantWinningParts)
			}

			if len(srv.composeReqs) != 1 {
				t.Fatalf("composeReqs count = %d, want 1", len(srv.composeReqs))
			}
			srcs := srv.composeReqs[0].GetSourceObjects()
			if len(srcs) != len(winning) {
				t.Fatalf("ComposeObject source count = %d, want %d", len(srcs), len(winning))
			}
			// Compose sources are in part order; verify each winning part resent its
			// full payload intact and is pinned to its generation.
			offset := 0
			for i, src := range srcs {
				pw, ok := winning[src.GetName()]
				if !ok {
					t.Fatalf("ComposeObject source[%d] = %q, not a winning part write", i, src.GetName())
				}
				if src.GetGeneration() != pw.assignedGen {
					t.Errorf("ComposeObject source[%d] generation = %d, want %d", i, src.GetGeneration(), pw.assignedGen)
				}
				end := min(offset+minPartSize, len(tc.payload))
				wantSlice := tc.payload[offset:end]
				wantCRC := crc32.Checksum(wantSlice, crc32cTable)
				if pw.payloadSize != int64(len(wantSlice)) || pw.payloadCRC != wantCRC {
					t.Errorf("part[%d] (%q) size/crc = (%d, %#x), want (%d, %#x)", i, pw.name, pw.payloadSize, pw.payloadCRC, len(wantSlice), wantCRC)
				}
				offset = end
			}

			var gotDeleted []string
			for _, d := range srv.deleteReqs {
				gotDeleted = append(gotDeleted, d.GetObject())
			}
			if diff := cmp.Diff(failedNames, gotDeleted, cmpopts.SortSlices(func(a, b string) bool { return a < b })); diff != "" {
				t.Errorf("cleanup deletes mismatch, want only failed part attempts (-want +got):\n%s", diff)
			}
			for i, up := range srv.deleteUserProjects {
				if up != "my-project" {
					t.Errorf("deleteReqs[%d] x-goog-user-project = %q, want my-project", i, up)
				}
			}
		})
	}
}

var invocationHeaderRE = regexp.MustCompile(`gccl-invocation-id/(\S+) gccl-attempt-count/(\d+)`)

// writeObjectCounts sums the int64 counter name for the WriteObject
// operation, keyed by error.type.
func writeObjectCounts(t *testing.T, got map[string]metricdata.Metrics, name string) map[string]int64 {
	t.Helper()
	counts := map[string]int64{}
	if got[name].Data == nil {
		return counts // Counters with no recordings are not exported.
	}
	sum, ok := got[name].Data.(metricdata.Sum[int64])
	if !ok {
		t.Fatalf("%s data = %T, want Sum[int64]", name, got[name].Data)
	}
	for _, dp := range sum.DataPoints {
		if op, _ := dp.Attributes.Value(storageOperationAttr); op.AsString() == "WriteObject" {
			errType, _ := dp.Attributes.Value("error.type")
			counts[errType.AsString()] += dp.Value
		}
	}
	return counts
}

func newTestPCUWriter(ctx context.Context, obj *ObjectHandle) *Writer {
	w := obj.NewWriter(ctx)
	w.EnableParallelUpload = true
	w.ParallelUploadConfig = ParallelUploadConfig{PartSize: minPartSize, MaxConcurrency: 1}
	return w
}

func wrapPCUCleanup(t *testing.T, w *Writer) func() {
	t.Helper()
	cleanupDone := make(chan struct{})
	origCleanup := w.pcu.doCleanupFn
	w.pcu.doCleanupFn = func(s *pcuState) {
		defer close(cleanupDone)
		origCleanup(s)
	}
	return func() {
		t.Helper()
		select {
		case <-cleanupDone:
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for background cleanup")
		}
	}
}

var cmpRetryConfigOpts = cmp.Options{
	cmp.AllowUnexported(retryConfig{}, gax.Backoff{}),
	cmpopts.IgnoreFields(retryConfig{}, "shouldRetry"),
}

func TestPCUState_PartRetryConfig(t *testing.T) {
	userBackoff := &gax.Backoff{Initial: 2 * time.Second, Max: 10 * time.Second, Multiplier: 3}
	tests := []struct {
		name               string
		retry              *retryConfig
		chunkRetryDeadline time.Duration
		wantMaxRetry       time.Duration
		wantBackoff        gax.Backoff
	}{
		{
			name:         "defaults",
			wantMaxRetry: defaultWriteChunkRetryDeadline,
			wantBackoff:  gax.Backoff{Initial: defaultWriteRetryInitialBackoff},
		},
		{
			name:               "negative_chunk_retry_deadline_disables_deadline",
			chunkRetryDeadline: -1,
			wantMaxRetry:       0,
			wantBackoff:        gax.Backoff{Initial: defaultWriteRetryInitialBackoff},
		},
		{
			name:               "chunk_retry_deadline_overrides_max_retry_duration",
			retry:              &retryConfig{maxRetryDuration: time.Nanosecond, backoff: userBackoff},
			chunkRetryDeadline: 5 * time.Second,
			wantMaxRetry:       5 * time.Second,
			wantBackoff:        *userBackoff,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := &pcuState{w: &Writer{
				o:                  &ObjectHandle{retry: tc.retry},
				ChunkRetryDeadline: tc.chunkRetryDeadline,
			}}
			got := s.partRetryConfig()
			if got.maxRetryDuration != tc.wantMaxRetry {
				t.Errorf("maxRetryDuration = %v, want %v", got.maxRetryDuration, tc.wantMaxRetry)
			}
			if diff := cmp.Diff(tc.wantBackoff, *got.backoff, cmpopts.IgnoreUnexported(gax.Backoff{})); diff != "" {
				t.Errorf("backoff mismatch (-want +got):\n%s", diff)
			}
			if tc.retry != nil && (got == tc.retry || got.backoff == tc.retry.backoff) {
				t.Errorf("partRetryConfig() aliased the handle's retry config")
			}
		})
	}
	if defaultRetry.maxRetryDuration != 0 || defaultRetry.backoff != nil {
		t.Errorf("defaultRetry mutated: maxRetryDuration=%v, backoff=%v", defaultRetry.maxRetryDuration, defaultRetry.backoff)
	}
}

func TestPCU_PartUploadRetryPolicy(t *testing.T) {
	fastBackoff := gax.Backoff{Initial: time.Millisecond, Max: 5 * time.Millisecond}

	tests := []struct {
		name               string
		clientRetryOpts    []RetryOption
		objRetryOpts       []RetryOption
		chunkRetryDeadline time.Duration
		partWriteErrs      []error
		partWriteAlwaysErr error
		wantErrCode        codes.Code
		wantErr            error
		wantAttempts       int
		wantDeletes        int
	}{
		{
			name:          "retry_never_on_object",
			objRetryOpts:  []RetryOption{WithPolicy(RetryNever)},
			partWriteErrs: []error{status.Error(codes.Internal, "transient")},
			wantErrCode:   codes.Internal,
			wantAttempts:  1,
			wantDeletes:   1,
		},
		{
			name:            "retry_never_on_client",
			clientRetryOpts: []RetryOption{WithPolicy(RetryNever)},
			partWriteErrs:   []error{status.Error(codes.Internal, "transient")},
			wantErrCode:     codes.Internal,
			wantAttempts:    1,
			wantDeletes:     1,
		},
		{
			name:               "max_attempts_honored_without_mutating_handle_retry",
			objRetryOpts:       []RetryOption{WithMaxAttempts(2), WithBackoff(fastBackoff)},
			partWriteAlwaysErr: status.Error(codes.Internal, "persistent"),
			wantErrCode:        codes.Internal,
			wantAttempts:       2,
			wantDeletes:        2,
		},
		{
			name: "custom_error_func_receives_unwrapped_error_and_retry_context",
			objRetryOpts: []RetryOption{
				WithErrorFuncWithContext(func(err error, rc *RetryContext) bool {
					_, isDirectStatus := err.(interface{ GRPCStatus() *status.Status })
					return isDirectStatus &&
						status.Code(err) == codes.Aborted &&
						rc != nil &&
						rc.Operation == "WriteObject" &&
						rc.Bucket == "my-bucket" &&
						rc.Object == "policy-dest" &&
						rc.Attempt == 1 &&
						rc.InvocationID != ""
				}),
				WithBackoff(fastBackoff),
			},
			partWriteErrs: []error{status.Error(codes.Aborted, "custom retryable")},
			wantAttempts:  2,
			wantDeletes:   1,
		},
		{
			name:          "max_retry_duration_ignored_in_favor_of_chunk_retry_deadline",
			objRetryOpts:  []RetryOption{WithMaxRetryDuration(time.Nanosecond), WithBackoff(fastBackoff)},
			partWriteErrs: []error{status.Error(codes.Internal, "transient")},
			wantAttempts:  2,
			wantDeletes:   1,
		},
		{
			name:               "negative_chunk_retry_deadline_disables_deadline",
			objRetryOpts:       []RetryOption{WithMaxRetryDuration(time.Nanosecond), WithBackoff(fastBackoff)},
			chunkRetryDeadline: -1,
			partWriteErrs:      []error{status.Error(codes.Internal, "transient")},
			wantAttempts:       2,
			wantDeletes:        1,
		},
		{
			name:          "failed_precondition_not_retried_and_not_deleted",
			objRetryOpts:  []RetryOption{WithBackoff(fastBackoff)},
			partWriteErrs: []error{status.Error(codes.FailedPrecondition, "precondition failed")},
			wantErrCode:   codes.FailedPrecondition,
			wantAttempts:  1,
			wantDeletes:   0,
		},
		{
			name:          "permission_denied_not_retried_and_not_deleted",
			objRetryOpts:  []RetryOption{WithBackoff(fastBackoff)},
			partWriteErrs: []error{status.Error(codes.PermissionDenied, "access denied")},
			wantErrCode:   codes.PermissionDenied,
			wantAttempts:  1,
			wantDeletes:   0,
		},
		{
			// A server-sent CANCELLED with a live upload context must fail the
			// upload instead of being dropped as context.Canceled.
			name:          "server_canceled_with_active_context",
			objRetryOpts:  []RetryOption{WithBackoff(fastBackoff)},
			partWriteErrs: []error{status.Error(codes.Canceled, "server cancelled")},
			wantErrCode:   codes.Canceled,
			wantAttempts:  1,
			wantDeletes:   1,
		},
		{
			name:          "size_mismatch_not_retried",
			objRetryOpts:  []RetryOption{WithBackoff(fastBackoff)},
			partWriteErrs: []error{errFakeWrongSize},
			wantErr:       errFinalizedSizeMismatch,
			wantAttempts:  1,
			wantDeletes:   1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := &pcuFakeGRPCServer{
				nextGen:            4000,
				partWriteErrs:      append([]error(nil), tc.partWriteErrs...),
				partWriteAlwaysErr: tc.partWriteAlwaysErr,
			}
			client := newBufconnGRPCClient(t, srv)
			if len(tc.clientRetryOpts) > 0 {
				client.SetRetry(tc.clientRetryOpts...)
			}

			obj := client.Bucket("my-bucket").Object("policy-dest")
			if len(tc.objRetryOpts) > 0 {
				obj = obj.Retryer(tc.objRetryOpts...)
			}

			wantObjRetry := obj.retry.clone()
			wantClientRetry := client.retry.clone()

			w := newTestPCUWriter(t.Context(), obj)
			w.ChunkRetryDeadline = tc.chunkRetryDeadline

			if _, err := w.Write(bytes.Repeat([]byte("z"), 1024)); err != nil {
				t.Fatalf("Writer.Write() failed: %v", err)
			}

			// Every test case either fails or retries a failed part attempt, so
			// close() always invokes doCleanupFn; wait on it deterministically
			// before inspecting deleteReqs or tearing down the client.
			waitCleanup := wrapPCUCleanup(t, w)

			err := w.Close()

			switch {
			case tc.wantErr != nil:
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("Writer.Close() = %v, want errors.Is(%v)", err, tc.wantErr)
				}
			case tc.wantErrCode == codes.OK:
				if err != nil {
					t.Fatalf("Writer.Close() = %v, want nil", err)
				}
			default:
				if gotCode := status.Code(err); gotCode != tc.wantErrCode {
					t.Fatalf("status.Code(Writer.Close()) = %v (err=%v), want %v", gotCode, err, tc.wantErrCode)
				}
			}

			waitCleanup()

			srv.mu.Lock()
			gotAttempts := len(srv.partWrites)
			gotDeletes := len(srv.deleteReqs)
			gotComposes := len(srv.composeReqs)
			srv.mu.Unlock()

			if err != nil && gotComposes != 0 {
				t.Errorf("composeReqs = %d after failed upload, want 0", gotComposes)
			}

			if gotAttempts != tc.wantAttempts {
				t.Errorf("part upload attempts = %d, want %d", gotAttempts, tc.wantAttempts)
			}
			if gotDeletes != tc.wantDeletes {
				t.Errorf("cleanup deletes = %d, want %d", gotDeletes, tc.wantDeletes)
			}
			if diff := cmp.Diff(wantObjRetry, obj.retry, cmpRetryConfigOpts); diff != "" {
				t.Errorf("obj.retry mutated (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(wantClientRetry, client.retry, cmpRetryConfigOpts); diff != "" {
				t.Errorf("client.retry mutated (-want +got):\n%s", diff)
			}
		})
	}
}

func TestPCU_PartUploadChunkRetryDeadline(t *testing.T) {
	srv := &pcuFakeGRPCServer{
		nextGen:            4100,
		partWriteAlwaysErr: status.Error(codes.Internal, "persistent"),
	}
	client := newBufconnGRPCClient(t, srv)
	obj := client.Bucket("my-bucket").Object("deadline-dest").Retryer(
		WithBackoff(gax.Backoff{Initial: time.Millisecond, Max: 5 * time.Millisecond}),
	)
	wantObjRetry := obj.retry.clone()

	w := newTestPCUWriter(t.Context(), obj)
	w.ChunkRetryDeadline = 200 * time.Millisecond

	if _, err := w.Write(bytes.Repeat([]byte("z"), 1024)); err != nil {
		t.Fatalf("Writer.Write() failed: %v", err)
	}

	waitCleanup := wrapPCUCleanup(t, w)

	err := w.Close()
	if gotCode := status.Code(err); gotCode != codes.Internal {
		t.Fatalf("status.Code(Writer.Close()) = %v (err=%v), want %v", gotCode, err, codes.Internal)
	}
	if err == nil || !strings.Contains(err.Error(), "retry deadline") {
		t.Errorf("Writer.Close() error = %v, want substring %q", err, "retry deadline")
	}

	waitCleanup()

	srv.mu.Lock()
	gotAttempts := len(srv.partWrites)
	gotDeletes := len(srv.deleteReqs)
	srv.mu.Unlock()

	if gotAttempts < 2 {
		t.Errorf("part upload attempts = %d, want >= 2", gotAttempts)
	}
	if gotDeletes != gotAttempts {
		t.Errorf("cleanup deletes = %d, want %d", gotDeletes, gotAttempts)
	}
	if diff := cmp.Diff(wantObjRetry, obj.retry, cmpRetryConfigOpts); diff != "" {
		t.Errorf("obj.retry mutated (-want +got):\n%s", diff)
	}
}

func TestPCU_PartUploadRetryContextCanceledDuringBackoff(t *testing.T) {
	srv := &pcuFakeGRPCServer{
		nextGen:            4200,
		partWriteErrs:      []error{nil},
		partWriteAlwaysErr: status.Error(codes.Internal, "transient"),
	}
	client := newBufconnGRPCClient(t, srv)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var cancelOnce sync.Once
	obj := client.Bucket("my-bucket").Object("cancel-backoff-dest").Retryer(
		WithBackoff(gax.Backoff{Initial: 24 * time.Hour, Max: 24 * time.Hour}),
		WithErrorFunc(func(err error) bool {
			// Cancel once run() is sleeping in retry backoff.
			cancelOnce.Do(func() { time.AfterFunc(20*time.Millisecond, cancel) })
			return ShouldRetry(err)
		}),
	)

	w := newTestPCUWriter(ctx, obj)
	w.ChunkRetryDeadline = -1

	// Two parts: part 1 succeeds, so close() can't pass via the empty-partMap
	// fallback; part 2 fails and sleeps in backoff until ctx is canceled.
	if _, err := w.Write(make([]byte, minPartSize+1024)); err != nil {
		t.Fatalf("Writer.Write() failed: %v", err)
	}

	waitCleanup := wrapPCUCleanup(t, w)

	closeErr := make(chan error, 1)
	go func() { closeErr <- w.Close() }()
	select {
	case err := <-closeErr:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Writer.Close() = %v, want errors.Is(context.Canceled)", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Writer.Close() did not return within 5s of cancellation")
	}

	waitCleanup()

	srv.mu.Lock()
	defer srv.mu.Unlock()
	if len(srv.partWrites) != 2 {
		t.Fatalf("partWrites count = %d, want 2", len(srv.partWrites))
	}
	if len(srv.composeReqs) != 0 {
		t.Errorf("composeReqs count = %d, want 0 after cancellation", len(srv.composeReqs))
	}
	// Both the uploaded part 1 and the failed part 2 attempt are cleaned up.
	var gotDeleted, wantDeleted []string
	for _, d := range srv.deleteReqs {
		gotDeleted = append(gotDeleted, d.GetObject())
	}
	for _, pw := range srv.partWrites {
		wantDeleted = append(wantDeleted, pw.name)
	}
	if diff := cmp.Diff(wantDeleted, gotDeleted, cmpopts.SortSlices(func(a, b string) bool { return a < b })); diff != "" {
		t.Errorf("cleanup deletes mismatch (-want +got):\n%s", diff)
	}
}

func TestPCUState_UploadPartPreCanceledSkipsCleanup(t *testing.T) {
	srv := &pcuFakeGRPCServer{nextGen: 4300}
	client := newBufconnGRPCClient(t, srv)

	pCtx, cancel := context.WithCancel(t.Context())
	cancel()

	w := client.Bucket("my-bucket").Object("precanceled-dest").NewWriter(pCtx)
	s := &pcuState{
		ctx:             pCtx,
		cancel:          cancel,
		w:               w,
		config:          &ParallelUploadConfig{PartSize: minPartSize, MaxConcurrency: 1},
		partMap:         make(map[int]*ObjectHandle),
		intermediateMap: make(map[string]*ObjectHandle),
		deleteFn: func(ctx context.Context, h *ObjectHandle) error {
			return h.Delete(ctx)
		},
	}

	_, _, err := s.uploadPart(uploadTask{
		partNumber: 1,
		buffer:     make([]byte, 1024),
		size:       1024,
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("uploadPart() = %v, want errors.Is(context.Canceled)", err)
	}

	s.doCleanup()

	if len(s.failedParts) != 0 {
		t.Errorf("failedParts count = %d, want 0", len(s.failedParts))
	}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if len(srv.partWrites) != 0 {
		t.Errorf("partWrites count = %d, want 0", len(srv.partWrites))
	}
	if len(srv.deleteReqs) != 0 {
		t.Errorf("deleteReqs count = %d, want 0", len(srv.deleteReqs))
	}
}

func TestPCUState_CanceledWriteDoesNotReuseBuffer(t *testing.T) {
	// Run multiple iterations so Go's pseudo-random select hits both
	// <-s.ctx.Done() and <-s.bufferCh when both are ready, covering both the
	// non-blocking (pool-not-full) and blocking (pool-full) select paths.
	const iterations = 50
	for _, tc := range []struct {
		name           string
		bufferPoolSize int
	}{
		{name: "pool_has_capacity", bufferPoolSize: 2},
		{name: "pool_exhausted", bufferPoolSize: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for i := 0; i < iterations; i++ {
				ctx, cancel := context.WithCancel(t.Context())
				partBuf := bytes.Repeat([]byte("a"), 16)
				s := &pcuState{
					ctx:           ctx,
					cancel:        cancel,
					started:       true,
					config:        &ParallelUploadConfig{PartSize: 16, MaxConcurrency: 1},
					settings:      &pcuSettings{bufferPoolSize: tc.bufferPoolSize},
					currentBuffer: partBuf,
					buffersAlloc:  1,
					bufferCh:      make(chan []byte, tc.bufferPoolSize),
					uploadCh:      make(chan uploadTask),
					resultCh:      make(chan uploadResult, 1),
				}

				done := make(chan struct{})
				go func() {
					defer close(done)
					task := <-s.uploadCh
					// Cancel before returning the buffer, matching worker cleanup.
					cancel()
					s.bufferCh <- task.buffer
				}()

				// Write 2 parts ("b" then "c"): part 1 flushes partBuf, so part 2
				// enters buffer acquisition after ctx is alive at write() entry.
				payload := append(bytes.Repeat([]byte("b"), 16), bytes.Repeat([]byte("c"), 16)...)
				_, err := s.write(payload)
				<-done

				if !errors.Is(err, context.Canceled) {
					t.Fatalf("iter %d: write() = %v, want errors.Is(context.Canceled)", i, err)
				}
				if s.currentBuffer != nil && &s.currentBuffer[0] == &partBuf[0] {
					t.Fatalf("iter %d: currentBuffer reused partBuf after cancellation", i)
				}
				if !bytes.Equal(partBuf, bytes.Repeat([]byte("b"), 16)) {
					t.Fatalf("iter %d: partBuf overwritten by second part after cancellation", i)
				}
			}
		})
	}
}
