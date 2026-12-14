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
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"cloud.google.com/go/auth"
	"cloud.google.com/go/iam"
	"cloud.google.com/go/iam/apiv1/iampb"
	"cloud.google.com/go/internal/testutil"
	"cloud.google.com/go/storage/internal"
	gapic "cloud.google.com/go/storage/internal/apiv2"
	"cloud.google.com/go/storage/internal/apiv2/storagepb"
	"github.com/google/go-cmp/cmp"
	gax "github.com/googleapis/gax-go/v2"
	"github.com/googleapis/gax-go/v2/apierror"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/attribute"
	otcodes "go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/sdk/instrumentation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/oauth2"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/mem"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/stats"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestStorageTraceStartEndSpan(t *testing.T) {
	ctx := context.Background()
	te := testutil.NewOpenTelemetryTestExporter()
	t.Cleanup(func() {
		te.Unregister(ctx)
	})

	// TODO: Remove setting development env var upon launch.
	t.Setenv("GO_STORAGE_DEV_OTEL_TRACING", "true")

	spanName := "storage.TestTrace.TestStartEndSpan"
	ctx, span := startSpan(ctx, spanName)
	newAttrs := attribute.Int("fakeKey", 800)
	span.SetAttributes(newAttrs)
	endSpan(ctx, nil)

	spans := te.Spans()
	gotSpan := spans[0]
	if len(spans) != 1 {
		t.Errorf("expected one span, got %d", len(spans))
	}
	if got, want := gotSpan.Name, appendPackageName(spanName); got != want {
		t.Fatalf("got %s, want %s", got, want)
	}

	wantSpan := createWantSpanStub(spanName, getCommonAttributes())
	wantSpan.Attributes = append(wantSpan.Attributes, newAttrs)
	opts := []cmp.Option{
		cmp.Comparer(spanAttributesComparer),
	}
	if diff := testutil.Diff(gotSpan, wantSpan, opts...); diff != "" {
		t.Errorf("diff: -got, +want:\n%s\n", diff)
	}

	childCtx, _ := startSpan(ctx, uploadChunkSpanName)
	finishSpan(childCtx, nil)
	if got := childCtx.Value(apiMethodKey{}); got != spanName {
		t.Errorf("child startSpan apiMethodKey = %v, want %v", got, spanName)
	}
}
func TestStorageTraceStartSpanOption(t *testing.T) {
	ctx := context.Background()
	te := testutil.NewOpenTelemetryTestExporter()
	t.Cleanup(func() {
		te.Unregister(ctx)
	})

	// TODO: Remove setting development env var upon launch.
	t.Setenv("GO_STORAGE_DEV_OTEL_TRACING", "true")

	spanName := "storage.TestTrace.TestStartSpanOption"
	attrMap := make(map[string]interface{})
	attrMap["my_string"] = "my string"
	attrMap["my_bool"] = true
	attrMap["my_int"] = 123
	attrMap["my_int64"] = int64(456)
	attrMap["my_float"] = 0.9
	spanStartOpts := makeSpanStartOptAttrs(attrMap)

	ctx, _ = startSpan(ctx, spanName, spanStartOpts...)
	endSpan(ctx, nil)

	spans := te.Spans()
	gotSpan := spans[0]
	if len(spans) != 1 {
		t.Errorf("expected one span, got %d", len(spans))
	}
	if got, want := gotSpan.Name, appendPackageName(spanName); got != want {
		t.Fatalf("got %s, want %s", got, want)
	}

	wantSpan := createWantSpanStub(spanName, getCommonAttributes())
	wantSpan.Attributes = append(wantSpan.Attributes, otAttrs(attrMap)...)
	opts := []cmp.Option{
		cmp.Comparer(spanAttributesComparer),
	}
	if diff := testutil.Diff(gotSpan, wantSpan, opts...); diff != "" {
		t.Errorf("diff: -got, +want:\n%s\n", diff)
	}
}

func TestStorageTraceEndSpanRecordError(t *testing.T) {
	ctx := context.Background()
	te := testutil.NewOpenTelemetryTestExporter()
	t.Cleanup(func() {
		te.Unregister(ctx)
	})

	// TODO: Remove setting development env var upon launch.
	t.Setenv("GO_STORAGE_DEV_OTEL_TRACING", "true")

	spanName := "storage.TestTrace.TestRecordError"
	ctx, _ = startSpan(ctx, spanName)
	err := &googleapi.Error{Code: http.StatusBadRequest, Message: "INVALID ARGUMENT"}
	endSpan(ctx, err)

	spans := te.Spans()
	gotSpan := spans[0]
	if len(spans) != 1 {
		t.Errorf("expected one span, got %d", len(spans))
	}
	if got, want := gotSpan.Name, appendPackageName(spanName); got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
	if want := otcodes.Error; gotSpan.Status.Code != want {
		t.Errorf("got %v, want %v", gotSpan.Status.Code, want)
	}
}

func createWantSpanStub(spanName string, attrs []attribute.KeyValue) tracetest.SpanStub {
	return tracetest.SpanStub{
		Name:       appendPackageName(spanName),
		Attributes: attrs,
		InstrumentationScope: instrumentation.Scope{
			Name:    "cloud.google.com/go/storage",
			Version: internal.Version,
		},
	}
}

func spanAttributesComparer(a, b tracetest.SpanStub) bool {
	if a.Name != b.Name {
		return false
	}
	if len(a.Attributes) != len(b.Attributes) {
		return false
	}
	if a.InstrumentationScope != b.InstrumentationScope {
		return false
	}
	return true
}

// makeSpanStartOptAttrs makes a SpanStartOption and converts a generic map to OpenTelemetry attributes.
func makeSpanStartOptAttrs(attrMap map[string]interface{}) []trace.SpanStartOption {
	attrs := otAttrs(attrMap)
	return []trace.SpanStartOption{
		trace.WithAttributes(attrs...),
	}
}

// otAttrs converts a generic map to OpenTelemetry attributes.
func otAttrs(attrMap map[string]interface{}) []attribute.KeyValue {
	var attrs []attribute.KeyValue
	for k, v := range attrMap {
		var a attribute.KeyValue
		switch v := v.(type) {
		case string:
			a = attribute.Key(k).String(v)
		case bool:
			a = attribute.Key(k).Bool(v)
		case int:
			a = attribute.Key(k).Int(v)
		case int64:
			a = attribute.Key(k).Int64(v)
		default:
			a = attribute.Key(k).String(fmt.Sprintf("%#v", v))
		}
		attrs = append(attrs, a)
	}
	return attrs
}

func TestStartSpanWithBucket(t *testing.T) {
	ctx := context.Background()
	te := testutil.NewOpenTelemetryTestExporter()
	t.Cleanup(func() {
		te.Unregister(ctx)
	})

	t.Setenv("GO_STORAGE_DEV_OTEL_TRACING", "true")

	fetcher := &mockMetadataFetcher{
		fetchFunc: func(ctx context.Context, bucket string) (resource string, location string, err error) {
			return "projects/p1/buckets/" + bucket, "us-west1", nil
		},
	}

	tests := []struct {
		name         string
		bucket       string
		setupCache   func(*bucketMetadataCache)
		wantResource string
		wantLocation string
		verifyCache  bool
	}{
		{
			name:   "Cache Miss (Placeholder)",
			bucket: "bucket-miss",
			setupCache: func(c *bucketMetadataCache) {
				// empty cache
			},
			wantResource: storageResourceNamePrefix + "projects/_/buckets/bucket-miss",
			wantLocation: "global",
			verifyCache:  true,
		},
		{
			name:   "Cache Hit (Resolved)",
			bucket: "bucket-hit",
			setupCache: func(c *bucketMetadataCache) {
				c.put("bucket-hit", bucketMetadata{resource: "projects/p1/buckets/bucket-hit", location: "us-west1"})
			},
			wantResource: storageResourceNamePrefix + "projects/p1/buckets/bucket-hit",
			wantLocation: "us-west1",
			verifyCache:  false,
		},
	}

	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cache := newBucketMetadataCache(10, fetcher)
			tc.setupCache(cache)
			doneChan := make(chan struct{}, 1)
			if tc.verifyCache {
				cache.fetchDone = doneChan
			}
			client := &Client{bucketMetadataCache: cache}

			ctx1, _ := startSpanWithBucket(ctx, client, tc.bucket, "TestSpan")
			endSpan(ctx1, nil)

			spans := te.Spans()
			if len(spans) != i+1 {
				t.Fatalf("expected %d spans, got %d", i+1, len(spans))
			}
			gotSpan := spans[i]

			verifySpanAttributes(t, gotSpan, tc.wantResource, tc.wantLocation)

			if tc.verifyCache {
				// Wait for background fetch to complete and populate cache.
				select {
				case <-doneChan:
				case <-time.After(fetchBackgroundTimeout):
					t.Fatalf("timeout waiting for fetchBackground completion")
				}
				_, found := cache.get(tc.bucket)
				if !found {
					t.Fatalf("expected entry to be populated in cache")
				}
			}
		})
	}
}

func verifySpanAttributes(t *testing.T, span tracetest.SpanStub, wantResource, wantLocation string) {
	t.Helper()
	var gotResource, gotLocation string
	for _, attr := range span.Attributes {
		if attr.Key == "gcp.resource.destination.id" {
			gotResource = attr.Value.AsString()
		}
		if attr.Key == "gcp.resource.destination.location" {
			gotLocation = attr.Value.AsString()
		}
	}

	if gotResource != wantResource {
		t.Errorf("got resource %q, want %q", gotResource, wantResource)
	}

	if gotLocation != wantLocation {
		t.Errorf("got location %q, want %q", gotLocation, wantLocation)
	}
}

func TestEndSpanEviction(t *testing.T) {
	t.Setenv("GO_STORAGE_DEV_OTEL_TRACING", "true")

	bucketName := "evict-bucket"
	tests := []struct {
		name      string
		spanName  string
		err       error
		wantEvict bool
	}{
		{
			name:      "Evict on ErrBucketNotExist",
			spanName:  "Bucket.Attrs",
			err:       ErrBucketNotExist,
			wantEvict: true,
		},
		{
			name:      "Evict on googleapi.Error 404",
			spanName:  "Bucket.Attrs",
			err:       &googleapi.Error{Code: http.StatusNotFound},
			wantEvict: true,
		},
		{
			name:      "No Evict on 500",
			spanName:  "Bucket.Attrs",
			err:       &googleapi.Error{Code: http.StatusInternalServerError},
			wantEvict: false,
		},
		{
			name:      "No Evict on Object 404",
			spanName:  "Object.Attrs",
			err:       ErrObjectNotExist,
			wantEvict: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fetcher := &mockMetadataFetcher{}
			cache := newBucketMetadataCache(10, fetcher)
			client := &Client{bucketMetadataCache: cache}

			// Populate cache.
			cache.put(bucketName, bucketMetadata{resource: "res", location: "loc"})

			ctx, _ := startSpanWithBucket(context.Background(), client, bucketName, tc.spanName)
			endSpan(ctx, tc.err)

			_, found := cache.get(bucketName)
			if tc.wantEvict && found {
				t.Errorf("expected bucket to be evicted")
			}
			if !tc.wantEvict && !found {
				t.Errorf("expected bucket to remain in cache")
			}
		})
	}
}

func TestFinishSpanNoEviction(t *testing.T) {
	t.Setenv("GO_STORAGE_DEV_OTEL_TRACING", "true")

	bucketName := "evict-bucket"
	cache := newBucketMetadataCache(10, &mockMetadataFetcher{})
	client := &Client{bucketMetadataCache: cache}
	cache.put(bucketName, bucketMetadata{resource: "res", location: "loc"})

	ctx, _ := startSpanWithBucket(context.Background(), client, bucketName, "Bucket.Attrs")
	childCtx, _ := startSpan(ctx, "Auth.RefreshAccessToken")
	finishSpan(childCtx, ErrBucketNotExist)

	if _, found := cache.get(bucketName); !found {
		t.Errorf("finishSpan evicted the operation's bucket; want it to remain in cache")
	}
}

func TestErrorAttributes(t *testing.T) {
	grpcWithErrorInfo, err := status.New(codes.Unimplemented, "Appendable objects are not supported for this request.").WithDetails(&errdetails.ErrorInfo{
		Reason: "GRPC_APPENDABLE_OBJECT_NOT_SUPPORTED",
		Domain: "storage.googleapis.com",
	})
	if err != nil {
		t.Fatalf("WithDetails: %v", err)
	}
	httpWithErrorInfo := &googleapi.Error{
		Code:    http.StatusForbidden,
		Message: "Permission denied.",
		Body:    `{"error":{"code":403,"message":"Permission denied.","status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"SERVICE_DISABLED","domain":"googleapis.com"}]}}`,
	}

	grpcWithoutErrorInfo, err := status.New(codes.ResourceExhausted, "Rate limit exceeded.").WithDetails(&errdetails.RetryInfo{})
	if err != nil {
		t.Fatalf("WithDetails: %v", err)
	}
	// The generated JSON client returns a googleapi.Error wrapping an APIError.
	generatedHTTPErr := &googleapi.Error{
		Code:    http.StatusForbidden,
		Message: "Permission denied.",
		Body:    `{"error":{"code":403,"message":"Permission denied.","status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"SERVICE_DISABLED","domain":"storage.googleapis.com"}]}}`,
	}
	apiErr, ok := apierror.ParseError(generatedHTTPErr, false)
	if !ok {
		t.Fatal("apierror.ParseError failed")
	}
	generatedHTTPErr.Wrap(apiErr)

	tests := []struct {
		name       string
		err        error
		wantType   string // "" means the attribute must not be set.
		wantDomain string // "" means the attribute must not be set.
	}{
		{
			name:     "HTTP not found",
			err:      fmt.Errorf("%w: %w", ErrBucketNotExist, &googleapi.Error{Code: http.StatusNotFound, Message: "The specified bucket does not exist."}),
			wantType: "NOT_FOUND",
		},
		{
			name:     "HTTP precondition failed",
			err:      &googleapi.Error{Code: http.StatusPreconditionFailed, Message: "At least one of the pre-conditions you specified did not hold."},
			wantType: "FAILED_PRECONDITION",
		},
		{
			name: "HTTP XML error",
			err: &googleapi.Error{
				Code: http.StatusRequestedRangeNotSatisfiable,
				Body: "<?xml version='1.0' encoding='UTF-8'?><Error><Code>InvalidRange</Code><Message>The requested range cannot be satisfied.</Message></Error>",
			},
			wantType: "OUT_OF_RANGE",
		},
		{
			name:       "HTTP error with ErrorInfo",
			err:        httpWithErrorInfo,
			wantType:   "PERMISSION_DENIED",
			wantDomain: "googleapis.com",
		},
		{
			name:     "gRPC not found",
			err:      fmt.Errorf("%w: %w", ErrObjectNotExist, status.Error(codes.NotFound, "No such object: bucket/obj")),
			wantType: "NOT_FOUND",
		},
		{
			name:       "gRPC error with ErrorInfo",
			err:        grpcWithErrorInfo.Err(),
			wantType:   "UNIMPLEMENTED",
			wantDomain: "storage.googleapis.com",
		},
		{
			name:       "wrapped gRPC error with ErrorInfo",
			err:        fmt.Errorf("storage: write failed: %w", grpcWithErrorInfo.Err()),
			wantType:   "UNIMPLEMENTED",
			wantDomain: "storage.googleapis.com",
		},
		{
			name:     "context canceled",
			err:      context.Canceled,
			wantType: "CANCELLED",
		},
		{
			name:     "deadline exceeded",
			err:      context.DeadlineExceeded,
			wantType: "TIMEOUT",
		},
		{
			name:     "client-side error",
			err:      errors.New("storage: bucket name is empty"),
			wantType: "UNKNOWN",
		},
		{
			name:       "HTTP error with ErrorInfo from the generated client",
			err:        generatedHTTPErr,
			wantType:   "PERMISSION_DENIED",
			wantDomain: "storage.googleapis.com",
		},
		{
			name:       "wrapped HTTP error with ErrorInfo from the generated client",
			err:        fmt.Errorf("%w: %w", ErrBucketNotExist, generatedHTTPErr),
			wantType:   "NOT_FOUND",
			wantDomain: "storage.googleapis.com",
		},
		{
			name:     "bare ErrObjectNotExist",
			err:      ErrObjectNotExist,
			wantType: "NOT_FOUND",
		},
		{
			name:     "bare ErrBucketNotExist",
			err:      ErrBucketNotExist,
			wantType: "NOT_FOUND",
		},
		{
			name:     "gRPC not found with key in object name",
			err:      fmt.Errorf("%w: %w", ErrObjectNotExist, status.Error(codes.NotFound, "No such object: bucket/my-key")),
			wantType: "NOT_FOUND",
		},
		{
			name:     "gRPC not found with timeout in object name",
			err:      status.Error(codes.NotFound, "No such object: bucket/timeout.log"),
			wantType: "NOT_FOUND",
		},
		{
			name:     "HTTP not found with eof in object name",
			err:      &googleapi.Error{Code: http.StatusNotFound, Message: "No such object: bucket/geofence.json"},
			wantType: "NOT_FOUND",
		},
		{
			name:     "gRPC invalid page token",
			err:      status.Error(codes.InvalidArgument, "Invalid page token."),
			wantType: "INVALID_ARGUMENT",
		},
		{
			name:     "gRPC unavailable with network error message",
			err:      status.Error(codes.Unavailable, "connection error: dial tcp: connection refused"),
			wantType: "CONNECTION_ERROR",
		},
		{
			name:     "gRPC unavailable from the service",
			err:      status.Error(codes.Unavailable, "The service is currently unavailable."),
			wantType: "UNAVAILABLE",
		},
		{
			name:     "googleapi.Error without an HTTP code",
			err:      &googleapi.Error{Message: "something went wrong"},
			wantType: "UNKNOWN",
		},
		{
			name:     "wrapped deadline exceeded",
			err:      fmt.Errorf("storage: read failed: %w", context.DeadlineExceeded),
			wantType: "TIMEOUT",
		},
		{
			name:     "gRPC deadline exceeded from the service",
			err:      status.Error(codes.DeadlineExceeded, "Deadline exceeded."),
			wantType: "DEADLINE_EXCEEDED",
		},
		{
			name:     "gRPC client-side deadline",
			err:      status.Error(codes.DeadlineExceeded, "context deadline exceeded"),
			wantType: "TIMEOUT",
		},
		{
			name:     "gRPC error with details but no ErrorInfo",
			err:      grpcWithoutErrorInfo.Err(),
			wantType: "RESOURCE_EXHAUSTED",
		},
		{
			name:     "gRPC crc32c mismatch on upload",
			err:      status.Error(codes.InvalidArgument, "Object crc32c mismatch: server computed 1234, client provided 5678."),
			wantType: "CHECKSUM_MISMATCH",
		},
		{
			name:     "HTTP crc32c mismatch on upload",
			err:      &googleapi.Error{Code: http.StatusBadRequest, Message: `Provided CRC32C "AAAAAA==" doesn't match calculated CRC32C "BBBBBB==".`},
			wantType: "CHECKSUM_MISMATCH",
		},
		{
			name:     "CRC mismatch on read",
			err:      fmt.Errorf("%w: bad CRC on read: got %d, want %d", errChecksumMismatch, 1, 2),
			wantType: "CHECKSUM_MISMATCH",
		},
		{
			name:     "wrapped CRC mismatch on read",
			err:      fmt.Errorf("storage: read failed: %w", fmt.Errorf("%w: bad CRC on chunk read: got %d, want %d", errChecksumMismatch, 1, 2)),
			wantType: "CHECKSUM_MISMATCH",
		},
		{
			name:     "invalid argument mentioning crc32c is not a checksum mismatch",
			err:      status.Error(codes.InvalidArgument, "crc32c must be set when finishing a write."),
			wantType: "INVALID_ARGUMENT",
		},
		{
			name:     "wrapped io.EOF sets no attributes",
			err:      fmt.Errorf("storage: read: %w", io.EOF),
			wantType: "",
		},
		{
			name:     "nil error sets no attributes",
			err:      nil,
			wantType: "",
		},
		{
			name:     "io.EOF does not set error.type",
			err:      io.EOF,
			wantType: "",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := map[attribute.Key]string{}
			for _, kv := range errorAttributes(tc.err) {
				got[kv.Key] = kv.Value.AsString()
			}
			want := map[attribute.Key]string{}
			if tc.wantType != "" {
				want["error.type"] = tc.wantType
			}
			if tc.wantDomain != "" {
				want["gcp.errors.domain"] = tc.wantDomain
			}
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("errorAttributes(%v) mismatch (-want +got):\n%s", tc.err, diff)
			}
		})
	}
}

func TestStorageTraceEndSpanErrorAttributes(t *testing.T) {
	ctx := context.Background()
	grpcWithErrorInfo, err := status.New(codes.PermissionDenied, "Permission denied.").WithDetails(&errdetails.ErrorInfo{
		Reason: "SERVICE_DISABLED",
		Domain: "storage.googleapis.com",
	})
	if err != nil {
		t.Fatalf("WithDetails: %v", err)
	}

	tests := []struct {
		name      string
		otelOn    bool
		err       error
		wantAttrs map[attribute.Key]string
	}{
		{
			name:      "error sets error.type and gcp.errors.domain",
			otelOn:    true,
			err:       grpcWithErrorInfo.Err(),
			wantAttrs: map[attribute.Key]string{"error.type": "PERMISSION_DENIED", "gcp.errors.domain": "storage.googleapis.com"},
		},
		{
			name:      "gRPC not found error sets error.type",
			otelOn:    true,
			err:       status.Error(codes.NotFound, "No such object: bucket/obj"),
			wantAttrs: map[attribute.Key]string{"error.type": "NOT_FOUND"},
		},
		{
			name:      "HTTP not found error sets error.type",
			otelOn:    true,
			err:       fmt.Errorf("%w: %w", ErrBucketNotExist, &googleapi.Error{Code: http.StatusNotFound, Message: "The specified bucket does not exist."}),
			wantAttrs: map[attribute.Key]string{"error.type": "NOT_FOUND"},
		},
		{
			name:      "nil error sets no error attributes",
			otelOn:    true,
			err:       nil,
			wantAttrs: map[attribute.Key]string{},
		},
		{
			// The legacy internalTrace path still ends a span through the
			// global provider; it must not get the new attributes.
			name:      "legacy internalTrace path unchanged",
			otelOn:    false,
			err:       grpcWithErrorInfo.Err(),
			wantAttrs: map[attribute.Key]string{},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.otelOn {
				t.Setenv("GO_STORAGE_DEV_OTEL_TRACING", "true")
			} else {
				t.Setenv("GO_STORAGE_DEV_OTEL_TRACING", "false")
			}
			te := testutil.NewOpenTelemetryTestExporter()
			t.Cleanup(func() {
				te.Unregister(ctx)
			})

			spanCtx, _ := startSpan(ctx, "Object.Attrs")
			endSpan(spanCtx, tc.err)

			spans := te.Spans()
			if len(spans) != 1 {
				t.Fatalf("expected 1 span, got %d", len(spans))
			}
			got := map[attribute.Key]string{}
			for _, kv := range spans[0].Attributes {
				if kv.Key == "error.type" || kv.Key == "gcp.errors.domain" {
					got[kv.Key] = kv.Value.AsString()
				}
			}
			if diff := cmp.Diff(tc.wantAttrs, got); diff != "" {
				t.Errorf("error attributes mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// storageURIAttr returns the gcp.storage.uri value on the span named spanName,
// and whether it was set.
func storageURIAttr(t *testing.T, spans tracetest.SpanStubs, spanName string) (string, bool) {
	t.Helper()
	for _, s := range spans {
		if s.Name != appendPackageName(spanName) {
			continue
		}
		for _, a := range s.Attributes {
			if a.Key == storageURIAttrKey {
				return a.Value.AsString(), true
			}
		}
		return "", false
	}
	t.Fatalf("span %q not found", spanName)
	return "", false
}

func TestStorageURIAttribute(t *testing.T) {
	const (
		bucket    = "my-bucket"
		object    = "dir/my object.txt"
		dstBucket = "dst-bucket"
		dstObject = "dst/object.txt"
	)
	wantObjURI := "gs://" + bucket + "/" + object
	wantDstURI := "gs://" + dstBucket + "/" + dstObject
	wantBucketURI := "gs://" + bucket + "/"

	tests := []struct {
		name     string // Test name; defaults to spanName.
		spanName string
		op       func(ctx context.Context, c *Client)
		wantURI  string
	}{
		// Object-scoped operations.
		{
			spanName: "Object.Attrs",
			op:       func(ctx context.Context, c *Client) { c.Bucket(bucket).Object(object).Attrs(ctx) },
			wantURI:  wantObjURI,
		},
		{
			spanName: "Object.Update",
			op: func(ctx context.Context, c *Client) {
				c.Bucket(bucket).Object(object).Update(ctx, ObjectAttrsToUpdate{ContentType: "text/plain"})
			},
			wantURI: wantObjURI,
		},
		{
			spanName: "Object.Delete",
			op:       func(ctx context.Context, c *Client) { c.Bucket(bucket).Object(object).Delete(ctx) },
			wantURI:  wantObjURI,
		},
		{
			spanName: "Object.Reader",
			op:       func(ctx context.Context, c *Client) { c.Bucket(bucket).Object(object).NewReader(ctx) },
			wantURI:  wantObjURI,
		},
		{
			spanName: "Object.Writer",
			op: func(ctx context.Context, c *Client) {
				w := c.Bucket(bucket).Object(object).NewWriter(ctx)
				w.Write([]byte("data"))
				w.Close()
			},
			wantURI: wantObjURI,
		},
		{
			spanName: "Object.MultiRangeDownloader",
			op:       func(ctx context.Context, c *Client) { c.Bucket(bucket).Object(object).NewMultiRangeDownloader(ctx) },
			wantURI:  wantObjURI,
		},
		{
			spanName: "Object.WriterFromAppendableObject",
			op: func(ctx context.Context, c *Client) {
				c.Bucket(bucket).Object(object).Generation(1).NewWriterFromAppendableObject(ctx, nil)
			},
			wantURI: wantObjURI,
		},
		{
			name:     "Copier.Run uses destination",
			spanName: "Copier.Run",
			op: func(ctx context.Context, c *Client) {
				c.Bucket(dstBucket).Object(dstObject).CopierFrom(c.Bucket(bucket).Object(object)).Run(ctx)
			},
			wantURI: wantDstURI,
		},
		{
			name:     "Composer.Run uses destination",
			spanName: "Composer.Run",
			op: func(ctx context.Context, c *Client) {
				c.Bucket(dstBucket).Object(dstObject).ComposerFrom(c.Bucket(dstBucket).Object("src1")).Run(ctx)
			},
			wantURI: wantDstURI,
		},
		{
			name:     "object ACL.List",
			spanName: "ACL.List",
			op:       func(ctx context.Context, c *Client) { c.Bucket(bucket).Object(object).ACL().List(ctx) },
			wantURI:  wantObjURI,
		},
		{
			name:     "object ACL.Set",
			spanName: "ACL.Set",
			op: func(ctx context.Context, c *Client) {
				c.Bucket(bucket).Object(object).ACL().Set(ctx, AllUsers, RoleReader)
			},
			wantURI: wantObjURI,
		},
		{
			name:     "object ACL.Delete",
			spanName: "ACL.Delete",
			op:       func(ctx context.Context, c *Client) { c.Bucket(bucket).Object(object).ACL().Delete(ctx, AllUsers) },
			wantURI:  wantObjURI,
		},
		// Bucket-scoped operations.
		{
			name:     "bucket ACL.List",
			spanName: "ACL.List",
			op:       func(ctx context.Context, c *Client) { c.Bucket(bucket).ACL().List(ctx) },
			wantURI:  wantBucketURI,
		},
		{
			spanName: "Bucket.Create",
			op:       func(ctx context.Context, c *Client) { c.Bucket(bucket).Create(ctx, "my-project", nil) },
			wantURI:  wantBucketURI,
		},
		{
			spanName: "Bucket.Delete",
			op:       func(ctx context.Context, c *Client) { c.Bucket(bucket).Delete(ctx) },
			wantURI:  wantBucketURI,
		},
		{
			spanName: "Bucket.Attrs",
			op:       func(ctx context.Context, c *Client) { c.Bucket(bucket).Attrs(ctx) },
			wantURI:  wantBucketURI,
		},
		{
			spanName: "Bucket.Update",
			op: func(ctx context.Context, c *Client) {
				c.Bucket(bucket).Update(ctx, BucketAttrsToUpdate{StorageClass: "STANDARD"})
			},
			wantURI: wantBucketURI,
		},
		{
			spanName: "Bucket.AddNotification",
			op: func(ctx context.Context, c *Client) {
				c.Bucket(bucket).AddNotification(ctx, &Notification{TopicProjectID: "p", TopicID: "t"})
			},
			wantURI: wantBucketURI,
		},
		{
			spanName: "Bucket.Notifications",
			op:       func(ctx context.Context, c *Client) { c.Bucket(bucket).Notifications(ctx) },
			wantURI:  wantBucketURI,
		},
		{
			spanName: "Bucket.DeleteNotification",
			op:       func(ctx context.Context, c *Client) { c.Bucket(bucket).DeleteNotification(ctx, "n") },
			wantURI:  wantBucketURI,
		},
		{
			spanName: "storage.IAM.Get",
			op:       func(ctx context.Context, c *Client) { c.Bucket(bucket).IAM().Policy(ctx) },
			wantURI:  wantBucketURI,
		},
		{
			spanName: "storage.IAM.Set",
			op: func(ctx context.Context, c *Client) {
				c.Bucket(bucket).IAM().SetPolicy(ctx, &iam.Policy{InternalProto: &iampb.Policy{}})
			},
			wantURI: wantBucketURI,
		},
		{
			spanName: "storage.IAM.Test",
			op: func(ctx context.Context, c *Client) {
				c.Bucket(bucket).IAM().TestPermissions(ctx, []string{"storage.buckets.get"})
			},
			wantURI: wantBucketURI,
		},
		{
			spanName: "httpStorageClient.ObjectsListCall",
			op:       func(ctx context.Context, c *Client) { c.Bucket(bucket).Objects(ctx, nil).Next() },
			wantURI:  wantBucketURI,
		},
		{
			spanName: "grpcStorageClient.ObjectsListCall",
			op: func(ctx context.Context, _ *Client) {
				gc, err := NewGRPCClient(ctx,
					option.WithEndpoint("localhost:1"),
					option.WithoutAuthentication(),
					option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())),
				)
				if err != nil {
					t.Fatalf("NewGRPCClient: %v", err)
				}
				defer gc.Close()
				gc.Bucket(bucket).Retryer(WithPolicy(RetryNever)).Objects(ctx, nil).Next()
			},
			wantURI: wantBucketURI,
		},
		{
			name:     "empty bucket omits attribute",
			spanName: "Bucket.Attrs",
			op:       func(ctx context.Context, c *Client) { c.Bucket("").Attrs(ctx) },
			wantURI:  "",
		},
	}

	for _, tc := range tests {
		name := tc.name
		if name == "" {
			name = tc.spanName
		}
		t.Run(name, func(t *testing.T) {
			t.Setenv(storageOtelTracingDevVar, "true")
			// Disable the bucket metadata cache so no background fetch runs.
			t.Setenv(storageBucketMetadataDisabledVar, "true")
			ctx := context.Background()
			te := testutil.NewOpenTelemetryTestExporter()
			t.Cleanup(func() { te.Unregister(ctx) })

			tc.op(ctx, mockClient(t, &mockTransport{}))

			got, ok := storageURIAttr(t, te.Spans(), tc.spanName)
			if tc.wantURI == "" {
				if ok {
					t.Errorf("%s = %q, want it absent when bucket is empty", storageURIAttrKey, got)
				}
				return
			}
			if !ok {
				t.Fatalf("%s not found on span %q", storageURIAttrKey, tc.spanName)
			}
			if got != tc.wantURI {
				t.Errorf("%s = %q, want %q", storageURIAttrKey, got, tc.wantURI)
			}
		})
	}
}

// retryAttemptNumber returns the value of gcp.client.retry.attempt_number in
// attrs and whether it is present.
func retryAttemptNumber(attrs []attribute.KeyValue) (int64, bool) {
	for _, a := range attrs {
		if a.Key == retryAttemptNumberAttr {
			return a.Value.AsInt64(), true
		}
	}
	return 0, false
}

func TestAttemptStatsHandlerTagRPC(t *testing.T) {
	t.Setenv(storageOtelTracingDevVar, "true")
	for _, tc := range []struct {
		name string
		// start returns the ctx handed to TagRPC, mimicking the ctx the
		// transport's stats handler produces, and ends any spans it started.
		start func(ctx context.Context) (tagCtx context.Context, end func())
		// wantAttempts maps span names to the attempt number they must carry.
		// Spans not listed must not carry one.
		wantAttempts map[string]int64
	}{
		{
			name: "attempt span under operation span",
			start: func(ctx context.Context) (context.Context, func()) {
				opCtx, opSpan := tracer().Start(ctx, "op")
				attemptCtx, attemptSpan := tracer().Start(withRetryAttempt(opCtx, 2), "attempt")
				return attemptCtx, func() { attemptSpan.End(); opSpan.End() }
			},
			wantAttempts: map[string]int64{"attempt": 2},
		},
		{
			name: "attempt span without operation span",
			start: func(ctx context.Context) (context.Context, func()) {
				attemptCtx, attemptSpan := tracer().Start(withRetryAttempt(ctx, 1), "attempt")
				return attemptCtx, func() { attemptSpan.End() }
			},
			wantAttempts: map[string]int64{"attempt": 1},
		},
		{
			name: "no attempt in context",
			start: func(ctx context.Context) (context.Context, func()) {
				opCtx, opSpan := tracer().Start(ctx, "op")
				attemptCtx, attemptSpan := tracer().Start(opCtx, "attempt")
				return attemptCtx, func() { attemptSpan.End(); opSpan.End() }
			},
		},
		{
			// With no transport span the span in ctx is the operation span,
			// which must be left alone.
			name: "no attempt span",
			start: func(ctx context.Context) (context.Context, func()) {
				opCtx, opSpan := tracer().Start(ctx, "op")
				return withRetryAttempt(opCtx, 2), func() { opSpan.End() }
			},
		},
		{
			name: "no span at all",
			start: func(ctx context.Context) (context.Context, func()) {
				return withRetryAttempt(ctx, 2), func() {}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			te := testutil.NewOpenTelemetryTestExporter()
			t.Cleanup(func() {
				te.Unregister(ctx)
			})

			tagCtx, end := tc.start(ctx)
			attemptStatsHandler{}.TagRPC(tagCtx, &stats.RPCTagInfo{})
			end()

			// Left nil when no span carries the attribute so that it compares
			// equal to an unset wantAttempts.
			var gotAttempts map[string]int64
			for _, s := range te.Spans() {
				if n, ok := retryAttemptNumber(s.Attributes); ok {
					if gotAttempts == nil {
						gotAttempts = map[string]int64{}
					}
					gotAttempts[s.Name] = n
				}
			}
			if diff := cmp.Diff(tc.wantAttempts, gotAttempts); diff != "" {
				t.Errorf("attempt numbers mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestStorageURIAttributeDevTracingDisabled(t *testing.T) {
	t.Setenv(storageOtelTracingDevVar, "false")
	t.Setenv(storageBucketMetadataDisabledVar, "true")
	ctx := context.Background()
	te := testutil.NewOpenTelemetryTestExporter()
	t.Cleanup(func() { te.Unregister(ctx) })

	mockClient(t, &mockTransport{}).Bucket("b").Object("o").Attrs(ctx)

	if got, ok := storageURIAttr(t, te.Spans(), "Object.Attrs"); ok {
		t.Errorf("%s = %q, want it absent when dev tracing is disabled", storageURIAttrKey, got)
	}
}

// startFakeStorageServer starts an in-process gRPC server for srv, points
// STORAGE_EMULATOR_HOST_GRPC at it for the duration of t, and returns the
// listener address.
func startFakeStorageServer(t *testing.T, srv storagepb.StorageServer) string {
	t.Helper()
	lis, err := net.Listen("tcp", "localhost:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	grpcSrv := grpc.NewServer()
	storagepb.RegisterStorageServer(grpcSrv, srv)
	go grpcSrv.Serve(lis)
	t.Cleanup(grpcSrv.Stop)
	addr := lis.Addr().String()
	t.Setenv("STORAGE_EMULATOR_HOST_GRPC", addr)
	return addr
}

// retryAttemptTestServer is a fake storage server whose GetBucket and
// BidiReadObject fail with UNAVAILABLE for the first failures calls and
// succeed afterwards.
type retryAttemptTestServer struct {
	storagepb.UnimplementedStorageServer
	mu       sync.Mutex
	failures int
	calls    int
}

func (s *retryAttemptTestServer) nextShouldFail() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	return s.calls <= s.failures
}

func (s *retryAttemptTestServer) GetBucket(_ context.Context, req *storagepb.GetBucketRequest) (*storagepb.Bucket, error) {
	if s.nextShouldFail() {
		return nil, status.Error(codes.Unavailable, "retry me")
	}
	return &storagepb.Bucket{Name: req.GetName()}, nil
}

func (s *retryAttemptTestServer) BidiReadObject(stream storagepb.Storage_BidiReadObjectServer) error {
	req, err := stream.Recv()
	if err != nil {
		return err
	}
	if s.nextShouldFail() {
		return status.Error(codes.Unavailable, "retry me")
	}
	// Answer each request with the ranges it asks for; the first response also
	// carries the object metadata.
	resp := &storagepb.BidiReadObjectResponse{Metadata: &storagepb.Object{Size: 100}}
	for {
		for _, r := range req.GetReadRanges() {
			resp.ObjectDataRanges = append(resp.ObjectDataRanges, &storagepb.ObjectRangeData{
				ChecksummedData: &storagepb.ChecksummedData{Content: make([]byte, r.GetReadLength())},
				ReadRange:       r,
				RangeEnd:        true,
			})
		}
		if resp.Metadata != nil || len(resp.ObjectDataRanges) > 0 {
			if err := stream.Send(resp); err != nil {
				return err
			}
		}
		resp = &storagepb.BidiReadObjectResponse{}
		if req, err = stream.Recv(); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return err
		}
	}
}

// ReadObject returns the requested range of a 100-byte object in two
// responses, the first of which also carries the object metadata.
func (s *retryAttemptTestServer) ReadObject(req *storagepb.ReadObjectRequest, stream storagepb.Storage_ReadObjectServer) error {
	if s.nextShouldFail() {
		return status.Error(codes.Unavailable, "retry me")
	}
	const size = 100
	n := req.GetReadLimit()
	if n <= 0 {
		n = size - req.GetReadOffset()
	}
	// Like GCS, send a CRC32C with each chunk of data.
	chunk := func(n int64) *storagepb.ChecksummedData {
		data := make([]byte, n)
		crc := crc32.Checksum(data, crc32cTable)
		return &storagepb.ChecksummedData{Content: data, Crc32C: &crc}
	}
	half := n / 2
	if err := stream.Send(&storagepb.ReadObjectResponse{
		ChecksummedData: chunk(half),
		ContentRange:    &storagepb.ContentRange{Start: req.GetReadOffset(), End: req.GetReadOffset() + n, CompleteLength: size},
		Metadata:        &storagepb.Object{Bucket: "projects/_/buckets/bucket", Name: "object", Size: size, Generation: 1},
	}); err != nil {
		return err
	}
	return stream.Send(&storagepb.ReadObjectResponse{ChecksummedData: chunk(n - half)})
}

// StartResumableWrite starts a resumable upload.
func (s *retryAttemptTestServer) StartResumableWrite(context.Context, *storagepb.StartResumableWriteRequest) (*storagepb.StartResumableWriteResponse, error) {
	return &storagepb.StartResumableWriteResponse{UploadId: "upload"}, nil
}

// ListObjects returns an empty list of objects.
func (s *retryAttemptTestServer) ListObjects(context.Context, *storagepb.ListObjectsRequest) (*storagepb.ListObjectsResponse, error) {
	return &storagepb.ListObjectsResponse{}, nil
}

// BidiWriteObject receives messages, acknowledging flushes, until the write is
// finished and returns the resulting object.
func (s *retryAttemptTestServer) BidiWriteObject(stream storagepb.Storage_BidiWriteObjectServer) error {
	var size int64
	for {
		req, err := stream.Recv()
		if err != nil {
			return err
		}
		size = req.GetWriteOffset() + int64(len(req.GetChecksummedData().GetContent()))
		if req.GetFinishWrite() {
			break
		}
		if req.GetFlush() {
			if err := stream.Send(&storagepb.BidiWriteObjectResponse{
				WriteStatus: &storagepb.BidiWriteObjectResponse_PersistedSize{PersistedSize: size},
			}); err != nil {
				return err
			}
		}
	}
	return stream.Send(&storagepb.BidiWriteObjectResponse{
		WriteStatus: &storagepb.BidiWriteObjectResponse_Resource{
			Resource: &storagepb.Object{Bucket: "projects/_/buckets/bucket", Name: "object", Size: size},
		},
	})
}

// payloadAttrs returns the (offset, size) payload attributes in attrs, with
// -1 for an absent attribute.
func payloadAttrs(attrs []attribute.KeyValue) [2]int64 {
	got := [2]int64{-1, -1}
	for _, a := range attrs {
		switch a.Key {
		case payloadOffsetAttr:
			got[0] = a.Value.AsInt64()
		case payloadSizeBytesAttr:
			got[1] = a.Value.AsInt64()
		}
	}
	return got
}

func TestGRPCRetryAttemptNumberTracing(t *testing.T) {
	const (
		getBucketSpan      = "google.storage.v2.Storage/GetBucket"
		bidiReadObjectSpan = "google.storage.v2.Storage/BidiReadObject"
	)

	getBucketCall := func(t *testing.T, ctx context.Context, client *Client) {
		t.Helper()
		if _, err := client.Bucket("bucket").Attrs(ctx); err != nil {
			t.Fatalf("Bucket.Attrs: %v", err)
		}
	}
	mrdCall := func(t *testing.T, ctx context.Context, client *Client) {
		t.Helper()
		mrd, err := client.Bucket("bucket").Object("object").NewMultiRangeDownloader(ctx)
		if err != nil {
			t.Fatalf("NewMultiRangeDownloader: %v", err)
		}
		if err := mrd.Close(); err != nil {
			t.Fatalf("mrd.Close: %v", err)
		}
	}

	for _, tc := range []struct {
		name        string
		devTracing  bool
		failures    int
		opSpan      string
		attemptSpan string
		call        func(t *testing.T, ctx context.Context, client *Client)
		// wantAttempts are the attempt numbers expected on the attempt spans,
		// in order. nil means the spans carry none.
		wantAttempts []int64
	}{
		{
			name:         "single attempt",
			devTracing:   true,
			opSpan:       "Bucket.Attrs",
			attemptSpan:  getBucketSpan,
			call:         getBucketCall,
			wantAttempts: []int64{1},
		},
		{
			name:         "retried",
			devTracing:   true,
			failures:     2,
			opSpan:       "Bucket.Attrs",
			attemptSpan:  getBucketSpan,
			call:         getBucketCall,
			wantAttempts: []int64{1, 2, 3},
		},
		{
			name:         "retried MRD BidiReadObject",
			devTracing:   true,
			failures:     2,
			opSpan:       "Object.MultiRangeDownloader",
			attemptSpan:  bidiReadObjectSpan,
			call:         mrdCall,
			wantAttempts: []int64{1, 2, 3},
		},
		{
			name:        "dev tracing disabled",
			failures:    1,
			opSpan:      "Bucket.Attrs",
			attemptSpan: getBucketSpan,
			call:        getBucketCall,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			te := testutil.NewOpenTelemetryTestExporter()
			t.Cleanup(func() {
				te.Unregister(ctx)
			})
			t.Setenv("GO_STORAGE_DEV_OTEL_TRACING", strconv.FormatBool(tc.devTracing))
			// The background bucket metadata fetch would issue an extra,
			// untraced GetBucket that also consumes the server's failures.
			t.Setenv("GO_OTEL_BUCKETMETADATA_DISABLED", "true")

			startFakeStorageServer(t, &retryAttemptTestServer{failures: tc.failures})

			client, err := NewGRPCClient(ctx, WithGRPCBidiReads())
			if err != nil {
				t.Fatalf("NewGRPCClient: %v", err)
			}
			t.Cleanup(func() { client.Close() })
			client.SetRetry(WithBackoff(gax.Backoff{Initial: time.Millisecond, Max: time.Millisecond}))

			tc.call(t, ctx, client)

			spans := te.Spans()
			var opSpan *tracetest.SpanStub
			for i := range spans {
				if spans[i].Name == appendPackageName(tc.opSpan) {
					if opSpan != nil {
						t.Fatalf("got more than one %s span", tc.opSpan)
					}
					opSpan = &spans[i]
				}
			}
			if opSpan == nil {
				t.Fatalf("%s span not found", tc.opSpan)
			}

			var gotAttempts []int64
			attemptSpans := 0
			for _, s := range spans {
				if s.Name != tc.attemptSpan {
					continue
				}
				attemptSpans++
				if got, want := s.Parent.SpanID(), opSpan.SpanContext.SpanID(); got != want {
					t.Errorf("%s span parent ID = %v, want %v", tc.attemptSpan, got, want)
				}
				if n, ok := retryAttemptNumber(s.Attributes); ok {
					gotAttempts = append(gotAttempts, n)
				}
			}
			if want := tc.failures + 1; attemptSpans != want {
				t.Errorf("got %d %s spans, want %d", attemptSpans, tc.attemptSpan, want)
			}
			if diff := cmp.Diff(tc.wantAttempts, gotAttempts); diff != "" {
				t.Errorf("attempt numbers on %s spans mismatch (-want +got):\n%s", tc.attemptSpan, diff)
			}
		})
	}
}

func TestRecordRetryBackoffNoParentSpan(t *testing.T) {
	ctx := context.Background()
	te := testutil.NewOpenTelemetryTestExporter()
	t.Cleanup(func() {
		te.Unregister(ctx)
	})
	t.Setenv(storageOtelTracingDevVar, "true")

	recordRetryBackoff(ctx, time.Now())

	if got := len(te.Spans()); got != 0 {
		t.Errorf("recordRetryBackoff() without a parent span exported %d spans, want 0", got)
	}
}

func TestRunRetryBackoffTracing(t *testing.T) {
	fastBackoff := &gax.Backoff{Initial: time.Millisecond, Max: time.Millisecond}
	maxAttempts := 2
	retryableErr := &googleapi.Error{Code: http.StatusServiceUnavailable}
	nonRetryableErr := &googleapi.Error{Code: http.StatusBadRequest}

	for _, tc := range []struct {
		name  string
		retry *retryConfig
		// errs[i] is returned by attempt i+1. Later attempts succeed.
		errs []error
		// timeout, if set, is applied to the context passed to run.
		timeout time.Duration
		wantErr bool
		// wantBackoffs is the number of RetryBackoff spans expected.
		wantBackoffs int
	}{
		{
			name:  "success on first attempt",
			retry: &retryConfig{backoff: fastBackoff},
		},
		{
			name:         "one retry",
			retry:        &retryConfig{backoff: fastBackoff},
			errs:         []error{retryableErr},
			wantBackoffs: 1,
		},
		{
			name:         "two retries",
			retry:        &retryConfig{backoff: fastBackoff},
			errs:         []error{retryableErr, retryableErr},
			wantBackoffs: 2,
		},
		{
			name:    "non-retryable error",
			retry:   &retryConfig{backoff: fastBackoff},
			errs:    []error{nonRetryableErr},
			wantErr: true,
		},
		{
			name:         "max attempts reached",
			retry:        &retryConfig{backoff: fastBackoff, maxAttempts: &maxAttempts},
			errs:         []error{retryableErr, retryableErr},
			wantErr:      true,
			wantBackoffs: 1,
		},
		{
			name: "context done during backoff",
			// gax picks a random pause in [1ns, Initial], so a huge Initial makes
			// a pause shorter than the timeout practically impossible.
			retry:        &retryConfig{backoff: &gax.Backoff{Initial: 1000 * time.Hour, Max: 1000 * time.Hour}},
			errs:         []error{retryableErr},
			timeout:      50 * time.Millisecond,
			wantErr:      true,
			wantBackoffs: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			te := testutil.NewOpenTelemetryTestExporter()
			t.Cleanup(func() {
				te.Unregister(ctx)
			})
			t.Setenv(storageOtelTracingDevVar, "true")

			spanCtx, _ := startSpan(ctx, "Bucket.Attrs")
			runCtx := spanCtx
			if tc.timeout > 0 {
				var cancel context.CancelFunc
				runCtx, cancel = context.WithTimeout(spanCtx, tc.timeout)
				defer cancel()
			}
			attempt := 0
			err := run(runCtx, func(context.Context) error {
				attempt++
				if attempt <= len(tc.errs) {
					return tc.errs[attempt-1]
				}
				return nil
			}, tc.retry, true)
			endSpan(spanCtx, err)

			if gotErr := err != nil; gotErr != tc.wantErr {
				t.Fatalf("run() = %v, want error: %t", err, tc.wantErr)
			}
			checkRetryBackoffs(t, te.Spans(), tc.wantBackoffs, tc.timeout)
		})
	}
}

func TestRunRetryBackoffTracingDisabled(t *testing.T) {
	ctx := context.Background()
	te := testutil.NewOpenTelemetryTestExporter()
	t.Cleanup(func() {
		te.Unregister(ctx)
	})
	t.Setenv(storageOtelTracingDevVar, "false")

	// The span is started directly so that it is recording even though dev
	// tracing is disabled, proving that the environment gate alone prevents
	// the backoff from being recorded.
	spanCtx, span := tracer().Start(ctx, "Bucket.Attrs")
	attempt := 0
	err := run(spanCtx, func(context.Context) error {
		attempt++
		if attempt == 1 {
			return &googleapi.Error{Code: http.StatusServiceUnavailable}
		}
		return nil
	}, &retryConfig{backoff: &gax.Backoff{Initial: time.Millisecond, Max: time.Millisecond}}, true)
	span.End()

	if err != nil {
		t.Fatalf("run() = %v, want nil", err)
	}
	spans := te.Spans()
	if len(spans) != 1 {
		t.Errorf("run() produced %d spans, want 1", len(spans))
	}
}

// findSpans returns the spans in spans named with the package-qualified form
// of name.
func findSpans(spans tracetest.SpanStubs, name string) tracetest.SpanStubs {
	want := appendPackageName(name)
	var found tracetest.SpanStubs
	for _, s := range spans {
		if s.Name == want {
			found = append(found, s)
		}
	}
	return found
}

// checkRetryBackoffs checks that the single Bucket.Attrs span in spans has
// wantBackoffs RetryBackoff child spans, each lying within the parent span's
// time range and lasting at least minDuration.
func checkRetryBackoffs(t *testing.T, spans tracetest.SpanStubs, wantBackoffs int, minDuration time.Duration) {
	t.Helper()
	parents := findSpans(spans, "Bucket.Attrs")
	if len(parents) != 1 {
		t.Fatalf("got %d Bucket.Attrs spans, want 1", len(parents))
	}
	parent := parents[0]
	backoffs := findSpans(spans, "RetryBackoff")
	if len(backoffs) != wantBackoffs {
		t.Errorf("got %d RetryBackoff spans, want %d", len(backoffs), wantBackoffs)
	}
	for _, s := range backoffs {
		if got, want := s.Parent.SpanID(), parent.SpanContext.SpanID(); got != want {
			t.Errorf("RetryBackoff span parent ID = %v, want %v", got, want)
		}
		if s.StartTime.After(s.EndTime) {
			t.Errorf("RetryBackoff span start time %v is after end time %v", s.StartTime, s.EndTime)
		}
		if got := s.EndTime.Sub(s.StartTime); got < minDuration {
			t.Errorf("RetryBackoff span duration = %v, want >= %v", got, minDuration)
		}
		if s.StartTime.Before(parent.StartTime) || s.EndTime.After(parent.EndTime) {
			t.Errorf("RetryBackoff span [%v, %v] is outside parent span [%v, %v]", s.StartTime, s.EndTime, parent.StartTime, parent.EndTime)
		}
	}
}

func TestRecordWriterTraceAttributes(t *testing.T) {
	newMockObjectHandle := func() *ObjectHandle {
		c := &Client{tc: &mockStorageClient{
			openWriterFn: func(params *openWriterParams, _ ...storageOption) (internalWriter, error) {
				close(params.donec)
				return &mockInternalWriter{internalWriter: &httpInternalWriter{}}, nil
			},
		}}
		return c.Bucket("bucket").Object("object")
	}
	// Spans started via NewWriter also carry the object's storage URI.
	uriAttr := attribute.String(storageURIAttrKey, "gs://bucket/object")

	testCases := []struct {
		name      string
		run       func(*testing.T, context.Context)
		wantAttrs []attribute.KeyValue
	}{
		{
			name: "resumable_multi_chunk",
			run: func(t *testing.T, ctx context.Context) {
				w := newMockObjectHandle().NewWriter(ctx)
				w.ChunkSize = 256 * 1024
				if _, err := w.Write(make([]byte, 256*1024)); err != nil {
					t.Fatalf("Write failed: %v", err)
				}
				if err := w.Close(); err != nil {
					t.Fatalf("Close failed: %v", err)
				}
			},
			wantAttrs: []attribute.KeyValue{
				attribute.String("gcp.storage.write.mode", "resumable"),
				uriAttr,
			},
		},
		{
			name: "oneshot_zero_chunk_size",
			run: func(t *testing.T, ctx context.Context) {
				w := newMockObjectHandle().NewWriter(ctx)
				w.ChunkSize = 0
				if err := w.Close(); err != nil {
					t.Fatalf("Close failed: %v", err)
				}
			},
			wantAttrs: []attribute.KeyValue{
				attribute.String("gcp.storage.write.mode", "oneshot"),
				uriAttr,
			},
		},
		{
			name: "oneshot_small_payload_default_chunk_size",
			run: func(t *testing.T, ctx context.Context) {
				w := newMockObjectHandle().NewWriter(ctx)
				if _, err := w.Write([]byte("hello")); err != nil {
					t.Fatalf("Write failed: %v", err)
				}
				if err := w.Close(); err != nil {
					t.Fatalf("Close failed: %v", err)
				}
			},
			wantAttrs: []attribute.KeyValue{
				attribute.String("gcp.storage.write.mode", "oneshot"),
				uriAttr,
			},
		},
		{
			name: "oneshot_non_aligned_chunk_size",
			run: func(t *testing.T, ctx context.Context) {
				w := newMockObjectHandle().NewWriter(ctx)
				// 300 KiB rounds up to 512 KiB via gRPCChunkSize / googleapi.ChunkSize,
				// so a 400 KiB write fits in the first chunk and runs as oneshot.
				w.ChunkSize = 300 * 1024
				if _, err := w.Write(make([]byte, 400*1024)); err != nil {
					t.Fatalf("Write failed: %v", err)
				}
				if err := w.Close(); err != nil {
					t.Fatalf("Close failed: %v", err)
				}
			},
			wantAttrs: []attribute.KeyValue{
				attribute.String("gcp.storage.write.mode", "oneshot"),
				uriAttr,
			},
		},
		{
			name: "oneshot_grpc_force_oneshot",
			run: func(_ *testing.T, ctx context.Context) {
				ctx, _ = startSpan(ctx, "Object.Writer")
				recordWriterTraceAttributes(ctx, &Writer{
					ChunkSize: googleapi.DefaultUploadChunkSize,
					iw:        &gRPCWriter{forceOneShot: true},
				})
				endSpan(ctx, nil)
			},
			wantAttrs: []attribute.KeyValue{
				attribute.String("gcp.storage.write.mode", "oneshot"),
			},
		},
		{
			name: "resumable_grpc",
			run: func(_ *testing.T, ctx context.Context) {
				ctx, _ = startSpan(ctx, "Object.Writer")
				recordWriterTraceAttributes(ctx, &Writer{
					ChunkSize: googleapi.DefaultUploadChunkSize,
					iw:        &gRPCWriter{forceOneShot: false},
				})
				endSpan(ctx, nil)
			},
			wantAttrs: []attribute.KeyValue{
				attribute.String("gcp.storage.write.mode", "resumable"),
			},
		},
		{
			name: "appendable",
			run: func(t *testing.T, ctx context.Context) {
				w := newMockObjectHandle().NewWriter(ctx)
				w.Append = true
				if err := w.Close(); err != nil {
					t.Fatalf("Close failed: %v", err)
				}
			},
			wantAttrs: []attribute.KeyValue{
				attribute.String("gcp.storage.write.mode", "appendable"),
				uriAttr,
			},
		},
		{
			name: "open_writer_validation_failure",
			run: func(t *testing.T, ctx context.Context) {
				w := newMockObjectHandle().NewWriter(ctx)
				w.Name = "mismatched-name"
				if err := w.Close(); err == nil {
					t.Fatal("Close succeeded, want validation error")
				}
			},
			wantAttrs: []attribute.KeyValue{
				attribute.String("gcp.storage.write.mode", "resumable"),
				uriAttr,
			},
		},
		{
			name: "parallel",
			run: func(t *testing.T, ctx context.Context) {
				c := &Client{tc: &grpcStorageClient{}}
				w := c.Bucket("bucket").Object("object").NewWriter(ctx)
				w.EnableParallelUpload = true
				w.ParallelUploadConfig = ParallelUploadConfig{
					MaxConcurrency: 4,
				}
				w.MD5 = []byte{1, 2, 3}
				if err := w.Close(); err == nil {
					t.Fatal("Close succeeded, want validation error")
				}
			},
			wantAttrs: []attribute.KeyValue{
				attribute.String("gcp.storage.write.mode", "parallel"),
				attribute.Int("gcp.storage.write.parallel.part_size", 16*1024*1024),
				attribute.Int("gcp.storage.write.parallel.concurrency", 4),
				uriAttr,
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			te := testutil.NewOpenTelemetryTestExporter()
			t.Cleanup(func() {
				te.Unregister(ctx)
			})
			// TODO: Remove setting development env var upon launch.
			t.Setenv(storageOtelTracingDevVar, "true")

			tc.run(t, ctx)

			verifySingleSpanAttributes(t, te.Spans(), tc.wantAttrs)
		})
	}
}

func TestWriterTraceWriteModeEmulated(t *testing.T) {
	checkEmulatorEnvironment(t)
	// TODO: Remove setting development env var upon launch.
	t.Setenv(storageOtelTracingDevVar, "true")
	t.Setenv(storageBucketMetadataDisabledVar, "true")

	ctx := context.Background()

	testCases := []struct {
		name      string
		configure func(*Writer)
		payload   []byte
		wantAttrs []attribute.KeyValue
		// wantUploadID is set when the upload creates a resumable session, whose
		// server-generated ID must be recorded as gcp.storage.upload.id.
		wantUploadID bool
		wantChunks   []uploadChunkSpanInfo
		// grpcOnly is set for upload modes that are not supported over HTTP.
		grpcOnly bool
	}{
		{
			name:      "oneshot",
			configure: func(_ *Writer) {},
			payload:   make([]byte, 1024),
			wantAttrs: []attribute.KeyValue{
				attribute.String("gcp.storage.write.mode", "oneshot"),
			},
		},
		{
			name: "resumable",
			configure: func(w *Writer) {
				w.ChunkSize = 256 * 1024
			},
			payload: make([]byte, 1024*1024),
			wantAttrs: []attribute.KeyValue{
				attribute.String("gcp.storage.write.mode", "resumable"),
			},
			wantUploadID: true,
			wantChunks: []uploadChunkSpanInfo{
				{Number: 1, Offset: 0, SizeBytes: 256 * 1024},
				{Number: 2, Offset: 256 * 1024, SizeBytes: 256 * 1024},
				{Number: 3, Offset: 512 * 1024, SizeBytes: 256 * 1024},
				{Number: 4, Offset: 768 * 1024, SizeBytes: 256 * 1024},
			},
		},
		{
			name: "appendable",
			configure: func(w *Writer) {
				w.Append = true
				w.FinalizeOnClose = true
			},
			payload: make([]byte, 1024),
			wantAttrs: []attribute.KeyValue{
				attribute.String("gcp.storage.write.mode", "appendable"),
			},
			// Appendable uploads always use an upload session, so even a
			// single chunk smaller than the default ChunkSize is traced.
			wantChunks: []uploadChunkSpanInfo{
				{Number: 1, Offset: 0, SizeBytes: 1024},
			},
			grpcOnly: true,
		},
		{
			name: "parallel",
			configure: func(w *Writer) {
				w.EnableParallelUpload = true
				w.ParallelUploadConfig = ParallelUploadConfig{
					PartSize:       8 * 1024 * 1024,
					MaxConcurrency: 4,
				}
			},
			payload: make([]byte, 1024),
			wantAttrs: []attribute.KeyValue{
				attribute.String("gcp.storage.write.mode", "parallel"),
				attribute.Int("gcp.storage.write.parallel.part_size", 8*1024*1024),
				attribute.Int("gcp.storage.write.parallel.concurrency", 4),
			},
			grpcOnly: true,
		},
	}

	for _, transport := range []string{"grpc", "http"} {
		t.Run(transport, func(t *testing.T) {
			var (
				c   *Client
				err error
			)
			if transport == "grpc" {
				c, err = NewGRPCClient(ctx)
			} else {
				c, err = NewClient(ctx)
			}
			if err != nil {
				t.Fatalf("new %s client: %v", transport, err)
			}
			t.Cleanup(func() { c.Close() })
			bucket := fmt.Sprintf("%s-trace-bucket-%d", transport, time.Now().UnixNano())
			if err := c.Bucket(bucket).Create(ctx, "project", nil); err != nil {
				t.Fatalf("Bucket.Create: %v", err)
			}

			for _, tc := range testCases {
				t.Run(tc.name, func(t *testing.T) {
					if tc.grpcOnly && transport != "grpc" {
						t.Skipf("%s uploads are gRPC-only", tc.name)
					}
					te := testutil.NewOpenTelemetryTestExporter()
					t.Cleanup(func() {
						te.Unregister(ctx)
					})

					objName := fmt.Sprintf("object-%s-%d", tc.name, time.Now().UnixNano())
					w := c.Bucket(bucket).Object(objName).NewWriter(ctx)
					tc.configure(w)
					if _, err := w.Write(tc.payload); err != nil {
						t.Fatalf("Write: %v", err)
					}
					if err := w.Close(); err != nil {
						t.Fatalf("Close: %v", err)
					}

					var writerSpans tracetest.SpanStubs
					for _, s := range te.Spans() {
						if s.Name == appendPackageName("Object.Writer") && !s.Parent.IsValid() {
							writerSpans = append(writerSpans, s)
						}
					}
					wantAttrs := append(slices.Clone(tc.wantAttrs),
						attribute.String(storageURIAttrKey, "gs://"+bucket+"/"+objName),
						rpcSystemNameKey.String(transport))
					if tc.wantUploadID && len(writerSpans) == 1 {
						// The upload ID is server-generated, so only check that it is present.
						var uploadID string
						for _, a := range writerSpans[0].Attributes {
							if a.Key == "gcp.storage.upload.id" {
								uploadID = a.Value.AsString()
							}
						}
						if uploadID == "" {
							t.Errorf("Object.Writer span missing non-empty gcp.storage.upload.id")
						}
						wantAttrs = append(wantAttrs, attribute.String("gcp.storage.upload.id", uploadID))
					}
					verifySingleSpanAttributes(t, writerSpans, wantAttrs)
					if diff := cmp.Diff(tc.wantChunks, extractAndVerifyUploadChunkSpans(t, te.Spans())); diff != "" {
						t.Errorf("%s spans mismatch (-want +got):\n%s", uploadChunkSpanName, diff)
					}
				})
			}
		})
	}
}

// TestReaderTraceReadMode verifies the read mode recorded by NewRangeReader and
// NewMultiRangeDownloader. The ObjectHandle has no object name, so each call
// fails validation after the span has been started and the attribute recorded,
// before any RPC is made.
func TestReaderTraceReadMode(t *testing.T) {
	testCases := []struct {
		name     string
		read     func(context.Context, *ObjectHandle) error
		wantMode string
	}{
		{
			name: "full",
			read: func(ctx context.Context, o *ObjectHandle) error {
				_, err := o.NewReader(ctx)
				return err
			},
			wantMode: "full",
		},
		{
			name: "range",
			read: func(ctx context.Context, o *ObjectHandle) error {
				_, err := o.NewRangeReader(ctx, 100, 500)
				return err
			},
			wantMode: "range",
		},
		{
			name: "range_to_end",
			read: func(ctx context.Context, o *ObjectHandle) error {
				_, err := o.NewRangeReader(ctx, 100, -1)
				return err
			},
			wantMode: "range",
		},
		{
			name: "range_suffix",
			read: func(ctx context.Context, o *ObjectHandle) error {
				_, err := o.NewRangeReader(ctx, -100, -1)
				return err
			},
			wantMode: "range",
		},
		{
			name: "multi_range",
			read: func(ctx context.Context, o *ObjectHandle) error {
				_, err := o.NewMultiRangeDownloader(ctx)
				return err
			},
			wantMode: "multi_range",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			te := testutil.NewOpenTelemetryTestExporter()
			t.Cleanup(func() {
				te.Unregister(ctx)
			})
			// TODO: Remove setting development env var upon launch.
			t.Setenv(storageOtelTracingDevVar, "true")

			o := &ObjectHandle{c: &Client{}, bucket: "bucket"}
			if err := tc.read(ctx, o); err == nil {
				t.Fatal("read succeeded, want validation error")
			}

			verifySingleSpanAttributes(t, te.Spans(), []attribute.KeyValue{
				attribute.String("gcp.storage.read.mode", tc.wantMode),
				attribute.String(storageURIAttrKey, "gs://bucket/"),
			})
		})
	}
}

func TestRecordTraceAttributes_DevTracingDisabled(t *testing.T) {
	ctx := context.Background()
	te := testutil.NewOpenTelemetryTestExporter()
	t.Cleanup(func() {
		te.Unregister(ctx)
	})
	t.Setenv(storageOtelTracingDevVar, "false")

	wCtx, _ := startSpan(ctx, "Object.Writer")
	recordWriterTraceAttributes(wCtx, &Writer{EnableParallelUpload: true})
	endSpan(wCtx, nil)

	for _, s := range te.Spans() {
		for _, a := range s.Attributes {
			switch a.Key {
			case "gcp.storage.write.mode",
				"gcp.storage.write.parallel.part_size",
				"gcp.storage.write.parallel.concurrency":
				t.Errorf("span %s has unexpected attribute %s when dev tracing is disabled", s.Name, a.Key)
			}
		}
	}
}

// verifySingleSpanAttributes checks that exactly one span was exported and that
// its attributes are exactly the common attributes plus wantAttrs.
func verifySingleSpanAttributes(t *testing.T, spans tracetest.SpanStubs, wantAttrs []attribute.KeyValue) {
	t.Helper()
	if len(spans) != 1 {
		t.Fatalf("expected one span, got %d", len(spans))
	}
	// Error attributes depend on the error that ended the span and are covered
	// by TestErrorAttributes, so they are not compared here.
	got, _ := attribute.NewSetWithFiltered(spans[0].Attributes, func(kv attribute.KeyValue) bool {
		return kv.Key != "error.type" && kv.Key != "gcp.errors.domain"
	})
	want := attribute.NewSet(append(getCommonAttributes(), wantAttrs...)...)
	if !got.Equals(&want) {
		t.Errorf("span %s attributes mismatch:\n got: %s\nwant: %s", spans[0].Name,
			got.Encoded(attribute.DefaultEncoder()), want.Encoded(attribute.DefaultEncoder()))
	}
}

// chunkTraceTestServer is a fake storage server for resumable and oneshot
// BidiWriteObject uploads. If failAt is positive, the first stream to receive
// data past offset failAt fails with failCode (defaulting to UNAVAILABLE)
// before persisting it.
type chunkTraceTestServer struct {
	storagepb.UnimplementedStorageServer
	failAt   int64
	failCode codes.Code

	mu        sync.Mutex
	persisted int64
	failed    bool
}

func (s *chunkTraceTestServer) StartResumableWrite(context.Context, *storagepb.StartResumableWriteRequest) (*storagepb.StartResumableWriteResponse, error) {
	return &storagepb.StartResumableWriteResponse{UploadId: "upload-id"}, nil
}

func (s *chunkTraceTestServer) QueryWriteStatus(context.Context, *storagepb.QueryWriteStatusRequest) (*storagepb.QueryWriteStatusResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return &storagepb.QueryWriteStatusResponse{
		WriteStatus: &storagepb.QueryWriteStatusResponse_PersistedSize{PersistedSize: s.persisted},
	}, nil
}

func (s *chunkTraceTestServer) BidiWriteObject(stream storagepb.Storage_BidiWriteObjectServer) error {
	for {
		req, err := stream.Recv()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		n := int64(len(req.GetChecksummedData().GetContent()))
		size := req.GetWriteOffset() + n

		s.mu.Lock()
		if s.failAt > 0 && !s.failed && size > s.failAt {
			s.failed = true
			code := s.failCode
			if code == codes.OK {
				code = codes.Unavailable
			}
			s.mu.Unlock()
			return status.Error(code, "injected stream failure")
		}
		if req.GetFlush() || req.GetFinishWrite() {
			if size > s.persisted {
				s.persisted = size
			}
		}
		persisted := s.persisted
		s.mu.Unlock()

		if req.GetFinishWrite() {
			return stream.Send(&storagepb.BidiWriteObjectResponse{
				WriteStatus: &storagepb.BidiWriteObjectResponse_Resource{
					Resource: &storagepb.Object{Bucket: "projects/_/buckets/bucket", Name: "object", Size: persisted},
				},
			})
		}
		if req.GetStateLookup() {
			if err := stream.Send(&storagepb.BidiWriteObjectResponse{
				WriteStatus: &storagepb.BidiWriteObjectResponse_PersistedSize{PersistedSize: persisted},
			}); err != nil {
				return err
			}
		}
	}
}

// uploadChunkSpanInfo describes an exported Storage.UploadChunk span.
type uploadChunkSpanInfo struct {
	Number    int64
	Offset    int64
	SizeBytes int64
	Failed    bool
	ErrorType string
}

// extractAndVerifyUploadChunkSpans returns the Storage.UploadChunk spans in
// spans in the order they ended, and verifies that each is a child of the
// Object.Writer span and that no other span carries chunk attributes.
func extractAndVerifyUploadChunkSpans(t *testing.T, spans tracetest.SpanStubs) []uploadChunkSpanInfo {
	t.Helper()
	return extractAndVerifyUploadChunkSpansWithParent(t, spans, "Object.Writer")
}

// extractAndVerifyUploadChunkSpansWithParent is like
// extractAndVerifyUploadChunkSpans, but verifies that each Storage.UploadChunk
// span is a child of the span named parentName.
func extractAndVerifyUploadChunkSpansWithParent(t *testing.T, spans tracetest.SpanStubs, parentName string) []uploadChunkSpanInfo {
	t.Helper()
	var writer *tracetest.SpanStub
	for i := range spans {
		if spans[i].Name == appendPackageName(parentName) {
			writer = &spans[i]
		}
	}
	var got []uploadChunkSpanInfo
	for _, s := range spans {
		if s.Name == appendPackageName(uploadChunkSpanName) {
			if writer == nil {
				t.Fatalf("got %s span without an %s span", uploadChunkSpanName, parentName)
			}
			if gotID, wantID := s.Parent.SpanID(), writer.SpanContext.SpanID(); gotID != wantID {
				t.Errorf("%s span parent = %v, want %s span %v", uploadChunkSpanName, gotID, parentName, wantID)
			}
			info := uploadChunkSpanInfo{Number: -1, Offset: -1, SizeBytes: -1, Failed: s.Status.Code == otcodes.Error}
			for _, a := range s.Attributes {
				switch a.Key {
				case uploadChunkNumberAttr:
					info.Number = a.Value.AsInt64()
				case payloadOffsetAttr:
					info.Offset = a.Value.AsInt64()
				case payloadSizeBytesAttr:
					info.SizeBytes = a.Value.AsInt64()
				case "error.type":
					info.ErrorType = a.Value.AsString()
				}
			}
			got = append(got, info)
		} else {
			// No other span carries the chunk number. Transport attempt spans
			// also carry the payload attributes, for the bytes of each attempt.
			for _, a := range s.Attributes {
				if a.Key == uploadChunkNumberAttr {
					t.Errorf("span %q has attribute %s, want it only on %s spans", s.Name, a.Key, uploadChunkSpanName)
				}
			}
		}
	}
	return got
}

func TestWriterUploadChunkSpans(t *testing.T) {
	const kib = 1024
	const mib = 1024 * kib
	testCases := []struct {
		name        string
		devTracing  bool
		chunkSize   int
		payloadSize int
		failCode    codes.Code
		failStatus  int
		wantErr     bool
		grpcOnly    bool
		want        []uploadChunkSpanInfo
	}{
		{
			name:        "multiple chunks",
			devTracing:  true,
			chunkSize:   256 * kib,
			payloadSize: mib,
			want: []uploadChunkSpanInfo{
				{Number: 1, Offset: 0, SizeBytes: 256 * kib},
				{Number: 2, Offset: 256 * kib, SizeBytes: 256 * kib},
				{Number: 3, Offset: 512 * kib, SizeBytes: 256 * kib},
				{Number: 4, Offset: 768 * kib, SizeBytes: 256 * kib},
			},
		},
		{
			name:        "final partial chunk",
			devTracing:  true,
			chunkSize:   256 * kib,
			payloadSize: mib + 100*kib,
			want: []uploadChunkSpanInfo{
				{Number: 1, Offset: 0, SizeBytes: 256 * kib},
				{Number: 2, Offset: 256 * kib, SizeBytes: 256 * kib},
				{Number: 3, Offset: 512 * kib, SizeBytes: 256 * kib},
				{Number: 4, Offset: 768 * kib, SizeBytes: 256 * kib},
				{Number: 5, Offset: mib, SizeBytes: 100 * kib},
			},
		},
		{
			name:        "dev tracing disabled",
			devTracing:  false,
			chunkSize:   256 * kib,
			payloadSize: mib,
		},
		{
			name:        "oneshot",
			devTracing:  true,
			chunkSize:   0,
			payloadSize: mib,
		},
		{
			// An object that fits in one chunk is sent as a oneshot upload
			// (see gatherFirstBuffer), so no chunk spans are recorded.
			name:        "payload smaller than one chunk",
			devTracing:  true,
			chunkSize:   256 * kib,
			payloadSize: 100 * kib,
		},
		{
			name:        "retry failed chunk",
			devTracing:  true,
			chunkSize:   256 * kib,
			payloadSize: mib,
			failCode:    codes.Unavailable,
			failStatus:  http.StatusServiceUnavailable,
			want: []uploadChunkSpanInfo{
				{Number: 1, Offset: 0, SizeBytes: 256 * kib},
				{Number: 2, Offset: 256 * kib, SizeBytes: 256 * kib},
				{Number: 3, Offset: 512 * kib, SizeBytes: 256 * kib, Failed: true, ErrorType: "UNAVAILABLE"},
				{Number: 3, Offset: 512 * kib, SizeBytes: 256 * kib},
				{Number: 4, Offset: 768 * kib, SizeBytes: 256 * kib},
			},
		},
		{
			name:        "terminal failure",
			devTracing:  true,
			chunkSize:   256 * kib,
			payloadSize: mib,
			failCode:    codes.PermissionDenied,
			failStatus:  http.StatusForbidden,
			wantErr:     true,
			want: []uploadChunkSpanInfo{
				{Number: 1, Offset: 0, SizeBytes: 256 * kib},
				{Number: 2, Offset: 256 * kib, SizeBytes: 256 * kib},
				{Number: 3, Offset: 512 * kib, SizeBytes: 256 * kib, Failed: true, ErrorType: "PERMISSION_DENIED"},
			},
		},
		{
			name:        "chunk sent as several messages",
			devTracing:  true,
			chunkSize:   4 * mib, // Two 2 MiB messages per chunk; one span each.
			payloadSize: 10 * mib,
			grpcOnly:    true,
			want: []uploadChunkSpanInfo{
				{Number: 1, Offset: 0, SizeBytes: 4 * mib},
				{Number: 2, Offset: 4 * mib, SizeBytes: 4 * mib},
				{Number: 3, Offset: 8 * mib, SizeBytes: 2 * mib},
			},
		},
	}

	for _, transport := range []string{"grpc", "http"} {
		t.Run(transport, func(t *testing.T) {
			for _, tc := range testCases {
				if tc.grpcOnly && transport != "grpc" {
					continue
				}
				t.Run(tc.name, func(t *testing.T) {
					ctx := t.Context()
					te := testutil.NewOpenTelemetryTestExporter()
					t.Cleanup(func() { te.Unregister(context.Background()) })
					t.Setenv(storageOtelTracingDevVar, strconv.FormatBool(tc.devTracing))
					t.Setenv(storageBucketMetadataDisabledVar, "true")

					var (
						client  *Client
						grpcSrv *chunkTraceTestServer
						err     error
					)
					if transport == "grpc" {
						var failAt int64
						if tc.failCode != codes.OK {
							// Chunk 3 covers [512 KiB, 768 KiB). Fail mid-chunk before GCS persists it.
							failAt = 600 * kib
						}
						grpcSrv = &chunkTraceTestServer{failAt: failAt, failCode: tc.failCode}
						startFakeStorageServer(t, grpcSrv)
						client, err = NewGRPCClient(ctx)
					} else {
						var failOffset int64
						if tc.failStatus != 0 {
							// Fail the first attempt of chunk 3 (offset 512 KiB).
							failOffset = 512 * kib
						}
						httpSrv := newHTTPChunkTraceTestServer(t, failOffset, tc.failStatus)
						client, err = NewClient(ctx, option.WithEndpoint(httpSrv.URL), option.WithoutAuthentication())
					}
					if err != nil {
						t.Fatalf("new %s client: %v", transport, err)
					}
					t.Cleanup(func() { client.Close() })
					retryOpts := []RetryOption{WithBackoff(gax.Backoff{Initial: time.Millisecond, Max: time.Millisecond})}
					if !tc.wantErr {
						retryOpts = append(retryOpts, WithPolicy(RetryAlways))
					}
					client.SetRetry(retryOpts...)

					w := client.Bucket("bucket").Object("object").NewWriter(ctx)
					w.ChunkSize = tc.chunkSize
					w.DisableAutoChecksum = true
					_, writeErr := w.Write(make([]byte, tc.payloadSize))
					closeErr := w.Close()
					if (errors.Join(writeErr, closeErr) != nil) != tc.wantErr {
						t.Fatalf("upload error = %v, wantErr %v", errors.Join(writeErr, closeErr), tc.wantErr)
					}

					// Chunk 4 can be in flight on a gRPC stream when chunk 3 fails,
					// so it may also fail before the retry or terminal failure completes.
					got := slices.DeleteFunc(extractAndVerifyUploadChunkSpans(t, te.Spans()), func(s uploadChunkSpanInfo) bool {
						return grpcSrv != nil && grpcSrv.failAt > 0 && s.Failed && s.Number == 4
					})
					if diff := cmp.Diff(tc.want, got); diff != "" {
						t.Errorf("%s spans mismatch (-want +got):\n%s", uploadChunkSpanName, diff)
					}
					if grpcSrv != nil && grpcSrv.failAt > 0 {
						grpcSrv.mu.Lock()
						failed := grpcSrv.failed
						grpcSrv.mu.Unlock()
						if !failed {
							t.Error("server did not inject the stream failure")
						}
					}
				})
			}
		})
	}
}

// appendChunkTraceTestServer is a fake appendable BidiWriteObject server that
// sends the initial object on stream open and PersistedSize acks on flushes.
type appendChunkTraceTestServer struct {
	storagepb.UnimplementedStorageServer
	failAt      int64 // Fail once with Unavailable when data ends past failAt.
	holdFlushes int   // Hold acks of the first holdFlushes flushes until release closes.
	gotFlushes  chan struct{}
	release     chan struct{}

	mu        sync.Mutex
	persisted int64
	failed    bool
}

func (s *appendChunkTraceTestServer) object() *storagepb.Object {
	return &storagepb.Object{Bucket: "projects/_/buckets/bucket", Name: "object", Generation: 1, Size: s.persisted}
}

func (s *appendChunkTraceTestServer) BidiWriteObject(stream storagepb.Storage_BidiWriteObjectServer) error {
	first := true
	var held []int64
	for {
		req, err := stream.Recv()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		n := int64(len(req.GetChecksummedData().GetContent()))
		size := req.GetWriteOffset() + n

		s.mu.Lock()
		if s.failAt > 0 && !s.failed && size > s.failAt {
			s.failed = true
			s.mu.Unlock()
			return status.Error(codes.Unavailable, "injected stream failure")
		}
		if first {
			first = false
			obj := s.object()
			s.mu.Unlock()
			if err := stream.Send(&storagepb.BidiWriteObjectResponse{
				WriteStatus: &storagepb.BidiWriteObjectResponse_Resource{Resource: obj},
				WriteHandle: &storagepb.BidiWriteHandle{Handle: []byte("write-handle")},
			}); err != nil {
				return err
			}
			s.mu.Lock()
		}
		flush := req.GetFlush() || req.GetFinishWrite()
		if flush && size > s.persisted {
			s.persisted = size
		}
		persisted := s.persisted
		obj := s.object()
		s.mu.Unlock()

		switch {
		case req.GetFinishWrite():
			obj.FinalizeTime = timestamppb.Now()
			return stream.Send(&storagepb.BidiWriteObjectResponse{
				WriteStatus: &storagepb.BidiWriteObjectResponse_Resource{Resource: obj},
			})
		case !flush:
			continue
		case s.holdFlushes > 0:
			held = append(held, persisted)
			if len(held) < s.holdFlushes {
				continue
			}
			s.holdFlushes = 0
			close(s.gotFlushes)
			select {
			case <-s.release:
			case <-stream.Context().Done():
				return stream.Context().Err()
			}
		default:
			held = append(held, persisted)
		}
		for _, p := range held {
			if err := stream.Send(&storagepb.BidiWriteObjectResponse{
				WriteStatus: &storagepb.BidiWriteObjectResponse_PersistedSize{PersistedSize: p},
			}); err != nil {
				return err
			}
		}
		held = nil
	}
}

// newAppendChunkTraceTestClient starts srv and returns a gRPC client for it
// with dev tracing enabled, and an exporter of the client's spans.
func newAppendChunkTraceTestClient(t *testing.T, srv *appendChunkTraceTestServer, opts ...option.ClientOption) (*Client, *testutil.OpenTelemetryTestExporter) {
	t.Helper()
	te := testutil.NewOpenTelemetryTestExporter()
	t.Cleanup(func() { te.Unregister(context.Background()) })
	t.Setenv(storageOtelTracingDevVar, "true")
	t.Setenv(storageBucketMetadataDisabledVar, "true")

	startFakeStorageServer(t, srv)
	client, err := NewGRPCClient(t.Context(), opts...)
	if err != nil {
		t.Fatalf("NewGRPCClient: %v", err)
	}
	t.Cleanup(func() { client.Close() })
	client.SetRetry(WithBackoff(gax.Backoff{Initial: time.Millisecond, Max: time.Millisecond}))
	return client, te
}

// newTestAppendableWriter opens an appendable Writer for "bucket"/"object",
// taking over generation 1 when takeoverOffset > 0.
func newTestAppendableWriter(t *testing.T, client *Client, takeoverOffset int64, opts AppendableWriterOpts) *Writer {
	t.Helper()
	opts.DisableAutoChecksum = true
	obj := client.Bucket("bucket").Object("object")
	if takeoverOffset > 0 {
		w, off, err := obj.Generation(1).NewWriterFromAppendableObject(t.Context(), &opts)
		if err != nil {
			t.Fatalf("NewWriterFromAppendableObject: %v", err)
		}
		if off != takeoverOffset {
			t.Fatalf("takeover offset = %d, want %d", off, takeoverOffset)
		}
		return w
	}
	w := obj.NewWriter(t.Context())
	w.Append = true
	opts.apply(w)
	return w
}

func TestAppendableWriterUploadChunkSpans(t *testing.T) {
	const kib = 1024
	const mib = 1024 * kib
	testCases := []struct {
		name            string
		chunkSize       int
		payloadSize     int
		finalizeOnClose bool
		// takeoverOffset, if positive, is the size of an existing
		// unfinalized object that the Writer takes over.
		takeoverOffset int64
		// failAt, if positive, fails the stream once with
		// codes.Unavailable when a request's data ends past failAt.
		failAt int64
		want   []uploadChunkSpanInfo
	}{
		{
			name:            "multiple_chunks",
			chunkSize:       256 * kib,
			payloadSize:     mib,
			finalizeOnClose: true,
			want: []uploadChunkSpanInfo{
				{Number: 1, Offset: 0, SizeBytes: 256 * kib},
				{Number: 2, Offset: 256 * kib, SizeBytes: 256 * kib},
				{Number: 3, Offset: 512 * kib, SizeBytes: 256 * kib},
				{Number: 4, Offset: 768 * kib, SizeBytes: 256 * kib},
			},
		},
		{
			name:        "final_partial_chunk_without_finalizing",
			chunkSize:   256 * kib,
			payloadSize: mib + 100*kib,
			want: []uploadChunkSpanInfo{
				{Number: 1, Offset: 0, SizeBytes: 256 * kib},
				{Number: 2, Offset: 256 * kib, SizeBytes: 256 * kib},
				{Number: 3, Offset: 512 * kib, SizeBytes: 256 * kib},
				{Number: 4, Offset: 768 * kib, SizeBytes: 256 * kib},
				{Number: 5, Offset: mib, SizeBytes: 100 * kib},
			},
		},
		{
			// Unlike a resumable upload, an appendable upload that fits in
			// one chunk still uses an upload session, so its chunk is traced.
			name:            "payload_smaller_than_one_chunk",
			chunkSize:       256 * kib,
			payloadSize:     100 * kib,
			finalizeOnClose: true,
			want: []uploadChunkSpanInfo{
				{Number: 1, Offset: 0, SizeBytes: 100 * kib},
			},
		},
		{
			name:            "zero_chunk_size",
			chunkSize:       0,
			payloadSize:     mib,
			finalizeOnClose: true,
		},
		{
			// Chunks start at the takeover offset, so numbering follows the
			// object offset of each chunk.
			name:            "takeover",
			chunkSize:       256 * kib,
			payloadSize:     600 * kib,
			finalizeOnClose: true,
			takeoverOffset:  100 * kib,
			want: []uploadChunkSpanInfo{
				{Number: 1, Offset: 100 * kib, SizeBytes: 256 * kib},
				{Number: 2, Offset: 356 * kib, SizeBytes: 256 * kib},
				{Number: 3, Offset: 612 * kib, SizeBytes: 88 * kib},
			},
		},
		{
			// Stream fails mid-chunk 3 before ack, then retries on a new stream.
			name:            "retry_failed_chunk",
			chunkSize:       256 * kib,
			payloadSize:     mib,
			finalizeOnClose: true,
			failAt:          600 * kib,
			want: []uploadChunkSpanInfo{
				{Number: 1, Offset: 0, SizeBytes: 256 * kib},
				{Number: 2, Offset: 256 * kib, SizeBytes: 256 * kib},
				{Number: 3, Offset: 512 * kib, SizeBytes: 256 * kib, Failed: true, ErrorType: "UNAVAILABLE"},
				{Number: 3, Offset: 512 * kib, SizeBytes: 256 * kib},
				{Number: 4, Offset: 768 * kib, SizeBytes: 256 * kib},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			srv := &appendChunkTraceTestServer{persisted: tc.takeoverOffset, failAt: tc.failAt}
			client, te := newAppendChunkTraceTestClient(t, srv)

			parentName := "Object.Writer"
			if tc.takeoverOffset > 0 {
				parentName = "Object.WriterFromAppendableObject"
			}
			w := newTestAppendableWriter(t, client, tc.takeoverOffset, AppendableWriterOpts{
				ChunkSize:       tc.chunkSize,
				FinalizeOnClose: tc.finalizeOnClose,
			})
			if _, err := w.Write(make([]byte, tc.payloadSize)); err != nil {
				t.Fatalf("Write: %v", err)
			}
			if err := w.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}

			// Chunk 4 can be in flight when the stream fails, so it may
			// also fail before the retry.
			got := slices.DeleteFunc(extractAndVerifyUploadChunkSpansWithParent(t, te.Spans(), parentName), func(s uploadChunkSpanInfo) bool {
				return tc.failAt > 0 && s.Failed && s.Number == 4
			})
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("%s spans mismatch (-want +got):\n%s", uploadChunkSpanName, diff)
			}
			if tc.failAt > 0 {
				srv.mu.Lock()
				failed := srv.failed
				srv.mu.Unlock()
				if !failed {
					t.Error("server did not inject the stream failure")
				}
			}
		})
	}
}

// resourceSeenStream closes seen once an object Resource response is received
// (after client stats handlers have processed it).
type resourceSeenStream struct {
	grpc.ClientStream
	once *sync.Once
	seen chan struct{}
}

func (s *resourceSeenStream) RecvMsg(m any) error {
	err := s.ClientStream.RecvMsg(m)
	if resp, ok := m.(*storagepb.BidiWriteObjectResponse); ok && err == nil && resp.GetResource() != nil {
		s.once.Do(func() { close(s.seen) })
	}
	return err
}

func TestAppendableWriterUploadChunkSpansHeldAcks(t *testing.T) {
	const chunk = googleapi.MinUploadChunkSize
	for _, takeoverOffset := range []int64{0, 100 * 1024} {
		t.Run(fmt.Sprintf("takeover_offset_%d", takeoverOffset), func(t *testing.T) {
			srv := &appendChunkTraceTestServer{
				persisted:   takeoverOffset,
				holdFlushes: 2,
				gotFlushes:  make(chan struct{}),
				release:     make(chan struct{}),
			}
			var once sync.Once
			resourceSeen := make(chan struct{})
			interceptor := grpc.WithStreamInterceptor(func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
				cs, err := streamer(ctx, desc, cc, method, opts...)
				if err != nil {
					return nil, err
				}
				return &resourceSeenStream{ClientStream: cs, once: &once, seen: resourceSeen}, nil
			})
			client, te := newAppendChunkTraceTestClient(t, srv, option.WithGRPCDialOption(interceptor))
			w := newTestAppendableWriter(t, client, takeoverOffset, AppendableWriterOpts{
				ChunkSize:       chunk,
				FinalizeOnClose: true,
			})
			const payloadSize = 4 * chunk
			writeErr := make(chan error, 1)
			go func() {
				_, err := w.Write(make([]byte, payloadSize))
				writeErr <- err
			}()

			// The server has sent the object but holds its acks of the first
			// two chunks, so no chunk span may end yet.
			for _, ch := range []<-chan struct{}{srv.gotFlushes, resourceSeen} {
				select {
				case <-ch:
				case err := <-writeErr:
					t.Fatalf("Write returned before acks were released: %v", err)
				}
			}
			if got := len(findSpans(te.Spans(), uploadChunkSpanName)); got != 0 {
				t.Errorf("while acks are held: got %d ended %s spans, want 0", got, uploadChunkSpanName)
			}
			close(srv.release)
			if err := <-writeErr; err != nil {
				t.Fatalf("Write: %v", err)
			}
			if err := w.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			if got, want := len(findSpans(te.Spans(), uploadChunkSpanName)), 4; got != want {
				t.Errorf("after Close: got %d ended %s spans, want %d", got, uploadChunkSpanName, want)
			}
		})
	}
}

func TestAppendableWriterUploadChunkSpansEmptyFlush(t *testing.T) {
	const mib = 1024 * 1024
	// 2 MiB < 4 MiB ChunkSize stays unflushed on Write, so Flush sends a 0-byte flush.
	client, te := newAppendChunkTraceTestClient(t, &appendChunkTraceTestServer{})
	w := newTestAppendableWriter(t, client, 0, AppendableWriterOpts{ChunkSize: 4 * mib})
	if _, err := w.Write(make([]byte, 2*mib)); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if _, err := w.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if got := len(findSpans(te.Spans(), uploadChunkSpanName)); got != 1 {
		t.Errorf("after Flush: got %d ended %s spans, want 1", got, uploadChunkSpanName)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	want := []uploadChunkSpanInfo{{Number: 1, Offset: 0, SizeBytes: 2 * mib}}
	if diff := cmp.Diff(want, extractAndVerifyUploadChunkSpans(t, te.Spans())); diff != "" {
		t.Errorf("%s spans mismatch (-want +got):\n%s", uploadChunkSpanName, diff)
	}
}

func TestAppendableWriterUploadChunkSpansMidChunkFlush(t *testing.T) {
	const kib = 1024
	// Chunks starting in the same chunkSize window share a chunk number.
	client, te := newAppendChunkTraceTestClient(t, &appendChunkTraceTestServer{})
	w := newTestAppendableWriter(t, client, 0, AppendableWriterOpts{
		ChunkSize:       256 * kib,
		FinalizeOnClose: true,
	})
	if _, err := w.Write(make([]byte, 100*kib)); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if _, err := w.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if _, err := w.Write(make([]byte, 300*kib)); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	want := []uploadChunkSpanInfo{
		{Number: 1, Offset: 0, SizeBytes: 100 * kib},
		{Number: 1, Offset: 100 * kib, SizeBytes: 256 * kib},
		{Number: 2, Offset: 356 * kib, SizeBytes: 44 * kib},
	}
	if diff := cmp.Diff(want, extractAndVerifyUploadChunkSpans(t, te.Spans())); diff != "" {
		t.Errorf("%s spans mismatch (-want +got):\n%s", uploadChunkSpanName, diff)
	}
}

func newTestGRPCUploadChunkTracker(t *testing.T, chunkSize int64) (*grpcUploadChunkTracker, *testutil.OpenTelemetryTestExporter) {
	t.Helper()
	te := testutil.NewOpenTelemetryTestExporter()
	t.Cleanup(func() { te.Unregister(context.Background()) })
	t.Setenv(storageOtelTracingDevVar, "true")
	ctx, _ := startSpan(t.Context(), "Object.Writer")
	return &grpcUploadChunkTracker{parentCtx: ctx, chunkSize: chunkSize}, te
}

func TestGRPCUploadChunkTrackerResourceAck(t *testing.T) {
	const chunk = googleapi.MinUploadChunkSize
	data := func(offset int64) *storagepb.BidiWriteObjectRequest {
		return &storagepb.BidiWriteObjectRequest{
			WriteOffset: offset,
			Data: &storagepb.BidiWriteObjectRequest_ChecksummedData{
				ChecksummedData: &storagepb.ChecksummedData{Content: make([]byte, chunk)},
			},
			Flush: true,
		}
	}
	resource := func(size int64, finalized bool) *storagepb.BidiWriteObjectResponse {
		obj := &storagepb.Object{Size: size}
		if finalized {
			obj.FinalizeTime = timestamppb.Now()
		}
		return &storagepb.BidiWriteObjectResponse{
			WriteStatus: &storagepb.BidiWriteObjectResponse_Resource{Resource: obj},
		}
	}
	testCases := []struct {
		name  string
		first *storagepb.BidiWriteObjectRequest
		// resp is the first response while two chunks are in flight.
		resp *storagepb.BidiWriteObjectResponse
		// wantEnded is the number of chunk spans that resp ends.
		wantEnded int
	}{
		{
			// The object of an unfinalized appendable upload covers only
			// the bytes persisted so far.
			name: "appendable_unfinalized_mid_stream",
			first: &storagepb.BidiWriteObjectRequest{
				FirstMessage: &storagepb.BidiWriteObjectRequest_WriteObjectSpec{
					WriteObjectSpec: &storagepb.WriteObjectSpec{Appendable: proto.Bool(true)},
				},
			},
			resp:      resource(chunk, false),
			wantEnded: 1,
		},
		{
			name: "appendable_takeover_unfinalized_mid_stream",
			first: &storagepb.BidiWriteObjectRequest{
				FirstMessage: &storagepb.BidiWriteObjectRequest_AppendObjectSpec{
					AppendObjectSpec: &storagepb.AppendObjectSpec{Generation: 1},
				},
			},
			resp:      resource(chunk, false),
			wantEnded: 1,
		},
		{
			name: "appendable_finalized",
			first: &storagepb.BidiWriteObjectRequest{
				FirstMessage: &storagepb.BidiWriteObjectRequest_WriteObjectSpec{
					WriteObjectSpec: &storagepb.WriteObjectSpec{Appendable: proto.Bool(true)},
				},
			},
			resp:      resource(2*chunk, true),
			wantEnded: 2,
		},
		{
			// A resumable upload returns the object only once it is
			// finalized, when its size covers every chunk.
			name: "resumable",
			first: &storagepb.BidiWriteObjectRequest{
				FirstMessage: &storagepb.BidiWriteObjectRequest_UploadId{UploadId: "upload-id"},
			},
			resp:      resource(2*chunk, false),
			wantEnded: 2,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ct, te := newTestGRPCUploadChunkTracker(t, chunk)
			first := data(0)
			proto.Merge(first, tc.first)
			ct.onRequest(first)
			ct.onRequest(data(chunk))
			ct.onResponse(tc.resp)
			if got := len(findSpans(te.Spans(), uploadChunkSpanName)); got != tc.wantEnded {
				t.Errorf("after first ack: got %d ended %s spans, want %d", got, uploadChunkSpanName, tc.wantEnded)
			}
			ct.onResponse(resource(2*chunk, false))
			if got := len(findSpans(te.Spans(), uploadChunkSpanName)); got != 2 {
				t.Errorf("after second ack: got %d ended %s spans, want 2", got, uploadChunkSpanName)
			}
		})
	}

	t.Run("resource_before_first_request", func(t *testing.T) {
		// The object's size confirms only the chunks it covers, even when
		// it arrives before the chunks are sent.
		ct, te := newTestGRPCUploadChunkTracker(t, chunk)
		ct.onResponse(resource(chunk, false))
		for i := range int64(3) {
			ct.onRequest(data(i * chunk))
		}
		if got := len(findSpans(te.Spans(), uploadChunkSpanName)); got != 1 {
			t.Errorf("got %d ended %s spans, want 1", got, uploadChunkSpanName)
		}
	})
}

func TestGRPCUploadChunkTrackerEmptyFlush(t *testing.T) {
	ct, te := newTestGRPCUploadChunkTracker(t, googleapi.MinUploadChunkSize)
	ct.onRequest(&storagepb.BidiWriteObjectRequest{
		FirstMessage: &storagepb.BidiWriteObjectRequest_WriteObjectSpec{
			WriteObjectSpec: &storagepb.WriteObjectSpec{Appendable: proto.Bool(true)},
		},
		Data: &storagepb.BidiWriteObjectRequest_ChecksummedData{
			ChecksummedData: &storagepb.ChecksummedData{Content: make([]byte, 100)},
		},
	})
	ct.onRequest(&storagepb.BidiWriteObjectRequest{WriteOffset: 100, Flush: true})
	if got := len(findSpans(te.Spans(), uploadChunkSpanName)); got != 0 {
		t.Errorf("before ack: got %d ended %s spans, want 0", got, uploadChunkSpanName)
	}
	ct.onResponse(&storagepb.BidiWriteObjectResponse{
		WriteStatus: &storagepb.BidiWriteObjectResponse_PersistedSize{PersistedSize: 100},
	})
	if got := len(findSpans(te.Spans(), uploadChunkSpanName)); got != 1 {
		t.Errorf("after ack: got %d ended %s spans, want 1", got, uploadChunkSpanName)
	}
}

func TestGRPCUploadChunkTrackerEndBeforeRequest(t *testing.T) {
	const chunk = googleapi.MinUploadChunkSize
	const partial = 100 * 1024
	streamErr := status.Error(codes.Unavailable, "stream closed")
	req := func(offset, size int64, flush bool) *storagepb.BidiWriteObjectRequest {
		return &storagepb.BidiWriteObjectRequest{
			WriteOffset: offset,
			Data: &storagepb.BidiWriteObjectRequest_ChecksummedData{
				ChecksummedData: &storagepb.ChecksummedData{Content: make([]byte, size)},
			},
			Flush: flush,
		}
	}

	t.Run("after_mid_chunk_flush", func(t *testing.T) {
		ct, te := newTestGRPCUploadChunkTracker(t, chunk)
		ct.onRequest(req(0, partial, true))
		ct.onResponse(&storagepb.BidiWriteObjectResponse{
			WriteStatus: &storagepb.BidiWriteObjectResponse_PersistedSize{PersistedSize: partial},
		})
		// onEnd races ahead of the next chunk, which still falls in chunk window 1.
		ct.onEnd(streamErr)
		ct.onRequest(req(partial, chunk, true))
		endSpan(ct.parentCtx, nil)

		want := []uploadChunkSpanInfo{
			{Number: 1, Offset: 0, SizeBytes: partial},
			{Number: 1, Offset: partial, SizeBytes: chunk, Failed: true, ErrorType: "UNAVAILABLE"},
		}
		if diff := cmp.Diff(want, extractAndVerifyUploadChunkSpans(t, te.Spans())); diff != "" {
			t.Errorf("%s spans mismatch (-want +got):\n%s", uploadChunkSpanName, diff)
		}
	})

	t.Run("continuation_of_unflushed_chunk", func(t *testing.T) {
		ct, te := newTestGRPCUploadChunkTracker(t, chunk)
		ct.onRequest(req(0, partial, false))
		// onEnd finishes chunk 1 before its flushing continuation arrives.
		ct.onEnd(streamErr)
		ct.onRequest(req(partial, chunk-partial, true))
		ct.onRequest(req(chunk, chunk, true))
		endSpan(ct.parentCtx, nil)

		want := []uploadChunkSpanInfo{
			{Number: 1, Offset: 0, SizeBytes: partial, Failed: true, ErrorType: "UNAVAILABLE"},
			{Number: 2, Offset: chunk, SizeBytes: chunk, Failed: true, ErrorType: "UNAVAILABLE"},
		}
		if diff := cmp.Diff(want, extractAndVerifyUploadChunkSpans(t, te.Spans())); diff != "" {
			t.Errorf("%s spans mismatch (-want +got):\n%s", uploadChunkSpanName, diff)
		}
	})

	t.Run("after_empty_flush", func(t *testing.T) {
		ct, te := newTestGRPCUploadChunkTracker(t, chunk)
		ct.onRequest(req(0, partial, false))
		ct.onRequest(&storagepb.BidiWriteObjectRequest{WriteOffset: partial, Flush: true})
		ct.onResponse(&storagepb.BidiWriteObjectResponse{
			WriteStatus: &storagepb.BidiWriteObjectResponse_PersistedSize{PersistedSize: partial},
		})
		ct.onEnd(streamErr)
		ct.onRequest(req(partial, chunk, true))
		endSpan(ct.parentCtx, nil)

		want := []uploadChunkSpanInfo{
			{Number: 1, Offset: 0, SizeBytes: partial},
			{Number: 1, Offset: partial, SizeBytes: chunk, Failed: true, ErrorType: "UNAVAILABLE"},
		}
		if diff := cmp.Diff(want, extractAndVerifyUploadChunkSpans(t, te.Spans())); diff != "" {
			t.Errorf("%s spans mismatch (-want +got):\n%s", uploadChunkSpanName, diff)
		}
	})

	t.Run("confirmed_before_end", func(t *testing.T) {
		ct, te := newTestGRPCUploadChunkTracker(t, chunk)
		ct.onResponse(&storagepb.BidiWriteObjectResponse{
			WriteStatus: &storagepb.BidiWriteObjectResponse_PersistedSize{PersistedSize: partial},
		})
		ct.onEnd(streamErr)
		ct.onRequest(req(0, partial, true))
		endSpan(ct.parentCtx, nil)

		want := []uploadChunkSpanInfo{
			{Number: 1, Offset: 0, SizeBytes: partial},
		}
		if diff := cmp.Diff(want, extractAndVerifyUploadChunkSpans(t, te.Spans())); diff != "" {
			t.Errorf("%s spans mismatch (-want +got):\n%s", uploadChunkSpanName, diff)
		}
	})
}

func newHTTPChunkTraceTestServer(t *testing.T, failOffset int64, failStatus int) *httptest.Server {
	t.Helper()
	var mu sync.Mutex
	var failedOnce bool
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		if r.URL.Query().Get("uploadType") == "resumable" && r.Header.Get("Content-Range") == "" {
			w.Header().Set("Location", srv.URL+"/upload?upload_id=test-session")
			w.WriteHeader(http.StatusOK)
			return
		}
		if cr := r.Header.Get("Content-Range"); cr != "" {
			mu.Lock()
			if failOffset > 0 && !failedOnce && strings.HasPrefix(cr, fmt.Sprintf("bytes %d-", failOffset)) {
				failedOnce = true
				mu.Unlock()
				w.WriteHeader(failStatus)
				return
			}
			mu.Unlock()
			if strings.HasSuffix(cr, "/*") {
				w.Header().Set("X-Http-Status-Code-Override", "308")
				w.WriteHeader(http.StatusOK)
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"name":"object","bucket":"bucket"}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

type staticAuthTokenProvider struct {
	token *auth.Token
	err   error
}

func (s *staticAuthTokenProvider) Token(ctx context.Context) (*auth.Token, error) {
	return s.token, s.err
}

func findSpansByName(spans tracetest.SpanStubs, name string) tracetest.SpanStubs {
	var matched tracetest.SpanStubs
	for _, s := range spans {
		if s.Name == name {
			matched = append(matched, s)
		}
	}
	return matched
}

func TestWrapAuthCredentialsForTracing(t *testing.T) {
	if wrapAuthCredentialsForTracing(nil) != nil {
		t.Errorf("expected nil when c is nil")
	}
	c := &auth.Credentials{}
	if wrapAuthCredentialsForTracing(c) != c {
		t.Errorf("expected original credentials when TokenProvider is nil")
	}
	c.TokenProvider = &staticAuthTokenProvider{token: &auth.Token{Value: "fake-token"}}
	wrapped := wrapAuthCredentialsForTracing(c)
	if wrapped == c {
		t.Errorf("expected a new copy of credentials, got original")
	}
	if _, ok := wrapped.TokenProvider.(*tracedTokenProvider); !ok {
		t.Errorf("expected TokenProvider to be *tracedTokenProvider")
	}
	wrapped2 := wrapAuthCredentialsForTracing(wrapped)
	if wrapped2 != wrapped {
		t.Errorf("expected original wrapped credentials on double wrap")
	}
	metricsWrapped := wrapAuthCredentials(wrapped, &clientMetrics{})
	if wrapAuthCredentialsForTracing(metricsWrapped) != metricsWrapped {
		t.Errorf("expected original credentials when already wrapped inside metricsTokenProvider")
	}
}

func TestTracedTokenProviderSpan(t *testing.T) {
	ctx := context.Background()
	te := testutil.NewOpenTelemetryTestExporter()
	t.Cleanup(func() {
		te.Unregister(ctx)
	})
	t.Setenv("GO_STORAGE_DEV_OTEL_TRACING", "true")

	creds := wrapAuthCredentialsForTracing(&auth.Credentials{
		TokenProvider: &staticAuthTokenProvider{token: &auth.Token{Value: "fake-token"}},
	})

	parentCtx, parentSpan := startSpan(ctx, "Object.Writer")
	tok, err := creds.Token(parentCtx)
	endSpan(parentCtx, nil)
	if err != nil {
		t.Fatalf("creds.Token: %v", err)
	}
	if tok.Value != "fake-token" {
		t.Fatalf("got access token %q, want %q", tok.Value, "fake-token")
	}

	const wantSpanName = "cloud.google.com/go/storage.Auth.RefreshAccessToken"
	authSpans := findSpansByName(te.Spans(), wantSpanName)
	if len(authSpans) != 1 {
		t.Fatalf("expected 1 %q span, got %d", wantSpanName, len(authSpans))
	}
	if got, want := authSpans[0].Parent.SpanID(), parentSpan.SpanContext().SpanID(); got != want {
		t.Errorf("got parent span ID %v, want %v", got, want)
	}
}

func TestTracedTokenProviderError(t *testing.T) {
	ctx := context.Background()
	te := testutil.NewOpenTelemetryTestExporter()
	t.Cleanup(func() {
		te.Unregister(ctx)
	})
	t.Setenv("GO_STORAGE_DEV_OTEL_TRACING", "true")

	wantErr := errors.New("token refresh failed")
	creds := wrapAuthCredentialsForTracing(&auth.Credentials{
		TokenProvider: &staticAuthTokenProvider{err: wantErr},
	})

	parentCtx, _ := startSpan(ctx, "Object.Writer")
	_, err := creds.Token(parentCtx)
	endSpan(parentCtx, nil)
	if !errors.Is(err, wantErr) {
		t.Fatalf("got err %v, want %v", err, wantErr)
	}

	const wantSpanName = "cloud.google.com/go/storage.Auth.RefreshAccessToken"
	authSpans := findSpansByName(te.Spans(), wantSpanName)
	if len(authSpans) != 1 {
		t.Fatalf("expected 1 %q span, got %d", wantSpanName, len(authSpans))
	}
	span := authSpans[0]
	if span.Status.Code != otcodes.Error {
		t.Errorf("got span status code %v, want %v", span.Status.Code, otcodes.Error)
	}
	if span.Status.Description != wantErr.Error() {
		t.Errorf("got span status description %q, want %q", span.Status.Description, wantErr.Error())
	}
	hasExceptionEvent := false
	for _, ev := range span.Events {
		if ev.Name == "exception" {
			hasExceptionEvent = true
			break
		}
	}
	if !hasExceptionEvent {
		t.Errorf("expected exception event on error span, got events: %+v", span.Events)
	}
}

func TestTracedTokenProviderCacheHit(t *testing.T) {
	ctx := context.Background()
	te := testutil.NewOpenTelemetryTestExporter()
	t.Cleanup(func() {
		te.Unregister(ctx)
	})
	t.Setenv("GO_STORAGE_DEV_OTEL_TRACING", "true")

	cachedTok := &auth.Token{Value: "cached-token"}
	provider := &staticAuthTokenProvider{token: cachedTok}
	creds := wrapAuthCredentialsForTracing(&auth.Credentials{
		TokenProvider: provider,
	})
	parentCtx, _ := startSpan(ctx, "Object.Writer")
	t.Cleanup(func() { endSpan(parentCtx, nil) })

	// First fetch obtains a new token -> emits 1 span.
	if _, err := creds.Token(parentCtx); err != nil {
		t.Fatalf("first creds.Token: %v", err)
	}
	const wantSpanName = "cloud.google.com/go/storage.Auth.RefreshAccessToken"
	if got := len(findSpansByName(te.Spans(), wantSpanName)); got != 1 {
		t.Fatalf("after first fetch: expected 1 %q span, got %d", wantSpanName, got)
	}

	// Second fetch returns the same *auth.Token pointer (cache hit) -> no new span.
	if _, err := creds.Token(parentCtx); err != nil {
		t.Fatalf("second creds.Token: %v", err)
	}
	if got := len(findSpansByName(te.Spans(), wantSpanName)); got != 1 {
		t.Fatalf("after cache hit: expected 1 %q span, got %d", wantSpanName, got)
	}

	// Third fetch returns a newly refreshed *auth.Token pointer -> emits a 2nd span.
	provider.token = &auth.Token{Value: "refreshed-token"}
	if _, err := creds.Token(parentCtx); err != nil {
		t.Fatalf("third creds.Token: %v", err)
	}
	if got := len(findSpansByName(te.Spans(), wantSpanName)); got != 2 {
		t.Fatalf("after refresh: expected 2 %q spans, got %d", wantSpanName, got)
	}
}

func TestHTTPClientAuthTracingWithMetrics(t *testing.T) {
	ctx := context.Background()
	te := testutil.NewOpenTelemetryTestExporter()
	t.Cleanup(func() {
		te.Unregister(ctx)
	})
	t.Setenv("GO_STORAGE_DEV_OTEL_TRACING", "true")
	t.Setenv("STORAGE_EMULATOR_HOST", "")

	mr := sdkmetric.NewManualReader()
	meterProvider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(mr))
	t.Cleanup(func() {
		_ = meterProvider.Shutdown(ctx)
	})

	baseProvider := &staticAuthTokenProvider{token: &auth.Token{Value: "fake-token"}}
	baseCreds := &auth.Credentials{TokenProvider: baseProvider}
	client, err := NewClient(ctx,
		option.WithAuthCredentials(baseCreds),
		withOtelMetrics(),
		withOtelDebugMetrics(),
		withMeterProvider(meterProvider),
	)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() {
		_ = client.Close()
	})

	// Caller-owned credentials must not be mutated by client construction.
	if baseCreds.TokenProvider != auth.TokenProvider(baseProvider) {
		t.Errorf("caller-owned credentials were mutated: got TokenProvider %T, want %T", baseCreds.TokenProvider, baseProvider)
	}

	var hc *httpStorageClient
	switch tc := client.tc.(type) {
	case *metricsStorageClient:
		hc = tc.storageClient.(*httpStorageClient)
	case *httpStorageClient:
		hc = tc
	default:
		t.Fatalf("unexpected storageClient type: %T", client.tc)
	}
	if hc.creds == baseCreds {
		t.Errorf("httpStorageClient.creds aliases caller-owned credentials; want a clone")
	}
	// The HTTP transport built in NewClient must observe the wrapped provider.
	if client.creds != hc.creds {
		t.Errorf("NewClient creds (%p) and httpStorageClient creds (%p) must be the same clone", client.creds, hc.creds)
	}
	parentCtx, _ := startSpan(ctx, "Bucket.Attrs")
	_, err = hc.creds.Token(parentCtx)
	endSpan(parentCtx, nil)
	if err != nil {
		t.Fatalf("hc.creds.Token: %v", err)
	}

	const wantSpanName = "cloud.google.com/go/storage.Auth.RefreshAccessToken"
	authSpans := findSpansByName(te.Spans(), wantSpanName)
	if len(authSpans) != 1 {
		t.Fatalf("expected exactly 1 %q span per fetch with metrics+tracing enabled, got %d", wantSpanName, len(authSpans))
	}
}

func TestTracedTokenProviderDevTracingDisabled(t *testing.T) {
	ctx := context.Background()
	te := testutil.NewOpenTelemetryTestExporter()
	t.Cleanup(func() {
		te.Unregister(ctx)
	})
	t.Setenv("GO_STORAGE_DEV_OTEL_TRACING", "false")
	t.Setenv("STORAGE_EMULATOR_HOST", "")

	baseCreds := &auth.Credentials{
		TokenProvider: &staticAuthTokenProvider{token: &auth.Token{Value: "fake-token"}},
	}
	sc, err := newHTTPStorageClient(ctx, withClientOptions(
		option.WithAuthCredentials(baseCreds),
	))
	if err != nil {
		t.Fatalf("newHTTPStorageClient: %v", err)
	}
	t.Cleanup(func() {
		_ = sc.Close()
	})

	hc := sc.(*httpStorageClient)
	tok, err := hc.creds.Token(ctx)
	if err != nil {
		t.Fatalf("hc.creds.Token: %v", err)
	}
	if tok.Value != "fake-token" {
		t.Fatalf("got access token %q, want %q", tok.Value, "fake-token")
	}

	const wantSpanName = "cloud.google.com/go/storage.Auth.RefreshAccessToken"
	if got := len(findSpansByName(te.Spans(), wantSpanName)); got > 0 {
		t.Fatalf("expected 0 %q spans when dev tracing is disabled, got %d", wantSpanName, got)
	}
}

func TestTracedTokenProviderRequiresRecordingSpan(t *testing.T) {
	ctx := context.Background()
	te := testutil.NewOpenTelemetryTestExporter()
	t.Cleanup(func() {
		te.Unregister(ctx)
	})
	t.Setenv("GO_STORAGE_DEV_OTEL_TRACING", "true")

	provider := &staticAuthTokenProvider{token: &auth.Token{Value: "first-token"}}
	creds := wrapAuthCredentialsForTracing(&auth.Credentials{
		TokenProvider: provider,
	})
	const wantSpanName = "cloud.google.com/go/storage.Auth.RefreshAccessToken"

	// A fetch without a recording span in ctx, such as the auth library's
	// background refresh of a stale token, emits no span.
	if _, err := creds.Token(ctx); err != nil {
		t.Fatalf("creds.Token without span: %v", err)
	}
	if got := len(findSpansByName(te.Spans(), wantSpanName)); got != 0 {
		t.Fatalf("without a recording span: expected 0 %q spans, got %d", wantSpanName, got)
	}

	parentCtx, parentSpan := startSpan(ctx, "Object.Reader")
	t.Cleanup(func() { endSpan(parentCtx, nil) })

	// The token obtained above was still tracked, so returning it again
	// under a recording span is a cache hit and emits no span.
	if _, err := creds.Token(parentCtx); err != nil {
		t.Fatalf("creds.Token cache hit: %v", err)
	}
	if got := len(findSpansByName(te.Spans(), wantSpanName)); got != 0 {
		t.Fatalf("after cache hit: expected 0 %q spans, got %d", wantSpanName, got)
	}

	// A new token under a recording span emits a child span.
	provider.token = &auth.Token{Value: "second-token"}
	if _, err := creds.Token(parentCtx); err != nil {
		t.Fatalf("creds.Token with span: %v", err)
	}
	authSpans := findSpansByName(te.Spans(), wantSpanName)
	if len(authSpans) != 1 {
		t.Fatalf("with a recording span: expected 1 %q span, got %d", wantSpanName, len(authSpans))
	}
	if got, want := authSpans[0].Parent.SpanID(), parentSpan.SpanContext().SpanID(); got != want {
		t.Errorf("got parent span ID %v, want %v", got, want)
	}
}

func TestStorageTraceRPCSystemNameAttribute(t *testing.T) {
	t.Setenv(storageOtelTracingDevVar, "true")
	// Disable the bucket metadata cache so no background fetch shares the
	// mock transport or emits extra spans.
	t.Setenv(storageBucketMetadataDisabledVar, "true")

	const bucket = "my-bucket"
	rangeParams := &newRangeReaderParams{
		bucket: bucket,
		object: "my-object",
	}

	// newHTTPClient returns a client built by NewClient whose requests fail
	// immediately via the mock transport.
	newHTTPClient := func(t *testing.T) *Client {
		return mockClient(t, &mockTransport{})
	}
	// newGRPCClient returns a client built by NewGRPCClient pointing at an
	// unreachable endpoint, so requests fail fast without network access.
	newGRPCClient := func(t *testing.T, ctx context.Context) *Client {
		c, err := NewGRPCClient(ctx,
			option.WithEndpoint("localhost:1"),
			option.WithoutAuthentication(),
			option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())),
		)
		if err != nil {
			t.Fatalf("NewGRPCClient: %v", err)
		}
		t.Cleanup(func() { c.Close() })
		return c
	}

	tests := []struct {
		name     string // Test name; defaults to spanName.
		spanName string
		op       func(t *testing.T, ctx context.Context)
		want     string // "" means the attribute must not be set.
	}{
		{
			name:     "HTTP operation span",
			spanName: "Bucket.Attrs",
			op: func(t *testing.T, ctx context.Context) {
				newHTTPClient(t).Bucket(bucket).Retryer(WithPolicy(RetryNever)).Attrs(ctx)
			},
			want: "http",
		},
		{
			name:     "gRPC operation span",
			spanName: "Bucket.Attrs",
			op: func(t *testing.T, ctx context.Context) {
				newGRPCClient(t, ctx).Bucket(bucket).Retryer(WithPolicy(RetryNever)).Attrs(ctx)
			},
			want: "grpc",
		},
		{
			spanName: "httpStorageClient.ObjectsListCall",
			op: func(t *testing.T, ctx context.Context) {
				newHTTPClient(t).Bucket(bucket).Retryer(WithPolicy(RetryNever)).Objects(ctx, nil).Next()
			},
			want: "http",
		},
		{
			spanName: "grpcStorageClient.ObjectsListCall",
			op: func(t *testing.T, ctx context.Context) {
				newGRPCClient(t, ctx).Bucket(bucket).Retryer(WithPolicy(RetryNever)).Objects(ctx, nil).Next()
			},
			want: "grpc",
		},
		{
			spanName: "httpStorageClient.NewRangeReader",
			op: func(t *testing.T, ctx context.Context) {
				hc := &httpStorageClient{
					settings: &settings{},
					config:   &storageConfig{},
				}
				canceledCtx, cancel := context.WithCancel(ctx)
				cancel()
				hc.NewRangeReader(canceledCtx, rangeParams)
			},
			want: "http",
		},
		{
			spanName: "grpcStorageClient.NewRangeReader",
			op: func(t *testing.T, ctx context.Context) {
				gc := &grpcStorageClient{
					settings: &settings{},
					config:   &storageConfig{grpcBidiReads: true},
				}
				canceledCtx, cancel := context.WithCancel(ctx)
				cancel()
				gc.NewRangeReader(canceledCtx, rangeParams)
			},
			want: "grpc",
		},
		{
			spanName: "grpcStorageClient.NewRangeReaderReadObject",
			op: func(t *testing.T, ctx context.Context) {
				gc := &grpcStorageClient{
					settings: &settings{},
					config:   &storageConfig{grpcBidiReads: false},
				}
				canceledCtx, cancel := context.WithCancel(ctx)
				cancel()
				gc.NewRangeReader(canceledCtx, rangeParams)
			},
			want: "grpc",
		},
		{
			name:     "dev tracing disabled omits attribute",
			spanName: "Bucket.Attrs",
			op: func(t *testing.T, ctx context.Context) {
				t.Setenv(storageOtelTracingDevVar, "false")
				newHTTPClient(t).Bucket(bucket).Retryer(WithPolicy(RetryNever)).Attrs(ctx)
			},
			want: "",
		},
		{
			name:     "zero-value rpcSystem omits attribute",
			spanName: "Bucket.Attrs",
			op: func(t *testing.T, ctx context.Context) {
				sCtx, _ := startSpanWithBucket(ctx, &Client{}, bucket, "Bucket.Attrs")
				endSpan(sCtx, nil)
			},
			want: "",
		},
	}

	for _, tc := range tests {
		name := tc.name
		if name == "" {
			name = tc.spanName
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			te := testutil.NewOpenTelemetryTestExporter()
			t.Cleanup(func() {
				te.Unregister(ctx)
			})

			tc.op(t, ctx)

			got, ok := spanStringAttribute(t, te.Spans(), tc.spanName, rpcSystemNameKey)
			switch {
			case tc.want == "" && ok:
				t.Errorf("%s: %s = %q, want attribute absent", tc.spanName, rpcSystemNameKey, got)
			case tc.want != "" && got != tc.want:
				t.Errorf("%s: %s = %q (present: %v), want %q", tc.spanName, rpcSystemNameKey, got, ok, tc.want)
			}
		})
	}
}

// spanStringAttribute returns the string value of attribute key on the span
// named spanName and whether the attribute is set. It fails the test if no
// such span was recorded.
func spanStringAttribute(t *testing.T, spans tracetest.SpanStubs, spanName string, key attribute.Key) (string, bool) {
	t.Helper()
	for _, s := range spans {
		if s.Name != appendPackageName(spanName) {
			continue
		}
		for _, attr := range s.Attributes {
			if attr.Key == key {
				return attr.Value.AsString(), true
			}
		}
		return "", false
	}
	t.Fatalf("span %q not found", spanName)
	return "", false
}

func TestRecordUploadID(t *testing.T) {
	const uploadID = "AJjja9aXX4R20FIZ2ddLnYddhJmD9Xm_Y2B_NEu5G2a6PzJiGRgPKLp6hEQpM"
	location := func(query string) http.Header {
		return http.Header{"Location": {"https://storage.googleapis.com/upload/storage/v1/b/my-bucket/o?" + query}}
	}

	tests := []struct {
		name          string
		devTracingOff bool
		record        func(ctx context.Context)
		wantUploadID  string
	}{
		{
			name:         "direct ID",
			record:       func(ctx context.Context) { recordUploadID(ctx, uploadID) },
			wantUploadID: uploadID,
		},
		{
			name:   "empty ID",
			record: func(ctx context.Context) { recordUploadID(ctx, "") },
		},
		{
			name: "header with upload_id",
			record: func(ctx context.Context) {
				recordUploadIDFromHeader(ctx, location("uploadType=resumable&upload_id="+uploadID))
			},
			wantUploadID: uploadID,
		},
		{
			name:   "header without upload_id",
			record: func(ctx context.Context) { recordUploadIDFromHeader(ctx, location("uploadType=resumable")) },
		},
		{
			name:   "unparseable Location",
			record: func(ctx context.Context) { recordUploadIDFromHeader(ctx, http.Header{"Location": {"://bad-url"}}) },
		},
		{
			name:   "nil header",
			record: func(ctx context.Context) { recordUploadIDFromHeader(ctx, nil) },
		},
		{
			name: "trackingTransport records ID from response",
			record: func(ctx context.Context) {
				mock := &mockTransport{}
				mock.addResult(&http.Response{Status: "200 OK", Header: location("upload_id=" + uploadID)}, nil)
				req, err := http.NewRequestWithContext(ctx, "POST", "https://storage.googleapis.com/upload/storage/v1/b/my-bucket/o?uploadType=resumable", nil)
				if err != nil {
					t.Fatalf("NewRequestWithContext: %v", err)
				}
				if _, err := (&trackingTransport{base: mock}).RoundTrip(req); err != nil {
					t.Fatalf("RoundTrip: %v", err)
				}
			},
			wantUploadID: uploadID,
		},
		{
			name:          "dev tracing off",
			devTracingOff: true,
			record:        func(ctx context.Context) { recordUploadID(ctx, uploadID) },
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			te := testutil.NewOpenTelemetryTestExporter()
			t.Cleanup(func() {
				te.Unregister(ctx)
			})
			// TODO: Remove setting development env var upon launch.
			t.Setenv(storageOtelTracingDevVar, strconv.FormatBool(!tc.devTracingOff))

			ctx, _ = startSpan(ctx, "Object.Writer")
			tc.record(ctx)
			endSpan(ctx, nil)

			if tc.devTracingOff {
				for _, s := range te.Spans() {
					for _, a := range s.Attributes {
						if a.Key == "gcp.storage.upload.id" {
							t.Errorf("span %s has gcp.storage.upload.id when dev tracing is disabled", s.Name)
						}
					}
				}
				return
			}
			var wantAttrs []attribute.KeyValue
			if tc.wantUploadID != "" {
				wantAttrs = append(wantAttrs, attribute.String("gcp.storage.upload.id", tc.wantUploadID))
			}
			verifySingleSpanAttributes(t, te.Spans(), wantAttrs)
		})
	}
}

// fakeResumableUploadServer is a minimal in-memory Storage gRPC server used to
// exercise gRPCResumableBidiWriteBufferSender.connect.
type fakeResumableUploadServer struct {
	storagepb.UnimplementedStorageServer
	uploadID string
}

func (s *fakeResumableUploadServer) StartResumableWrite(context.Context, *storagepb.StartResumableWriteRequest) (*storagepb.StartResumableWriteResponse, error) {
	return &storagepb.StartResumableWriteResponse{UploadId: s.uploadID}, nil
}

func (s *fakeResumableUploadServer) QueryWriteStatus(context.Context, *storagepb.QueryWriteStatusRequest) (*storagepb.QueryWriteStatusResponse, error) {
	return &storagepb.QueryWriteStatusResponse{
		WriteStatus: &storagepb.QueryWriteStatusResponse_PersistedSize{PersistedSize: 0},
	}, nil
}

func (s *fakeResumableUploadServer) BidiWriteObject(stream storagepb.Storage_BidiWriteObjectServer) error {
	for {
		if _, err := stream.Recv(); err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
	}
}

// newFakeResumableUploadGAPICClient starts fake on an in-memory listener and
// returns a GAPIC client connected to it.
func newFakeResumableUploadGAPICClient(ctx context.Context, t *testing.T, fake *fakeResumableUploadServer) *gapic.Client {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer()
	storagepb.RegisterStorageServer(srv, fake)
	go srv.Serve(lis)
	t.Cleanup(srv.Stop)

	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatalf("grpc.NewClient: %v", err)
	}
	raw, err := gapic.NewClient(ctx, option.WithGRPCConn(conn))
	if err != nil {
		t.Fatalf("gapic.NewClient: %v", err)
	}
	t.Cleanup(func() { raw.Close() })
	return raw
}

func TestGRPCResumableBidiWriteBufferSenderConnectUploadID(t *testing.T) {
	const sampleUploadID = "AJjja9aXX4R20FIZ2ddLnYddhJmD9Xm_Y2B_NEu5G2a6PzJiGRgPKLp6hEQpM"
	spanName := "Object.Writer"

	tests := []struct {
		name   string
		sender func(raw *gapic.Client) *gRPCResumableBidiWriteBufferSender
	}{
		{
			name: "New upload records upload.id from StartResumableWrite",
			sender: func(raw *gapic.Client) *gRPCResumableBidiWriteBufferSender {
				return &gRPCResumableBidiWriteBufferSender{
					raw:               raw,
					bucket:            "my-bucket",
					startWriteRequest: &storagepb.StartResumableWriteRequest{},
				}
			},
		},
		{
			name: "Resumed upload records existing upload.id",
			sender: func(raw *gapic.Client) *gRPCResumableBidiWriteBufferSender {
				return &gRPCResumableBidiWriteBufferSender{
					raw:    raw,
					bucket: "my-bucket",
					upid:   sampleUploadID,
				}
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			te := testutil.NewOpenTelemetryTestExporter()
			t.Cleanup(func() {
				te.Unregister(ctx)
			})

			// TODO: Remove setting development env var upon launch.
			t.Setenv(storageOtelTracingDevVar, "true")

			raw := newFakeResumableUploadGAPICClient(ctx, t, &fakeResumableUploadServer{uploadID: sampleUploadID})
			s := tc.sender(raw)

			requests := make(chan gRPCBidiWriteRequest)
			completions := make(chan gRPCBidiWriteCompletion, 1)
			cs := gRPCBufSenderChans{
				requests:    requests,
				requestAcks: make(chan struct{}, 1),
				completions: completions,
			}

			ctx, _ = startSpan(ctx, spanName)
			s.connect(ctx, cs)
			// Close the request channel so the stream shuts down, then drain
			// completions until connect's goroutines close the channel.
			close(requests)
			for range completions {
			}
			if err := s.err(); err != nil {
				t.Fatalf("connect: %v", err)
			}
			endSpan(ctx, nil)

			spans := te.Spans()
			if len(spans) != 1 {
				t.Fatalf("expected one span, got %d", len(spans))
			}
			wantSpan := createWantSpanStub(spanName, append(getCommonAttributes(), attribute.String("gcp.storage.upload.id", sampleUploadID)))
			opts := []cmp.Option{
				cmp.Comparer(spanAttributesComparer),
			}
			if diff := testutil.Diff(spans[0], wantSpan, opts...); diff != "" {
				t.Errorf("diff: -got, +want:\n%s\n", diff)
			}
		})
	}
}

// contextStream is a grpc.ClientStream that only provides a context, which is
// all streamPayloadAttempt uses.
type contextStream struct {
	grpc.ClientStream
	ctx context.Context
}

func (s contextStream) Context() context.Context { return s.ctx }

// TestAttemptStatsHandlerPayload feeds the messages of one gRPC attempt to
// attemptStatsHandler and streamPayloadAttempt and checks the attempt span.
func TestAttemptStatsHandlerPayload(t *testing.T) {
	t.Setenv(storageOtelTracingDevVar, "true")
	type wreq = storagepb.BidiWriteObjectRequest
	data := func(n int) *storagepb.BidiWriteObjectRequest_ChecksummedData {
		return &storagepb.BidiWriteObjectRequest_ChecksummedData{ChecksummedData: &storagepb.ChecksummedData{Content: make([]byte, n)}}
	}
	// bidi returns a BidiReadObjectRequest for ranges at offsets, which is the
	// first request of its stream if first is set.
	bidi := func(first bool, offsets ...int64) *storagepb.BidiReadObjectRequest {
		req := &storagepb.BidiReadObjectRequest{}
		if first {
			req.ReadObjectSpec = &storagepb.BidiReadObjectSpec{}
		}
		for _, o := range offsets {
			req.ReadRanges = append(req.ReadRanges, &storagepb.ReadRange{ReadOffset: o})
		}
		return req
	}
	for _, tc := range []struct {
		name string
		msgs []any    // Requests sent, or int64 object bytes decoded from a response.
		want [2]int64 // (offset, size), -1 if absent.
	}{
		{"write", []any{&wreq{Data: data(100)}, &wreq{WriteOffset: 100, Data: data(50), FinishWrite: true}}, [2]int64{0, 150}},
		{"write starting mid-object", []any{&wreq{WriteOffset: 262144, Data: data(262144), Flush: true}}, [2]int64{262144, 262144}},
		{"write message without data is ignored", []any{&wreq{}, &wreq{WriteOffset: 10, Data: data(5)}}, [2]int64{10, 5}},
		{"write flush without data", []any{&wreq{WriteOffset: 7, Flush: true}}, [2]int64{7, 0}},
		{"write empty object", []any{&wreq{FinishWrite: true}}, [2]int64{0, 0}},
		{"write without data", []any{&wreq{}}, [2]int64{-1, -1}},
		{"read", []any{&storagepb.ReadObjectRequest{ReadOffset: 10}, int64(100), int64(50)}, [2]int64{10, 150}},
		{"bidi read", []any{bidi(true, 5), int64(10)}, [2]int64{5, 10}},
		// MultiRangeDownloader streams, which serve several ranges, record
		// only a size.
		{"multi-range request records no offset", []any{bidi(true, 40, 20), int64(30)}, [2]int64{-1, 30}},
		{"range added later records no offset", []any{bidi(true), bidi(false, 5), int64(10)}, [2]int64{-1, 10}},
		{"response without object data is ignored", []any{bidi(true, 5), int64(0)}, [2]int64{5, 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			te := testutil.NewOpenTelemetryTestExporter()
			t.Cleanup(func() { te.Unregister(ctx) })
			ctx, span := tracer().Start(ctx, "attempt")
			ctx = context.WithValue(ctx, payloadAttemptKey, &payloadAttempt{span: span})
			for _, m := range tc.msgs {
				if n, ok := m.(int64); ok {
					if pa, ok := streamPayloadAttempt(contextStream{ctx: ctx}); ok {
						pa.add(n)
					}
				} else {
					attemptStatsHandler{}.HandleRPC(ctx, &stats.OutPayload{Client: true, Payload: m})
				}
			}
			span.End()
			if got := payloadAttrs(te.Spans()[0].Attributes); got != tc.want {
				t.Errorf("got (offset, size) %v, want %v", got, tc.want)
			}
		})
	}
}

func TestBufferSliceLen(t *testing.T) {
	bufs := mem.BufferSlice{mem.SliceBuffer(make([]byte, 3)), mem.SliceBuffer(make([]byte, 4)), mem.SliceBuffer(make([]byte, 5))}
	for _, tc := range []struct {
		startBuf, endBuf int
		startOff, endOff uint64
		want             int64
	}{
		{0, 0, 1, 3, 2}, // Within one buffer.
		{0, 2, 1, 2, 8}, // Across three buffers: 2 + 4 + 2.
		{1, 3, 0, 0, 9}, // Ends with the last buffer: 4 + 5.
		{0, 0, 0, 0, 0}, // No data.
	} {
		if got := bufferSliceLen(bufs, tc.startBuf, tc.startOff, tc.endBuf, tc.endOff); got != tc.want {
			t.Errorf("bufferSliceLen(%d:%d, %d:%d) = %d, want %d", tc.startBuf, tc.startOff, tc.endBuf, tc.endOff, got, tc.want)
		}
	}
}

func TestParseUploadContentRangeOffset(t *testing.T) {
	for _, tc := range []struct {
		cr     string
		offset int64
		ok     bool
	}{
		{"bytes 0-9/100", 0, true},
		{"bytes 10-19/*", 10, true},
		{"bytes */100", 100, true},
		{"bytes */*", 0, false},
		{"bytes 100/200", 0, false},
		{"bytes */-5", 0, false},
		{"garbage", 0, false},
	} {
		if offset, ok := parseUploadContentRangeOffset(tc.cr); offset != tc.offset || ok != tc.ok {
			t.Errorf("parseUploadContentRangeOffset(%q) = (%d, %v), want (%d, %v)", tc.cr, offset, ok, tc.offset, tc.ok)
		}
	}
}

// TestPayloadTracing checks the payload attributes of the transport attempt
// spans of uploads and reads, over gRPC against a fake server and over HTTP
// with canned responses through a real otelhttp transport.
func TestPayloadTracing(t *testing.T) {
	const chunk = googleapi.MinUploadChunkSize // 256 KiB.
	ctx := context.Background()

	grpcClient := func(srv *retryAttemptTestServer, opts ...option.ClientOption) func(*testing.T) *Client {
		return func(t *testing.T) *Client {
			return newTestTraceGRPCClient(t, srv, opts...)
		}
	}
	httpClient := func(opts []option.ClientOption, responses ...*http.Response) func(*testing.T) *Client {
		return func(t *testing.T) *Client {
			return newTestTraceHTTPClient(t, opts, responses...)
		}
	}
	untraced := func(client func(*testing.T) *Client) func(*testing.T) *Client {
		return func(t *testing.T) *Client {
			t.Setenv(storageOtelTracingDevVar, "false")
			return client(t)
		}
	}
	body := func(n int) io.ReadCloser { return bodyReader(strings.Repeat("a", n)) }
	object := func(size int) *http.Response {
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: bodyReader(fmt.Sprintf(`{"bucket":"bucket","name":"object","size":"%d"}`, size))}
	}
	session := func() *http.Response {
		return &http.Response{StatusCode: 200, Header: http.Header{"Location": {"https://example.com/upload?uploadType=resumable&upload_id=abc"}}, Body: bodyReader("")}
	}
	incomplete := func() *http.Response {
		return &http.Response{StatusCode: 200, Header: http.Header{"X-Http-Status-Code-Override": {"308"}}, Body: bodyReader("")}
	}

	write := func(chunkSize, size int) func(*testing.T, *Client) {
		return func(t *testing.T, c *Client) {
			w := c.Bucket("bucket").Object("object").NewWriter(ctx)
			w.ChunkSize = chunkSize
			w.DisableAutoChecksum = true // The HTTP responses carry no checksum.
			if _, err := w.Write(make([]byte, size)); err != nil {
				t.Fatalf("Write: %v", err)
			}
			if err := w.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
		}
	}
	readRange := func(offset, length, wantN int64) func(*testing.T, *Client) {
		return func(t *testing.T, c *Client) {
			r, err := c.Bucket("bucket").Object("object").NewRangeReader(ctx, offset, length)
			if err != nil {
				t.Fatalf("NewRangeReader: %v", err)
			}
			defer r.Close()
			if n, err := io.Copy(io.Discard, r); err != nil || n != wantN {
				t.Fatalf("read %d bytes, err %v; want %d bytes", n, err, wantN)
			}
		}
	}
	read := readRange(10, 20, 20)
	multiRangeRead := func(t *testing.T, c *Client) {
		mrd, err := c.Bucket("bucket").Object("object").NewMultiRangeDownloader(ctx)
		if err != nil {
			t.Fatalf("NewMultiRangeDownloader: %v", err)
		}
		var buf1, buf2 bytes.Buffer
		mrd.Add(&buf1, 0, 10, func(int64, int64, error) {})
		mrd.Add(&buf2, 20, 10, func(int64, int64, error) {})
		mrd.Wait()
		if err := mrd.Close(); err != nil {
			t.Fatalf("mrd.Close: %v", err)
		}
	}

	for _, tc := range []struct {
		name   string
		client func(*testing.T) *Client
		run    func(*testing.T, *Client)
		want   [][2]int64 // (offset, size) of each attempt span, sorted, -1 if absent.
	}{
		// The StartResumableWrite attempt is a unary RPC and carries no payload
		// attributes; both chunks and the final request are sent on one stream.
		{"grpc/resumable write", grpcClient(&retryAttemptTestServer{}), write(chunk, 2*chunk), [][2]int64{{-1, -1}, {0, 2 * chunk}}},
		// The response also carries the object metadata, which is not counted.
		{"grpc/range read", grpcClient(&retryAttemptTestServer{}), read, [][2]int64{{10, 20}}},
		{"grpc/bidi range read", grpcClient(&retryAttemptTestServer{}, WithGRPCBidiReads()), read, [][2]int64{{10, 20}}},
		// The failed attempt sent its request but received no object bytes.
		// The server's failure count is shared with GetBucket, which the
		// disabled bucket metadata fetch would otherwise call first.
		{"grpc/range read retried", grpcClient(&retryAttemptTestServer{failures: 1}), read, [][2]int64{{10, 0}, {10, 20}}},
		// Only the object data of the two ranges is counted, with no offset.
		{"grpc/multi-range read", grpcClient(&retryAttemptTestServer{}, WithGRPCBidiReads()), multiRangeRead, [][2]int64{{-1, 20}}},
		{"http/oneshot write", httpClient(nil, object(1000)), write(0, 1000), [][2]int64{{0, 1000}}},
		// The session start carries no object bytes, and the empty final
		// request ("bytes */N") starts at the object size.
		{"http/resumable write", httpClient(nil, session(), incomplete(), incomplete(), object(2*chunk)), write(chunk, 2*chunk),
			[][2]int64{{-1, -1}, {0, chunk}, {chunk, chunk}, {2 * chunk, 0}}},
		{"http/XML range read", httpClient(nil, partialResponse(10, 20, body(20))), read, [][2]int64{{10, 20}}},
		{"http/JSON range read", httpClient([]option.ClientOption{WithJSONReads()}, partialResponse(10, 20, body(20))), read, [][2]int64{{10, 20}}},
		{"http/suffix range read", httpClient(nil, partialResponse(85, 15, body(15))), readRange(-15, -1, 15), [][2]int64{{-15, 15}}},
		// Failed attempts serve no object bytes, as for gRPC.
		{"http/range read retried", httpClient(nil, &http.Response{StatusCode: 503, Body: body(0)}, partialResponse(10, 20, body(20))), read,
			[][2]int64{{10, 0}, {10, 20}}},
		// The response describes the whole object, which is not read.
		{"http/zero-length read", httpClient(nil, &http.Response{StatusCode: 200, ContentLength: 100, Body: body(100)}), readRange(10, 0, 0),
			[][2]int64{{10, 0}}},
		{"http/unknown-length read", httpClient(nil, &http.Response{StatusCode: 206, Header: http.Header{"Content-Range": {"bytes 10-29/100"}}, ContentLength: -1, Uncompressed: true, Body: body(20)}),
			read, [][2]int64{{10, -1}}},
		// Without the dev flag no span (the otelhttp attempt and the two
		// non-dev storage spans) carries payload attributes.
		{"http/untraced read", untraced(httpClient(nil, partialResponse(10, 20, body(20)))), read, [][2]int64{{-1, -1}, {-1, -1}, {-1, -1}}},
		// The read is reopened where the broken body stopped, under the
		// Object.Reader span; the first response still reports its full
		// Content-Length.
		{"http/range read reopened mid-body", httpClient(nil,
			partialResponse(10, 20, io.NopCloser(io.MultiReader(bytes.NewReader(make([]byte, 5)), iotest.ErrReader(io.ErrUnexpectedEOF)))),
			partialResponse(15, 15, body(15))), read, [][2]int64{{10, 20}, {15, 15}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			te := testutil.NewOpenTelemetryTestExporter()
			t.Cleanup(func() { te.Unregister(ctx) })
			t.Setenv(storageOtelTracingDevVar, "true")
			t.Setenv(storageBucketMetadataDisabledVar, "true")
			c := tc.client(t)
			tc.run(t, c)

			var got [][2]int64
			for _, s := range te.Spans() {
				// Attempt spans come from otelgrpc or otelhttp; of the storage
				// library's own spans, only Storage.UploadChunk spans
				// (checked by TestWriterUploadChunkSpans) carry payload
				// attributes.
				if s.InstrumentationScope.Name != defaultTracerName {
					got = append(got, payloadAttrs(s.Attributes))
				} else if attrs := payloadAttrs(s.Attributes); attrs != [2]int64{-1, -1} && s.Name != appendPackageName(uploadChunkSpanName) {
					t.Errorf("storage span %s has payload attributes %v", s.Name, attrs)
				}
			}
			// Spans are exported as they end, not in request order.
			slices.SortFunc(got, func(a, b [2]int64) int { return slices.Compare(a[:], b[:]) })
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("attempt span (offset, size) mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// readerSpanTestServer is a fake gRPC storage server that breaks stream 1
// mid-body, fails stream 2 with UNAVAILABLE, and succeeds on stream 3.
type readerSpanTestServer struct {
	storagepb.UnimplementedStorageServer

	mu           sync.Mutex
	calls        int
	userProjects [][]string
}

func (s *readerSpanTestServer) nextCall(ctx context.Context) int {
	md, _ := metadata.FromIncomingContext(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.userProjects = append(s.userProjects, slices.Clone(md.Get("x-goog-user-project")))
	s.calls++
	return s.calls
}

func (s *readerSpanTestServer) gotUserProjects() [][]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.userProjects)
}

func (s *readerSpanTestServer) ReadObject(req *storagepb.ReadObjectRequest, stream storagepb.Storage_ReadObjectServer) error {
	call := s.nextCall(stream.Context())
	if call == 2 {
		return status.Error(codes.Unavailable, "retry me")
	}
	const size = 100
	n := req.GetReadLimit()
	if n <= 0 {
		n = size - req.GetReadOffset()
	}
	chunk := func(n int64) *storagepb.ChecksummedData {
		data := make([]byte, n)
		crc := crc32.Checksum(data, crc32cTable)
		return &storagepb.ChecksummedData{Content: data, Crc32C: &crc}
	}
	first := &storagepb.ReadObjectResponse{
		ChecksummedData: chunk(n / 2),
		ContentRange:    &storagepb.ContentRange{Start: req.GetReadOffset(), End: req.GetReadOffset() + n, CompleteLength: size},
		Metadata:        &storagepb.Object{Bucket: "projects/_/buckets/bucket", Name: "object", Size: size, Generation: 1},
	}
	if err := stream.Send(first); err != nil {
		return err
	}
	if call == 1 {
		return status.Error(codes.Unavailable, "broken stream")
	}
	return stream.Send(&storagepb.ReadObjectResponse{ChecksummedData: chunk(n - n/2)})
}

func (s *readerSpanTestServer) BidiReadObject(stream storagepb.Storage_BidiReadObjectServer) error {
	req, err := stream.Recv()
	if err != nil {
		return err
	}
	call := s.nextCall(stream.Context())
	if call == 2 {
		return status.Error(codes.Unavailable, "retry me")
	}
	const size = 100
	r := req.GetReadRanges()[0]
	n := r.GetReadLength()
	if n <= 0 {
		n = size - r.GetReadOffset()
	}
	data := func(n int64, end bool) []*storagepb.ObjectRangeData {
		return []*storagepb.ObjectRangeData{{
			ChecksummedData: &storagepb.ChecksummedData{Content: make([]byte, n)},
			ReadRange:       &storagepb.ReadRange{ReadOffset: r.GetReadOffset(), ReadLength: n, ReadId: r.GetReadId()},
			RangeEnd:        end,
		}}
	}
	objMeta := &storagepb.Object{Bucket: "projects/_/buckets/bucket", Name: "object", Size: size, Generation: 1}
	if call == 1 {
		if err := stream.Send(&storagepb.BidiReadObjectResponse{Metadata: objMeta, ObjectDataRanges: data(n/2, false)}); err != nil {
			return err
		}
		return status.Error(codes.Unavailable, "broken stream")
	}
	return stream.Send(&storagepb.BidiReadObjectResponse{Metadata: objMeta, ObjectDataRanges: data(n, true)})
}

func newTestTraceHTTPClient(t *testing.T, opts []option.ClientOption, responses ...*http.Response) *Client {
	t.Helper()
	mock := &mockTransport{}
	for _, r := range responses {
		mock.addResult(r, nil)
	}
	c, err := NewClient(t.Context(), append(opts, option.WithHTTPClient(&http.Client{Transport: otelhttp.NewTransport(mock)}))...)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { c.Close() })
	c.SetRetry(WithBackoff(gax.Backoff{Initial: time.Millisecond, Max: time.Millisecond}))
	return c
}

func newTestTraceGRPCClient(t *testing.T, srv storagepb.StorageServer, opts ...option.ClientOption) *Client {
	t.Helper()
	startFakeStorageServer(t, srv)
	c, err := NewGRPCClient(t.Context(), opts...)
	if err != nil {
		t.Fatalf("NewGRPCClient: %v", err)
	}
	t.Cleanup(func() { c.Close() })
	c.SetRetry(WithBackoff(gax.Backoff{Initial: time.Millisecond, Max: time.Millisecond}))
	return c
}

func partialResponse(start, n int64, body io.ReadCloser) *http.Response {
	return &http.Response{StatusCode: http.StatusPartialContent, Header: http.Header{"Content-Range": {fmt.Sprintf("bytes %d-%d/100", start, start+n-1)}}, ContentLength: n, Body: body}
}

func singleSpan(t *testing.T, spans tracetest.SpanStubs, name string) tracetest.SpanStub {
	t.Helper()
	found := findSpans(spans, name)
	if len(found) != 1 {
		t.Fatalf("got %d %s spans, want 1", len(found), name)
	}
	return found[0]
}

func TestReaderSpanEndsOnClose(t *testing.T) {
	te := testutil.NewOpenTelemetryTestExporter()
	t.Cleanup(func() { te.Unregister(context.Background()) })
	t.Setenv(storageOtelTracingDevVar, "true")
	t.Setenv(storageBucketMetadataDisabledVar, "true")
	c := newTestTraceHTTPClient(t, nil, partialResponse(10, 20, bodyReader(strings.Repeat("a", 20))))

	r, err := c.Bucket("bucket").Object("object").NewRangeReader(t.Context(), 10, 20)
	if err != nil {
		t.Fatalf("NewRangeReader: %v", err)
	}
	if n, err := io.Copy(io.Discard, r); err != nil || n != 20 {
		t.Fatalf("read %d bytes, err %v; want 20 bytes", n, err)
	}
	if got := len(findSpans(te.Spans(), "Object.Reader")); got != 0 {
		t.Errorf("got %d Object.Reader spans before Close, want 0", got)
	}
	if err := r.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	reader := singleSpan(t, te.Spans(), "Object.Reader")
	if reader.Status.Code != otcodes.Unset {
		t.Errorf("Object.Reader span status = %v, want Unset", reader.Status.Code)
	}
}

func TestReaderSpanErrors(t *testing.T) {
	for _, tc := range []struct {
		name        string
		run         func(*testing.T) error
		checkErr    func(error) bool
		wantErrType string
	}{
		{
			name: "open_not_found_http",
			run: func(t *testing.T) error {
				c := newTestTraceHTTPClient(t, nil, &http.Response{StatusCode: http.StatusNotFound, Body: bodyReader("")})
				_, err := c.Bucket("bucket").Object("object").NewReader(t.Context())
				return err
			},
			checkErr:    func(err error) bool { return errors.Is(err, ErrObjectNotExist) },
			wantErrType: "NOT_FOUND",
		},
		{
			name: "checksum_mismatch_http",
			run: func(t *testing.T) error {
				c := newTestTraceHTTPClient(t, nil, &http.Response{
					StatusCode:    http.StatusOK,
					Header:        http.Header{"X-Goog-Hash": {"crc32c=AAAAAA=="}},
					ContentLength: 10,
					Body:          bodyReader(strings.Repeat("a", 10)),
				})
				r, err := c.Bucket("bucket").Object("object").NewReader(t.Context())
				if err != nil {
					t.Fatalf("NewReader: %v", err)
				}
				_, readErr := io.Copy(io.Discard, r)
				if closeErr := r.Close(); !errors.Is(closeErr, readErr) {
					t.Errorf("Close error = %v, want %v", closeErr, readErr)
				}
				return readErr
			},
			checkErr:    func(err error) bool { return errors.Is(err, errChecksumMismatch) },
			wantErrType: "CHECKSUM_MISMATCH",
		},
		{
			name: "mid_stream_reopen_exhausted_grpc_bidi",
			run: func(t *testing.T) error {
				c := newTestTraceGRPCClient(t, &readerSpanTestServer{}, WithGRPCBidiReads())
				c.SetRetry(WithBackoff(gax.Backoff{Initial: time.Millisecond, Max: time.Millisecond}), WithMaxAttempts(1))
				r, err := c.Bucket("bucket").Object("object").NewRangeReader(t.Context(), 10, 20)
				if err != nil {
					t.Fatalf("NewRangeReader: %v", err)
				}
				_, readErr := io.Copy(io.Discard, r)
				if closeErr := r.Close(); !errors.Is(closeErr, readErr) {
					t.Errorf("Close error = %v, want %v", closeErr, readErr)
				}
				return readErr
			},
			checkErr:    func(err error) bool { return status.Code(err) == codes.Unavailable },
			wantErrType: "UNAVAILABLE",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			te := testutil.NewOpenTelemetryTestExporter()
			t.Cleanup(func() { te.Unregister(context.Background()) })
			t.Setenv(storageOtelTracingDevVar, "true")
			t.Setenv(storageBucketMetadataDisabledVar, "true")

			if err := tc.run(t); !tc.checkErr(err) {
				t.Fatalf("got err = %v, unexpected", err)
			}
			spans := te.Spans()
			reader := singleSpan(t, spans, "Object.Reader")
			if reader.Status.Code != otcodes.Error {
				t.Errorf("Object.Reader span status = %v, want Error", reader.Status.Code)
			}
			if got, _ := spanStringAttribute(t, spans, "Object.Reader", "error.type"); got != tc.wantErrType {
				t.Errorf("Object.Reader span error.type = %q, want %q", got, tc.wantErrType)
			}
		})
	}
}

func TestReaderSpanMidStreamReopen(t *testing.T) {
	brokenBody := func() io.ReadCloser {
		return io.NopCloser(io.MultiReader(bytes.NewReader(make([]byte, 5)), iotest.ErrReader(io.ErrUnexpectedEOF)))
	}
	for _, tc := range []struct {
		name          string
		client        func(*testing.T) (*Client, *readerSpanTestServer)
		transportSpan string
	}{
		{
			name: "http_xml",
			client: func(t *testing.T) (*Client, *readerSpanTestServer) {
				return newTestTraceHTTPClient(t, nil,
					partialResponse(10, 20, brokenBody()),
					&http.Response{StatusCode: http.StatusServiceUnavailable, Body: bodyReader("")},
					partialResponse(15, 15, bodyReader(strings.Repeat("a", 15)))), nil
			},
			transportSpan: "httpStorageClient.NewRangeReader",
		},
		{
			name: "http_json",
			client: func(t *testing.T) (*Client, *readerSpanTestServer) {
				return newTestTraceHTTPClient(t, []option.ClientOption{WithJSONReads()},
					partialResponse(10, 20, brokenBody()),
					&http.Response{StatusCode: http.StatusServiceUnavailable, Body: bodyReader("")},
					partialResponse(15, 15, bodyReader(strings.Repeat("a", 15)))), nil
			},
			transportSpan: "httpStorageClient.NewRangeReader",
		},
		{
			name: "grpc",
			client: func(t *testing.T) (*Client, *readerSpanTestServer) {
				srv := &readerSpanTestServer{}
				return newTestTraceGRPCClient(t, srv), srv
			},
			transportSpan: "grpcStorageClient.NewRangeReaderReadObject",
		},
		{
			name: "grpc_bidi",
			client: func(t *testing.T) (*Client, *readerSpanTestServer) {
				srv := &readerSpanTestServer{}
				return newTestTraceGRPCClient(t, srv, WithGRPCBidiReads()), srv
			},
			transportSpan: "grpcStorageClient.NewRangeReader",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			te := testutil.NewOpenTelemetryTestExporter()
			t.Cleanup(func() { te.Unregister(context.Background()) })
			t.Setenv(storageOtelTracingDevVar, "true")
			t.Setenv(storageBucketMetadataDisabledVar, "true")
			c, srv := tc.client(t)

			r, err := c.Bucket("bucket").UserProject("billing-project").Object("object").NewRangeReader(t.Context(), 10, 20)
			if err != nil {
				t.Fatalf("NewRangeReader: %v", err)
			}
			if n, err := io.Copy(io.Discard, r); err != nil || n != 20 {
				t.Fatalf("read %d bytes, err %v; want 20 bytes", n, err)
			}
			if err := r.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}

			spans := te.Spans()
			reader := singleSpan(t, spans, "Object.Reader")
			transport := singleSpan(t, spans, tc.transportSpan)
			backoff := singleSpan(t, spans, "RetryBackoff")
			if got, want := backoff.Parent.SpanID(), reader.SpanContext.SpanID(); got != want {
				t.Errorf("RetryBackoff span parent ID = %v, want Object.Reader span ID %v", got, want)
			}
			if backoff.StartTime.Before(reader.StartTime) || backoff.EndTime.After(reader.EndTime) {
				t.Errorf("RetryBackoff span [%v, %v] is outside Object.Reader span [%v, %v]", backoff.StartTime, backoff.EndTime, reader.StartTime, reader.EndTime)
			}

			var underTransport, underReader int
			for _, s := range spans {
				if !strings.HasPrefix(s.InstrumentationScope.Name, "go.opentelemetry.io/contrib/instrumentation/") {
					continue
				}
				switch s.Parent.SpanID() {
				case transport.SpanContext.SpanID():
					underTransport++
				case reader.SpanContext.SpanID():
					underReader++
				default:
					t.Errorf("attempt span %s has parent ID %v, want %s or Object.Reader span", s.Name, s.Parent.SpanID(), tc.transportSpan)
				}
			}
			if underTransport != 1 || underReader != 2 {
				t.Errorf("got %d attempt spans under %s and %d under Object.Reader, want 1 and 2", underTransport, tc.transportSpan, underReader)
			}
			if srv != nil {
				wantProjects := [][]string{{"billing-project"}, {"billing-project"}, {"billing-project"}}
				if diff := cmp.Diff(wantProjects, srv.gotUserProjects()); diff != "" {
					t.Errorf("incoming x-goog-user-project per stream diff (-want +got):\n%s", diff)
				}
			}
		})
	}
}

type attemptSpanAttrs struct {
	Attempt  int64
	ID       string
	Location string
}

func spanAttemptAttrs(attrs []attribute.KeyValue) attemptSpanAttrs {
	var got attemptSpanAttrs
	got.Attempt, _ = retryAttemptNumber(attrs)
	for _, a := range attrs {
		switch a.Key {
		case "gcp.resource.destination.id":
			got.ID = a.Value.AsString()
		case "gcp.resource.destination.location":
			got.Location = a.Value.AsString()
		}
	}
	return got
}

func TestAttemptAndListSpanDestinationAttributes(t *testing.T) {
	const (
		bucket = "bucket"
		chunk  = googleapi.MinUploadChunkSize
	)
	meta := bucketMetadata{resource: "projects/123/buckets/" + bucket, location: "us-east1"}
	dest := attemptSpanAttrs{ID: storageResourceNamePrefix + meta.resource, Location: meta.location}
	attempt := func(n int64) attemptSpanAttrs {
		return attemptSpanAttrs{Attempt: n, ID: dest.ID, Location: dest.Location}
	}

	grpcClient := func(failures int) func(*testing.T) *Client {
		return func(t *testing.T) *Client {
			t.Helper()
			startFakeStorageServer(t, &retryAttemptTestServer{failures: failures})
			c, err := NewGRPCClient(t.Context())
			if err != nil {
				t.Fatalf("NewGRPCClient: %v", err)
			}
			return c
		}
	}
	httpClient := func(withOTel bool, responses ...*http.Response) func(*testing.T) *Client {
		return func(t *testing.T) *Client {
			t.Helper()
			mock := &mockTransport{}
			for _, r := range responses {
				if r == nil {
					mock.addResult(nil, io.ErrUnexpectedEOF)
				} else {
					mock.addResult(r, nil)
				}
			}
			var rt http.RoundTripper = mock
			var opts []option.ClientOption
			if withOTel {
				rt = otelhttp.NewTransport(mock)
			} else {
				opts = append(opts, option.WithTelemetryDisabled())
			}
			opts = append(opts, option.WithHTTPClient(&http.Client{Transport: rt}))
			c, err := NewClient(t.Context(), opts...)
			if err != nil {
				t.Fatalf("NewClient: %v", err)
			}
			return c
		}
	}
	jsonResp := func(body string) *http.Response {
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: bodyReader(body)}
	}
	err503 := func() *http.Response { return &http.Response{StatusCode: 503, Body: bodyReader("")} }
	session := func() *http.Response {
		return &http.Response{StatusCode: 200, Header: http.Header{"Location": {"https://example.com/upload?uploadType=resumable&upload_id=abc"}}, Body: bodyReader("")}
	}
	incomplete := func() *http.Response {
		return &http.Response{StatusCode: 200, Header: http.Header{"X-Http-Status-Code-Override": {"308"}}, Body: bodyReader("")}
	}
	writtenObject := func(size int) *http.Response {
		return jsonResp(fmt.Sprintf(`{"bucket":%q,"name":"object","size":"%d"}`, bucket, size))
	}

	getBucket := func(t *testing.T, c *Client) {
		t.Helper()
		if _, err := c.Bucket(bucket).Attrs(t.Context()); err != nil {
			t.Fatalf("Bucket.Attrs: %v", err)
		}
	}
	listObjects := func(t *testing.T, c *Client) {
		t.Helper()
		if _, err := c.Bucket(bucket).Objects(t.Context(), nil).Next(); !errors.Is(err, iterator.Done) {
			t.Fatalf("ObjectIterator.Next = %v, want iterator.Done", err)
		}
	}
	writeObj := func(chunkSize, size int) func(*testing.T, *Client) {
		return func(t *testing.T, c *Client) {
			t.Helper()
			w := c.Bucket(bucket).Object("object").NewWriter(t.Context())
			w.ChunkSize = chunkSize
			w.DisableAutoChecksum = true
			if _, err := w.Write(make([]byte, size)); err != nil {
				t.Fatalf("Write: %v", err)
			}
			if err := w.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
		}
	}

	for _, tc := range []struct {
		name              string
		disableDevTracing bool
		client            func(*testing.T) *Client
		run               func(*testing.T, *Client)
		storageSpan       string
		wantAttempts      []attemptSpanAttrs
	}{
		{
			name:         "grpc_bucket_attrs_retried",
			client:       grpcClient(1),
			run:          getBucket,
			storageSpan:  "Bucket.Attrs",
			wantAttempts: []attemptSpanAttrs{attempt(1), attempt(2)},
		},
		{
			name:         "grpc_bucket_objects",
			client:       grpcClient(0),
			run:          listObjects,
			storageSpan:  "grpcStorageClient.ObjectsListCall",
			wantAttempts: []attemptSpanAttrs{attempt(1)},
		},
		{
			// Without otelhttp, resp.Request carries the operation span, which must stay unnumbered.
			name:        "http_without_otelhttp",
			client:      httpClient(false, jsonResp(`{"name":"bucket"}`)),
			run:         getBucket,
			storageSpan: "Bucket.Attrs",
		},
		{
			// Failed transport attempts with nil resp end inside otelhttp before tagging.
			name:         "http_transport_error",
			client:       httpClient(true, nil, jsonResp(`{"name":"bucket"}`)),
			run:          getBucket,
			storageSpan:  "Bucket.Attrs",
			wantAttempts: []attemptSpanAttrs{{}, attempt(2)},
		},
		{
			name:         "http_bucket_objects_retried",
			client:       httpClient(true, err503(), jsonResp(`{"kind":"storage#objects"}`)),
			run:          listObjects,
			storageSpan:  "httpStorageClient.ObjectsListCall",
			wantAttempts: []attemptSpanAttrs{attempt(1), attempt(2)},
		},
		{
			// Non-idempotent oneshot upload omits gccl-attempt-count and falls back to 1.
			name:         "http_oneshot_write",
			client:       httpClient(true, writtenObject(100)),
			run:          writeObj(0, 100),
			storageSpan:  "Object.Writer",
			wantAttempts: []attemptSpanAttrs{attempt(1)},
		},
		{
			// Non-idempotent session request falls back to 1; chunks read gccl-attempt-count.
			name:         "http_resumable_write_chunk_retried",
			client:       httpClient(true, session(), err503(), incomplete(), writtenObject(2*chunk)),
			run:          writeObj(chunk, 2*chunk),
			storageSpan:  "Object.Writer",
			wantAttempts: []attemptSpanAttrs{attempt(1), attempt(1), attempt(1), attempt(2)},
		},
		{
			name:              "http_dev_tracing_disabled",
			disableDevTracing: true,
			client:            httpClient(true, err503(), jsonResp(`{"kind":"storage#objects"}`)),
			run:               listObjects,
			wantAttempts:      []attemptSpanAttrs{{}, {}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			te := testutil.NewOpenTelemetryTestExporter()
			t.Cleanup(func() { te.Unregister(context.Background()) })
			t.Setenv(storageOtelTracingDevVar, strconv.FormatBool(!tc.disableDevTracing))
			t.Setenv(storageBucketMetadataDisabledVar, "false")

			c := tc.client(t)
			t.Cleanup(func() { c.Close() })
			c.SetRetry(WithBackoff(gax.Backoff{Initial: time.Millisecond, Max: time.Millisecond}))
			c.bucketMetadataCache.put(bucket, meta)
			tc.run(t, c)

			spans := te.Spans()
			var gotAttempts []attemptSpanAttrs
			for _, s := range spans {
				if strings.HasPrefix(s.InstrumentationScope.Name, "go.opentelemetry.io/contrib/instrumentation/") {
					gotAttempts = append(gotAttempts, spanAttemptAttrs(s.Attributes))
					continue
				}
				if n, ok := retryAttemptNumber(s.Attributes); ok {
					t.Errorf("storage span %s has %s = %d, want absent", s.Name, retryAttemptNumberAttr, n)
				}
			}
			slices.SortFunc(gotAttempts, func(a, b attemptSpanAttrs) int { return int(a.Attempt - b.Attempt) })
			if diff := cmp.Diff(tc.wantAttempts, gotAttempts); diff != "" {
				t.Errorf("attempt span attributes mismatch (-want +got):\n%s", diff)
			}
			if tc.storageSpan == "" {
				return
			}
			storageSpans := findSpans(spans, tc.storageSpan)
			if len(storageSpans) == 0 {
				t.Errorf("%s span not found", tc.storageSpan)
			}
			for _, s := range storageSpans {
				if got := spanAttemptAttrs(s.Attributes); got != dest {
					t.Errorf("%s span attributes = %+v, want %+v", tc.storageSpan, got, dest)
				}
			}
		})
	}
}

func TestAttemptCountFromHeader(t *testing.T) {
	for _, tc := range []struct {
		name   string
		values []string
		want   int
	}{
		{name: "no_attempt_count", values: []string{"gl-go/1.25 gccl-invocation-id/abc"}},
		{name: "attempt_count", values: []string{"gccl-invocation-id/abc gccl-attempt-count/3 gl-go/1.25"}, want: 3},
		{name: "not_a_number", values: []string{"gccl-attempt-count/x"}},
		{name: "zero", values: []string{"gccl-attempt-count/0"}},
		{name: "multiple_header_values", values: []string{"gl-go/1.25", "gccl-invocation-id/abc gccl-attempt-count/2"}, want: 2},
		{name: "token_mid_field", values: []string{"x-gccl-attempt-count/4"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := http.Header{}
			for _, v := range tc.values {
				h.Add(xGoogHeaderKey, v)
			}
			if got := attemptCountFromHeader(h); got != tc.want {
				t.Errorf("attemptCountFromHeader(%q) = %d, want %d", tc.values, got, tc.want)
			}
		})
	}
}

// listPagesTransport serves two object pages, a concurrent bucket metadata
// response, and a 404 on the third object list call.
type listPagesTransport struct {
	mu    sync.Mutex
	pages int
}

func (rt *listPagesTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	status, body := 200, `{"name":"bucket","location":"US-EAST1","locationType":"region","projectNumber":"123"}`
	if strings.HasSuffix(req.URL.Path, "/o") {
		rt.pages++
		switch rt.pages {
		case 1:
			body = `{"kind":"storage#objects","items":[{"bucket":"bucket","name":"object"}],"nextPageToken":"page2"}`
		case 2:
			body = `{"kind":"storage#objects"}`
		default:
			status, body = 404, `{"error":{"code":404,"message":"bucket not found"}}`
		}
	}
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       bodyReader(body),
		Request:    req,
	}, nil
}

func TestBucketObjectsColdCacheDestination(t *testing.T) {
	const bucket = "bucket"
	ctx := t.Context()
	t.Setenv(storageOtelTracingDevVar, "true")
	t.Setenv(storageBucketMetadataDisabledVar, "false")
	te := testutil.NewOpenTelemetryTestExporter()
	t.Cleanup(func() { te.Unregister(context.Background()) })
	mr := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(mr))
	t.Cleanup(func() { mp.Shutdown(context.Background()) })

	c, err := NewClient(ctx,
		option.WithHTTPClient(&http.Client{Transport: &listPagesTransport{}}),
		withOtelMetrics(),
		withMeterProvider(mp),
	)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { c.Close() })
	done := make(chan struct{}, 1)
	c.bucketMetadataCache.fetchDone = done

	it := c.Bucket(bucket).Objects(ctx, nil)
	if _, err := it.Next(); err != nil {
		t.Fatalf("first ObjectIterator.Next: %v", err)
	}
	select {
	case <-done:
	case <-time.After(fetchBackgroundTimeout):
		t.Fatal("timeout waiting for fetchBackground completion")
	}
	if _, err := it.Next(); !errors.Is(err, iterator.Done) {
		t.Fatalf("second ObjectIterator.Next = %v, want iterator.Done", err)
	}

	// Page 1 records the placeholder; page 2 records the resolved metadata.
	want := []attemptSpanAttrs{
		{ID: storageResourceNamePrefix + "projects/_/buckets/" + bucket, Location: "global"},
		{ID: storageResourceNamePrefix + "projects/123/buckets/" + bucket, Location: "us-east1"},
	}
	listSpans := findSpans(te.Spans(), "httpStorageClient.ObjectsListCall")
	if len(listSpans) != len(want) {
		t.Fatalf("got %d ObjectsListCall spans, want %d", len(listSpans), len(want))
	}
	for i, ls := range listSpans {
		if got := spanAttemptAttrs(ls.Attributes); got != want[i] {
			t.Errorf("page %d ObjectsListCall span attributes = %+v, want %+v", i+1, got, want[i])
		}
	}

	// Background metadata fetch must not count toward ListObjects attempts.
	var rm metricdata.ResourceMetrics
	if err := mr.Collect(ctx, &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	var listAttempts int64
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if sum, ok := m.Data.(metricdata.Sum[int64]); ok && m.Name == "gcp.storage.client.attempts" {
				for _, dp := range sum.DataPoints {
					if v, ok := dp.Attributes.Value(storageOperationAttr); ok && v.AsString() == "ListObjects" {
						listAttempts += dp.Value
					}
				}
			}
		}
	}
	if want := int64(len(listSpans)); listAttempts != want {
		t.Errorf("gcp.storage.client.attempts{%s=ListObjects} = %d, want %d", storageOperationAttr, listAttempts, want)
	}

	// A subsequent 404 list call evicts the bucket from the cache.
	if _, err := c.Bucket(bucket).Objects(ctx, nil).Next(); !errors.Is(err, ErrBucketNotExist) {
		t.Fatalf("ObjectIterator.Next = %v, want %v", err, ErrBucketNotExist)
	}
	if _, found := c.bucketMetadataCache.get(bucket); found {
		t.Error("bucket remains in cache after a not-found list; want it evicted")
	}
}

type unwrapRoundTripper struct {
	base http.RoundTripper
}

func (u unwrapRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return u.base.RoundTrip(req)
}

func (u unwrapRoundTripper) Unwrap() http.RoundTripper {
	return u.base
}

func TestCustomHTTPClientOTelTracing(t *testing.T) {
	const bucket = "bucket"
	meta := bucketMetadata{
		resource: "projects/123/buckets/" + bucket,
		location: "us-east1",
	}
	wantAttrs := attemptSpanAttrs{Attempt: 1, ID: storageResourceNamePrefix + meta.resource, Location: meta.location}
	assertOTelHTTPSpans := func(t *testing.T, spans tracetest.SpanStubs, wantCount int, wantAttemptAttrs bool) {
		t.Helper()
		var httpSpans tracetest.SpanStubs
		for _, s := range spans {
			if s.InstrumentationScope.Name == "go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp" {
				httpSpans = append(httpSpans, s)
			}
		}
		if len(httpSpans) != wantCount {
			t.Fatalf("got %d otelhttp spans, want %d", len(httpSpans), wantCount)
		}
		if wantAttemptAttrs {
			if got := spanAttemptAttrs(httpSpans[0].Attributes); got != wantAttrs {
				t.Errorf("otelhttp span attributes = %+v, want %+v", got, wantAttrs)
			}
		}
	}

	getBucket := func(t *testing.T, c *Client) {
		t.Helper()
		if _, err := c.Bucket(bucket).Attrs(t.Context()); err != nil {
			t.Fatalf("Bucket.Attrs: %v", err)
		}
	}
	readObject := func(t *testing.T, c *Client) {
		t.Helper()
		r, err := c.Bucket(bucket).Object("object").NewReader(t.Context())
		if err != nil {
			t.Fatalf("NewReader: %v", err)
		}
		if _, err := io.ReadAll(r); err != nil {
			t.Fatalf("ReadAll: %v", err)
		}
		if err := r.Close(); err != nil {
			t.Fatalf("Reader.Close: %v", err)
		}
	}

	jsonBucketResp := func() *http.Response {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       bodyReader(`{"name":"bucket"}`),
		}
	}
	objectBodyResp := func() *http.Response {
		return &http.Response{
			StatusCode:    http.StatusOK,
			Header:        http.Header{"Content-Length": {"5"}},
			ContentLength: 5,
			Body:          bodyReader("hello"),
		}
	}

	for _, tc := range []struct {
		name              string
		disableDevTracing bool
		wrap              func(http.RoundTripper) http.RoundTripper
		opts              []option.ClientOption
		resp              func() *http.Response
		run               func(*testing.T, *Client)
		wantHTTPSpans     int
		wantAttemptAttrs  bool
		wantCloseIdle     bool
	}{
		{
			name:             "raw_transport_json_api",
			resp:             jsonBucketResp,
			run:              getBucket,
			wantHTTPSpans:    1,
			wantAttemptAttrs: true,
			wantCloseIdle:    true,
		},
		{
			name:             "raw_transport_xml_read",
			resp:             objectBodyResp,
			run:              readObject,
			wantHTTPSpans:    1,
			wantAttemptAttrs: true,
			wantCloseIdle:    true,
		},
		{
			name:             "raw_transport_json_read",
			opts:             []option.ClientOption{WithJSONReads()},
			resp:             objectBodyResp,
			run:              readObject,
			wantHTTPSpans:    1,
			wantAttemptAttrs: true,
			wantCloseIdle:    true,
		},
		{
			name:             "already_wrapped_otelhttp",
			wrap:             func(rt http.RoundTripper) http.RoundTripper { return otelhttp.NewTransport(rt) },
			resp:             jsonBucketResp,
			run:              getBucket,
			wantHTTPSpans:    1,
			wantAttemptAttrs: true,
		},
		{
			name: "already_wrapped_oauth2",
			wrap: func(rt http.RoundTripper) http.RoundTripper {
				return &oauth2.Transport{
					Base:   otelhttp.NewTransport(rt),
					Source: oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "tok"}),
				}
			},
			resp:             jsonBucketResp,
			run:              getBucket,
			wantHTTPSpans:    1,
			wantAttemptAttrs: true,
		},
		{
			name: "already_wrapped_unwrap",
			wrap: func(rt http.RoundTripper) http.RoundTripper {
				return unwrapRoundTripper{base: otelhttp.NewTransport(rt)}
			},
			resp:             jsonBucketResp,
			run:              getBucket,
			wantHTTPSpans:    1,
			wantAttemptAttrs: true,
		},
		{
			name:              "dev_tracing_disabled",
			disableDevTracing: true,
			resp:              jsonBucketResp,
			run:               getBucket,
			wantHTTPSpans:     0,
			wantCloseIdle:     true,
		},
		{
			name:          "telemetry_disabled",
			opts:          []option.ClientOption{option.WithTelemetryDisabled()},
			resp:          jsonBucketResp,
			run:           getBucket,
			wantHTTPSpans: 0,
			wantCloseIdle: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			te := testutil.NewOpenTelemetryTestExporter()
			t.Cleanup(func() { te.Unregister(context.Background()) })
			t.Setenv(storageOtelTracingDevVar, strconv.FormatBool(!tc.disableDevTracing))
			t.Setenv(storageBucketMetadataDisabledVar, "false")

			mock := &mockCloseIdler{}
			mock.addResult(tc.resp(), nil)
			var origRT http.RoundTripper = mock
			if tc.wrap != nil {
				origRT = tc.wrap(mock)
			}
			hc := &http.Client{Transport: origRT}

			opts := append([]option.ClientOption{option.WithHTTPClient(hc)}, tc.opts...)
			c, err := NewClient(t.Context(), opts...)
			if err != nil {
				t.Fatalf("NewClient: %v", err)
			}
			c.bucketMetadataCache.put(bucket, meta)
			tc.run(t, c)
			if err := c.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}

			if hc.Transport != origRT {
				t.Error("caller http.Client.Transport was mutated")
			}
			if tc.wantCloseIdle && !mock.closedIdle {
				t.Error("CloseIdleConnections was not delegated to caller transport")
			}
			assertOTelHTTPSpans(t, te.Spans(), tc.wantHTTPSpans, tc.wantAttemptAttrs)
		})
	}

	t.Run("nil_transport_defaults_and_not_mutated", func(t *testing.T) {
		te := testutil.NewOpenTelemetryTestExporter()
		t.Cleanup(func() { te.Unregister(context.Background()) })
		t.Setenv(storageOtelTracingDevVar, "true")
		t.Setenv(storageBucketMetadataDisabledVar, "false")

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"name":"bucket"}`))
		}))
		defer srv.Close()

		hc := &http.Client{}
		c, err := NewClient(t.Context(), option.WithEndpoint(srv.URL+"/storage/v1/"), option.WithHTTPClient(hc))
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		c.bucketMetadataCache.put(bucket, meta)
		getBucket(t, c)
		if err := c.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		if hc.Transport != nil {
			t.Error("caller http.Client.Transport was mutated from nil")
		}
		assertOTelHTTPSpans(t, te.Spans(), 1, true)
	})

	t.Run("default_client_not_double_wrapped", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"name":"bucket"}`))
		}))
		defer srv.Close()

		for _, tc := range []struct {
			name          string
			extraOpts     []option.ClientOption
			wantHTTPSpans int
		}{
			{name: "enabled", wantHTTPSpans: 1},
			{name: "telemetry_disabled", extraOpts: []option.ClientOption{option.WithTelemetryDisabled()}, wantHTTPSpans: 0},
		} {
			t.Run(tc.name, func(t *testing.T) {
				te := testutil.NewOpenTelemetryTestExporter()
				t.Cleanup(func() { te.Unregister(context.Background()) })
				t.Setenv("STORAGE_EMULATOR_HOST", "")
				t.Setenv(storageOtelTracingDevVar, "true")
				t.Setenv(storageBucketMetadataDisabledVar, "false")

				opts := append([]option.ClientOption{
					option.WithEndpoint(srv.URL + "/storage/v1/"),
					option.WithAuthCredentials(&auth.Credentials{
						TokenProvider: &staticAuthTokenProvider{token: &auth.Token{Value: "tok"}},
					}),
				}, tc.extraOpts...)
				c, err := NewClient(t.Context(), opts...)
				if err != nil {
					t.Fatalf("NewClient: %v", err)
				}
				c.bucketMetadataCache.put(bucket, meta)
				getBucket(t, c)
				if err := c.Close(); err != nil {
					t.Fatalf("Close: %v", err)
				}

				assertOTelHTTPSpans(t, te.Spans(), tc.wantHTTPSpans, tc.wantHTTPSpans > 0)
			})
		}
	})

	t.Run("typed_nil_transports_do_not_panic", func(t *testing.T) {
		t.Setenv(storageOtelTracingDevVar, "true")
		if hasOTelHTTPTransport((*oauth2.Transport)(nil)) {
			t.Error("hasOTelHTTPTransport(typed-nil *oauth2.Transport) = true, want false")
		}
		if hasOTelHTTPTransport((*otelhttp.Transport)(nil)) {
			t.Error("hasOTelHTTPTransport(typed-nil *otelhttp.Transport) = true, want false")
		}
		c, err := NewClient(t.Context(), option.WithHTTPClient(&http.Client{Transport: (*oauth2.Transport)(nil)}))
		if err != nil {
			t.Fatalf("NewClient with typed-nil *oauth2.Transport: %v", err)
		}
		if err := c.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})
}
