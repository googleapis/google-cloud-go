// Copyright 2021 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package managedwriter

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/bigquery/storage/apiv1/storagepb"
	"github.com/googleapis/gax-go/v2"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/test/bufconn"
)

func TestTableParentFromStreamName(t *testing.T) {
	testCases := []struct {
		in   string
		want string
	}{
		{
			"bad",
			"bad",
		},
		{
			"projects/foo/datasets/bar/tables/baz",
			"projects/foo/datasets/bar/tables/baz",
		},
		{
			"projects/foo/datasets/bar/tables/baz/zip/zam/zoomie",
			"projects/foo/datasets/bar/tables/baz",
		},
		{
			"projects/foo/datasets/bar/tables/baz/_default",
			"projects/foo/datasets/bar/tables/baz",
		},
	}

	for _, tc := range testCases {
		got := TableParentFromStreamName(tc.in)
		if got != tc.want {
			t.Errorf("mismatch on %s: got %s want %s", tc.in, got, tc.want)
		}
	}
}

func TestCreatePool_Location(t *testing.T) {
	t.Skip("skipping until new write_location is allowed")
	c := &Client{
		cfg:       &writerClientConfig{},
		ctx:       context.Background(),
		projectID: "myproj",
	}
	pool, err := c.createPool("foo", nil)
	if err != nil {
		t.Fatalf("createPool: %v", err)
	}
	meta, ok := metadata.FromOutgoingContext(pool.ctx)
	if !ok {
		t.Fatalf("no metadata in outgoing context")
	}
	vals, ok := meta["x-goog-request-params"]
	if !ok {
		t.Fatalf("metadata key not present")
	}
	found := false
	for _, v := range vals {
		if v == "write_location=projects/myproj/locations/foo" {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("expected location header not found")
	}
}

// TestCreatePool tests the result of calling createPool with different combinations
// of global configuration and per-writer configuration.
func TestCreatePool(t *testing.T) {
	testCases := []struct {
		desc                string
		cfg                 *writerClientConfig
		settings            *streamSettings
		wantMaxBytes        int
		wantMaxRequests     int
		wantCallOptions     int
		wantPoolCallOptions int
	}{
		{
			desc: "cfg, no settings",
			cfg: &writerClientConfig{
				defaultInflightRequests: 12,
				defaultInflightBytes:    2048,
			},
			wantMaxBytes:    2048,
			wantMaxRequests: 12,
		},
		{
			desc: "empty cfg, w/settings",
			cfg:  &writerClientConfig{},
			settings: &streamSettings{
				MaxInflightRequests: 99,
				MaxInflightBytes:    1024,
				appendCallOptions:   []gax.CallOption{gax.WithPath("foo")},
			},
			wantMaxBytes:    1024,
			wantMaxRequests: 99,
			wantCallOptions: 1,
		},
		{
			desc: "both cfg and settings",
			cfg: &writerClientConfig{
				defaultInflightRequests:      123,
				defaultInflightBytes:         456,
				defaultAppendRowsCallOptions: []gax.CallOption{gax.WithGRPCOptions(grpc.MaxCallRecvMsgSize(999))},
			},
			settings: &streamSettings{
				MaxInflightRequests: 99,
				MaxInflightBytes:    1024,
			},
			wantMaxBytes:        1024,
			wantMaxRequests:     99,
			wantPoolCallOptions: 1,
		},
		{
			desc: "merge defaults and settings",
			cfg: &writerClientConfig{
				defaultInflightRequests:      123,
				defaultInflightBytes:         456,
				defaultAppendRowsCallOptions: []gax.CallOption{gax.WithGRPCOptions(grpc.MaxCallRecvMsgSize(999))},
			},
			settings: &streamSettings{
				MaxInflightBytes:  1024,
				appendCallOptions: []gax.CallOption{gax.WithPath("foo")},
			},
			wantMaxBytes:        1024,
			wantMaxRequests:     123,
			wantCallOptions:     1,
			wantPoolCallOptions: 1,
		},
	}

	for _, tc := range testCases {
		c := &Client{
			cfg: tc.cfg,
			ctx: context.Background(),
		}
		pool, err := c.createPool("", nil)
		if err != nil {
			t.Errorf("case %q: createPool errored unexpectedly: %v", tc.desc, err)
			continue
		}
		writer := &ManagedStream{
			id:             "foo",
			streamSettings: tc.settings,
		}
		if err = pool.addWriter(writer); err != nil {
			t.Errorf("case %q: addWriter: %v", tc.desc, err)
		}
		pw := newPendingWrite(context.Background(), writer, nil, nil, "", "")
		gotConn, err := pool.selectConn(pw)
		if err != nil {
			t.Errorf("case %q: selectConn: %v", tc.desc, err)
		}

		// too many go-cmp overrides needed to quickly diff here, look at the interesting fields explicitly.
		if gotVal := gotConn.fc.maxInsertBytes; gotVal != tc.wantMaxBytes {
			t.Errorf("case %q: flowController maxInsertBytes mismatch, got %d want %d", tc.desc, gotVal, tc.wantMaxBytes)
		}
		if gotVal := gotConn.fc.maxInsertCount; gotVal != tc.wantMaxRequests {
			t.Errorf("case %q: flowController maxInsertCount mismatch, got %d want %d", tc.desc, gotVal, tc.wantMaxRequests)
		}
		if gotVal := len(gotConn.callOptions); gotVal != tc.wantCallOptions {
			t.Errorf("case %q: calloption count mismatch, got %d want %d", tc.desc, gotVal, tc.wantCallOptions)
		}
		if gotVal := len(pool.callOptions); gotVal != tc.wantPoolCallOptions {
			t.Errorf("case %q: POOL calloption count mismatch, got %d want %d", tc.desc, gotVal, tc.wantPoolCallOptions)
		}
	}
}

type fakeGetWriteStreamServer struct {
	storagepb.UnimplementedBigQueryWriteServer
	location string
	entered  chan struct{}
	release  <-chan struct{}
}

func (s *fakeGetWriteStreamServer) GetWriteStream(ctx context.Context, req *storagepb.GetWriteStreamRequest) (*storagepb.WriteStream, error) {
	if s.entered != nil {
		select {
		case s.entered <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if s.release != nil {
		select {
		case <-s.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return &storagepb.WriteStream{Name: req.GetName(), Location: s.location}, nil
}

// startFakeWriteServer starts srv on an in-memory bufconn listener and returns
// a client connection configured with any extra dial options.
func startFakeWriteServer(t *testing.T, srv storagepb.BigQueryWriteServer, dialOpts ...grpc.DialOption) *grpc.ClientConn {
	t.Helper()
	lis := bufconn.Listen(1024 * 1024)
	gsrv := grpc.NewServer()
	storagepb.RegisterBigQueryWriteServer(gsrv, srv)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = gsrv.Serve(lis)
	}()
	t.Cleanup(func() {
		gsrv.Stop()
		_ = lis.Close()
		<-done
	})

	opts := []grpc.DialOption{
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	}
	opts = append(opts, dialOpts...)
	conn, err := grpc.NewClient("passthrough:///bufconn", opts...)
	if err != nil {
		t.Fatalf("grpc.NewClient: %v", err)
	}
	t.Cleanup(func() {
		_ = conn.Close()
	})
	return conn
}

// TestResolvePool_ConcurrentOpensAreNotSerialized verifies that concurrent
// resolvePool calls overlap their GetWriteStream RPCs instead of serializing
// on c.mu, while still creating only one pool per location.
func TestResolvePool_ConcurrentOpensAreNotSerialized(t *testing.T) {
	const workers = 20
	entered := make(chan struct{}, workers)
	release := make(chan struct{})
	releaseAll := sync.OnceFunc(func() { close(release) })
	defer releaseAll()

	fake := &fakeGetWriteStreamServer{
		location: "us",
		entered:  entered,
		release:  release,
	}
	conn := startFakeWriteServer(t, fake)

	c, err := NewClient(t.Context(), "test-project", option.WithGRPCConn(conn))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer c.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	settings := &streamSettings{streamID: "projects/test-project/datasets/d/tables/t/streams/_default"}

	var wg sync.WaitGroup
	pools := make([]*connectionPool, workers)
	errs := make([]error, workers)
	for i := range workers {
		wg.Go(func() {
			pools[i], errs[i] = c.resolvePool(ctx, settings, c.rawClient.AppendRows)
		})
	}

	// Require all workers to be inside GetWriteStream at the same time before
	// releasing any of them; holding c.mu across the RPC stalls after the first.
	for i := range workers {
		select {
		case <-entered:
		case <-ctx.Done():
			releaseAll()
			wg.Wait()
			t.Fatalf("timed out waiting for concurrent GetWriteStream calls: %d of %d entered", i, workers)
		}
	}
	releaseAll()
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("resolvePool[%d]: %v", i, err)
		}
	}
	if pools[0] == nil {
		t.Fatal("resolvePool[0] returned nil pool")
	}
	for i := 1; i < workers; i++ {
		if pools[i] != pools[0] {
			t.Errorf("resolvePool created multiple pools for one location: pools[%d]=%p != pools[0]=%p",
				i, pools[i], pools[0])
		}
	}
	if got := len(c.pools); got != 1 {
		t.Errorf("expected 1 cached pool, got %d", got)
	}
}

// TestResolvePool_CloseDuringGetWriteStream verifies that if Client.Close
// completes after GetWriteStream succeeds but before resolvePool acquires
// c.mu, resolvePool returns an error without creating or returning a pool.
func TestResolvePool_CloseDuringGetWriteStream(t *testing.T) {
	testCases := []struct {
		name         string
		existingPool bool
	}{
		{name: "new location"},
		{name: "existing location", existingPool: true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeGetWriteStreamServer{location: "us"}
			var (
				c          *Client
				closeOnRPC bool
				closed     bool
				closeErr   error
			)
			closeAfterRPC := func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
				err := invoker(ctx, method, req, reply, cc, opts...)
				if err == nil && closeOnRPC && !closed {
					closed = true
					closeErr = c.Close()
				}
				return err
			}
			conn := startFakeWriteServer(t, fake, grpc.WithUnaryInterceptor(closeAfterRPC))

			var err error
			c, err = NewClient(t.Context(), "test-project",
				option.WithGRPCConn(conn),
				WithMultiplexing(),
			)
			if err != nil {
				t.Fatalf("NewClient: %v", err)
			}
			defer func() {
				if !closed {
					_ = c.Close()
				}
			}()

			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()

			settings := &streamSettings{streamID: "projects/test-project/datasets/d/tables/t/streams/_default"}
			if tc.existingPool {
				if _, err := c.resolvePool(ctx, settings, c.rawClient.AppendRows); err != nil {
					t.Fatalf("initial resolvePool: %v", err)
				}
			}

			closeOnRPC = true
			pool, err := c.resolvePool(ctx, settings, c.rawClient.AppendRows)
			if !closed {
				t.Fatalf("expected Close to run after GetWriteStream, got resolvePool err: %v", err)
			}
			if closeErr != nil {
				t.Errorf("Close() returned unexpected error: %v", closeErr)
			}
			if err == nil {
				if pool != nil && !tc.existingPool {
					_ = pool.Close()
				}
				t.Fatalf("resolvePool() succeeded after Close() with pool %p, want error", pool)
			}
			if pool != nil {
				t.Errorf("resolvePool() returned non-nil pool %p with error %v", pool, err)
			}
			if c.pools != nil {
				t.Errorf("expected c.pools to be nil after Close(), got %v", c.pools)
			}
		})
	}
}
