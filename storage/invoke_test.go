// Copyright 2020 Google LLC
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
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"cloud.google.com/go/compute/metadata"
	"github.com/google/go-cmp/cmp"
	"github.com/googleapis/gax-go/v2"
	"github.com/googleapis/gax-go/v2/callctx"
	"golang.org/x/oauth2"
	"google.golang.org/api/googleapi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

func TestInvoke(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	// Time-based tests are flaky. We just make sure that invoke eventually
	// returns with the right error.

	for _, test := range []struct {
		desc              string
		count             int   // Number of times to return retryable error.
		initialErr        error // Error to return initially.
		finalErr          error // Error to return after count returns of retryCode.
		retry             *retryConfig
		isIdempotentValue bool
		expectFinalErr    bool
		wantAttempts      *int
	}{
		{
			desc:              "test fn never returns initial error with count=0",
			count:             0,
			initialErr:        &googleapi.Error{Code: 0}, //non-retryable
			finalErr:          nil,
			isIdempotentValue: true,
			expectFinalErr:    true,
			wantAttempts:      intPointer(1),
		},
		{
			desc:              "non-retryable error is returned without retrying",
			count:             1,
			initialErr:        &googleapi.Error{Code: 0},
			finalErr:          nil,
			isIdempotentValue: true,
			expectFinalErr:    false,
			wantAttempts:      intPointer(1),
		},
		{
			desc:              "retryable error is retried",
			count:             1,
			initialErr:        &googleapi.Error{Code: 429},
			finalErr:          nil,
			isIdempotentValue: true,
			expectFinalErr:    true,
			wantAttempts:      intPointer(2),
		},
		{
			desc:              "retryable gRPC error is retried",
			count:             1,
			initialErr:        status.Error(codes.ResourceExhausted, "rate limit"),
			finalErr:          nil,
			isIdempotentValue: true,
			expectFinalErr:    true,
			wantAttempts:      intPointer(2),
		},
		{
			desc:              "returns non-retryable error after retryable error",
			count:             1,
			initialErr:        &googleapi.Error{Code: 429},
			finalErr:          errors.New("bar"),
			isIdempotentValue: true,
			expectFinalErr:    true,
			wantAttempts:      intPointer(2),
		},
		{
			desc:              "retryable 5xx error is retried",
			count:             2,
			initialErr:        &googleapi.Error{Code: 518},
			finalErr:          nil,
			isIdempotentValue: true,
			expectFinalErr:    true,
			wantAttempts:      intPointer(3),
		},
		{
			desc:              "retriable error not retried when non-idempotent",
			count:             2,
			initialErr:        &googleapi.Error{Code: 599},
			finalErr:          nil,
			isIdempotentValue: false,
			expectFinalErr:    false,
			wantAttempts:      intPointer(1),
		},
		{
			desc:              "non-idempotent retriable error retried when policy is RetryAlways",
			count:             2,
			initialErr:        &googleapi.Error{Code: 500},
			finalErr:          nil,
			isIdempotentValue: false,
			retry:             &retryConfig{policy: RetryAlways},
			expectFinalErr:    true,
			wantAttempts:      intPointer(3),
		},
		{
			desc:              "retriable error not retried when policy is RetryNever",
			count:             2,
			initialErr:        &url.Error{Op: "blah", URL: "blah", Err: errors.New("connection refused")},
			finalErr:          nil,
			isIdempotentValue: true,
			retry:             &retryConfig{policy: RetryNever},
			expectFinalErr:    false,
			wantAttempts:      intPointer(1),
		},
		{
			desc:              "non-retriable error not retried when policy is RetryAlways",
			count:             2,
			initialErr:        fmt.Errorf("non-retriable error: %w", &googleapi.Error{Code: 400}),
			finalErr:          nil,
			isIdempotentValue: true,
			retry:             &retryConfig{policy: RetryAlways},
			expectFinalErr:    false,
			wantAttempts:      intPointer(1),
		},
		{
			desc:              "non-retriable error retried with custom fn",
			count:             2,
			initialErr:        io.ErrNoProgress,
			finalErr:          nil,
			isIdempotentValue: true,
			retry: &retryConfig{
				shouldRetry: func(err error, retryCtx *RetryContext) bool {
					return err == io.ErrNoProgress
				},
			},
			expectFinalErr: true,
			wantAttempts:   intPointer(3),
		},
		{
			desc:              "retriable error not retried with custom fn",
			count:             2,
			initialErr:        io.ErrUnexpectedEOF,
			finalErr:          nil,
			isIdempotentValue: true,
			retry: &retryConfig{
				shouldRetry: func(err error, retryCtx *RetryContext) bool {
					return err == io.ErrNoProgress
				},
			},
			expectFinalErr: false,
			wantAttempts:   intPointer(1),
		},
		{
			desc:              "error not retried when policy is RetryNever despite custom fn",
			count:             2,
			initialErr:        io.ErrUnexpectedEOF,
			finalErr:          nil,
			isIdempotentValue: true,
			retry: &retryConfig{
				shouldRetry: func(err error, retryCtx *RetryContext) bool {
					return err == io.ErrUnexpectedEOF
				},
				policy: RetryNever,
			},
			expectFinalErr: false,
			wantAttempts:   intPointer(1),
		},
		{
			desc:              "non-idempotent retriable error retried when policy is RetryAlways till maxAttempts",
			count:             4,
			initialErr:        &googleapi.Error{Code: 500},
			finalErr:          nil,
			isIdempotentValue: false,
			retry:             &retryConfig{policy: RetryAlways, maxAttempts: intPointer(2)},
			expectFinalErr:    false,
			wantAttempts:      intPointer(2),
		},
		{
			desc:              "non-idempotent retriable error not retried when policy is RetryNever with maxAttempts set",
			count:             4,
			initialErr:        &googleapi.Error{Code: 500},
			finalErr:          nil,
			isIdempotentValue: false,
			retry:             &retryConfig{policy: RetryNever, maxAttempts: intPointer(2)},
			expectFinalErr:    false,
			wantAttempts:      intPointer(1),
		},
		{
			desc:              "non-retriable error retried with custom fn till maxAttempts",
			count:             4,
			initialErr:        io.ErrNoProgress,
			finalErr:          nil,
			isIdempotentValue: true,
			retry: &retryConfig{
				shouldRetry: func(err error, retryCtx *RetryContext) bool {
					return err == io.ErrNoProgress
				},
				maxAttempts: intPointer(2),
			},
			expectFinalErr: false,
			wantAttempts:   intPointer(2),
		},
		{
			desc:              "non-idempotent retriable error retried when policy is RetryAlways till maxAttempts where count equals to maxAttempts-1",
			count:             3,
			initialErr:        &googleapi.Error{Code: 500},
			finalErr:          nil,
			isIdempotentValue: false,
			retry:             &retryConfig{policy: RetryAlways, maxAttempts: intPointer(4)},
			expectFinalErr:    true,
			wantAttempts:      intPointer(4),
		},
		{
			desc:              "non-idempotent retriable error retried when policy is RetryAlways till maxAttempts where count equals to maxAttempts",
			count:             4,
			initialErr:        &googleapi.Error{Code: 500},
			finalErr:          nil,
			isIdempotentValue: true,
			retry:             &retryConfig{policy: RetryAlways, maxAttempts: intPointer(4)},
			expectFinalErr:    false,
			wantAttempts:      intPointer(4),
		},
		{
			desc:              "non-idempotent retriable error not retried when policy is RetryAlways with maxAttempts equals to zero",
			count:             4,
			initialErr:        &googleapi.Error{Code: 500},
			finalErr:          nil,
			isIdempotentValue: true,
			retry:             &retryConfig{maxAttempts: intPointer(0), policy: RetryAlways},
			expectFinalErr:    false,
			wantAttempts:      intPointer(1),
		},
		{
			desc:              "retry deadline stops retries",
			count:             20,
			initialErr:        &googleapi.Error{Code: 500},
			finalErr:          nil,
			isIdempotentValue: true,
			retry:             &retryConfig{policy: RetryAlways, maxRetryDuration: time.Second / 2},
			expectFinalErr:    false,
		},
		{
			desc:              "retry deadline not reached",
			count:             4,
			initialErr:        &googleapi.Error{Code: 500},
			finalErr:          nil,
			isIdempotentValue: true,
			retry:             &retryConfig{policy: RetryAlways, maxRetryDuration: time.Second / 2},
			expectFinalErr:    true,
			wantAttempts:      intPointer(5),
		},
		{
			desc:              "maxAttempts reached before maxRetryDuration",
			count:             10,
			initialErr:        &googleapi.Error{Code: 500},
			finalErr:          nil,
			isIdempotentValue: true,
			retry:             &retryConfig{policy: RetryAlways, maxAttempts: intPointer(3), maxRetryDuration: time.Second * 10},
			expectFinalErr:    false,
			wantAttempts:      intPointer(3),
		},
		{
			desc:              "maxRetryDuration reached before maxAttempts",
			count:             1000,
			initialErr:        &googleapi.Error{Code: 500},
			finalErr:          nil,
			isIdempotentValue: true,
			retry:             &retryConfig{policy: RetryAlways, maxAttempts: intPointer(1005), maxRetryDuration: time.Millisecond * 10},
			expectFinalErr:    false,
		},
		{
			desc:              "maxRetryDuration set to 0 allows infinite retries",
			count:             5,
			initialErr:        &googleapi.Error{Code: 500},
			finalErr:          nil,
			isIdempotentValue: true,
			retry:             &retryConfig{policy: RetryAlways, maxRetryDuration: 0},
			expectFinalErr:    true,
			wantAttempts:      intPointer(6),
		},
		{
			desc:              "gRPC Unavailable wrapping permanent xDS auth error is not retried",
			count:             2,
			initialErr:        status.Error(codes.Unavailable, testXDSPerRPCCredsPrefix+"compute: Received 403 `Forbidden`"),
			finalErr:          nil,
			isIdempotentValue: true,
			expectFinalErr:    false,
			wantAttempts:      intPointer(1),
		},
	} {
		t.Run(test.desc, func(s *testing.T) {
			counter := 0
			var initialClientHeader, initialIdempotencyHeader string
			var gotClientHeader, gotIdempotencyHeader string
			call := func(ctx context.Context) error {
				if counter == 0 {
					headers := callctx.HeadersFromContext(ctx)
					initialClientHeader = headers["x-goog-api-client"][0]
					initialIdempotencyHeader = headers["x-goog-gcs-idempotency-token"][0]
				}
				counter++
				headers := callctx.HeadersFromContext(ctx)
				gotClientHeader = headers["x-goog-api-client"][0]
				gotIdempotencyHeader = headers["x-goog-gcs-idempotency-token"][0]
				if counter <= test.count {
					return test.initialErr
				}
				return test.finalErr
			}
			// Use a short backoff to speed up the test.
			if test.retry == nil {
				test.retry = defaultRetry.clone()
			}
			test.retry.backoff = &gax.Backoff{Initial: time.Millisecond}
			got := run(ctx, call, test.retry, test.isIdempotentValue)
			if test.expectFinalErr && !errors.Is(got, test.finalErr) {
				s.Errorf("got %v, want %v", got, test.finalErr)
			} else if !test.expectFinalErr && !errors.Is(got, test.initialErr) {
				s.Errorf("got %v, want %v", got, test.initialErr)
			}

			if test.wantAttempts != nil {
				wantClientHeader := strings.ReplaceAll(initialClientHeader, "gccl-attempt-count/1", fmt.Sprintf("gccl-attempt-count/%v", *test.wantAttempts))
				if gotClientHeader != wantClientHeader {
					t.Errorf("case %q, retry header:\ngot %v\nwant %v", test.desc, gotClientHeader, wantClientHeader)
				}
			}

			wantClientHeaderFormat := "gccl-invocation-id/.{36} gccl-attempt-count/[0-9]+ gl-go/.* gccl/"
			match, err := regexp.MatchString(wantClientHeaderFormat, gotClientHeader)
			if err != nil {
				s.Fatalf("compiling regexp: %v", err)
			}
			if !match {
				s.Errorf("X-Goog-Api-Client header has wrong format\ngot %v\nwant regex matching %v", gotClientHeader, wantClientHeaderFormat)
			}
			if gotIdempotencyHeader != initialIdempotencyHeader {
				t.Errorf("case %q, idempotency header:\ngot %v\nwant %v", test.desc, gotIdempotencyHeader, initialIdempotencyHeader)
			}
		})
	}
}

type fakeApiaryRequest struct {
	header http.Header
}

func (f *fakeApiaryRequest) Header() http.Header {
	return f.header
}

func TestShouldRetry(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		desc        string
		inputErr    error
		shouldRetry bool
	}{
		{
			desc:        "googleapi.Error{Code: 0}",
			inputErr:    &googleapi.Error{Code: 0},
			shouldRetry: false,
		},
		{
			desc:        "googleapi.Error{Code: 429}",
			inputErr:    &googleapi.Error{Code: 429},
			shouldRetry: true,
		},
		{
			desc:        "errors.New(foo)",
			inputErr:    errors.New("foo"),
			shouldRetry: false,
		},
		{
			desc:        "googleapi.Error{Code: 518}",
			inputErr:    &googleapi.Error{Code: 518},
			shouldRetry: true,
		},
		{
			desc:        "googleapi.Error{Code: 599}",
			inputErr:    &googleapi.Error{Code: 599},
			shouldRetry: true,
		},
		{
			desc:        "googleapi.Error{Code: 428}",
			inputErr:    &googleapi.Error{Code: 428},
			shouldRetry: false,
		},
		{
			desc:        "googleapi.Error{Code: 518}",
			inputErr:    &googleapi.Error{Code: 518},
			shouldRetry: true,
		},
		{
			desc:        "url.Error{Err: errors.New(\"connection refused\")}",
			inputErr:    &url.Error{Op: "blah", URL: "blah", Err: errors.New("connection refused")},
			shouldRetry: true,
		},
		{
			desc:        "net.OpError{Err: errors.New(\"connection reset by peer\")}",
			inputErr:    &net.OpError{Op: "blah", Net: "tcp", Err: errors.New("connection reset by peer")},
			shouldRetry: true,
		},
		{
			desc:        "io.ErrUnexpectedEOF",
			inputErr:    io.ErrUnexpectedEOF,
			shouldRetry: true,
		},
		{
			desc:        "wrapped retryable error",
			inputErr:    fmt.Errorf("Test unwrapping of a temporary error: %w", &googleapi.Error{Code: 500}),
			shouldRetry: true,
		},
		{
			desc:        "wrapped non-retryable error",
			inputErr:    fmt.Errorf("Test unwrapping of a non-retriable error: %w", &googleapi.Error{Code: 400}),
			shouldRetry: false,
		},
		{
			desc:        "googleapi.Error{Code: 400}",
			inputErr:    &googleapi.Error{Code: 400},
			shouldRetry: false,
		},
		{
			desc:        "googleapi.Error{Code: 408}",
			inputErr:    &googleapi.Error{Code: 408},
			shouldRetry: true,
		},
		{
			desc:        "retryable gRPC error",
			inputErr:    status.Error(codes.Unavailable, "retryable gRPC error"),
			shouldRetry: true,
		},
		{
			desc:        "non-retryable gRPC error",
			inputErr:    status.Error(codes.PermissionDenied, "non-retryable gRPC error"),
			shouldRetry: false,
		},
		{
			desc:        "wrapped net.ErrClosed",
			inputErr:    &net.OpError{Err: net.ErrClosed},
			shouldRetry: true,
		},
		{
			desc:        "nil error",
			inputErr:    nil,
			shouldRetry: false,
		},
		{
			desc:        "http2: client connection lost",
			inputErr:    &url.Error{Op: "blah", URL: "blah", Err: errors.New("http2: client connection lost")},
			shouldRetry: true,
		},
		{
			desc:        "wrapped http2: client connection lost",
			inputErr:    fmt.Errorf("wrapped error: %w", &url.Error{Op: "blah", URL: "blah", Err: errors.New("http2: client connection lost")}),
			shouldRetry: true,
		},
		{
			desc:        "server closed idle connection",
			inputErr:    &url.Error{Op: "blah", URL: "blah", Err: errors.New("http: server closed idle connection")},
			shouldRetry: true,
		},
		{
			desc:        "wrapped server closed idle connection",
			inputErr:    fmt.Errorf("wrapped error: %w", &url.Error{Op: "blah", URL: "blah", Err: errors.New("http: server closed idle connection")}),
			shouldRetry: true,
		},
		{
			desc:        "net.OpError with server closed idle connection",
			inputErr:    &net.OpError{Op: "read", Net: "tcp", Err: errors.New("server closed idle connection")},
			shouldRetry: true,
		},
		{
			desc:        "wrapped net.OpError with server closed idle connection",
			inputErr:    fmt.Errorf("wrapped error: %w", &net.OpError{Op: "read", Net: "tcp", Err: errors.New("server closed idle connection")}),
			shouldRetry: true,
		},
		{
			desc:        "errReadStallTimeout",
			inputErr:    errReadStallTimeout,
			shouldRetry: true,
		},
		{
			desc:        "unavailable_wrapping_xds_unauthenticated_workload_identity_403_with_node_id",
			inputErr:    status.Error(codes.Unavailable, "name resolver error: listener resource error: [xDS node id: C2P-12345]: xds: error received from xDS stream: rpc error: code = Unauthenticated desc = transport: per-RPC creds failed due to error: compute: Received 403 `Unable to generate access token; IAM returned 403 Forbidden: Permission 'iam.serviceAccounts.getAccessToken' denied`"),
			shouldRetry: false,
		},
		{
			desc:        "unavailable_wrapping_xds_nested_node_id_and_unavailable_status",
			inputErr:    status.Error(codes.Unavailable, "name resolver error: rpc error: code = Unavailable desc = [xDS node id: C2P-12345]: listener resource error: [xDS node id: C2P-12345]: xds: error received from xDS stream: rpc error: code = Unauthenticated desc = transport: per-RPC creds failed due to error: compute: Received 403 `Forbidden`"),
			shouldRetry: false,
		},
		{
			desc:        "unavailable_wrapping_xds_unauthenticated_compute_401",
			inputErr:    status.Error(codes.Unavailable, testXDSPerRPCCredsPrefix+"compute: Received 401 `Unauthorized`"),
			shouldRetry: false,
		},
		{
			desc:        "unavailable_wrapping_xds_unauthenticated_oauth2_cannot_fetch_token_401",
			inputErr:    status.Error(codes.Unavailable, testXDSPerRPCCredsPrefix+"oauth2: cannot fetch token: 401 Unauthorized\nResponse: unauthorized"),
			shouldRetry: false,
		},
		{
			desc:        "unavailable_wrapping_xds_unauthenticated_oauth2_cannot_fetch_token_403_no_reason",
			inputErr:    status.Error(codes.Unavailable, testXDSPerRPCCredsPrefix+"oauth2: cannot fetch token: 403\nResponse: forbidden"),
			shouldRetry: false,
		},
		{
			desc:        "unavailable_wrapping_xds_unauthenticated_oauth2_unauthorized_client",
			inputErr:    status.Error(codes.Unavailable, testXDSPerRPCCredsPrefix+`oauth2: "unauthorized_client" "Client is not authorized."`),
			shouldRetry: false,
		},
		{
			desc:        "unavailable_wrapping_xds_unauthenticated_oauth2_invalid_scope",
			inputErr:    status.Error(codes.Unavailable, testXDSPerRPCCredsPrefix+`oauth2: "invalid_scope" "Empty or missing scope not allowed."`),
			shouldRetry: false,
		},
		{
			desc:        "unavailable_wrapping_xds_unauthenticated_sts_403",
			inputErr:    status.Error(codes.Unavailable, testXDSPerRPCCredsPrefix+"oauth2/google: status code 403: forbidden"),
			shouldRetry: false,
		},
		{
			desc:        "unavailable_wrapping_xds_unauthenticated_externalaccount_401",
			inputErr:    status.Error(codes.Unavailable, testXDSPerRPCCredsPrefix+"oauth2/google/externalaccount: status code 401: unauthorized"),
			shouldRetry: false,
		},
		{
			desc:        "unavailable_wrapping_xds_unauthenticated_impersonate_source_403",
			inputErr:    status.Error(codes.Unavailable, testXDSPerRPCCredsPrefix+`oauth2/google: unable to generate access token: Post "https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/sa@proj.iam.gserviceaccount.com:generateAccessToken": compute: Received 403 `+"`Forbidden`"),
			shouldRetry: false,
		},
		{
			desc:        "unavailable_wrapping_xds_unauthenticated_impersonate_chained_invalid_grant",
			inputErr:    status.Error(codes.Unavailable, testXDSPerRPCCredsPrefix+`oauth2/google: unable to generate access token: Post "https://iamcredentials.googleapis.com/v1/outer": oauth2/google: unable to generate access token: Post "https://iamcredentials.googleapis.com/v1/inner": oauth2: "invalid_grant"`),
			shouldRetry: false,
		},
		{
			desc:        "unavailable_wrapping_xds_permission_denied",
			inputErr:    status.Error(codes.Unavailable, "name resolver error: xds: error received from xDS stream: rpc error: code = PermissionDenied desc = caller does not have permission"),
			shouldRetry: false,
		},
		{
			desc:        "wrapped_unavailable_with_xds_unauthenticated_403",
			inputErr:    fmt.Errorf("wrapped: %w", status.Error(codes.Unavailable, testXDSPerRPCCredsPrefix+"compute: Received 403 `Forbidden`")),
			shouldRetry: false,
		},
		{
			desc:        "unavailable_wrapping_xds_unauthenticated_server_rejected_fails_open",
			inputErr:    status.Error(codes.Unavailable, "name resolver error: xds: error received from xDS stream: rpc error: code = Unauthenticated desc = invalid token"),
			shouldRetry: true,
		},
		{
			desc:        "unavailable_wrapping_xds_unauthenticated_reworded_transport_fails_open",
			inputErr:    status.Error(codes.Unavailable, "name resolver error: xds: error received from xDS stream: rpc error: code = Unauthenticated desc = transport: per-RPC creds error: compute: Received 403 `Forbidden`"),
			shouldRetry: true,
		},
		{
			desc:        "unavailable_wrapping_xds_transient_metadata_503_quoting_403_in_body",
			inputErr:    status.Error(codes.Unavailable, testXDSPerRPCCredsPrefix+"compute: Received 503 `upstream returned oauth2/google: status code 403: \"invalid_grant\"`"),
			shouldRetry: true,
		},
		{
			desc:        "unavailable_wrapping_xds_transient_metadata_not_defined_404",
			inputErr:    status.Error(codes.Unavailable, testXDSPerRPCCredsPrefix+`metadata: GCE metadata "instance/service-accounts/default/token" not defined`),
			shouldRetry: true,
		},
		{
			desc:        "unavailable_wrapping_xds_transient_cannot_fetch_token_429_quoting_invalid_grant",
			inputErr:    status.Error(codes.Unavailable, testXDSPerRPCCredsPrefix+"oauth2: cannot fetch token: 429 Too Many Requests\nResponse: "+`{"detail":"oauth2: \"invalid_grant\""}`),
			shouldRetry: true,
		},
		{
			desc:        "unavailable_wrapping_xds_transient_impersonate_source_timeout",
			inputErr:    status.Error(codes.Unavailable, testXDSPerRPCCredsPrefix+`oauth2/google: unable to generate access token: Post "https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/sa@proj.iam.gserviceaccount.com:generateAccessToken": context deadline exceeded`),
			shouldRetry: true,
		},
		{
			desc:        "unavailable_wrapping_xds_transient_token_timeout",
			inputErr:    status.Error(codes.Unavailable, testXDSPerRPCCredsPrefix+"context deadline exceeded"),
			shouldRetry: true,
		},
		{
			desc:        "unavailable_wrapping_xds_transient_sts_503_quoting_403_in_body",
			inputErr:    status.Error(codes.Unavailable, testXDSPerRPCCredsPrefix+"oauth2/google: status code 503: upstream oauth2/google: status code 403: backend unavailable"),
			shouldRetry: true,
		},
		{
			desc:        "unavailable_wrapping_xds_transient_quoting_permission_denied",
			inputErr:    status.Error(codes.Unavailable, "name resolver error: xds: error received from xDS stream: rpc error: code = Unavailable desc = upstream reported: rpc error: code = PermissionDenied desc = quoted"),
			shouldRetry: true,
		},
		{
			desc:        "non_xds_unavailable_matching_permission_denied_prefix",
			inputErr:    status.Error(codes.Unavailable, "rpc error: code = PermissionDenied desc = caller does not have permission"),
			shouldRetry: true,
		},
		{
			desc:        "non_xds_unavailable_matching_per_rpc_creds_403_prefix",
			inputErr:    status.Error(codes.Unavailable, "rpc error: code = Unauthenticated desc = transport: per-RPC creds failed due to error: compute: Received 403 `Forbidden`"),
			shouldRetry: true,
		},
	} {
		t.Run(test.desc, func(s *testing.T) {
			got := ShouldRetry(test.inputErr)

			if got != test.shouldRetry {
				s.Errorf("got %v, want %v", got, test.shouldRetry)
			}
		})
	}
}

const testXDSPerRPCCredsPrefix = "name resolver error: xds: error received from xDS stream: rpc error: code = Unauthenticated desc = transport: per-RPC creds failed due to error: "

type errPerRPCCredentials struct {
	err error
}

func (c errPerRPCCredentials) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	return nil, c.err
}

func (errPerRPCCredentials) RequireTransportSecurity() bool {
	return false
}

// TestShouldRetryXDSPerRPCCredsFormat verifies that ShouldRetry matches the
// real per-RPC credential error format emitted by grpc-go, compute/metadata,
// and golang.org/x/oauth2 so upstream wording changes are caught in CI.
func TestShouldRetryXDSPerRPCCredsFormat(t *testing.T) {
	t.Parallel()

	addr := startTestGRPCServer(t)

	for _, tc := range []struct {
		desc      string
		credErr   error
		wantRetry bool
	}{
		{
			desc:      "metadata_403_permanent",
			credErr:   &metadata.Error{Code: 403, Message: "Unable to generate access token; IAM returned 403 Forbidden"},
			wantRetry: false,
		},
		{
			desc:      "metadata_503_transient",
			credErr:   &metadata.Error{Code: 503, Message: "Service Unavailable"},
			wantRetry: true,
		},
		{
			desc: "oauth2_invalid_grant_permanent",
			credErr: &oauth2.RetrieveError{
				Response:         &http.Response{Status: "400 Bad Request"},
				ErrorCode:        "invalid_grant",
				ErrorDescription: "Token has been expired or revoked.",
			},
			wantRetry: false,
		},
		{
			desc: "oauth2_400_without_error_code_permanent",
			credErr: &oauth2.RetrieveError{
				Response: &http.Response{Status: "400 Bad Request"},
				Body:     []byte("bad request"),
			},
			wantRetry: false,
		},
		{
			desc: "oauth2_503_with_invalid_grant_in_body_transient",
			credErr: &oauth2.RetrieveError{
				Response: &http.Response{Status: "503 Service Unavailable"},
				Body:     []byte(`{"error":"invalid_grant"}`),
			},
			wantRetry: true,
		},
		{
			desc: "oauth2_temporarily_unavailable_error_code_transient",
			credErr: &oauth2.RetrieveError{
				Response:         &http.Response{Status: "503 Service Unavailable"},
				ErrorCode:        "temporarily_unavailable",
				ErrorDescription: "Temporary server overload.",
			},
			wantRetry: true,
		},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			cc, err := grpc.NewClient(
				addr,
				grpc.WithTransportCredentials(insecure.NewCredentials()),
				grpc.WithPerRPCCredentials(errPerRPCCredentials{err: tc.credErr}),
			)
			if err != nil {
				t.Fatalf("grpc.NewClient: %v", err)
			}
			defer cc.Close()

			rpcErr := cc.Invoke(t.Context(), "/test.Service/Method", &emptypb.Empty{}, &emptypb.Empty{})
			if status.Code(rpcErr) != codes.Unauthenticated {
				t.Fatalf("cc.Invoke() = %v (code %v), want code %v", rpcErr, status.Code(rpcErr), codes.Unauthenticated)
			}

			// Wrap the real grpc-go per-RPC credential error using the xDS stream
			// and resolver framing emitted by grpc-go's authority and pickfirst.
			xdsErr := status.Errorf(
				codes.Unavailable,
				"name resolver error: listener resource error: [xDS node id: C2P-test]: xds: error received from xDS stream: %v",
				rpcErr,
			)
			if got := ShouldRetry(xdsErr); got != tc.wantRetry {
				t.Errorf("ShouldRetry(%q) = %v, want %v", xdsErr, got, tc.wantRetry)
			}
		})
	}
}

func TestInvokeWithCookie(t *testing.T) {
	expectedCookie := "C=a_test_cookie"
	oldCookieHeader := cookieHeader
	cookieHeader = func() string { return expectedCookie }
	defer func() {
		cookieHeader = oldCookieHeader
	}()

	ctx := context.Background()
	var gotCookie, gotDirectpathCookie string
	if err := run(ctx, func(ctx context.Context) error {
		headers := callctx.HeadersFromContext(ctx)
		gotCookie = headers["cookie"][0]
		gotDirectpathCookie = headers["x-directpath-tracing-cookie"][0]
		return nil
	}, nil, false); err != nil {
		t.Errorf("error during run; got %v, want nil", err)
	}

	if gotCookie != expectedCookie {
		t.Errorf("incorrect value for cookie header; got %v, want %v", gotCookie, expectedCookie)
	}

	if gotDirectpathCookie != expectedCookie {
		t.Errorf("incorrect value for x-directpath-tracing-cookie header; got %v, want %v", gotDirectpathCookie, expectedCookie)
	}
}

func TestInvokeWithRetryContext(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	tests := []struct {
		desc          string
		operation     string
		bucket        string
		object        string
		retryAttempts int
		errorToReturn error
	}{
		{
			desc:          "RetryContext populated for object operations",
			operation:     "GetObject",
			bucket:        "test-bucket",
			object:        "test-object.txt",
			retryAttempts: 3,
			errorToReturn: &googleapi.Error{Code: 429},
		},
		{
			desc:          "RetryContext populated with empty object",
			operation:     "ListObjects",
			bucket:        "test-bucket",
			object:        "",
			retryAttempts: 2,
			errorToReturn: status.Error(codes.ResourceExhausted, "rate limit"),
		},
		{
			desc:          "RetryContext populated for write operations",
			operation:     "WriteObject",
			bucket:        "my-bucket",
			object:        "path/to/file.dat",
			retryAttempts: 4,
			errorToReturn: &googleapi.Error{Code: 503},
		},
	}

	for _, test := range tests {
		t.Run(test.desc, func(s *testing.T) {
			var capturedContexts []*RetryContext
			var lastInvocationID string
			callCounter := 0

			// Custom shouldRetry function that captures RetryContext.
			customRetry := &retryConfig{
				policy: RetryAlways,
				shouldRetry: func(err error, retryCtx *RetryContext) bool {
					// Don't retry on success
					if err == nil {
						return false
					}

					// Capture the context for verification.
					capturedContexts = append(capturedContexts, &RetryContext{
						Attempt:      retryCtx.Attempt,
						InvocationID: retryCtx.InvocationID,
						Operation:    retryCtx.Operation,
						Bucket:       retryCtx.Bucket,
						Object:       retryCtx.Object,
					})

					// Remember the invocation ID from the first call.
					if len(capturedContexts) == 1 {
						lastInvocationID = retryCtx.InvocationID
					}

					// Retry if we haven't reached the retry limit.
					// retryCtx.Attempt is the current attempt that just failed.
					return retryCtx.Attempt <= test.retryAttempts
				},
				backoff: &gax.Backoff{Initial: time.Millisecond},
			}

			call := func(ctx context.Context) error {
				callCounter++
				// Fail for the first retryAttempts calls, succeed on call retryAttempts+1.
				if callCounter <= test.retryAttempts {
					return test.errorToReturn
				}
				return nil
			}

			// Run with the operation metadata.
			err := run(ctx, call, customRetry, true,
				withOperation(test.operation),
				withBucket(test.bucket),
				withObject(test.object))

			if err != nil {
				s.Fatalf("expected nil error after retries, got: %v", err)
			}

			// Verify we got the expected number of retry contexts.
			// shouldRetry is called once per failed attempt.
			expectedCalls := test.retryAttempts
			if len(capturedContexts) != expectedCalls {
				s.Errorf("expected %d retry contexts, got %d", expectedCalls, len(capturedContexts))
			}

			// Verify each captured context
			for i, retryCtx := range capturedContexts {
				expectedAttempt := i + 1

				// Check attempt number.
				if retryCtx.Attempt != expectedAttempt {
					s.Errorf("attempt %d: expected Attempt=%d, got %d", i, expectedAttempt, retryCtx.Attempt)
				}

				// Check invocation ID is consistent.
				if retryCtx.InvocationID == "" {
					s.Errorf("attempt %d: InvocationID should not be empty", i)
				}
				if retryCtx.InvocationID != lastInvocationID {
					s.Errorf("attempt %d: InvocationID changed, expected %s, got %s", i, lastInvocationID, retryCtx.InvocationID)
				}

				// Check operation name.
				if retryCtx.Operation != test.operation {
					s.Errorf("attempt %d: expected Operation=%q, got %q", i, test.operation, retryCtx.Operation)
				}

				// Check bucket name.
				if retryCtx.Bucket != test.bucket {
					s.Errorf("attempt %d: expected Bucket=%q, got %q", i, test.bucket, retryCtx.Bucket)
				}

				// Check object name.
				if retryCtx.Object != test.object {
					s.Errorf("attempt %d: expected Object=%q, got %q", i, test.object, retryCtx.Object)
				}
			}
		})
	}
}

// Test that RetryContext fields are empty when run is called without
// any runOption. This verifies that the default values for
// these fields are empty or zero.
func TestInvokeWithRetryContextWithoutRunOptions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var capturedContext *RetryContext

	customRetry := &retryConfig{
		shouldRetry: func(err error, retryCtx *RetryContext) bool {
			capturedContext = &RetryContext{
				Attempt:      retryCtx.Attempt,
				InvocationID: retryCtx.InvocationID,
				Operation:    retryCtx.Operation,
				Bucket:       retryCtx.Bucket,
				Object:       retryCtx.Object,
			}
			return false // Don't retry.
		},
		backoff: &gax.Backoff{Initial: time.Millisecond},
	}

	call := func(ctx context.Context) error {
		return &googleapi.Error{Code: 429}
	}

	// Run without any metadata options.
	_ = run(ctx, call, customRetry, true)

	// Verify context was captured.
	if capturedContext == nil {
		t.Fatal("RetryContext was not passed to shouldRetry function")
	}

	// Verify basic fields are set.
	if capturedContext.Attempt != 1 {
		t.Errorf("expected Attempt=1, got %d", capturedContext.Attempt)
	}

	if capturedContext.InvocationID == "" {
		t.Error("InvocationID should not be empty")
	}

	// Verify metadata fields are empty when not provided.
	if capturedContext.Operation != "" {
		t.Errorf("expected empty Operation, got %q", capturedContext.Operation)
	}

	if capturedContext.Bucket != "" {
		t.Errorf("expected empty Bucket, got %q", capturedContext.Bucket)
	}

	if capturedContext.Object != "" {
		t.Errorf("expected empty Object, got %q", capturedContext.Object)
	}
}

func TestIsError(t *testing.T) {
	tests := []struct {
		name          string
		err           error
		httpErrorCode int
		grpcErrorCode codes.Code
		want          bool
	}{
		{
			name:          "matching HTTP error",
			err:           &googleapi.Error{Code: 404},
			httpErrorCode: 404,
			grpcErrorCode: codes.NotFound,
			want:          true,
		},
		{
			name:          "matching gRPC error",
			err:           status.Error(codes.NotFound, "not found"),
			httpErrorCode: 404,
			grpcErrorCode: codes.NotFound,
			want:          true,
		},
		{
			name:          "wrapped matching HTTP error",
			err:           fmt.Errorf("wrapped: %w", &googleapi.Error{Code: 404}),
			httpErrorCode: 404,
			grpcErrorCode: codes.NotFound,
			want:          true,
		},
		{
			name:          "wrapped matching gRPC error",
			err:           fmt.Errorf("wrapped: %w", status.Error(codes.NotFound, "not found")),
			httpErrorCode: 404,
			grpcErrorCode: codes.NotFound,
			want:          true,
		},
		{
			name:          "non-matching HTTP error",
			err:           &googleapi.Error{Code: 403},
			httpErrorCode: 404,
			grpcErrorCode: codes.NotFound,
			want:          false,
		},
		{
			name:          "non-matching gRPC error",
			err:           status.Error(codes.PermissionDenied, "permission denied"),
			httpErrorCode: 404,
			grpcErrorCode: codes.NotFound,
			want:          false,
		},
		{
			name:          "nil error",
			err:           nil,
			httpErrorCode: 404,
			grpcErrorCode: codes.NotFound,
			want:          false,
		},
		{
			name:          "unrelated error",
			err:           errors.New("some other error"),
			httpErrorCode: 404,
			grpcErrorCode: codes.NotFound,
			want:          false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isError(tt.err, tt.httpErrorCode, tt.grpcErrorCode); got != tt.want {
				t.Errorf("isError() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestInvokeWithProgressReset(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("resets maxAttempts and attempt header on progress", func(t *testing.T) {
		// maxAttempts is 2 per chunk.
		// Call 1: chunk 1 fails (attempt 1 of chunk 1, no progress).
		// Call 2: chunk 1 succeeds (progress = true) and chunk 2 fails (attempt 1 of chunk 2).
		// Call 3: chunk 2 succeeds.
		// Without progress reset, Call 2 would hit maxAttempts=2 and fail.
		retry := &retryConfig{
			policy:      RetryAlways,
			maxAttempts: intPointer(2),
			backoff:     &gax.Backoff{Initial: time.Millisecond},
		}

		callCount := 0
		progressMade := false
		var gotHeaders []string

		err := run(ctx, func(ctx context.Context) error {
			callCount++
			var header string
			if v := callctx.HeadersFromContext(ctx)["x-goog-api-client"]; len(v) > 0 {
				header = v[0]
			}
			gotHeaders = append(gotHeaders, header)
			switch callCount {
			case 1:
				return status.Error(codes.Unavailable, "chunk 1 transient failure")
			case 2:
				progressMade = true
				return status.Error(codes.Unavailable, "chunk 1 succeeded, chunk 2 transient failure")
			default:
				return nil
			}
		}, retry, true, withProgressReset(func() bool {
			if progressMade {
				progressMade = false
				return true
			}
			return false
		}))

		if err != nil {
			t.Fatalf("expected nil error when progress resets attempts, got: %v", err)
		}
		if callCount != 3 {
			t.Fatalf("expected 3 calls, got %d", callCount)
		}
		// Call 1: attempt 1; Call 2: attempt 2; Call 3 (after reset on Call 2): attempt 2 of chunk 2.
		wantCounts := []string{"gccl-attempt-count/1", "gccl-attempt-count/2", "gccl-attempt-count/2"}
		if len(gotHeaders) != len(wantCounts) {
			t.Fatalf("got %d x-goog-api-client headers, want %d", len(gotHeaders), len(wantCounts))
		}
		for i, want := range wantCounts {
			if !strings.Contains(gotHeaders[i], want) {
				t.Errorf("call %d header = %q, want substring %q", i+1, gotHeaders[i], want)
			}
		}
	})

	t.Run("enforces maxAttempts when no progress is made", func(t *testing.T) {
		retry := &retryConfig{
			policy:      RetryAlways,
			maxAttempts: intPointer(2),
			backoff:     &gax.Backoff{Initial: time.Millisecond},
		}

		callCount := 0
		progressMade := false

		err := run(ctx, func(ctx context.Context) error {
			callCount++
			if callCount == 2 {
				// Progress on call 2 resets attempts to 1, then call 3 fails without progress (attempts=2 -> hits maxAttempts=2).
				progressMade = true
			}
			return status.Error(codes.Unavailable, "transient failure")
		}, retry, true, withProgressReset(func() bool {
			if progressMade {
				progressMade = false
				return true
			}
			return false
		}))

		if err == nil || !strings.Contains(err.Error(), "retry failed after 2 attempts") {
			t.Fatalf("expected retry failed after 2 attempts error, got: %v", err)
		}
		if callCount != 3 {
			t.Fatalf("expected 3 total calls (2 for chunk 1, 1 retry for chunk 2 before hitting maxAttempts=2), got %d", callCount)
		}
	})

	t.Run("resets backoff on progress", func(t *testing.T) {
		// After call 1 the backoff's current pause is 1h. If progress on call
		// 2 resets it, the pause before call 3 is at most 1ms; otherwise it
		// is uniform in (0, 1h]. Assert on the measured pause; the context
		// deadline only keeps a regression from hanging the suite.
		const maxPause = time.Second
		retry := &retryConfig{
			policy:  RetryAlways,
			backoff: &gax.Backoff{Initial: time.Millisecond, Multiplier: 1e7, Max: time.Hour},
		}
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()

		callCount := 0
		progressMade := false
		var call2Returned time.Time
		var pauseBeforeCall3 time.Duration
		err := run(ctx, func(context.Context) error {
			callCount++
			switch callCount {
			case 1:
				return status.Error(codes.Unavailable, "chunk 1 transient failure")
			case 2:
				progressMade = true
				call2Returned = time.Now()
				return status.Error(codes.Unavailable, "chunk 1 succeeded, chunk 2 transient failure")
			default:
				pauseBeforeCall3 = time.Since(call2Returned)
				return nil
			}
		}, retry, true, withProgressReset(func() bool {
			if progressMade {
				progressMade = false
				return true
			}
			return false
		}))

		if err != nil {
			t.Fatalf("expected nil error when progress resets backoff, got: %v", err)
		}
		if callCount != 3 {
			t.Fatalf("expected 3 calls, got %d", callCount)
		}
		if pauseBeforeCall3 > maxPause {
			t.Fatalf("pause between call 2 and call 3 was %v, want <= %v (backoff not reset on progress)", pauseBeforeCall3, maxPause)
		}
	})

	t.Run("returns when context is cancelled during backoff", func(t *testing.T) {
		retry := &retryConfig{
			policy:  RetryAlways,
			backoff: &gax.Backoff{Initial: time.Hour, Max: time.Hour},
		}
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()

		callErr := status.Error(codes.Unavailable, "transient failure")
		callCount := 0
		start := time.Now()
		err := run(ctx, func(context.Context) error {
			callCount++
			// Cancel once run() is sleeping in the backoff.
			time.AfterFunc(10*time.Millisecond, cancel)
			return callErr
		}, retry, true, withProgressReset(func() bool { return false }))

		if elapsed := time.Since(start); elapsed > 5*time.Second {
			t.Errorf("run() returned after %v; want prompt return on cancellation", elapsed)
		}
		if callCount != 1 {
			t.Errorf("expected 1 call, got %d", callCount)
		}
		var wrapped wrappedCallErr
		if !errors.As(err, &wrapped) {
			t.Fatalf("expected wrappedCallErr, got %T: %v", err, err)
		}
		if !errors.Is(err, context.Canceled) {
			t.Errorf("errors.Is(err, context.Canceled) = false; err: %v", err)
		}
		if !errors.Is(err, callErr) {
			t.Errorf("errors.Is(err, callErr) = false; err: %v", err)
		}
	})
}

func TestInvokeWithAlwaysRetry(t *testing.T) {
	t.Parallel()
	errRedirect := errors.New("redirect")
	errTransient := status.Error(codes.Unavailable, "transient failure")
	streak := slices.Repeat([]error{errRedirect}, maxAlwaysRetriesBeforeBackoff)
	// After a normal retry, the backoff is at most 1ms for the first pause and
	// up to an hour after that, as in TestInvokeWithProgressReset.
	growingBackoff := &gax.Backoff{Initial: time.Millisecond, Multiplier: 1e7, Max: time.Hour}
	for _, tc := range []struct {
		desc string
		// policy is RetryIdempotent if unset (idempotent unless nonIdempotent
		// is true).
		policy        RetryPolicy
		nonIdempotent bool
		// maxAttempts is 1 if unset.
		maxAttempts int
		// backoff is 1000 hours if unset.
		backoff *gax.Backoff
		// resetAfter is the call after which withProgressReset reports
		// progress, if set.
		resetAfter    int
		errs          []error
		timeout       time.Duration
		cancelOnCall  bool
		wantErr       error
		wantErrPrefix string
		wantCalls     int
		// wantAttempts is the gccl-attempt-count header of each call, if set.
		wantAttempts []int
	}{
		{
			desc:         "not counted toward maxAttempts",
			errs:         []error{errRedirect, errRedirect, nil},
			wantCalls:    3,
			wantAttempts: []int{1, 2, 3},
		},
		{
			desc:          "other errors still count",
			errs:          []error{errRedirect, errTransient},
			wantErr:       errTransient,
			wantErrPrefix: "storage: retry failed after 1 attempts",
			wantCalls:     2,
		},
		{
			desc:      "followed with RetryNever",
			policy:    RetryNever,
			errs:      []error{errRedirect, nil},
			wantCalls: 2,
		},
		{
			desc:          "RetryNever returns other errors as is",
			policy:        RetryNever,
			errs:          []error{errRedirect, errTransient},
			wantErr:       errTransient,
			wantErrPrefix: "rpc error",
			wantCalls:     2,
		},
		{
			desc:          "followed with non-idempotent RetryIdempotent",
			policy:        RetryIdempotent,
			nonIdempotent: true,
			errs:          []error{errRedirect, nil},
			wantCalls:     2,
		},
		{
			desc:          "non-idempotent RetryIdempotent returns other errors as is",
			policy:        RetryIdempotent,
			nonIdempotent: true,
			maxAttempts:   2,
			backoff:       growingBackoff,
			errs:          []error{errRedirect, errTransient, nil},
			wantErr:       errTransient,
			wantErrPrefix: "rpc error",
			wantCalls:     2,
		},
		{
			desc:      "backs off after consecutive retries",
			errs:      append(slices.Repeat([]error{errRedirect}, maxAlwaysRetriesBeforeBackoff+1), nil),
			timeout:   50 * time.Millisecond,
			wantErr:   context.DeadlineExceeded,
			wantCalls: maxAlwaysRetriesBeforeBackoff + 1,
		},
		{
			desc:         "succeeds after backoff on consecutive retries",
			backoff:      &gax.Backoff{Initial: time.Millisecond, Max: time.Millisecond},
			errs:         append(slices.Repeat([]error{errRedirect}, maxAlwaysRetriesBeforeBackoff+1), nil),
			wantCalls:    maxAlwaysRetriesBeforeBackoff + 2,
			wantAttempts: []int{1, 2, 3, 4, 5},
		},
		{
			desc:          "stops after max consecutive retries",
			backoff:       &gax.Backoff{Initial: time.Millisecond, Max: time.Millisecond},
			errs:          append(slices.Repeat([]error{errRedirect}, maxConsecutiveAlwaysRetries+1), nil),
			wantErr:       errRedirect,
			wantErrPrefix: errRedirect.Error(),
			wantCalls:     maxConsecutiveAlwaysRetries + 1,
		},
		{
			// The redirect that reports progress starts the new streak, so
			// without the reset the 4th call would back off.
			desc:       "streak resets on progress",
			resetAfter: maxAlwaysRetriesBeforeBackoff,
			errs:       append(slices.Repeat([]error{errRedirect}, 2*maxAlwaysRetriesBeforeBackoff-1), nil),
			wantCalls:  2 * maxAlwaysRetriesBeforeBackoff,
			// As in TestInvokeWithProgressReset, the call after progress is
			// attempt 2.
			wantAttempts: []int{1, 2, 3, 2, 3, 4},
		},
		{
			desc:        "streak resets after a retryable error",
			maxAttempts: 2,
			backoff:     growingBackoff,
			errs:        append(slices.Concat(streak, []error{errTransient}, streak), nil),
			wantCalls:   2*maxAlwaysRetriesBeforeBackoff + 2,
			// The attempt number passes maxAttempts, but only the
			// errTransient retry counts toward it.
			wantAttempts: []int{1, 2, 3, 4, 5, 6, 7, 8},
		},
		{
			desc:          "stops when the context is done",
			errs:          []error{errRedirect, nil},
			cancelOnCall:  true,
			wantErr:       errRedirect,
			wantErrPrefix: errRedirect.Error(),
			wantCalls:     1,
		},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			// A long backoff makes the test time out if run() backs off when
			// it should not.
			retry := &retryConfig{
				policy:      tc.policy,
				maxAttempts: intPointer(1),
				backoff:     &gax.Backoff{Initial: 1000 * time.Hour, Max: 1000 * time.Hour},
			}
			if tc.maxAttempts != 0 {
				retry.maxAttempts = intPointer(tc.maxAttempts)
			}
			if tc.backoff != nil {
				retry.backoff = tc.backoff
			}
			timeout := tc.timeout
			if timeout == 0 {
				timeout = 5 * time.Second
			}
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			calls := 0
			var gotAttempts []int
			opts := []runOption{withAlwaysRetry(func(err error) bool { return errors.Is(err, errRedirect) })}
			if tc.resetAfter > 0 {
				opts = append(opts, withProgressReset(func() bool { return calls == tc.resetAfter }))
			}
			err := run(ctx, func(ctx context.Context) error {
				calls++
				gotAttempts = append(gotAttempts, parseRetryInfo(callctx.HeadersFromContext(ctx)[xGoogHeaderKey]).attempt)
				if tc.cancelOnCall {
					cancel()
				}
				return tc.errs[calls-1]
			}, retry, !tc.nonIdempotent, opts...)
			if tc.wantErr == nil && err != nil {
				t.Errorf("run: got %v, want nil", err)
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Errorf("run: got %v, want %v", err, tc.wantErr)
			}
			if tc.wantErrPrefix != "" && (err == nil || !strings.HasPrefix(err.Error(), tc.wantErrPrefix)) {
				t.Errorf("run: got %v, want an error starting with %q", err, tc.wantErrPrefix)
			}
			if calls != tc.wantCalls {
				t.Errorf("calls: got %d, want %d", calls, tc.wantCalls)
			}
			if tc.wantAttempts != nil && !slices.Equal(gotAttempts, tc.wantAttempts) {
				t.Errorf("attempt headers = %v, want %v", gotAttempts, tc.wantAttempts)
			}
		})
	}
}

func assertRetryErr(t *testing.T, err, wantErr error, wantSubstr string) {
	t.Helper()
	if !errors.Is(err, wantErr) {
		t.Errorf("err = %v, want errors.Is(%v)", err, wantErr)
	}
	if wantSubstr != "" && (err == nil || !strings.Contains(err.Error(), wantSubstr)) {
		t.Errorf("err = %v, want substring %q", err, wantSubstr)
	}
}

func TestReaderRetryState(t *testing.T) {
	t.Parallel()
	fastBackoff := &gax.Backoff{Initial: time.Nanosecond, Max: time.Nanosecond}
	// Two pauses grow 1ns -> 2ms -> 1h without int64 overflow (3.6e12 * 2e6 < math.MaxInt64).
	steepBackoff := &gax.Backoff{Initial: time.Nanosecond, Multiplier: 2e6, Max: time.Hour}
	hourBackoff := &gax.Backoff{Initial: time.Hour, Max: time.Hour}
	infoFromCtx := func(ctx context.Context) retryInfo {
		return parseRetryInfo(callctx.HeadersFromContext(ctx)[xGoogHeaderKey])
	}

	t.Run("shared_budget_across_run_and_reopen", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := t.Context()
			retry := &retryConfig{policy: RetryAlways, maxAttempts: intPointer(3), backoff: fastBackoff}
			st := newReaderRetryState(retry, true)
			var gotInfos []retryInfo

			if err := run(ctx, func(ctx context.Context) error {
				gotInfos = append(gotInfos, infoFromCtx(ctx))
				if len(gotInfos) == 1 {
					return io.ErrUnexpectedEOF
				}
				return nil
			}, retry, true, withRetryState(st)); err != nil {
				t.Fatalf("initial run() = %v, want nil", err)
			}
			if err := st.prepareMidStreamReopen(ctx, 0, errReadStallTimeout, "b", "o"); err != nil {
				t.Fatalf("prepareMidStreamReopen(seen=0) = %v, want nil", err)
			}
			err := run(ctx, func(ctx context.Context) error {
				gotInfos = append(gotInfos, infoFromCtx(ctx))
				return errReadStallTimeout
			}, retry, true, withRetryState(st))
			assertRetryErr(t, err, errReadStallTimeout, "retry failed after 3 attempts")
			assertRetryErr(t, st.prepareMidStreamReopen(ctx, 0, errReadStallTimeout, "b", "o"), errReadStallTimeout, "retry failed after 3 attempts")
			wantInfos := []retryInfo{
				{invocationID: st.invocationID, attempt: 1},
				{invocationID: st.invocationID, attempt: 2},
				{invocationID: st.invocationID, attempt: 3},
			}
			if diff := cmp.Diff(wantInfos, gotInfos, cmp.AllowUnexported(retryInfo{})); diff != "" {
				t.Errorf("retry infos mismatch (-want +got):\n%s", diff)
			}
		})
	})

	t.Run("progress_resets_attempts_backoff_and_respects_max_attempts_1", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := t.Context()
			retry := &retryConfig{policy: RetryAlways, maxAttempts: intPointer(3), backoff: steepBackoff}
			st := newReaderRetryState(retry, true)
			for i := range 2 {
				if err := st.prepareMidStreamReopen(ctx, 0, errReadStallTimeout, "b", "o"); err != nil {
					t.Fatalf("prepareMidStreamReopen(step=%d) = %v, want nil", i+1, err)
				}
			}

			start := time.Now()
			if err := st.prepareMidStreamReopen(ctx, 10, errReadStallTimeout, "b", "o"); err != nil {
				t.Fatalf("prepareMidStreamReopen(seen=10) = %v, want nil", err)
			}
			if elapsed := time.Since(start); elapsed != 0 {
				t.Errorf("progress reopen elapsed = %v, want 0", elapsed)
			}

			var gotInfos []retryInfo
			if err := run(ctx, func(ctx context.Context) error {
				gotInfos = append(gotInfos, infoFromCtx(ctx))
				return nil
			}, retry, true, withRetryState(st)); err != nil {
				t.Fatalf("post-progress run() = %v, want nil", err)
			}
			wantInfos := []retryInfo{{invocationID: st.invocationID, attempt: 2}}
			if diff := cmp.Diff(wantInfos, gotInfos, cmp.AllowUnexported(retryInfo{})); diff != "" {
				t.Errorf("retry infos mismatch (-want +got):\n%s", diff)
			}

			before := time.Now()
			if err := st.prepareMidStreamReopen(ctx, 10, errReadStallTimeout, "b", "o"); err != nil {
				t.Fatalf("second prepareMidStreamReopen(seen=10) = %v, want nil", err)
			}
			if elapsed := time.Since(before); elapsed != time.Nanosecond {
				t.Errorf("post-reset backoff elapsed = %v, want %v", elapsed, time.Nanosecond)
			}

			// Progress must not bypass WithMaxAttempts(1).
			stOne := newReaderRetryState(&retryConfig{policy: RetryAlways, maxAttempts: intPointer(1), backoff: fastBackoff}, true)
			assertRetryErr(t, stOne.prepareMidStreamReopen(ctx, 10, errReadStallTimeout, "b", "o"), errReadStallTimeout, "retry failed after 1 attempts")
			if stOne.attempts != 1 {
				t.Errorf("stOne.attempts = %d, want 1", stOne.attempts)
			}
		})
	})

	t.Run("syncs_backoff_between_run_and_reopen", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := t.Context()
			retry := &retryConfig{policy: RetryAlways, backoff: steepBackoff}

			st1 := newReaderRetryState(retry, true)
			calls := 0
			if err := run(ctx, func(context.Context) error {
				calls++
				if calls <= 2 {
					return io.ErrUnexpectedEOF
				}
				return nil
			}, retry, true, withRetryState(st1)); err != nil {
				t.Fatalf("run() = %v, want nil", err)
			}
			before := time.Now()
			if err := st1.prepareMidStreamReopen(ctx, 0, errReadStallTimeout, "b", "o"); err != nil {
				t.Fatalf("prepareMidStreamReopen(st1) = %v, want nil", err)
			}
			if elapsed := time.Since(before); elapsed <= time.Nanosecond {
				t.Errorf("reopen backoff after run retries = %v, want > %v", elapsed, time.Nanosecond)
			}

			st2 := newReaderRetryState(retry, true)
			for i := range 2 {
				if err := st2.prepareMidStreamReopen(ctx, 0, errReadStallTimeout, "b", "o"); err != nil {
					t.Fatalf("prepareMidStreamReopen(st2, step=%d) = %v, want nil", i+1, err)
				}
			}
			var reopenCalls int
			var failAt time.Time
			var runPause time.Duration
			if err := run(ctx, func(context.Context) error {
				reopenCalls++
				if reopenCalls == 1 {
					failAt = time.Now()
					return io.ErrUnexpectedEOF
				}
				runPause = time.Since(failAt)
				return nil
			}, retry, true, withRetryState(st2)); err != nil {
				t.Fatalf("reopen run() = %v, want nil", err)
			}
			if runPause <= time.Nanosecond {
				t.Errorf("run backoff after reopen retries = %v, want > %v", runPause, time.Nanosecond)
			}
		})
	})

	t.Run("cancels_mid_backoff_without_mutating_state", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			wantErr error
			call    func(ctx context.Context, retry *retryConfig, st *readerRetryState) error
		}{
			{
				name:    "prepare_mid_stream_reopen",
				wantErr: errReadStallTimeout,
				call: func(ctx context.Context, _ *retryConfig, st *readerRetryState) error {
					return st.prepareMidStreamReopen(ctx, 0, errReadStallTimeout, "b", "o")
				},
			},
			{
				name:    "run_with_retry_state",
				wantErr: io.ErrUnexpectedEOF,
				call: func(ctx context.Context, retry *retryConfig, st *readerRetryState) error {
					return run(ctx, func(context.Context) error { return io.ErrUnexpectedEOF }, retry, true, withRetryState(st))
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					retry := &retryConfig{policy: RetryAlways, maxRetryDuration: 2 * time.Hour, backoff: hourBackoff}
					st := newReaderRetryState(retry, true)

					errCh := make(chan error, 1)
					go func() { errCh <- tc.call(ctx, retry, st) }()
					synctest.Wait()
					cancel()
					err := <-errCh

					assertRetryErr(t, err, context.Canceled, "retry failed with")
					assertRetryErr(t, err, tc.wantErr, "")
					if unwrapped := errors.Unwrap(err); !errors.Is(unwrapped, tc.wantErr) {
						t.Errorf("errors.Unwrap(err) = %v, want %v", unwrapped, tc.wantErr)
					}
					if st.attempts != 1 {
						t.Errorf("st.attempts = %d, want 1", st.attempts)
					}
					if !st.retryStart.IsZero() {
						t.Errorf("st.retryStart = %v, want zero", st.retryStart)
					}
				})
			})
		}
	})

	t.Run("max_retry_duration_deadlines", func(t *testing.T) {
		t.Run("rejects_oversized_pause_in_reopen_and_run", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				retry := &retryConfig{policy: RetryAlways, maxRetryDuration: time.Second, backoff: hourBackoff}

				// Reopen path: 1ns remaining rejects 1h pause without sleeping.
				st := newReaderRetryState(retry, true)
				if err := st.prepareMidStreamReopen(ctx, 1, errReadStallTimeout, "b", "o"); err != nil {
					t.Fatalf("prepareMidStreamReopen(seen=1) = %v, want nil", err)
				}
				time.Sleep(time.Second - time.Nanosecond)
				before := time.Now()
				assertRetryErr(t, st.prepareMidStreamReopen(ctx, 1, errReadStallTimeout, "b", "o"), errReadStallTimeout, "retry deadline")
				if elapsed := time.Since(before); elapsed != 0 {
					t.Errorf("reopen rejected pause elapsed = %v, want 0", elapsed)
				}
				if st.attempts != 2 {
					t.Errorf("reopen st.attempts = %d, want 2", st.attempts)
				}

				// run path: 1ns remaining rejects 1h pause without sleeping, latches retryStart.
				stRun := newReaderRetryState(retry, true)
				start := time.Now()
				calls := 0
				err := run(ctx, func(context.Context) error {
					calls++
					time.Sleep(time.Second - time.Nanosecond)
					return io.ErrUnexpectedEOF
				}, retry, true, withRetryState(stRun))
				if calls != 1 {
					t.Errorf("run() calls = %d, want 1", calls)
				}
				assertRetryErr(t, err, io.ErrUnexpectedEOF, "retry deadline of 1s reached after 1 attempts")
				if elapsed, want := time.Since(start), time.Second-time.Nanosecond; elapsed != want {
					t.Errorf("run() elapsed = %v, want %v", elapsed, want)
				}
				if stRun.attempts != 1 || !stRun.retryStart.Equal(start) {
					t.Errorf("stRun = {attempts:%d retryStart:%v}, want {1 %v}", stRun.attempts, stRun.retryStart, start)
				}
			})
		})

		t.Run("skips_expired_run_and_keeps_single_attempt_open_unset", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				retry := &retryConfig{policy: RetryAlways, maxRetryDuration: time.Second, backoff: fastBackoff}
				st := newReaderRetryState(retry, true)
				if err := run(ctx, func(context.Context) error { return nil }, retry, true, withRetryState(st)); err != nil {
					t.Fatalf("single-attempt run() = %v, want nil", err)
				}
				if !st.retryStart.IsZero() {
					t.Errorf("st.retryStart = %v, want zero", st.retryStart)
				}
				// Healthy body-read time past 1s must not expire the unset clock.
				time.Sleep(2 * time.Second)
				if err := st.prepareMidStreamReopen(ctx, 0, errReadStallTimeout, "b", "o"); err != nil {
					t.Fatalf("prepareMidStreamReopen(seen=0) = %v, want nil", err)
				}
				time.Sleep(time.Second)

				calls := 0
				err := run(ctx, func(context.Context) error { calls++; return nil }, retry, true, withRetryState(st))
				if calls != 0 {
					t.Errorf("expired run() calls = %d, want 0", calls)
				}
				assertRetryErr(t, err, errReadStallTimeout, "retry deadline of 1s reached after 1 attempts")
			})
		})

		t.Run("header_retry_carries_and_resets_on_progress", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				retry := &retryConfig{policy: RetryAlways, maxRetryDuration: 10 * time.Second, backoff: fastBackoff}
				st := newReaderRetryState(retry, true)
				headerCalls := 0
				if err := run(ctx, func(context.Context) error {
					headerCalls++
					if headerCalls == 1 {
						return io.ErrUnexpectedEOF
					}
					return nil
				}, retry, true, withRetryState(st)); err != nil {
					t.Fatalf("header-retry run() = %v, want nil", err)
				}

				time.Sleep(10 * time.Second)
				assertRetryErr(t, st.prepareMidStreamReopen(ctx, 0, errReadStallTimeout, "b", "o"), errReadStallTimeout, "retry deadline")
				if err := st.prepareMidStreamReopen(ctx, 1, errReadStallTimeout, "b", "o"); err != nil {
					t.Fatalf("prepareMidStreamReopen(seen=1) = %v, want nil", err)
				}

				// Leave 1ms of the 10s budget; a 100ms failure exceeds it before retrying.
				time.Sleep(10*time.Second - time.Millisecond)
				reopenCalls := 0
				err := run(ctx, func(context.Context) error {
					reopenCalls++
					time.Sleep(100 * time.Millisecond)
					return io.ErrUnexpectedEOF
				}, retry, true, withRetryState(st))
				assertRetryErr(t, err, io.ErrUnexpectedEOF, "retry deadline of 10s reached after 2 attempts")
				if reopenCalls != 1 {
					t.Errorf("remaining-budget run() calls = %d, want 1", reopenCalls)
				}
			})
		})

		t.Run("custom_should_retry_precedes_expired_deadline", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				called := false
				retry := &retryConfig{
					policy:           RetryAlways,
					maxRetryDuration: time.Second,
					backoff:          fastBackoff,
					shouldRetry: func(error, *RetryContext) bool {
						called = true
						return false
					},
				}
				st := newReaderRetryState(retry, true)
				st.retryStart = time.Now()
				time.Sleep(2 * time.Second)

				err := st.prepareMidStreamReopen(ctx, 0, errReadStallTimeout, "b", "o")
				if !called {
					t.Error("custom shouldRetry was not called before deadline check")
				}
				if err != errReadStallTimeout {
					t.Errorf("prepareMidStreamReopen() = %v, want unwrapped %v", err, errReadStallTimeout)
				}
			})
		})

		t.Run("negative_max_retry_duration_does_not_call", func(t *testing.T) {
			calls := 0
			err := run(t.Context(), func(context.Context) error {
				calls++
				return nil
			}, &retryConfig{policy: RetryAlways, maxRetryDuration: -time.Second}, true)
			if calls != 0 {
				t.Errorf("run() calls = %d, want 0", calls)
			}
			if err == nil || !strings.Contains(err.Error(), "request not sent") {
				t.Errorf("run() err = %v, want substring %q", err, "request not sent")
			}
		})
	})

	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()

	for _, tc := range []struct {
		name                 string
		ctx                  context.Context
		policy               RetryPolicy
		nilRetry             bool
		nonIdempotent        bool
		customRetry          bool
		customAllow          bool
		err                  error
		wantErr              error
		wantShouldRetryCalls int
	}{
		{name: "retry_never", policy: RetryNever, err: errReadStallTimeout, wantErr: errReadStallTimeout},
		{name: "non_idempotent_default", nilRetry: true, nonIdempotent: true, err: errReadStallTimeout, wantErr: errReadStallTimeout},
		{name: "context_canceled", ctx: canceledCtx, policy: RetryAlways, err: errReadStallTimeout, wantErr: context.Canceled},
		{name: "custom_should_retry_rejects_stall", policy: RetryAlways, customRetry: true, err: errReadStallTimeout, wantErr: errReadStallTimeout, wantShouldRetryCalls: 1},
		{name: "custom_should_retry_allows_stall", policy: RetryAlways, customRetry: true, customAllow: true, err: errReadStallTimeout, wantShouldRetryCalls: 1},
		{name: "custom_should_retry_rejects_deadline", policy: RetryAlways, customRetry: true, err: context.DeadlineExceeded, wantErr: context.DeadlineExceeded, wantShouldRetryCalls: 1},
		{name: "custom_should_retry_skips_transport_error", policy: RetryAlways, customRetry: true, err: io.ErrUnexpectedEOF, wantShouldRetryCalls: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := tc.ctx
			if ctx == nil {
				ctx = t.Context()
			}
			var shouldRetryCalls int
			var gotErr error
			var gotRetryCtx *RetryContext
			var retry *retryConfig
			if !tc.nilRetry {
				retry = &retryConfig{policy: tc.policy, backoff: fastBackoff}
				if tc.customRetry {
					retry.shouldRetry = func(err error, rc *RetryContext) bool {
						shouldRetryCalls++
						gotErr = err
						gotRetryCtx = rc
						return tc.customAllow
					}
				}
			}
			st := newReaderRetryState(retry, !tc.nonIdempotent)
			err := st.prepareMidStreamReopen(ctx, 0, tc.err, "b", "o")
			if tc.wantErr == nil {
				if err != nil {
					t.Errorf("prepareMidStreamReopen(%v) = %v, want nil", tc.err, err)
				}
			} else if !errors.Is(err, tc.wantErr) {
				t.Errorf("prepareMidStreamReopen(%v) = %v, want %v", tc.err, err, tc.wantErr)
			}
			wantAttempts := 1
			if tc.wantErr == nil {
				wantAttempts = 2
			}
			if st.attempts != wantAttempts {
				t.Errorf("st.attempts = %d, want %d", st.attempts, wantAttempts)
			}
			if shouldRetryCalls != tc.wantShouldRetryCalls {
				t.Errorf("shouldRetry calls = %d, want %d", shouldRetryCalls, tc.wantShouldRetryCalls)
			}
			if tc.wantShouldRetryCalls > 0 {
				want := RetryContext{Attempt: 1, InvocationID: st.invocationID, Operation: "ReadObject", Bucket: "b", Object: "o"}
				if gotErr != tc.err || gotRetryCtx == nil || *gotRetryCtx != want {
					t.Errorf("shouldRetry got (%v, %+v), want (%v, %+v)", gotErr, gotRetryCtx, tc.err, want)
				}
			}
		})
	}
}
