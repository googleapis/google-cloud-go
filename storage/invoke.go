// Copyright 2014 Google LLC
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
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/internal/version"
	sinternal "cloud.google.com/go/storage/internal"
	"github.com/google/uuid"
	gax "github.com/googleapis/gax-go/v2"
	"github.com/googleapis/gax-go/v2/callctx"
	"google.golang.org/api/googleapi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var defaultRetry *retryConfig = &retryConfig{}
var xGoogDefaultHeader = fmt.Sprintf("gl-go/%s gccl/%s", version.Go(), sinternal.Version)

const (
	xGoogHeaderKey            = "x-goog-api-client"
	idempotencyHeaderKey      = "x-goog-gcs-idempotency-token"
	cookieHeaderKey           = "cookie"
	directpathCookieHeaderKey = "x-directpath-tracing-cookie"
)

var (
	cookieHeader = sync.OnceValue(func() string {
		return os.Getenv("GOOGLE_SDK_GO_TRACING_COOKIE")
	})
)

// runShouldRetry calls the configured shouldRetry function if it exists,
// otherwise it falls back to the default ShouldRetry function.
func (r *retryConfig) runShouldRetry(err error, retryCtx *RetryContext) bool {
	if r == nil || r.shouldRetry == nil {
		return ShouldRetry(err)
	}

	return r.shouldRetry(err, retryCtx)
}

// runOptions holds optional metadata for retry contexts.
type runOptions struct {
	operation   string
	bucket      string
	object      string
	shouldReset func() bool
	retryState  *readerRetryState
}

// runOption configures optional metadata for retry contexts.
type runOption func(*runOptions)

// withOperation specifies the operation name for retry context.
func withOperation(op string) runOption {
	return func(o *runOptions) { o.operation = op }
}

// withBucket specifies the bucket name for retry context.
func withBucket(bucket string) runOption {
	return func(o *runOptions) { o.bucket = bucket }
}

// withObject specifies the object name for retry context.
func withObject(object string) runOption {
	return func(o *runOptions) { o.object = object }
}

// withProgressReset specifies a callback checked after each failed call. If it
// returns true, the attempt counter and backoff are reset so that maxAttempts
// and backoff apply per unit of progress (per chunk for the gRPC Writer).
//
// Only the attempt counter and backoff are reset. The invocation ID and
// idempotency token are minted once per run() and span the whole operation,
// because every gRPC reconnect resumes the same BidiWriteObject session.
// This differs from the HTTP transport, which mints a new invocation ID per
// chunk; the gccl-attempt-count header therefore restarts at 1 after progress.
//
// TODO: run() owns the attempt counter and backoff while the gRPC Writer owns
// the per-chunk deadline (chunkRetryBudget); the writer should own all three.
func withProgressReset(fn func() bool) runOption {
	return func(o *runOptions) { o.shouldReset = fn }
}

// withRetryState shares retry tracking state across multiple run calls for a
// single HTTP reader.
func withRetryState(st *readerRetryState) runOption {
	return func(o *runOptions) { o.retryState = st }
}

// cloneBackoff copies the configured parameters of src into a fresh Backoff
// with reset internal state.
func cloneBackoff(src *gax.Backoff) gax.Backoff {
	if src == nil {
		return gax.Backoff{}
	}
	return gax.Backoff{
		Multiplier: src.Multiplier,
		Initial:    src.Initial,
		Max:        src.Max,
	}
}

func retryDisabled(retry *retryConfig, isIdempotent bool) bool {
	return (retry.policy == RetryIdempotent && !isIdempotent) || retry.policy == RetryNever
}

func retryDeadlineErr(limit time.Duration, attempts int, lastErr error) error {
	return fmt.Errorf("storage: retry deadline of %s reached after %v attempts; last error: %w", limit, attempts, lastErr)
}

func maxAttemptsErr(maxAttempts int, lastErr error) error {
	return fmt.Errorf("storage: retry failed after %v attempts; last error: %w", maxAttempts, lastErr)
}

func sleepBackoff(ctx context.Context, pause time.Duration, lastErr error) error {
	backoffStart := time.Now()
	ctxErr := gax.Sleep(ctx, pause)
	// The backoff is recorded even if ctx ended during the sleep so that the
	// trace shows the time spent waiting before giving up.
	recordRetryBackoff(ctx, backoffStart)
	if ctxErr != nil {
		return wrappedCallErr{ctxErr: ctxErr, wrappedErr: lastErr}
	}
	return nil
}

// readerRetryState shares retry identity, attempt count, backoff, and deadline
// across an HTTP reader's initial open and mid-stream reopens. It is not safe
// for concurrent use, expects the same retry and isIdempotent arguments to be
// passed to run, and must not be combined with withProgressReset.
type readerRetryState struct {
	invocationID     string
	attempts         int
	initialBo, bo    gax.Backoff
	retryStart       time.Time
	lastProgressSeen int64
	lastErr          error
	retry            *retryConfig
	noRetry          bool
	bucket, object   string
}

func newReaderRetryState(bucket, object string, retry *retryConfig, isIdempotent bool) *readerRetryState {
	if retry == nil {
		retry = defaultRetry
	}
	initialBo := cloneBackoff(retry.backoff)
	return &readerRetryState{
		invocationID: uuid.New().String(),
		attempts:     1,
		initialBo:    initialBo,
		bo:           initialBo,
		retry:        retry,
		noRetry:      retryDisabled(retry, isIdempotent),
		bucket:       bucket,
		object:       object,
	}
}

// retryDeadlineExceeded returns a deadline error when waiting wait past start
// would meet or exceed limit. Callers must ensure limit is non-zero.
func retryDeadlineExceeded(limit, wait time.Duration, start time.Time, attempts int, err error) error {
	elapsed := time.Since(start)
	if elapsed >= limit || wait >= limit-elapsed {
		return retryDeadlineErr(limit, attempts, err)
	}
	return nil
}

func (st *readerRetryState) deadlineErr(wait time.Duration, err error) error {
	if st.retry.maxRetryDuration == 0 {
		return nil
	}
	return retryDeadlineExceeded(st.retry.maxRetryDuration, wait, st.retryStart, st.attempts, err)
}

// prepareMidStreamReopen checks retry limits and sleeps for backoff before
// reopening a failed HTTP reader at seen bytes. Progress resets the budget to 1
// and skips backoff, and returning nil increments attempts so a post-progress
// reopen sends gccl-attempt-count/2 (matching withProgressReset and retryTracker).
func (st *readerRetryState) prepareMidStreamReopen(ctx context.Context, seen int64, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if st.noRetry {
		return err
	}
	st.lastErr = err

	madeProgress := seen > st.lastProgressSeen
	if madeProgress {
		st.lastProgressSeen = seen
		st.attempts = 1
		st.bo = st.initialBo
	}
	if st.retry.maxRetryDuration != 0 && (madeProgress || st.retryStart.IsZero()) {
		st.retryStart = time.Now()
	}

	if st.retry.maxAttempts != nil && st.attempts >= *st.retry.maxAttempts {
		return maxAttemptsErr(*st.retry.maxAttempts, err)
	}
	if dErr := st.deadlineErr(0, err); dErr != nil {
		return dErr
	}
	// Raw transport errors (such as HTTP/2 stream resets) always skip custom
	// shouldRetry so they keep reopening; only errReadStallTimeout and
	// context.DeadlineExceeded consult it.
	if st.retry.shouldRetry != nil && (errors.Is(err, errReadStallTimeout) || errors.Is(err, context.DeadlineExceeded)) {
		retryCtx := &RetryContext{
			Attempt:      st.attempts,
			InvocationID: st.invocationID,
			Operation:    "ReadObject",
			Bucket:       st.bucket,
			Object:       st.object,
		}
		if !st.retry.shouldRetry(err, retryCtx) {
			return err
		}
	}

	if !madeProgress {
		pause := st.bo.Pause()
		if dErr := st.deadlineErr(pause, err); dErr != nil {
			return dErr
		}
		if sleepErr := sleepBackoff(ctx, pause, err); sleepErr != nil {
			return sleepErr
		}
		if dErr := st.deadlineErr(0, err); dErr != nil {
			return dErr
		}
	}

	st.attempts++
	return nil
}

// run determines whether a retry is necessary based on the config and
// idempotency information. It then calls the function with or without retries
// as appropriate, using the configured settings.
// TODO: consider replacing the functional option (runOption) pattern with a
// hardcoded struct based approach if parameter related changes requires for all
// the callers. Ref: http://shortn/_ciY2iWLh2J
func run(ctx context.Context, call func(ctx context.Context) error, retry *retryConfig, isIdempotent bool, opts ...runOption) error {
	options := &runOptions{}
	for _, opt := range opts {
		opt(options)
	}

	st := options.retryState
	attempts := 1
	var invocationID string
	if st != nil {
		attempts = st.attempts
		invocationID = st.invocationID
	} else {
		invocationID = uuid.New().String()
	}
	retryCtx := &RetryContext{
		Attempt:      attempts,
		InvocationID: invocationID,
		Operation:    options.operation,
		Bucket:       options.bucket,
		Object:       options.object,
	}

	if retry == nil {
		retry = defaultRetry
	}
	if retryDisabled(retry, isIdempotent) {
		ctxWithHeaders := setInvocationHeaders(ctx, invocationID, attempts)
		return call(withRetryAttempt(ctxWithHeaders, attempts))
	}
	var (
		initialBo gax.Backoff
		bo        gax.Backoff
		lastErr   error
		runStart  time.Time
	)
	if st != nil {
		initialBo = st.initialBo
		bo = st.bo
		lastErr = st.lastErr
		initialAttempts := attempts
		if retry.maxRetryDuration != 0 && st.retryStart.IsZero() {
			runStart = time.Now()
		}
		defer func() {
			st.attempts = attempts
			st.bo = bo
			// Leave st.retryStart unset after a single-attempt open so healthy
			// body-read time stays outside the retry deadline clock.
			if retry.maxRetryDuration != 0 && st.retryStart.IsZero() && attempts > initialAttempts {
				st.retryStart = runStart
			}
			if lastErr != nil {
				st.lastErr = lastErr
			}
		}()
	} else {
		initialBo = cloneBackoff(retry.backoff)
		bo = initialBo
	}

	var quitAfterTimer *time.Timer
	if retry.maxRetryDuration != 0 {
		rem := retry.maxRetryDuration
		if st != nil && !st.retryStart.IsZero() {
			rem -= time.Since(st.retryStart)
			if rem <= 0 {
				// Subtract the pre-incremented count because this attempt was not sent.
				return retryDeadlineErr(retry.maxRetryDuration, max(1, attempts-1), lastErr)
			}
		}
		quitAfterTimer = time.NewTimer(rem)
		defer quitAfterTimer.Stop()
	}

	for {
		if retry.maxRetryDuration != 0 {
			select {
			case <-quitAfterTimer.C:
				if lastErr == nil {
					return fmt.Errorf("storage: request not sent, choose a larger value for the retry deadline (currently set to %s)", retry.maxRetryDuration)
				}
				reported := attempts
				if st != nil {
					// Subtract the pre-incremented count because this attempt was not sent.
					reported = max(1, attempts-1)
				}
				return retryDeadlineErr(retry.maxRetryDuration, reported, lastErr)
			default:
			}
		}

		ctxWithHeaders := setInvocationHeaders(ctx, invocationID, attempts)
		lastErr = call(withRetryAttempt(ctxWithHeaders, attempts))
		if lastErr == nil {
			return nil
		}
		if options.shouldReset != nil && options.shouldReset() {
			attempts = 1
			bo = initialBo
		}
		if retry.maxAttempts != nil && attempts >= *retry.maxAttempts {
			return maxAttemptsErr(*retry.maxAttempts, lastErr)
		}

		retryCtx.Attempt = attempts
		retryable := retry.runShouldRetry(lastErr, retryCtx)
		// Explicitly check context cancellation so that we can distinguish between a
		// DEADLINE_EXCEEDED error from the server and a user-set context deadline.
		// Unfortunately gRPC will codes.DeadlineExceeded (which may be retryable if it's
		// sent by the server) in both cases.
		if ctxErr := ctx.Err(); errors.Is(ctxErr, context.Canceled) || errors.Is(ctxErr, context.DeadlineExceeded) {
			retryable = false
		}
		if !retryable {
			return lastErr
		}

		pause := bo.Pause()
		if st != nil && retry.maxRetryDuration != 0 {
			start := st.retryStart
			if start.IsZero() {
				start = runStart
			}
			if dErr := retryDeadlineExceeded(retry.maxRetryDuration, pause, start, attempts, lastErr); dErr != nil {
				if st.retryStart.IsZero() {
					st.retryStart = start
				}
				return dErr
			}
		}

		attempts++
		if sleepErr := sleepBackoff(ctx, pause, lastErr); sleepErr != nil {
			return sleepErr
		}
	}
}

type wrappedCallErr struct {
	ctxErr     error
	wrappedErr error
}

func (e wrappedCallErr) Error() string {
	return fmt.Sprintf("retry failed with %v; last error: %v", e.ctxErr, e.wrappedErr)
}

func (e wrappedCallErr) Unwrap() error {
	return e.wrappedErr
}

func (e wrappedCallErr) Is(err error) bool {
	return errors.Is(e.ctxErr, err) || errors.Is(e.wrappedErr, err)
}

// Sets invocation ID headers on the context which will be propagated as
// headers in the call to the service (for both gRPC and HTTP).
func setInvocationHeaders(ctx context.Context, invocationID string, attempts int) context.Context {
	invocationHeader := fmt.Sprintf("gccl-invocation-id/%v gccl-attempt-count/%v", invocationID, attempts)
	xGoogHeader := strings.Join([]string{invocationHeader, xGoogDefaultHeader}, " ")

	ctx = callctx.SetHeaders(ctx, xGoogHeaderKey, xGoogHeader)
	ctx = callctx.SetHeaders(ctx, idempotencyHeaderKey, invocationID)

	if c := cookieHeader(); c != "" {
		ctx = callctx.SetHeaders(ctx, cookieHeaderKey, c)
		ctx = callctx.SetHeaders(ctx, directpathCookieHeaderKey, c)
	}

	return ctx
}

// ShouldRetry returns true if an error is retryable, based on best practice
// guidance from GCS. See
// https://cloud.google.com/storage/docs/retry-strategy#go for more information
// on what errors are considered retryable.
//
// If you would like to customize retryable errors, use the WithErrorFunc to
// supply a RetryOption to your library calls. For example, to retry additional
// errors, you can write a custom func that wraps ShouldRetry and also specifies
// additional errors that should return true.
func ShouldRetry(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	if errors.Is(err, net.ErrClosed) {
		return true
	}
	if errors.Is(err, errStallTimeout) || errors.Is(err, errReadStallTimeout) {
		return true
	}

	switch e := err.(type) {
	case *googleapi.Error:
		// Retry on 408, 429, and 5xx, according to
		// https://cloud.google.com/storage/docs/exponential-backoff.
		return e.Code == 408 || e.Code == 429 || (e.Code >= 500 && e.Code < 600)
	case *net.OpError, *url.Error:
		// Retry socket-level errors ECONNREFUSED and ECONNRESET (from syscall)
		// and transport-level errors like server closed idle connections.
		// Unfortunately the error type is unexported, so we resort to string
		// matching.
		retriable := []string{"connection refused", "connection reset", "broken pipe", "client connection lost", "server closed idle connection"}
		for _, s := range retriable {
			if strings.Contains(e.Error(), s) {
				return true
			}
		}
		// TODO: remove when https://github.com/golang/go/issues/53472 is resolved.
		// We don't want to retry io.EOF errors, since these can indicate normal
		// functioning terminations such as internally in the case of Reader and
		// externally in the case of iterator methods. However, the linked bug
		// requires us to retry the EOFs that it causes, which should be wrapped
		// in net or url errors.
		if errors.Is(err, io.EOF) {
			return true
		}
	case *net.DNSError:
		if e.IsTemporary {
			return true
		}
	case interface{ Temporary() bool }:
		if e.Temporary() {
			return true
		}
	}
	// UNAVAILABLE, RESOURCE_EXHAUSTED, INTERNAL, and DEADLINE_EXCEEDED codes are all retryable for gRPC.
	if st, ok := status.FromError(err); ok {
		if code := st.Code(); code == codes.Unavailable || code == codes.ResourceExhausted || code == codes.Internal || code == codes.DeadlineExceeded {
			return true
		}
	}
	// Unwrap is only supported in go1.13.x+
	if e, ok := err.(interface{ Unwrap() error }); ok {
		return ShouldRetry(e.Unwrap())
	}
	return false
}

func isError(err error, httpErrorCode int, grpcErrorCode codes.Code) bool {
	var e *googleapi.Error
	if errors.As(err, &e) {
		if e.Code == httpErrorCode {
			return true
		}
	}
	if s, ok := status.FromError(err); ok {
		if s.Code() == grpcErrorCode {
			return true
		}
	}
	return false
}
