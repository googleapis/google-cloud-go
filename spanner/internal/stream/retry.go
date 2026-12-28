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
	"strings"
	"time"

	"github.com/googleapis/gax-go/v2"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// DefaultRetryBackoff is the fallback retry backoff used when the server does
// not return RetryInfo.
var DefaultRetryBackoff = gax.Backoff{
	Initial:    20 * time.Millisecond,
	Max:        32 * time.Second,
	Multiplier: 1.3,
}

// Retryer extends gax.Retryer with Spanner-specific retry rules (known retryable
// Internal descriptions, server RetryInfo delays, and ResourceExhausted gating).
type Retryer struct {
	gax.Retryer
	AllowResourceExhaustedWithoutRetryInfo bool
}

// OnCodes returns a Retryer that retries on the specified gRPC status codes.
// For Internal errors, only errors containing one of the known retryable
// descriptions are retried.
func OnCodes(bo gax.Backoff, cc ...codes.Code) gax.Retryer {
	return OnCodesWithResourceExhaustedRetryOption(bo, false, cc...)
}

// OnCodesWithResourceExhaustedRetryOption returns a Retryer that retries on the
// specified gRPC status codes, optionally retrying ResourceExhausted immediately
// without requiring server RetryInfo.
func OnCodesWithResourceExhaustedRetryOption(bo gax.Backoff, allowResourceExhaustedWithoutRetryInfo bool, cc ...codes.Code) gax.Retryer {
	return &Retryer{
		Retryer:                                gax.OnCodes(cc, bo),
		AllowResourceExhaustedWithoutRetryInfo: allowResourceExhaustedWithoutRetryInfo,
	}
}

// Retry returns the server-provided retry delay if present, or the delay
// calculated by the underlying gax.Retryer.
func (r *Retryer) Retry(err error) (time.Duration, bool) {
	errCode := status.Code(err)
	if errCode == codes.Internal &&
		!strings.Contains(err.Error(), "stream terminated by RST_STREAM") &&
		// See b/25451313.
		!strings.Contains(err.Error(), "HTTP/2 error code: INTERNAL_ERROR") &&
		// See b/27794742.
		!strings.Contains(err.Error(), "Connection closed with unknown cause") &&
		!strings.Contains(err.Error(), "Received unexpected EOS on DATA frame from server") &&
		!strings.Contains(err.Error(), "Authentication backend internal server error. Please retry") {
		return 0, false
	}

	delay, shouldRetry := r.Retryer.Retry(err)
	if !shouldRetry {
		return 0, false
	}

	serverDelay, hasServerDelay := ExtractRetryDelay(err)
	// Location-aware retries move to a different replica immediately after marking
	// cooldown/exclusion, so they should not sleep before retrying.
	if errCode == codes.ResourceExhausted && r.AllowResourceExhaustedWithoutRetryInfo {
		return 0, true
	}
	// Retry ResourceExhausted error only if there's a server delay in the trailer.
	if errCode == codes.ResourceExhausted && (!hasServerDelay || serverDelay <= 0) {
		return 0, false
	}

	if hasServerDelay {
		delay = serverDelay
	}
	return delay, true
}

// ExtractRetryDelay extracts a server RetryInfo delay from err, walking wrapped
// errors (including multi-errors from errors.Join or multi-%w fmt.Errorf) so
// wrappers whose GRPCStatus omits details (such as *spanner.Error) still yield
// the underlying gRPC status details.
func ExtractRetryDelay(err error) (time.Duration, bool) {
	if err == nil {
		return 0, false
	}
	if d, ok, found := extractRetryDelayDFS(err); found {
		return d, ok
	}
	if s := status.Convert(err); s != nil {
		if d, ok, found := retryDelayFromStatus(s); found {
			return d, ok
		}
	}
	return 0, false
}

func retryDelayFromStatus(s *status.Status) (time.Duration, bool, bool) {
	for _, detail := range s.Details() {
		if retryInfo, ok := detail.(*errdetails.RetryInfo); ok {
			if !retryInfo.GetRetryDelay().IsValid() {
				return 0, false, true
			}
			return retryInfo.GetRetryDelay().AsDuration(), true, true
		}
	}
	return 0, false, false
}

func extractRetryDelayDFS(err error) (time.Duration, bool, bool) {
	if err == nil {
		return 0, false, false
	}
	if gs, ok := err.(interface{ GRPCStatus() *status.Status }); ok {
		if s := gs.GRPCStatus(); s != nil {
			if d, ok, found := retryDelayFromStatus(s); found {
				return d, ok, true
			}
		}
	}
	switch u := err.(type) {
	case interface{ Unwrap() error }:
		return extractRetryDelayDFS(u.Unwrap())
	case interface{ Unwrap() []error }:
		for _, sub := range u.Unwrap() {
			if d, ok, found := extractRetryDelayDFS(sub); found {
				return d, ok, true
			}
		}
	}
	return 0, false, false
}
