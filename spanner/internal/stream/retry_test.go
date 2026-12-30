// Copyright 2026 Google LLC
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

package stream

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/googleapis/gax-go/v2"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
)

type detailStrippingError struct {
	code codes.Code
	err  error
}

func (e *detailStrippingError) Error() string { return e.err.Error() }
func (e *detailStrippingError) Unwrap() error { return e.err }
func (e *detailStrippingError) GRPCStatus() *status.Status {
	return status.New(e.code, e.err.Error())
}

func statusWithRetryDelay(t *testing.T, code codes.Code, msg string, delay *durationpb.Duration) error {
	t.Helper()

	st, err := status.New(code, msg).WithDetails(&errdetails.RetryInfo{RetryDelay: delay})
	if err != nil {
		t.Fatalf("WithDetails failed: %v", err)
	}
	return st.Err()
}

func TestExtractRetryDelay(t *testing.T) {
	t.Parallel()

	wantDelay := 250 * time.Millisecond
	baseErr := statusWithRetryDelay(t, codes.Aborted, "aborted", durationpb.New(wantDelay))
	invalidErr := statusWithRetryDelay(t, codes.Aborted, "invalid", &durationpb.Duration{Seconds: 1, Nanos: -1})

	tests := []struct {
		name      string
		err       error
		wantDelay time.Duration
		wantOK    bool
	}{
		{
			name:      "direct status with RetryInfo",
			err:       baseErr,
			wantDelay: wantDelay,
			wantOK:    true,
		},
		{
			name:      "wrapped status with RetryInfo",
			err:       fmt.Errorf("wrapped: %w", baseErr),
			wantDelay: wantDelay,
			wantOK:    true,
		},
		{
			name:      "GRPCStatus wrapper stripping details",
			err:       &detailStrippingError{code: codes.Aborted, err: baseErr},
			wantDelay: wantDelay,
			wantOK:    true,
		},
		{
			name:      "errors.Join containing detail-stripping wrapper",
			err:       errors.Join(errors.New("context"), &detailStrippingError{code: codes.Aborted, err: baseErr}),
			wantDelay: wantDelay,
			wantOK:    true,
		},
		{
			name:      "multi-%w fmt.Errorf containing detail-stripping wrapper",
			err:       fmt.Errorf("outer %w and %w", errors.New("other"), &detailStrippingError{code: codes.Aborted, err: baseErr}),
			wantDelay: wantDelay,
			wantOK:    true,
		},
		{
			name:      "invalid RetryDelay duration",
			err:       invalidErr,
			wantDelay: 0,
			wantOK:    false,
		},
		{
			name:      "status without RetryInfo",
			err:       status.Error(codes.Unavailable, "no retry info"),
			wantDelay: 0,
			wantOK:    false,
		},
		{
			name:      "nil error",
			err:       nil,
			wantDelay: 0,
			wantOK:    false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			gotDelay, gotOK := ExtractRetryDelay(tc.err)
			if gotOK != tc.wantOK || gotDelay != tc.wantDelay {
				t.Fatalf("ExtractRetryDelay() mismatch\nGot:  (%v, %v)\nWant: (%v, %v)", gotDelay, gotOK, tc.wantDelay, tc.wantOK)
			}
		})
	}
}

func TestRetryer(t *testing.T) {
	t.Parallel()

	bo := gax.Backoff{Initial: 10 * time.Millisecond, Max: time.Second, Multiplier: 2}
	serverDelay := 500 * time.Millisecond

	tests := []struct {
		name             string
		allowWithoutInfo bool
		err              error
		wantRetry        bool
		wantExactDelay   time.Duration
		checkExactDelay  bool
	}{
		{
			name:      "unavailable retries with backoff",
			err:       status.Error(codes.Unavailable, "transient"),
			wantRetry: true,
		},
		{
			name:      "non-retryable code rejected",
			err:       status.Error(codes.InvalidArgument, "bad request"),
			wantRetry: false,
		},
		{
			name:      "known retryable internal error",
			err:       status.Error(codes.Internal, "stream terminated by RST_STREAM"),
			wantRetry: true,
		},
		{
			name:      "unknown internal error rejected",
			err:       status.Error(codes.Internal, "unexpected internal failure"),
			wantRetry: false,
		},
		{
			name:            "server RetryInfo overrides backoff",
			err:             statusWithRetryDelay(t, codes.Unavailable, "retry later", durationpb.New(serverDelay)),
			wantRetry:       true,
			wantExactDelay:  serverDelay,
			checkExactDelay: true,
		},
		{
			name:      "ResourceExhausted without RetryInfo rejected by default",
			err:       status.Error(codes.ResourceExhausted, "quota"),
			wantRetry: false,
		},
		{
			name:      "ResourceExhausted with zero RetryDelay rejected by default",
			err:       statusWithRetryDelay(t, codes.ResourceExhausted, "quota", durationpb.New(0)),
			wantRetry: false,
		},
		{
			name:            "ResourceExhausted with RetryInfo retries with server delay",
			err:             statusWithRetryDelay(t, codes.ResourceExhausted, "quota", durationpb.New(serverDelay)),
			wantRetry:       true,
			wantExactDelay:  serverDelay,
			checkExactDelay: true,
		},
		{
			name:             "ResourceExhausted with allowWithoutInfo retries immediately without RetryInfo",
			allowWithoutInfo: true,
			err:              status.Error(codes.ResourceExhausted, "quota"),
			wantRetry:        true,
			wantExactDelay:   0,
			checkExactDelay:  true,
		},
		{
			name:             "ResourceExhausted with allowWithoutInfo ignores server delay",
			allowWithoutInfo: true,
			err:              statusWithRetryDelay(t, codes.ResourceExhausted, "quota", durationpb.New(serverDelay)),
			wantRetry:        true,
			wantExactDelay:   0,
			checkExactDelay:  true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			retryer := OnCodesWithResourceExhaustedRetryOption(bo, tc.allowWithoutInfo, codes.Unavailable, codes.Internal, codes.ResourceExhausted)
			gotDelay, gotRetry := retryer.Retry(tc.err)
			if gotRetry != tc.wantRetry {
				t.Fatalf("Retry() shouldRetry mismatch\nGot:  %v\nWant: %v", gotRetry, tc.wantRetry)
			}
			if tc.checkExactDelay && gotDelay != tc.wantExactDelay {
				t.Fatalf("Retry() delay mismatch\nGot:  %v\nWant: %v", gotDelay, tc.wantExactDelay)
			}
		})
	}
}
