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
	"strconv"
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

// runOptions holds optional metadata and retry behavior overrides for run.
type runOptions struct {
	operation         string
	bucket            string
	object            string
	shouldReset       func() bool
	shouldAlwaysRetry func(error) bool
	retryState        *readerRetryState
}

// runOption configures optional metadata or retry behavior for run.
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

const (
	// maxAlwaysRetriesBeforeBackoff is the number of consecutive retries from
	// withAlwaysRetry that run makes before it backs off between them.
	maxAlwaysRetriesBeforeBackoff = 3
	// maxConsecutiveAlwaysRetries caps consecutive retries from withAlwaysRetry
	// so a redirect loop cannot run forever when no retry deadline is active.
	maxConsecutiveAlwaysRetries = 10
)

// withAlwaysRetry specifies errors that run always retries, even when the
// retry config disables retries, without counting them toward maxAttempts.
// The attempt number still counts every call. The first
// maxAlwaysRetriesBeforeBackoff consecutive retries do not wait for backoff,
// and run gives up after maxConsecutiveAlwaysRetries consecutive retries.
// It is for errors the client must always follow, such as redirects.
func withAlwaysRetry(fn func(error) bool) runOption {
	return func(o *runOptions) { o.shouldAlwaysRetry = fn }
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

func maxAttemptsErr(maxAttempts int, lastErr error) error {
	return fmt.Errorf("storage: retry failed after %v attempts; last error: %w", maxAttempts, lastErr)
}

// readerRetryState shares retry identity, attempt count, backoff, and deadline
// across an HTTP reader's initial open and mid-stream reopens. It is not safe
// for concurrent use, expects the same retry and isIdempotent arguments to be
// passed to run, and must not be combined with withProgressReset or
// withAlwaysRetry.
type readerRetryState struct {
	invocationID     string
	attempts         int
	bo               gax.Backoff
	retryStart       time.Time
	lastProgressSeen int64
	lastErr          error
	retry            *retryConfig
	noRetry          bool
}

func initReaderRetryState(retry *retryConfig, isIdempotent bool) readerRetryState {
	if retry == nil {
		retry = defaultRetry
	}
	return readerRetryState{
		invocationID: uuid.New().String(),
		attempts:     1,
		bo:           cloneBackoff(retry.backoff),
		retry:        retry,
		noRetry:      (retry.policy == RetryIdempotent && !isIdempotent) || retry.policy == RetryNever,
	}
}

func newReaderRetryState(retry *retryConfig, isIdempotent bool) *readerRetryState {
	st := initReaderRetryState(retry, isIdempotent)
	return &st
}

func (st *readerRetryState) deadlineErr(start time.Time, wait time.Duration, attempts int, err error) error {
	limit := st.retry.maxRetryDuration
	if limit <= 0 {
		return nil
	}
	elapsed := time.Since(start)
	if elapsed >= limit || wait >= limit-elapsed {
		return fmt.Errorf("storage: retry deadline of %s reached after %v attempts; last error: %w", limit, attempts, err)
	}
	return nil
}

// waitRetry checks the retry deadline before and after sleeping for the next
// backoff pause, persisting retryStart unless ctx ends during sleep, and
// incrementing attempts only when the next attempt can proceed.
func (st *readerRetryState) waitRetry(ctx context.Context, start time.Time, err error) error {
	pause := st.bo.Pause()
	if dErr := st.deadlineErr(start, pause, st.attempts, err); dErr != nil {
		if st.retryStart.IsZero() {
			st.retryStart = start
		}
		return dErr
	}
	backoffStart := time.Now()
	ctxErr := gax.Sleep(ctx, pause)
	// The backoff is recorded even if ctx ended during the sleep so that the
	// trace shows the time spent waiting before giving up.
	recordRetryBackoff(ctx, backoffStart)
	if ctxErr != nil {
		return wrappedCallErr{ctxErr: ctxErr, wrappedErr: err}
	}
	if st.retryStart.IsZero() {
		st.retryStart = start
	}
	if dErr := st.deadlineErr(start, 0, st.attempts, err); dErr != nil {
		return dErr
	}
	st.attempts++
	return nil
}

// prepareMidStreamReopen checks retry limits and sleeps for backoff before
// reopening a failed HTTP reader at seen bytes. Progress resets the budget to 1
// and skips backoff, and returning nil increments attempts so a post-progress
// reopen sends gccl-attempt-count/2 (matching withProgressReset and retryTracker).
func (st *readerRetryState) prepareMidStreamReopen(ctx context.Context, seen int64, err error, bucket, object string) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if st.noRetry {
		return err
	}

	madeProgress := seen > st.lastProgressSeen
	if madeProgress {
		st.lastProgressSeen = seen
		st.attempts = 1
		st.bo = cloneBackoff(st.retry.backoff)
		st.retryStart = time.Time{}
	}

	if st.retry.maxAttempts != nil && st.attempts >= *st.retry.maxAttempts {
		return maxAttemptsErr(*st.retry.maxAttempts, err)
	}
	// Evaluate custom shouldRetry before deadline checks to match run. Raw
	// transport errors (such as HTTP/2 stream resets) skip custom shouldRetry so
	// they keep reopening; only errReadStallTimeout and context.DeadlineExceeded
	// consult it.
	if st.retry.shouldRetry != nil && (errors.Is(err, errReadStallTimeout) || errors.Is(err, context.DeadlineExceeded)) {
		retryCtx := &RetryContext{
			Attempt:      st.attempts,
			InvocationID: st.invocationID,
			Operation:    "ReadObject",
			Bucket:       bucket,
			Object:       object,
		}
		if !st.retry.shouldRetry(err, retryCtx) {
			return err
		}
	}

	start := st.retryStart
	if st.retry.maxRetryDuration > 0 && start.IsZero() {
		start = time.Now()
	}
	if dErr := st.deadlineErr(start, 0, st.attempts, err); dErr != nil {
		return dErr
	}

	st.lastErr = err
	if madeProgress {
		st.retryStart = start
		st.attempts++
		return nil
	}
	return st.waitRetry(ctx, start, err)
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
	if st == nil {
		local := initReaderRetryState(retry, isIdempotent)
		st = &local
	}
	if st.noRetry && options.shouldAlwaysRetry == nil {
		ctxWithHeaders := setInvocationHeaders(ctx, st.invocationID, st.attempts)
		return call(withRetryAttempt(ctxWithHeaders, st.attempts))
	}

	if st.retry.maxRetryDuration < 0 {
		return fmt.Errorf("storage: request not sent, choose a larger value for the retry deadline (currently set to %s)", st.retry.maxRetryDuration)
	}
	var start time.Time
	if st.retry.maxRetryDuration > 0 {
		if !st.retryStart.IsZero() {
			start = st.retryStart
			// Subtract the pre-incremented count because this attempt was not sent.
			if dErr := st.deadlineErr(start, 0, max(1, st.attempts-1), st.lastErr); dErr != nil {
				return dErr
			}
		} else {
			start = time.Now()
		}
	}

	retryCtx := &RetryContext{
		InvocationID: st.invocationID,
		Operation:    options.operation,
		Bucket:       options.bucket,
		Object:       options.object,
	}

	// countedAttempts is the number of calls that count toward maxAttempts.
	// Unlike st.attempts, it does not count retries from withAlwaysRetry.
	countedAttempts := st.attempts
	alwaysRetries := 0
	for {
		ctxWithHeaders := setInvocationHeaders(ctx, st.invocationID, st.attempts)
		lastErr := call(withRetryAttempt(ctxWithHeaders, st.attempts))
		if lastErr == nil {
			return nil
		}
		if options.shouldReset != nil && options.shouldReset() {
			st.attempts = 1
			countedAttempts = 1
			st.bo = cloneBackoff(st.retry.backoff)
			alwaysRetries = 0
		}
		if options.shouldAlwaysRetry != nil && options.shouldAlwaysRetry(lastErr) {
			if ctx.Err() != nil || alwaysRetries >= maxConsecutiveAlwaysRetries {
				return lastErr
			}
			alwaysRetries++
			if alwaysRetries > maxAlwaysRetriesBeforeBackoff {
				if err := st.waitRetry(ctx, start, lastErr); err != nil {
					return err
				}
			} else {
				if dErr := st.deadlineErr(start, 0, st.attempts, lastErr); dErr != nil {
					return dErr
				}
				st.attempts++
			}
			continue
		}
		alwaysRetries = 0
		if st.noRetry {
			return lastErr
		}
		if st.retry.maxAttempts != nil && countedAttempts >= *st.retry.maxAttempts {
			return maxAttemptsErr(*st.retry.maxAttempts, lastErr)
		}

		retryCtx.Attempt = st.attempts
		retryable := st.retry.runShouldRetry(lastErr, retryCtx)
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
		st.lastErr = lastErr

		if err := st.waitRetry(ctx, start, lastErr); err != nil {
			return err
		}
		countedAttempts++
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
	// UNAVAILABLE (except wrapped permanent xDS auth failures),
	// RESOURCE_EXHAUSTED, INTERNAL, and DEADLINE_EXCEEDED codes are retryable
	// for gRPC.
	if st, ok := status.FromError(err); ok {
		switch st.Code() {
		case codes.Unavailable:
			return !isWrappedXDSAuthError(st.Message())
		case codes.ResourceExhausted, codes.Internal, codes.DeadlineExceeded:
			return true
		}
	}
	// Unwrap is only supported in go1.13.x+
	if e, ok := err.(interface{ Unwrap() error }); ok {
		return ShouldRetry(e.Unwrap())
	}
	return false
}

// isWrappedXDSAuthError reports whether a gRPC Unavailable status description
// wraps a permanent Unauthenticated or PermissionDenied error from an xDS
// stream serialized as text by the xDS resolver and pickfirst balancer.
//
// Transient per-RPC credential errors (such as metadata server 5xx/429 or
// network timeouts) are also converted to codes.Unauthenticated by grpc-go's
// HTTP/2 transport, so Unauthenticated xDS stream errors only stop retries when
// the underlying per-RPC credential error matches a known permanent auth
// failure. Unrecognized Unauthenticated messages fail open so retries continue
// if grpc-go changes the error wording.
//
// This workaround for https://github.com/googleapis/google-cloud-go/issues/14391
// can be removed once grpc-go preserves non-retryable auth status codes across
// xDS stream and pickfirst resolver errors.
func isWrappedXDSAuthError(msg string) bool {
	_, streamErr, ok := strings.Cut(msg, "xds: error received from xDS stream: ")
	if !ok {
		return false
	}
	if strings.HasPrefix(streamErr, "rpc error: code = PermissionDenied desc = ") {
		return true
	}
	credErr, ok := strings.CutPrefix(
		streamErr,
		"rpc error: code = Unauthenticated desc = "+
			"transport: per-RPC creds failed due to error: ",
	)
	if !ok {
		return false
	}
	return isPermanentCredError(credErr)
}

// permanentCredErrorPrefixes lists anchored non-retryable credential error
// prefixes emitted by cloud.google.com/go/compute/metadata and
// golang.org/x/oauth2. Matching anchored prefixes prevents echoed HTTP response
// bodies on transient 5xx/429 responses from falsely stopping retries.
// Transient 404/429/5xx responses and network timeouts are intentionally
// excluded.
var permanentCredErrorPrefixes = []string{
	"compute: Received 400 ",
	"compute: Received 401 ",
	"compute: Received 403 ",
	"oauth2: cannot fetch token: 400 ",
	"oauth2: cannot fetch token: 400\n",
	"oauth2: cannot fetch token: 401 ",
	"oauth2: cannot fetch token: 401\n",
	"oauth2: cannot fetch token: 403 ",
	"oauth2: cannot fetch token: 403\n",
	`oauth2: "invalid_grant"`,
	`oauth2: "unauthorized_client"`,
	`oauth2: "access_denied"`,
	`oauth2: "invalid_client"`,
	`oauth2: "invalid_scope"`,
	`oauth2: "invalid_request"`,
	`oauth2: "unsupported_grant_type"`,
	"oauth2/google: status code 400:",
	"oauth2/google: status code 401:",
	"oauth2/google: status code 403:",
	"oauth2/google/externalaccount: status code 400:",
	"oauth2/google/externalaccount: status code 401:",
	"oauth2/google/externalaccount: status code 403:",
}

const impersonateSourceErrPrefix = "oauth2/google: unable to generate access token: Post "

func isPermanentCredError(msg string) bool {
	// Unwrap anchored source-credential errors wrapped by oauth2/google's
	// ImpersonateTokenSource (which formats *url.Error as `Post "<url>": <inner>`).
	for {
		rest, ok := strings.CutPrefix(msg, impersonateSourceErrPrefix)
		if !ok || !strings.HasPrefix(rest, `"`) {
			break
		}
		quoted, err := strconv.QuotedPrefix(rest)
		if err != nil {
			break
		}
		next, ok := strings.CutPrefix(rest[len(quoted):], ": ")
		if !ok {
			break
		}
		msg = next
	}
	for _, prefix := range permanentCredErrorPrefixes {
		if strings.HasPrefix(msg, prefix) {
			return true
		}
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
