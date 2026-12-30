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
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	vkit "cloud.google.com/go/firestore/apiv1"
	pb "cloud.google.com/go/firestore/apiv1/firestorepb"
	"golang.org/x/sync/semaphore"
	"golang.org/x/time/rate"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

const (
	// maxBatchSize is the max number of writes to send in a request.
	maxBatchSize = 20
	// maxBatchPayloadBytes is the max wire payload size (10 MiB) targeted per
	// BatchWriteRequest. A single write exceeding this budget is still sent solo.
	maxBatchPayloadBytes = 10 * 1024 * 1024
	// maxRetryAttempts is the max number of times to retry a write.
	maxRetryAttempts = 10
	// defaultStartingMaximumOpsPerSecond is the starting max number of requests to the service per second.
	defaultStartingMaximumOpsPerSecond = 500
	// maxWritesPerSecond is the starting limit of writes allowed to callers per second.
	maxWritesPerSecond = maxBatchSize * defaultStartingMaximumOpsPerSecond
	// defaultDelayThreshold is how long a partial batch waits before being sent.
	defaultDelayThreshold = time.Second
	// defaultBufferedByteLimit is the default max total bytes buffered across pending writes.
	defaultBufferedByteLimit = 1e9
)

var (
	batchWriteRetryCodes = map[codes.Code]bool{
		codes.ResourceExhausted: true,
		codes.Unavailable:       true,
		codes.Aborted:           true,
	}

	// restBatchWriteMarshalOpts matches the protojson options used by apiv1's
	// REST BatchWrite transport so wire-size measurements agree with the actual
	// HTTP request body bytes (including per-process detrand comma spacing).
	restBatchWriteMarshalOpts = protojson.MarshalOptions{
		AllowPartial:   true,
		UseEnumNumbers: true,
	}
)

// bulkWriterResult contains the WriteResult or error results from an individual
// write to the database.
type bulkWriterResult struct {
	result *pb.WriteResult // (cached) result from the operation
	err    error           // (cached) any errors that occurred
}

// BulkWriterJob provides read-only access to the results of a BulkWriter write attempt.
type BulkWriterJob struct {
	resultChan  chan bulkWriterResult // send errors and results to this channel
	write       *pb.Write             // the write to apply to the database
	wireSize    int                   // per-write serialized wire bytes on the active transport
	semWeight   int                   // backpressure semaphore weight acquired for this job
	flushWG     *sync.WaitGroup       // flush epoch WaitGroup awaiting this job's terminal settlement
	attempts    int                   // number of times this write has been attempted
	resultsLock sync.Mutex            // guards the cached result and err values for the job
	result      *WriteResult          // (cached) result from the operation
	err         error                 // (cached) any errors that occurred
	ctx         context.Context       // context for canceling/timing out results
}

// Results gets the results of the BulkWriter write attempt.
// This method blocks if the results for this BulkWriterJob haven't been
// received.
func (j *BulkWriterJob) Results() (*WriteResult, error) {
	j.resultsLock.Lock()
	defer j.resultsLock.Unlock()
	if j.result == nil && j.err == nil {
		j.result, j.err = j.processResults() // cache the results for additional calls
	}
	return j.result, j.err
}

// processResults checks for errors returned from send() and packages up the
// results as WriteResult objects.
func (j *BulkWriterJob) processResults() (*WriteResult, error) {
	select {
	case <-j.ctx.Done():
		return nil, j.ctx.Err()
	case bwr := <-j.resultChan:
		if bwr.err != nil {
			return nil, bwr.err
		}
		return writeResultFromProto(bwr.result)
	}
}

// A BulkWriter supports concurrent writes to multiple documents. The BulkWriter
// submits document writes in maximum batches of 20 writes per request and targets
// a 10 MiB wire payload budget per request (sending any single write that exceeds
// 10 MiB in its own request). Each request can contain many different document
// writes: create, delete, update, and set are all supported.
//
// Only one operation (create, set, update, delete) per document is allowed.
// BulkWriter cannot promise atomicity: individual writes can fail or succeed
// independent of each other. Bulkwriter does not apply writes in any set order;
// thus a document can't have set on it immediately after creation.
type BulkWriter struct {
	database           string             // the database as resource name: projects/[PROJECT]/databases/[DATABASE]
	vc                 *vkit.Client       // internal client
	isREST             bool               // whether vc uses REST JSON transport
	maxOpsPerSecond    int                // number of requests that can be sent per second
	docUpdatePaths     map[string]bool    // document paths with corresponding writes in the queue
	docUpdatePathsLock sync.Mutex         // guards docUpdatePaths
	limiter            rate.Limiter       // limit requests to server to <= 500 qps
	batcher            *bulkWriterBatcher // byte-aware write batcher
	ctx                context.Context    // context for canceling all BulkWriter operations
	isOpenLock         sync.RWMutex       // guards isOpen and serializes End() against enqueue
	isOpen             bool               // flag that the BulkWriter is open
}

func restBatchRequestOverhead(database string) (baseBytes, sepBytes int) {
	emptyOne, err := restBatchWriteMarshalOpts.Marshal(&pb.BatchWriteRequest{
		Database: database,
		Writes:   []*pb.Write{{}},
	})
	if err != nil {
		baseBytes = len(`{"database":"","writes":[]}`) + len(database)
	} else {
		baseBytes = len(emptyOne) - len("{}")
	}

	oneNoDB, err1 := restBatchWriteMarshalOpts.Marshal(&pb.BatchWriteRequest{
		Writes: []*pb.Write{{}},
	})
	twoNoDB, err2 := restBatchWriteMarshalOpts.Marshal(&pb.BatchWriteRequest{
		Writes: []*pb.Write{{}, {}},
	})
	if err1 != nil || err2 != nil {
		sepBytes = 2
	} else {
		sepBytes = len(twoNoDB) - len(oneNoDB) - len("{}")
	}
	return baseBytes, sepBytes
}

// newBulkWriter creates a new instance of the BulkWriter.
func newBulkWriter(ctx context.Context, c *Client, database string) *BulkWriter {
	// Although typically we shouldn't store Context objects, in this case we
	// need to pass this Context through to the batcher handler.
	ctx = withResourceHeader(ctx, c.path())

	var baseRequestBytes, restWriteSepBytes int
	if c.isREST {
		baseRequestBytes, restWriteSepBytes = restBatchRequestOverhead(database)
	} else {
		baseRequestBytes = proto.Size(&pb.BatchWriteRequest{Database: database})
	}

	bw := &BulkWriter{
		database:        database,
		vc:              c.c,
		isREST:          c.isREST,
		isOpen:          true,
		maxOpsPerSecond: defaultStartingMaximumOpsPerSecond,
		docUpdatePaths:  make(map[string]bool),
		ctx:             ctx,
		limiter:         *rate.NewLimiter(rate.Limit(maxWritesPerSecond), 1),
	}

	// Can't initialize within struct above; need instance reference to BulkWriter.send().
	bw.batcher = newBulkWriterBatcher(bulkWriterBatcherConfig{
		handlerLimit:      bw.maxOpsPerSecond,
		maxCount:          maxBatchSize,
		maxPayloadBytes:   maxBatchPayloadBytes,
		baseBytes:         baseRequestBytes,
		sepBytes:          restWriteSepBytes,
		delayThreshold:    defaultDelayThreshold,
		bufferedByteLimit: defaultBufferedByteLimit,
		handler:           bw.send,
	})

	return bw
}

func (bw *BulkWriter) measureWrite(w *pb.Write) (wireSize, bufferedBytes int, err error) {
	if bw.isREST {
		b, err := restBatchWriteMarshalOpts.Marshal(w)
		if err != nil {
			return 0, 0, err
		}
		return len(b), len(b), nil
	}
	return proto.Size(&pb.BatchWriteRequest{Writes: []*pb.Write{w}}), proto.Size(w), nil
}

// End sends all enqueued writes in parallel and closes the BulkWriter to new requests.
// After calling End(), calling any additional method automatically returns
// with an error. This method completes when there are no more pending writes
// in the queue.
func (bw *BulkWriter) End() {
	bw.isOpenLock.Lock()
	bw.isOpen = false
	bw.isOpenLock.Unlock()
	bw.Flush()
}

// Flush commits all writes that have been enqueued up to this point in parallel.
// This method blocks execution.
func (bw *BulkWriter) Flush() {
	bw.batcher.Flush()
}

// Create adds a document creation write to the queue of writes to send.
// Note: You cannot write to (Create, Update, Set, or Delete) the same document more than once.
func (bw *BulkWriter) Create(doc *DocumentRef, datum interface{}) (*BulkWriterJob, error) {
	if err := bw.precheckWrite(doc); err != nil {
		return nil, err
	}

	w, err := doc.newCreateWrites(datum)
	if err != nil {
		return nil, fmt.Errorf("firestore: cannot create %v with %v. %w", doc.ID, datum, err)
	}

	if len(w) == 0 {
		return nil, errors.New("firestore: no document writes generated for bulkwriter")
	}
	if len(w) > 1 {
		return nil, fmt.Errorf("firestore: too many document writes sent to bulkwriter")
	}

	return bw.enqueueWrite(doc.shortPath, w[0])
}

// Delete adds a document deletion write to the queue of writes to send.
// Note: You cannot write to (Create, Update, Set, or Delete) the same document more than once.
func (bw *BulkWriter) Delete(doc *DocumentRef, preconds ...Precondition) (*BulkWriterJob, error) {
	if err := bw.precheckWrite(doc); err != nil {
		return nil, err
	}

	w, err := doc.newDeleteWrites(preconds)
	if err != nil {
		return nil, fmt.Errorf("firestore: cannot delete doc %v. %w", doc.ID, err)
	}

	if len(w) == 0 {
		return nil, errors.New("firestore: no document writes generated for bulkwriter")
	}
	if len(w) > 1 {
		return nil, fmt.Errorf("firestore: too many document writes sent to bulkwriter")
	}

	return bw.enqueueWrite(doc.shortPath, w[0])
}

// Set adds a document set write to the queue of writes to send.
// Note: You cannot write to (Create, Update, Set, or Delete) the same document more than once.
func (bw *BulkWriter) Set(doc *DocumentRef, datum interface{}, opts ...SetOption) (*BulkWriterJob, error) {
	if err := bw.precheckWrite(doc); err != nil {
		return nil, err
	}

	w, err := doc.newSetWrites(datum, opts)
	if err != nil {
		return nil, fmt.Errorf("firestore: cannot set %v on doc %v. %w", datum, doc.ID, err)
	}

	if len(w) == 0 {
		return nil, errors.New("firestore: no document writes generated for bulkwriter")
	}
	if len(w) > 1 {
		return nil, fmt.Errorf("firestore: too many writes sent to bulkwriter")
	}

	return bw.enqueueWrite(doc.shortPath, w[0])
}

// Update adds a document update write to the queue of writes to send.
// Note: You cannot write to (Create, Update, Set, or Delete) the same document more than once.
func (bw *BulkWriter) Update(doc *DocumentRef, updates []Update, preconds ...Precondition) (*BulkWriterJob, error) {
	if err := bw.precheckWrite(doc); err != nil {
		return nil, err
	}

	w, err := doc.newUpdatePathWrites(updates, preconds)
	if err != nil {
		return nil, fmt.Errorf("firestore: cannot update doc %v. %w", doc.ID, err)
	}

	if len(w) == 0 {
		return nil, errors.New("firestore: no document writes generated for bulkwriter")
	}
	if len(w) > 1 {
		return nil, fmt.Errorf("firestore: too many writes sent to bulkwriter")
	}

	return bw.enqueueWrite(doc.shortPath, w[0])
}

// precheckWrite performs a read-only fast-fail check before building and
// measuring a write so failed builds or canceled waits never poison docUpdatePaths.
func (bw *BulkWriter) precheckWrite(doc *DocumentRef) error {
	bw.isOpenLock.RLock()
	open := bw.isOpen
	bw.isOpenLock.RUnlock()
	if !open {
		return errors.New("firestore: BulkWriter has been closed")
	}

	if doc == nil {
		return errors.New("firestore: nil document contents")
	}

	bw.docUpdatePathsLock.Lock()
	_, havePath := bw.docUpdatePaths[doc.shortPath]
	bw.docUpdatePathsLock.Unlock()
	if havePath {
		return fmt.Errorf("firestore: BulkWriter received duplicate write for path: %v", doc.shortPath)
	}

	return nil
}

// enqueueWrite measures wire/backpressure sizes, waits for rate/memory budgets
// without holding locks, and atomically records shortPath and enqueues the job.
func (bw *BulkWriter) enqueueWrite(shortPath string, w *pb.Write) (*BulkWriterJob, error) {
	wireSize, bufferedBytes, err := bw.measureWrite(w)
	if err != nil {
		return nil, err
	}

	if err := bw.limiter.Wait(bw.ctx); err != nil {
		return nil, err
	}

	semWeight, err := bw.batcher.acquire(bw.ctx, bufferedBytes)
	if err != nil {
		return nil, err
	}

	bw.isOpenLock.RLock()
	if !bw.isOpen {
		bw.isOpenLock.RUnlock()
		bw.batcher.release(semWeight)
		return nil, errors.New("firestore: BulkWriter has been closed")
	}

	bw.docUpdatePathsLock.Lock()
	if bw.docUpdatePaths[shortPath] {
		bw.docUpdatePathsLock.Unlock()
		bw.isOpenLock.RUnlock()
		bw.batcher.release(semWeight)
		return nil, fmt.Errorf("firestore: BulkWriter received duplicate write for path: %v", shortPath)
	}
	bw.docUpdatePaths[shortPath] = true
	bw.docUpdatePathsLock.Unlock()

	j := &BulkWriterJob{
		resultChan: make(chan bulkWriterResult, 1),
		write:      w,
		wireSize:   wireSize,
		semWeight:  semWeight,
		ctx:        bw.ctx,
	}
	bw.batcher.enqueue(j)
	bw.isOpenLock.RUnlock()

	return j, nil
}

// send transmits writes to the service and matches response results to job channels.
func (bw *BulkWriter) send(batch []*BulkWriterJob) {
	if len(batch) == 0 {
		return
	}

	select {
	case <-bw.ctx.Done():
		for _, j := range batch {
			bw.batcher.finishJob(j, nil, bw.ctx.Err())
		}
		return
	default:
	}

	ws := make([]*pb.Write, len(batch))
	for i, j := range batch {
		ws[i] = j.write
	}

	bwr := &pb.BatchWriteRequest{
		Database: bw.database,
		Writes:   ws,
	}

	resp, err := bw.vc.BatchWrite(bw.ctx, bwr)
	if err != nil {
		for _, j := range batch {
			bw.batcher.finishJob(j, nil, err)
		}
		return
	}

	writeResults := resp.GetWriteResults()
	statuses := resp.GetStatus()
	if len(writeResults) != len(batch) || len(statuses) != len(batch) {
		mismatchErr := fmt.Errorf("firestore: BatchWrite response length mismatch: got %d write results and %d statuses for %d writes",
			len(writeResults), len(statuses), len(batch))
		for _, j := range batch {
			bw.batcher.finishJob(j, nil, mismatchErr)
		}
		return
	}

	var retryJobs []*BulkWriterJob
	for i, j := range batch {
		s := statuses[i]
		c := s.GetCode()
		if c == 0 {
			bw.batcher.finishJob(j, writeResults[i], nil)
			continue
		}

		j.attempts++
		if j.attempts >= maxRetryAttempts || !batchWriteRetryCodes[codes.Code(c)] {
			bw.batcher.finishJob(j, nil, status.Error(codes.Code(c), s.GetMessage()))
			continue
		}
		if bw.ctx.Err() != nil {
			bw.batcher.finishJob(j, nil, bw.ctx.Err())
			continue
		}
		retryJobs = append(retryJobs, j)
	}

	if len(retryJobs) > 0 {
		bw.batcher.requeueRetries(retryJobs)
	}
}

type bulkWriterBatch struct {
	jobs      []*BulkWriterJob
	wireBytes int
	next      *bulkWriterBatch
}

type bulkWriterBatcherConfig struct {
	handlerLimit      int
	maxCount          int
	maxPayloadBytes   int
	baseBytes         int
	sepBytes          int
	delayThreshold    time.Duration
	bufferedByteLimit int
	handler           func([]*BulkWriterJob)
}

// bulkWriterBatcher batches BulkWriterJob entries by write count and transport
// wire byte budget, dispatching batches concurrently up to handlerLimit.
//
// Lock ordering: BulkWriter.isOpenLock -> bulkWriterBatcher.mu.
// sem is acquired and released without holding either lock.
type bulkWriterBatcher struct {
	handlerLimit      int
	maxCount          int
	maxPayloadBytes   int
	baseBytes         int
	sepBytes          int
	delayThreshold    time.Duration
	bufferedByteLimit int
	handler           func([]*BulkWriterJob)

	semOnce  sync.Once
	semLimit int
	sem      *semaphore.Weighted

	mu            sync.Mutex
	curBatch      *bulkWriterBatch
	head          *bulkWriterBatch
	tail          *bulkWriterBatch
	handlerCount  int
	flushTimer    *time.Timer
	curFlush      *sync.WaitGroup
	prevFlush     <-chan struct{}
	activeFlushes int
}

func newBulkWriterBatcher(cfg bulkWriterBatcherConfig) *bulkWriterBatcher {
	if cfg.handlerLimit <= 0 {
		cfg.handlerLimit = 1
	}
	if cfg.maxCount <= 0 {
		cfg.maxCount = maxBatchSize
	}
	if cfg.maxPayloadBytes <= 0 {
		cfg.maxPayloadBytes = maxBatchPayloadBytes
	}
	if cfg.delayThreshold <= 0 {
		cfg.delayThreshold = defaultDelayThreshold
	}
	if cfg.bufferedByteLimit <= 0 {
		cfg.bufferedByteLimit = defaultBufferedByteLimit
	}
	return &bulkWriterBatcher{
		handlerLimit:      cfg.handlerLimit,
		maxCount:          cfg.maxCount,
		maxPayloadBytes:   cfg.maxPayloadBytes,
		baseBytes:         cfg.baseBytes,
		sepBytes:          cfg.sepBytes,
		delayThreshold:    cfg.delayThreshold,
		bufferedByteLimit: cfg.bufferedByteLimit,
		handler:           cfg.handler,
		curFlush:          &sync.WaitGroup{},
	}
}

func (b *bulkWriterBatcher) initSem() {
	b.semOnce.Do(func() {
		limit := b.bufferedByteLimit
		if limit <= 0 {
			limit = defaultBufferedByteLimit
		}
		b.semLimit = limit
		b.sem = semaphore.NewWeighted(int64(limit))
	})
}

func (b *bulkWriterBatcher) acquire(ctx context.Context, bufferedBytes int) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	b.initSem()
	weight := min(max(bufferedBytes, 0), b.semLimit)
	if weight == 0 {
		return 0, nil
	}
	if err := b.sem.Acquire(ctx, int64(weight)); err != nil {
		return 0, err
	}
	return weight, nil
}

func (b *bulkWriterBatcher) release(weight int) {
	if weight > 0 {
		b.sem.Release(int64(weight))
	}
}

func (b *bulkWriterBatcher) enqueue(j *BulkWriterJob) {
	b.mu.Lock()
	defer b.mu.Unlock()
	j.flushWG = b.curFlush
	j.flushWG.Add(1)
	b.addJobLocked(j)
}

func (b *bulkWriterBatcher) requeueRetries(jobs []*BulkWriterJob) {
	if len(jobs) == 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, j := range jobs {
		b.addJobLocked(j)
	}
	if b.activeFlushes > 0 && b.curBatch != nil {
		b.enqueueCurBatchLocked()
	}
}

func (b *bulkWriterBatcher) finishJob(j *BulkWriterJob, res *pb.WriteResult, err error) {
	b.release(j.semWeight)
	j.resultChan <- bulkWriterResult{result: res, err: err}
	close(j.resultChan)
	j.flushWG.Done()
}

func (b *bulkWriterBatcher) Flush() {
	b.mu.Lock()
	b.activeFlushes++
	b.enqueueCurBatchLocked()
	wg := b.curFlush
	b.curFlush = &sync.WaitGroup{}
	prev := b.prevFlush
	next := make(chan struct{})
	b.prevFlush = next
	b.mu.Unlock()

	defer func() {
		b.mu.Lock()
		b.activeFlushes--
		b.mu.Unlock()
		close(next)
	}()

	if prev != nil {
		<-prev
	}
	wg.Wait()
}

func (b *bulkWriterBatcher) canFit(bu *bulkWriterBatch, wireSize int) bool {
	if len(bu.jobs) >= b.maxCount {
		return false
	}
	if len(bu.jobs) == 0 {
		return true
	}
	return bu.wireBytes+b.sepBytes+wireSize <= b.maxPayloadBytes
}

func (b *bulkWriterBatcher) appendToBatch(bu *bulkWriterBatch, j *BulkWriterJob) {
	if len(bu.jobs) == 0 {
		bu.wireBytes = b.baseBytes + j.wireSize
	} else {
		bu.wireBytes += b.sepBytes + j.wireSize
	}
	bu.jobs = append(bu.jobs, j)
}

func (b *bulkWriterBatcher) addJobLocked(j *BulkWriterJob) {
	if b.tail != nil && b.curBatch == nil && b.canFit(b.tail, j.wireSize) {
		b.appendToBatch(b.tail, j)
		return
	}
	if b.curBatch != nil && !b.canFit(b.curBatch, j.wireSize) {
		b.enqueueCurBatchLocked()
	}
	if b.curBatch == nil {
		b.curBatch = &bulkWriterBatch{wireBytes: b.baseBytes}
	}
	b.appendToBatch(b.curBatch, j)
	if len(b.curBatch.jobs) >= b.maxCount || b.curBatch.wireBytes >= b.maxPayloadBytes {
		b.enqueueCurBatchLocked()
	} else if b.flushTimer == nil {
		expected := b.curBatch
		b.flushTimer = time.AfterFunc(b.delayThreshold, func() {
			b.flushIfCurrent(expected)
		})
	}
}

func (b *bulkWriterBatcher) flushIfCurrent(expected *bulkWriterBatch) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.curBatch == expected {
		b.enqueueCurBatchLocked()
	}
}

func (b *bulkWriterBatcher) enqueueCurBatchLocked() {
	if b.curBatch == nil {
		return
	}
	bu := b.curBatch
	b.curBatch = nil
	if b.flushTimer != nil {
		b.flushTimer.Stop()
		b.flushTimer = nil
	}
	b.enqueueBatchLocked(bu)
}

func (b *bulkWriterBatcher) enqueueBatchLocked(bu *bulkWriterBatch) {
	if b.head == nil {
		b.head = bu
		b.tail = bu
	} else {
		b.tail.next = bu
		b.tail = bu
	}
	if b.handlerCount < b.handlerLimit {
		b.handlerCount++
		go b.runHandler()
	}
}

func (b *bulkWriterBatcher) runHandler() {
	for {
		b.mu.Lock()
		if b.head == nil {
			b.handlerCount--
			b.mu.Unlock()
			return
		}
		bu := b.head
		b.head = bu.next
		if b.head == nil {
			b.tail = nil
		}
		bu.next = nil
		b.mu.Unlock()

		b.handler(bu.jobs)
	}
}
