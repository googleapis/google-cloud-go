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
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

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
	type step struct {
		status        int
		contentLength int64
		contentRange  string
		body          string
		err           error
	}
	tests := []struct {
		name       string
		offset     int64
		steps      []step
		wantRanges []string
		wantData   string
	}{
		{
			name:   "status_200_reopens_from_seen",
			offset: -100,
			steps: []step{
				{status: http.StatusOK, contentLength: 10, body: readData[:4], err: io.ErrUnexpectedEOF},
				{status: http.StatusPartialContent, contentLength: 6, contentRange: "bytes 4-9/10", body: readData[4:], err: io.EOF},
			},
			wantRanges: []string{"bytes=-100", "bytes=4-"},
			wantData:   readData,
		},
		{
			name:   "status_200_reopens_at_zero_clears_range",
			offset: -100,
			steps: []step{
				{status: http.StatusOK, contentLength: 10, err: io.ErrUnexpectedEOF},
				{status: http.StatusOK, contentLength: 10, body: readData, err: io.EOF},
			},
			wantRanges: []string{"bytes=-100", ""},
			wantData:   readData,
		},
		{
			name:   "status_206_reopens_from_resolved_offset",
			offset: -6,
			steps: []step{
				{status: http.StatusPartialContent, contentLength: 6, contentRange: "bytes 4-9/10", body: readData[4:6], err: io.ErrUnexpectedEOF},
				{status: http.StatusPartialContent, contentLength: 4, contentRange: "bytes 6-9/10", body: readData[6:], err: io.EOF},
			},
			wantRanges: []string{"bytes=-6", "bytes=6-"},
			wantData:   readData[4:],
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			var gotRanges []string
			rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				idx := len(gotRanges)
				gotRanges = append(gotRanges, req.Header.Get("Range"))
				if idx >= len(tc.steps) {
					return nil, fmt.Errorf("unexpected HTTP request #%d (Range=%q)", idx+1, req.Header.Get("Range"))
				}
				s := tc.steps[idx]
				h := make(http.Header)
				if idx == 0 {
					h.Set("X-Goog-Generation", "7")
				}
				if s.contentRange != "" {
					h.Set("Content-Range", s.contentRange)
				}
				var body io.ReadCloser
				if s.body == "" {
					body = io.NopCloser(iotest.ErrReader(s.err))
				} else {
					body = &fakeReadCloser{data: []byte(s.body), counts: []int{len(s.body)}, err: s.err}
				}
				return &http.Response{
					StatusCode:    s.status,
					ContentLength: s.contentLength,
					Header:        h,
					Body:          body,
				}, nil
			})

			client, err := NewClient(ctx, option.WithHTTPClient(&http.Client{Transport: rt, CheckRedirect: TestCheckRedirectFn}), option.WithoutAuthentication(), WithXMLReads())
			if err != nil {
				t.Fatalf("NewClient() = %v, want nil", err)
			}
			defer client.Close()

			r, err := client.Bucket("b").Object("o").NewRangeReader(ctx, tc.offset, -1)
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
			if diff := cmp.Diff(tc.wantRanges, gotRanges); diff != "" {
				t.Errorf("Range headers mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestHTTPReaderRetryState(t *testing.T) {
	t.Parallel()
	fastBackoff := &gax.Backoff{Initial: time.Nanosecond, Max: time.Nanosecond}

	t.Run("retry_never_caches_error", func(t *testing.T) {
		body := &closeTrackingReadCloser{Reader: iotest.ErrReader(errReadStallTimeout)}
		reopenCalls := 0
		r := &httpReader{
			body: body,
			reopen: func(int64) (*http.Response, error) {
				reopenCalls++
				return nil, nil
			},
			retryState: newReaderRetryState("b", "o", &retryConfig{policy: RetryNever}, true),
			ctx:        t.Context(),
		}

		buf := make([]byte, 8)
		for i := range 2 {
			n, err := r.Read(buf)
			if n != 0 || !errors.Is(err, errReadStallTimeout) {
				t.Errorf("Read #%d = (%d, %v), want (0, %v)", i+1, n, err, errReadStallTimeout)
			}
		}
		if body.reads != 1 {
			t.Errorf("body reads = %d, want 1", body.reads)
		}
		if !body.closed {
			t.Errorf("body closed = false, want true")
		}
		if reopenCalls != 0 {
			t.Errorf("reopen calls = %d, want 0", reopenCalls)
		}
	})

	t.Run("partial_read_returns_bytes_and_caches_error", func(t *testing.T) {
		body := &closeTrackingReadCloser{
			Reader: &fakeReadCloser{data: []byte(readData[:4]), counts: []int{4}, err: errReadStallTimeout},
		}
		reopenCalls := 0
		r := &httpReader{
			body: body,
			reopen: func(int64) (*http.Response, error) {
				reopenCalls++
				return nil, nil
			},
			retryState: newReaderRetryState("b", "o", &retryConfig{policy: RetryNever}, true),
			ctx:        t.Context(),
		}

		buf := make([]byte, 8)
		n, err := r.Read(buf)
		if n != 4 || string(buf[:n]) != readData[:4] || !errors.Is(err, errReadStallTimeout) {
			t.Errorf("first Read() = (%d %q, %v), want (4 %q, %v)", n, buf[:n], err, readData[:4], errReadStallTimeout)
		}
		if n2, err2 := r.Read(buf); n2 != 0 || err2 != err {
			t.Errorf("second Read() = (%d, %v), want (0, %v)", n2, err2, err)
		}
		if body.reads != 1 {
			t.Errorf("body reads = %d, want 1", body.reads)
		}
		if reopenCalls != 0 {
			t.Errorf("reopen calls = %d, want 0", reopenCalls)
		}
	})

	t.Run("successful_reopen_forwards_seen_and_reads_remainder", func(t *testing.T) {
		ctx := t.Context()
		st := newReaderRetryState("b", "o", &retryConfig{
			policy:      RetryAlways,
			maxAttempts: intPointer(2),
			backoff:     fastBackoff,
		}, true)
		// Spend attempt 1->2 at seen=0 so reopen only succeeds if seen=4 resets the budget.
		if err := st.prepareMidStreamReopen(ctx, 0, errReadStallTimeout); err != nil {
			t.Fatalf("prepareMidStreamReopen(seen=0) = %v, want nil", err)
		}

		var gotSeen int64
		r := &httpReader{
			body: &fakeReadCloser{data: []byte(readData[:4]), counts: []int{4}, err: errReadStallTimeout},
			reopen: func(seen int64) (*http.Response, error) {
				gotSeen = seen
				return &http.Response{Body: bodyReader(readData[4:])}, nil
			},
			retryState: st,
			ctx:        ctx,
		}

		got, err := io.ReadAll(r)
		if err != nil {
			t.Fatalf("io.ReadAll(r) = %v, want nil", err)
		}
		if string(got) != readData {
			t.Errorf("io.ReadAll(r) = %q, want %q", got, readData)
		}
		if gotSeen != 4 {
			t.Errorf("reopen seen = %d, want 4", gotSeen)
		}
		if st.lastProgressSeen != 4 {
			t.Errorf("st.lastProgressSeen = %d, want 4", st.lastProgressSeen)
		}
		if r.err != nil {
			t.Errorf("r.err = %v, want nil", r.err)
		}
	})

	t.Run("max_attempts_spans_reopen_503_and_caches_error", func(t *testing.T) {
		ctx := t.Context()
		params := &newRangeReaderParams{bucket: "b", object: "o", length: -1, gen: 1}
		s := &settings{
			idempotent: true,
			retry:      &retryConfig{policy: RetryAlways, maxAttempts: intPointer(3), backoff: fastBackoff},
		}
		st := newReaderRetryState("b", "o", s.retry, s.idempotent)

		var gotTokens [][]string
		reopen := readerReopen(make(http.Header), params, s, st,
			func(ctx context.Context) (*http.Response, error) {
				gotTokens = append(gotTokens, xGoogTokens(t, ctx))
				if len(gotTokens) == 1 {
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(iotest.ErrReader(errReadStallTimeout)),
					}, nil
				}
				return &http.Response{
					StatusCode: http.StatusServiceUnavailable,
					Body:       bodyReader("unavailable"),
				}, nil
			},
			func() error { return nil },
			func() {},
		)

		res, err := reopen(ctx, 0)
		if err != nil {
			t.Fatalf("initial reopen(0) = %v, want nil", err)
		}
		r, err := parseReadResponse(ctx, res, params, st, func(seen int64) (*http.Response, error) {
			return reopen(ctx, seen)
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
		if firstErr == nil || !strings.Contains(firstErr.Error(), "retry failed after 3 attempts") {
			t.Errorf("first Read() err = %v, want retry failed after 3 attempts", firstErr)
		}

		if n, secondErr := r.Read(buf); n != 0 || secondErr != firstErr {
			t.Errorf("second Read() = (%d, %v), want (0, %v)", n, secondErr, firstErr)
		}
		assertXGoogTokens(t, gotTokens, st.invocationID, 1, 2, 3)
	})
}

type closeTrackingReadCloser struct {
	io.Reader
	reads  int
	closed bool
}

func (c *closeTrackingReadCloser) Read(p []byte) (int, error) {
	c.reads++
	return c.Reader.Read(p)
}

func (c *closeTrackingReadCloser) Close() error {
	c.closed = true
	return nil
}

func TestHTTPReaderDecompressiveTranscodingCopyError(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		bodyErr     error
		maxAttempts int
		failCalls   int
		wantCalls   int
		wantErr     error
		wantData    string
	}{
		{
			name:        "retries_until_success",
			bodyErr:     io.ErrUnexpectedEOF,
			maxAttempts: 2,
			failCalls:   1,
			wantCalls:   2,
			wantData:    readData[4:],
		},
		{
			name:        "returns_error_when_exhausted",
			bodyErr:     io.ErrUnexpectedEOF,
			maxAttempts: 1,
			failCalls:   1,
			wantCalls:   1,
			wantErr:     io.ErrUnexpectedEOF,
		},
		{
			name:        "bare_eof_retries_and_maps_to_unexpected_eof",
			bodyErr:     io.EOF,
			maxAttempts: 2,
			failCalls:   2,
			wantCalls:   2,
			wantErr:     io.ErrUnexpectedEOF,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			params := &newRangeReaderParams{bucket: "b", object: "o", length: -1, gen: 1}
			s := &settings{
				idempotent: true,
				retry: &retryConfig{
					policy:      RetryAlways,
					maxAttempts: intPointer(tc.maxAttempts),
					backoff:     &gax.Backoff{Initial: time.Nanosecond, Max: time.Nanosecond},
				},
			}
			var (
				calls        int
				failedBodies []*closeTrackingReadCloser
			)
			reopen := readerReopen(make(http.Header), params, s, nil,
				func(context.Context) (*http.Response, error) {
					calls++
					var body io.ReadCloser
					if calls <= tc.failCalls {
						tb := &closeTrackingReadCloser{
							Reader: io.MultiReader(strings.NewReader(readData[:2]), iotest.ErrReader(tc.bodyErr)),
						}
						failedBodies = append(failedBodies, tb)
						body = tb
					} else {
						body = bodyReader(readData)
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"X-Goog-Stored-Content-Encoding": {"gzip"}},
						Body:       body,
					}, nil
				},
				func() error { return nil },
				func() {},
			)

			res, err := reopen(ctx, 4)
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
				if readErr != nil {
					t.Fatalf("io.ReadAll(res.Body) err = %v, want nil", readErr)
				}
				if string(got) != tc.wantData {
					t.Errorf("io.ReadAll(res.Body) = %q, want %q", got, tc.wantData)
				}
			}
			if calls != tc.wantCalls {
				t.Errorf("download calls = %d, want %d", calls, tc.wantCalls)
			}
			for i, tb := range failedBodies {
				if !tb.closed {
					t.Errorf("failed response body #%d closed = false, want true", i+1)
				}
			}
		})
	}
}
