// Copyright 2018 Google LLC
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
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/go-cmp/cmp"
	"google.golang.org/api/option"
)

const readData = "0123456789"

func TestRangeReader(t *testing.T) {
	ctx := context.Background()
	hc, close := newTestServer(handleRangeRead)
	defer close()

	multiReaderTest(ctx, t, func(t *testing.T, c *Client) {
		obj := c.Bucket("b").Object("o")
		for _, test := range []struct {
			offset, length int64
			want           string
		}{
			{0, -1, readData},
			{0, 10, readData},
			{0, 5, readData[:5]},
			{1, 3, readData[1:4]},
			{6, -1, readData[6:]},
			{4, 20, readData[4:]},
			{-20, -1, readData},
			{-6, -1, readData[4:]},
		} {
			r, err := obj.NewRangeReader(ctx, test.offset, test.length)
			if err != nil {
				t.Errorf("%d/%d: %v", test.offset, test.length, err)
				continue
			}
			gotb, err := io.ReadAll(r)
			if err != nil {
				t.Errorf("%d/%d: %v", test.offset, test.length, err)
				continue
			}
			if got := string(gotb); got != test.want {
				t.Errorf("%d/%d: got %q, want %q", test.offset, test.length, got, test.want)
			}
		}
	}, option.WithHTTPClient(hc))
}

func handleRangeRead(w http.ResponseWriter, r *http.Request) {
	rh := strings.TrimSpace(r.Header.Get("Range"))
	data := readData
	var from, to int
	if rh == "" {
		from = 0
		to = len(data)
	} else {
		// assume "bytes=N-", "bytes=-N" or "bytes=N-M"
		var err error
		i := strings.IndexRune(rh, '=')
		j := strings.IndexRune(rh, '-')
		hasPositiveStartOffset := i+1 != j
		if hasPositiveStartOffset { // The case of "bytes=N-"
			from, err = strconv.Atoi(rh[i+1 : j])
		} else { // The case of "bytes=-N"
			from, err = strconv.Atoi(rh[i+1:])
			from += len(data)
			if from < 0 {
				from = 0
			}
		}
		if err != nil {
			w.WriteHeader(500)
			return
		}
		to = len(data)
		if hasPositiveStartOffset && j+1 < len(rh) { // The case of "bytes=N-M"
			to, err = strconv.Atoi(rh[j+1:])
			if err != nil {
				w.WriteHeader(500)
				return
			}
			to++ // Range header is inclusive, Go slice is exclusive
		}
		if from >= len(data) && to != from {
			w.WriteHeader(416)
			return
		}
		if from > len(data) {
			from = len(data)
		}
		if to > len(data) {
			to = len(data)
		}
	}
	data = data[from:to]
	if data != readData {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, to-1, len(readData)))
		w.WriteHeader(http.StatusPartialContent)
	}
	if _, err := w.Write([]byte(data)); err != nil {
		panic(err)
	}
}

type http2Error string

func (h http2Error) Error() string {
	return string(h)
}

// TestRangeReaderRetry tests Reader resumption logic. It ensures that offset
// and seen bytes are handled correctly so that data is not corrupted.
// This tests only works for the HTTP Reader.
// TODO: Design a similar test for gRPC.
func TestRangeReaderRetry(t *testing.T) {
	internalErr := http2Error("blah blah INTERNAL_ERROR")
	goawayErr := http2Error("http2: server sent GOAWAY and closed the connection; LastStreamID=15, ErrCode=NO_ERROR, debug=\"load_shed\"")
	readBytes := []byte(readData)
	hc, close := newTestServer(handleRangeRead)
	defer close()
	ctx := context.Background()

	multiReaderTest(ctx, t, func(t *testing.T, c *Client) {
		obj := c.Bucket("b").Object("o")
		for i, test := range []struct {
			offset, length int64
			bodies         []fakeReadCloser
			want           string
		}{
			{
				offset: 0,
				length: -1,
				bodies: []fakeReadCloser{
					{data: readBytes, counts: []int{10}, err: io.EOF},
				},
				want: readData,
			},
			{
				offset: 0,
				length: -1,
				bodies: []fakeReadCloser{
					{data: readBytes, counts: []int{3}, err: internalErr},
					{data: readBytes[3:], counts: []int{5, 2}, err: io.EOF},
				},
				want: readData,
			},
			{
				offset: 0,
				length: -1,
				bodies: []fakeReadCloser{
					{data: readBytes, counts: []int{5}, err: internalErr},
					{data: readBytes[5:], counts: []int{1, 3}, err: goawayErr},
					{data: readBytes[9:], counts: []int{1}, err: io.EOF},
				},
				want: readData,
			},
			{
				offset: 0,
				length: 5,
				bodies: []fakeReadCloser{
					{data: readBytes, counts: []int{3}, err: internalErr},
					{data: readBytes[3:], counts: []int{2}, err: io.EOF},
				},
				want: readData[:5],
			},
			{
				offset: 0,
				length: 5,
				bodies: []fakeReadCloser{
					{data: readBytes, counts: []int{3}, err: goawayErr},
					{data: readBytes[3:], counts: []int{2}, err: io.EOF},
				},
				want: readData[:5],
			},
			{
				offset: 1,
				length: 5,
				bodies: []fakeReadCloser{
					{data: readBytes, counts: []int{3}, err: internalErr},
					{data: readBytes[3:], counts: []int{2}, err: io.EOF},
				},
				want: readData[:5],
			},
			{
				offset: 1,
				length: 3,
				bodies: []fakeReadCloser{
					{data: readBytes[1:], counts: []int{1}, err: internalErr},
					{data: readBytes[2:], counts: []int{2}, err: io.EOF},
				},
				want: readData[1:4],
			},
			{
				offset: 4,
				length: -1,
				bodies: []fakeReadCloser{
					{data: readBytes[4:], counts: []int{1}, err: internalErr},
					{data: readBytes[5:], counts: []int{4}, err: internalErr},
					{data: readBytes[9:], counts: []int{1}, err: io.EOF},
				},
				want: readData[4:],
			},
			{
				offset: -4,
				length: -1,
				bodies: []fakeReadCloser{
					{data: readBytes[6:], counts: []int{1}, err: internalErr},
					{data: readBytes[7:], counts: []int{3}, err: io.EOF},
				},
				want: readData[6:],
			},
		} {
			r, err := obj.NewRangeReader(ctx, test.offset, test.length)
			if err != nil {
				t.Errorf("#%d: %v", i, err)
				continue
			}
			b := 0
			r.reader = &httpReader{
				body: &test.bodies[0],
				reopen: func(int64, error) (*http.Response, error) {
					b++
					return &http.Response{Body: &test.bodies[b]}, nil
				},
			}
			buf := make([]byte, len(readData)/2)
			var gotb []byte
			for {
				n, err := r.Read(buf)
				gotb = append(gotb, buf[:n]...)
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatalf("#%d: %v", i, err)
				}
			}
			if err != nil {
				t.Errorf("#%d: %v", i, err)
				continue
			}
			if got := string(gotb); got != test.want {
				t.Errorf("#%d: got %q, want %q", i, got, test.want)
			}
			if r.Attrs.Size != int64(len(readData)) {
				t.Errorf("#%d: got Attrs.Size=%d, want %d", i, r.Attrs.Size, len(readData))
			}
			wantOffset := test.offset
			if wantOffset < 0 {
				wantOffset += int64(len(readData))
				if wantOffset < 0 {
					wantOffset = 0
				}
			}
			if got := r.Attrs.StartOffset; got != wantOffset {
				t.Errorf("#%d: got Attrs.Offset=%d, want %d", i, got, wantOffset)
			}
		}
		r, err := obj.NewRangeReader(ctx, -100, 10)
		if err == nil {
			t.Fatal("Expected a non-nil error with negative offset and positive length")
		} else if want := "storage: invalid offset"; !strings.HasPrefix(err.Error(), want) {
			t.Errorf("Error mismatch\nGot:  %q\nWant prefix: %q\n", err.Error(), want)
		}
		if r != nil {
			t.Errorf("Expected nil reader")
		}
	}, option.WithHTTPClient(hc))
}

type fakeReadCloser struct {
	data   []byte
	counts []int // how much of data to deliver on each read
	err    error // error to return with last count

	d      int // current position in data
	c      int // current position in counts
	reads  int // number of Read calls
	closes int // number of Close calls
	handle *ReadHandle
}

func (f *fakeReadCloser) ReadHandle() ReadHandle {
	if f.handle == nil {
		f.handle = &ReadHandle{}
	}
	return *f.handle
}

func (f *fakeReadCloser) Close() error {
	f.closes++
	return nil
}

func (f *fakeReadCloser) Read(buf []byte) (int, error) {
	f.reads++
	i := f.c
	n := 0
	if i < len(f.counts) {
		n = f.counts[i]
	}
	var err error
	if i >= len(f.counts)-1 {
		err = f.err
	}
	copy(buf, f.data[f.d:f.d+n])
	if len(buf) < n {
		n = len(buf)
		f.counts[i] -= n
		err = nil
	} else {
		f.c++
	}
	f.d += n
	return n, err
}

func TestFakeReadCloser(t *testing.T) {
	e := errors.New("")
	f := &fakeReadCloser{
		data:   []byte(readData),
		counts: []int{1, 2, 3},
		err:    e,
	}
	wants := []string{"0", "12", "345"}
	buf := make([]byte, 10)
	for i := 0; i < 3; i++ {
		n, err := f.Read(buf)
		if got, want := n, f.counts[i]; got != want {
			t.Fatalf("i=%d: got %d, want %d", i, got, want)
		}
		var wantErr error
		if i == 2 {
			wantErr = e
		}
		if err != wantErr {
			t.Fatalf("i=%d: got error %v, want %v", i, err, wantErr)
		}
		if got, want := string(buf[:n]), wants[i]; got != want {
			t.Fatalf("i=%d: got %q, want %q", i, got, want)
		}
		han := f.ReadHandle()
		if len(han) != 0 {
			t.Fatalf("i=%d: got len(ReadHandle) %d, want %d", i, len(han), 0)
		}
	}
}

func TestContentEncodingGzipWithReader(t *testing.T) {
	bucketName := "my-bucket"
	objectName := "gzip-test"
	getAttrsURL := fmt.Sprintf("/b/%s/o/%s?alt=json&prettyPrint=false&projection=full", bucketName, objectName)
	downloadObjectXMLurl := fmt.Sprintf("/%s/%s", bucketName, objectName)
	downloadObjectJSONurl := fmt.Sprintf("/b/%s/o/%s?alt=media&prettyPrint=false&projection=full", bucketName, objectName)

	original := bytes.Repeat([]byte("a"), 4<<10)
	mockGCS := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.String() {
		case getAttrsURL:
			fmt.Fprintf(w, `{
                            "bucket": "bucket", "name": "name", "contentEncoding": "gzip",
                            "contentLength": 43,
                            "contentType": "text/plain","timeCreated": "2020-04-10T16:08:58-07:00",
                            "updated": "2020-04-14T16:08:58-07:00"
                        }`)
			return
		case downloadObjectXMLurl, downloadObjectJSONurl:
			// Serve back the file.
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("Etag", `"c50e3e41c9bc9df34e84c94ce073f928"`)
			w.Header().Set("X-Goog-Generation", "1587012235914578")
			w.Header().Set("X-Goog-MetaGeneration", "2")
			w.Header().Set("X-Goog-Meta-custom-metadata-key", "custom-metadata-value")
			w.Header().Set("X-Goog-Stored-Content-Encoding", "gzip")
			w.Header().Set("vary", "Accept-Encoding")
			w.Header().Set("x-goog-stored-content-length", "43")
			w.Header().Set("x-goog-hash", "crc32c=pYIWwQ==")
			w.Header().Set("x-goog-hash", "md5=xQ4+Qcm8nfNOhMlM4HP5KA==")
			w.Header().Set("x-goog-storage-class", "STANDARD")
			gz := gzip.NewWriter(w)
			gz.Write(original)
			gz.Close()
		default:
			fmt.Fprintf(w, "unrecognized URL %s", r.URL)
		}
	}))
	mockGCS.EnableHTTP2 = true
	mockGCS.StartTLS()
	defer mockGCS.Close()

	ctx := context.Background()
	hc := mockGCS.Client()
	ux, _ := url.Parse(mockGCS.URL)
	hc.Transport.(*http.Transport).TLSClientConfig.InsecureSkipVerify = true
	wrt := &alwaysToTargetURLRoundTripper{
		destURL: ux,
		hc:      hc,
	}

	whc := &http.Client{Transport: wrt, CheckRedirect: TestCheckRedirectFn}

	// 2. Different flavours of the read should all return the body.
	readerCreators := []struct {
		name   string
		create func(ctx context.Context, obj *ObjectHandle) (*Reader, error)
	}{
		{
			"NewReader", func(cxt context.Context, obj *ObjectHandle) (*Reader, error) {
				return obj.NewReader(ctx)
			},
		},
		{
			"NewRangeReader(0, -1)",
			func(ctx context.Context, obj *ObjectHandle) (*Reader, error) {
				return obj.NewRangeReader(ctx, 0, -1)
			},
		},
		{
			"NewRangeReader(1kB, 2kB)",
			func(ctx context.Context, obj *ObjectHandle) (*Reader, error) {
				return obj.NewRangeReader(ctx, 1<<10, 2<<10)
			},
		},
		{
			"NewRangeReader(2kB, -1)",
			func(ctx context.Context, obj *ObjectHandle) (*Reader, error) {
				return obj.NewRangeReader(ctx, 2<<10, -1)
			},
		},
		{
			"NewRangeReader(2kB, 3kB)",
			func(ctx context.Context, obj *ObjectHandle) (*Reader, error) {
				return obj.NewRangeReader(ctx, 2<<10, 3<<10)
			},
		},
	}

	multiReaderTest(ctx, t, func(t *testing.T, c *Client) {
		for _, tt := range readerCreators {
			t.Run(tt.name, func(t *testing.T) {
				obj := c.Bucket(bucketName).Object(objectName)
				_, err := obj.Attrs(ctx)
				if err != nil {
					t.Fatal(err)
				}
				rd, err := tt.create(ctx, obj)
				if err != nil {
					t.Fatal(err)
				}
				defer rd.Close()

				got, err := io.ReadAll(rd)
				if err != nil {
					t.Fatal(err)
				}
				if g, w := got, original; !bytes.Equal(g, w) {
					t.Fatalf("Response mismatch\nGot:\n%q\n\nWant:\n%q", g, w)
				}
			})
		}
	}, option.WithEndpoint(mockGCS.URL), option.WithoutAuthentication(), option.WithHTTPClient(whc))
}

func TestMetadataParsingWithReader(t *testing.T) {
	bucketName := "my-bucket"
	objectName := "test"
	downloadObjectXMLurl := fmt.Sprintf("/%s/%s", bucketName, objectName)
	downloadObjectJSONurl := fmt.Sprintf("/b/%s/o/%s?alt=media&prettyPrint=false&projection=full", bucketName, objectName)

	original := bytes.Repeat([]byte("a"), 4)
	mockGCS := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.String() {
		case downloadObjectXMLurl, downloadObjectJSONurl:
			// Serve back the file.
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("Etag", `"c50e3e41c9bc9df34e84c94ce073f928"`)
			w.Header().Set("X-Goog-Generation", "1587012235914578")
			w.Header().Set("X-Goog-MetaGeneration", "2")
			w.Header().Set("X-Goog-Meta-custom-metadata-key", "custom-metadata-value")
			w.Header().Set("vary", "Accept-Encoding")
			w.Header().Set("x-goog-stored-content-length", "4")
			w.Header().Set("x-goog-hash", "crc32c=pYIWwQ==")
			w.Header().Set("x-goog-hash", "md5=xQ4+Qcm8nfNOhMlM4HP5KA==")
			w.Header().Set("x-goog-storage-class", "STANDARD")
			w.Write(original)
		default:
			fmt.Fprintf(w, "unrecognized URL %s", r.URL)
		}
	}))
	mockGCS.EnableHTTP2 = true
	mockGCS.StartTLS()
	defer mockGCS.Close()

	ctx := context.Background()
	hc := mockGCS.Client()
	ux, _ := url.Parse(mockGCS.URL)
	hc.Transport.(*http.Transport).TLSClientConfig.InsecureSkipVerify = true
	wrt := &alwaysToTargetURLRoundTripper{
		destURL: ux,
		hc:      hc,
	}

	whc := &http.Client{Transport: wrt, CheckRedirect: TestCheckRedirectFn}

	multiReaderTest(ctx, t, func(t *testing.T, c *Client) {
		obj := c.Bucket(bucketName).Object(objectName)
		rd, err := obj.NewReader(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer rd.Close()

		expectedMetadata := map[string]string{
			"Custom-Metadata-Key": "custom-metadata-value",
		}
		if diff := cmp.Diff(rd.Metadata(), expectedMetadata); diff != "" {
			t.Fatalf("metadata mismatch diff got vs want: %v", diff)
		}
		if got, want := rd.Attrs.Etag, `"c50e3e41c9bc9df34e84c94ce073f928"`; got != want {
			t.Errorf("Attrs.Etag = %q, want %q", got, want)
		}
		if got, want := rd.Attrs.StorageClass, "STANDARD"; got != want {
			t.Errorf("Attrs.StorageClass = %q, want %q", got, want)
		}

		got, err := io.ReadAll(rd)
		if err != nil {
			t.Fatal(err)
		}
		if g, w := got, original; !bytes.Equal(g, w) {
			t.Fatalf("Response mismatch\nGot:\n%q\n\nWant:\n%q", g, w)
		}
	}, option.WithEndpoint(mockGCS.URL), option.WithoutAuthentication(), option.WithHTTPClient(whc))
}

// alwaysToTargetURLRoundTripper ensures that every single request
// is routed to a target destination. Some requests within the storage
// client by-pass using the provided HTTP client, hence this enforcemenet.
type alwaysToTargetURLRoundTripper struct {
	destURL *url.URL
	hc      *http.Client
}

func (adrt *alwaysToTargetURLRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	req.URL.Host = adrt.destURL.Host
	// Cloud Storage has full control over the response headers for their
	// HTTP server but unfortunately we don't, so we have to prune
	// the Range header to mimick GCS ignoring Range header:
	// https://cloud.google.com/storage/docs/transcoding#range
	delete(req.Header, "Range")
	return adrt.hc.Do(req)
}

// multiTransportTest initializes fresh clients for each transport, then runs
// given testing function using each transport-specific client, supplying the
// test function with the sub-test instance, the context it was given, the name
// of an existing bucket to use, a bucket name to use for bucket creation, and
// the client to use.
func multiReaderTest(ctx context.Context, t *testing.T, test func(*testing.T, *Client), opts ...option.ClientOption) {
	jsonOpts := append(opts, WithJSONReads())
	xmlOpts := append(opts, WithXMLReads())
	jsonClient, err := NewClient(ctx, jsonOpts...)
	if err != nil {
		t.Fatal(err)
	}
	xmlClient, err := NewClient(ctx, xmlOpts...)
	if err != nil {
		t.Fatal(err)
	}

	clients := map[string]*Client{
		"xmlReads":  xmlClient,
		"jsonReads": jsonClient,
	}

	for transport, client := range clients {
		t.Run(transport, func(t *testing.T) {
			defer client.Close()

			test(t, client)
		})
	}
}

type mockReadCloserExtraBytes struct {
	content []byte
	pos     int
}

func (m *mockReadCloserExtraBytes) Read(p []byte) (n int, err error) {
	if m.pos >= len(m.content) {
		return 0, io.EOF
	}
	n = copy(p, m.content[m.pos:])
	m.pos += n
	return n, nil
}

func (m *mockReadCloserExtraBytes) Close() error {
	return nil
}

func TestReaderExtraBytesLogging(t *testing.T) {
	var logOutput bytes.Buffer
	old := log.Writer()
	log.SetOutput(&logOutput)
	defer log.SetOutput(old)

	m := &mockReadCloserExtraBytes{content: []byte("hello world!")} // 12 bytes

	r := &Reader{
		reader: m,
		remain: 5, // We pretend we only requested 5 bytes.
		bucket: "my-bucket",
		object: "my-object",
	}

	buf := make([]byte, 100)
	n, err := r.Read(buf)
	if err != nil && err != io.EOF {
		t.Fatalf("unexpected error: %v", err)
	}

	if n != 12 {
		t.Fatalf("expected 12 bytes read, got %d", n)
	}

	// Logging should not have occurred yet during reads.
	if logOutput.Len() > 0 {
		t.Errorf("expected no logging during reads, but got: %q", logOutput.String())
	}

	// Remain() should be 0 because we have fully read our requested range (and more).
	if rem := r.Remain(); rem != 0 {
		t.Errorf("expected Remain() to be 0, got %d", rem)
	}

	// Close should trigger the log.
	if err := r.Close(); err != nil {
		t.Fatalf("unexpected error on Close(): %v", err)
	}

	logStr := logOutput.String()
	expectedLog := fmt.Sprintf("storage: received 7 more bytes than requested from GCS for bucket %q, object %q", r.bucket, r.object)
	if !strings.Contains(logStr, expectedLog) {
		t.Errorf("expected log output to contain %q, but got %q", expectedLog, logStr)
	}
}

func TestReaderWriteToExtraBytesLogging(t *testing.T) {
	var logOutput bytes.Buffer
	old := log.Writer()
	log.SetOutput(&logOutput)
	defer log.SetOutput(old)

	m := &mockReadCloserExtraBytes{content: []byte("hello world!")} // 12 bytes

	r := &Reader{
		reader: m,
		remain: 5, // We pretend we only requested 5 bytes.
		bucket: "my-bucket",
		object: "my-object",
	}

	var dst bytes.Buffer
	n, err := r.WriteTo(&dst)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if n != 12 {
		t.Fatalf("expected 12 bytes copied, got %d", n)
	}

	// Logging should not have occurred yet during writes.
	if logOutput.Len() > 0 {
		t.Errorf("expected no logging during WriteTo, but got: %q", logOutput.String())
	}

	// Remain() should be 0 because we have fully read our requested range (and more).
	if rem := r.Remain(); rem != 0 {
		t.Errorf("expected Remain() to be 0, got %d", rem)
	}

	// Close should trigger the log.
	if err := r.Close(); err != nil {
		t.Fatalf("unexpected error on Close(): %v", err)
	}

	logStr := logOutput.String()
	expectedLog := fmt.Sprintf("storage: received 7 more bytes than requested from GCS for bucket %q, object %q", r.bucket, r.object)
	if !strings.Contains(logStr, expectedLog) {
		t.Errorf("expected log output to contain %q, but got %q", expectedLog, logStr)
	}
}

func TestHTTPReaderDisableChecksum(t *testing.T) {
	bucketName := "my-bucket"
	objectName := "test"
	downloadObjectXMLurl := fmt.Sprintf("/%s/%s", bucketName, objectName)
	downloadObjectJSONurl := fmt.Sprintf("/b/%s/o/%s?alt=media&prettyPrint=false&projection=full", bucketName, objectName)

	original := []byte("hello world")
	// GCS server mock
	mockGCS := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.String() {
		case downloadObjectXMLurl, downloadObjectJSONurl:
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("Etag", `"c50e3e41c9bc9df34e84c94ce073f928"`)
			w.Header().Set("X-Goog-Generation", "1587012235914578")
			w.Header().Set("X-Goog-MetaGeneration", "2")
			w.Header().Set("vary", "Accept-Encoding")
			w.Header().Set("x-goog-stored-content-length", strconv.Itoa(len(original)))
			// Wrong CRC32c checksum here.
			w.Header().Set("x-goog-hash", "crc32c=badcrc==")
			w.Header().Set("x-goog-storage-class", "STANDARD")
			w.Write(original)
		default:
			fmt.Fprintf(w, "unrecognized URL %s", r.URL)
		}
	}))
	mockGCS.EnableHTTP2 = true
	mockGCS.StartTLS()
	defer mockGCS.Close()

	ctx := context.Background()
	hc := mockGCS.Client()
	ux, _ := url.Parse(mockGCS.URL)
	hc.Transport.(*http.Transport).TLSClientConfig.InsecureSkipVerify = true
	wrt := &alwaysToTargetURLRoundTripper{
		destURL: ux,
		hc:      hc,
	}
	whc := &http.Client{Transport: wrt, CheckRedirect: TestCheckRedirectFn}

	multiReaderTest(ctx, t, func(t *testing.T, c *Client) {
		obj := c.Bucket(bucketName).Object(objectName)

		// 1. Without disabling checksum, it should fail with a CRC error.
		rd, err := obj.NewReader(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer rd.Close()
		_, err = io.ReadAll(rd)
		if err == nil {
			t.Fatal("expected CRC error, got nil")
		}
		if !strings.Contains(err.Error(), "storage: checksum mismatch: bad CRC on read") {
			t.Fatalf("expected bad CRC error, got: %v", err)
		}

		// 2. With disabling checksum, it should succeed.
		rd2, err := obj.NewReader(ctx, WithDisableReaderChecksum())
		if err != nil {
			t.Fatal(err)
		}
		defer rd2.Close()
		got, err := io.ReadAll(rd2)
		if err != nil {
			t.Fatalf("expected no error with checksum disabled, got: %v", err)
		}
		if !bytes.Equal(got, original) {
			t.Fatalf("content mismatch: got %q, want %q", got, original)
		}
	}, option.WithEndpoint(mockGCS.URL), option.WithoutAuthentication(), option.WithHTTPClient(whc))
}

func TestHTTPReaderMidStreamRetryCRC(t *testing.T) {
	ctx := context.Background()
	hc, close := newTestServer(handleRangeRead)
	defer close()

	originalData := []byte("0123456789")
	wantCRC := crc32.Checksum(originalData, crc32cTable)

	internalErr := http2Error("blah blah INTERNAL_ERROR")

	multiReaderTest(ctx, t, func(t *testing.T, c *Client) {
		obj := c.Bucket("b").Object("o")
		r, err := obj.NewRangeReader(ctx, 0, -1)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()

		// Mock the HTTP reader to simulate a mid-stream retry.
		// The first body yields 5 bytes and then returns a retryable error in the same call.
		// The second body yields the remaining 5 bytes and EOF.
		firstBody := fakeReadCloser{
			data:   originalData,
			counts: []int{5},
			err:    internalErr,
		}
		secondBody := fakeReadCloser{
			data:   originalData[5:],
			counts: []int{5},
			err:    io.EOF,
		}

		b := 0
		r.checkCRC = true
		r.reader = &httpReader{
			body:     &firstBody,
			checkCRC: true,
			wantCRC:  wantCRC,
			reopen: func(seen int64, _ error) (*http.Response, error) {
				if seen != 5 {
					t.Errorf("expected seen offset 5, got %d", seen)
				}
				b++
				return &http.Response{Body: &secondBody}, nil
			},
		}

		// Read all data. Since the buffer size we pass to Read is larger than the data,
		// the first read will attempt to read the entire data, retrieve 5 bytes and error,
		// and then trigger reopen.
		buf := make([]byte, 1024)
		var gotb []byte
		for {
			n, err := r.Read(buf)
			gotb = append(gotb, buf[:n]...)
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatalf("expected no read error, got: %v", err)
			}
		}

		if got := string(gotb); got != string(originalData) {
			t.Errorf("got data %q, want %q", got, originalData)
		}
	}, option.WithHTTPClient(hc))
}

func TestMRDRunCallbackNilGuard(t *testing.T) {
	m := &multiRangeDownloaderManager{}
	// Calling runCallback with a nil callback should safely return without panicking.
	m.runCallback(0, 100, nil, nil)
	m.callbacks.wait()
}

// TestCallbackTrackerConcurrentAddWait stresses add() from zero concurrently
// with wait(), the pattern sync.WaitGroup forbids. Run with -race.
func TestCallbackTrackerConcurrentAddWait(t *testing.T) {
	const (
		adders       = 8
		addsPerAdder = 500
		waiters      = 4
	)
	var tr callbackTracker

	var finished atomic.Int64
	var addersWg sync.WaitGroup
	for i := 0; i < adders; i++ {
		addersWg.Add(1)
		go func() {
			defer addersWg.Done()
			for j := 0; j < addsPerAdder; j++ {
				tr.add()
				go func() {
					defer tr.done()
					finished.Add(1)
				}()
			}
		}()
	}

	stop := make(chan struct{})
	var waitersWg sync.WaitGroup
	for i := 0; i < waiters; i++ {
		waitersWg.Add(1)
		go func() {
			defer waitersWg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					tr.wait()
					// Yield so idle waiters do not starve the adders.
					runtime.Gosched()
				}
			}
		}()
	}

	addersWg.Wait()
	close(stop)
	waitersWg.Wait()

	// A final wait must observe all callbacks complete.
	tr.wait()

	if got, want := finished.Load(), int64(adders*addsPerAdder); got != want {
		t.Errorf("finished callbacks = %d, want %d", got, want)
	}
	tr.mu.Lock()
	n := tr.n
	tr.mu.Unlock()
	if n != 0 {
		t.Errorf("tracker count = %d after all callbacks finished, want 0", n)
	}
}

// TestCallbackTrackerWaitBlocksUntilDone checks that wait() blocks all waiters
// while a callback is in flight and releases them on done().
func TestCallbackTrackerWaitBlocksUntilDone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const waiters = 3
		var tr callbackTracker
		// Two cycles, so the second one checks that the tracker can be reused
		// after its count has returned to zero.
		for cycle := 0; cycle < 2; cycle++ {
			tr.add()

			returned := make(chan struct{}, waiters)
			for i := 0; i < waiters; i++ {
				go func() {
					tr.wait()
					returned <- struct{}{}
				}()
			}

			// All waiters must be durably blocked while a callback is in flight.
			synctest.Wait()
			if n := len(returned); n != 0 {
				t.Fatalf("cycle %d: %d waiters returned while a callback was still in flight", cycle, n)
			}

			tr.done()
			synctest.Wait()
			if got := len(returned); got != waiters {
				t.Fatalf("cycle %d: only %d of %d waiters returned after done", cycle, got, waiters)
			}

			// Wait on an idle tracker must not block.
			tr.wait()
		}
	})
}

// TestCallbackTrackerDoneWithoutAddPanics checks that an unbalanced done()
// panics instead of driving the counter negative.
func TestCallbackTrackerDoneWithoutAddPanics(t *testing.T) {
	var tr callbackTracker
	defer func() {
		if r := recover(); r == nil {
			t.Fatal("done() without a matching add() did not panic")
		}
	}()
	tr.done()
}

func TestReaderUnfinalizedAttrs(t *testing.T) {
	r := &Reader{
		remain: 42,
		Attrs:  ReaderObjectAttrs{Unfinalized: true},
	}
	if got := r.Remain(); got != -1 {
		t.Errorf("Remain() with Unfinalized=true: got %d, want -1", got)
	}
	r.recordRead(10, nil)
	r.Attrs.Unfinalized = false
	if got := r.Remain(); got != 42 {
		t.Errorf("Remain() with Unfinalized=false: got %d, want 42", got)
	}

	if attrs := readerAttrsFromObject(&ObjectAttrs{Size: 10}); !attrs.Unfinalized {
		t.Errorf("readerAttrsFromObject with zero Finalized: got Unfinalized=false, want true")
	}
	if attrs := readerAttrsFromObject(&ObjectAttrs{Size: 10, Finalized: time.Now()}); attrs.Unfinalized {
		t.Errorf("readerAttrsFromObject with non-zero Finalized: got Unfinalized=true, want false")
	}
}

func TestReaderAttrsEtagAndStorageClass(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name             string
		headers          map[string]string
		wantEtag         string
		wantStorageClass string
	}{
		{
			name: "populated_headers",
			headers: map[string]string{
				"ETag":                 `"etag-nearline-123"`,
				"X-Goog-Storage-Class": "NEARLINE",
			},
			wantEtag:         `"etag-nearline-123"`,
			wantStorageClass: "NEARLINE",
		},
		{
			name:             "absent_headers",
			headers:          nil,
			wantEtag:         "",
			wantStorageClass: "",
		},
	} {
		for _, api := range []struct {
			name string
			opt  option.ClientOption
		}{
			{name: "xml", opt: WithXMLReads()},
			{name: "json", opt: WithJSONReads()},
		} {
			t.Run(tc.name+"_"+api.name, func(t *testing.T) {
				t.Parallel()
				const payload = "hello"
				steps := []rangeReadStep{{
					status:        http.StatusOK,
					contentLength: int64(len(payload)),
					body:          payload,
				}}
				client, _, _ := newRangeStepClient(t, steps, func(_ int, h http.Header) {
					for k, v := range tc.headers {
						h.Set(k, v)
					}
				}, api.opt)

				r, err := client.Bucket("b").Object("o").NewReader(t.Context())
				if err != nil {
					t.Fatalf("NewReader: %v", err)
				}
				if got := r.Attrs.Etag; got != tc.wantEtag {
					t.Errorf("Attrs.Etag = %q, want %q", got, tc.wantEtag)
				}
				if got := r.Attrs.StorageClass; got != tc.wantStorageClass {
					t.Errorf("Attrs.StorageClass = %q, want %q", got, tc.wantStorageClass)
				}
				if err := r.Close(); err != nil {
					t.Errorf("Reader.Close: %v", err)
				}
			})
		}
	}

	t.Run("readerAttrsFromObject", func(t *testing.T) {
		t.Parallel()
		got := readerAttrsFromObject(&ObjectAttrs{
			Size:         10,
			StorageClass: "ARCHIVE",
			Etag:         "CL7N8o/k+vICEAE=",
		})
		if got.StorageClass != "ARCHIVE" {
			t.Errorf("StorageClass = %q, want %q", got.StorageClass, "ARCHIVE")
		}
		if got.Etag != "CL7N8o/k+vICEAE=" {
			t.Errorf("Etag = %q, want %q", got.Etag, "CL7N8o/k+vICEAE=")
		}
		if empty := readerAttrsFromObject(nil); empty.StorageClass != "" || empty.Etag != "" {
			t.Errorf("readerAttrsFromObject(nil) = %+v, want empty Etag and StorageClass", empty)
		}
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type rangeReadStep struct {
	status        int
	contentLength int64
	contentRange  string
	body          string
	err           error
}

// newRangeStepClient creates a test storage client backed by scripted HTTP
// responses, recording each request's Range header and URL query.
func newRangeStepClient(t *testing.T, steps []rangeReadStep, setHeaders func(idx int, h http.Header), opts ...option.ClientOption) (*Client, *[]string, *[]string) {
	t.Helper()
	var gotRanges, gotQueries []string
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		idx := len(gotRanges)
		gotRanges = append(gotRanges, req.Header.Get("Range"))
		gotQueries = append(gotQueries, req.URL.RawQuery)
		if idx >= len(steps) {
			return nil, fmt.Errorf("unexpected HTTP request #%d (Range=%q)", idx+1, req.Header.Get("Range"))
		}
		s := steps[idx]
		h := make(http.Header)
		if setHeaders != nil {
			setHeaders(idx, h)
		}
		if s.contentRange != "" {
			h.Set("Content-Range", s.contentRange)
		}
		return &http.Response{
			StatusCode:    s.status,
			ContentLength: s.contentLength,
			Header:        h,
			Body:          &fakeReadCloser{data: []byte(s.body), counts: []int{len(s.body)}, err: s.err},
		}, nil
	})
	clientOpts := append([]option.ClientOption{
		option.WithHTTPClient(&http.Client{Transport: rt, CheckRedirect: TestCheckRedirectFn}),
		option.WithoutAuthentication(),
	}, opts...)
	client, err := NewClient(t.Context(), clientOpts...)
	if err != nil {
		t.Fatalf("NewClient() err = %v, want nil", err)
	}
	t.Cleanup(func() { client.Close() })
	return client, &gotRanges, &gotQueries
}

func TestRangeReaderCompressedReopen(t *testing.T) {
	internalErr := http2Error("INTERNAL_ERROR")
	tests := []struct {
		name           string
		readCompressed bool
		steps          []rangeReadStep
		wantData       string
		wantRanges     []string
	}{
		{
			name:           "ReadCompressed 206 partial content reopen",
			readCompressed: true,
			steps: []rangeReadStep{
				{status: http.StatusPartialContent, contentLength: 6, contentRange: "bytes 2-7/10", body: readData[2:4], err: internalErr},
				{status: http.StatusPartialContent, contentRange: "bytes 4-7/10", body: readData[4:8], err: io.EOF},
			},
			wantData:   readData[2:8],
			wantRanges: []string{"bytes=2-7", "bytes=4-7"},
		},
		{
			name:           "Decompressive transcoding 200 full-object reopen discards seen bytes",
			readCompressed: false,
			steps: []rangeReadStep{
				{status: http.StatusOK, contentLength: -1, body: readData[:4], err: internalErr},
				{status: http.StatusOK, contentLength: -1, body: readData, err: io.EOF},
			},
			wantData:   readData,
			wantRanges: []string{"bytes=2-7", "bytes=6-7"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client, gotRanges, _ := newRangeStepClient(t, tc.steps, func(_ int, h http.Header) {
				h.Set("X-Goog-Stored-Content-Encoding", "gzip")
				if tc.readCompressed {
					h.Set("Content-Encoding", "gzip")
				}
			}, WithXMLReads())

			r, err := client.Bucket("b").Object("o").ReadCompressed(tc.readCompressed).NewRangeReader(t.Context(), 2, 6)
			if err != nil {
				t.Fatalf("NewRangeReader(2, 6) err = %v, want nil", err)
			}
			defer r.Close()

			gotBytes, err := io.ReadAll(r)
			if err != nil {
				t.Fatalf("io.ReadAll(r) err = %v, want nil", err)
			}
			if got := string(gotBytes); got != tc.wantData {
				t.Errorf("io.ReadAll(r) = %q, want %q", got, tc.wantData)
			}
			if diff := cmp.Diff(tc.wantRanges, *gotRanges); diff != "" {
				t.Errorf("Range headers mismatch (-want +got):\n%s", diff)
			}
		})
	}
}
