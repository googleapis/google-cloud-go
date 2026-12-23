// Copyright 2024 Google LLC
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
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"cloud.google.com/go/storage/experimental"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/googleapis/gax-go/v2"
	"github.com/googleapis/gax-go/v2/callctx"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
)

func TestSetHeadersFromContext(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	xGoogKey := "X-Goog-Api-Client"

	for _, test := range []struct {
		desc            string
		originalHeaders http.Header
		headersOnCtx    []string // keyval pairs
		wantHeaders     http.Header
	}{
		{
			desc: "all empty values",
		},
		{
			desc: "regular headers",
			originalHeaders: http.Header{
				"Headerkey-A": {"value1", "value2"},
				"Headerkey-B": {"v1", "v2"},
			},
			headersOnCtx: []string{"key-c", "val1", "headerkey-a", "value3"},
			wantHeaders: http.Header{
				"Headerkey-A": {"value3"},
				"Headerkey-B": {"v1", "v2"},
				"Key-C":       {"val1"},
			},
		},
		{
			desc: "x-goog-api-client merging",
			originalHeaders: http.Header{
				"Headerkey-A": {"value1", "value2"},
			},
			headersOnCtx: []string{"key-c", "val1", xGoogKey, "k1/v1 k2/v2", xGoogKey, "k3/v3"},
			wantHeaders: http.Header{
				"Headerkey-A": {"value1", "value2"},
				"Key-C":       {"val1"},
				xGoogKey:      {"k1/v1 k2/v2 k3/v3"},
			},
		},
		{
			desc: "x-goog-api-client merging with values already set",
			originalHeaders: http.Header{
				"Headerkey-A": {"value1", "value2"},
				xGoogKey:      {"k4/v4 k5/v5"},
			},
			headersOnCtx: []string{"key-c", "val1", xGoogKey, "k1/v1 k2/v2", xGoogKey, "k3/v3"},
			wantHeaders: http.Header{
				"Headerkey-A": {"value1", "value2"},
				"Key-C":       {"val1"},
				xGoogKey:      {"k1/v1 k2/v2 k3/v3 k4/v4 k5/v5"},
			},
		},
	} {
		t.Run(test.desc, func(t *testing.T) {
			ctx := callctx.SetHeaders(ctx, test.headersOnCtx...)
			got := test.originalHeaders.Clone()
			setHeadersFromCtx(ctx, got)

			if len(got) != len(test.wantHeaders) {
				t.Errorf("Headers not set correctly: got: %+v, want: %+v\n", got, test.wantHeaders)
			}

			for k, wantVals := range test.wantHeaders {
				if diff := cmp.Diff(got[k], wantVals, cmpopts.SortSlices(func(a, b string) bool { return len(a) < len(b) })); diff != "" {
					t.Errorf("Header %q not set correctly: got(-),want(+):\n%s", k, diff)
				}
			}
		})
	}
}

// TestXMLReaderRetryInvocationHeaders verifies that retried XML read requests
// carry only the invocation headers for the current attempt. The underlying
// *http.Request is reused across attempts, so headers from earlier attempts
// must not leak into later ones.
func TestXMLReaderRetryInvocationHeaders(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	const failures = 2
	var (
		mu         sync.Mutex
		gotHeaders []string
	)
	hc, closeServer := newTestServer(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotHeaders = append(gotHeaders, strings.Join(r.Header.Values(xGoogHeaderKey), " "))
		n := len(gotHeaders)
		mu.Unlock()
		if n <= failures {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(readData)))
		w.Write([]byte(readData))
	})
	defer closeServer()

	client, err := NewClient(ctx, option.WithHTTPClient(hc))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer client.Close()

	r, err := client.Bucket("b").Object("o").Retryer(
		WithBackoff(gax.Backoff{Initial: time.Millisecond, Max: time.Millisecond}),
		WithPolicy(RetryAlways),
	).NewReader(ctx)
	if err != nil {
		t.Fatalf("NewReader: %v", err)
	}
	defer r.Close()
	if _, err := io.ReadAll(r); err != nil {
		t.Fatalf("ReadAll: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(gotHeaders) != failures+1 {
		t.Fatalf("got %d requests, want %d", len(gotHeaders), failures+1)
	}
	for i, h := range gotHeaders {
		attempt := i + 1
		if got := strings.Count(h, "gccl-attempt-count/"); got != 1 {
			t.Errorf("attempt %d: %q has %d gccl-attempt-count tokens, want 1", attempt, h, got)
		}
		if want := fmt.Sprintf("gccl-attempt-count/%d", attempt); !strings.Contains(h, want) {
			t.Errorf("attempt %d: %q does not contain %q", attempt, h, want)
		}
		if got := strings.Count(h, "gccl-invocation-id/"); got != 1 {
			t.Errorf("attempt %d: %q has %d gccl-invocation-id tokens, want 1", attempt, h, got)
		}
	}
}

func TestAppendableWriteUnsupported(t *testing.T) {
	ctx := context.Background()
	c, err := newHTTPStorageClient(ctx)
	if err != nil {
		t.Fatalf("failed to create HTTP client: %v", err)
	}

	bucket := "a-bucket"
	object := "an-object"
	attrs := ObjectAttrs{
		Bucket:     bucket,
		Name:       object,
		Generation: defaultGen,
	}

	params := &openWriterParams{
		attrs:    &attrs,
		bucket:   bucket,
		append:   true,
		ctx:      ctx,
		donec:    make(chan struct{}),
		setError: func(_ error) {},        // no-op
		progress: func(_ int64) {},        // no-op
		setObj:   func(_ *ObjectAttrs) {}, // no-op
	}
	_, err = c.OpenWriter(params)
	if err == nil {
		t.Errorf("OpenWriter: got ok; want error")
	}
}

func TestValidateChecksumFromServer(t *testing.T) {
	correctChecksum := 1
	tests := []struct {
		name          string
		wrongChecksum bool
		wantErr       error
	}{
		{
			name:          "correct checksum",
			wrongChecksum: false,
		},
		{
			name:          "wrong checksum",
			wrongChecksum: true,
			wantErr:       fmt.Errorf("storage: checksum mismatch: computed %q, server %q; the bucket may contain corrupted object", encodeUint32(2), encodeUint32(1)),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			serverChecksumChan := make(chan uint32, 1)
			checksum := correctChecksum
			if test.wrongChecksum {
				checksum = 2
			}
			hiw := &httpInternalWriter{
				serverChecksumChan: serverChecksumChan,
				fullObjectChecksum: uint32(checksum),
			}
			go func() {
				serverChecksumChan <- uint32(correctChecksum)
			}()
			err := hiw.validateChecksumFromServer()
			if test.wantErr == nil {
				if err != nil {
					t.Fatalf("Unexpected error: %v", err)
				}
				return
			}
			if err.Error() != test.wantErr.Error() {
				t.Errorf("Want err: %v, got err: %v", err, test.wantErr)
			}
		})
	}
}

func TestTrackingTransport(t *testing.T) {
	mock := &mockTransport{}
	mock.addResult(&http.Response{Status: "200 OK"}, nil)
	tt := &trackingTransport{
		base:     mock,
		features: uint32(1 << featurePCU),
	}

	ctx := context.Background()
	ctx = addFeatureAttributes(ctx, featureMultistreamInMRD)
	req, _ := http.NewRequestWithContext(ctx, "GET", "http://example.com", nil)

	_, err := tt.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip failed: %v", err)
	}

	gotHeader := mock.gotReq.Header.Get(featureTrackerHeaderName)
	wantFeatures := uint32(1<<featurePCU) | uint32(1<<featureMultistreamInMRD)
	wantHeader := encodeFeatureMask(wantFeatures)

	if gotHeader != wantHeader {
		t.Errorf("Header %s = %q; want %q", featureTrackerHeaderName, gotHeader, wantHeader)
	}

	// Verify original request was not modified.
	if req.Header.Get(featureTrackerHeaderName) != "" {
		t.Errorf("Original request header was modified")
	}
}

// TestTrackingTransport_OwnsHeader verifies that the transport always rewrites
// the feature header from its own bitmask: foreign or malformed values present
// on the request (e.g. set via callctx for a different client) are either
// replaced by the merged mask or dropped when there is nothing to report.
func TestTrackingTransport_OwnsHeader(t *testing.T) {
	foreign := strings.Repeat("Zm9v", 130) // ~390 bytes of non-mask payload.
	tests := []struct {
		desc        string
		features    uint32
		ctxFeatures []trackedFeature
		reqHeader   []string
		wantHeader  []string
	}{
		{
			desc:       "no features, no header: untouched",
			wantHeader: nil,
		},
		{
			desc:       "no features, zero mask header: dropped",
			reqHeader:  []string{encodeFeatureMask(0)},
			wantHeader: nil,
		},
		{
			desc:       "no features, foreign value: dropped",
			reqHeader:  []string{foreign},
			wantHeader: nil,
		},
		{
			desc:       "features, foreign value: replaced by mask",
			features:   uint32(1 << featurePCU),
			reqHeader:  []string{foreign},
			wantHeader: []string{encodeFeatureMask(uint32(1 << featurePCU))},
		},
		{
			desc:        "legacy standard-alphabet value is merged and re-encoded",
			ctxFeatures: []trackedFeature{featureMultistreamInMRD},
			reqHeader:   []string{"AAAA+A=="}, // 0xF8 in standard base64 (bits 0 and 1 unset).
			wantHeader:  []string{encodeFeatureMask(0xF8 | uint32(1<<featureMultistreamInMRD))},
		},
		{
			desc:       "multiple values collapse to one",
			reqHeader:  []string{encodeFeatureMask(1), encodeFeatureMask(2), foreign},
			wantHeader: []string{encodeFeatureMask(3)},
		},
	}
	for _, tc := range tests {
		t.Run(tc.desc, func(t *testing.T) {
			mock := &mockTransport{}
			mock.addResult(&http.Response{Status: "200 OK"}, nil)
			tt := &trackingTransport{base: mock, features: tc.features}

			ctx := context.Background()
			if len(tc.ctxFeatures) > 0 {
				ctx = addFeatureAttributes(ctx, tc.ctxFeatures...)
			}
			req, _ := http.NewRequestWithContext(ctx, "GET", "http://example.com", nil)
			for _, v := range tc.reqHeader {
				req.Header.Add(featureTrackerHeaderName, v)
			}

			if _, err := tt.RoundTrip(req); err != nil {
				t.Fatalf("RoundTrip failed: %v", err)
			}
			got := mock.gotReq.Header.Values(featureTrackerHeaderName)
			if diff := cmp.Diff(tc.wantHeader, got, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("header %s mismatch (-want +got):\n%s", featureTrackerHeaderName, diff)
			}
			if diff := cmp.Diff(tc.reqHeader, req.Header.Values(featureTrackerHeaderName), cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("caller request header %s modified (-want +got):\n%s", featureTrackerHeaderName, diff)
			}
		})
	}
}

type mockCloseIdler struct {
	mockTransport
	closedIdle bool
}

func (m *mockCloseIdler) CloseIdleConnections() {
	m.closedIdle = true
}

func TestTrackingTransport_CloseIdleConnections(t *testing.T) {
	mock := &mockCloseIdler{}
	tt := &trackingTransport{
		base: mock,
	}

	tt.CloseIdleConnections()
	if !mock.closedIdle {
		t.Errorf("CloseIdleConnections was not called on base transport")
	}
}

func TestNewRangeReaderXML_EscapesBucketName(t *testing.T) {
	mock := &mockTransport{}
	mock.addResult(&http.Response{
		Status:     "200 OK",
		StatusCode: http.StatusOK,
		Body:       bodyReader("hello"),
	}, nil)
	hc := &httpStorageClient{
		hc:      &http.Client{Transport: mock, CheckRedirect: TestCheckRedirectFn},
		scheme:  "https",
		xmlHost: "storage.googleapis.com",
		config:  &storageConfig{},
		settings: &settings{
			retry: defaultRetry,
		},
	}
	r, err := hc.newRangeReaderXML(context.Background(), context.Background(), &newRangeReaderParams{
		bucket: "bucket/injected",
		object: "obj",
		length: -1,
	}, hc.settings)
	if err != nil {
		t.Fatalf("newRangeReaderXML: %v", err)
	}
	_ = r.Close()
	if mock.gotReq == nil {
		t.Fatal("expected HTTP request, got nil")
	}
	if got, want := mock.gotReq.URL.EscapedPath(), "/bucket%2Finjected/obj"; got != want {
		t.Errorf("request EscapedPath() = %q, want %q", got, want)
	}
}

func TestHTTPReaderSuffixRangeReopen(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name           string
		offset         int64
		steps          []rangeReadStep
		wantRanges     []string
		wantData       string
		wantOpenErrSub string
	}{
		{
			name:   "status_200_reopens_from_seen",
			offset: -100,
			steps: []rangeReadStep{
				{status: http.StatusOK, contentLength: 10, body: readData[:4], err: io.ErrUnexpectedEOF},
				{status: http.StatusPartialContent, contentLength: 6, contentRange: "bytes 4-9/10", body: readData[4:], err: io.EOF},
			},
			wantRanges: []string{"bytes=-100", "bytes=4-"},
			wantData:   readData,
		},
		{
			name:   "status_200_reopens_at_zero_clears_range",
			offset: -100,
			steps: []rangeReadStep{
				{status: http.StatusOK, contentLength: 10, err: io.ErrUnexpectedEOF},
				{status: http.StatusOK, contentLength: 10, body: readData, err: io.EOF},
			},
			wantRanges: []string{"bytes=-100", ""},
			wantData:   readData,
		},
		{
			name:   "status_206_reopens_from_resolved_offset",
			offset: -6,
			steps: []rangeReadStep{
				{status: http.StatusPartialContent, contentLength: 6, contentRange: "bytes 4-9/10", body: readData[4:6], err: io.ErrUnexpectedEOF},
				{status: http.StatusPartialContent, contentLength: 4, contentRange: "bytes 6-9/10", body: readData[6:], err: io.EOF},
			},
			wantRanges: []string{"bytes=-6", "bytes=6-"},
			wantData:   readData[4:],
		},
		{
			name:   "status_206_dashless_content_range_rejected",
			offset: -10,
			steps: []rangeReadStep{
				{status: http.StatusPartialContent, contentLength: 10, contentRange: "bytes 990/1000", body: readData, err: io.EOF},
			},
			wantRanges:     []string{"bytes=-10"},
			wantOpenErrSub: "storage: invalid Content-Range",
		},
		{
			name:   "status_206_multi_slash_content_range_rejected",
			offset: -10,
			steps: []rangeReadStep{
				{status: http.StatusPartialContent, contentLength: 10, contentRange: "bytes 0-9/bad/10", body: readData, err: io.EOF},
			},
			wantRanges:     []string{"bytes=-10"},
			wantOpenErrSub: "storage: invalid Content-Range",
		},
	}

	for _, mode := range []struct {
		name string
		opt  option.ClientOption
	}{
		{name: "xml", opt: WithXMLReads()},
		{name: "json", opt: WithJSONReads()},
	} {
		for _, tc := range tests {
			t.Run(mode.name+"_"+tc.name, func(t *testing.T) {
				client, gotRanges, gotQueries := newRangeStepClient(t, tc.steps, func(idx int, h http.Header) {
					if idx == 0 {
						h.Set("X-Goog-Generation", "7")
					}
				}, mode.opt)

				r, err := client.Bucket("b").Object("o").NewRangeReader(t.Context(), tc.offset, -1)
				if tc.wantOpenErrSub != "" {
					if err == nil || !strings.Contains(err.Error(), tc.wantOpenErrSub) {
						t.Fatalf("NewRangeReader(%d, -1) err = %v, want substring %q", tc.offset, err, tc.wantOpenErrSub)
					}
					if diff := cmp.Diff(tc.wantRanges, *gotRanges); diff != "" {
						t.Errorf("Range headers mismatch (-want +got):\n%s", diff)
					}
					return
				}
				if err != nil {
					t.Fatalf("NewRangeReader(%d, -1) = %v, want nil", tc.offset, err)
				}
				defer r.Close()

				got, err := io.ReadAll(r)
				if err != nil {
					t.Fatalf("io.ReadAll(r) = %v, want nil", err)
				}
				if string(got) != tc.wantData {
					t.Errorf("io.ReadAll(r) = %q, want %q", got, tc.wantData)
				}
				if diff := cmp.Diff(tc.wantRanges, *gotRanges); diff != "" {
					t.Errorf("Range headers mismatch (-want +got):\n%s", diff)
				}
				if len(*gotQueries) < 2 || !strings.Contains((*gotQueries)[1], "generation=7") {
					t.Errorf("reopen query = %v, want generation=7 on reopen", *gotQueries)
				}
			})
		}
	}
}

func testReaderReopen(s *settings, st *readerRetryState, do func(context.Context) (*http.Response, error)) (func(context.Context, int64, error) (*http.Response, error), *newRangeReaderParams) {
	params := &newRangeReaderParams{bucket: "b", object: "o", length: -1, gen: 1}
	return readerReopen(make(http.Header), params, s, st, do, func() error { return nil }, func() {}), params
}

func TestHTTPReaderRetryState(t *testing.T) {
	t.Parallel()
	fastBackoff := &gax.Backoff{Initial: time.Nanosecond, Max: time.Nanosecond}
	errReopenFailed := errors.New("reopen failed")

	for _, tc := range []struct {
		name      string
		data      string
		retryCfg  *retryConfig
		useState  bool
		cancelCtx bool
		reopenErr error
		wantN     int
		wantErr   error
	}{
		{name: "retry_never_latches_error", retryCfg: &retryConfig{policy: RetryNever}, useState: true, wantErr: errReadStallTimeout},
		{name: "partial_read_returns_bytes_and_latches_error", data: readData[:4], retryCfg: &retryConfig{policy: RetryNever}, useState: true, wantN: 4, wantErr: errReadStallTimeout},
		{name: "canceled_context_latches_error_without_reopen", retryCfg: &retryConfig{policy: RetryAlways}, useState: true, cancelCtx: true, wantErr: context.Canceled},
		{name: "nil_retry_state_latches_reopen_error", data: readData[:4], reopenErr: errReopenFailed, wantN: 4, wantErr: errReopenFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.cancelCtx {
				cancel()
			}
			body := &fakeReadCloser{data: []byte(tc.data), counts: []int{len(tc.data)}, err: errReadStallTimeout}
			var downloadCalls int
			var st *readerRetryState
			if tc.useState {
				st = newReaderRetryState(tc.retryCfg, true)
			}
			reopen, _ := testReaderReopen(&settings{idempotent: true, retry: tc.retryCfg}, st, func(context.Context) (*http.Response, error) {
				downloadCalls++
				return nil, tc.reopenErr
			})
			r := &httpReader{
				body:   body,
				reopen: func(seen int64, cause error) (*http.Response, error) { return reopen(ctx, seen, cause) },
			}

			buf := make([]byte, 8)
			n, err := r.Read(buf)
			if n != tc.wantN || string(buf[:n]) != tc.data || !errors.Is(err, tc.wantErr) {
				t.Errorf("first Read() = (%d %q, %v), want (%d %q, %v)", n, buf[:n], err, tc.wantN, tc.data, tc.wantErr)
			}
			if n2, err2 := r.Read(buf); n2 != 0 || err2 != err {
				t.Errorf("second Read() = (%d, %v), want (0, %v)", n2, err2, err)
			}
			if err := r.Close(); err != nil {
				t.Errorf("Close() = %v, want nil", err)
			}
			if body.reads != 1 || body.closes != 1 {
				t.Errorf("body reads/closes = %d/%d, want 1/1", body.reads, body.closes)
			}
			wantDownloads := 0
			if tc.reopenErr != nil {
				wantDownloads = 1
			}
			if downloadCalls != wantDownloads {
				t.Errorf("download calls = %d, want %d", downloadCalls, wantDownloads)
			}
		})
	}

	t.Run("full_buffer_read_error_defers_reopen_until_next_read", func(t *testing.T) {
		body := &fakeReadCloser{data: []byte(readData[:4]), counts: []int{4}, err: errReadStallTimeout}
		var reopenCalls int
		var gotSeen int64
		var gotCause error
		r := &httpReader{
			body: body,
			reopen: func(seen int64, cause error) (*http.Response, error) {
				reopenCalls++
				gotSeen, gotCause = seen, cause
				return &http.Response{Body: bodyReader(readData[4:])}, nil
			},
		}

		buf := make([]byte, 4)
		n, err := r.Read(buf)
		if n != 4 || err != nil || string(buf) != readData[:4] {
			t.Fatalf("first Read() = (%d %q, %v), want (4 %q, nil)", n, buf, err, readData[:4])
		}
		if reopenCalls != 0 || body.closes != 1 {
			t.Errorf("after full-buffer Read: reopenCalls=%d closes=%d, want 0/1", reopenCalls, body.closes)
		}

		rest, err := io.ReadAll(r)
		if err != nil || string(rest) != readData[4:] {
			t.Fatalf("io.ReadAll(r) = (%q, %v), want (%q, nil)", rest, err, readData[4:])
		}
		if reopenCalls != 1 || gotSeen != 4 || !errors.Is(gotCause, errReadStallTimeout) {
			t.Errorf("reopen = (calls:%d seen:%d cause:%v), want (1, 4, %v)", reopenCalls, gotSeen, gotCause, errReadStallTimeout)
		}
	})

	t.Run("successful_reopen_forwards_seen_and_resets_budget", func(t *testing.T) {
		ctx := t.Context()
		s := &settings{idempotent: true, retry: &retryConfig{policy: RetryAlways, maxAttempts: intPointer(2), backoff: fastBackoff}}
		st := newReaderRetryState(s.retry, true)
		// Spend attempt 1->2 at seen=0 so reopen succeeds only if seen=4 resets the budget.
		if err := st.prepareMidStreamReopen(ctx, 0, errReadStallTimeout, "b", "o"); err != nil {
			t.Fatalf("prepareMidStreamReopen(seen=0) = %v, want nil", err)
		}
		reopen, _ := testReaderReopen(s, st, func(context.Context) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusPartialContent, Body: bodyReader(readData[4:])}, nil
		})
		r := &httpReader{
			body:   &fakeReadCloser{data: []byte(readData[:4]), counts: []int{4}, err: errReadStallTimeout},
			reopen: func(seen int64, cause error) (*http.Response, error) { return reopen(ctx, seen, cause) },
		}

		got, err := io.ReadAll(r)
		if err != nil || string(got) != readData {
			t.Fatalf("io.ReadAll(r) = (%q, %v), want (%q, nil)", got, err, readData)
		}
		if st.lastProgressSeen != 4 || r.err != nil {
			t.Errorf("state = (lastProgressSeen:%d r.err:%v), want (4, nil)", st.lastProgressSeen, r.err)
		}
	})

	t.Run("max_attempts_spans_reopen_503_and_latches_error", func(t *testing.T) {
		ctx := t.Context()
		s := &settings{idempotent: true, retry: &retryConfig{policy: RetryAlways, maxAttempts: intPointer(3), backoff: fastBackoff}}
		st := newReaderRetryState(s.retry, s.idempotent)

		var gotInfos []retryInfo
		reopen, params := testReaderReopen(s, st, func(ctx context.Context) (*http.Response, error) {
			gotInfos = append(gotInfos, parseRetryInfo(callctx.HeadersFromContext(ctx)[xGoogHeaderKey]))
			if len(gotInfos) == 1 {
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(iotest.ErrReader(errReadStallTimeout))}, nil
			}
			return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: bodyReader("unavailable")}, nil
		})

		res, err := reopen(ctx, 0, nil)
		if err != nil {
			t.Fatalf("initial reopen(0) = %v, want nil", err)
		}
		r, err := parseReadResponse(res, params, func(seen int64, cause error) (*http.Response, error) {
			return reopen(ctx, seen, cause)
		})
		if err != nil {
			t.Fatalf("parseReadResponse() = %v, want nil", err)
		}
		defer r.Close()

		buf := make([]byte, 8)
		_, firstErr := r.Read(buf)
		var gErr *googleapi.Error
		if !errors.As(firstErr, &gErr) || gErr.Code != http.StatusServiceUnavailable {
			t.Errorf("first Read() err = %v, want HTTP 503", firstErr)
		}
		if gErr != nil {
			assertRetryErr(t, firstErr, gErr, "retry failed after 3 attempts")
		}
		if n, secondErr := r.Read(buf); n != 0 || secondErr != firstErr {
			t.Errorf("second Read() = (%d, %v), want (0, %v)", n, secondErr, firstErr)
		}
		wantInfos := []retryInfo{
			{invocationID: st.invocationID, attempt: 1},
			{invocationID: st.invocationID, attempt: 2},
			{invocationID: st.invocationID, attempt: 3},
		}
		if diff := cmp.Diff(wantInfos, gotInfos, cmp.AllowUnexported(retryInfo{})); diff != "" {
			t.Errorf("retry infos mismatch (-want +got):\n%s", diff)
		}
	})

	t.Run("read_after_close_does_not_reopen", func(t *testing.T) {
		t.Run("normal_and_zero_len_read", func(t *testing.T) {
			body := &fakeReadCloser{data: []byte(readData), counts: []int{len(readData)}}
			var reopenCalls int
			r := &httpReader{
				body: body,
				reopen: func(int64, error) (*http.Response, error) {
					reopenCalls++
					return &http.Response{Body: bodyReader(readData)}, nil
				},
			}
			if err := r.Close(); err != nil {
				t.Fatalf("first Close() = %v, want nil", err)
			}
			if err := r.Close(); err != nil {
				t.Fatalf("second Close() = %v, want nil", err)
			}
			if n, err := r.Read(make([]byte, 4)); n != 0 || !errors.Is(err, errReaderClosed) {
				t.Errorf("Read(buf) after Close = (%d, %v), want (0, %v)", n, err, errReaderClosed)
			}
			if n, err := r.Read(nil); n != 0 || !errors.Is(err, errReaderClosed) {
				t.Errorf("Read(nil) after Close = (%d, %v), want (0, %v)", n, err, errReaderClosed)
			}
			if reopenCalls != 0 || body.closes != 1 {
				t.Errorf("reopenCalls=%d closes=%d, want 0/1", reopenCalls, body.closes)
			}
		})

		t.Run("deferred_reopen_cleared_on_close", func(t *testing.T) {
			body := &fakeReadCloser{data: []byte(readData[:4]), counts: []int{4}, err: errReadStallTimeout}
			var reopenCalls int
			r := &httpReader{
				body: body,
				reopen: func(int64, error) (*http.Response, error) {
					reopenCalls++
					return &http.Response{Body: bodyReader(readData[4:])}, nil
				},
			}
			buf := make([]byte, 4)
			if n, err := r.Read(buf); n != 4 || err != nil {
				t.Fatalf("first Read() = (%d, %v), want (4, nil)", n, err)
			}
			if err := r.Close(); err != nil {
				t.Fatalf("Close() = %v, want nil", err)
			}
			if n, err := r.Read(buf); n != 0 || !errors.Is(err, errReaderClosed) {
				t.Errorf("Read() after deferred-reopen Close = (%d, %v), want (0, %v)", n, err, errReaderClosed)
			}
			if reopenCalls != 0 || r.reopenErr != nil {
				t.Errorf("reopenCalls=%d reopenErr=%v, want 0/nil", reopenCalls, r.reopenErr)
			}
		})

		t.Run("latched_error_preserved_after_close", func(t *testing.T) {
			terminalErr := errors.New("terminal reopen failure")
			r := &httpReader{err: terminalErr}
			if err := r.Close(); err != nil {
				t.Fatalf("Close() = %v, want nil", err)
			}
			if n, err := r.Read(make([]byte, 4)); n != 0 || err != terminalErr {
				t.Errorf("Read() after Close = (%d, %v), want (0, %v)", n, err, terminalErr)
			}
		})
	})
}

func TestHTTPReaderDecompressiveTranscodingCopyError(t *testing.T) {
	t.Parallel()
	errCorrupt := errors.New("corrupt gzip stream")
	errHTTP2Stream := http2Error("stream error: stream ID 1; INTERNAL_ERROR")
	errHTTP2GoAway := http2Error("http2: server sent GOAWAY and closed the connection")
	errWrappedEOF := &url.Error{Op: "Get", URL: "https://storage.googleapis.com/b/o", Err: io.EOF}

	for _, tc := range []struct {
		name           string
		bodyErr        error
		maxAttempts    int
		failCalls      int
		wantCalls      int
		wantErr        error
		wantData       string
		wantRetryCause string
	}{
		{name: "retries_until_success", bodyErr: io.ErrUnexpectedEOF, maxAttempts: 2, failCalls: 1, wantCalls: 2, wantData: readData[4:]},
		{name: "http2_stream_error_retries", bodyErr: errHTTP2Stream, maxAttempts: 2, failCalls: 1, wantCalls: 2, wantData: readData[4:], wantRetryCause: "CONNECTION_ERROR"},
		{name: "http2_goaway_error_retries", bodyErr: errHTTP2GoAway, maxAttempts: 2, failCalls: 1, wantCalls: 2, wantData: readData[4:], wantRetryCause: "CONNECTION_ERROR"},
		{name: "wrapped_eof_retries_and_records_metric_cause", bodyErr: errWrappedEOF, maxAttempts: 2, failCalls: 1, wantCalls: 2, wantData: readData[4:], wantRetryCause: "CONNECTION_ERROR"},
		{name: "bare_eof_maps_to_unexpected_eof_and_records_metric_cause", bodyErr: io.EOF, maxAttempts: 2, failCalls: 2, wantCalls: 2, wantErr: io.ErrUnexpectedEOF, wantRetryCause: "CONNECTION_ERROR"},
		{name: "non_retryable_error_stops_immediately", bodyErr: errCorrupt, maxAttempts: 2, failCalls: 1, wantCalls: 1, wantErr: errCorrupt},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ms := &metricsState{}
			ctx := contextWithMetricsState(t.Context(), ms)
			s := &settings{
				idempotent: true,
				retry: &retryConfig{
					policy:      RetryAlways,
					maxAttempts: intPointer(tc.maxAttempts),
					backoff:     &gax.Backoff{Initial: time.Nanosecond, Max: time.Nanosecond},
				},
			}
			var calls int
			var lastInfo retryInfo
			var failedBodies []*fakeReadCloser
			reopen, _ := testReaderReopen(s, nil, func(ctx context.Context) (*http.Response, error) {
				calls++
				lastInfo = parseRetryInfo(callctx.HeadersFromContext(ctx)[xGoogHeaderKey])
				var body io.ReadCloser = bodyReader(readData)
				if calls <= tc.failCalls {
					tb := &fakeReadCloser{data: []byte(readData[:2]), counts: []int{2, 0}, err: tc.bodyErr}
					failedBodies = append(failedBodies, tb)
					body = tb
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"X-Goog-Stored-Content-Encoding": {"gzip"}},
					Body:       body,
				}, nil
			})

			res, err := reopen(ctx, 4, nil)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Errorf("reopen(4) err = %v, want %v", err, tc.wantErr)
				}
			} else {
				if err != nil {
					t.Fatalf("reopen(4) err = %v, want nil", err)
				}
				defer res.Body.Close()
				got, readErr := io.ReadAll(res.Body)
				if readErr != nil || string(got) != tc.wantData {
					t.Errorf("io.ReadAll(res.Body) = (%q, %v), want (%q, nil)", got, readErr, tc.wantData)
				}
			}
			if calls != tc.wantCalls {
				t.Errorf("download calls = %d, want %d", calls, tc.wantCalls)
			}
			for i, tb := range failedBodies {
				if tb.closes != 1 {
					t.Errorf("failed response body #%d closes = %d, want 1", i+1, tb.closes)
				}
			}
			if tc.wantRetryCause != "" {
				gotCause := ms.retryState().observe(retryInfo{invocationID: lastInfo.invocationID, attempt: lastInfo.attempt + 1}, "OK")
				if gotCause != tc.wantRetryCause {
					t.Errorf("retryTracker cause = %q, want %q", gotCause, tc.wantRetryCause)
				}
			}
		})
	}
}

var noopStallHTTPClient = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
	return nil, errors.New("unexpected request")
})}

func clearStallEnv(t *testing.T) {
	t.Helper()
	t.Setenv(storageDisableHTTPMidStreamReadStallVar, "")
	t.Setenv(dynamicReadReqInitialTimeoutEnv, "")
	t.Setenv(dynamicReadReqIncreaseRateEnv, "")
}

func mustHTTPStorageClient(t *testing.T, client *Client) *httpStorageClient {
	t.Helper()
	tc := client.tc
	if mc, ok := tc.(*metricsStorageClient); ok {
		tc = mc.storageClient
	}
	sc, ok := tc.(*httpStorageClient)
	if !ok {
		t.Fatalf("client.tc type = %T, want *httpStorageClient", tc)
	}
	return sc
}

func mustHTTPReader(t *testing.T, r *Reader) *httpReader {
	t.Helper()
	hr, ok := r.reader.(*httpReader)
	if !ok {
		t.Fatalf("r.reader type = %T, want *httpReader", r.reader)
	}
	return hr
}

func newStallTestClient(t *testing.T, hc *http.Client, endpoint string, minTimeout time.Duration) (*Client, *httpStorageClient) {
	t.Helper()
	opts := []option.ClientOption{
		option.WithHTTPClient(hc),
		option.WithoutAuthentication(),
		WithXMLReads(),
		experimental.WithReadStallTimeout(&experimental.ReadStallTimeoutConfig{
			TargetPercentile: 0.99,
			Min:              minTimeout,
		}),
	}
	if endpoint != "" {
		opts = append(opts, option.WithEndpoint(endpoint))
	}
	client, err := NewClient(t.Context(), opts...)
	if err != nil {
		t.Fatalf("NewClient() err = %v, want nil", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	sc := mustHTTPStorageClient(t, client)
	if endpoint != "" {
		// Raise only the initial-header timeout so live httptest runs do not flake
		// on cold dial/TLS/HTTP2 latency under -race while body Min stays tight.
		reqBD, err := newBucketDelayManager(0.99, defaultDynamicReadReqIncreaseRate, 10*time.Second, 10*time.Second, time.Hour)
		if err != nil {
			t.Fatalf("newBucketDelayManager() err = %v, want nil", err)
		}
		sc.dynamicReadReqStallTimeout = reqBD
	}
	return client, sc
}

func waitClosed(ch <-chan struct{}) bool {
	timer := time.NewTimer(30 * time.Second)
	defer timer.Stop()
	select {
	case <-ch:
		return true
	case <-timer.C:
		return false
	}
}

func assertSharedRetryInfos(t *testing.T, got []retryInfo, wantAttempts ...int) {
	t.Helper()
	if len(got) != len(wantAttempts) {
		t.Fatalf("request count = %d (%+v), want %d", len(got), got, len(wantAttempts))
	}
	if got[0].invocationID == "" {
		t.Fatalf("first request missing gccl-invocation-id: %+v", got[0])
	}
	want := make([]retryInfo, len(wantAttempts))
	for i, a := range wantAttempts {
		want[i] = retryInfo{invocationID: got[0].invocationID, attempt: a}
	}
	if diff := cmp.Diff(want, got, cmp.AllowUnexported(retryInfo{})); diff != "" {
		t.Errorf("retry infos mismatch (-want +got):\n%s", diff)
	}
}

func parseUniqueRetryInfo(t *testing.T, vals []string) retryInfo {
	t.Helper()
	var invocationCnt, attemptCnt int
	for _, v := range vals {
		for tok := range strings.FieldsSeq(v) {
			if strings.HasPrefix(tok, "gccl-invocation-id/") {
				invocationCnt++
			} else if strings.HasPrefix(tok, "gccl-attempt-count/") {
				attemptCnt++
			}
		}
	}
	if invocationCnt > 1 || attemptCnt > 1 {
		t.Errorf("duplicate retry header tokens in %q: invocation_ids=%d attempt_counts=%d", vals, invocationCnt, attemptCnt)
	}
	return parseRetryInfo(vals)
}

func TestNewReadBodyDelayManager(t *testing.T) {
	clearStallEnv(t)

	tests := []struct {
		name           string
		minTimeout     time.Duration
		initial        time.Duration
		wantMaxAbort   time.Duration
		wantTrackerMax time.Duration
		wantInit       time.Duration
	}{
		{
			name:           "default_min_500ms",
			minTimeout:     500 * time.Millisecond,
			initial:        500 * time.Millisecond,
			wantMaxAbort:   20 * time.Minute,
			wantTrackerMax: 20 * time.Minute / 3,
			wantInit:       500 * time.Millisecond,
		},
		{
			name:           "gcsfuse_20s_init_1500ms_min",
			minTimeout:     1500 * time.Millisecond,
			initial:        20 * time.Second,
			wantMaxAbort:   20 * time.Minute,
			wantTrackerMax: 20 * time.Minute / 3,
			wantInit:       20 * time.Second / 3,
		},
		{
			name:           "min_400s_fallback_1h_tracker_20m",
			minTimeout:     20 * time.Minute / 3,
			initial:        20 * time.Minute / 3,
			wantMaxAbort:   time.Hour,
			wantTrackerMax: 20 * time.Minute,
			wantInit:       20 * time.Minute / 3,
		},
		{
			name:           "min_20m_fallback_1h_tracker_1h",
			minTimeout:     20 * time.Minute,
			initial:        20 * time.Minute,
			wantMaxAbort:   time.Hour,
			wantTrackerMax: time.Hour,
			wantInit:       20 * time.Minute,
		},
		{
			name:           "initial_below_3x_min_clamps_to_min",
			minTimeout:     time.Second,
			initial:        2 * time.Second,
			wantMaxAbort:   20 * time.Minute,
			wantTrackerMax: 20 * time.Minute / 3,
			wantInit:       time.Second,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &experimental.ReadStallTimeoutConfig{
				TargetPercentile: 0.99,
				Min:              tc.minTimeout,
			}
			bd, maxAbort, err := newReadBodyDelayManager(cfg, defaultDynamicReadReqIncreaseRate, tc.initial)
			if err != nil {
				t.Fatalf("newReadBodyDelayManager(min=%v, init=%v) err = %v, want nil", tc.minTimeout, tc.initial, err)
			}
			if maxAbort != tc.wantMaxAbort || bd.maxDelay != tc.wantTrackerMax || bd.minDelay != tc.minTimeout || bd.getValue("b") != tc.wantInit {
				t.Errorf("got (maxAbort=%v trackerMax=%v min=%v init=%v), want (%v %v %v %v)",
					maxAbort, bd.maxDelay, bd.minDelay, bd.getValue("b"),
					tc.wantMaxAbort, tc.wantTrackerMax, tc.minTimeout, tc.wantInit)
			}
		})
	}

	_, sc := newStallTestClient(t, noopStallHTTPClient, "", 25*time.Minute)
	if sc.dynamicReadBodyStallTimeout == nil || sc.readBodyMaxAbort != time.Hour {
		t.Errorf("NewClient(min=25m) body stall = (%v, %v), want (non-nil, 1h)", sc.dynamicReadBodyStallTimeout, sc.readBodyMaxAbort)
	}

	t.Setenv(dynamicReadReqInitialTimeoutEnv, "9s")
	_, sc2 := newStallTestClient(t, noopStallHTTPClient, "", 500*time.Millisecond)
	if got := sc2.dynamicReadBodyStallTimeout.getValue("b"); got != 3*time.Second {
		t.Errorf("NewClient(initial=9s) body initial delay = %v, want 3s", got)
	}

	for _, tc := range []struct {
		name       string
		minTimeout time.Duration
	}{
		{name: "negative_min", minTimeout: -time.Second},
		{name: "min_at_upper_bound", minTimeout: time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, err := NewClient(t.Context(),
				option.WithHTTPClient(noopStallHTTPClient),
				option.WithoutAuthentication(),
				WithXMLReads(),
				experimental.WithReadStallTimeout(&experimental.ReadStallTimeoutConfig{
					TargetPercentile: 0.99,
					Min:              tc.minTimeout,
				}),
			)
			if err == nil {
				_ = client.Close()
				t.Fatalf("NewClient(min=%v) err = nil, want error", tc.minTimeout)
			}
		})
	}
}

func TestWrapReadResponseBody(t *testing.T) {
	type ctxKey struct{}
	bd, err := newBucketDelayManager(0.99, defaultDynamicReadReqIncreaseRate, time.Second, time.Second, time.Minute)
	if err != nil {
		t.Fatalf("newBucketDelayManager() err = %v, want nil", err)
	}

	tests := []struct {
		name      string
		bodyStall bool
		status    int
		length    int64
		nilRes    bool
		nilBody   bool
		noBody    bool
		wantKind  string
	}{
		{name: "nil_response", bodyStall: true, length: -1, nilRes: true, wantKind: "canceled"},
		{name: "nil_body", bodyStall: true, status: http.StatusOK, length: -1, nilBody: true, wantKind: "canceled"},
		{name: "http_no_body", bodyStall: true, status: http.StatusOK, length: -1, noBody: true, wantKind: "canceled"},
		{name: "kill_switch_disabled", bodyStall: false, status: http.StatusOK, length: -1, wantKind: "cancel"},
		{name: "zero_length_head", bodyStall: true, status: http.StatusOK, length: 0, wantKind: "cancel"},
		{name: "non_2xx_500", bodyStall: true, status: http.StatusInternalServerError, length: -1, wantKind: "cancel"},
		{name: "ok_200_stall_reader", bodyStall: true, status: http.StatusOK, length: -1, wantKind: "stall"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sc := &httpStorageClient{readBodyMaxAbort: time.Minute}
			if tc.bodyStall {
				sc.dynamicReadBodyStallTimeout = bd
			}
			var res *http.Response
			var rawBody *fakeReadCloser
			if !tc.nilRes {
				res = &http.Response{StatusCode: tc.status}
				switch {
				case tc.noBody:
					res.Body = http.NoBody
				case !tc.nilBody:
					rawBody = &fakeReadCloser{data: []byte("ok"), counts: []int{2}, err: io.EOF}
					res.Body = rawBody
				}
			}

			callerCtx := context.WithValue(t.Context(), ctxKey{}, 1)
			reqCtx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			sc.wrapReadResponseBody(callerCtx, res, cancel, "b", tc.length)

			if tc.wantKind == "canceled" {
				if !errors.Is(reqCtx.Err(), context.Canceled) || context.Cause(reqCtx) != context.Canceled {
					t.Errorf("reqCtx (err=%v, cause=%v), want (context.Canceled, context.Canceled)", reqCtx.Err(), context.Cause(reqCtx))
				}
				if tc.noBody && res.Body != http.NoBody {
					t.Errorf("res.Body = %T, want unwrapped http.NoBody", res.Body)
				}
				return
			}

			switch tc.wantKind {
			case "stall":
				sr, ok := res.Body.(*stallReader)
				if !ok {
					t.Fatalf("res.Body type = %T, want *stallReader", res.Body)
				}
				if sr.ctx != callerCtx {
					t.Errorf("stallReader.ctx = %v, want callerCtx %v", sr.ctx, callerCtx)
				}
				if sr.onStall != nil {
					t.Error("sr.onStall != nil when metrics disabled, want nil")
				}
			case "cancel":
				if _, ok := res.Body.(*cancelOnCloseReadCloser); !ok {
					t.Fatalf("res.Body type = %T, want *cancelOnCloseReadCloser", res.Body)
				}
			}
			if reqCtx.Err() != nil {
				t.Errorf("reqCtx.Err() before Close = %v, want nil", reqCtx.Err())
			}
			if err := res.Body.Close(); err != nil {
				t.Errorf("res.Body.Close() err = %v, want nil", err)
			}
			if rawBody.closes != 1 || !errors.Is(reqCtx.Err(), context.Canceled) {
				t.Errorf("after Close (closes=%d, ctxErr=%v), want (1, context.Canceled)", rawBody.closes, reqCtx.Err())
			}
		})
	}

	t.Run("standard_metrics_only_leaves_onStall_nil", func(t *testing.T) {
		cm, _ := newTestMetrics(t, false)
		sc := &httpStorageClient{
			readBodyMaxAbort:            time.Minute,
			dynamicReadBodyStallTimeout: bd,
			metrics:                     cm,
		}
		res := &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader("ok")),
		}
		_, cancel := context.WithCancelCause(t.Context())
		defer cancel(nil)
		sc.wrapReadResponseBody(t.Context(), res, cancel, "b", -1)
		defer res.Body.Close()

		sr, ok := res.Body.(*stallReader)
		if !ok {
			t.Fatalf("res.Body type = %T, want *stallReader", res.Body)
		}
		if sr.onStall != nil {
			t.Error("sr.onStall != nil when debug metrics are off, want nil")
		}
	})
}

func TestHTTPReaderMidStreamStallRecovery(t *testing.T) {
	clearStallEnv(t)

	for _, tc := range []struct {
		name  string
		http2 bool
	}{
		{name: "http1", http2: false},
		{name: "http2", http2: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const minTimeout = 50 * time.Millisecond
			payload := bytes.Repeat([]byte("abcdefgh"), 16)
			half := len(payload) / 2
			wantCRC := crc32.Checksum(payload, crc32cTable)
			firstCanceled := make(chan struct{})

			var (
				mu          sync.Mutex
				gotInfos    []retryInfo
				remoteAddrs []string
				ranges      []string
				protos      []int
			)
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				gotInfos = append(gotInfos, parseUniqueRetryInfo(t, r.Header.Values(xGoogHeaderKey)))
				remoteAddrs = append(remoteAddrs, r.RemoteAddr)
				ranges = append(ranges, r.Header.Get("Range"))
				protos = append(protos, r.ProtoMajor)
				attempt := len(gotInfos)
				mu.Unlock()

				w.Header().Set("X-Goog-Generation", "1")
				if attempt == 1 {
					w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
					w.Header().Set("X-Goog-Hash", "crc32c="+encodeUint32(wantCRC))
					_, _ = w.Write(payload[:half])
					w.(http.Flusher).Flush()
					if waitClosed(r.Context().Done()) {
						close(firstCanceled)
					}
					return
				}
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", half, len(payload)-1, len(payload)))
				w.Header().Set("Content-Length", strconv.Itoa(len(payload)-half))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(payload[half:])
			})

			srv := httptest.NewUnstartedServer(handler)
			if tc.http2 {
				srv.EnableHTTP2 = true
				srv.StartTLS()
			} else {
				srv.Start()
			}
			t.Cleanup(srv.Close)

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			client, _ := newStallTestClient(t, srv.Client(), srv.URL, minTimeout)
			start := time.Now()
			r, err := client.Bucket("b").Object("o").Retryer(
				WithMaxAttempts(2),
				WithBackoff(gax.Backoff{Initial: time.Millisecond, Max: time.Millisecond}),
			).NewReader(ctx)
			if err != nil {
				t.Fatalf("NewReader() err = %v, want nil", err)
			}
			defer r.Close()

			got, err := io.ReadAll(r)
			elapsed := time.Since(start)
			if err != nil {
				t.Fatalf("io.ReadAll() err = %v, want nil", err)
			}
			if !waitClosed(firstCanceled) {
				t.Fatal("timed out waiting for first request cancellation")
			}

			if !bytes.Equal(got, payload) {
				t.Errorf("read len = %d, want %d with matching bytes", len(got), len(payload))
			}
			if !r.checkCRC || r.Attrs.CRC32C != wantCRC {
				t.Errorf("CRC state = (check=%v, crc=%d), want (true, %d)", r.checkCRC, r.Attrs.CRC32C, wantCRC)
			}
			wantAbort := minTimeout * defaultStallTimeoutMultiplier
			if elapsed < wantAbort {
				t.Errorf("elapsed = %v, want >= %v", elapsed, wantAbort)
			}

			mu.Lock()
			defer mu.Unlock()
			assertSharedRetryInfos(t, gotInfos, 1, 2)
			if wantRange := fmt.Sprintf("bytes=%d-", half); ranges[1] != wantRange {
				t.Errorf("second request Range = %q, want %q", ranges[1], wantRange)
			}
			if tc.http2 {
				if !slices.Equal(protos, []int{2, 2}) {
					t.Errorf("request ProtoMajor = %v, want [2 2]", protos)
				}
			} else if remoteAddrs[1] == remoteAddrs[0] {
				t.Errorf("second request reused RemoteAddr %q after stall, want new connection", remoteAddrs[1])
			}
		})
	}

	t.Run("range_read", func(t *testing.T) {
		const (
			minTimeout = 50 * time.Millisecond
			full       = "0123456789abcdef"
			offset     = 2
			length     = 8
			seen       = 3
		)
		wantPayload := []byte(full[offset : offset+length])
		firstCanceled := make(chan struct{})

		var (
			mu     sync.Mutex
			ranges []string
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			ranges = append(ranges, r.Header.Get("Range"))
			attempt := len(ranges)
			mu.Unlock()

			w.Header().Set("X-Goog-Generation", "1")
			if attempt == 1 {
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", offset, offset+length-1, len(full)))
				w.Header().Set("Content-Length", strconv.Itoa(length))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(wantPayload[:seen])
				w.(http.Flusher).Flush()
				if waitClosed(r.Context().Done()) {
					close(firstCanceled)
				}
				return
			}
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", offset+seen, offset+length-1, len(full)))
			w.Header().Set("Content-Length", strconv.Itoa(length-seen))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(wantPayload[seen:])
		}))
		t.Cleanup(srv.Close)

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		client, _ := newStallTestClient(t, srv.Client(), srv.URL, minTimeout)
		r, err := client.Bucket("b").Object("o").Retryer(
			WithMaxAttempts(2),
			WithBackoff(gax.Backoff{Initial: time.Millisecond, Max: time.Millisecond}),
		).NewRangeReader(ctx, offset, length)
		if err != nil {
			t.Fatalf("NewRangeReader() err = %v, want nil", err)
		}
		defer r.Close()

		got, err := io.ReadAll(r)
		if err != nil {
			t.Fatalf("io.ReadAll() err = %v, want nil", err)
		}
		if !waitClosed(firstCanceled) {
			t.Fatal("timed out waiting for first range request cancellation")
		}
		if !bytes.Equal(got, wantPayload) {
			t.Errorf("read = %q, want %q", got, wantPayload)
		}
		if n, err := r.Read(make([]byte, 4)); n != 0 || err != io.EOF {
			t.Errorf("Read() after EOF = (%d, %v), want (0, io.EOF)", n, err)
		}

		mu.Lock()
		defer mu.Unlock()
		if wantRanges := []string{"bytes=2-9", "bytes=5-9"}; !slices.Equal(ranges, wantRanges) {
			t.Errorf("request Range headers = %q, want %q", ranges, wantRanges)
		}
	})
}

func TestHTTPReaderMidStreamStallKillSwitch(t *testing.T) {
	clearStallEnv(t)

	for _, tc := range []struct {
		name        string
		val         string
		wantEnabled bool
	}{
		{name: "true", val: "true", wantEnabled: false},
		{name: "one", val: "1", wantEnabled: false},
		{name: "false", val: "false", wantEnabled: true},
		{name: "invalid", val: "invalid", wantEnabled: true},
		{name: "empty", val: "", wantEnabled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(storageDisableHTTPMidStreamReadStallVar, tc.val)
			_, sc := newStallTestClient(t, noopStallHTTPClient, "", 50*time.Millisecond)
			if sc.dynamicReadReqStallTimeout == nil {
				t.Errorf("dynamicReadReqStallTimeout = nil for %q, want non-nil", tc.val)
			}
			if got := sc.dynamicReadBodyStallTimeout != nil; got != tc.wantEnabled {
				t.Errorf("mid-stream enabled = %v for %q, want %v", got, tc.val, tc.wantEnabled)
			}
		})
	}

	t.Run("disabled_allows_pause_and_cancels_on_close", func(t *testing.T) {
		t.Setenv(storageDisableHTTPMidStreamReadStallVar, "true")
		payload := []byte("hello-midstream-disabled")
		half := len(payload) / 2
		var calls atomic.Int32
		var reqCtx context.Context
		hc := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			calls.Add(1)
			reqCtx = req.Context()
			step := 0
			return &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: int64(len(payload)),
				Header:        http.Header{"Content-Length": {strconv.Itoa(len(payload))}},
				Body: &funcReadCloser{readFn: func(p []byte) (int, error) {
					step++
					if step == 1 {
						return copy(p, payload[:half]), nil
					}
					timer := time.NewTimer(200 * time.Millisecond)
					defer timer.Stop()
					select {
					case <-timer.C:
					case <-req.Context().Done():
						return 0, req.Context().Err()
					}
					return copy(p, payload[half:]), io.EOF
				}},
			}, nil
		})}

		client, _ := newStallTestClient(t, hc, "", 50*time.Millisecond)
		r, err := client.Bucket("b").Object("o").NewReader(t.Context())
		if err != nil {
			t.Fatalf("NewReader() err = %v, want nil", err)
		}
		if mustHTTPReader(t, r).hasWantBytes {
			_ = r.Close()
			t.Fatal("hasWantBytes = true with kill switch enabled, want false")
		}
		got, err := io.ReadAll(r)
		if err != nil {
			_ = r.Close()
			t.Fatalf("io.ReadAll() err = %v, want nil", err)
		}
		if reqCtx == nil || reqCtx.Err() != nil {
			_ = r.Close()
			t.Fatalf("attempt ctx before Close = %v, want non-nil live ctx", reqCtx)
		}
		if err := r.Close(); err != nil {
			t.Errorf("Close() err = %v, want nil", err)
		}
		if reqCtx.Err() == nil || !bytes.Equal(got, payload) || calls.Load() != 1 {
			t.Errorf("after Close: ctxErr=%v read=%q calls=%d", reqCtx.Err(), got, calls.Load())
		}
	})

	t.Run("disabled_skips_shared_retry_state", func(t *testing.T) {
		t.Setenv(storageDisableHTTPMidStreamReadStallVar, "true")
		var calls atomic.Int32
		hc := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			if calls.Add(1) == 1 {
				return &http.Response{
					StatusCode:    http.StatusOK,
					ContentLength: 10,
					Header:        http.Header{"Content-Length": {"10"}},
					Body: &funcReadCloser{readFn: func(p []byte) (int, error) {
						return copy(p, "hello"), io.ErrUnexpectedEOF
					}},
				}, nil
			}
			return &http.Response{
				StatusCode:    http.StatusPartialContent,
				ContentLength: 5,
				Header:        http.Header{"Content-Range": {"bytes 5-9/10"}, "Content-Length": {"5"}},
				Body:          io.NopCloser(strings.NewReader("world")),
			}, nil
		})}

		client, _ := newStallTestClient(t, hc, "", 50*time.Millisecond)
		r, err := client.Bucket("b").Object("o").Retryer(WithPolicy(RetryNever)).NewReader(t.Context())
		if err != nil {
			t.Fatalf("NewReader() err = %v, want nil", err)
		}
		defer r.Close()
		got, err := io.ReadAll(r)
		if err != nil || string(got) != "helloworld" || calls.Load() != 2 {
			t.Fatalf("ReadAll() = (%q, %v, calls=%d), want (\"helloworld\", nil, 2)", got, err, calls.Load())
		}
	})
}

func TestHTTPReaderMidStreamStallEdgeCases(t *testing.T) {
	clearStallEnv(t)

	t.Run("zero_progress_exhaustion_and_headers", func(t *testing.T) {
		var (
			mu       sync.Mutex
			gotInfos []retryInfo
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			gotInfos = append(gotInfos, parseUniqueRetryInfo(t, r.Header.Values(xGoogHeaderKey)))
			mu.Unlock()
			w.Header().Set("Content-Length", "16")
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			waitClosed(r.Context().Done())
		}))
		t.Cleanup(srv.Close)

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		client, _ := newStallTestClient(t, srv.Client(), srv.URL, 50*time.Millisecond)
		r, err := client.Bucket("b").Object("o").Retryer(
			WithMaxAttempts(2),
			WithBackoff(gax.Backoff{Initial: time.Millisecond, Max: time.Millisecond}),
		).NewReader(ctx)
		if err != nil {
			t.Fatalf("NewReader() err = %v, want nil", err)
		}
		defer r.Close()

		buf := make([]byte, 8)
		_, firstErr := r.Read(buf)
		assertRetryErr(t, firstErr, errReadStallTimeout, "retry failed after 2 attempts")
		if n, secondErr := r.Read(buf); n != 0 || secondErr != firstErr {
			t.Errorf("second Read() = (%d, %v), want (0, %v)", n, secondErr, firstErr)
		}
		mu.Lock()
		defer mu.Unlock()
		assertSharedRetryInfos(t, gotInfos, 1, 2)
	})

	t.Run("round_trip_error_returns_without_wrapping", func(t *testing.T) {
		wantErr := errors.New("dial failed")
		var reqCtx context.Context
		hc := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			reqCtx = req.Context()
			return nil, wantErr
		})}
		client, _ := newStallTestClient(t, hc, "", 500*time.Millisecond)
		_, err := client.Bucket("b").Object("o").Retryer(WithPolicy(RetryNever)).NewReader(t.Context())
		if !errors.Is(err, wantErr) {
			t.Fatalf("NewReader() err = %v, want %v", err, wantErr)
		}
		if reqCtx == nil {
			t.Fatal("reqCtx = nil, want non-nil")
		}
		if !errors.Is(reqCtx.Err(), context.Canceled) {
			t.Errorf("attempt ctx err = %v, want context.Canceled", reqCtx.Err())
		}
	})

	t.Run("initial_stall_then_mid_stream_recovery", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			http2 bool
		}{
			{name: "http1", http2: false},
			{name: "http2", http2: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv(dynamicReadReqInitialTimeoutEnv, "100ms")
				payload := bytes.Repeat([]byte("abcdefgh"), 16)
				half := len(payload) / 2
				wantCRC := crc32.Checksum(payload, crc32cTable)
				firstCanceled := make(chan struct{})
				secondCanceled := make(chan struct{})

				var (
					mu       sync.Mutex
					gotInfos []retryInfo
					protos   []int
				)
				handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					gotInfos = append(gotInfos, parseUniqueRetryInfo(t, r.Header.Values(xGoogHeaderKey)))
					protos = append(protos, r.ProtoMajor)
					attempt := len(gotInfos)
					mu.Unlock()

					w.Header().Set("X-Goog-Generation", "1")
					switch attempt {
					case 1:
						// Stall before sending response headers to trigger initial-response stall timeout.
						if waitClosed(r.Context().Done()) {
							close(firstCanceled)
						}
					case 2:
						// Send headers and half the body, then stall mid-stream.
						w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
						w.Header().Set("X-Goog-Hash", "crc32c="+encodeUint32(wantCRC))
						_, _ = w.Write(payload[:half])
						w.(http.Flusher).Flush()
						if waitClosed(r.Context().Done()) {
							close(secondCanceled)
						}
					default:
						w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", half, len(payload)-1, len(payload)))
						w.Header().Set("Content-Length", strconv.Itoa(len(payload)-half))
						w.WriteHeader(http.StatusPartialContent)
						_, _ = w.Write(payload[half:])
					}
				})

				srv := httptest.NewUnstartedServer(handler)
				if tc.http2 {
					srv.EnableHTTP2 = true
					srv.StartTLS()
				} else {
					srv.Start()
				}
				t.Cleanup(srv.Close)

				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				client, err := NewClient(ctx,
					option.WithHTTPClient(srv.Client()),
					option.WithoutAuthentication(),
					option.WithEndpoint(srv.URL),
					WithXMLReads(),
					experimental.WithReadStallTimeout(&experimental.ReadStallTimeoutConfig{
						TargetPercentile: 0.99,
						Min:              100 * time.Millisecond,
					}),
				)
				if err != nil {
					t.Fatalf("NewClient() err = %v, want nil", err)
				}
				t.Cleanup(func() { _ = client.Close() })

				r, err := client.Bucket("b").Object("o").Retryer(
					WithMaxAttempts(2),
					WithBackoff(gax.Backoff{Initial: time.Millisecond, Max: time.Millisecond}),
				).NewReader(ctx)
				if err != nil {
					t.Fatalf("NewReader() err = %v, want nil", err)
				}
				defer r.Close()

				got, err := io.ReadAll(r)
				if err != nil {
					t.Fatalf("io.ReadAll() err = %v, want nil", err)
				}
				if !bytes.Equal(got, payload) {
					t.Errorf("read len = %d, want %d with matching bytes", len(got), len(payload))
				}
				if !waitClosed(firstCanceled) || !waitClosed(secondCanceled) {
					t.Fatal("timed out waiting for stalled requests to cancel")
				}
				mu.Lock()
				defer mu.Unlock()
				// Attempt 2 delivers half the payload before stalling, resetting the retry
				// counter to 1 so the reopen after progress carries attempt 2.
				assertSharedRetryInfos(t, gotInfos, 1, 2, 2)
				wantProto := 1
				if tc.http2 {
					wantProto = 2
				}
				for i, p := range protos {
					if p != wantProto {
						t.Errorf("attempt %d proto = HTTP/%d, want HTTP/%d", i+1, p, wantProto)
					}
				}
			})
		}
	})

	t.Run("caller_ctx_done_no_retry", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			minTimeout time.Duration
			timeout    time.Duration
			wantErr    error
		}{
			{name: "cancel", minTimeout: 500 * time.Millisecond, wantErr: context.Canceled},
			{name: "deadline_shorter_than_stall", minTimeout: 2 * time.Second, timeout: 150 * time.Millisecond, wantErr: context.DeadlineExceeded},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var cancel context.CancelFunc
				var calls atomic.Int32
				hc := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					calls.Add(1)
					served := false
					return &http.Response{
						StatusCode:    http.StatusOK,
						ContentLength: 10,
						Header:        http.Header{"Content-Length": {"10"}},
						Body: &funcReadCloser{readFn: func(p []byte) (int, error) {
							if !served {
								served = true
								return copy(p, "hello"), nil
							}
							if tc.timeout == 0 {
								cancel()
							} else {
								waitClosed(req.Context().Done())
							}
							return 0, req.Context().Err()
						}},
					}, nil
				})}

				client, sc := newStallTestClient(t, hc, "", tc.minTimeout)
				var ctx context.Context
				if tc.timeout > 0 {
					ctx, cancel = context.WithTimeout(t.Context(), tc.timeout)
				} else {
					ctx, cancel = context.WithCancel(t.Context())
				}
				defer cancel()
				r, err := client.Bucket("b").Object("o").NewReader(ctx)
				if err != nil {
					t.Fatalf("NewReader() err = %v, want nil", err)
				}
				defer r.Close()

				buf := make([]byte, 5)
				if _, err := io.ReadFull(r, buf); err != nil {
					t.Fatalf("ReadFull() err = %v, want nil", err)
				}
				before := sc.dynamicReadBodyStallTimeout.getValue("b")
				_, err = r.Read(buf)
				if !errors.Is(err, tc.wantErr) || errors.Is(err, errReadStallTimeout) {
					t.Errorf("Read() err = %v, want %v (not stall error)", err, tc.wantErr)
				}
				if calls.Load() != 1 || sc.dynamicReadBodyStallTimeout.getValue("b") != before {
					t.Errorf("calls=%d delay=%v, want 1 and unchanged %v", calls.Load(), sc.dynamicReadBodyStallTimeout.getValue("b"), before)
				}
			})
		}
	})

	t.Run("no_reopen_policies_after_progress", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			opt        RetryOption
			stallBody  bool
			wantErr    error
			wantSubstr string
		}{
			{name: "retry_never_mid_stream_stall", opt: WithPolicy(RetryNever), stallBody: true, wantErr: errReadStallTimeout},
			{name: "max_attempts_1_after_progress", opt: WithMaxAttempts(1), wantErr: io.ErrUnexpectedEOF, wantSubstr: "retry failed after 1 attempts"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				const minTimeout = 50 * time.Millisecond
				var calls atomic.Int32
				hc := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					calls.Add(1)
					served := false
					return &http.Response{
						StatusCode:    http.StatusOK,
						ContentLength: 10,
						Header:        http.Header{"Content-Length": {"10"}},
						Body: &funcReadCloser{readFn: func(p []byte) (int, error) {
							if !served {
								served = true
								return copy(p, "hello"), nil
							}
							if tc.stallBody {
								waitClosed(req.Context().Done())
								return 0, req.Context().Err()
							}
							return 0, io.ErrUnexpectedEOF
						}},
					}, nil
				})}

				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				client, _ := newStallTestClient(t, hc, "", minTimeout)
				r, err := client.Bucket("b").Object("o").Retryer(tc.opt).NewReader(ctx)
				if err != nil {
					t.Fatalf("NewReader() err = %v, want nil", err)
				}
				defer r.Close()

				buf := make([]byte, 5)
				if _, err := io.ReadFull(r, buf); err != nil {
					t.Fatalf("ReadFull() err = %v, want nil", err)
				}
				_, err = r.Read(buf)
				assertRetryErr(t, err, tc.wantErr, tc.wantSubstr)
				if calls.Load() != 1 {
					t.Errorf("request count = %d, want 1", calls.Load())
				}
			})
		}
	})

	t.Run("non_2xx_and_head_close_cancels_ctx", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			status     int
			length     int64
			wantMethod string
			wantBody   string
		}{
			{name: "non_2xx_500", status: http.StatusInternalServerError, length: -1, wantMethod: http.MethodGet, wantBody: "boom payload"},
			{name: "zero_length_head", status: http.StatusOK, length: 0, wantMethod: http.MethodHead},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var (
					gotMethod           string
					reqCtx              context.Context
					closed              bool
					canceledDuringRead  bool
					canceledDuringClose bool
				)
				hc := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					gotMethod = req.Method
					reqCtx = req.Context()
					return &http.Response{
						StatusCode:    tc.status,
						ContentLength: 12,
						Header:        make(http.Header),
						Body: &funcReadCloser{
							readFn: func(p []byte) (int, error) {
								if req.Context().Err() != nil {
									canceledDuringRead = true
								}
								return copy(p, tc.wantBody), io.EOF
							},
							closeFn: func() error {
								closed = true
								canceledDuringClose = req.Context().Err() != nil
								return nil
							},
						},
					}, nil
				})}

				client, _ := newStallTestClient(t, hc, "", 500*time.Millisecond)
				r, err := client.Bucket("b").Object("o").Retryer(WithPolicy(RetryNever)).NewRangeReader(t.Context(), 0, tc.length)
				if tc.wantBody != "" {
					var gErr *googleapi.Error
					if !errors.As(err, &gErr) || gErr.Code != tc.status || gErr.Body != tc.wantBody {
						t.Fatalf("NewRangeReader() err = %v, want HTTP %d with body %q", err, tc.status, tc.wantBody)
					}
				} else {
					if err != nil {
						t.Fatalf("NewRangeReader(0, 0) err = %v, want nil", err)
					}
					defer r.Close()
					if got, err := io.ReadAll(r); err != nil || len(got) != 0 {
						t.Errorf("HEAD ReadAll() = (%q, %v), want (\"\", nil)", got, err)
					}
				}
				if reqCtx == nil {
					t.Fatal("reqCtx = nil, want non-nil")
				}
				if gotMethod != tc.wantMethod || !closed || canceledDuringRead || canceledDuringClose || reqCtx.Err() == nil {
					t.Errorf("state = (method=%q closed=%v cancelRead=%v cancelClose=%v ctxErr=%v)",
						gotMethod, closed, canceledDuringRead, canceledDuringClose, reqCtx.Err())
				}
			})
		}
	})

	t.Run("zero_length_with_content_length_zero", func(t *testing.T) {
		t.Setenv(dynamicReadReqInitialTimeoutEnv, "10s")
		var gotBufLen int
		var closed bool
		hc := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: 0,
				Header:        http.Header{"Content-Length": {"0"}},
				Body: &funcReadCloser{
					readFn: func(p []byte) (int, error) {
						gotBufLen = len(p)
						return 0, io.EOF
					},
					closeFn: func() error {
						closed = true
						return nil
					},
				},
			}, nil
		})}
		client, sc := newStallTestClient(t, hc, "", 40*time.Millisecond)
		before := sc.dynamicReadBodyStallTimeout.getValue("b")
		r, err := client.Bucket("b").Object("o").NewReader(t.Context())
		if err != nil {
			t.Fatalf("NewReader() err = %v, want nil", err)
		}
		defer r.Close()
		if got, err := io.ReadAll(r); err != nil || len(got) != 0 {
			t.Fatalf("ReadAll() = (%q, %v), want (\"\", nil)", got, err)
		}
		if gotBufLen != 1 || !closed || sc.dynamicReadBodyStallTimeout.getValue("b") != before {
			t.Errorf("drainEOF state = (bufLen=%d closed=%v delay=%v), want (1 true %v)",
				gotBufLen, closed, sc.dynamicReadBodyStallTimeout.getValue("b"), before)
		}
	})

	t.Run("has_want_bytes_false", func(t *testing.T) {
		for _, tc := range []struct {
			name          string
			status        int
			contentLength int64
			uncompressed  bool
			header        http.Header
			body          string
			offset        int64
			length        int64
		}{
			{name: "zero_cl_without_header", status: http.StatusOK, contentLength: 0, header: http.Header{}, body: "hello", length: -1},
			{name: "zero_cl_with_nonzero_header", status: http.StatusOK, contentLength: 0, header: http.Header{"Content-Length": {"5"}}, body: "hello", length: -1},
			{name: "transport_uncompressed", status: http.StatusOK, contentLength: 2, uncompressed: true, header: http.Header{"Content-Length": {"2"}}, body: "hello-uncompressed", length: -1},
			{name: "server_uncompressed", status: http.StatusOK, contentLength: 2, header: http.Header{"X-Goog-Stored-Content-Encoding": {"gzip"}}, body: "hello-uncompressed", length: -1},
			{name: "range_missing_end", status: http.StatusPartialContent, contentLength: -1, header: http.Header{"Content-Range": {"bytes 2-/10"}}, body: "ok", offset: 2, length: 4},
			{name: "range_unparseable_end", status: http.StatusPartialContent, contentLength: -1, header: http.Header{"Content-Range": {"bytes 2-x/10"}}, body: "ok", offset: 2, length: 4},
			{name: "range_end_before_start", status: http.StatusPartialContent, contentLength: -1, header: http.Header{"Content-Range": {"bytes 5-2/10"}}, body: "ok", offset: 2, length: 4},
			{name: "range_overflow_span", status: http.StatusPartialContent, contentLength: -1, header: http.Header{"Content-Range": {"bytes 0-9223372036854775807/9223372036854775807"}}, body: "ok", offset: 2, length: 4},
		} {
			t.Run(tc.name, func(t *testing.T) {
				hc := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode:    tc.status,
						ContentLength: tc.contentLength,
						Uncompressed:  tc.uncompressed,
						Header:        tc.header.Clone(),
						Body:          io.NopCloser(strings.NewReader(tc.body)),
					}, nil
				})}
				client, _ := newStallTestClient(t, hc, "", 500*time.Millisecond)
				r, err := client.Bucket("b").Object("o").NewRangeReader(t.Context(), tc.offset, tc.length)
				if err != nil {
					t.Fatalf("NewRangeReader() err = %v, want nil", err)
				}
				defer r.Close()
				if mustHTTPReader(t, r).hasWantBytes {
					t.Errorf("hasWantBytes = true, want false")
				}
				if got, err := io.ReadAll(r); err != nil || string(got) != tc.body {
					t.Errorf("ReadAll() = (%q, %v), want (%q, nil)", got, err, tc.body)
				}
			})
		}
	})

	t.Run("decompressive_transcoding_copyn_stall", func(t *testing.T) {
		payload := []byte("0123456789abcdef")
		var calls atomic.Int32
		canceled := [2]chan struct{}{make(chan struct{}), make(chan struct{})}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := calls.Add(1)
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("X-Goog-Stored-Content-Encoding", "gzip")
			w.Header().Set("X-Goog-Generation", "1")
			w.WriteHeader(http.StatusOK)
			switch n {
			case 1:
				_, _ = w.Write(payload[:6])
				w.(http.Flusher).Flush()
				if waitClosed(r.Context().Done()) {
					close(canceled[0])
				}
			case 2:
				_, _ = w.Write(payload[:3])
				w.(http.Flusher).Flush()
				if waitClosed(r.Context().Done()) {
					close(canceled[1])
				}
			default:
				_, _ = w.Write(payload)
			}
		}))
		t.Cleanup(srv.Close)

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		client, _ := newStallTestClient(t, srv.Client(), srv.URL, 50*time.Millisecond)
		r, err := client.Bucket("b").Object("o").ReadCompressed(true).Retryer(
			WithMaxAttempts(3),
			WithBackoff(gax.Backoff{Initial: time.Millisecond, Max: time.Millisecond}),
		).NewReader(ctx)
		if err != nil {
			t.Fatalf("NewReader() err = %v, want nil", err)
		}
		defer r.Close()
		got, err := io.ReadAll(r)
		if err != nil || !bytes.Equal(got, payload) || calls.Load() != 3 {
			t.Errorf("got=(%q, %v) calls=%d, want (%q, nil, 3)", got, err, calls.Load(), payload)
		}
		if !waitClosed(canceled[0]) || !waitClosed(canceled[1]) {
			t.Error("timed out waiting for stalled attempt cancellations")
		}
	})

	t.Run("stalled_trailing_eof_no_416", func(t *testing.T) {
		const minTimeout = 2 * time.Second
		// Start elevated above minTimeout with a payload >= blockSize/8 so this
		// test catches any unintended decay on a stalled trailing EOF.
		t.Setenv(dynamicReadReqInitialTimeoutEnv, "300s")
		payload := bytes.Repeat([]byte("a"), int(defaultStallBlockSize/8))
		wantCRC := crc32.Checksum(payload, crc32cTable)
		var calls atomic.Int32
		hc := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			calls.Add(1)
			sent := 0
			return &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: int64(len(payload)),
				Header: http.Header{
					"Content-Length": {strconv.Itoa(len(payload))},
					"X-Goog-Hash":    {"crc32c=" + encodeUint32(wantCRC)},
				},
				Body: &funcReadCloser{readFn: func(p []byte) (int, error) {
					if sent < len(payload) {
						n := copy(p, payload[sent:])
						sent += n
						return n, nil
					}
					waitClosed(req.Context().Done())
					return 0, req.Context().Err()
				}},
			}, nil
		})}

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		client, sc := newStallTestClient(t, hc, "", minTimeout)
		before := sc.dynamicReadBodyStallTimeout.getValue("b")

		r, err := client.Bucket("b").Object("o").Retryer(
			WithMaxAttempts(2),
			WithBackoff(gax.Backoff{Initial: time.Millisecond, Max: time.Millisecond}),
		).NewReader(ctx)
		if err != nil {
			t.Fatalf("NewReader() err = %v, want nil", err)
		}
		defer r.Close()
		start := time.Now()
		got, err := io.ReadAll(r)
		elapsed := time.Since(start)
		if err != nil || ctx.Err() != nil || !bytes.Equal(got, payload) {
			t.Fatalf("ReadAll() len=%d equal=%v err=%v ctxErr=%v, want len=%d", len(got), bytes.Equal(got, payload), err, ctx.Err(), len(payload))
		}
		if n, err := r.Read(make([]byte, 4)); n != 0 || err != io.EOF {
			t.Errorf("Read() after EOF = (%d, %v), want (0, io.EOF)", n, err)
		}
		if err := r.Close(); err != nil {
			t.Fatalf("r.Close() = %v, want nil", err)
		}
		if calls.Load() != 1 || sc.dynamicReadBodyStallTimeout.getValue("b") != before {
			t.Errorf("calls=%d delay=%v, want 1 and unchanged %v", calls.Load(), sc.dynamicReadBodyStallTimeout.getValue("b"), before)
		}
		if elapsed < defaultStreamDrainTimeout || elapsed >= minTimeout*defaultStallTimeoutMultiplier {
			t.Errorf("drain elapsed = %v, want in [%v, %v)", elapsed, defaultStreamDrainTimeout, minTimeout*defaultStallTimeoutMultiplier)
		}
	})

	t.Run("drain_eof_bad_crc", func(t *testing.T) {
		payload := []byte("hello")
		badCRC := crc32.Checksum(payload, crc32cTable) ^ 1
		var drainBufLen int
		hc := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			sent := false
			return &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: int64(len(payload)),
				Header: http.Header{
					"Content-Length": {strconv.Itoa(len(payload))},
					"X-Goog-Hash":    {"crc32c=" + encodeUint32(badCRC)},
				},
				Body: &funcReadCloser{readFn: func(p []byte) (int, error) {
					if !sent {
						sent = true
						return copy(p, payload), nil
					}
					drainBufLen = len(p)
					return 0, io.EOF
				}},
			}, nil
		})}

		client, _ := newStallTestClient(t, hc, "", 500*time.Millisecond)
		r, err := client.Bucket("b").Object("o").NewReader(t.Context())
		if err != nil {
			t.Fatalf("NewReader() err = %v, want nil", err)
		}
		defer r.Close()
		if _, err := io.ReadAll(r); !errors.Is(err, errChecksumMismatch) {
			t.Errorf("io.ReadAll() err = %v, want %v", err, errChecksumMismatch)
		}
		if drainBufLen != 1 {
			t.Errorf("drainEOF read buffer len = %d, want 1", drainBufLen)
		}
		if n, err := r.Read(make([]byte, 4)); n != 0 || !errors.Is(err, errChecksumMismatch) {
			t.Errorf("subsequent Read() = (%d, %v), want (0, %v)", n, err, errChecksumMismatch)
		}
	})

	t.Run("partial_content_range_len_final_error_no_416", func(t *testing.T) {
		var calls atomic.Int32
		var closed bool
		hc := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			calls.Add(1)
			return &http.Response{
				StatusCode:    http.StatusPartialContent,
				ContentLength: -1,
				Header:        http.Header{"Content-Range": {"bytes 2-5/10"}},
				Body: &funcReadCloser{
					readFn:  func(p []byte) (int, error) { return copy(p, "cdef"), io.ErrUnexpectedEOF },
					closeFn: func() error { closed = true; return nil },
				},
			}, nil
		})}

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		client, _ := newStallTestClient(t, hc, "", 500*time.Millisecond)
		r, err := client.Bucket("b").Object("o").Retryer(
			WithMaxAttempts(2),
			WithBackoff(gax.Backoff{Initial: time.Millisecond, Max: time.Millisecond}),
		).NewRangeReader(ctx, 2, 4)
		if err != nil {
			t.Fatalf("NewRangeReader() err = %v, want nil", err)
		}
		defer r.Close()
		got, err := io.ReadAll(r)
		if err != nil || string(got) != "cdef" || !closed || calls.Load() != 1 {
			t.Fatalf("got=(%q, %v) closed=%v calls=%d, want (\"cdef\", nil, true, 1)", got, err, closed, calls.Load())
		}
		if n, err := r.Read(make([]byte, 4)); n != 0 || err != io.EOF {
			t.Errorf("Read() after EOF = (%d, %v), want (0, io.EOF)", n, err)
		}
	})

	t.Run("without_option_leaves_body_unwrapped", func(t *testing.T) {
		rawBody := &fakeReadCloser{data: []byte("ok"), counts: []int{2}, err: io.EOF}
		hc := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: 2,
				Header:        http.Header{"Content-Length": {"2"}},
				Body:          rawBody,
			}, nil
		})}
		client, err := NewClient(t.Context(), option.WithHTTPClient(hc), option.WithoutAuthentication(), WithXMLReads())
		if err != nil {
			t.Fatalf("NewClient() err = %v, want nil", err)
		}
		defer client.Close()
		if got := mustHTTPStorageClient(t, client).dynamicReadBodyStallTimeout; got != nil {
			t.Errorf("dynamicReadBodyStallTimeout = %v, want nil", got)
		}
		r, err := client.Bucket("b").Object("o").NewReader(t.Context())
		if err != nil {
			t.Fatalf("NewReader() err = %v, want nil", err)
		}
		defer r.Close()
		hr := mustHTTPReader(t, r)
		if hr.body != rawBody || hr.hasWantBytes {
			t.Errorf("body=%T hasWantBytes=%v, want rawBody and false", hr.body, hr.hasWantBytes)
		}
	})

	t.Run("with_json_reads_leaves_body_unwrapped", func(t *testing.T) {
		rawBody := &fakeReadCloser{data: []byte("ok"), counts: []int{2}, err: io.EOF}
		hc := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: 2,
				Header:        http.Header{"Content-Length": {"2"}},
				Body:          rawBody,
			}, nil
		})}
		client, err := NewClient(t.Context(),
			option.WithHTTPClient(hc),
			option.WithoutAuthentication(),
			WithJSONReads(),
			experimental.WithReadStallTimeout(&experimental.ReadStallTimeoutConfig{Min: 50 * time.Millisecond}),
		)
		if err != nil {
			t.Fatalf("NewClient() err = %v, want nil", err)
		}
		defer client.Close()
		r, err := client.Bucket("b").Object("o").NewReader(t.Context())
		if err != nil {
			t.Fatalf("NewReader() err = %v, want nil", err)
		}
		defer r.Close()
		hr := mustHTTPReader(t, r)
		if hr.body != rawBody || hr.hasWantBytes {
			t.Errorf("body=%T hasWantBytes=%v, want rawBody and false", hr.body, hr.hasWantBytes)
		}
	})

	t.Run("http2_short_exact_length_read_decays_without_eof_read", func(t *testing.T) {
		payload := bytes.Repeat([]byte("a"), int(defaultStallBlockSize/8)) // 256 KiB >= blockSize/8, < 2 MiB
		var protoMajor atomic.Int32
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			protoMajor.Store(int32(r.ProtoMajor))
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
		}))
		srv.EnableHTTP2 = true
		srv.StartTLS()
		t.Cleanup(srv.Close)

		// Start well above Min so a fast short read reliably decays even under -race.
		t.Setenv(dynamicReadReqInitialTimeoutEnv, "300s")
		client, sc := newStallTestClient(t, srv.Client(), srv.URL, 50*time.Millisecond)
		delay := sc.dynamicReadBodyStallTimeout.getDelay("b")
		before := delay.getValue()

		// Read exact Content-Length with io.ReadFull and Close directly without
		// making a follow-up Read for io.EOF (HTTP/2 returns (n, nil) on the last byte).
		r, err := client.Bucket("b").Object("o").NewReader(t.Context())
		if err != nil {
			t.Fatalf("NewReader() err = %v, want nil", err)
		}
		buf := make([]byte, len(payload))
		if _, err := io.ReadFull(r, buf); err != nil {
			t.Fatalf("io.ReadFull() err = %v, want nil", err)
		}
		if sr, ok := mustHTTPReader(t, r).body.(*stallReader); !ok || sr.eof {
			t.Fatalf("stallReader state before Close() = (ok=%v, eof=%v), want (true, false)", ok, ok && sr.eof)
		}
		if mid := delay.getValue(); mid != before {
			t.Fatalf("delay before Close() = %v, want unchanged %v", mid, before)
		}
		if err := r.Close(); err != nil {
			t.Fatalf("r.Close() err = %v, want nil", err)
		}

		if got := protoMajor.Load(); got != 2 {
			t.Errorf("request ProtoMajor = %d, want 2", got)
		}
		if !bytes.Equal(buf, payload) {
			t.Error("read payload mismatch")
		}
		after := delay.getValue()
		if after >= before {
			t.Errorf("delay after HTTP/2 exact-length ReadFull+Close = %v, want < %v", after, before)
		}
	})

	t.Run("close_without_full_known_length_does_not_decay", func(t *testing.T) {
		minDecay := int(defaultStallBlockSize / 8)
		for _, tc := range []struct {
			name        string
			omitLen     bool
			readLen     int
			payloadSize int
		}{
			{name: "partial_read", readLen: minDecay, payloadSize: minDecay + 64},
			{name: "unknown_length", omitLen: true, readLen: minDecay, payloadSize: minDecay},
		} {
			t.Run(tc.name, func(t *testing.T) {
				payload := bytes.Repeat([]byte("a"), tc.payloadSize)
				hc := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
					hdr := make(http.Header)
					cl := int64(-1)
					if !tc.omitLen {
						cl = int64(len(payload))
						hdr.Set("Content-Length", strconv.Itoa(len(payload)))
					}
					sent := 0
					return &http.Response{
						StatusCode:    http.StatusOK,
						ContentLength: cl,
						Header:        hdr,
						Body: &funcReadCloser{readFn: func(p []byte) (int, error) {
							if sent >= len(payload) {
								return 0, io.EOF
							}
							n := copy(p, payload[sent:])
							sent += n
							return n, nil
						}},
					}, nil
				})}
				t.Setenv(dynamicReadReqInitialTimeoutEnv, "300s")
				client, sc := newStallTestClient(t, hc, "", 50*time.Millisecond)
				delay := sc.dynamicReadBodyStallTimeout.getDelay("b")
				before := delay.getValue()

				r, err := client.Bucket("b").Object("o").NewReader(t.Context())
				if err != nil {
					t.Fatalf("NewReader() err = %v, want nil", err)
				}
				if _, err := io.ReadFull(r, make([]byte, tc.readLen)); err != nil {
					t.Fatalf("io.ReadFull() err = %v, want nil", err)
				}
				if err := r.Close(); err != nil {
					t.Fatalf("r.Close() err = %v, want nil", err)
				}
				if after := delay.getValue(); after != before {
					t.Errorf("delay after %s + Close = %v, want unchanged %v", tc.name, after, before)
				}
			})
		}
	})
}
