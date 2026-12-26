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
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	gapic "cloud.google.com/go/storage/internal/apiv2"
	"cloud.google.com/go/storage/internal/apiv2/storagepb"
	gax "github.com/googleapis/gax-go/v2"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"google.golang.org/api/option"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestGetObjectChecksums(t *testing.T) {
	tests := []struct {
		name                string
		fullObjectChecksum  func() *uint32
		finishWrite         bool
		sendCRC32C          bool
		disableAutoChecksum bool
		attrs               *ObjectAttrs
		append              bool
		want                *storagepb.ObjectChecksums
	}{
		{
			name:        "finishWrite is false",
			finishWrite: false,
			want:        nil,
		},
		{
			name:        "objectAttrs is nil",
			finishWrite: true,
			want:        nil,
		},
		{
			name:        "sendCRC32C is true, attrs have CRC32C",
			finishWrite: true,
			sendCRC32C:  true,
			attrs:       &ObjectAttrs{CRC32C: 123},
			want: &storagepb.ObjectChecksums{
				Crc32C: proto.Uint32(123),
			},
		},
		{
			name:                "disableCRC32C is true and sendCRC32C is true",
			finishWrite:         true,
			sendCRC32C:          true,
			disableAutoChecksum: true,
			attrs:               &ObjectAttrs{CRC32C: 123},
			want: &storagepb.ObjectChecksums{
				Crc32C: proto.Uint32(123),
			},
		},
		{
			name:        "sendCRC32C is true",
			finishWrite: true,
			sendCRC32C:  true,
			attrs:       &ObjectAttrs{CRC32C: 123},
			want: &storagepb.ObjectChecksums{
				Crc32C: proto.Uint32(123),
			},
		},
		{
			name:        "MD5 is provided",
			finishWrite: true,
			attrs:       &ObjectAttrs{MD5: []byte{1, 5, 0}},
			want: &storagepb.ObjectChecksums{
				Md5Hash: []byte{1, 5, 0},
			},
		},
		{
			name:                "disableCRC32C is true and sendCRC32C is false",
			finishWrite:         true,
			sendCRC32C:          false,
			disableAutoChecksum: true,
			want:                nil,
		},
		{
			name:                "CRC32C enabled, no user-provided checksum",
			fullObjectChecksum:  func() *uint32 { return proto.Uint32(456) },
			finishWrite:         true,
			sendCRC32C:          false,
			disableAutoChecksum: false,
			attrs:               &ObjectAttrs{},
			want: &storagepb.ObjectChecksums{
				Crc32C: proto.Uint32(456),
			},
		},
		{
			name:                "CRC32C enabled, but callback returns nil (missing initial checksum)",
			fullObjectChecksum:  func() *uint32 { return nil },
			finishWrite:         true,
			sendCRC32C:          false,
			disableAutoChecksum: false,
			attrs:               &ObjectAttrs{},
			want:                nil,
		},
		{
			name:                "Append operation without final user-provided CRC32C (callback returns nil)",
			fullObjectChecksum:  func() *uint32 { return nil },
			finishWrite:         true,
			append:              true,
			sendCRC32C:          false,
			disableAutoChecksum: false,
			attrs:               &ObjectAttrs{},
			want:                nil,
		},
		{
			name:                "Append operation with final CRC32C and initial CRC32C",
			fullObjectChecksum:  func() *uint32 { return proto.Uint32(123) },
			finishWrite:         true,
			append:              true,
			sendCRC32C:          false,
			disableAutoChecksum: false,
			attrs:               &ObjectAttrs{CRC32C: 456},
			want: &storagepb.ObjectChecksums{
				Crc32C: proto.Uint32(123),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := getObjectChecksums(&getObjectChecksumsParams{
				disableAutoChecksum: tt.disableAutoChecksum,
				sendCRC32C:          tt.sendCRC32C,
				objectAttrs:         tt.attrs,
				fullObjectChecksum:  tt.fullObjectChecksum,
				finishWrite:         tt.finishWrite,
				append:              tt.append,
			})
			if !proto.Equal(got, tt.want) {
				t.Errorf("getObjectChecksums() = %v, want %v", got, tt.want)
			}
		})
	}
}
func TestGRPCWriter_MemoryAllocationPaths(t *testing.T) {
	tests := []struct {
		name         string
		chunkSize    int
		dataSize     int
		forceOneShot bool
		wantZeroCopy bool
	}{
		{
			name:         "OneShot_ZeroCopy_1MB",
			chunkSize:    0,
			dataSize:     1 * 1024 * 1024, // 1 MiB
			forceOneShot: true,
			wantZeroCopy: true,
		},
		{
			name:         "OneShot_ZeroCopy_10MB",
			chunkSize:    0,
			dataSize:     10 * 1024 * 1024, // 10 MiB
			forceOneShot: true,
			wantZeroCopy: true,
		},
		{
			name:         "Resumable_Buffering",
			chunkSize:    2 * 1024 * 1024, // 2 MiB
			dataSize:     1 * 1024 * 1024, // 1 MiB
			forceOneShot: false,
			wantZeroCopy: false,
		},
		{
			name:         "Resumable_ZeroCopy",
			chunkSize:    1 * 1024 * 1024, // 1 MiB
			dataSize:     2 * 1024 * 1024, // 2 MiB
			forceOneShot: false,
			wantZeroCopy: true,
		},
		{
			name:         "Resumable_Hybrid",
			chunkSize:    2 * 1024 * 1024, // 2 MiB
			dataSize:     3 * 1024 * 1024, // 3 MiB
			forceOneShot: false,
			wantZeroCopy: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data := make([]byte, tt.dataSize)
			data[0] = 1
			data[tt.dataSize-1] = 2
			chunkSize := gRPCChunkSize(tt.chunkSize)
			mockSender := &mockSender{}
			w := &gRPCWriter{
				buf:           nil, // Allocated lazily on first buffered write.
				chunkSize:     chunkSize,
				forceOneShot:  tt.forceOneShot,
				writeQuantum:  maxPerMessageWriteSize,
				preRunCtx:     context.Background(),
				sendableUnits: 10,
				writesChan:    make(chan gRPCWriterCommand, 1),
				donec:         make(chan struct{}),
				streamSender:  mockSender,
				settings:      &settings{},
			}
			w.progress = func(int64) {}
			w.setObj = func(*ObjectAttrs) {}
			w.setSize = func(int64) {}

			go func() {
				w.writeLoop(context.Background())
				close(w.donec)
			}()

			if _, err := w.Write(data); err != nil {
				t.Fatalf("Write failed: %v", err)
			}
			if err := w.Close(); err != nil {
				t.Fatalf("Close failed: %v", err)
			}
			mockSender.wg.Wait()

			mockSender.mu.Lock()
			defer mockSender.mu.Unlock()

			reqs := filterDataRequests(mockSender.requests)
			if len(reqs) == 0 {
				t.Fatalf("Expected at least 1 data request, got 0")
			}

			// Verify memory address logic:
			// The last byte of the last request buffer should match the last byte of the input data for zero-copy.
			// For buffering/copying, the pointers must differ.
			idx := len(reqs) - 1
			bufIdx := len(reqs[idx].buf) - 1
			isZeroCopy := &reqs[idx].buf[bufIdx] == &data[tt.dataSize-1]
			if isZeroCopy != tt.wantZeroCopy {
				if tt.wantZeroCopy && tt.forceOneShot {
					t.Errorf("One-shot upload bypassed zero-copy path; data was unexpectedly copied")
				} else if !tt.wantZeroCopy && !tt.forceOneShot {
					t.Errorf("Resumable upload bypassed buffering path; data was unexpectedly zero-copied")
				} else if tt.wantZeroCopy && !tt.forceOneShot {
					t.Errorf("Resumable upload bypassed zero-copy path; data was unexpectedly copied")
				}
			}
		})
	}
}

type mockSender struct {
	mu               sync.Mutex
	requests         []gRPCBidiWriteRequest
	errResult        error
	wg               sync.WaitGroup // Waits for all async operations to complete.
	failOnData       bool
	respondToAllData bool
}

func (m *mockSender) connect(ctx context.Context, cs gRPCBufSenderChans, opts ...gax.CallOption) {
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()

		// Track active flush goroutines to prevent closing the channel prematurely.
		var completionWg sync.WaitGroup

		defer func() {
			completionWg.Wait()
			close(cs.completions)
		}()

		for req := range cs.requests {
			m.mu.Lock()
			m.requests = append(m.requests, req)
			failOnData := m.failOnData
			respondToAllData := m.respondToAllData
			m.mu.Unlock()

			if req.requestAck {
				select {
				case cs.requestAcks <- struct{}{}:
				case <-ctx.Done():
					return
				}
			}

			if failOnData && (req.flush || len(req.buf) > 0) {
				return
			}

			if req.flush || respondToAllData {
				completionWg.Add(1)
				// Send completions asynchronously to avoid blocking the request loop.
				go func(c gRPCBidiWriteCompletion) {
					defer completionWg.Done()
					select {
					case cs.completions <- c:
					case <-ctx.Done():
					}
				}(ackFor(req))
			}
		}
	}()
}

func (m *mockSender) err() error             { return m.errResult }
func (m *mockSender) canResumeSession() bool { return false }

// ackFor returns the completion GCS sends for request r, which includes the
// object once a finalizing write is persisted.
func ackFor(r gRPCBidiWriteRequest) gRPCBidiWriteCompletion {
	c := gRPCBidiWriteCompletion{flushOffset: r.offset + int64(len(r.buf))}
	if r.finishWrite {
		c.resource = &storagepb.Object{Size: c.flushOffset}
	}
	return c
}

// filterDataRequests returns only requests containing data, ignoring protocol overhead.
func filterDataRequests(reqs []gRPCBidiWriteRequest) []gRPCBidiWriteRequest {
	var dataReqs []gRPCBidiWriteRequest
	for _, r := range reqs {
		if len(r.buf) > 0 {
			dataReqs = append(dataReqs, r)
		}
	}
	return dataReqs
}

// Test the logic correctly handles the combination of io.EOF
// from Recv (recvErr) and a generic error from Send (sendErr).
func TestGRPCWriterErrorHandling(t *testing.T) {
	// As this is deeply embedded in the unexported types, we verify the logic
	// by simulating the exact error assignment sequence.
	tests := []struct {
		name      string
		recvErr   error
		sendErr   error
		wantError error
	}{
		{
			name:      "recvErr is io.EOF, sendErr is nil",
			recvErr:   io.EOF,
			sendErr:   nil,
			wantError: nil,
		},
		{
			name:      "recvErr is io.EOF, sendErr is an error",
			recvErr:   io.EOF,
			sendErr:   errors.New("send error"),
			wantError: errors.New("send error"), // Send error takes precedence.
		},
		{
			name:      "recvErr is an error, sendErr is nil",
			recvErr:   errors.New("recv error"),
			sendErr:   nil,
			wantError: errors.New("recv error"), // Recv error takes precedence.
		},
		{
			name:      "recvErr is an error, sendErr is an error",
			recvErr:   errors.New("recv error"),
			sendErr:   errors.New("send error"),
			wantError: errors.New("recv error"), // Recv error takes precedence.
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var streamErr error

			streamErr = pickStreamError(tt.recvErr, tt.sendErr)

			if tt.wantError == nil {
				if streamErr != nil {
					t.Errorf("got error %v, want nil", streamErr)
				}
			} else {
				if streamErr == nil || streamErr.Error() != tt.wantError.Error() {
					t.Errorf("got error %v, want %v", streamErr, tt.wantError)
				}
			}
		})
	}
}

// TestGRPCWriter_Deadlock simulates a deadlock scenario if Recv and Send channels
// were not isolated in gRPCOneshotBidiWriteBufferSender.
func TestGRPCWriter_Deadlock(t *testing.T) {
	// A timeout means a deadlock likely occurred.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	sendDone := make(chan struct{})
	recvDone := make(chan struct{})

	requests := make(chan gRPCBidiWriteRequest)
	completions := make(chan gRPCBidiWriteCompletion)

	var sendErr error

	go func() {
		sendErr = func() error {
			for {
				select {
				case <-recvDone:
					return nil
				case r, ok := <-requests:
					if !ok {
						return nil
					}
					if r.requestAck {
						continue
					}
					// mimic send logic
					if r.finishWrite {
						return nil
					}
				}
			}
		}()
		close(sendDone)
	}()

	go func() {
		// Mimic recv loop that immediately exits.
		// If recvDone isn't checked by the sender loop, sending
		// requests could block forever if the consumer closes early.
		close(recvDone)
	}()

	// sendDone should be closed immediately.
	select {
	case <-sendDone:
		// Success, no deadlock.
	case <-ctx.Done():
		t.Fatal("deadlock detected: send loop did not exit after recvDone was closed")
	}

	if sendErr != nil {
		t.Errorf("expected no error, got %v", sendErr)
	}
	close(completions)
}

type instantFailSender struct {
	errResult error
	canResume bool
}

func (i *instantFailSender) connect(ctx context.Context, cs gRPCBufSenderChans, opts ...gax.CallOption) {
	// Immediately close completions to simulate stream failure.
	// writeLoop will detect this instantly and return errResult.
	close(cs.completions)
}

func (i *instantFailSender) err() error {
	return i.errResult
}

func (i *instantFailSender) canResumeSession() bool {
	return i.canResume
}

// fakeClock is a manually advanced clock for chunkRetryBudget. Now may be
// called from the writer goroutine while the test goroutine calls Advance.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{t: time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func testBudget(clk *fakeClock, deadline time.Duration) chunkRetryBudget {
	return chunkRetryBudget{deadline: deadline, now: clk.Now}
}

// progressRecorder captures w.progress callbacks so a test can wait for the
// writer goroutine to finish handleCompletion. A command sent after waitFor
// observes the post-completion state.
type progressRecorder struct {
	ch chan int64
}

func newProgressRecorder() *progressRecorder {
	return &progressRecorder{ch: make(chan int64, 64)}
}

func (p *progressRecorder) report(n int64) { p.ch <- n }

func (p *progressRecorder) waitFor(t *testing.T, offset int64) {
	t.Helper()
	if err := p.waitForErr(offset, nil); err != nil {
		t.Fatal(err)
	}
}

func (p *progressRecorder) waitForErr(offset int64, abort <-chan struct{}) error {
	timeout := time.After(5 * time.Second)
	for {
		select {
		case got := <-p.ch:
			if got >= offset {
				return nil
			}
		case <-abort:
			return nil
		case <-timeout:
			return fmt.Errorf("timed out waiting for progress to reach %d", offset)
		}
	}
}

// attemptWriteLoop mirrors the closure OpenWriter hands to run(): it records
// the result in w.lastErr so a later chunkRetryDeadlineError wraps it.
func attemptWriteLoop(ctx context.Context, w *gRPCWriter) error {
	w.lastErr = w.writeLoop(ctx)
	return w.lastErr
}

func TestGRPCWriter_ChunkRetryDeadline_TimeoutEnforcedAcrossRetries(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	deadline := 100 * time.Millisecond
	transientErr := errors.New("transient network error")
	sender := &instantFailSender{errResult: transientErr}
	w := &gRPCWriter{
		budget:        testBudget(clk, deadline),
		streamSender:  sender,
		settings:      &settings{},
		bufUnsentIdx:  100, // Makes isActive() == true.
		bufFlushedIdx: 0,
		buf:           make([]byte, 100),
		sendableUnits: 1,
		writeQuantum:  100,
		chunkSize:     100,
		writesChan:    make(chan gRPCWriterCommand, 1),
	}

	// Attempt 1 arms the stopwatch and fails.
	if err := attemptWriteLoop(ctx, w); !errors.Is(err, transientErr) {
		t.Fatalf("attempt 1: got %v, want %v", err, transientErr)
	}

	// Attempt 2, just inside the budget, must still be a plain transport error.
	clk.Advance(deadline - time.Millisecond)
	if err := attemptWriteLoop(ctx, w); isChunkRetryDeadlineError(err) {
		t.Fatalf("attempt 2: deadline reached too early: %v", err)
	}

	// Attempt 3, just past the budget, must fail with the deadline error.
	clk.Advance(2 * time.Millisecond)
	err := attemptWriteLoop(ctx, w)
	var deadlineErr *chunkRetryDeadlineError
	if !errors.As(err, &deadlineErr) {
		t.Fatalf("attempt 3: got %T %v, want *chunkRetryDeadlineError", err, err)
	}
	if deadlineErr.attempts != 3 {
		t.Errorf("deadlineErr.attempts = %d, want 3", deadlineErr.attempts)
	}
	if deadlineErr.deadline != deadline {
		t.Errorf("deadlineErr.deadline = %v, want %v", deadlineErr.deadline, deadline)
	}
	// The transport error is reachable through errors.Is and the message keeps
	// the "retry deadline" phrase that integration tests match.
	if !errors.Is(err, transientErr) {
		t.Errorf("errors.Is(err, transientErr) = false; err: %v", err)
	}
	if !strings.Contains(err.Error(), "retry deadline") {
		t.Errorf("err = %q, want it to mention \"retry deadline\"", err)
	}
}

func TestGRPCWriter_ChunkRetryDeadline_TimeoutResetOnProgress(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	deadline := 200 * time.Millisecond
	transientErr := errors.New("transient network error")
	sender := &instantFailSender{errResult: transientErr}
	w := &gRPCWriter{
		budget:        testBudget(clk, deadline),
		streamSender:  sender,
		settings:      &settings{},
		bufBaseOffset: 0,
		bufUnsentIdx:  100,
		bufFlushedIdx: 0,
		maxSentOffset: 100,
		buf:           make([]byte, 100),
		sendableUnits: 1,
		writeQuantum:  100,
		chunkSize:     100,
		writesChan:    make(chan gRPCWriterCommand, 1),
		setSize:       func(int64) {},
		progress:      func(int64) {},
	}

	// Attempt 1: start the clock.
	_ = attemptWriteLoop(ctx, w)

	// Consume more than half the deadline.
	clk.Advance(120 * time.Millisecond)

	// Attempt 2: clock should not be expired yet.
	if err := attemptWriteLoop(ctx, w); !errors.Is(err, transientErr) || isChunkRetryDeadlineError(err) {
		t.Fatalf("attempt 2: got %v, want %v", err, transientErr)
	}

	// Forward progress resets the stopwatch.
	w.handleCompletion(gRPCBidiWriteCompletion{flushOffset: 50})

	// Another 120ms: 240ms since the original start, but only 120ms since the
	// reset.
	clk.Advance(120 * time.Millisecond)

	// Attempt 3: must not be a deadline error.
	if err := attemptWriteLoop(ctx, w); !errors.Is(err, transientErr) || isChunkRetryDeadlineError(err) {
		t.Fatalf("attempt 3: timer was not reset by forward progress: %v", err)
	}

	// Attempt 4: the reset stopwatch has now expired (220ms > 200ms).
	clk.Advance(100 * time.Millisecond)
	if err := attemptWriteLoop(ctx, w); !isChunkRetryDeadlineError(err) {
		t.Fatalf("attempt 4: got %v, want chunkRetryDeadlineError", err)
	}
}

func TestGRPCWriter_ChunkRetryDeadline_TimeoutPausedOnIdle(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	deadline := 100 * time.Millisecond
	sender := &instantFailSender{errResult: errors.New("transient network error")}
	w := &gRPCWriter{
		budget:        testBudget(clk, deadline),
		streamSender:  sender,
		settings:      &settings{},
		bufUnsentIdx:  0, // Makes isActive() == false.
		bufFlushedIdx: 0,
		buf:           make([]byte, 0, 100),
		sendableUnits: 1,
		writeQuantum:  100,
		chunkSize:     100,
		writesChan:    make(chan gRPCWriterCommand, 1),
	}

	// Because isActive() is false, writeLoop must leave the stopwatch stopped.
	_ = attemptWriteLoop(ctx, w)
	if !w.budget.expiresAt.IsZero() {
		t.Fatalf("expected stopwatch to be stopped when idle, got expiresAt=%v", w.budget.expiresAt)
	}

	// Way past the deadline, still idle: must not be a deadline error.
	clk.Advance(10 * deadline)
	if err := attemptWriteLoop(ctx, w); isChunkRetryDeadlineError(err) {
		t.Fatalf("expected no deadline error when idle, got: %v", err)
	}
}

// checkTimerCmd reports the budget's expiry from the writer goroutine.
type checkTimerCmd struct {
	timerCh chan time.Time
}

func (c *checkTimerCmd) handle(w *gRPCWriter, cs gRPCWriterCommandHandleChans) error {
	c.timerCh <- w.budget.expiresAt
	return nil
}

func TestGRPCWriter_ChunkRetryDeadline_TimerStartsOnlyWhenBufferFills(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	deadline := 100 * time.Millisecond
	sender := &mockSender{errResult: errors.New("transient network error"), failOnData: true}

	w := &gRPCWriter{
		budget:        testBudget(clk, deadline),
		streamSender:  sender,
		settings:      &settings{},
		bufUnsentIdx:  0,
		bufFlushedIdx: 0,
		buf:           make([]byte, 0, 100),
		sendableUnits: 1,
		writeQuantum:  100,
		chunkSize:     100,
		writesChan:    make(chan gRPCWriterCommand, 3),
		setSize:       func(int64) {},
		progress:      func(int64) {},
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- w.writeLoop(ctx)
	}()

	for i := 0; i < 4; i++ {
		done := make(chan struct{})
		w.writesChan <- &gRPCWriterCommandWrite{p: make([]byte, 20), done: done}
		<-done

		// The stopwatch must not be armed before the buffer fills.
		timerCh := make(chan time.Time)
		w.writesChan <- &checkTimerCmd{timerCh: timerCh}
		if expiresAt := <-timerCh; !expiresAt.IsZero() {
			t.Fatalf("expected stopwatch to be stopped before buffer fills, but expiresAt=%v after %d writes", expiresAt, i+1)
		}
	}

	done2 := make(chan struct{})
	w.writesChan <- &gRPCWriterCommandWrite{p: make([]byte, 20), done: done2} // Fills buffer!

	err := <-errCh

	if err == nil || !strings.Contains(err.Error(), "transient network error") {
		t.Fatalf("expected transient network error when buffer fills and triggers send, got: %v", err)
	}
	if want := clk.Now().Add(deadline); !w.budget.expiresAt.Equal(want) {
		t.Fatalf("expected stopwatch armed at %v when buffer fills and triggers send, got %v", want, w.budget.expiresAt)
	}
}

func TestGRPCWriter_ChunkRetryDeadline_StaleTimerOnPartialBuffer(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	deadline := 100 * time.Millisecond
	sender := &mockSender{errResult: errors.New("transient network error"), failOnData: false, respondToAllData: true}
	progress := newProgressRecorder()

	w := &gRPCWriter{
		budget:           testBudget(clk, deadline),
		streamSender:     sender,
		settings:         &settings{},
		bufUnsentIdx:     0,
		awaitingFirstAck: true,
		buf:              make([]byte, 0, 1000),
		sendableUnits:    1,
		writeQuantum:     100,
		chunkSize:        1000,
		writesChan:       make(chan gRPCWriterCommand, 3),
		setSize:          func(int64) {},
		progress:         progress.report,
		setObj:           func(*ObjectAttrs) {},
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- w.writeLoop(ctx)
	}()

	// Write 150 bytes (writeQuantum is 100): 100 bytes are sent and acked, 50
	// remain unsent in buf.
	done := make(chan struct{})
	w.writesChan <- &gRPCWriterCommandWrite{p: make([]byte, 150), done: done}
	<-done
	progress.waitFor(t, 100)

	// With only 50 unsent bytes (< writeQuantum) the writer is idle, so the
	// stopwatch must be stopped.
	timerCh := make(chan time.Time)
	w.writesChan <- &checkTimerCmd{timerCh: timerCh}
	if expiresAt := <-timerCh; !expiresAt.IsZero() {
		t.Fatalf("expected stopwatch to be stopped when remaining unsent bytes < writeQuantum, got expiresAt=%v", expiresAt)
	}

	// Idle for longer than the deadline.
	clk.Advance(deadline + 50*time.Millisecond)

	// Now fail on data requests.
	sender.mu.Lock()
	sender.failOnData = true
	sender.mu.Unlock()

	// Write 50 more bytes to complete the next quantum (100 unsent bytes).
	done2 := make(chan struct{})
	w.writesChan <- &gRPCWriterCommandWrite{p: make([]byte, 50), done: done2}

	err := <-errCh
	if err == nil || !strings.Contains(err.Error(), "transient network error") {
		t.Fatalf("expected transient network error, got: %v", err)
	}

	// The retry must not fail instantly because of a stale stopwatch.
	if err := attemptWriteLoop(ctx, w); isChunkRetryDeadlineError(err) {
		t.Fatalf("retry failed instantly due to stale timer: %v", err)
	}
}

// TestGRPCWriter_ChunkRetryDeadline_OversizedWriteStaleTimerOnClose tests that an oversized write (len(p) > chunkSize)
// that leaves unsent leftover bytes (< writeQuantum) in w.buf properly stops the chunk retry stopwatch when idle,
// so that a subsequent Close() operation after an idle delay does not fail with a stale retry deadline error.

func TestGRPCWriter_ChunkRetryDeadline_OversizedWriteStaleTimerOnClose(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	deadline := 100 * time.Millisecond
	sender := &mockSender{errResult: errors.New("transient network error"), failOnData: false, respondToAllData: true}
	progress := newProgressRecorder()

	// chunkSize = 1000, writeQuantum = 350 (350 is NOT a factor of 1000; 1000 / 350 = 2 with remainder 300)
	w := &gRPCWriter{
		budget:           testBudget(clk, deadline),
		streamSender:     sender,
		settings:         &settings{},
		bufUnsentIdx:     0,
		awaitingFirstAck: true,
		buf:              make([]byte, 0, 1000),
		sendableUnits:    3,
		writeQuantum:     350,
		chunkSize:        1000,
		lastSegmentStart: 700,
		writesChan:       make(chan gRPCWriterCommand, 3),
		setSize:          func(int64) {},
		progress:         progress.report,
		setObj:           func(*ObjectAttrs) {},
	}
	errCh := make(chan error, 1)
	go func() {
		errCh <- w.writeLoop(ctx)
	}()

	// 1. Write 1500 bytes (exceeds chunkSize of 1000: sends 350, 350, 300 tail chunk + 350 in buf; 150 unsent in buf).
	done := make(chan struct{})
	w.writesChan <- &gRPCWriterCommandWrite{p: make([]byte, 1500), done: done}
	<-done
	progress.waitFor(t, 1350)

	timerCh := make(chan time.Time)
	w.writesChan <- &checkTimerCmd{timerCh: timerCh}
	if t1 := <-timerCh; !t1.IsZero() {
		t.Fatalf("expected stopwatch to be stopped after sending large write with 150 unsent bytes < 350 quantum, got: %v", t1)
	}

	// 2. Idle past the deadline with 150 unsent bytes.
	clk.Advance(deadline + 50*time.Millisecond)

	// 3. Fail on data requests now.
	sender.mu.Lock()
	sender.failOnData = true
	sender.mu.Unlock()

	// 4. Send Close command (triggers tail send of remaining 150 bytes with finishWrite: true).
	w.writesChan <- &gRPCWriterCommandClose{err: nil}

	err := <-errCh
	if err == nil || !strings.Contains(err.Error(), "transient network error") {
		t.Fatalf("expected transient network error on Close, got: %v", err)
	}

	// 5. Retry writeLoop — must NOT fail with stale retry deadline error!
	err = attemptWriteLoop(ctx, w)
	if err == nil || !strings.Contains(err.Error(), "transient network error") || isChunkRetryDeadlineError(err) {
		t.Fatalf("expected retry to fail with transient network error, got: %v", err)
	}
}

func TestGRPCWriter_ChunkRetryDeadline_SingleShotCloseError(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	deadline := 100 * time.Millisecond
	sender := &mockSender{errResult: errors.New("transient network error"), failOnData: true}

	w := &gRPCWriter{
		budget:           testBudget(clk, deadline),
		streamSender:     sender,
		settings:         &settings{},
		bufUnsentIdx:     0,
		awaitingFirstAck: true,
		buf:              make([]byte, 0, 1000),
		sendableUnits:    1,
		writeQuantum:     1000,
		chunkSize:        1000,
		writesChan:       make(chan gRPCWriterCommand, 3),
		setSize:          func(int64) {},
		progress:         func(int64) {},
		setObj:           func(*ObjectAttrs) {},
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- w.writeLoop(ctx)
	}()

	// Write 50 bytes (fits in buffer, staged locally).
	done := make(chan struct{})
	w.writesChan <- &gRPCWriterCommandWrite{p: make([]byte, 50), done: done}
	<-done

	// Send Close command.
	w.writesChan <- &gRPCWriterCommandClose{err: nil}

	err := <-errCh
	if err == nil || !strings.Contains(err.Error(), "transient network error") {
		t.Fatalf("expected transient network error on Close, got: %v", err)
	}

	// Retry writeLoop while failOnData is true. It must return transient network error, NOT a stale retry deadline error.
	err = attemptWriteLoop(ctx, w)
	if err == nil || !strings.Contains(err.Error(), "transient network error") || isChunkRetryDeadlineError(err) {
		t.Fatalf("expected retry to fail with transient network error, got: %v", err)
	}
}

func TestGRPCWriter_ChunkRetryDeadline_PartialQuantumCloseStaleTimer(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	deadline := 100 * time.Millisecond
	sender := &mockSender{errResult: errors.New("transient network error"), failOnData: false, respondToAllData: true}
	progress := newProgressRecorder()

	w := &gRPCWriter{
		budget:           testBudget(clk, deadline),
		streamSender:     sender,
		settings:         &settings{},
		bufUnsentIdx:     0,
		awaitingFirstAck: true,
		buf:              make([]byte, 0, 1000),
		sendableUnits:    10,
		writeQuantum:     100,
		chunkSize:        1000,
		writesChan:       make(chan gRPCWriterCommand, 3),
		setSize:          func(int64) {},
		progress:         progress.report,
		setObj:           func(*ObjectAttrs) {},
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- w.writeLoop(ctx)
	}()

	// 1. Write 150 bytes: 100 sent/acked, 50 unsent in buf.
	done := make(chan struct{})
	w.writesChan <- &gRPCWriterCommandWrite{p: make([]byte, 150), done: done}
	<-done
	progress.waitFor(t, 100)

	// Idle past the deadline with 50 unsent bytes.
	clk.Advance(deadline + 20*time.Millisecond)

	// Fail on data requests now.
	sender.mu.Lock()
	sender.failOnData = true
	sender.mu.Unlock()

	// 2. Send Close command (triggers tail send of remaining 50 bytes with finishWrite: true).
	w.writesChan <- &gRPCWriterCommandClose{err: nil}

	err := <-errCh
	if err == nil || !strings.Contains(err.Error(), "transient network error") {
		t.Fatalf("expected transient network error on Close tail, got: %v", err)
	}

	// 3. Retry writeLoop while failOnData is true. Must return transient network error, NOT a stale retry deadline error.
	err = attemptWriteLoop(ctx, w)
	if err == nil || !strings.Contains(err.Error(), "transient network error") || isChunkRetryDeadlineError(err) {
		t.Fatalf("expected retry on Close tail to fail with transient network error, got: %v", err)
	}
}

func TestGRPCWriter_CanResumeSession(t *testing.T) {
	oneshot := &gRPCOneshotBidiWriteBufferSender{}
	if oneshot.canResumeSession() {
		t.Errorf("oneshot sender should never report canResumeSession() == true")
	}

	resumable := &gRPCResumableBidiWriteBufferSender{}
	if resumable.canResumeSession() {
		t.Errorf("resumable sender without upload ID should report canResumeSession() == false")
	}
	resumable.upid = "upload-123"
	if !resumable.canResumeSession() {
		t.Errorf("resumable sender with upload ID should report canResumeSession() == true")
	}

	appendSender := &gRPCAppendBidiWriteBufferSender{
		firstMessage: &storagepb.BidiWriteObjectRequest{
			FirstMessage: &storagepb.BidiWriteObjectRequest_WriteObjectSpec{
				WriteObjectSpec: &storagepb.WriteObjectSpec{},
			},
		},
	}
	if appendSender.canResumeSession() {
		t.Errorf("append sender before receiving WriteHandle should report canResumeSession() == false")
	}
	appendSender.maybeUpdateFirstMessage(&storagepb.BidiWriteObjectResponse{
		WriteHandle: &storagepb.BidiWriteHandle{Handle: []byte("handle-1")},
	})
	if !appendSender.canResumeSession() {
		t.Errorf("append sender with WriteHandle should report canResumeSession() == true")
	}
	if appendSender.hasWriteHandle() {
		t.Errorf("append sender with generation 0 should report hasWriteHandle() == false")
	}
	appendSender.maybeUpdateFirstMessage(&storagepb.BidiWriteObjectResponse{
		WriteStatus: &storagepb.BidiWriteObjectResponse_Resource{Resource: &storagepb.Object{Generation: 1}},
		WriteHandle: &storagepb.BidiWriteHandle{},
	})
	if appendSender.hasWriteHandle() {
		t.Errorf("append sender with empty WriteHandle should report hasWriteHandle() == false")
	}
	appendSender.maybeUpdateFirstMessage(&storagepb.BidiWriteObjectResponse{
		WriteHandle: &storagepb.BidiWriteHandle{Handle: []byte("handle-1")},
	})
	if !appendSender.hasWriteHandle() {
		t.Errorf("append sender with non-empty WriteHandle and generation should report hasWriteHandle() == true")
	}

	takeover := &gRPCAppendTakeoverBidiWriteBufferSender{
		gRPCAppendBidiWriteBufferSender: &gRPCAppendBidiWriteBufferSender{
			takeoverWriter: true,
		},
	}
	if !takeover.canResumeSession() {
		t.Errorf("append takeover sender should report canResumeSession() == true")
	}
	if takeover.hasWriteHandle() {
		t.Errorf("append takeover sender without WriteHandle should report hasWriteHandle() == false")
	}
}

// discardBidiWriteStream accepts and drops every request sent on it.
type discardBidiWriteStream struct {
	storagepb.Storage_BidiWriteObjectClient
}

func (discardBidiWriteStream) Send(*storagepb.BidiWriteObjectRequest) error { return nil }

// Run with -race to catch unsynchronized firstMessage access between the send
// and receive goroutines.
func TestGRPCAppendBidiWriteBufferSender_ConcurrentFirstMessageUpdate(t *testing.T) {
	handle := &storagepb.BidiWriteHandle{Handle: []byte("handle-1")}
	redirect, err := status.New(codes.Aborted, "redirect").WithDetails(&storagepb.BidiWriteObjectRedirectedError{
		RoutingToken: proto.String("token"),
		WriteHandle:  handle,
		Generation:   proto.Int64(5),
	})
	if err != nil {
		t.Fatalf("WithDetails: %v", err)
	}

	for _, tc := range []struct {
		name   string
		update func(t *testing.T, s *gRPCAppendBidiWriteBufferSender)
	}{
		{
			name: "write handle in response",
			update: func(t *testing.T, s *gRPCAppendBidiWriteBufferSender) {
				s.maybeUpdateFirstMessage(&storagepb.BidiWriteObjectResponse{WriteHandle: handle})
			},
		},
		{
			name: "redirect error with write handle",
			update: func(t *testing.T, s *gRPCAppendBidiWriteBufferSender) {
				err := s.maybeHandleRedirectionError(redirect.Err())
				var rerr bidiWriteObjectRedirectionError
				if !errors.As(err, &rerr) {
					t.Errorf("maybeHandleRedirectionError() = %v, want bidiWriteObjectRedirectionError", err)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &gRPCAppendBidiWriteBufferSender{
				firstMessage: &storagepb.BidiWriteObjectRequest{
					FirstMessage: &storagepb.BidiWriteObjectRequest_WriteObjectSpec{
						WriteObjectSpec: &storagepb.WriteObjectSpec{
							Resource: &storagepb.Object{Bucket: "bucket", Name: "object"},
						},
					},
				},
				disableAutoChecksum: true,
			}

			// Loop each goroutine so -race is more likely to see the accesses overlap.
			const n = 100
			var wg sync.WaitGroup
			wg.Add(3)
			go func() {
				defer wg.Done()
				for range n {
					if err := s.send(discardBidiWriteStream{}, []byte("data"), 0, false, false, true); err != nil {
						t.Errorf("send: %v", err)
						return
					}
				}
			}()
			go func() {
				defer wg.Done()
				for range n {
					s.canResumeSession()
				}
			}()
			go func() {
				defer wg.Done()
				for range n {
					tc.update(t, s)
				}
			}()
			wg.Wait()

			if got := s.firstMessage.GetAppendObjectSpec().GetWriteHandle(); !proto.Equal(got, handle) {
				t.Errorf("firstMessage write handle = %v, want %v", got, handle)
			}
			if !s.canResumeSession() {
				t.Error("canResumeSession() = false, want true")
			}
		})
	}
}

func TestGRPCWriter_SessionRecoveryRetries(t *testing.T) {
	transientErr := status.Error(codes.Unavailable, "transient unavailable")
	redirectErr := fmt.Errorf("%w%w", bidiWriteObjectRedirectionError{}, status.Error(codes.Aborted, "redirect"))

	tests := []struct {
		name         string
		policy       RetryPolicy
		idempotent   bool
		append       bool
		canResume    bool
		firstErr     error
		wantAttempts int
		wantErr      bool
	}{
		{
			name:         "RetryIdempotent_NoPreconditions_BeforeSession_DoesNotRetryTransient",
			policy:       RetryIdempotent,
			idempotent:   false,
			canResume:    false,
			firstErr:     transientErr,
			wantAttempts: 1,
			wantErr:      true,
		},
		{
			name:         "RetryIdempotent_NoPreconditions_AfterSession_RetriesTransient",
			policy:       RetryIdempotent,
			idempotent:   false,
			canResume:    true,
			firstErr:     transientErr,
			wantAttempts: 2,
			wantErr:      false,
		},
		{
			name:         "RetryIdempotent_WithPreconditions_BeforeSession_RetriesTransient",
			policy:       RetryIdempotent,
			idempotent:   true,
			canResume:    false,
			firstErr:     transientErr,
			wantAttempts: 2,
			wantErr:      false,
		},
		{
			name:         "RetryIdempotent_Append_BeforeSession_RetriesRedirect",
			policy:       RetryIdempotent,
			idempotent:   false,
			append:       true,
			canResume:    false,
			firstErr:     redirectErr,
			wantAttempts: 2,
			wantErr:      false,
		},
		{
			name:         "RetryAlways_NoPreconditions_BeforeSession_RetriesTransient",
			policy:       RetryAlways,
			idempotent:   false,
			canResume:    false,
			firstErr:     transientErr,
			wantAttempts: 2,
			wantErr:      false,
		},
		{
			name:         "RetryAlways_NoPreconditions_AfterSession_RetriesTransient",
			policy:       RetryAlways,
			idempotent:   false,
			canResume:    true,
			firstErr:     transientErr,
			wantAttempts: 2,
			wantErr:      false,
		},
		{
			name:         "RetryNever_AfterSession_DoesNotRetryTransient",
			policy:       RetryNever,
			idempotent:   false,
			canResume:    true,
			firstErr:     transientErr,
			wantAttempts: 1,
			wantErr:      true,
		},
		{
			name:         "RetryNever_Append_RetriesRedirect",
			policy:       RetryNever,
			idempotent:   false,
			append:       true,
			canResume:    false,
			firstErr:     redirectErr,
			wantAttempts: 2,
			wantErr:      false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sender := &instantFailSender{canResume: tt.canResume}
			w := &gRPCWriter{
				append:       tt.append,
				streamSender: sender,
				settings: &settings{
					idempotent: tt.idempotent,
					retry: &retryConfig{
						policy: tt.policy,
						backoff: &gax.Backoff{
							Initial:    time.Millisecond,
							Max:        5 * time.Millisecond,
							Multiplier: 1.1,
						},
					},
				},
			}

			calls := 0
			err := run(context.Background(), func(ctx context.Context) error {
				calls++
				if calls == 1 {
					return tt.firstErr
				}
				return nil
			}, w.writerRetryConfig(), w.settings.idempotent, withOperation("WriteObject"))

			if (err != nil) != tt.wantErr {
				t.Fatalf("run() error = %v, wantErr %v", err, tt.wantErr)
			}
			if calls != tt.wantAttempts {
				t.Fatalf("got %d attempts, want %d", calls, tt.wantAttempts)
			}
		})
	}
}

func TestGRPCWriter_RetryConfigDefaultBackoff(t *testing.T) {
	tests := []struct {
		name  string
		retry *retryConfig
		want  gax.Backoff
	}{
		{
			name:  "NoRetryConfig",
			retry: nil,
			want:  gax.Backoff{Initial: defaultWriteRetryInitialBackoff},
		},
		{
			name:  "RetryConfigWithoutBackoff",
			retry: &retryConfig{policy: RetryAlways},
			want:  gax.Backoff{Initial: defaultWriteRetryInitialBackoff},
		},
		{
			name: "UserBackoffPreserved",
			retry: &retryConfig{
				backoff: &gax.Backoff{Initial: 2 * time.Second, Max: 10 * time.Second, Multiplier: 3},
			},
			want: gax.Backoff{Initial: 2 * time.Second, Max: 10 * time.Second, Multiplier: 3},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := &gRPCWriter{
				streamSender: &instantFailSender{},
				settings:     &settings{retry: tt.retry},
			}
			got := w.writerRetryConfig().backoff
			if got == nil {
				t.Fatal("writerRetryConfig().backoff = nil, want non-nil")
			}
			if got.Initial != tt.want.Initial || got.Max != tt.want.Max || got.Multiplier != tt.want.Multiplier {
				t.Errorf("writerRetryConfig().backoff = {Initial: %v, Max: %v, Multiplier: %v}, want {Initial: %v, Max: %v, Multiplier: %v}",
					got.Initial, got.Max, got.Multiplier, tt.want.Initial, tt.want.Max, tt.want.Multiplier)
			}
			if tt.retry != nil && tt.retry.backoff == got {
				t.Errorf("writerRetryConfig() aliased the caller's backoff")
			}
		})
	}

	if defaultRetry.backoff != nil {
		t.Errorf("writerRetryConfig() mutated defaultRetry.backoff to %+v", defaultRetry.backoff)
	}
}

func TestGRPCWriter_ChunkTransferTimeoutPlumbing(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	c := &grpcStorageClient{settings: &settings{}}
	wantTimeout := 150 * time.Millisecond
	iw, err := c.OpenWriter(&openWriterParams{
		ctx:                  ctx,
		bucket:               "b",
		attrs:                &ObjectAttrs{Name: "o"},
		chunkTransferTimeout: wantTimeout,
		donec:                make(chan struct{}),
		setError:             func(error) {},
		progress:             func(int64) {},
		setObj:               func(*ObjectAttrs) {},
		setSize:              func(int64) {},
	})
	if err != nil {
		t.Fatalf("OpenWriter failed: %v", err)
	}
	gw, ok := iw.(*gRPCWriter)
	if !ok {
		t.Fatalf("expected *gRPCWriter, got %T", iw)
	}
	if gw.chunkTransferTimeout != wantTimeout {
		t.Errorf("gw.chunkTransferTimeout = %v, want %v", gw.chunkTransferTimeout, wantTimeout)
	}
	_ = gw.CloseWithError(context.Canceled)
}

func TestStallTimeoutError(t *testing.T) {
	tests := []struct {
		name    string
		err     *stallTimeoutError
		wantMsg string
	}{
		{
			name: "with stage",
			err: &stallTimeoutError{
				timeout: 250 * time.Millisecond,
				stage:   "BidiWriteObject",
			},
			wantMsg: "storage: chunk transfer timeout (BidiWriteObject exceeded 250ms)",
		},
		{
			name: "without stage",
			err: &stallTimeoutError{
				timeout: 250 * time.Millisecond,
			},
			wantMsg: "storage: chunk transfer timeout (exceeded 250ms)",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.err.Error(); got != tt.wantMsg {
				t.Errorf("err.Error() = %q, want %q", got, tt.wantMsg)
			}
			if !errors.Is(tt.err, errStallTimeout) {
				t.Errorf("expected errors.Is(err, errStallTimeout) to be true")
			}
			if errors.Is(tt.err, context.Canceled) {
				t.Errorf("stallTimeoutError must not match context.Canceled")
			}
			if !tt.err.Temporary() {
				t.Errorf("expected Temporary() to be true")
			}
			if !tt.err.Timeout() {
				t.Errorf("expected Timeout() to be true")
			}
			if !ShouldRetry(tt.err) {
				t.Errorf("expected ShouldRetry(stallTimeoutError) to be true")
			}
			if got := checkCanceled(tt.err); !errors.Is(got, errStallTimeout) {
				t.Errorf("checkCanceled(stallTimeoutError) = %v, want errStallTimeout", got)
			}
		})
	}

	if !ShouldRetry(errStallTimeout) {
		t.Errorf("expected ShouldRetry(errStallTimeout) to be true")
	}
}

type reconnectStatusSender struct {
	mu            sync.Mutex
	persistedSize int64
	errResult     error
}

func (s *reconnectStatusSender) connect(ctx context.Context, cs gRPCBufSenderChans, opts ...gax.CallOption) {
	s.mu.Lock()
	persisted := s.persistedSize
	s.mu.Unlock()
	cs.completions <- gRPCBidiWriteCompletion{flushOffset: persisted}
	go func() {
		select {
		case <-cs.requests:
		case <-ctx.Done():
		}
		close(cs.completions)
	}()
}

func (s *reconnectStatusSender) err() error {
	return s.errResult
}

func (s *reconnectStatusSender) canResumeSession() bool { return false }

func TestGRPCWriter_ChunkRetryDeadline_NoResetOnUnchangedOffsetAfterPartialShift(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	deadline := 200 * time.Millisecond
	transientErr := errors.New("transient network error")
	sender := &reconnectStatusSender{
		persistedSize: 50,
		errResult:     transientErr,
	}

	w := &gRPCWriter{
		budget:           testBudget(clk, deadline),
		streamSender:     sender,
		settings:         &settings{},
		bufBaseOffset:    0,
		bufUnsentIdx:     100,
		maxSentOffset:    100,
		awaitingFirstAck: true,
		buf:              make([]byte, 100),
		sendableUnits:    2,
		writeQuantum:     50,
		chunkSize:        100,
		writesChan:       make(chan gRPCWriterCommand, 1),
		setSize:          func(int64) {},
		progress:         func(int64) {},
		setObj:           func(*ObjectAttrs) {},
	}

	// Attempt 1: QueryWriteStatus reports 50 bytes persisted (strict progress
	// from 0 -> 50). writeLoop drains the completion, restarts the stopwatch,
	// shifts w.buf by 50 bytes (bufBaseOffset = 50, bufFlushedIdx = 0), and
	// then returns the transport error.
	if err := attemptWriteLoop(ctx, w); !errors.Is(err, transientErr) {
		t.Fatalf("attempt 1: got %v, want %v", err, transientErr)
	}
	firstExpiry := w.budget.expiresAt
	if want := clk.Now().Add(deadline); !firstExpiry.Equal(want) {
		t.Fatalf("expected stopwatch restarted at %v after partial progress, got %v", want, firstExpiry)
	}
	if w.bufBaseOffset != 50 || w.bufFlushedIdx != 0 {
		t.Fatalf("expected bufBaseOffset=50 and bufFlushedIdx=0 after shift, got base=%d flushed=%d", w.bufBaseOffset, w.bufFlushedIdx)
	}
	if w.awaitingFirstAck {
		t.Fatalf("expected awaitingFirstAck to be cleared by the first completion")
	}
	if !w.budget.consumeProgress() {
		t.Fatalf("expected consumeProgress() == true after strict forward progress to offset 50")
	}

	// Consume more than half of the retry deadline.
	clk.Advance(120 * time.Millisecond)

	// Attempt 2: reconnect reports the SAME persistedSize = 50. Must not
	// restart the stopwatch or reset attempts.
	if err := attemptWriteLoop(ctx, w); !errors.Is(err, transientErr) {
		t.Fatalf("attempt 2: got %v, want %v", err, transientErr)
	}
	if !w.budget.expiresAt.Equal(firstExpiry) {
		t.Fatalf("expected expiresAt to remain %v on unchanged offset, got %v", firstExpiry, w.budget.expiresAt)
	}
	if w.budget.attempts != 1 {
		t.Fatalf("expected budget.attempts to be 1 (not reset to 0), got %d", w.budget.attempts)
	}
	if w.budget.consumeProgress() {
		t.Fatalf("expected consumeProgress() == false when offset remained unchanged at 50")
	}

	// Past the deadline (120ms + 100ms > 200ms).
	clk.Advance(100 * time.Millisecond)

	// Attempt 3: must fail with the deadline error because no progress was
	// made since offset 50.
	err := attemptWriteLoop(ctx, w)
	var deadlineErr *chunkRetryDeadlineError
	if !errors.As(err, &deadlineErr) {
		t.Fatalf("attempt 3: got %v, want *chunkRetryDeadlineError", err)
	}
	if deadlineErr.attempts != 2 {
		t.Errorf("deadlineErr.attempts = %d, want 2", deadlineErr.attempts)
	}
}

func TestGRPCWriter_ChunkRetryDeadline_NoResetOnZeroOffsetReconnect(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	deadline := 200 * time.Millisecond
	transientErr := errors.New("transient network error")
	sender := &reconnectStatusSender{
		persistedSize: 0,
		errResult:     transientErr,
	}

	w := &gRPCWriter{
		budget:           testBudget(clk, deadline),
		streamSender:     sender,
		settings:         &settings{},
		bufBaseOffset:    0,
		bufUnsentIdx:     100,
		awaitingFirstAck: true,
		buf:              make([]byte, 100),
		sendableUnits:    1,
		writeQuantum:     100,
		chunkSize:        100,
		writesChan:       make(chan gRPCWriterCommand, 1),
		setSize:          func(int64) {},
		progress:         func(int64) {},
		setObj:           func(*ObjectAttrs) {},
	}

	// Attempt 1 arms the stopwatch and receives flushOffset == 0. That clears
	// awaitingFirstAck but is not strict progress past 0, so neither the
	// stopwatch nor attempts are reset.
	if err := attemptWriteLoop(ctx, w); !errors.Is(err, transientErr) {
		t.Fatalf("attempt 1: got %v, want %v", err, transientErr)
	}
	firstExpiry := w.budget.expiresAt
	if want := clk.Now().Add(deadline); !firstExpiry.Equal(want) {
		t.Fatalf("expected stopwatch armed at %v, got %v", want, firstExpiry)
	}
	if w.awaitingFirstAck {
		t.Fatalf("expected awaitingFirstAck to be cleared by the 0-offset completion")
	}
	if w.budget.attempts != 1 {
		t.Fatalf("expected budget.attempts == 1 after 0-offset completion, got %d", w.budget.attempts)
	}
	if w.budget.consumeProgress() {
		t.Fatalf("expected consumeProgress() == false after 0-offset completion")
	}

	clk.Advance(120 * time.Millisecond)

	// Attempt 2 also receives flushOffset == 0.
	if err := attemptWriteLoop(ctx, w); !errors.Is(err, transientErr) {
		t.Fatalf("attempt 2: got %v, want %v", err, transientErr)
	}
	if !w.budget.expiresAt.Equal(firstExpiry) {
		t.Fatalf("expected expiresAt to remain %v, got %v", firstExpiry, w.budget.expiresAt)
	}
	if w.budget.attempts != 2 {
		t.Fatalf("expected budget.attempts == 2, got %d", w.budget.attempts)
	}
	if w.budget.consumeProgress() {
		t.Fatalf("expected consumeProgress() == false on attempt 2 with 0-offset completion")
	}

	clk.Advance(100 * time.Millisecond)

	// Attempt 3 must hit the retry deadline.
	if err := attemptWriteLoop(ctx, w); !isChunkRetryDeadlineError(err) {
		t.Fatalf("attempt 3: got %v, want chunkRetryDeadlineError", err)
	}
}

func TestGRPCWriter_PerChunkMaxAttemptsResetOnStrictProgress(t *testing.T) {
	ctx := context.Background()
	sender := &reconnectStatusSender{
		persistedSize: 0,
		errResult:     io.ErrUnexpectedEOF,
	}

	w := &gRPCWriter{
		budget:           testBudget(newFakeClock(), 5*time.Second),
		streamSender:     sender,
		settings:         &settings{},
		bufBaseOffset:    0,
		bufUnsentIdx:     100,
		awaitingFirstAck: true,
		buf:              make([]byte, 100),
		sendableUnits:    2,
		writeQuantum:     50,
		chunkSize:        100,
		writesChan:       make(chan gRPCWriterCommand, 1),
		setSize:          func(int64) {},
		progress:         func(int64) {},
		setObj:           func(*ObjectAttrs) {},
	}

	retry := &retryConfig{
		policy:      RetryAlways,
		maxAttempts: intPointer(2),
		backoff:     &gax.Backoff{Initial: time.Millisecond},
	}

	callCount := 0
	err := run(ctx, func(ctx context.Context) error {
		callCount++
		if callCount == 2 {
			// Simulate server having persisted the first 50-byte quantum on attempt 2,
			// while the second 50-byte quantum still fails on attempt 2 and attempt 3.
			sender.mu.Lock()
			sender.persistedSize = 50
			sender.mu.Unlock()
		}
		return attemptWriteLoop(ctx, w)
	}, retry, true, withProgressReset(w.budget.consumeProgress))

	if err == nil || !strings.Contains(err.Error(), "retry failed after 2 attempts") {
		t.Fatalf("expected retry failed after 2 attempts error, got: %v", err)
	}
	// Call 1: offset 0 fails (attempt 1 of first quantum).
	// Call 2: offset advances 0 -> 50 (resets attempts to 1), then fails at offset 50 (attempt 1 of second quantum).
	// Call 3: offset stays 50 (no progress, attempts=2 >= maxAttempts=2), terminates.
	if callCount != 3 {
		t.Fatalf("expected 3 writeLoop invocations with per-chunk maxAttempts=2, got %d", callCount)
	}
	// Call 2 confirmed the first 50 bytes and the next attempt shifted them out
	// of w.buf. Call 3's completion at the same offset is not new progress.
	if w.bufBaseOffset != 50 {
		t.Errorf("bufBaseOffset = %d, want 50", w.bufBaseOffset)
	}
	if w.bufFlushedIdx != 0 {
		t.Errorf("bufFlushedIdx = %d, want 0", w.bufFlushedIdx)
	}
}

// TestGRPCWriter_ChunkRetryDeadlineError_IsTerminal checks that the writer's
// retry predicate never retries a chunkRetryDeadlineError, even though the
// transport error it wraps is retryable and regardless of any user ErrorFunc.
func TestGRPCWriter_ChunkRetryDeadlineError_IsTerminal(t *testing.T) {
	// The context deadline bounds the test if run() keeps retrying.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	clk := newFakeClock()
	deadline := 100 * time.Millisecond
	transientErr := status.Error(codes.Unavailable, "transient")
	sender := &instantFailSender{errResult: transientErr, canResume: true}
	retryEverything := func(error, *RetryContext) bool { return true }

	w := &gRPCWriter{
		budget:       testBudget(clk, deadline),
		streamSender: sender,
		settings: &settings{
			idempotent: true,
			retry: &retryConfig{
				policy:      RetryAlways,
				backoff:     &gax.Backoff{Initial: time.Millisecond, Max: time.Millisecond},
				shouldRetry: retryEverything,
			},
		},
		bufUnsentIdx:  100,
		bufFlushedIdx: 0,
		buf:           make([]byte, 100),
		sendableUnits: 1,
		writeQuantum:  100,
		chunkSize:     100,
		writesChan:    make(chan gRPCWriterCommand, 1),
	}

	calls := 0
	err := run(ctx, func(ctx context.Context) error {
		calls++
		if calls == 2 {
			// Expire the budget armed by call 1 before call 2 checks it.
			clk.Advance(deadline + time.Millisecond)
		}
		return attemptWriteLoop(ctx, w)
	}, w.writerRetryConfig(), w.settings.idempotent, withProgressReset(w.budget.consumeProgress))

	if calls != 2 {
		t.Fatalf("run() made %d calls, want 2 (deadline error must not be retried)", calls)
	}
	var deadlineErr *chunkRetryDeadlineError
	if !errors.As(err, &deadlineErr) {
		t.Fatalf("got %T %v, want *chunkRetryDeadlineError", err, err)
	}
	if !errors.Is(err, transientErr) {
		t.Errorf("errors.Is(err, transientErr) = false; the deadline error should wrap the last transport error")
	}
	if got := status.Code(err); got != codes.Unavailable {
		t.Errorf("status.Code(err) = %v, want %v (wrapped status must stay visible)", got, codes.Unavailable)
	}

	// The guard must hold for every writerRetryConfig shape, including the
	// append + RetryNever path that otherwise retries redirections.
	t.Run("shouldRetry refuses deadline errors under every policy", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			policy  RetryPolicy
			append  bool
			wrapped error
		}{
			{"RetryAlways wrapping Unavailable", RetryAlways, false, transientErr},
			{"RetryIdempotent wrapping Unavailable", RetryIdempotent, false, transientErr},
			{"RetryNever append wrapping redirection", RetryNever, true, bidiWriteObjectRedirectionError{}},
			{"RetryAlways append wrapping redirection", RetryAlways, true, bidiWriteObjectRedirectionError{}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				w := &gRPCWriter{
					append:       tc.append,
					streamSender: &instantFailSender{canResume: true},
					settings: &settings{
						idempotent: true,
						retry:      &retryConfig{policy: tc.policy, shouldRetry: retryEverything},
					},
				}
				cfg := w.writerRetryConfig()
				if cfg.shouldRetry == nil {
					t.Fatal("writerRetryConfig() returned no shouldRetry predicate")
				}
				err := &chunkRetryDeadlineError{deadline: deadline, attempts: 3, err: tc.wrapped}
				if cfg.shouldRetry(err, &RetryContext{}) {
					t.Errorf("shouldRetry(%v) = true, want false", err)
				}
				// Sanity check: the same predicate does retry the bare wrapped error.
				if !cfg.shouldRetry(tc.wrapped, &RetryContext{}) {
					t.Errorf("shouldRetry(%v) = false, want true; the guard should only affect deadline errors", tc.wrapped)
				}
			})
		}
	})

	// writerRetryConfig retries a bare stall even when the user's ErrorFunc
	// rejects it. A stall wrapped in a deadline error matches
	// errors.Is(err, errStallTimeout) too, and must still be terminal.
	t.Run("deadline error wrapping a stall is not force-retried", func(t *testing.T) {
		rejectAll := func(error, *RetryContext) bool { return false }
		stallErr := &stallTimeoutError{timeout: time.Millisecond, stage: "BidiWriteObject"}
		for _, tc := range []struct {
			name   string
			policy RetryPolicy
			append bool
		}{
			{"RetryAlways", RetryAlways, false},
			{"RetryIdempotent", RetryIdempotent, false},
			{"RetryAlways append", RetryAlways, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				w := &gRPCWriter{
					append:       tc.append,
					streamSender: &instantFailSender{canResume: true},
					settings: &settings{
						idempotent: true,
						retry:      &retryConfig{policy: tc.policy, shouldRetry: rejectAll},
					},
				}
				cfg := w.writerRetryConfig()
				err := &chunkRetryDeadlineError{deadline: deadline, attempts: 3, err: stallErr}
				if cfg.shouldRetry(err, &RetryContext{}) {
					t.Errorf("shouldRetry(%v) = true, want false", err)
				}
				// Sanity check: the bare stall is still force-retried.
				if !cfg.shouldRetry(stallErr, &RetryContext{}) {
					t.Errorf("shouldRetry(%v) = false, want true", stallErr)
				}
			})
		}
	})
}

func TestChunkRetryBudget(t *testing.T) {
	clk := newFakeClock()
	b := testBudget(clk, 100*time.Millisecond)

	if b.expired() {
		t.Fatal("a stopped budget must not be expired")
	}
	b.start()
	armedAt := b.expiresAt
	if want := clk.Now().Add(100 * time.Millisecond); !armedAt.Equal(want) {
		t.Fatalf("start(): expiresAt = %v, want %v", armedAt, want)
	}

	// start is idempotent while running.
	clk.Advance(50 * time.Millisecond)
	b.start()
	if !b.expiresAt.Equal(armedAt) {
		t.Fatalf("start() on a running budget moved expiresAt from %v to %v", armedAt, b.expiresAt)
	}
	if b.expired() {
		t.Fatal("budget expired at 50ms of 100ms")
	}

	// Exactly at the deadline is not yet expired; one tick later is.
	clk.Advance(50 * time.Millisecond)
	if b.expired() {
		t.Fatal("budget expired exactly at the deadline; want strictly after")
	}
	clk.Advance(time.Nanosecond)
	if !b.expired() {
		t.Fatal("budget not expired after the deadline")
	}

	// stop clears the stopwatch; an expired-then-stopped budget is not expired.
	b.stop()
	if b.expired() || !b.expiresAt.IsZero() {
		t.Fatalf("stop(): expired=%v expiresAt=%v, want false/zero", b.expired(), b.expiresAt)
	}

	// recordProgress resets attempts, flags progress once, and restarts the
	// stopwatch only if the writer is still active.
	b.attempts = 7
	b.recordProgress(false)
	if b.attempts != 0 || !b.expiresAt.IsZero() {
		t.Fatalf("recordProgress(false): attempts=%d expiresAt=%v, want 0/zero", b.attempts, b.expiresAt)
	}
	if !b.consumeProgress() || b.consumeProgress() {
		t.Fatal("consumeProgress() should report true exactly once per recordProgress")
	}
	b.recordProgress(true)
	if want := clk.Now().Add(100 * time.Millisecond); !b.expiresAt.Equal(want) {
		t.Fatalf("recordProgress(true): expiresAt = %v, want %v", b.expiresAt, want)
	}

	// A zero deadline disables the budget entirely.
	disabled := testBudget(clk, 0)
	disabled.start()
	disabled.recordProgress(true)
	if !disabled.expiresAt.IsZero() || disabled.expired() {
		t.Fatalf("disabled budget: expiresAt=%v expired=%v, want zero/false", disabled.expiresAt, disabled.expired())
	}

	// A nil clock falls back to time.Now.
	wallClock := chunkRetryBudget{deadline: time.Hour}
	wallClock.start()
	if wallClock.expiresAt.IsZero() || wallClock.expired() {
		t.Fatalf("nil clock: expiresAt=%v expired=%v", wallClock.expiresAt, wallClock.expired())
	}
}

// TestGRPCWriter_AwaitingFirstAck checks that the first completion at offset
// 0 is processed but not counted as progress, and that the same offset is
// then dropped as a duplicate.
func TestGRPCWriter_AwaitingFirstAck(t *testing.T) {
	var progressCalls []int64
	w := &gRPCWriter{
		budget:           testBudget(newFakeClock(), time.Second),
		awaitingFirstAck: true,
		buf:              make([]byte, 0, 100),
		writeQuantum:     100,
		chunkSize:        100,
		setSize:          func(int64) {},
		progress:         func(n int64) { progressCalls = append(progressCalls, n) },
		setObj:           func(*ObjectAttrs) {},
	}

	w.handleCompletion(gRPCBidiWriteCompletion{flushOffset: 0})
	if w.awaitingFirstAck {
		t.Fatal("awaitingFirstAck still set after the first completion")
	}
	if len(progressCalls) != 1 || progressCalls[0] != 0 {
		t.Fatalf("progress calls after first 0-offset ack = %v, want [0]", progressCalls)
	}
	if w.budget.consumeProgress() {
		t.Fatal("a 0-offset first ack must not count as forward progress")
	}

	// The same offset again is a duplicate and must be dropped.
	w.handleCompletion(gRPCBidiWriteCompletion{flushOffset: 0})
	if len(progressCalls) != 1 {
		t.Fatalf("duplicate 0-offset ack was processed; progress calls = %v", progressCalls)
	}

	// Strict progress past the confirmed offset is still recorded.
	w.buf = w.buf[:50]
	w.bufUnsentIdx = 50
	w.maxSentOffset = 50
	w.handleCompletion(gRPCBidiWriteCompletion{flushOffset: 50})
	if !w.budget.consumeProgress() {
		t.Fatal("expected progress after the confirmed offset advanced 0 -> 50")
	}
	if w.bufBaseOffset != 50 || len(w.buf) != 0 {
		t.Fatalf("buffer not cleared after full ack: base=%d len=%d", w.bufBaseOffset, len(w.buf))
	}
}

// TestGRPCWriter_ZeroByteFlushWaitsForFirstAck checks that a Flush issued
// before any data has been acked blocks until the server's first completion.
func TestGRPCWriter_ZeroByteFlushWaitsForFirstAck(t *testing.T) {
	requests := make(chan gRPCBidiWriteRequest, 1)
	completions := make(chan gRPCBidiWriteCompletion, 1)
	cs := gRPCWriterCommandHandleChans{requests: requests, requestAcks: make(chan struct{}), completions: completions}
	w := &gRPCWriter{
		budget:           testBudget(newFakeClock(), time.Second),
		awaitingFirstAck: true,
		buf:              make([]byte, 0, 100),
		writeQuantum:     100,
		chunkSize:        100,
		setSize:          func(int64) {},
		progress:         func(int64) {},
		setObj:           func(*ObjectAttrs) {},
		streamSender:     &instantFailSender{errResult: errors.New("stream closed")},
	}
	flush := &gRPCWriterCommandFlush{done: make(chan int64, 1)}

	errCh := make(chan error, 1)
	go func() { errCh <- flush.handle(w, cs) }()

	req := <-requests
	if !req.flush || len(req.buf) != 0 || req.offset != 0 {
		t.Fatalf("flush request = %+v, want empty flush at offset 0", req)
	}
	select {
	case err := <-errCh:
		t.Fatalf("Flush returned %v before the server acked anything", err)
	case <-time.After(50 * time.Millisecond):
	}

	completions <- gRPCBidiWriteCompletion{flushOffset: 0}
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("Flush returned %v after the 0-offset ack", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Flush did not return after the 0-offset ack")
	}
	if got := <-flush.done; got != 0 {
		t.Fatalf("Flush reported offset %d, want 0", got)
	}
	if w.awaitingFirstAck {
		t.Fatal("awaitingFirstAck still set after the ack")
	}
}

type fakeBidiWriteObjectStream struct {
	grpc.ClientStream
	ctx       context.Context
	sent      chan *storagepb.BidiWriteObjectRequest
	responses chan *storagepb.BidiWriteObjectResponse
}

func (s *fakeBidiWriteObjectStream) Context() context.Context {
	return s.ctx
}

func (s *fakeBidiWriteObjectStream) Send(req *storagepb.BidiWriteObjectRequest) error {
	select {
	case s.sent <- proto.CloneOf(req):
		return nil
	case <-s.ctx.Done():
		return s.ctx.Err()
	}
}

func (s *fakeBidiWriteObjectStream) Recv() (*storagepb.BidiWriteObjectResponse, error) {
	select {
	case resp, ok := <-s.responses:
		if !ok {
			return nil, io.EOF
		}
		return resp, nil
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	}
}

func (s *fakeBidiWriteObjectStream) CloseSend() error {
	return nil
}

// TestGRPCWriter_FlushWaitsForPersistedSizeAndConsumesIntermediateResponses
// verifies that Flush sends Flush and StateLookup on BidiWriteObjectRequest and
// waits across intermediate WriteHandle-only and partial PersistedSize
// responses until PersistedSize reaches flushTarget.
func TestGRPCWriter_FlushWaitsForPersistedSizeAndConsumesIntermediateResponses(t *testing.T) {
	stream := &fakeBidiWriteObjectStream{
		ctx:       t.Context(),
		sent:      make(chan *storagepb.BidiWriteObjectRequest, 4),
		responses: make(chan *storagepb.BidiWriteObjectResponse),
	}
	sender := &gRPCAppendBidiWriteBufferSender{
		firstMessage: &storagepb.BidiWriteObjectRequest{
			FirstMessage: &storagepb.BidiWriteObjectRequest_WriteObjectSpec{
				WriteObjectSpec: &storagepb.WriteObjectSpec{
					Resource: &storagepb.Object{
						Bucket: "projects/_/buckets/b",
						Name:   "o",
					},
					Appendable: proto.Bool(true),
				},
			},
		},
		disableAutoChecksum: true,
	}

	requests := make(chan gRPCBidiWriteRequest, 2)
	requestAcks := make(chan struct{})
	completions := make(chan gRPCBidiWriteCompletion, 4)
	senderChans := gRPCBufSenderChans{
		requests:    requests,
		requestAcks: requestAcks,
		completions: completions,
	}
	cmdChans := gRPCWriterCommandHandleChans{
		requests:    requests,
		requestAcks: requestAcks,
		completions: completions,
	}

	streamDone := make(chan struct{})
	go func() {
		defer close(streamDone)
		sender.handleStream(stream, senderChans, true)
	}()

	payload := bytes.Repeat([]byte("a"), 100)
	progress := newProgressRecorder()
	w := &gRPCWriter{
		budget:           testBudget(newFakeClock(), time.Second),
		awaitingFirstAck: true,
		buf:              append(make([]byte, 0, 100), payload...),
		writeQuantum:     100,
		chunkSize:        100,
		setSize:          func(int64) {},
		progress:         progress.report,
		setObj:           func(*ObjectAttrs) {},
		streamSender:     sender,
	}
	flush := &gRPCWriterCommandFlush{done: make(chan int64, 1)}

	errCh := make(chan error, 1)
	go func() { errCh <- flush.handle(w, cmdChans) }()

	var wireReq *storagepb.BidiWriteObjectRequest
	select {
	case wireReq = <-stream.sent:
	case <-time.After(5 * time.Second):
		t.Fatal("Flush did not send a BidiWriteObjectRequest")
	}
	if !wireReq.GetFlush() || !wireReq.GetStateLookup() || wireReq.GetFinishWrite() {
		t.Fatalf("Flush BidiWriteObjectRequest flags = (Flush=%v, StateLookup=%v, FinishWrite=%v), want (true, true, false)",
			wireReq.GetFlush(), wireReq.GetStateLookup(), wireReq.GetFinishWrite())
	}
	if wireReq.GetWriteOffset() != 0 {
		t.Fatalf("Flush BidiWriteObjectRequest WriteOffset = %d, want 0", wireReq.GetWriteOffset())
	}
	if got := wireReq.GetChecksummedData().GetContent(); !bytes.Equal(got, payload) {
		t.Fatalf("Flush BidiWriteObjectRequest Content len = %d, want %d", len(got), len(payload))
	}

	// 1. Intermediate response carrying only a WriteHandle (no WriteStatus)
	// must update the session WriteHandle without unblocking Flush.
	wantHandle := []byte("intermediate-handle")
	stream.responses <- &storagepb.BidiWriteObjectResponse{
		WriteHandle: &storagepb.BidiWriteHandle{Handle: wantHandle},
	}
	select {
	case err := <-errCh:
		t.Fatalf("Flush.handle() returned %v after WriteHandle-only response, want still waiting", err)
	case <-time.After(50 * time.Millisecond):
	}

	// 2. Intermediate response reporting partial PersistedSize (< 100) must
	// advance progress to 40 while keeping Flush waiting for 100.
	stream.responses <- &storagepb.BidiWriteObjectResponse{
		WriteStatus: &storagepb.BidiWriteObjectResponse_PersistedSize{PersistedSize: 40},
	}
	progress.waitFor(t, 40)
	select {
	case err := <-errCh:
		t.Fatalf("Flush.handle() returned %v after partial PersistedSize=40, want still waiting for 100", err)
	default:
	}

	// 3. Final response reaching flushTarget (PersistedSize == 100) must
	// unblock Flush and report offset 100.
	stream.responses <- &storagepb.BidiWriteObjectResponse{
		WriteStatus: &storagepb.BidiWriteObjectResponse_PersistedSize{PersistedSize: 100},
	}
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("Flush.handle() = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Flush.handle() did not return after PersistedSize=100 response")
	}
	if got := <-flush.done; got != 100 {
		t.Errorf("Flush offset = %d, want 100", got)
	}
	if w.bufBaseOffset != 100 || len(w.buf) != 0 {
		t.Errorf("writer buffer state after Flush = (base=%d, len=%d), want (100, 0)", w.bufBaseOffset, len(w.buf))
	}

	close(requests)
	close(stream.responses)
	<-streamDone

	if got := sender.firstMessage.GetAppendObjectSpec().GetWriteHandle().GetHandle(); !bytes.Equal(got, wantHandle) {
		t.Errorf("AppendObjectSpec.WriteHandle = %q, want %q", got, wantHandle)
	}
}

// time.Timer.Stop cannot cancel a callback that has already started, so a
// callback blocked on the watchdog's mutex can run after the timer was
// re-armed. It must not trip a stall for the new arming. The race is not
// reproducible with real timers, so the test calls fire with a stale
// generation directly.
func TestWriteStallWatchdog_StaleCallbackIgnored(t *testing.T) {
	stalls := 0
	w := newWriteStallWatchdog(time.Hour, "", func(string) { stalls++ })
	defer w.stop()
	currentGen := func() uint64 {
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.gen
	}

	w.resume()
	stale := currentGen()
	w.reset()
	w.fire(stale)
	if w.isStalled() {
		t.Fatal("callback armed before reset() tripped a stall")
	}

	stale = currentGen()
	w.pause()
	w.resume()
	w.fire(stale)
	if w.isStalled() {
		t.Fatal("callback armed before pause() and resume() tripped a stall")
	}

	w.fire(currentGen())
	if !w.isStalled() || stalls != 1 {
		t.Fatalf("current callback: isStalled() = %v, stalls = %d; want true, 1", w.isStalled(), stalls)
	}
}

type hangingConnectSender struct {
	errResult error
}

func (s *hangingConnectSender) connect(ctx context.Context, cs gRPCBufSenderChans, opts ...gax.CallOption) {
	<-ctx.Done()
	s.errResult = ctx.Err()
	close(cs.completions)
}

func (s *hangingConnectSender) err() error {
	return s.errResult
}

func (s *hangingConnectSender) canResumeSession() bool { return false }

// hangingStartSender hangs in connect like a resumable sender whose
// StartResumableWrite call never returns.
type hangingStartSender struct {
	hangingConnectSender
}

func (s *hangingStartSender) connectStage() string { return "StartResumableWrite" }

func TestGRPCResumableBidiWriteBufferSender_ConnectStage(t *testing.T) {
	start := &gRPCResumableBidiWriteBufferSender{startWriteRequest: &storagepb.StartResumableWriteRequest{}}
	if got := start.connectStage(); got != "StartResumableWrite" {
		t.Errorf("new session: connectStage() = %q, want StartResumableWrite", got)
	}
	resume := &gRPCResumableBidiWriteBufferSender{upid: "upload-id"}
	if got := resume.connectStage(); got != "QueryWriteStatus" {
		t.Errorf("resumed session: connectStage() = %q, want QueryWriteStatus", got)
	}
}

type hangingDataSender struct {
	errResult error
}

func (s *hangingDataSender) connect(ctx context.Context, cs gRPCBufSenderChans, opts ...gax.CallOption) {
	go func() {
		defer close(cs.completions)
		for {
			select {
			case <-ctx.Done():
				s.errResult = ctx.Err()
				return
			case r, ok := <-cs.requests:
				if !ok {
					return
				}
				if r.requestAck {
					select {
					case cs.requestAcks <- struct{}{}:
					case <-ctx.Done():
						s.errResult = ctx.Err()
						return
					}
				}
				// Intentionally do not send completions to simulate a stall on data.
			}
		}
	}()
}

func (s *hangingDataSender) err() error {
	return s.errResult
}

func (s *hangingDataSender) canResumeSession() bool { return false }

func TestGRPCWriter_ChunkTransferTimeout_Stage1_Stall(t *testing.T) {
	ctx := context.Background()
	timeout := 50 * time.Millisecond
	sender := &hangingConnectSender{}

	w := &gRPCWriter{
		chunkTransferTimeout: timeout,
		streamSender:         sender,
		settings:             &settings{},
		writesChan:           make(chan gRPCWriterCommand, 1),
	}

	start := time.Now()
	err := w.writeLoop(ctx)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected stall error, got nil")
	}
	if !errors.Is(err, errStallTimeout) {
		t.Fatalf("expected errStallTimeout, got: %v", err)
	}
	if !strings.Contains(err.Error(), "BidiWriteObject exceeded 50ms") {
		t.Fatalf("unexpected error message: %v", err)
	}
	if elapsed < timeout {
		t.Fatalf("expected writeLoop to wait at least %v, but returned in %v", timeout, elapsed)
	}
}

func TestGRPCWriter_ChunkTransferTimeout_DataStall(t *testing.T) {
	ctx := context.Background()
	timeout := 50 * time.Millisecond
	sender := &hangingDataSender{}

	w := &gRPCWriter{
		chunkTransferTimeout: timeout,
		streamSender:         sender,
		settings:             &settings{},
		chunkSize:            100,
		writeQuantum:         100,
		buf:                  make([]byte, 100),
		bufBaseOffset:        0,
		bufUnsentIdx:         0,
		awaitingFirstAck:     true,
		sendableUnits:        1,
		writesChan:           make(chan gRPCWriterCommand, 1),
	}

	start := time.Now()
	err := w.writeLoop(ctx)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected stall error, got nil")
	}
	if !errors.Is(err, errStallTimeout) {
		t.Fatalf("expected errStallTimeout, got: %v", err)
	}
	if elapsed < timeout {
		t.Fatalf("expected writeLoop to wait at least %v, but returned in %v", timeout, elapsed)
	}
}

func TestGRPCWriter_ChunkTransferTimeout_Telemetry(t *testing.T) {
	ctx := context.Background()
	timeout := 40 * time.Millisecond
	sender := &hangingStartSender{}

	mr := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(mr))
	defer provider.Shutdown(ctx)

	cfg := storageConfig{
		enableOtelMetrics:      true,
		enableOtelDebugMetrics: true,
		meterProvider:          provider,
	}

	cm, _, err := initMetrics(ctx, "project-id", "GRPC", &cfg)
	if err != nil {
		t.Fatalf("initMetrics: %v", err)
	}

	state := &metricsState{metrics: cm}
	target := "storage.googleapis.com"
	state.target.Store(&target)
	ctxWithMetrics := contextWithMetricsState(ctx, state)

	w := &gRPCWriter{
		preRunCtx:            ctxWithMetrics,
		c:                    &grpcStorageClient{metrics: cm},
		chunkTransferTimeout: timeout,
		streamSender:         sender,
		settings:             &settings{},
		writesChan:           make(chan gRPCWriterCommand, 1),
	}

	err = w.writeLoop(ctxWithMetrics)
	var stallErr *stallTimeoutError
	if !errors.As(err, &stallErr) {
		t.Fatalf("expected stallTimeoutError, got: %v", err)
	}
	if stallErr.stage != "StartResumableWrite" {
		t.Errorf("stallTimeoutError.stage = %q, want StartResumableWrite", stallErr.stage)
	}

	var rm metricdata.ResourceMetrics
	if err := mr.Collect(ctx, &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}

	found := false
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name == "gcp.storage.client.stall.duration" {
				found = true
				hist := m.Data.(metricdata.Histogram[float64])
				if len(hist.DataPoints) == 0 {
					t.Fatalf("expected data points, got 0")
				}
				dp := hist.DataPoints[0]
				if dp.Sum != timeout.Seconds() {
					t.Errorf("expected sum %v, got %v", timeout.Seconds(), dp.Sum)
				}
				if getHistAttr(dp, "rpc.method") != "google.storage.v2.Storage/StartResumableWrite" {
					t.Errorf("expected rpc.method google.storage.v2.Storage/StartResumableWrite, got %v", getHistAttr(dp, "rpc.method"))
				}
				if getHistAttr(dp, "gcp.storage.operation") != "WriteObject" {
					t.Errorf("expected gcp.storage.operation WriteObject, got %v", getHistAttr(dp, "gcp.storage.operation"))
				}
				if getHistAttr(dp, "rpc.system.name") != "grpc" {
					t.Errorf("expected rpc.system.name grpc, got %v", getHistAttr(dp, "rpc.system.name"))
				}
				if getHistAttr(dp, "server.address") != "storage.googleapis.com" {
					t.Errorf("expected server.address storage.googleapis.com, got %v", getHistAttr(dp, "server.address"))
				}
				if getHistAttr(dp, "network.path") != "unknown" {
					t.Errorf("expected network.path unknown, got %v", getHistAttr(dp, "network.path"))
				}
			}
		}
	}
	if !found {
		t.Errorf("metric gcp.storage.client.stall.duration not found")
	}
}

// slowAckSender acknowledges flushes in order, each ackDelay after the
// previous one, like a slow but live server.
type slowAckSender struct {
	ackDelay  time.Duration
	errResult error
}

func (s *slowAckSender) connect(ctx context.Context, cs gRPCBufSenderChans, opts ...gax.CallOption) {
	flushed := make(chan gRPCBidiWriteCompletion, 64)
	go func() {
		defer close(flushed)
		for {
			select {
			case <-ctx.Done():
				return
			case r, ok := <-cs.requests:
				if !ok {
					return
				}
				if r.requestAck {
					cs.requestAcks <- struct{}{}
				}
				if r.flush {
					flushed <- ackFor(r)
				}
			}
		}
	}()
	go func() {
		defer close(cs.completions)
		for c := range flushed {
			select {
			case <-time.After(s.ackDelay):
			case <-ctx.Done():
				s.errResult = ctx.Err()
				return
			}
			select {
			case cs.completions <- c:
			case <-ctx.Done():
				s.errResult = ctx.Err()
				return
			}
		}
	}()
}

func (s *slowAckSender) err() error             { return s.errResult }
func (s *slowAckSender) canResumeSession() bool { return false }

// A Write spanning several chunks keeps the watchdog armed until its last
// flush is acknowledged. The acks together take longer than the timeout, so
// the upload succeeds only if each ack restarts the timer.
func TestGRPCWriter_ChunkTransferTimeout_ProgressAdvancesTimer(t *testing.T) {
	ctx := context.Background()
	timeout := 100 * time.Millisecond
	const chunkSize, chunks = 50, 5
	sender := &slowAckSender{ackDelay: 40 * time.Millisecond}
	allAcked := make(chan struct{})

	w := &gRPCWriter{
		chunkTransferTimeout: timeout,
		streamSender:         sender,
		settings:             &settings{},
		chunkSize:            chunkSize,
		writeQuantum:         chunkSize,
		awaitingFirstAck:     true,
		sendableUnits:        2,
		writesChan:           make(chan gRPCWriterCommand, 1),
		setSize:              func(int64) {},
		progress: func(n int64) {
			if n == chunkSize*chunks {
				close(allAcked)
			}
		},
		setObj: func(*ObjectAttrs) {},
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- w.writeLoop(ctx)
	}()

	start := time.Now()
	w.writesChan <- &gRPCWriterCommandWrite{p: make([]byte, chunkSize*chunks), done: make(chan struct{})}
	select {
	case <-allAcked:
	case err := <-errCh:
		t.Fatalf("writeLoop returned %v before every chunk was acknowledged", err)
	}
	if elapsed := time.Since(start); elapsed <= timeout {
		t.Fatalf("acks took %v; they must span more than the %v timeout", elapsed, timeout)
	}

	w.writesChan <- &gRPCWriterCommandClose{}
	if err := <-errCh; err != nil {
		t.Fatalf("expected nil error on progress, got: %v", err)
	}
}

func TestGRPCWriter_ChunkTransferTimeout_PausedOnIdle(t *testing.T) {
	ctx := context.Background()
	timeout := 50 * time.Millisecond
	sender := &mockSender{respondToAllData: true}
	acked := make(chan struct{})

	w := &gRPCWriter{
		chunkTransferTimeout: timeout,
		streamSender:         sender,
		settings:             &settings{},
		chunkSize:            100,
		writeQuantum:         50,
		buf:                  nil,
		bufBaseOffset:        0,
		bufUnsentIdx:         0,
		awaitingFirstAck:     true,
		sendableUnits:        2,
		writesChan:           make(chan gRPCWriterCommand, 1),
		setSize:              func(int64) {},
		progress: func(n int64) {
			if n == 50 {
				close(acked)
			}
		},
		setObj: func(*ObjectAttrs) {},
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- w.writeLoop(ctx)
	}()

	// 1. Write 50 bytes and wait for it to be acked.
	done := make(chan struct{})
	w.writesChan <- &gRPCWriterCommandWrite{p: make([]byte, 50), done: done}
	<-done
	<-acked

	// Writer is now idle waiting for caller's next Write().
	// Sleep 80ms (> 50ms timeout). Watchdog must be paused so no stall occurs.
	time.Sleep(80 * time.Millisecond)

	// 2. Write another 50 bytes. Watchdog resumes and acks.
	done2 := make(chan struct{})
	w.writesChan <- &gRPCWriterCommandWrite{p: make([]byte, 50), done: done2}
	<-done2

	w.writesChan <- &gRPCWriterCommandClose{err: nil}
	err := <-errCh
	if err != nil {
		t.Fatalf("expected success, got error: %v", err)
	}
}

// flushOnlyAckSender acknowledges persisted bytes only in response to flush
// requests, as GCS does.
type flushOnlyAckSender struct {
	mu        sync.Mutex
	errResult error
}

func (s *flushOnlyAckSender) connect(ctx context.Context, cs gRPCBufSenderChans, opts ...gax.CallOption) {
	s.mu.Lock()
	s.errResult = nil
	s.mu.Unlock()
	go func() {
		defer close(cs.completions)
		setErr := func() {
			s.mu.Lock()
			s.errResult = ctx.Err()
			s.mu.Unlock()
		}
		for {
			select {
			case <-ctx.Done():
				setErr()
				return
			case r, ok := <-cs.requests:
				if !ok {
					return
				}
				if r.requestAck {
					select {
					case cs.requestAcks <- struct{}{}:
					case <-ctx.Done():
						setErr()
						return
					}
					continue
				}
				if !r.flush {
					continue
				}
				select {
				case cs.completions <- ackFor(r):
				case <-ctx.Done():
					setErr()
					return
				}
			}
		}
	}()
}

func (s *flushOnlyAckSender) err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.errResult
}

func (s *flushOnlyAckSender) canResumeSession() bool { return false }

// unresponsiveSender accepts requests but never acknowledges data, and keeps
// the stream open until its context is cancelled.
type unresponsiveSender struct {
	mu        sync.Mutex
	errResult error
}

func (s *unresponsiveSender) connect(ctx context.Context, cs gRPCBufSenderChans, opts ...gax.CallOption) {
	go func() {
		defer close(cs.completions)
		setErr := func() {
			s.mu.Lock()
			s.errResult = ctx.Err()
			s.mu.Unlock()
		}
		requests := cs.requests
		for {
			select {
			case <-ctx.Done():
				setErr()
				return
			case r, ok := <-requests:
				if !ok {
					// Half-closed by the client; keep the stream open.
					requests = nil
					continue
				}
				if r.requestAck {
					select {
					case cs.requestAcks <- struct{}{}:
					case <-ctx.Done():
						setErr()
						return
					}
				}
			}
		}
	}()
}

func (s *unresponsiveSender) err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.errResult
}

func (s *unresponsiveSender) canResumeSession() bool { return false }

// A non-flush quantum is never acknowledged by GCS. If the application is slow
// to fill the rest of the chunk, nothing is outstanding on the server and the
// watchdog must not fire.
func TestGRPCWriter_ChunkTransferTimeout_SlowProducerMidChunk(t *testing.T) {
	for _, appendable := range []bool{false, true} {
		t.Run(fmt.Sprintf("append=%v", appendable), func(t *testing.T) {
			timeout := 50 * time.Millisecond
			w := &gRPCWriter{
				chunkTransferTimeout: timeout,
				streamSender:         &flushOnlyAckSender{},
				settings:             &settings{},
				append:               appendable,
				chunkSize:            100,
				writeQuantum:         50,
				sendableUnits:        2,
				awaitingFirstAck:     true,
				writesChan:           make(chan gRPCWriterCommand, 1),
				setSize:              func(int64) {},
				progress:             func(int64) {},
				setObj:               func(*ObjectAttrs) {},
			}
			errCh := make(chan error, 1)
			go func() { errCh <- w.writeLoop(context.Background()) }()

			// Sends one non-flush quantum.
			done := make(chan struct{})
			w.writesChan <- &gRPCWriterCommandWrite{p: make([]byte, 50), done: done}
			<-done
			time.Sleep(4 * timeout)

			// Completes the chunk, which sends a flush.
			done2 := make(chan struct{})
			w.writesChan <- &gRPCWriterCommandWrite{p: make([]byte, 50), done: done2}
			select {
			case <-done2:
			case err := <-errCh:
				t.Fatalf("writeLoop exited while waiting on the application: %v", err)
			case <-time.After(5 * time.Second):
				t.Fatal("write did not complete")
			}

			w.writesChan <- &gRPCWriterCommandClose{}
			if err := <-errCh; err != nil {
				t.Fatalf("writeLoop: %v", err)
			}
		})
	}
}

func TestGRPCWriter_ChunkTransferTimeout_FinalRequest(t *testing.T) {
	timeout := 30 * time.Millisecond
	tests := []struct {
		name             string
		forceOneShot     bool
		append           bool
		bufLen           int
		awaitingFirstAck bool
		wantStall        bool
	}{
		{
			name:             "Oneshot_NotArmed",
			forceOneShot:     true,
			bufLen:           10,
			awaitingFirstAck: true,
			wantStall:        false,
		},
		{
			name:             "Resumable_Armed",
			bufLen:           10,
			awaitingFirstAck: true,
			wantStall:        true,
		},
		{
			name:             "Resumable_NoNewBytes_Armed",
			bufLen:           0,
			awaitingFirstAck: false,
			wantStall:        true,
		},
		{
			// gatherFirstBuffer sets forceOneShot for appendable objects closed
			// before the buffer fills, but they still use the appendable sender.
			name:             "AppendableClosedBeforeChunkFills_Armed",
			forceOneShot:     true,
			append:           true,
			bufLen:           10,
			awaitingFirstAck: true,
			wantStall:        true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*timeout)
			defer cancel()
			w := &gRPCWriter{
				chunkTransferTimeout: timeout,
				streamSender:         &unresponsiveSender{},
				settings:             &settings{},
				forceOneShot:         tt.forceOneShot,
				append:               tt.append,
				chunkSize:            100,
				writeQuantum:         50,
				sendableUnits:        2,
				buf:                  make([]byte, tt.bufLen, 100),
				awaitingFirstAck:     tt.awaitingFirstAck,
				writesChan:           make(chan gRPCWriterCommand, 1),
				currentCommand:       &gRPCWriterCommandClose{},
				setSize:              func(int64) {},
				progress:             func(int64) {},
				setObj:               func(*ObjectAttrs) {},
			}

			err := w.writeLoop(ctx)
			if got := errors.Is(err, errStallTimeout); got != tt.wantStall {
				t.Fatalf("writeLoop() = %v, want stall: %v", err, tt.wantStall)
			}
			if !tt.wantStall && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("writeLoop() = %v, want context.DeadlineExceeded", err)
			}
		})
	}
}

// delayedCloseSender acks every request like mockSender but delays closing the
// completions channel, modelling a slow stream teardown after the final ack.
type delayedCloseSender struct {
	mockSender
	closeDelay time.Duration
	// cancelled reports whether the attempt context was cancelled before the
	// completions channel was closed.
	cancelled bool
}

func (s *delayedCloseSender) connect(ctx context.Context, cs gRPCBufSenderChans, opts ...gax.CallOption) {
	inner := make(chan gRPCBidiWriteCompletion, cap(cs.completions))
	s.mockSender.connect(ctx, gRPCBufSenderChans{cs.requests, cs.requestAcks, inner}, opts...)
	go func() {
		for c := range inner {
			cs.completions <- c
		}
		time.Sleep(s.closeDelay) // teardown slower than the watchdog
		s.cancelled = ctx.Err() != nil
		close(cs.completions)
	}()
}

func TestGRPCWriter_ChunkTransferTimeout_SlowTeardownIsNotAStall(t *testing.T) {
	ctx := context.Background()
	timeout := 50 * time.Millisecond
	sender := &delayedCloseSender{
		mockSender: mockSender{respondToAllData: true},
		closeDelay: 4 * timeout,
	}

	// Appendable and not finalized on close, so the final ack carries no
	// resource.
	w := &gRPCWriter{
		append:               true,
		finalizeOnClose:      false,
		chunkTransferTimeout: timeout,
		streamSender:         sender,
		settings:             &settings{},
		chunkSize:            100,
		writeQuantum:         50,
		awaitingFirstAck:     true,
		sendableUnits:        2,
		writesChan:           make(chan gRPCWriterCommand, 1),
		setSize:              func(int64) {},
		progress:             func(int64) {},
		setObj:               func(*ObjectAttrs) {},
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- w.writeLoop(ctx)
	}()

	done := make(chan struct{})
	w.writesChan <- &gRPCWriterCommandWrite{p: make([]byte, 50), done: done}
	<-done
	w.writesChan <- &gRPCWriterCommandClose{}
	if err := <-errCh; err != nil {
		t.Fatalf("clean close with all bytes acked returned %v; want nil", err)
	}
	if sender.cancelled {
		t.Error("watchdog cancelled the attempt during stream teardown")
	}
}

func TestGRPCWriter_ChunkTransferTimeout_RetryPolicy(t *testing.T) {
	stallErr := &stallTimeoutError{timeout: time.Millisecond, stage: "BidiWriteObject"}
	transientErr := status.Error(codes.Unavailable, "transient unavailable")
	rejectAll := func(error, *RetryContext) bool { return false }

	tests := []struct {
		name         string
		policy       RetryPolicy
		shouldRetry  func(error, *RetryContext) bool
		idempotent   bool
		canResume    bool
		firstErr     error
		wantAttempts int
	}{
		{
			name:         "CustomErrorFuncRejectsStall_Retried",
			policy:       RetryAlways,
			shouldRetry:  rejectAll,
			canResume:    true,
			firstErr:     stallErr,
			wantAttempts: 2,
		},
		{
			name:         "CustomErrorFuncRejectsOtherError_NotRetried",
			policy:       RetryAlways,
			shouldRetry:  rejectAll,
			canResume:    true,
			firstErr:     transientErr,
			wantAttempts: 1,
		},
		{
			name:         "RetryIdempotent_WithPreconditions_CustomErrorFunc_Retried",
			policy:       RetryIdempotent,
			shouldRetry:  rejectAll,
			idempotent:   true,
			firstErr:     stallErr,
			wantAttempts: 2,
		},
		{
			name:         "RetryIdempotent_NoPreconditions_BeforeSession_NotRetried",
			policy:       RetryIdempotent,
			firstErr:     stallErr,
			wantAttempts: 1,
		},
		{
			name:         "RetryIdempotent_NoPreconditions_AfterSession_Retried",
			policy:       RetryIdempotent,
			canResume:    true,
			firstErr:     stallErr,
			wantAttempts: 2,
		},
		{
			name:         "RetryNever_NotRetried",
			policy:       RetryNever,
			canResume:    true,
			firstErr:     stallErr,
			wantAttempts: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := &gRPCWriter{
				streamSender: &instantFailSender{canResume: tt.canResume},
				settings: &settings{
					idempotent: tt.idempotent,
					retry: &retryConfig{
						policy:      tt.policy,
						shouldRetry: tt.shouldRetry,
						backoff: &gax.Backoff{
							Initial:    time.Millisecond,
							Max:        5 * time.Millisecond,
							Multiplier: 1.1,
						},
					},
				},
			}

			calls := 0
			err := run(context.Background(), func(ctx context.Context) error {
				calls++
				if calls == 1 {
					return tt.firstErr
				}
				return nil
			}, w.writerRetryConfig(), w.settings.idempotent, withOperation("WriteObject"))

			if wantErr := tt.wantAttempts == 1; (err != nil) != wantErr {
				t.Fatalf("run() error = %v, wantErr %v", err, wantErr)
			}
			if calls != tt.wantAttempts {
				t.Fatalf("got %d attempts, want %d", calls, tt.wantAttempts)
			}
		})
	}
}

type scriptedStallSender struct {
	mu           sync.Mutex
	attempts     int
	stallAttempt map[int]bool
	sendDelay    time.Duration
	errResult    error
}

func (s *scriptedStallSender) connect(ctx context.Context, cs gRPCBufSenderChans, opts ...gax.CallOption) {
	s.mu.Lock()
	s.attempts++
	attempt := s.attempts
	shouldStall := s.stallAttempt[attempt]
	delay := s.sendDelay
	s.errResult = nil
	s.mu.Unlock()

	go func() {
		defer close(cs.completions)
		for {
			select {
			case <-ctx.Done():
				s.mu.Lock()
				s.errResult = ctx.Err()
				s.mu.Unlock()
				return
			case r, ok := <-cs.requests:
				if !ok {
					return
				}
				if r.requestAck {
					select {
					case cs.requestAcks <- struct{}{}:
					case <-ctx.Done():
						s.mu.Lock()
						s.errResult = ctx.Err()
						s.mu.Unlock()
						return
					}
					continue
				}
				if shouldStall {
					<-ctx.Done()
					s.mu.Lock()
					s.errResult = ctx.Err()
					s.mu.Unlock()
					return
				}
				if delay > 0 {
					select {
					case <-time.After(delay):
					case <-ctx.Done():
						s.mu.Lock()
						s.errResult = ctx.Err()
						s.mu.Unlock()
						return
					}
				}
				select {
				case cs.completions <- ackFor(r):
				case <-ctx.Done():
					s.mu.Lock()
					s.errResult = ctx.Err()
					s.mu.Unlock()
					return
				}
			}
		}
	}()
}

func (s *scriptedStallSender) err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.errResult
}

func (s *scriptedStallSender) canResumeSession() bool { return false }

type funcSender struct {
	mu        sync.Mutex
	connectFn func(ctx context.Context, cs gRPCBufSenderChans) error
	errResult error
}

func (f *funcSender) connect(ctx context.Context, cs gRPCBufSenderChans, opts ...gax.CallOption) {
	go func() {
		defer close(cs.completions)
		err := f.connectFn(ctx, cs)
		f.mu.Lock()
		f.errResult = err
		f.mu.Unlock()
	}()
}

func (f *funcSender) err() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.errResult
}

func (f *funcSender) canResumeSession() bool { return false }

// closedStreamSender ends every stream cleanly as soon as it connects.
type closedStreamSender struct{}

func (closedStreamSender) connect(ctx context.Context, cs gRPCBufSenderChans, opts ...gax.CallOption) {
	close(cs.completions)
}
func (closedStreamSender) err() error             { return nil }
func (closedStreamSender) canResumeSession() bool { return false }

func TestGRPCWriter_CloseRequiresFinalAck(t *testing.T) {
	const size = 50
	obj := &storagepb.Object{Name: "obj", Size: size}
	finalizedObj := &storagepb.Object{Name: "obj", Size: size, FinalizeTime: timestamppb.Now()}
	tests := []struct {
		name            string
		append          bool
		finalizeOnClose bool
		// writeSize is the size of the Write; it defaults to size unless
		// noWrite is set.
		writeSize int
		noWrite   bool
		// endAt makes the sender end the stream cleanly without reading
		// further requests: on "connect", or once writeLoop has received
		// the "write" or "close" command.
		endAt       string
		streamErr   error
		completions []gRPCBidiWriteCompletion
		wantErr     bool
	}{
		{
			name:    "stream ends on connect",
			endAt:   "connect",
			wantErr: true,
		},
		{
			name:      "stream ends during write",
			writeSize: 100,
			endAt:     "write",
			wantErr:   true,
		},
		{
			name:    "stream ends before final request is read",
			endAt:   "close",
			wantErr: true,
		},
		{
			name:      "stream ends with io.EOF without ack",
			streamErr: io.EOF,
			wantErr:   true,
		},
		{
			name:    "zero-byte upload without ack",
			noWrite: true,
			wantErr: true,
		},
		{
			name:        "zero-byte upload with object",
			noWrite:     true,
			completions: []gRPCBidiWriteCompletion{{resource: &storagepb.Object{Name: "obj"}}},
		},
		{
			name:        "partial ack",
			completions: []gRPCBidiWriteCompletion{{flushOffset: size - 1}},
			wantErr:     true,
		},
		{
			name:        "ack without object",
			completions: []gRPCBidiWriteCompletion{{flushOffset: size}},
			wantErr:     true,
		},
		{
			name:        "ack with object",
			completions: []gRPCBidiWriteCompletion{{flushOffset: size, resource: obj}},
		},
		{
			name:        "unfinalized append ack without object",
			append:      true,
			completions: []gRPCBidiWriteCompletion{{flushOffset: size}},
		},
		{
			name:            "finalized append ack without object",
			append:          true,
			finalizeOnClose: true,
			completions:     []gRPCBidiWriteCompletion{{flushOffset: size}},
			wantErr:         true,
		},
		{
			name:            "finalized append ack with unfinalized object",
			append:          true,
			finalizeOnClose: true,
			completions:     []gRPCBidiWriteCompletion{{flushOffset: size, resource: obj}},
			wantErr:         true,
		},
		{
			name:            "finalized append ack with finalized object",
			append:          true,
			finalizeOnClose: true,
			completions:     []gRPCBidiWriteCompletion{{flushOffset: size, resource: finalizedObj}},
		},
		{
			name:            "finalized append ack with finalized object without size",
			append:          true,
			finalizeOnClose: true,
			completions: []gRPCBidiWriteCompletion{{resource: &storagepb.Object{
				Name:         "obj",
				FinalizeTime: timestamppb.Now(),
			}}},
		},
		{
			name:            "finalized append ack with finalized object and truncated size",
			append:          true,
			finalizeOnClose: true,
			completions: []gRPCBidiWriteCompletion{{
				flushOffset: size - 1,
				resource:    &storagepb.Object{Name: "obj", Size: size - 1, FinalizeTime: timestamppb.Now()},
			}},
			wantErr: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// release ends the stream for the command named by tc.endAt.
			release := make(chan struct{})
			var sender gRPCBidiWriteBufferSender = &funcSender{connectFn: func(ctx context.Context, cs gRPCBufSenderChans) error {
				if tc.endAt != "" {
					<-release
					return tc.streamErr
				}
				// Answer the final request with tc.completions, then end the
				// stream cleanly.
				for req := range cs.requests {
					if req.requestAck {
						cs.requestAcks <- struct{}{}
					}
					if !req.finishWrite {
						continue
					}
					for _, c := range tc.completions {
						select {
						case cs.completions <- c:
						case <-ctx.Done():
							return ctx.Err()
						}
					}
				}
				return tc.streamErr
			}}
			if tc.endAt == "connect" {
				sender = closedStreamSender{}
			}
			var gotObj *ObjectAttrs
			// Unbuffered channels fix the order of events: once writeLoop
			// receives a command, the next thing it waits on is delivering
			// that command's request.
			w := &gRPCWriter{
				append:           tc.append,
				finalizeOnClose:  tc.finalizeOnClose,
				streamSender:     sender,
				settings:         &settings{},
				buf:              make([]byte, 0, 200),
				chunkSize:        200,
				writeQuantum:     100,
				awaitingFirstAck: true,
				sendableUnits:    0,
				writesChan:       make(chan gRPCWriterCommand),
				setSize:          func(int64) {},
				progress:         func(int64) {},
				setObj:           func(o *ObjectAttrs) { gotObj = o },
			}

			var err error
			loopDone := make(chan struct{})
			go func() {
				defer close(loopDone)
				err = w.writeLoop(t.Context())
			}()
			// step hands cmd to writeLoop and reports whether it was taken.
			step := func(name string, cmd gRPCWriterCommand) bool {
				select {
				case w.writesChan <- cmd:
				case <-loopDone:
					return false
				}
				if tc.endAt == name {
					close(release)
				}
				return true
			}
			if !tc.noWrite {
				writeSize := tc.writeSize
				if writeSize == 0 {
					writeSize = size
				}
				done := make(chan struct{})
				if step("write", &gRPCWriterCommandWrite{p: make([]byte, writeSize), done: done}) {
					select {
					case <-done:
					case <-loopDone:
					}
				}
			}
			step("close", &gRPCWriterCommandClose{})
			<-loopDone

			sentObj := slices.ContainsFunc(tc.completions, func(c gRPCBidiWriteCompletion) bool { return c.resource != nil })
			if tc.wantErr {
				if !errors.Is(err, io.ErrUnexpectedEOF) {
					t.Fatalf("writeLoop() error = %v, wantErr %v", err, io.ErrUnexpectedEOF)
				}
				// Only an object returned by GCS may set the attrs.
				if gotObj != nil && !sentObj {
					t.Errorf("writeLoop() failed but set object attrs %+v", gotObj)
				}
				// The interrupted command must stay current so that a retry
				// completes it.
				if tc.endAt == "write" && w.currentCommand == nil {
					t.Error("writeLoop() dropped the interrupted command")
				}
				return
			}
			if err != nil {
				t.Fatalf("writeLoop() error = %v, wantErr nil", err)
			}
			if sentObj && gotObj == nil {
				t.Error("writeLoop() succeeded without setting object attrs")
			}
		})
	}
}

func TestGRPCWriter_TwoLayerStallAndRetryDeadline(t *testing.T) {
	t.Run("StallDetectedAndRecovered", func(t *testing.T) {
		ctx := context.Background()
		sender := &scriptedStallSender{
			stallAttempt: map[int]bool{1: true},
		}
		w := &gRPCWriter{
			preRunCtx:            ctx,
			chunkTransferTimeout: 40 * time.Millisecond,
			budget:               chunkRetryBudget{deadline: 500 * time.Millisecond},
			streamSender:         sender,
			settings: &settings{
				retry:      &retryConfig{backoff: &gax.Backoff{Initial: 5 * time.Millisecond}},
				idempotent: true,
			},
			chunkSize:        100,
			writeQuantum:     100,
			buf:              make([]byte, 100),
			bufBaseOffset:    0,
			bufUnsentIdx:     0,
			awaitingFirstAck: true,
			sendableUnits:    1,
			writesChan:       make(chan gRPCWriterCommand, 2),
			setSize:          func(int64) {},
			progress:         func(int64) {},
			setObj:           func(*ObjectAttrs) {},
		}
		w.writesChan <- &gRPCWriterCommandClose{err: nil}

		err := run(w.preRunCtx, func(ctx context.Context) error {
			w.lastErr = w.writeLoop(ctx)
			return w.lastErr
		}, w.writerRetryConfig(), w.settings.idempotent, withOperation("WriteObject"))
		if err != nil {
			t.Fatalf("expected stall recovery to succeed, got: %v", err)
		}
		sender.mu.Lock()
		gotAttempts := sender.attempts
		sender.mu.Unlock()
		if gotAttempts != 2 {
			t.Fatalf("expected 2 attempts (1 stall + 1 recovery), got %d", gotAttempts)
		}
	})

	t.Run("RepeatedStallsExhaustRetryDeadline", func(t *testing.T) {
		ctx := context.Background()
		sender := &scriptedStallSender{
			stallAttempt: map[int]bool{1: true, 2: true, 3: true, 4: true, 5: true, 6: true},
		}
		w := &gRPCWriter{
			preRunCtx:            ctx,
			chunkTransferTimeout: 40 * time.Millisecond,
			budget:               chunkRetryBudget{deadline: 110 * time.Millisecond},
			streamSender:         sender,
			settings: &settings{
				retry:      &retryConfig{backoff: &gax.Backoff{Initial: 5 * time.Millisecond}},
				idempotent: true,
			},
			chunkSize:        100,
			writeQuantum:     100,
			buf:              make([]byte, 100),
			bufBaseOffset:    0,
			bufUnsentIdx:     0,
			awaitingFirstAck: true,
			sendableUnits:    1,
			writesChan:       make(chan gRPCWriterCommand, 2),
			setSize:          func(int64) {},
			progress:         func(int64) {},
			setObj:           func(*ObjectAttrs) {},
		}

		err := run(w.preRunCtx, func(ctx context.Context) error {
			w.lastErr = w.writeLoop(ctx)
			return w.lastErr
		}, w.writerRetryConfig(), w.settings.idempotent, withOperation("WriteObject"))
		if err == nil {
			t.Fatal("expected retry deadline error, got nil")
		}
		var deadlineErr *chunkRetryDeadlineError
		if !errors.As(err, &deadlineErr) {
			t.Fatalf("expected chunkRetryDeadlineError, got: %v", err)
		}
		if !errors.Is(err, errStallTimeout) {
			t.Fatalf("expected the retry deadline error to wrap the last stall, got: %v", err)
		}
	})

	t.Run("ProgressResetsBothTimers", func(t *testing.T) {
		ctx := context.Background()
		// ChunkRetryDeadline is 120ms, ChunkTransferTimeout is 50ms.
		// Attempt 1 (Chunk 1): stalls (50ms) -> fails with errStallTimeout.
		// Attempt 2 (Chunk 1): succeeds and ACKs offset 100 -> resets ChunkRetryDeadline!
		// Attempt 2 then receives Chunk 2 (offset 100..200), which we stall on Attempt 2 by failing after offset 100.
		// Instead, we can drive two writes sequentially where Attempt 1 stalls (50ms), Attempt 2 succeeds on Chunk 1 (100 bytes),
		// and then stalls on Chunk 2 (another 50ms, total 100ms + backoff > 120ms if not reset), and Attempt 3 succeeds on Chunk 2.
		var mu sync.Mutex
		attempt := 0
		chunk1Acked := make(chan struct{})
		var chunk1Once sync.Once

		customSender := &funcSender{
			connectFn: func(ctx context.Context, cs gRPCBufSenderChans) error {
				mu.Lock()
				attempt++
				curAttempt := attempt
				mu.Unlock()

				for {
					select {
					case <-ctx.Done():
						return ctx.Err()
					case r, ok := <-cs.requests:
						if !ok {
							return nil
						}
						if r.requestAck {
							select {
							case cs.requestAcks <- struct{}{}:
							case <-ctx.Done():
								return ctx.Err()
							}
							continue
						}
						endOffset := r.offset + int64(len(r.buf))
						// Attempt 1 stalls on Chunk 1 (endOffset == 100).
						if curAttempt == 1 && endOffset == 100 {
							<-ctx.Done()
							return ctx.Err()
						}
						// Attempt 2 ACKs Chunk 1 (endOffset == 100), then stalls on Chunk 2 (endOffset == 200).
						if curAttempt == 2 && endOffset == 200 {
							<-ctx.Done()
							return ctx.Err()
						}
						select {
						case cs.completions <- ackFor(r):
							if endOffset == 100 {
								chunk1Once.Do(func() { close(chunk1Acked) })
							}
						case <-ctx.Done():
							return ctx.Err()
						}
					}
				}
			},
		}

		w := &gRPCWriter{
			preRunCtx:            ctx,
			chunkTransferTimeout: 50 * time.Millisecond,
			budget:               chunkRetryBudget{deadline: 90 * time.Millisecond},
			streamSender:         customSender,
			settings: &settings{
				retry:      &retryConfig{backoff: &gax.Backoff{Initial: 5 * time.Millisecond}},
				idempotent: true,
			},
			chunkSize:        100,
			writeQuantum:     100,
			buf:              make([]byte, 0, 100),
			bufBaseOffset:    0,
			bufUnsentIdx:     0,
			awaitingFirstAck: true,
			sendableUnits:    2,
			writesChan:       make(chan gRPCWriterCommand, 4),
			setSize:          func(int64) {},
			progress:         func(int64) {},
			setObj:           func(*ObjectAttrs) {},
		}

		go func() {
			done1 := make(chan struct{})
			w.writesChan <- &gRPCWriterCommandWrite{p: make([]byte, 100), done: done1}
			<-done1
			<-chunk1Acked

			done2 := make(chan struct{})
			w.writesChan <- &gRPCWriterCommandWrite{p: make([]byte, 100), done: done2}
			<-done2

			w.writesChan <- &gRPCWriterCommandClose{err: nil}
		}()

		err := run(w.preRunCtx, func(ctx context.Context) error {
			w.lastErr = w.writeLoop(ctx)
			return w.lastErr
		}, w.writerRetryConfig(), w.settings.idempotent, withOperation("WriteObject"))
		if err != nil {
			t.Fatalf("expected both chunks to succeed after progress reset timers, got: %v", err)
		}
		mu.Lock()
		gotAttempts := attempt
		mu.Unlock()
		if gotAttempts != 3 {
			t.Fatalf("expected 3 attempts across 2 chunks, got %d", gotAttempts)
		}
	})

	t.Run("StallTimeoutLongerThanRetryDeadline", func(t *testing.T) {
		ctx := context.Background()
		sender := &scriptedStallSender{
			stallAttempt: map[int]bool{1: true, 2: true},
		}
		w := &gRPCWriter{
			preRunCtx:            ctx,
			chunkTransferTimeout: 80 * time.Millisecond,
			budget:               chunkRetryBudget{deadline: 30 * time.Millisecond},
			streamSender:         sender,
			settings: &settings{
				retry:      &retryConfig{backoff: &gax.Backoff{Initial: 5 * time.Millisecond}},
				idempotent: true,
			},
			chunkSize:        100,
			writeQuantum:     100,
			buf:              make([]byte, 100),
			bufBaseOffset:    0,
			bufUnsentIdx:     0,
			awaitingFirstAck: true,
			sendableUnits:    1,
			writesChan:       make(chan gRPCWriterCommand, 2),
			setSize:          func(int64) {},
			progress:         func(int64) {},
			setObj:           func(*ObjectAttrs) {},
		}

		err := run(w.preRunCtx, func(ctx context.Context) error {
			w.lastErr = w.writeLoop(ctx)
			return w.lastErr
		}, w.writerRetryConfig(), w.settings.idempotent, withOperation("WriteObject"))
		var deadlineErr *chunkRetryDeadlineError
		if !errors.As(err, &deadlineErr) || !errors.Is(err, errStallTimeout) {
			t.Fatalf("expected retry deadline error on attempt 2 after stall, got: %v", err)
		}
		sender.mu.Lock()
		gotAttempts := sender.attempts
		sender.mu.Unlock()
		if gotAttempts != 1 {
			t.Fatalf("expected only 1 stream connect before retry deadline aborted attempt 2, got %d", gotAttempts)
		}
	})

	t.Run("ZeroTimeoutDisablesStallDetection", func(t *testing.T) {
		ctx := context.Background()
		sender := &scriptedStallSender{
			sendDelay: 60 * time.Millisecond,
		}
		w := &gRPCWriter{
			preRunCtx:            ctx,
			chunkTransferTimeout: 0, // Disabled
			budget:               chunkRetryBudget{deadline: 500 * time.Millisecond},
			streamSender:         sender,
			settings:             &settings{idempotent: true},
			chunkSize:            100,
			writeQuantum:         100,
			buf:                  make([]byte, 100),
			bufBaseOffset:        0,
			bufUnsentIdx:         0,
			awaitingFirstAck:     true,
			sendableUnits:        1,
			writesChan:           make(chan gRPCWriterCommand, 2),
			setSize:              func(int64) {},
			progress:             func(int64) {},
			setObj:               func(*ObjectAttrs) {},
		}
		w.writesChan <- &gRPCWriterCommandClose{err: nil}

		if err := w.writeLoop(ctx); err != nil {
			t.Fatalf("expected success when chunkTransferTimeout is 0, got: %v", err)
		}
	})

	t.Run("UserContextCancelPrecedence", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		sender := &hangingConnectSender{}
		w := &gRPCWriter{
			preRunCtx:            ctx,
			chunkTransferTimeout: 500 * time.Millisecond,
			streamSender:         sender,
			settings:             &settings{},
			writesChan:           make(chan gRPCWriterCommand, 1),
		}

		go func() {
			time.Sleep(30 * time.Millisecond)
			cancel()
		}()

		err := w.writeLoop(ctx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled when user cancels parent context, got: %v", err)
		}
		if errors.Is(err, errStallTimeout) {
			t.Fatalf("expected user cancellation not to be masked as errStallTimeout, got: %v", err)
		}
	})
}

// adaptiveRotationStorageServer is an in-process Storage fake for the gRPC
// resumable upload path. Behaviour is configured per BidiWriteObject stream,
// numbered from 1 in the order the server accepts them.
//
// Like production GCS, the fake replies with one more persisted_size after the
// client half-closes a stream and before ending it, so the client's
// duplicate-completion handling is exercised on every rotation.
type adaptiveRotationStorageServer struct {
	storagepb.UnimplementedStorageServer

	// flushDelay[n] delays every flush ack on stream n, starting with the
	// delayFromFlush-th flush on that stream (1-based; 0 means the first).
	// Skipping the first flush lets a test keep the warm-up sample fast.
	flushDelay     map[int]time.Duration
	delayFromFlush int

	// recvDelay[n] sleeps before the server reads each data message on
	// stream n, starting with the recvDelayFromMessage-th message (1-based;
	// 0 means the first). Combined with a small HTTP/2 window this makes the
	// client's Send block, which is what the sender-side rotation trigger
	// measures.
	recvDelay            map[int]time.Duration
	recvDelayFromMessage int

	// stallStreamAt[n] makes stream n hang once it has received a message
	// ending at or past the given offset, until the client cancels.
	stallStreamAt map[int]int64

	// halfCloseErr[n] is returned instead of a clean end of stream when the
	// client half-closes stream n.
	halfCloseErr map[int]error

	// endStreamAt[n] makes stream n end cleanly, without persisting or
	// acking it, once it has received a message ending at or past the given
	// offset.
	endStreamAt map[int]int64

	// dropFinalAck makes the server finalize the object on finish_write but
	// end the stream without returning it, as if the ack was lost.
	dropFinalAck bool
	// finalizedSize, if set, is the size the object finalized under
	// dropFinalAck reports, regardless of the bytes received.
	finalizedSize int64

	// queryStatusExtra is added to the persisted size QueryWriteStatus reports.
	queryStatusExtra int64

	// streamErr[n] is returned immediately when the server accepts stream n.
	streamErr map[int]error

	mu               sync.Mutex
	startCalls       int
	queryStatusCalls int
	bidiStreams      int
	persistedSize    int64
	receivedOffsets  []int64
	finalized        *storagepb.Object
}

const testUploadID = "upload-adaptive-1"

func (s *adaptiveRotationStorageServer) StartResumableWrite(ctx context.Context, req *storagepb.StartResumableWriteRequest) (*storagepb.StartResumableWriteResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.startCalls++
	return &storagepb.StartResumableWriteResponse{UploadId: testUploadID}, nil
}

func (s *adaptiveRotationStorageServer) QueryWriteStatus(ctx context.Context, req *storagepb.QueryWriteStatusRequest) (*storagepb.QueryWriteStatusResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queryStatusCalls++
	if s.finalized != nil {
		return &storagepb.QueryWriteStatusResponse{
			WriteStatus: &storagepb.QueryWriteStatusResponse_Resource{Resource: s.finalized},
		}, nil
	}
	return &storagepb.QueryWriteStatusResponse{
		WriteStatus: &storagepb.QueryWriteStatusResponse_PersistedSize{
			PersistedSize: s.persistedSize + s.queryStatusExtra,
		},
	}, nil
}

func (s *adaptiveRotationStorageServer) BidiWriteObject(stream storagepb.Storage_BidiWriteObjectServer) error {
	s.mu.Lock()
	s.bidiStreams++
	streamNum := s.bidiStreams
	flushDelay := s.flushDelay[streamNum]
	recvDelay := s.recvDelay[streamNum]
	stallAt, hasStall := s.stallStreamAt[streamNum]
	endAt, hasEnd := s.endStreamAt[streamNum]
	halfCloseErr := s.halfCloseErr[streamNum]
	streamErr := s.streamErr[streamNum]
	s.mu.Unlock()
	if streamErr != nil {
		return streamErr
	}

	sleepOrCancel := func(d time.Duration) error {
		select {
		case <-time.After(d):
			return nil
		case <-stream.Context().Done():
			return stream.Context().Err()
		}
	}
	sendPersisted := func(size int64) error {
		return stream.Send(&storagepb.BidiWriteObjectResponse{
			WriteStatus: &storagepb.BidiWriteObjectResponse_PersistedSize{PersistedSize: size},
		})
	}

	var (
		messages         int
		flushes          int
		unpersistedBytes int64
		persisted        int64
	)
	for {
		messages++
		if recvDelay > 0 && messages >= max(s.recvDelayFromMessage, 1) {
			if err := sleepOrCancel(recvDelay); err != nil {
				return err
			}
		}
		req, err := stream.Recv()
		if err == io.EOF {
			if unpersistedBytes > 0 {
				return status.Errorf(codes.FailedPrecondition, "stream %d half-closed with %d unflushed bytes", streamNum, unpersistedBytes)
			}
			if halfCloseErr != nil {
				return halfCloseErr
			}
			if err := sendPersisted(persisted); err != nil {
				return err
			}
			return nil
		}
		if err != nil {
			return err
		}

		if messages == 1 {
			if got := req.GetUploadId(); got != testUploadID {
				return status.Errorf(codes.InvalidArgument, "stream %d first message UploadId = %q, want %q", streamNum, got, testUploadID)
			}
		} else if req.GetFirstMessage() != nil {
			return status.Errorf(codes.InvalidArgument, "stream %d unexpected FirstMessage on non-initial request: %v", streamNum, req.GetFirstMessage())
		}

		contentLen := int64(len(req.GetChecksummedData().GetContent()))
		size := req.GetWriteOffset() + contentLen
		unpersistedBytes += contentLen
		s.mu.Lock()
		s.receivedOffsets = append(s.receivedOffsets, req.GetWriteOffset())
		s.mu.Unlock()

		if hasStall && size >= stallAt {
			<-stream.Context().Done()
			return stream.Context().Err()
		}
		if hasEnd && size >= endAt {
			return nil
		}

		if req.GetFlush() {
			flushes++
			if flushDelay > 0 && flushes >= max(s.delayFromFlush, 1) {
				if err := sleepOrCancel(flushDelay); err != nil {
					return err
				}
			}
		}

		if req.GetFlush() || req.GetFinishWrite() {
			unpersistedBytes = 0
			persisted = size
			s.mu.Lock()
			if size > s.persistedSize {
				s.persistedSize = size
			}
			s.mu.Unlock()
		}

		if req.GetFinishWrite() {
			obj := &storagepb.Object{Bucket: "b", Name: "obj", Size: size}
			if s.dropFinalAck {
				if s.finalizedSize != 0 {
					obj.Size = s.finalizedSize
				}
				s.mu.Lock()
				s.finalized = obj
				s.mu.Unlock()
				return nil
			}
			return stream.Send(&storagepb.BidiWriteObjectResponse{
				WriteStatus: &storagepb.BidiWriteObjectResponse_Resource{Resource: obj},
			})
		}
		if req.GetStateLookup() {
			if err := sendPersisted(size); err != nil {
				return err
			}
		}
	}
}

// rotationUploadOpts configures runRotationUpload.
type rotationUploadOpts struct {
	chunkTransferTimeout time.Duration
	// thresholdFloor overrides the computed minDelay so a test with tiny
	// chunks can assert "no rotation" without depending on scheduler jitter.
	thresholdFloor time.Duration
	chunkSize      int
	writeQuantum   int
	writeSize      int
	chunks         int
	// waitPerChunk makes the producer wait for each chunk's ack before
	// writing the next, i.e. no pipelining.
	waitPerChunk bool
	// flushAfterChunk issues an explicit Flush after the given chunk (1-based).
	flushAfterChunk int
	retryOpts       []RetryOption
	dialOpts        []grpc.DialOption
	serverOpts      []grpc.ServerOption
	setObj          func(*ObjectAttrs)
}

// runRotationUpload drives a gRPCWriter through run()/writeLoop against srv
// and returns the upload's error.
func runRotationUpload(t *testing.T, srv *adaptiveRotationStorageServer, opts rotationUploadOpts) error {
	t.Helper()
	return runRotationUploadWithContext(t, context.Background(), srv, opts)
}

func runRotationUploadWithContext(t *testing.T, ctx context.Context, srv *adaptiveRotationStorageServer, opts rotationUploadOpts) error {
	t.Helper()
	if opts.chunkSize == 0 {
		opts.chunkSize = 100
	}
	if opts.writeQuantum == 0 {
		opts.writeQuantum = opts.chunkSize
	}
	if opts.writeSize == 0 {
		opts.writeSize = opts.chunkSize
	}
	if opts.setObj == nil {
		opts.setObj = func(*ObjectAttrs) {}
	}
	lis, err := net.Listen("tcp", "localhost:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	grpcSrv := grpc.NewServer(opts.serverOpts...)
	storagepb.RegisterStorageServer(grpcSrv, srv)
	go grpcSrv.Serve(lis)
	defer grpcSrv.Stop()

	clientOpts := []option.ClientOption{
		option.WithEndpoint(lis.Addr().String()),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())),
		option.WithoutAuthentication(),
	}
	for _, dOpt := range opts.dialOpts {
		clientOpts = append(clientOpts, option.WithGRPCDialOption(dOpt))
	}
	rawClient, err := gapic.NewClient(ctx, clientOpts...)
	if err != nil {
		t.Fatalf("gapic.NewClient: %v", err)
	}
	defer rawClient.Close()

	progress := newProgressRecorder()
	w := &gRPCWriter{
		preRunCtx:            ctx,
		c:                    &grpcStorageClient{raw: rawClient},
		bucket:               "b",
		attrs:                &ObjectAttrs{Name: "obj"},
		spec:                 &storagepb.WriteObjectSpec{Resource: &storagepb.Object{Bucket: "projects/_/buckets/b", Name: "obj"}},
		chunkTransferTimeout: opts.chunkTransferTimeout,
		budget:               chunkRetryBudget{deadline: 5 * time.Second},
		settings: &settings{
			retry:      &retryConfig{backoff: &gax.Backoff{Initial: 5 * time.Millisecond}},
			idempotent: true,
		},
		chunkSize:        opts.chunkSize,
		writeQuantum:     opts.writeQuantum,
		buf:              make([]byte, 0, opts.chunkSize),
		awaitingFirstAck: true,
		sendableUnits:    max(opts.chunkSize/opts.writeQuantum, 1),
		writesChan:       make(chan gRPCWriterCommand, 4),
		setSize:          func(int64) {},
		progress:         progress.report,
		setObj:           opts.setObj,
	}
	sender := w.newGRPCResumableBidiWriteBufferSender()
	if opts.thresholdFloor > 0 && sender.chunkDelay != nil {
		sender.chunkDelay.minDelay = opts.thresholdFloor
		sender.chunkDelay.value = opts.thresholdFloor
	}
	for _, ro := range opts.retryOpts {
		ro.apply(w.settings.retry)
	}
	w.streamSender = sender

	runDone := make(chan struct{})
	producerErrCh := make(chan error, 1)
	go func() {
		defer close(producerErrCh)
		send := func(cmd gRPCWriterCommand) bool {
			select {
			case w.writesChan <- cmd:
				return true
			case <-runDone:
				return false
			}
		}
		for i := 0; i < opts.chunks; i++ {
			done := make(chan struct{})
			if !send(&gRPCWriterCommandWrite{p: make([]byte, opts.writeSize), done: done}) {
				return
			}
			select {
			case <-done:
			case <-runDone:
				return
			}
			if opts.flushAfterChunk > 0 && i+1 == opts.flushAfterChunk {
				flushDone := make(chan int64, 1)
				if !send(&gRPCWriterCommandFlush{done: flushDone}) {
					return
				}
				wantFlushOffset := int64((i + 1) * opts.writeSize)
				select {
				case gotOffset := <-flushDone:
					if gotOffset != wantFlushOffset {
						producerErrCh <- fmt.Errorf("Flush after chunk %d offset = %d, want %d", i+1, gotOffset, wantFlushOffset)
						return
					}
				case <-runDone:
					return
				}
			}
			if opts.waitPerChunk {
				if wErr := progress.waitForErr(int64((i+1)*opts.writeSize), runDone); wErr != nil {
					producerErrCh <- wErr
					send(&gRPCWriterCommandClose{err: wErr})
					return
				}
			}
		}
		send(&gRPCWriterCommandClose{err: nil})
	}()

	err = run(w.preRunCtx, func(ctx context.Context) error {
		w.lastErr = w.writeLoop(ctx)
		return w.lastErr
	}, w.writerRetryConfig(), w.settings.idempotent, withOperation("WriteObject"))
	close(runDone)
	if pErr := <-producerErrCh; pErr != nil {
		t.Fatalf("producer error: %v", pErr)
	}
	return err
}

// mustRunRotationUpload is runRotationUpload for cases that must succeed.
func mustRunRotationUpload(t *testing.T, srv *adaptiveRotationStorageServer, opts rotationUploadOpts) {
	t.Helper()
	mustRunRotationUploadWithContext(t, context.Background(), srv, opts)
}

func mustRunRotationUploadWithContext(t *testing.T, ctx context.Context, srv *adaptiveRotationStorageServer, opts rotationUploadOpts) {
	t.Helper()
	if err := runRotationUploadWithContext(t, ctx, srv, opts); err != nil {
		t.Fatalf("upload failed: %v", err)
	}
}

// assertRotationCalls checks the RPC counts observed by srv.
func assertRotationCalls(t *testing.T, srv *adaptiveRotationStorageServer, wantQueryStatus, wantStreams int) {
	t.Helper()
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if srv.startCalls != 1 {
		t.Errorf("StartResumableWrite calls = %d, want 1", srv.startCalls)
	}
	if srv.queryStatusCalls != wantQueryStatus {
		t.Errorf("QueryWriteStatus calls = %d, want %d", srv.queryStatusCalls, wantQueryStatus)
	}
	if srv.bidiStreams != wantStreams {
		t.Errorf("BidiWriteObject streams = %d, want %d", srv.bidiStreams, wantStreams)
	}
}

// assertReceivedOffsets checks the WriteOffset of every message srv saw, in
// order, across all streams.
func assertReceivedOffsets(t *testing.T, srv *adaptiveRotationStorageServer, want []int64) {
	t.Helper()
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if !slices.Equal(srv.receivedOffsets, want) {
		t.Errorf("receivedOffsets = %v, want %v", srv.receivedOffsets, want)
	}
}

// failBidiOpen returns a dial option whose interceptor fails the n-th
// BidiWriteObject open with code.
func failBidiOpen(n int, code codes.Code) grpc.DialOption {
	var mu sync.Mutex
	var calls int
	return grpc.WithStreamInterceptor(func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
		if strings.HasSuffix(method, "/BidiWriteObject") {
			mu.Lock()
			calls++
			call := calls
			mu.Unlock()
			if call == n {
				return nil, status.Errorf(code, "injected failure opening BidiWriteObject #%d", n)
			}
		}
		return streamer(ctx, desc, cc, method, opts...)
	})
}

// Flush acks from the fake arrive within a few milliseconds; 150ms is far
// above any threshold floor these tests use and far below their stall
// timeouts, so a delayed ack rotates without tripping the watchdog.
const slowAck = 150 * time.Millisecond

func TestGRPCWriter_RetryAfterLostFinalAck(t *testing.T) {
	// The first attempt finalizes the object but the stream ends before the
	// object is returned. The retry must learn of the finalized object from
	// QueryWriteStatus without opening another BidiWriteObject stream.
	srv := &adaptiveRotationStorageServer{dropFinalAck: true}
	var gotObj *ObjectAttrs
	mustRunRotationUpload(t, srv, rotationUploadOpts{
		chunks: 2,
		setObj: func(o *ObjectAttrs) { gotObj = o },
	})
	if gotObj == nil || gotObj.Size != 200 {
		t.Errorf("object attrs = %+v, want Size 200", gotObj)
	}
	assertRotationCalls(t, srv, 1, 1)
	assertReceivedOffsets(t, srv, []int64{0, 100, 200})
}

func TestGRPCWriter_RetryAfterLostFinalAck_SizeMismatch(t *testing.T) {
	retryAll := []RetryOption{
		WithErrorFunc(func(err error) bool { return err != nil }),
		WithMaxAttempts(3),
	}
	tests := []struct {
		name          string
		finalizedSize int64
		opts          rotationUploadOpts
		wantErr       error
	}{
		{
			name:          "smaller finalized size with unacked buffer",
			finalizedSize: 100,
			opts: rotationUploadOpts{
				chunks:       1,
				chunkSize:    200,
				writeQuantum: 100,
				writeSize:    150,
				retryOpts:    retryAll,
			},
			wantErr: errFinalizedSizeMismatch,
		},
		{
			name:          "larger finalized size",
			finalizedSize: 300,
			opts:          rotationUploadOpts{chunks: 2, retryOpts: retryAll},
			wantErr:       errInvalidPersistedSize,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := &adaptiveRotationStorageServer{
				dropFinalAck:  true,
				finalizedSize: tc.finalizedSize,
			}
			err := runRotationUpload(t, srv, tc.opts)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("upload error = %v, want %v", err, tc.wantErr)
			}
			assertRotationCalls(t, srv, 1, 1)
		})
	}
}

func TestGRPCWriter_RetryAfterCleanStreamEnd(t *testing.T) {
	// Stream 1 ends cleanly after receiving chunk 2 without acking it. The
	// retry must resume from the persisted offset, resend chunk 2 and
	// finish the upload.
	srv := &adaptiveRotationStorageServer{endStreamAt: map[int]int64{1: 200}}
	var gotObj *ObjectAttrs
	mustRunRotationUpload(t, srv, rotationUploadOpts{
		chunks:       3,
		waitPerChunk: true,
		setObj:       func(o *ObjectAttrs) { gotObj = o },
	})
	if gotObj == nil || gotObj.Size != 300 {
		t.Errorf("object attrs = %+v, want Size 300", gotObj)
	}
	assertRotationCalls(t, srv, 1, 2)
	assertReceivedOffsets(t, srv, []int64{0, 100, 100, 200, 300})
}

func TestGRPCResumableBidiWriteBufferSender_AdaptiveStreamRotation(t *testing.T) {
	t.Run("FastChunks_SingleStream", func(t *testing.T) {
		srv := &adaptiveRotationStorageServer{}
		mustRunRotationUpload(t, srv, rotationUploadOpts{
			chunkTransferTimeout: time.Second,
			thresholdFloor:       250 * time.Millisecond,
			chunks:               3,
		})
		assertRotationCalls(t, srv, 0, 1)
		assertReceivedOffsets(t, srv, []int64{0, 100, 200, 300})
	})

	t.Run("SlowAcks_RotateWithoutQueryWriteStatus_Sequential", func(t *testing.T) {
		// Chunk 1 is fast (warm-up); chunk 2's ack is slow; the writer
		// rotates before chunk 3 and re-attaches with the UploadId only.
		srv := &adaptiveRotationStorageServer{
			flushDelay:     map[int]time.Duration{1: slowAck},
			delayFromFlush: 2,
		}
		mustRunRotationUpload(t, srv, rotationUploadOpts{
			chunkTransferTimeout: 500 * time.Millisecond,
			chunks:               3,
			waitPerChunk:         true,
		})
		assertRotationCalls(t, srv, 0, 2)
		assertReceivedOffsets(t, srv, []int64{0, 100, 200, 300})
	})

	t.Run("SlowAcks_RotateWithoutQueryWriteStatus_Pipelined", func(t *testing.T) {
		srv := &adaptiveRotationStorageServer{
			flushDelay:     map[int]time.Duration{1: slowAck},
			delayFromFlush: 2,
		}
		mustRunRotationUpload(t, srv, rotationUploadOpts{
			chunkTransferTimeout: 500 * time.Millisecond,
			chunks:               4,
		})
		assertRotationCalls(t, srv, 0, 2)
		assertReceivedOffsets(t, srv, []int64{0, 100, 200, 300, 400})
	})

	t.Run("MultiQuantumChunk_RotatesOnlyAtChunkBoundary", func(t *testing.T) {
		// chunkSize = 4 * writeQuantum. The slow ack lands on chunk 2; the
		// rotation must wait until chunk 2 is fully flushed and happen before
		// chunk 3's first quantum, never between quantums.
		srv := &adaptiveRotationStorageServer{
			flushDelay:     map[int]time.Duration{1: slowAck},
			delayFromFlush: 2,
		}
		mustRunRotationUpload(t, srv, rotationUploadOpts{
			chunkTransferTimeout: 500 * time.Millisecond,
			chunkSize:            400,
			writeQuantum:         100,
			chunks:               3,
			waitPerChunk:         true,
		})
		assertRotationCalls(t, srv, 0, 2)
		assertReceivedOffsets(t, srv, []int64{0, 100, 200, 300, 400, 500, 600, 700, 800, 900, 1000, 1100, 1200})
	})

	t.Run("FlushMidUpload_WithStreamRotation", func(t *testing.T) {
		srv := &adaptiveRotationStorageServer{
			flushDelay:     map[int]time.Duration{1: slowAck},
			delayFromFlush: 2,
		}
		mustRunRotationUpload(t, srv, rotationUploadOpts{
			chunkTransferTimeout: 500 * time.Millisecond,
			chunks:               4,
			flushAfterChunk:      2,
		})
		assertRotationCalls(t, srv, 0, 2)
		// Includes the 0-byte explicit Flush request at offset 200 before chunk 3.
		assertReceivedOffsets(t, srv, []int64{0, 100, 200, 200, 300, 400})
	})

	t.Run("SendBackpressure_RotatesFromSenderSide", func(t *testing.T) {
		// Acks are never delayed. Instead the server reads slowly from
		// chunk 2 on, with a 64 KiB HTTP/2 window, so each 256 KiB quantum's
		// Send blocks for ~recvDelay. The sender-side trigger must notice the
		// accumulated send time and rotate before chunk 3.
		const (
			quantum = 256 << 10
			chunk   = 4 * quantum
		)
		srv := &adaptiveRotationStorageServer{
			recvDelay:            map[int]time.Duration{1: 100 * time.Millisecond},
			recvDelayFromMessage: 5, // The first message of chunk 2.
		}
		mustRunRotationUpload(t, srv, rotationUploadOpts{
			chunkTransferTimeout: 5 * time.Second,
			chunkSize:            chunk,
			writeQuantum:         quantum,
			chunks:               3,
			waitPerChunk:         true,
			serverOpts: []grpc.ServerOption{
				grpc.InitialWindowSize(64 << 10),
				grpc.InitialConnWindowSize(64 << 10),
			},
		})
		assertRotationCalls(t, srv, 0, 2)
		// Every quantum plus the empty finish_write message at the end.
		var want []int64
		for off := int64(0); off <= 3*chunk; off += quantum {
			want = append(want, off)
		}
		assertReceivedOffsets(t, srv, want)
	})

	t.Run("OpenFailureDuringRotation_NonRetryable_SurfacesError", func(t *testing.T) {
		srv := &adaptiveRotationStorageServer{
			flushDelay:     map[int]time.Duration{1: slowAck},
			delayFromFlush: 2,
		}
		err := runRotationUpload(t, srv, rotationUploadOpts{
			chunkTransferTimeout: 500 * time.Millisecond,
			chunks:               3,
			waitPerChunk:         true,
			dialOpts:             []grpc.DialOption{failBidiOpen(2, codes.Canceled)},
		})
		if status.Code(err) != codes.Canceled {
			t.Fatalf("got err = %v (code %v), want codes.Canceled", err, status.Code(err))
		}
	})

	t.Run("OpenFailureDuringRotation_Retryable_ReconnectsWithQueryWriteStatus", func(t *testing.T) {
		// The replacement stream fails to open with a code the writer retries.
		// The attempt fails, run() retries, and connect() resumes the session
		// via QueryWriteStatus from the persisted offset.
		//
		// codes.Internal rather than codes.Unavailable: gax retries the stream
		// open itself on Unavailable with a jittered 1s backoff, which races
		// the 500ms watchdog and makes the outcome nondeterministic.
		srv := &adaptiveRotationStorageServer{
			flushDelay:     map[int]time.Duration{1: slowAck},
			delayFromFlush: 2,
		}
		mustRunRotationUpload(t, srv, rotationUploadOpts{
			chunkTransferTimeout: 500 * time.Millisecond,
			chunks:               3,
			waitPerChunk:         true,
			dialOpts:             []grpc.DialOption{failBidiOpen(2, codes.Internal)},
		})
		assertRotationCalls(t, srv, 1, 2)
		assertReceivedOffsets(t, srv, []int64{0, 100, 200, 300})
	})

	t.Run("NonEOFErrorOnHalfClose_Propagated", func(t *testing.T) {
		srv := &adaptiveRotationStorageServer{
			flushDelay:     map[int]time.Duration{1: slowAck},
			delayFromFlush: 2,
			halfCloseErr:   map[int]error{1: status.Error(codes.PermissionDenied, "half-close error")},
		}
		err := runRotationUpload(t, srv, rotationUploadOpts{
			chunkTransferTimeout: 500 * time.Millisecond,
			chunks:               3,
			waitPerChunk:         true,
		})
		if status.Code(err) != codes.PermissionDenied {
			t.Fatalf("got err = %v (code %v), want codes.PermissionDenied", err, status.Code(err))
		}
	})

	t.Run("UniformlySlowServer_StaysOnOneStream", func(t *testing.T) {
		// Every ack takes 200ms from the first flush on. Chunk 1 seeds the
		// baseline at 200ms (threshold 400ms), so steady 200ms chunks never
		// look slow and nothing rotates.
		srv := &adaptiveRotationStorageServer{
			flushDelay: map[int]time.Duration{1: 200 * time.Millisecond, 2: 200 * time.Millisecond},
		}
		mustRunRotationUpload(t, srv, rotationUploadOpts{
			chunkTransferTimeout: 600 * time.Millisecond,
			chunks:               5,
			waitPerChunk:         true,
		})
		assertRotationCalls(t, srv, 0, 1)
		assertReceivedOffsets(t, srv, []int64{0, 100, 200, 300, 400, 500})
	})

	t.Run("SlowAcks_ChunkTransferTimeoutZero_StaysOnOneStream", func(t *testing.T) {
		srv := &adaptiveRotationStorageServer{
			flushDelay:     map[int]time.Duration{1: slowAck},
			delayFromFlush: 2,
		}
		mustRunRotationUpload(t, srv, rotationUploadOpts{
			chunkTransferTimeout: 0,
			chunks:               3,
			waitPerChunk:         true,
		})
		assertRotationCalls(t, srv, 0, 1)
		assertReceivedOffsets(t, srv, []int64{0, 100, 200, 300})
	})

	t.Run("SingleQuantumChunk_SendBackpressure_RotatesFromSenderSide", func(t *testing.T) {
		// When ChunkSize == writeQuantum, every chunk is a single flush message.
		// With pipelining (waitPerChunk: false) and a delayed ack on chunk 2,
		// sender-side backpressure on chunk 2's Send must set rotate immediately
		// so chunk 3 opens stream 2 rather than waiting for chunk 2's ack.
		const chunk = 256 << 10
		srv := &adaptiveRotationStorageServer{
			recvDelay:            map[int]time.Duration{1: 150 * time.Millisecond},
			recvDelayFromMessage: 2, // Chunk 2's single flush message.
			flushDelay:           map[int]time.Duration{1: 150 * time.Millisecond},
			delayFromFlush:       2,
		}
		mustRunRotationUpload(t, srv, rotationUploadOpts{
			chunkTransferTimeout: 5 * time.Second,
			chunkSize:            chunk,
			writeQuantum:         chunk,
			chunks:               4,
			serverOpts: []grpc.ServerOption{
				grpc.InitialWindowSize(64 << 10),
				grpc.InitialConnWindowSize(64 << 10),
			},
		})
		assertRotationCalls(t, srv, 0, 2)
		assertReceivedOffsets(t, srv, []int64{0, chunk, 2 * chunk, 3 * chunk, 4 * chunk})
	})

	t.Run("HardStall_ReconnectsWithQueryWriteStatus", func(t *testing.T) {
		srv := &adaptiveRotationStorageServer{
			stallStreamAt: map[int]int64{1: 200}, // Ack chunk 1 (offset 100), then stall on chunk 2 (offset 200).
		}
		mustRunRotationUpload(t, srv, rotationUploadOpts{
			chunkTransferTimeout: 500 * time.Millisecond,
			chunks:               3,
			waitPerChunk:         true,
		})
		assertRotationCalls(t, srv, 1, 2)
		assertReceivedOffsets(t, srv, []int64{0, 100, 100, 200, 300})
	})
}

// flushAckingSender returns a sender that acks every flush with the offset
// just past its data plus extra.
func flushAckingSender(extra int64) *funcSender {
	return &funcSender{connectFn: func(ctx context.Context, cs gRPCBufSenderChans) error {
		for {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case r, ok := <-cs.requests:
				if !ok {
					return nil
				}
				if r.requestAck {
					select {
					case cs.requestAcks <- struct{}{}:
					case <-ctx.Done():
						return ctx.Err()
					}
					continue
				}
				if !r.flush {
					continue
				}
				c := ackFor(r)
				c.flushOffset += extra
				if c.resource != nil {
					c.resource.Size = c.flushOffset
				}
				select {
				case cs.completions <- c:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
		}
	}}
}

// newPersistedSizeTestWriter returns a writer with 100-byte chunks that
// records the last size it reports in *gotSize.
func newPersistedSizeTestWriter(sender gRPCBidiWriteBufferSender, gotSize *int64) *gRPCWriter {
	return &gRPCWriter{
		preRunCtx:           context.Background(),
		streamSender:        sender,
		settings:            &settings{},
		chunkSize:           100,
		writeQuantum:        100,
		lastSegmentStart:    100,
		sendableUnits:       1,
		awaitingFirstAck:    true,
		disableAutoChecksum: true,
		writesChan:          make(chan gRPCWriterCommand, 1),
		donec:               make(chan struct{}),
		setSize:             func(n int64) { *gotSize = n },
		progress:            func(int64) {},
		setObj:              func(*ObjectAttrs) {},
	}
}

// runPersistedSizeTestWriter runs app against w's write loop and returns the
// write loop's error.
func runPersistedSizeTestWriter(w *gRPCWriter, app func()) error {
	appDone := make(chan struct{})
	go func() {
		defer close(appDone)
		app()
		w.CloseWithError(nil)
	}()
	err := attemptWriteLoop(context.Background(), w)
	w.streamResult = err
	close(w.donec)
	<-appDone
	return err
}

func TestGRPCWriter_PersistedSizeBeyondSentData(t *testing.T) {
	tests := []struct {
		name  string
		write int
		// flush calls Flush after the write.
		flush bool
		// extra is added to the offset reported for every flush.
		extra   int64
		wantErr bool
	}{
		// Spans several chunks so the write is sent from the caller's buffer.
		{name: "acks match sent data", write: 250},
		// The flush sends the 50-byte tail that is still in w.buf.
		{name: "flush after partial chunk", write: 150, flush: true},
		{name: "flush ack beyond sent data", write: 250, extra: 1000, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotSize int64
			w := newPersistedSizeTestWriter(flushAckingSender(tt.extra), &gotSize)
			var flushOffset int64
			var flushErr error
			err := runPersistedSizeTestWriter(w, func() {
				w.Write(make([]byte, tt.write))
				if tt.flush {
					flushOffset, flushErr = w.Flush()
				}
			})

			if tt.wantErr {
				if !errors.Is(err, errInvalidPersistedSize) {
					t.Errorf("writeLoop() = %v, want %v", err, errInvalidPersistedSize)
				}
				return
			}
			if err != nil {
				t.Errorf("writeLoop() = %v, want nil", err)
			}
			if tt.flush && (flushOffset != int64(tt.write) || flushErr != nil) {
				t.Errorf("Flush() = (%d, %v), want (%d, nil)", flushOffset, flushErr, tt.write)
			}
			if gotSize != int64(tt.write) {
				t.Errorf("final size = %d, want %d", gotSize, tt.write)
			}
		})
	}

	t.Run("resume status beyond sent data", func(t *testing.T) {
		srv := &adaptiveRotationStorageServer{
			stallStreamAt:    map[int]int64{1: 200}, // Ack chunk 1, then stall on chunk 2.
			queryStatusExtra: 1000,
		}
		err := runRotationUpload(t, srv, rotationUploadOpts{
			chunkTransferTimeout: 500 * time.Millisecond,
			chunks:               3,
			waitPerChunk:         true,
		})
		if !errors.Is(err, errInvalidPersistedSize) {
			t.Errorf("upload error = %v, want %v", err, errInvalidPersistedSize)
		}
		// The writer may start opening the next stream before the rejection
		// cancels it, so the server can see one or two streams.
		srv.mu.Lock()
		defer srv.mu.Unlock()
		if srv.queryStatusCalls != 1 {
			t.Errorf("QueryWriteStatus calls = %d, want 1", srv.queryStatusCalls)
		}
	})
}

func TestGRPCWriter_TerminalWriteErrorsNotRetried(t *testing.T) {
	invalidErr := fmt.Errorf("%w: persisted 1000, sent 100", errInvalidPersistedSize)
	for _, tc := range []struct {
		name         string
		policy       RetryPolicy
		forceOneShot bool
		append       bool
		firstErr     error
		wantErr      error
	}{
		{name: "resumable_retry_always", policy: RetryAlways, firstErr: invalidErr, wantErr: errInvalidPersistedSize},
		{name: "resumable_retry_idempotent", policy: RetryIdempotent, firstErr: invalidErr, wantErr: errInvalidPersistedSize},
		{name: "oneshot_retry_always", policy: RetryAlways, forceOneShot: true, firstErr: invalidErr, wantErr: errInvalidPersistedSize},
		{name: "append_retry_never_redirect", policy: RetryNever, append: true, firstErr: errors.Join(invalidErr, bidiWriteObjectRedirectionError{}), wantErr: errInvalidPersistedSize},
		{name: "finalized_size_mismatch", policy: RetryAlways, firstErr: errFinalizedSizeMismatch, wantErr: errFinalizedSizeMismatch},
		{name: "upload_already_finalized", policy: RetryAlways, firstErr: errUploadAlreadyFinalized, wantErr: errUploadAlreadyFinalized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			retryCfg := &retryConfig{backoff: &gax.Backoff{Initial: time.Millisecond}}
			WithPolicy(tc.policy).apply(retryCfg)
			WithErrorFunc(func(error) bool { return true }).apply(retryCfg)
			w := &gRPCWriter{
				forceOneShot: tc.forceOneShot,
				append:       tc.append,
				streamSender: &instantFailSender{canResume: !tc.forceOneShot},
				settings:     &settings{idempotent: true, retry: retryCfg},
			}
			calls := 0
			err := run(t.Context(), func(context.Context) error {
				calls++
				if calls == 1 {
					return tc.firstErr
				}
				return nil
			}, w.writerRetryConfig(), w.settings.idempotent, withOperation("WriteObject"))
			if !errors.Is(err, tc.wantErr) {
				t.Errorf("run() error = %v, want %v", err, tc.wantErr)
			}
			if calls != 1 {
				t.Errorf("run() attempts = %d, want 1", calls)
			}
		})
	}
}

// takeoverTestSender reports a takeover offset through the writer's real
// takeover handler before connecting, like the append takeover sender does.
type takeoverTestSender struct {
	*funcSender
	reportTakeover func()
}

func (s *takeoverTestSender) connect(ctx context.Context, cs gRPCBufSenderChans, opts ...gax.CallOption) {
	s.reportTakeover()
	s.funcSender.connect(ctx, cs, opts...)
}

func TestGRPCWriter_TakeoverPersistedSize(t *testing.T) {
	tests := []struct {
		name               string
		takeoverSize       int64
		extra              int64 // added to the offset reported for every flush
		wantTakeoverCalled bool
		wantErr            bool
	}{
		{name: "acks after takeover offset", takeoverSize: 500, wantTakeoverCalled: true},
		{name: "ack beyond takeover offset plus sent data", takeoverSize: 500, extra: 1000, wantTakeoverCalled: true, wantErr: true},
		{name: "negative takeover offset", takeoverSize: -1, wantTakeoverCalled: false, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotSize, gotTakeover int64
			var takeoverCalled bool
			w := newPersistedSizeTestWriter(nil, &gotSize)
			w.c = &grpcStorageClient{}
			w.spec = &storagepb.WriteObjectSpec{}
			w.append = true
			w.appendGen = 1
			w.setTakeoverOffset = func(n int64) {
				takeoverCalled = true
				gotTakeover = n
			}
			takeover := w.newGRPCAppendTakeoverWriteBufferSender()
			w.streamSender = &takeoverTestSender{
				funcSender: flushAckingSender(tt.extra),
				reportTakeover: func() {
					takeover.handleTakeoverCompletion(gRPCBidiWriteCompletion{flushOffset: tt.takeoverSize})
				},
			}
			err := runPersistedSizeTestWriter(w, func() { w.Write(make([]byte, 250)) })

			if takeoverCalled != tt.wantTakeoverCalled {
				t.Errorf("setTakeoverOffset called = %v, want %v", takeoverCalled, tt.wantTakeoverCalled)
			} else if takeoverCalled && gotTakeover != tt.takeoverSize {
				t.Errorf("takeover offset = %d, want %d", gotTakeover, tt.takeoverSize)
			}
			if tt.wantErr {
				if !errors.Is(err, errInvalidPersistedSize) {
					t.Errorf("writeLoop() = %v, want %v", err, errInvalidPersistedSize)
				}
				return
			}
			if err != nil {
				t.Errorf("writeLoop() = %v, want nil", err)
			}
			if want := tt.takeoverSize + 250; gotSize != want {
				t.Errorf("final size = %d, want %d", gotSize, want)
			}
		})
	}
}

// takeoverFirstMessageServer records the first request of every
// BidiWriteObject stream. If redirectFirst is set, it fails the first stream
// with a redirect error; otherwise it acknowledges with a persisted size so
// takeover can complete.
type takeoverFirstMessageServer struct {
	storagepb.UnimplementedStorageServer

	redirectFirst bool

	mu     sync.Mutex
	firsts []*storagepb.BidiWriteObjectRequest
}

func (s *takeoverFirstMessageServer) BidiWriteObject(stream storagepb.Storage_BidiWriteObjectServer) error {
	req, err := stream.Recv()
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.firsts = append(s.firsts, req)
	n := len(s.firsts)
	s.mu.Unlock()
	if s.redirectFirst && n == 1 {
		st, err := status.New(codes.Aborted, "redirect").WithDetails(&storagepb.BidiWriteObjectRedirectedError{
			RoutingToken: proto.String("token"),
		})
		if err != nil {
			return err
		}
		return st.Err()
	}
	if err := stream.Send(&storagepb.BidiWriteObjectResponse{
		WriteStatus: &storagepb.BidiWriteObjectResponse_PersistedSize{PersistedSize: 0},
	}); err != nil {
		return err
	}
	<-stream.Context().Done()
	return stream.Context().Err()
}

func TestNewWriterFromAppendableObject_SendsEncryptionKey(t *testing.T) {
	keySHA := sha256.Sum256(testEncryptionKey)
	withKey := &storagepb.CommonObjectRequestParams{
		EncryptionAlgorithm:      "AES256",
		EncryptionKeyBytes:       testEncryptionKey,
		EncryptionKeySha256Bytes: keySHA[:],
	}
	for _, tc := range []struct {
		name        string
		key         []byte
		redirect    bool
		wantStreams int
		want        *storagepb.CommonObjectRequestParams
	}{
		{name: "with key", key: testEncryptionKey, wantStreams: 1, want: withKey},
		{name: "without key", wantStreams: 1},
		{name: "with key after redirect", key: testEncryptionKey, redirect: true, wantStreams: 2, want: withKey},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := &takeoverFirstMessageServer{redirectFirst: tc.redirect}
			client := newBufconnGRPCClient(t, srv)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			obj := client.Bucket("b").Object("obj").Generation(1)
			if tc.key != nil {
				obj = obj.Key(tc.key)
			}
			if _, _, err := obj.NewWriterFromAppendableObject(ctx, &AppendableWriterOpts{}); err != nil {
				t.Fatalf("NewWriterFromAppendableObject() failed: %v", err)
			}

			srv.mu.Lock()
			firsts := srv.firsts
			srv.mu.Unlock()
			if len(firsts) != tc.wantStreams {
				t.Fatalf("server saw %d streams, want %d", len(firsts), tc.wantStreams)
			}
			for i, req := range firsts {
				if req.GetAppendObjectSpec() == nil {
					t.Errorf("stream %d: first message has no AppendObjectSpec: %v", i, req)
				}
				if got := req.GetCommonObjectRequestParams(); !proto.Equal(got, tc.want) {
					t.Errorf("stream %d: first message CommonObjectRequestParams = %v, want %v", i, got, tc.want)
				}
			}
		})
	}
}

type takeoverSendEOFRedirectServer struct {
	storagepb.UnimplementedStorageServer
	streams atomic.Int32
}

func (s *takeoverSendEOFRedirectServer) BidiWriteObject(stream storagepb.Storage_BidiWriteObjectServer) error {
	if s.streams.Add(1) == 1 {
		st, err := status.New(codes.Aborted, "redirect").WithDetails(&storagepb.BidiWriteObjectRedirectedError{
			RoutingToken: proto.String("eof-write-token"),
			WriteHandle:  &storagepb.BidiWriteHandle{Handle: []byte("eof-handle")},
		})
		if err != nil {
			return err
		}
		return st.Err()
	}
	req, err := stream.Recv()
	if err != nil {
		return err
	}
	if got := string(req.GetAppendObjectSpec().GetWriteHandle().GetHandle()); got != "eof-handle" {
		return status.Errorf(codes.InvalidArgument, "write_handle = %q, want %q", got, "eof-handle")
	}
	if err := stream.Send(&storagepb.BidiWriteObjectResponse{
		WriteStatus: &storagepb.BidiWriteObjectResponse_PersistedSize{PersistedSize: 42},
	}); err != nil {
		return err
	}
	<-stream.Context().Done()
	return stream.Context().Err()
}

func TestNewWriterFromAppendableObject_SendEOFDrainsRedirect(t *testing.T) {
	srv := &takeoverSendEOFRedirectServer{}
	client := newBufconnGRPCClient(t, srv,
		option.WithGRPCDialOption(grpc.WithChainStreamInterceptor(sendEOFOnFirstStreamInterceptor())),
	)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	_, offset, err := client.Bucket("b").Object("obj").Generation(1).NewWriterFromAppendableObject(ctx, &AppendableWriterOpts{})
	if err != nil {
		t.Fatalf("NewWriterFromAppendableObject() failed: %v", err)
	}
	if offset != 42 {
		t.Errorf("takeover offset = %d, want 42", offset)
	}
	if got := srv.streams.Load(); got != 2 {
		t.Errorf("server saw %d streams, want 2", got)
	}
}

func statusWithErrorInfo(t *testing.T, code codes.Code, msg, reason string) error {
	t.Helper()
	st, err := status.New(code, msg).WithDetails(&errdetails.ErrorInfo{Reason: reason, Domain: "storage.googleapis.com"})
	if err != nil {
		t.Fatalf("status.WithDetails() failed: %v", err)
	}
	return st.Err()
}

func idleEvictedError(t *testing.T) error {
	t.Helper()
	return statusWithErrorInfo(t, codes.Aborted, "Idle stream has been closed.", "GRPC_REQUEST_TIMEOUT")
}

func redirectStatusError(t *testing.T, token string) error {
	t.Helper()
	st, err := status.New(codes.Aborted, "redirect").WithDetails(&storagepb.BidiWriteObjectRedirectedError{RoutingToken: proto.String(token)})
	if err != nil {
		t.Fatalf("status.WithDetails() failed: %v", err)
	}
	return st.Err()
}

func TestIsIdleStreamEvictedError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "aborted_error_info_reason", err: statusWithErrorInfo(t, codes.Aborted, "evicted", "GRPC_REQUEST_TIMEOUT"), want: true},
		{name: "aborted_fallback_message", err: status.Error(codes.Aborted, "Idle stream has been closed."), want: true},
		{name: "aborted_other_error_info", err: statusWithErrorInfo(t, codes.Aborted, "Idle stream has been closed.", "CONCURRENT_WRITE"), want: false},
		{name: "aborted_unrelated_message", err: status.Error(codes.Aborted, "concurrent writer conflict"), want: false},
		{name: "non_aborted_with_reason", err: statusWithErrorInfo(t, codes.Unavailable, "Idle stream has been closed.", "GRPC_REQUEST_TIMEOUT"), want: false},
		{name: "non_status_error", err: context.Canceled, want: false},
		{name: "nil_error", err: nil, want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := isIdleStreamEvictedError(tc.err); got != tc.want {
				t.Errorf("isIdleStreamEvictedError(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

type syncCloseAppendSender struct {
	errResult    error
	hasHandle    bool
	tokenCleared atomic.Bool
}

func (s *syncCloseAppendSender) connect(_ context.Context, cs gRPCBufSenderChans, _ ...gax.CallOption) {
	close(cs.completions)
}
func (s *syncCloseAppendSender) err() error             { return s.errResult }
func (s *syncCloseAppendSender) canResumeSession() bool { return s.hasHandle }
func (s *syncCloseAppendSender) hasWriteHandle() bool   { return s.hasHandle }
func (s *syncCloseAppendSender) clearRoutingToken()     { s.tokenCleared.Store(true) }

type appendFuncSender struct {
	*funcSender
}

func (s *appendFuncSender) hasWriteHandle() bool { return true }
func (s *appendFuncSender) clearRoutingToken()   {}

func TestGRPCWriter_IdleDormancyUnit(t *testing.T) {
	idleErr := idleEvictedError(t)
	unavailableErr := status.Error(codes.Unavailable, "transient")

	t.Run("handleIdleStreamEnd_guards_and_cancellation", func(t *testing.T) {
		tests := []struct {
			name                                                           string
			cancelCtx, cancelAttempt                                       bool
			awaitingFirstAck, flushOutstanding, unackedQuantum, hasCommand bool
			streamErr, wantErr                                             error
		}{
			{name: "ctx_canceled_with_nil_error", cancelCtx: true, streamErr: nil, wantErr: context.Canceled},
			{name: "ctx_canceled_with_eof", cancelCtx: true, streamErr: io.EOF, wantErr: context.Canceled},
			{name: "ctx_canceled_with_idle_error", cancelCtx: true, streamErr: idleErr, wantErr: context.Canceled},
			{name: "ctx_canceled_with_other_error", cancelCtx: true, streamErr: unavailableErr, wantErr: unavailableErr},
			{name: "attempt_ctx_canceled", cancelAttempt: true, streamErr: idleErr, wantErr: idleErr},
			{name: "awaiting_first_ack_blocks_dormancy", awaitingFirstAck: true, streamErr: idleErr, wantErr: idleErr},
			{name: "flush_outstanding_blocks_dormancy", flushOutstanding: true, streamErr: idleErr, wantErr: idleErr},
			{name: "current_command_blocks_dormancy", hasCommand: true, streamErr: idleErr, wantErr: idleErr},
			{name: "nil_error_when_dormancy_skipped_returns_unexpected_eof", hasCommand: true, streamErr: nil, wantErr: io.ErrUnexpectedEOF},
			{name: "unacked_quantum_unavailable_skips_dormancy", unackedQuantum: true, streamErr: unavailableErr, wantErr: unavailableErr},
			{name: "unacked_quantum_redirect_skips_dormancy", unackedQuantum: true, streamErr: bidiWriteObjectRedirectionError{}, wantErr: bidiWriteObjectRedirectionError{}},
			{name: "unacked_quantum_clean_eof_skips_dormancy", unackedQuantum: true, streamErr: nil, wantErr: io.ErrUnexpectedEOF},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				attemptCtx, attemptCancel := context.WithCancel(ctx)
				defer attemptCancel()
				if tc.cancelCtx {
					cancel()
				}
				if tc.cancelAttempt {
					attemptCancel()
				}
				w := &gRPCWriter{
					append:           true,
					awaitingFirstAck: tc.awaitingFirstAck,
					streamSender:     &syncCloseAppendSender{errResult: tc.streamErr, hasHandle: true},
				}
				if tc.flushOutstanding {
					w.buf, w.bufUnsentIdx = make([]byte, 8), 8
				}
				if tc.unackedQuantum {
					w.buf, w.bufUnsentIdx = make([]byte, 6, 8), 4
				}
				if tc.hasCommand {
					w.currentCommand = &gRPCWriterCommandFlush{done: make(chan int64, 1)}
				}
				if got := w.handleIdleStreamEnd(ctx, attemptCtx); !errors.Is(got, tc.wantErr) || w.dormant.Load() || w.idleRetryCandidate {
					t.Errorf("handleIdleStreamEnd() = (%v, dormant=%v, idleRetryCandidate=%v), want (%v, false, false)", got, w.dormant.Load(), w.idleRetryCandidate, tc.wantErr)
				}
			})
		}
	})

	t.Run("writeLoop_initial_drain_and_watchdog_quiescence", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			hasHandle   bool
			streamErr   error
			wantDormant bool
			wantErr     error
		}{
			{name: "idle_eviction_parks_and_clears_watchdog", hasHandle: true, streamErr: idleErr, wantDormant: true},
			{name: "clean_eof_without_handle_returns_unexpected_eof", hasHandle: false, streamErr: nil, wantErr: io.ErrUnexpectedEOF},
		} {
			t.Run(tc.name, func(t *testing.T) {
				w := &gRPCWriter{
					preRunCtx: t.Context(), settings: &settings{}, append: true,
					chunkSize: 8, writeQuantum: 4, sendableUnits: 2,
					chunkTransferTimeout: time.Minute,
					streamSender:         &syncCloseAppendSender{errResult: tc.streamErr, hasHandle: tc.hasHandle},
					writesChan:           make(chan gRPCWriterCommand, 1), donec: make(chan struct{}),
				}
				got := w.writeLoop(t.Context())
				if !errors.Is(got, tc.wantErr) || w.dormant.Load() != tc.wantDormant || w.watchdog != nil {
					t.Errorf("writeLoop() = (err=%v, dormant=%v, watchdog=%v), want (%v, %v, nil)", got, w.dormant.Load(), w.watchdog, tc.wantErr, tc.wantDormant)
				}
			})
		}
	})

	t.Run("sent_unflushed_quantum_and_budget_reset_across_dormancy", func(t *testing.T) {
		clk := newFakeClock()
		sender := &syncCloseAppendSender{errResult: idleErr, hasHandle: true}
		w := &gRPCWriter{
			preRunCtx: t.Context(), settings: &settings{}, append: true, flushSupported: true, hasResource: true,
			chunkSize: 8, writeQuantum: 4, sendableUnits: 2, buf: make([]byte, 6, 8), bufUnsentIdx: 4,
			budget: testBudget(clk, 10*time.Second), streamSender: sender,
			writesChan: make(chan gRPCWriterCommand, 1), donec: make(chan struct{}),
			setError: func(error) {}, progress: func(int64) {}, setObj: func(*ObjectAttrs) {}, setSize: func(int64) {},
		}
		copy(w.buf, "abcdef")
		w.budget.start()
		w.budget.attempts = 3
		w.budget.progressMade = true
		w.budget.idleEvictionResetUsed = true
		if err := w.handleIdleStreamEnd(t.Context(), t.Context()); err != nil || !w.dormant.Load() || w.bufUnsentIdx != 0 || !sender.tokenCleared.Load() {
			t.Fatalf("handleIdleStreamEnd() = (err=%v, dormant=%v, unsent=%d, cleared=%v), want (nil, true, 0, true)", err, w.dormant.Load(), w.bufUnsentIdx, sender.tokenCleared.Load())
		}
		clk.Advance(time.Hour)
		if w.budget.expired() || w.budget.attempts != 0 || w.budget.progressMade || w.budget.idleEvictionResetUsed {
			t.Fatalf("budget after reset = (expired=%v, attempts=%d, progress=%v, idleReset=%v), want (false, 0, false, false)", w.budget.expired(), w.budget.attempts, w.budget.progressMade, w.budget.idleEvictionResetUsed)
		}
		var (
			mu   sync.Mutex
			reqs []string
		)
		w.dormant.Store(false)
		w.streamSender = &funcSender{connectFn: func(_ context.Context, cs gRPCBufSenderChans) error {
			for r := range cs.requests {
				mu.Lock()
				reqs = append(reqs, fmt.Sprintf("%d:%s:%v", r.offset, r.buf, r.flush))
				mu.Unlock()
				if r.flush {
					cs.completions <- gRPCBidiWriteCompletion{flushOffset: r.offset + int64(len(r.buf))}
				}
			}
			return nil
		}}
		w.currentCommand = &gRPCWriterCommandClose{}
		if err := w.writeLoop(t.Context()); err != nil {
			t.Fatalf("writeLoop() after dormancy failed: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		wantReqs := []string{"0:abcd:false", "4:ef:true"}
		if !slices.Equal(reqs, wantReqs) || w.bufBaseOffset != 6 || len(w.buf) != 0 {
			t.Errorf("replay = (reqs=%v, baseOffset=%d, bufLen=%d), want (%v, 6, 0)", reqs, w.bufBaseOffset, len(w.buf), wantReqs)
		}
	})

	t.Run("waitWhileDormant_write_crossing_writeQuantum_wakes", func(t *testing.T) {
		w := &gRPCWriter{
			preRunCtx: t.Context(), chunkSize: 16, writeQuantum: 4,
			writesChan: make(chan gRPCWriterCommand, 2),
		}
		small := &gRPCWriterCommandWrite{p: []byte("ab"), done: make(chan struct{})}
		crossing := &gRPCWriterCommandWrite{p: []byte("cd"), done: make(chan struct{})}
		w.writesChan <- small
		w.writesChan <- crossing
		close(w.writesChan)
		done, err := w.waitWhileDormant()
		if done || err != nil || string(w.buf) != "ab" || cap(w.buf) != w.chunkSize || w.currentCommand != crossing {
			t.Fatalf("waitWhileDormant() = (done=%v, err=%v, buf=%q, cap=%d, cmd=%v), want (false, nil, \"ab\", %d, crossing)", done, err, w.buf, cap(w.buf), w.currentCommand, w.chunkSize)
		}
		select {
		case <-small.done:
		default:
			t.Errorf("small buffered write was not marked done while dormant")
		}
	})

	t.Run("mid_flush_clean_eof_returns_unexpected_eof", func(t *testing.T) {
		flushCmd := &gRPCWriterCommandFlush{done: make(chan int64, 1)}
		w := &gRPCWriter{
			preRunCtx: t.Context(), settings: &settings{}, append: true, flushSupported: true,
			chunkSize: 8, writeQuantum: 4, sendableUnits: 2, buf: []byte("ab"),
			streamSender: &appendFuncSender{funcSender: &funcSender{connectFn: func(_ context.Context, cs gRPCBufSenderChans) error {
				<-cs.requests
				return nil
			}}},
			currentCommand: flushCmd,
			writesChan:     make(chan gRPCWriterCommand, 1), donec: make(chan struct{}),
		}
		if err := w.writeLoop(t.Context()); !errors.Is(err, io.ErrUnexpectedEOF) || w.dormant.Load() || w.currentCommand != flushCmd {
			t.Errorf("writeLoop() = (%v, dormant=%v, cmd=%v), want (%v, false, flushCmd)", err, w.dormant.Load(), w.currentCommand, io.ErrUnexpectedEOF)
		}
	})

	t.Run("empty_flush_out_of_range_offset_returns_invalid_persisted_size", func(t *testing.T) {
		flushCmd := &gRPCWriterCommandFlush{done: make(chan int64, 1), waitForAck: true}
		w := &gRPCWriter{
			preRunCtx: t.Context(), settings: &settings{}, append: true, flushSupported: true,
			chunkSize: 8, writeQuantum: 4, sendableUnits: 2, bufBaseOffset: 6, maxSentOffset: 6,
			streamSender: &appendFuncSender{funcSender: &funcSender{connectFn: func(ctx context.Context, cs gRPCBufSenderChans) error {
				<-cs.requests
				cs.completions <- gRPCBidiWriteCompletion{flushOffset: 99}
				<-ctx.Done()
				return ctx.Err()
			}}},
			currentCommand: flushCmd,
			writesChan:     make(chan gRPCWriterCommand, 1), donec: make(chan struct{}),
		}
		if err := w.writeLoop(t.Context()); !errors.Is(err, errInvalidPersistedSize) || len(flushCmd.done) != 0 {
			t.Errorf("writeLoop() = (%v, flushDone=%d), want (%v, 0)", err, len(flushCmd.done), errInvalidPersistedSize)
		}
	})

	t.Run("empty_flush_waitForAck_records_progress", func(t *testing.T) {
		stopErr := errors.New("stop after flush")
		flushCmd := &gRPCWriterCommandFlush{done: make(chan int64, 1), waitForAck: true}
		w := &gRPCWriter{
			preRunCtx: t.Context(), settings: &settings{}, append: true, flushSupported: true,
			chunkSize: 8, writeQuantum: 4, sendableUnits: 2, bufBaseOffset: 6, maxSentOffset: 6,
			budget: testBudget(newFakeClock(), 10*time.Second),
			streamSender: &appendFuncSender{funcSender: &funcSender{connectFn: func(_ context.Context, cs gRPCBufSenderChans) error {
				<-cs.requests
				cs.completions <- gRPCBidiWriteCompletion{flushOffset: 6, resource: &storagepb.Object{Size: 6}}
				for range cs.requests {
				}
				return nil
			}}},
			currentCommand: flushCmd,
			writesChan:     make(chan gRPCWriterCommand, 1), donec: make(chan struct{}),
			setObj: func(*ObjectAttrs) {}, setSize: func(int64) {}, progress: func(int64) {},
		}
		w.budget.attempts = 2
		w.writesChan <- &gRPCWriterCommandClose{err: stopErr}
		err := w.writeLoop(t.Context())
		progressed := w.budget.consumeProgress()
		if !errors.Is(err, stopErr) || w.budget.attempts != 0 || !progressed {
			t.Errorf("writeLoop() = (err=%v, attempts=%d, progressed=%v), want (%v, 0, true)", err, w.budget.attempts, progressed, stopErr)
		}
		if len(flushCmd.done) != 1 {
			t.Fatalf("len(flushCmd.done) = %d, want 1", len(flushCmd.done))
		}
		if got := <-flushCmd.done; got != 6 {
			t.Errorf("flush offset = %d, want 6", got)
		}
	})

	t.Run("active_eviction_restarts_expired_budget_once", func(t *testing.T) {
		for _, tc := range []struct {
			name          string
			redirectFirst bool
			failSecond    bool
			wantDeadline  bool
		}{
			{name: "recovers_after_stale_idle_budget"},
			{name: "recovers_after_redirect_then_stale_idle_budget", redirectFirst: true},
			{name: "repeated_eviction_hits_chunk_retry_deadline", failSecond: true, wantDeadline: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				clk := newFakeClock()
				const deadline = 10 * time.Second
				var (
					connects atomic.Int32
					mu       sync.Mutex
					reqs2    []string
				)
				sentQuantum := make(chan struct{})
				firstEvictConnect := int32(1)
				if tc.redirectFirst {
					firstEvictConnect = 2
				}
				w := &gRPCWriter{
					preRunCtx: t.Context(),
					settings: &settings{
						idempotent: true,
						retry:      &retryConfig{backoff: &gax.Backoff{Initial: time.Millisecond, Max: time.Millisecond}},
					},
					append: true, flushSupported: true, hasResource: true,
					chunkSize: 8, writeQuantum: 4, sendableUnits: 2,
					budget: testBudget(clk, deadline),
					streamSender: &appendFuncSender{funcSender: &funcSender{connectFn: func(_ context.Context, cs gRPCBufSenderChans) error {
						n := connects.Add(1)
						if tc.redirectFirst && n == 1 {
							return bidiWriteObjectRedirectionError{}
						}
						if n == firstEvictConnect+1 && tc.failSecond {
							clk.Advance(deadline + time.Second)
							return idleErr
						}
						for r := range cs.requests {
							if n == firstEvictConnect {
								if !r.flush {
									close(sentQuantum)
									continue
								}
								return idleErr
							}
							mu.Lock()
							reqs2 = append(reqs2, fmt.Sprintf("%d:%s:%v", r.offset, r.buf, r.flush))
							mu.Unlock()
							if r.flush {
								cs.completions <- gRPCBidiWriteCompletion{flushOffset: r.offset + int64(len(r.buf))}
							}
						}
						return nil
					}}},
					writesChan: make(chan gRPCWriterCommand, 1), donec: make(chan struct{}),
					setObj: func(*ObjectAttrs) {}, setSize: func(int64) {}, progress: func(int64) {},
				}
				var writeDone chan struct{}
				if tc.redirectFirst {
					writeDone = make(chan struct{})
					w.currentCommand = &gRPCWriterCommandWrite{p: []byte("abcdef"), done: writeDone}
				}

				runDone := make(chan error, 1)
				go func() {
					err := run(w.preRunCtx, func(ctx context.Context) error {
						return attemptWriteLoop(ctx, w)
					}, w.writerRetryConfig(), w.settings.idempotent, withProgressReset(w.budget.consumeProgress))
					w.streamResult = err
					close(w.donec)
					runDone <- err
				}()

				if tc.redirectFirst {
					<-writeDone
				} else if _, err := w.Write([]byte("abcdef")); err != nil {
					t.Fatalf("Write() failed: %v", err)
				}
				<-sentQuantum
				clk.Advance(time.Hour)
				off, flushErr := w.Flush()
				wantConnects := firstEvictConnect + 1
				if tc.wantDeadline {
					var deadlineErr *chunkRetryDeadlineError
					if !errors.As(flushErr, &deadlineErr) || !errors.Is(flushErr, idleErr) {
						t.Fatalf("Flush() err = %v, want *chunkRetryDeadlineError wrapping %v", flushErr, idleErr)
					}
					if err := <-runDone; !errors.As(err, &deadlineErr) {
						t.Fatalf("run() err = %v, want *chunkRetryDeadlineError", err)
					}
					if got := connects.Load(); got != wantConnects {
						t.Errorf("connects = %d, want %d", got, wantConnects)
					}
					return
				}
				if flushErr != nil || off != 6 {
					t.Fatalf("Flush() = (%d, %v), want (6, nil)", off, flushErr)
				}
				if err := w.Close(); err != nil {
					t.Fatalf("Close() failed: %v", err)
				}
				if err := <-runDone; err != nil {
					t.Fatalf("run() failed: %v", err)
				}
				if w.budget.idleEvictionResetUsed {
					t.Errorf("budget.idleEvictionResetUsed = true after progress, want false")
				}
				mu.Lock()
				defer mu.Unlock()
				wantReqs := []string{"0:abcd:false", "4:ef:true", "6::true"}
				if connects.Load() != wantConnects || !slices.Equal(reqs2, wantReqs) {
					t.Errorf("stream %d = (connects=%d, reqs=%v), want (%d, %v)", wantConnects, connects.Load(), reqs2, wantConnects, wantReqs)
				}
			})
		}
	})

	t.Run("waitWhileDormant_canceled_ctx_beats_queued_command", func(t *testing.T) {
		for _, cmd := range []gRPCWriterCommand{
			&gRPCWriterCommandClose{err: nil},
			&gRPCWriterCommandWrite{p: []byte("x"), done: make(chan struct{})},
		} {
			for range 20 {
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				w := &gRPCWriter{preRunCtx: ctx, hasResource: true, writesChan: make(chan gRPCWriterCommand, 1)}
				w.writesChan <- cmd
				if done, err := w.waitWhileDormant(); !done || !errors.Is(err, context.Canceled) {
					t.Fatalf("waitWhileDormant(%T) = (%v, %v), want (true, context.Canceled)", cmd, done, err)
				}
			}
		}
	})
}

type appendIdleEvictServer struct {
	storagepb.UnimplementedStorageServer

	mu      sync.Mutex
	streams atomic.Int32
	// evictStream is the 1-based stream to evict when evictCh closes; it defaults to 1.
	evictStream int32
	// evictAll evicts every stream after its first flush once evictCh closes.
	evictAll bool
	evictCh  <-chan struct{}
	evictErr error
	// streamErrs maps a 1-based stream number to an error returned immediately on open.
	streamErrs map[int32]error
	// omitResourceOnStream returns PersistedSize instead of Resource on the given 1-based stream.
	omitResourceOnStream int32
	// failActiveFlushStream returns evictErr on the first post-initial flush of the given 1-based stream.
	failActiveFlushStream int32
	omitWriteHandle       bool
	firstMsgs             []*storagepb.BidiWriteObjectRequest
	requestParams         []string
	buf                   []byte
}

func (s *appendIdleEvictServer) snapshot() (string, []*storagepb.BidiWriteObjectRequest, []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return string(s.buf), slices.Clone(s.firstMsgs), slices.Clone(s.requestParams)
}

func (s *appendIdleEvictServer) BidiWriteObject(stream storagepb.Storage_BidiWriteObjectServer) error {
	streamNum := s.streams.Add(1)
	var reqParams string
	if md, ok := metadata.FromIncomingContext(stream.Context()); ok {
		reqParams = strings.Join(md.Get("x-goog-request-params"), ",")
	}
	s.mu.Lock()
	s.requestParams = append(s.requestParams, reqParams)
	s.mu.Unlock()

	if err, ok := s.streamErrs[streamNum]; ok {
		return err
	}

	type recvMsg struct {
		req *storagepb.BidiWriteObjectRequest
		err error
	}
	recvCh := make(chan recvMsg, 1)
	go func() {
		for {
			req, err := stream.Recv()
			select {
			case recvCh <- recvMsg{req: req, err: err}:
			case <-stream.Context().Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()

	evictTarget := max(s.evictStream, 1)
	first, flushedOnce := true, false
	for {
		var evict <-chan struct{}
		if (streamNum == evictTarget || s.evictAll) && flushedOnce {
			evict = s.evictCh
		}
		var res recvMsg
		select {
		case <-evict:
			return s.evictErr
		case res = <-recvCh:
		case <-stream.Context().Done():
			return stream.Context().Err()
		}
		if res.err != nil {
			if res.err == io.EOF {
				return nil
			}
			return res.err
		}
		req, wasFirst := res.req, first
		first = false
		if s.failActiveFlushStream == streamNum && flushedOnce && req.GetFlush() {
			return s.evictErr
		}
		isTakeoverOpen := streamNum == evictTarget && wasFirst && req.GetAppendObjectSpec() != nil && !req.GetFlush() && !req.GetFinishWrite()
		s.mu.Lock()
		if wasFirst {
			s.firstMsgs = append(s.firstMsgs, proto.CloneOf(req))
		}
		if !isTakeoverOpen && req.GetWriteOffset() != int64(len(s.buf)) {
			gotLen := len(s.buf)
			s.mu.Unlock()
			return status.Errorf(codes.OutOfRange, "write_offset = %d, want %d", req.GetWriteOffset(), gotLen)
		}
		s.buf = append(s.buf, req.GetChecksummedData().GetContent()...)
		curLen := len(s.buf)
		s.mu.Unlock()

		if !req.GetFinishWrite() && !req.GetFlush() && !isTakeoverOpen {
			continue
		}
		flushedOnce = true
		resObj := &storagepb.Object{Bucket: "projects/_/buckets/b", Name: "obj", Generation: 1, Size: int64(curLen)}
		if req.GetFinishWrite() {
			resObj.FinalizeTime = timestamppb.Now()
		}
		resp := &storagepb.BidiWriteObjectResponse{
			WriteStatus: &storagepb.BidiWriteObjectResponse_Resource{Resource: resObj},
		}
		if s.omitResourceOnStream == streamNum {
			resp.WriteStatus = &storagepb.BidiWriteObjectResponse_PersistedSize{PersistedSize: int64(curLen)}
		}
		if !s.omitWriteHandle {
			resp.WriteHandle = &storagepb.BidiWriteHandle{Handle: []byte("idle-handle")}
		}
		if err := stream.Send(resp); err != nil {
			return err
		}
		if req.GetFinishWrite() {
			return nil
		}
	}
}

func openFlushedAppendWriter(ctx context.Context, t *testing.T, srv *appendIdleEvictServer, retryOpts []RetryOption, configure func(*Writer)) *Writer {
	t.Helper()
	client := newBufconnGRPCClient(t, srv)
	if len(retryOpts) > 0 {
		client.SetRetry(retryOpts...)
	}
	w := client.Bucket("b").Object("obj").NewWriter(ctx)
	w.Append = true
	if configure != nil {
		configure(w)
	}
	if _, err := w.Write([]byte("hello ")); err != nil {
		t.Fatalf("Writer.Write(initial) failed: %v", err)
	}
	if _, err := w.Flush(); err != nil {
		t.Fatalf("Writer.Flush(initial) failed: %v", err)
	}
	return w
}

func waitForDormant(ctx context.Context, t *testing.T, w *Writer) {
	t.Helper()
	gw := w.iw.(*gRPCWriter)
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for !gw.dormant.Load() {
		select {
		case <-gw.donec:
			t.Fatalf("writer exited before becoming dormant: %v", gw.streamResult)
		case <-ctx.Done():
			t.Fatalf("timed out waiting for dormant writer: %v", ctx.Err())
		case <-ticker.C:
		}
	}
}

func waitForWriterDone(ctx context.Context, t *testing.T, w *Writer) {
	t.Helper()
	select {
	case <-w.donec:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for writer failure: %v", ctx.Err())
	}
}

func countingErrorFunc(calls *atomic.Int32, fn func(error) bool) RetryOption {
	return WithErrorFuncWithContext(func(err error, _ *RetryContext) bool {
		calls.Add(1)
		return fn(err)
	})
}

func TestGRPCWriter_AppendIdleEviction_Reopen(t *testing.T) {
	idleErr := idleEvictedError(t)
	var errFuncCalls atomic.Int32
	tests := []struct {
		name               string
		evictErr           error
		streamErrs         map[int32]error
		evictStream        int32
		retryOpts          []RetryOption
		zeroChunkSize      bool
		writeAfterEviction string
		wantContent        string
		wantStreams        int32
		wantErrFuncCalls   int32
		// wantRoutingTokenOn maps a 0-based stream index to the expected routing_token substring ("" means absent).
		wantRoutingTokenOn map[int]string
	}{
		{
			name:               "clears_stale_token_buffers_small_write_and_follows_redirect",
			evictErr:           idleErr,
			streamErrs:         map[int32]error{1: redirectStatusError(t, "stale-tok"), 3: redirectStatusError(t, "fresh-tok")},
			evictStream:        2,
			retryOpts:          []RetryOption{WithBackoff(gax.Backoff{Initial: time.Millisecond}), countingErrorFunc(&errFuncCalls, ShouldRetry)},
			writeAfterEviction: "world",
			wantContent:        "hello world",
			wantStreams:        4,
			wantRoutingTokenOn: map[int]string{1: "routing_token=stale-tok", 2: "", 3: "routing_token=fresh-tok"},
		},
		{
			name:               "chunk_size_zero_wakes_immediately_on_write",
			evictErr:           idleErr,
			zeroChunkSize:      true,
			writeAfterEviction: "world",
			wantContent:        "hello world",
			wantStreams:        2,
		},
		{
			name:               "idle_redirect_preserves_routing_token_and_skips_empty_flush",
			evictErr:           redirectStatusError(t, "idle-tok"),
			wantContent:        "hello ",
			wantStreams:        2,
			wantRoutingTokenOn: map[int]string{1: "routing_token=idle-tok"},
		},
		{name: "idle_clean_eof_skips_empty_flush", evictErr: nil, wantContent: "hello ", wantStreams: 2},
		{name: "idle_unavailable_default_retry_parks_dormant", evictErr: status.Error(codes.Unavailable, "transient"), writeAfterEviction: "world", wantContent: "hello world", wantStreams: 2},
		{
			name:     "idle_unavailable_custom_retry_parks_dormant",
			evictErr: status.Error(codes.Unavailable, "transient"),
			retryOpts: []RetryOption{WithMaxAttempts(3), WithErrorFuncWithContext(func(err error, rc *RetryContext) bool {
				errFuncCalls.Add(1)
				return rc != nil && rc.Attempt == 1 && rc.InvocationID != "" && rc.Operation == "WriteObject" && rc.Bucket == "b" && rc.Object == "obj" && ShouldRetry(err)
			})},
			writeAfterEviction: "world",
			wantContent:        "hello world",
			wantStreams:        2,
			wantErrFuncCalls:   1,
		},
		{name: "retry_never_and_max_attempts_1", evictErr: idleErr, retryOpts: []RetryOption{WithPolicy(RetryNever), WithMaxAttempts(1)}, writeAfterEviction: "world", wantContent: "hello world", wantStreams: 2},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			errFuncCalls.Store(0)
			evictStream := max(tc.evictStream, 1)
			evictCh := make(chan struct{})
			srv := &appendIdleEvictServer{evictStream: evictStream, evictCh: evictCh, evictErr: tc.evictErr, streamErrs: tc.streamErrs}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			w := openFlushedAppendWriter(ctx, t, srv, tc.retryOpts, func(w *Writer) {
				w.FinalizeOnClose = true
				if tc.zeroChunkSize {
					w.ChunkSize = 0
				}
			})
			close(evictCh)
			waitForDormant(ctx, t, w)
			if got := srv.streams.Load(); got != evictStream || errFuncCalls.Load() != tc.wantErrFuncCalls {
				t.Fatalf("while dormant = (streams=%d, errorFuncCalls=%d), want (%d, %d)", got, errFuncCalls.Load(), evictStream, tc.wantErrFuncCalls)
			}
			if tc.writeAfterEviction != "" {
				if _, err := w.Write([]byte(tc.writeAfterEviction)); err != nil {
					t.Fatalf("Writer.Write(after eviction) failed: %v", err)
				}
				wantAfterWrite := evictStream
				if tc.zeroChunkSize {
					wantAfterWrite = tc.wantStreams
				}
				if got := srv.streams.Load(); got != wantAfterWrite {
					t.Fatalf("srv.streams.Load() = %d after Write, want %d", got, wantAfterWrite)
				}
			}
			if off, err := w.Flush(); err != nil || off != int64(len(tc.wantContent)) {
				t.Fatalf("Writer.Flush() = (%d, %v), want (%d, nil)", off, err, len(tc.wantContent))
			}
			wantAfterFlush := tc.wantStreams
			if tc.writeAfterEviction == "" {
				wantAfterFlush = evictStream
			}
			if got, dormant := srv.streams.Load(), w.iw.(*gRPCWriter).dormant.Load(); got != wantAfterFlush || dormant != (tc.writeAfterEviction == "") {
				t.Fatalf("after Flush = (streams=%d, dormant=%v), want (%d, %v)", got, dormant, wantAfterFlush, tc.writeAfterEviction == "")
			}
			if err := w.Close(); err != nil {
				t.Fatalf("Writer.Close() failed: %v", err)
			}
			gotContent, firstMsgs, reqParams := srv.snapshot()
			if srv.streams.Load() != tc.wantStreams || len(firstMsgs) == 0 || gotContent != tc.wantContent || w.Attrs() == nil || w.Attrs().Size != int64(len(tc.wantContent)) {
				t.Fatalf("result = (streams=%d, firstMsgs=%d, content=%q, attrs=%+v), want (streams=%d, content=%q, size=%d)", srv.streams.Load(), len(firstMsgs), gotContent, w.Attrs(), tc.wantStreams, tc.wantContent, len(tc.wantContent))
			}
			aos := firstMsgs[len(firstMsgs)-1].GetAppendObjectSpec()
			if aos.GetGeneration() != 1 || string(aos.GetWriteHandle().GetHandle()) != "idle-handle" {
				t.Errorf("reopened AppendObjectSpec = (gen=%d, handle=%q), want (1, %q)", aos.GetGeneration(), aos.GetWriteHandle().GetHandle(), "idle-handle")
			}
			for idx, wantSub := range tc.wantRoutingTokenOn {
				if wantSub == "" {
					if strings.Contains(reqParams[idx], "routing_token=") {
						t.Errorf("stream %d x-goog-request-params = %q, want no routing_token", idx+1, reqParams[idx])
					}
				} else if !strings.Contains(reqParams[idx], wantSub) {
					t.Errorf("stream %d x-goog-request-params = %q, want %q", idx+1, reqParams[idx], wantSub)
				}
			}
		})
	}
}

func TestGRPCWriter_AppendTakeoverIdleEviction(t *testing.T) {
	idleErr := idleEvictedError(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	newTakeover := func(t *testing.T, srv *appendIdleEvictServer, finalize bool) (*Writer, int64, error) {
		t.Helper()
		return newBufconnGRPCClient(t, srv).Bucket("b").Object("obj").Generation(1).
			NewWriterFromAppendableObject(ctx, &AppendableWriterOpts{FinalizeOnClose: finalize})
	}

	t.Run("evict_after_takeover_reopens", func(t *testing.T) {
		evictCh := make(chan struct{})
		srv := &appendIdleEvictServer{evictCh: evictCh, evictErr: idleErr, buf: []byte("hello ")}
		w, off, err := newTakeover(t, srv, true)
		if err != nil || off != 6 {
			t.Fatalf("NewWriterFromAppendableObject() = (%d, %v), want (6, nil)", off, err)
		}
		close(evictCh)
		waitForDormant(ctx, t, w)
		if _, err := w.Write([]byte("world")); err != nil {
			t.Fatalf("Writer.Write() failed: %v", err)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("Writer.Close() failed: %v", err)
		}
		gotContent, _, _ := srv.snapshot()
		if got := srv.streams.Load(); got != 2 || gotContent != "hello world" {
			t.Errorf("takeover reopen = (streams=%d, content=%q), want (2, %q)", got, gotContent, "hello world")
		}
	})

	t.Run("initial_failure_before_handle_does_not_park", func(t *testing.T) {
		srv := &appendIdleEvictServer{streamErrs: map[int32]error{1: idleErr}}
		if _, _, err := newTakeover(t, srv, false); status.Code(err) != codes.Aborted || srv.streams.Load() != 1 {
			t.Fatalf("NewWriterFromAppendableObject() = (code=%v, streams=%d), want (Aborted, 1)", status.Code(err), srv.streams.Load())
		}
	})

	t.Run("missing_write_handle_after_takeover_does_not_park", func(t *testing.T) {
		evictCh := make(chan struct{})
		srv := &appendIdleEvictServer{evictCh: evictCh, evictErr: idleErr, omitWriteHandle: true, buf: []byte("hello ")}
		w, off, err := newTakeover(t, srv, false)
		if err != nil || off != 6 {
			t.Fatalf("NewWriterFromAppendableObject() = (%d, %v), want (6, nil)", off, err)
		}
		close(evictCh)
		waitForWriterDone(ctx, t, w)
		if err = w.Close(); status.Code(err) != codes.Aborted || srv.streams.Load() != 1 {
			t.Fatalf("Close() = (code=%v, err=%v, streams=%d), want (Aborted, 1)", status.Code(err), err, srv.streams.Load())
		}
	})

	t.Run("empty_flush_without_resource_surfaces_reopen_error", func(t *testing.T) {
		evictCh := make(chan struct{})
		srv := &appendIdleEvictServer{
			evictCh: evictCh, evictErr: idleErr, omitResourceOnStream: 1, buf: []byte("hello "),
			streamErrs: map[int32]error{2: status.Error(codes.FailedPrecondition, "stale write handle")},
		}
		w, off, err := newTakeover(t, srv, false)
		if err != nil || off != 6 {
			t.Fatalf("NewWriterFromAppendableObject() = (%d, %v), want (6, nil)", off, err)
		}
		close(evictCh)
		waitForDormant(ctx, t, w)
		if _, err := w.Flush(); status.Code(err) != codes.FailedPrecondition || srv.streams.Load() != 2 {
			t.Fatalf("Flush() = (code=%v, err=%v, streams=%d), want (FailedPrecondition, 2)", status.Code(err), err, srv.streams.Load())
		}
	})

	t.Run("empty_flush_without_resource_populates_attrs_and_stays_dormant", func(t *testing.T) {
		evictCh := make(chan struct{})
		srv := &appendIdleEvictServer{
			evictCh: evictCh, evictErr: idleErr, evictAll: true, omitResourceOnStream: 1, buf: []byte("hello "),
		}
		w, off, err := newTakeover(t, srv, false)
		if err != nil || off != 6 {
			t.Fatalf("NewWriterFromAppendableObject() = (%d, %v), want (6, nil)", off, err)
		}
		close(evictCh)
		waitForDormant(ctx, t, w)
		if w.Attrs() != nil {
			t.Fatalf("w.Attrs() before Flush = %+v, want nil", w.Attrs())
		}
		if off, err := w.Flush(); err != nil || off != 6 || srv.streams.Load() != 2 || w.Attrs() == nil || w.Attrs().Size != 6 {
			t.Fatalf("first Flush() = (off=%d, err=%v, streams=%d, attrs=%+v), want (6, nil, 2, size=6)", off, err, srv.streams.Load(), w.Attrs())
		}
		waitForDormant(ctx, t, w)
		if off, err := w.Flush(); err != nil || off != 6 || srv.streams.Load() != 2 || !w.iw.(*gRPCWriter).dormant.Load() {
			t.Fatalf("second Flush() = (off=%d, err=%v, streams=%d, dormant=%v), want (6, nil, 2, true)", off, err, srv.streams.Load(), w.iw.(*gRPCWriter).dormant.Load())
		}
		if err := w.Close(); err != nil || srv.streams.Load() != 2 {
			t.Fatalf("Close() = (%v, streams=%d), want (nil, 2)", err, srv.streams.Load())
		}
	})
}

func TestGRPCWriter_AppendIdleEviction_DormantClose(t *testing.T) {
	idleErr := idleEvictedError(t)
	callerAbortErr := errors.New("caller aborted")
	tests := []struct {
		name                 string
		takeover             bool
		finalizeOnClose      bool
		zeroChunkSize        bool
		omitResourceOnStream int32
		bufferBeforeEviction string
		zeroWriteWhileParked bool
		closeWithErr         error
		cancelCtx            bool
		wantStreams          int32
		wantFinishWrite      bool
		wantContent          string
		wantErr              error
	}{
		{name: "unfinalized_empty_and_zero_write_skips_reconnect", zeroChunkSize: true, zeroWriteWhileParked: true, wantStreams: 1, wantContent: "hello "},
		{name: "unfinalized_without_resource_reconnects", takeover: true, omitResourceOnStream: 1, wantStreams: 2, wantContent: "hello "},
		{name: "finalizing_empty_reconnects", finalizeOnClose: true, wantStreams: 2, wantFinishWrite: true, wantContent: "hello "},
		{name: "unfinalized_buffered_reconnects", bufferBeforeEviction: "world", wantStreams: 2, wantContent: "hello world"},
		{name: "close_with_error_skips_reconnect", closeWithErr: callerAbortErr, wantStreams: 1, wantErr: callerAbortErr},
		{name: "context_canceled_skips_reconnect", cancelCtx: true, wantStreams: 1, wantErr: context.Canceled},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			evictCh := make(chan struct{})
			srv := &appendIdleEvictServer{evictCh: evictCh, evictErr: idleErr, omitResourceOnStream: tc.omitResourceOnStream}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			var w *Writer
			if tc.takeover {
				srv.buf = []byte("hello ")
				var err error
				w, _, err = newBufconnGRPCClient(t, srv).Bucket("b").Object("obj").Generation(1).
					NewWriterFromAppendableObject(ctx, &AppendableWriterOpts{FinalizeOnClose: tc.finalizeOnClose})
				if err != nil {
					t.Fatalf("NewWriterFromAppendableObject() failed: %v", err)
				}
			} else {
				w = openFlushedAppendWriter(ctx, t, srv, nil, func(w *Writer) {
					w.FinalizeOnClose = tc.finalizeOnClose
					if tc.zeroChunkSize {
						w.ChunkSize = 0
					}
				})
			}
			if tc.bufferBeforeEviction != "" {
				if _, err := w.Write([]byte(tc.bufferBeforeEviction)); err != nil {
					t.Fatalf("Writer.Write(buffered) failed: %v", err)
				}
			}
			close(evictCh)
			waitForDormant(ctx, t, w)

			if tc.zeroWriteWhileParked {
				if n, err := w.Write(nil); n != 0 || err != nil {
					t.Fatalf("Writer.Write(nil) = (%d, %v), want (0, nil)", n, err)
				}
			}
			if tc.cancelCtx {
				cancel()
			}
			if tc.closeWithErr != nil {
				_ = w.CloseWithError(tc.closeWithErr)
			}
			if err := w.Close(); !errors.Is(err, tc.wantErr) {
				t.Fatalf("Writer.Close() = %v, want %v", err, tc.wantErr)
			}
			if got := srv.streams.Load(); got != tc.wantStreams {
				t.Errorf("srv.streams.Load() = %d, want %d", got, tc.wantStreams)
			}
			if tc.wantErr != nil {
				return
			}
			gotContent, firstMsgs, _ := srv.snapshot()
			if w.Attrs() == nil || w.Attrs().Generation != 1 || gotContent != tc.wantContent {
				t.Errorf("result = (attrs=%+v, content=%q), want (gen=1, content=%q)", w.Attrs(), gotContent, tc.wantContent)
			}
			if tc.wantFinishWrite && (len(firstMsgs) < 2 || !firstMsgs[1].GetFinishWrite()) {
				t.Errorf("stream 2 FinishWrite = %v, want true", len(firstMsgs) >= 2 && firstMsgs[1].GetFinishWrite())
			}
		})
	}
}

func TestGRPCWriter_AppendIdleEviction_Errors(t *testing.T) {
	idleErr := idleEvictedError(t)
	unavailableErr := status.Error(codes.Unavailable, "transient")

	t.Run("immediate_idle_failure", func(t *testing.T) {
		var errFuncCalls atomic.Int32
		tests := []struct {
			name            string
			evictErr        error
			omitWriteHandle bool
			retryOpts       []RetryOption
			wantErrFuncCall bool
			wantCode        codes.Code
		}{
			{name: "unrelated_aborted_default_retry", evictErr: status.Error(codes.Aborted, "concurrent writer conflict"), wantCode: codes.Aborted},
			{name: "missing_write_handle", evictErr: idleErr, omitWriteHandle: true, wantCode: codes.Aborted},
			{name: "idle_unavailable_retry_never", evictErr: unavailableErr, retryOpts: []RetryOption{WithPolicy(RetryNever)}, wantCode: codes.Unavailable},
			{name: "idle_unavailable_max_attempts_1", evictErr: unavailableErr, retryOpts: []RetryOption{WithMaxAttempts(1)}, wantCode: codes.Unavailable},
			{name: "idle_unavailable_custom_error_func", evictErr: unavailableErr, retryOpts: []RetryOption{countingErrorFunc(&errFuncCalls, func(error) bool { return false })}, wantErrFuncCall: true, wantCode: codes.Unavailable},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				errFuncCalls.Store(0)
				evictCh := make(chan struct{})
				srv := &appendIdleEvictServer{evictCh: evictCh, evictErr: tc.evictErr, omitWriteHandle: tc.omitWriteHandle}
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				w := openFlushedAppendWriter(ctx, t, srv, tc.retryOpts, nil)
				close(evictCh)
				waitForWriterDone(ctx, t, w)
				if err := w.Close(); status.Code(err) != tc.wantCode || srv.streams.Load() != 1 {
					t.Fatalf("post-eviction = (code=%v err=%v streams=%d), want (code=%v streams=1)", status.Code(err), err, srv.streams.Load(), tc.wantCode)
				}
				if tc.wantErrFuncCall && errFuncCalls.Load() != 1 {
					t.Errorf("custom ErrorFunc calls = %d, want 1", errFuncCalls.Load())
				} else if !tc.wantErrFuncCall && errFuncCalls.Load() != 0 {
					t.Errorf("custom ErrorFunc calls = %d, want 0", errFuncCalls.Load())
				}
			})
		}
	})

	t.Run("active_flush_eviction", func(t *testing.T) {
		var errFuncCalls atomic.Int32
		tests := []struct {
			name            string
			streamErrs      map[int32]error
			failStream      int32
			omitWriteHandle bool
			retryOpts       []RetryOption
			wantCode        codes.Code
			wantStreams     int32
		}{
			{
				name:        "retries_and_clears_routing_token",
				streamErrs:  map[int32]error{1: redirectStatusError(t, "stale-tok")},
				failStream:  2,
				retryOpts:   []RetryOption{WithBackoff(gax.Backoff{Initial: time.Millisecond}), WithMaxAttempts(3), countingErrorFunc(&errFuncCalls, ShouldRetry)},
				wantCode:    codes.OK,
				wantStreams: 3,
			},
			{name: "retry_never_fails", failStream: 1, retryOpts: []RetryOption{WithPolicy(RetryNever)}, wantCode: codes.Aborted, wantStreams: 1},
			{name: "max_attempts_1_fails", failStream: 1, retryOpts: []RetryOption{WithMaxAttempts(1)}, wantCode: codes.Aborted, wantStreams: 1},
			{name: "without_write_handle_fails", failStream: 1, omitWriteHandle: true, wantCode: codes.Aborted, wantStreams: 1},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				errFuncCalls.Store(0)
				srv := &appendIdleEvictServer{evictErr: idleErr, streamErrs: tc.streamErrs, failActiveFlushStream: tc.failStream, omitWriteHandle: tc.omitWriteHandle}
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				w := openFlushedAppendWriter(ctx, t, srv, tc.retryOpts, nil)
				if _, err := w.Write([]byte("world")); err != nil {
					t.Fatalf("Writer.Write() failed: %v", err)
				}
				off, err := w.Flush()
				if status.Code(err) != tc.wantCode || srv.streams.Load() != tc.wantStreams || errFuncCalls.Load() != 0 {
					t.Fatalf("Flush() = (off=%d, code=%v, err=%v, streams=%d, errFuncCalls=%d), want (code=%v, streams=%d, errFuncCalls=0)", off, status.Code(err), err, srv.streams.Load(), errFuncCalls.Load(), tc.wantCode, tc.wantStreams)
				}
				if tc.wantCode != codes.OK {
					return
				}
				if err := w.Close(); err != nil {
					t.Fatalf("Writer.Close() failed: %v", err)
				}
				gotContent, _, reqParams := srv.snapshot()
				if off != 11 || gotContent != "hello world" || !strings.Contains(reqParams[1], "routing_token=stale-tok") || strings.Contains(reqParams[2], "routing_token=") {
					t.Errorf("retry result = (off=%d, content=%q, params=%v), want (11, \"hello world\", stale-tok on stream 2 and none on stream 3)", off, gotContent, reqParams)
				}
			})
		}
	})

	t.Run("takeover_conflict_on_reconnect", func(t *testing.T) {
		evictCh := make(chan struct{})
		srv := &appendIdleEvictServer{evictCh: evictCh, evictErr: idleErr, streamErrs: map[int32]error{2: status.Error(codes.FailedPrecondition, "stale write handle")}}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		w := openFlushedAppendWriter(ctx, t, srv, nil, nil)
		close(evictCh)
		waitForDormant(ctx, t, w)
		if _, err := w.Write([]byte("world")); err != nil {
			t.Fatalf("Writer.Write() failed: %v", err)
		}
		if _, err := w.Flush(); status.Code(err) != codes.FailedPrecondition || srv.streams.Load() != 2 {
			t.Fatalf("Flush() = (code=%v err=%v streams=%d), want (FailedPrecondition, 2)", status.Code(err), err, srv.streams.Load())
		}
	})
}
