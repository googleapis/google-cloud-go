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
	"crypto/md5"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"math/rand"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/auth"
	"cloud.google.com/go/storage/experimental"
	"cloud.google.com/go/storage/internal/apiv2/storagepb"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	gax "github.com/googleapis/gax-go/v2"
	"google.golang.org/api/option"
	"google.golang.org/api/option/internaloption"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/mem"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/protoadapt"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/testing/protocmp"
)

func TestBytesCodecV2(t *testing.T) {
	// Generate some random content.
	content := make([]byte, 1<<10+1) // 1 kib + 1 byte
	rand.New(rand.NewSource(0)).Read(content)

	// Calculate full content hashes.
	crc32c := crc32.Checksum(content, crc32.MakeTable(crc32.Castagnoli))
	hasher := md5.New()
	if _, err := hasher.Write(content); err != nil {
		t.Errorf("hasher.Write: %v", err)
	}
	md5 := hasher.Sum(nil)

	trueBool := true
	metadata := &storagepb.Object{
		Name:               "object-name",
		Bucket:             "bucket-name",
		Etag:               "etag",
		Generation:         100,
		Metageneration:     907,
		StorageClass:       "Standard",
		Size:               1025,
		ContentEncoding:    "none",
		ContentDisposition: "inline",
		CacheControl:       "public, max-age=3600",
		Acl: []*storagepb.ObjectAccessControl{{
			Role:   "role",
			Id:     "id",
			Entity: "allUsers",
			Etag:   "tag",
			Email:  "email@foo.com",
		}},
		ContentLanguage: "mi, en",
		DeleteTime:      toProtoTimestamp(time.Now()),
		ContentType:     "application/octet-stream",
		CreateTime:      toProtoTimestamp(time.Now()),
		ComponentCount:  1,
		Checksums: &storagepb.ObjectChecksums{
			Crc32C:  &crc32c,
			Md5Hash: md5,
		},
		TemporaryHold: true,
		Metadata: map[string]string{
			"a-key": "a-value",
		},
		EventBasedHold: &trueBool,
		Owner: &storagepb.Owner{
			Entity:   "user-1",
			EntityId: "1",
		},
		CustomerEncryption: &storagepb.CustomerEncryption{
			EncryptionAlgorithm: "alg",
			KeySha256Bytes:      []byte("bytes"),
		},
		HardDeleteTime: toProtoTimestamp(time.Now()),
	}

	for _, test := range []struct {
		desc        string
		resp        *storagepb.BidiReadObjectResponse
		wantContent []byte
	}{
		{
			desc: "filled object response",
			resp: &storagepb.BidiReadObjectResponse{
				ObjectDataRanges: []*storagepb.ObjectRangeData{
					{
						ChecksummedData: &storagepb.ChecksummedData{
							Content: content,
							Crc32C:  &crc32c,
						},
						ReadRange: &storagepb.ReadRange{
							ReadOffset: 0,
							ReadLength: 1025,
							ReadId:     1,
						},
						RangeEnd: true,
					},
				},
				Metadata: metadata,
				ReadHandle: &storagepb.BidiReadHandle{
					Handle: []byte("abcde"),
				},
			},
			wantContent: content,
		},
		{
			desc:        "empty object response",
			resp:        &storagepb.BidiReadObjectResponse{},
			wantContent: []byte{},
		},
		{
			desc: "partially empty",
			resp: &storagepb.BidiReadObjectResponse{
				ObjectDataRanges: []*storagepb.ObjectRangeData{
					{
						ChecksummedData: &storagepb.ChecksummedData{},
					},
				},
				Metadata: &storagepb.Object{
					Checksums: &storagepb.ObjectChecksums{
						Md5Hash: md5,
					},
				},
			},
			wantContent: []byte{},
		},
		{
			desc: "empty ObjectDataRanges",
			resp: &storagepb.BidiReadObjectResponse{
				ObjectDataRanges: []*storagepb.ObjectRangeData{},
				Metadata: &storagepb.Object{
					Checksums: &storagepb.ObjectChecksums{
						Md5Hash: md5,
					},
				},
			},
			wantContent: []byte{},
		},
	} {
		t.Run(test.desc, func(t *testing.T) {
			for _, subtest := range []struct {
				desc        string
				splitBuffer func([]byte) [][]byte // call this to split the message into multiple buffers.
			}{
				{
					desc: "single buffer",
					splitBuffer: func(b []byte) [][]byte {
						return [][]byte{b}
					},
				},
				{
					desc: "split every 100 bytes",
					splitBuffer: func(b []byte) [][]byte {
						var bufs [][]byte
						var i int
						for i = 0; i < len(b)-100; i += 100 {
							bufs = append(bufs, b[i:i+100])
						}
						bufs = append(bufs, b[i:])
						return bufs
					},
				},
				{
					desc: "split every 8 bytes",
					splitBuffer: func(b []byte) [][]byte {
						var bufs [][]byte
						var i int
						for i = 0; i < len(b)-8; i += 8 {
							bufs = append(bufs, b[i:i+8])
						}
						bufs = append(bufs, b[i:])
						return bufs
					},
				},
				{
					desc: "split every byte",
					splitBuffer: func(b []byte) [][]byte {
						var bufs [][]byte
						for i := 0; i < len(b); i++ {
							bufs = append(bufs, b[i:i+1])
						}
						return bufs
					},
				},
			} {
				t.Run(subtest.desc, func(t *testing.T) {
					// Encode the response.
					encodedResp, err := proto.Marshal(test.resp)
					if err != nil {
						t.Fatalf("proto.Marshal: %v", err)
					}
					// Convert response data into mem.BufferSlice, potentially split across multiple buffers.
					var respData mem.BufferSlice
					slices := subtest.splitBuffer(encodedResp)
					for _, s := range slices {
						respData = append(respData, mem.SliceBuffer(s))
					}
					// Unmarshal and decode response using custom decoding.
					var encodedBytes mem.BufferSlice = mem.BufferSlice{}
					if err := bytesCodecV2.Unmarshal(bytesCodecV2{}, respData, &encodedBytes); err != nil {
						t.Fatalf("unmarshal: %v", err)
					}

					decoder := &readResponseDecoder{
						databufs: encodedBytes,
					}

					err = decoder.readFullObjectResponse()
					if err != nil {
						t.Fatalf("readFullObjectResponse: %v", err)
					}

					// Compare the result with the original ReadObjectResponse, without the content
					if diff := cmp.Diff(decoder.msg, test.resp, protocmp.Transform(), protocmp.IgnoreMessages(&storagepb.ObjectRangeData{})); diff != "" {
						t.Errorf("cmp.Diff message: got(-),want(+):\n%s", diff)
					}

					// Read out the data and compare length and content.
					buf := &bytes.Buffer{}
					n, found, err := decoder.writeToAndUpdateCRC(buf, 1, func([]byte) {})
					if err != nil {
						t.Fatalf("decoder.writeToAndUpdateCRC: %v", err)
					}
					if len(test.resp.ObjectDataRanges) > 0 && test.resp.ObjectDataRanges[0].ReadRange != nil && !found {
						t.Fatalf("decoder.writeToAndUpdateCRC: range not found")
					}
					if n != int64(len(test.wantContent)) {
						t.Errorf("mismatched content length: got %d, want %d, offsets %+v", n, len(content), decoder.dataOffsets)
					}
					if !bytes.Equal(buf.Bytes(), test.wantContent) {
						t.Errorf("returned message content did not match")
					}

				})
			}
		})
	}
}

func str(s *status.Status) string {
	if s == nil {
		return "nil"
	}
	if s.Proto() == nil {
		return "<Code=OK>"
	}
	return fmt.Sprintf("<Code=%v, Message=%q, Details=%+v>", s.Code(), s.Message(), s.Details())
}

func TestErrorGenerationAndRetrival(t *testing.T) {
	for _, tc := range []struct {
		desc    string
		code    codes.Code
		details []protoadapt.MessageV1
	}{
		{
			desc: "redirect",
			code: codes.Unavailable,
			details: []protoadapt.MessageV1{
				&storagepb.BidiReadObjectRedirectedError{
					ReadHandle: &storagepb.BidiReadHandle{
						Handle: []byte{1, 2, 3},
					},
					RoutingToken: proto.String("redirect-routing-1234"),
				},
			},
		},
		{
			desc: "read-range",
			code: codes.NotFound,
			details: []protoadapt.MessageV1{
				&storagepb.BidiReadObjectError{
					ReadRangeErrors: []*storagepb.ReadRangeError{{ReadId: 4}},
				},
			},
		},
	} {
		initialStatus := status.New(tc.code, tc.desc)
		newStatus, err := initialStatus.WithDetails(tc.details...)
		if err != nil {
			t.Fatalf("(%v).WithDetails(%+v) failed: %v", str(newStatus), tc.details, err)
		}
		errorReceived := newStatus.Err()
		finalStatus := status.Convert(errorReceived)
		if finalStatus.Code() != tc.code {
			t.Fatalf("status code expected: %v, received: %v", tc.code, finalStatus.Code())
		}
		detail := finalStatus.Details()
		for i := range detail {
			if !proto.Equal(detail[i].(protoreflect.ProtoMessage), tc.details[i].(protoreflect.ProtoMessage)) {
				t.Fatalf("(%v).Details()[%d] = %+v, want %+v", str(finalStatus), i, detail[i], tc.details[i])
			}
		}
		if finalStatus.Message() != tc.desc {
			t.Fatalf("(%v)message()= %v, want %v", str(finalStatus), finalStatus.Message(), tc.desc)
		}
	}
}

func TestErrorExtension(t *testing.T) {
	// Create an initial BidiReadObjectRedirectedError.
	initialStatus := status.New(codes.Unavailable, "redirect")
	reqDetails := &storagepb.BidiReadObjectRedirectedError{
		ReadHandle: &storagepb.BidiReadHandle{
			Handle: []byte{1, 2, 3},
		},
		RoutingToken: proto.String("redirect-routing-1234"),
	}
	newStatus, err := initialStatus.WithDetails(reqDetails)
	if err != nil {
		t.Fatalf("(%v).WithDetails(%+v) failed: %v", str(newStatus), reqDetails, err)
	}
	// Decode the above error extension to get BidiReadObjectRedirectedError.
	errorReceived := newStatus.Err()
	rpcStatus := status.Convert(errorReceived)
	respDetails := rpcStatus.Details()
	for _, detail := range respDetails {
		if bidiError, ok := detail.(*storagepb.BidiReadObjectRedirectedError); ok {
			// Compare the result with the original BidiReadObjectRedirectedError.
			if diff := cmp.Diff(bidiError, reqDetails, protocmp.Transform()); diff != "" {
				t.Errorf("cmp.Diff got(-),want(+):\n%s", diff)
			}
		}
	}
}

func TestRoutingInterceptors(t *testing.T) {
	tests := []struct {
		desc          string
		enforced      bool
		initialParams string
		want          string
	}{
		{
			desc:     "enforced new header",
			enforced: true,
			want:     "force_direct_connectivity=ENFORCED",
		},
		{
			desc:     "default when not enforced",
			enforced: false,
			want:     "",
		},
		{
			desc:          "enforced append to existing",
			enforced:      true,
			initialParams: "bucket=my-bucket",
			want:          "bucket=my-bucket&force_direct_connectivity=ENFORCED",
		},
	}

	for _, tc := range tests {
		t.Run(tc.desc, func(t *testing.T) {
			c := &grpcStorageClient{
				config: &storageConfig{grpcDirectPathEnforced: tc.enforced},
			}
			unary, stream := c.routingInterceptors()

			ctx := context.Background()
			if tc.initialParams != "" {
				ctx = metadata.NewOutgoingContext(ctx, metadata.Pairs(requestParamsHeaderKey, tc.initialParams))
			}
			cc := &grpc.ClientConn{}
			// Unary Interceptor
			t.Run("unary", func(t *testing.T) {
				var got string
				invoker := func(ctx context.Context, method string, req, reply interface{}, cc *grpc.ClientConn, opts ...grpc.CallOption) error {
					md, _ := metadata.FromOutgoingContext(ctx)
					if vals := md.Get(requestParamsHeaderKey); len(vals) > 0 {
						got = vals[0]
					}
					return nil
				}

				if err := unary(ctx, "/test/method", nil, nil, cc, invoker); err != nil {
					t.Errorf("unary error: %v", err)
				}
				if !strings.Contains(got, tc.want) {
					t.Errorf("got %q, want %q", got, tc.want)
				}
			})

			// Stream Interceptor
			t.Run("stream", func(t *testing.T) {
				var got string
				streamer := func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, opts ...grpc.CallOption) (grpc.ClientStream, error) {
					md, _ := metadata.FromOutgoingContext(ctx)
					if vals := md.Get(requestParamsHeaderKey); len(vals) > 0 {
						got = vals[0]
					}
					return nil, nil
				}

				if _, err := stream(ctx, nil, cc, "/test/stream", streamer); err != nil {
					t.Errorf("stream error: %v", err)
				}
				if !strings.Contains(got, tc.want) {
					t.Errorf("got %q, want %q", got, tc.want)
				}
			})
		})
	}
}

func TestPrepareDirectPathMetadata(t *testing.T) {
	tests := []struct {
		desc          string
		enforced      bool
		target        string
		initialParams string
		want          string
	}{
		{
			desc:     "DirectPath target with ENFORCED",
			enforced: true,
			target:   "google-c2p:///storage.googleapis.com",
			want:     "force_direct_connectivity=ENFORCED",
		},
		{
			desc:     "DirectPath target with NOT ENFORCED",
			enforced: false,
			target:   "google-c2p:///storage.googleapis.com",
			want:     "",
		},
		{
			desc:     "CloudPath target with ENFORCED",
			enforced: true,
			target:   "dns:///storage.googleapis.com",
			want:     "force_direct_connectivity=ENFORCED&direct_connectivity_diagnostic=reason",
		},
		{
			desc:     "CloudPath target with NOT ENFORCED",
			enforced: false,
			target:   "dns:///storage.googleapis.com",
			want:     "direct_connectivity_diagnostic=reason",
		},
		{
			desc:     "DirectPath over Interconnect target with ENFORCED",
			enforced: true,
			target:   "google-c2p:///storage-direct.googleapis.com?force-xds",
			want:     "force_direct_connectivity=ENFORCED",
		},
		{
			desc:     "DirectPath over Interconnect target with NOT ENFORCED",
			enforced: false,
			target:   "google-c2p:///storage-direct.googleapis.com?force-xds",
			want:     "",
		},
		{
			desc:     "Empty target with ENFORCED",
			enforced: true,
			target:   "",
			want:     "force_direct_connectivity=ENFORCED&direct_connectivity_diagnostic=reason",
		},
	}

	for _, tc := range tests {
		t.Run(tc.desc, func(t *testing.T) {
			c := &grpcStorageClient{
				config: &storageConfig{grpcDirectPathEnforced: tc.enforced},
				dpDiag: "reason",
			}

			ctx := context.Background()
			if tc.initialParams != "" {
				ctx = metadata.NewOutgoingContext(ctx, metadata.Pairs(requestParamsHeaderKey, tc.initialParams))
			}

			newCtx, err := c.prepareDirectPathMetadata(ctx, tc.target)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			md, ok := metadata.FromOutgoingContext(newCtx)
			if !ok {
				t.Fatal("metadata not found in context")
			}

			got := md.Get(requestParamsHeaderKey)
			var headerValue string
			if len(got) > 0 {
				headerValue = got[0]
			}
			if headerValue != tc.want {
				t.Errorf("got metadata %q, want %q", headerValue, tc.want)
			}
		})
	}
}

func TestNewGRPCStorageClient_InterconnectOption(t *testing.T) {
	ctx := context.Background()
	client, err := newGRPCStorageClient(ctx,
		withClientOptions(
			option.WithoutAuthentication(),
			option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())),
			experimental.WithDirectPathXdsOverInterconnect(),
		),
	)
	if err != nil {
		t.Fatalf("newGRPCStorageClient: %v", err)
	}
	defer client.Close()

	res, err := internaloption.NewUnsafeResolver(client.settings.clientOption...)
	if err != nil {
		t.Fatalf("NewUnsafeResolver: %v", err)
	}
	if got := res.ResolvedEnableDirectPathXdsOverInterconnect(); !got {
		t.Errorf("res.ResolvedEnableDirectPathXdsOverInterconnect() = %v, want true", got)
	}
}

func TestPrepareDirectPathMetadata_FeatureTracking(t *testing.T) {
	tests := []struct {
		desc            string
		configFeatures  uint32
		contextFeatures []trackedFeature
		wantFeatures    uint32
	}{
		{
			desc:         "no features",
			wantFeatures: 0,
		},
		{
			desc:           "config features only",
			configFeatures: uint32(1 << featurePCU),
			wantFeatures:   uint32(1 << featurePCU),
		},
		{
			desc:            "merged features",
			configFeatures:  uint32(1 << featurePCU),
			contextFeatures: []trackedFeature{featureMultistreamInMRD},
			wantFeatures:    uint32(1<<featurePCU) | uint32(1<<featureMultistreamInMRD),
		},
	}

	for _, tc := range tests {
		t.Run(tc.desc, func(t *testing.T) {
			c := &grpcStorageClient{
				config:                  &storageConfig{},
				configFeatureAttributes: tc.configFeatures,
			}

			ctx := context.Background()
			if len(tc.contextFeatures) > 0 {
				ctx = addFeatureAttributes(ctx, tc.contextFeatures...)
			}

			newCtx, err := c.prepareDirectPathMetadata(ctx, directPathEndpointPrefix)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			md, ok := metadata.FromOutgoingContext(newCtx)
			if !ok {
				t.Fatal("metadata not found in context")
			}

			got := md.Get(featureTrackerHeaderName)
			if tc.wantFeatures == 0 {
				if len(got) > 0 {
					t.Errorf("got features %q, want none", got[0])
				}
				return
			}

			if len(got) == 0 {
				t.Fatalf("features header missing, want %d", tc.wantFeatures)
			}

			decoded, err := decodeFeatureMask(got[0])
			if err != nil {
				t.Fatalf("failed to decode features: %v", err)
			}

			if decoded != tc.wantFeatures {
				t.Errorf("got features %d, want %d", decoded, tc.wantFeatures)
			}
		})
	}
}

// TestPrepareDirectPathMetadata_OwnsFeatureHeader verifies that the client
// always rewrites the feature header in outgoing metadata from its own
// bitmask: foreign or malformed values (e.g. set by a caller for a different
// client) are replaced by the merged mask, or dropped when there is nothing
// to report.
func TestPrepareDirectPathMetadata_OwnsFeatureHeader(t *testing.T) {
	foreign := strings.Repeat("Zm9v", 130) // ~390 bytes of non-mask payload.
	tests := []struct {
		desc           string
		configFeatures uint32
		ctxFeatures    []trackedFeature
		incomingMD     []string
		want           []string
	}{
		{
			desc: "no features, no header: untouched",
			want: nil,
		},
		{
			desc:       "no features, zero mask header: dropped",
			incomingMD: []string{encodeFeatureMask(0)},
			want:       nil,
		},
		{
			desc:       "no features, foreign value: dropped",
			incomingMD: []string{foreign},
			want:       nil,
		},
		{
			desc:           "features, foreign value: replaced by mask",
			configFeatures: uint32(1 << featurePCU),
			incomingMD:     []string{foreign},
			want:           []string{encodeFeatureMask(uint32(1 << featurePCU))},
		},
		{
			desc:           "legacy standard-alphabet value is merged and re-encoded",
			configFeatures: uint32(1 << featurePCU),
			ctxFeatures:    []trackedFeature{featureMultistreamInMRD},
			incomingMD:     []string{"AAAA+A=="}, // 0xF8 in standard base64 (bits 0 and 1 unset).
			want:           []string{encodeFeatureMask(0xF8 | uint32(1<<featurePCU) | uint32(1<<featureMultistreamInMRD))},
		},
		{
			desc:       "multiple values collapse to one",
			incomingMD: []string{encodeFeatureMask(1), encodeFeatureMask(2), foreign},
			want:       []string{encodeFeatureMask(3)},
		},
	}
	for _, tc := range tests {
		t.Run(tc.desc, func(t *testing.T) {
			c := &grpcStorageClient{
				config:                  &storageConfig{},
				configFeatureAttributes: tc.configFeatures,
			}
			ctx := context.Background()
			if len(tc.ctxFeatures) > 0 {
				ctx = addFeatureAttributes(ctx, tc.ctxFeatures...)
			}
			var callerMD metadata.MD
			if len(tc.incomingMD) > 0 {
				callerMD = metadata.MD{}
				callerMD.Set(featureTrackerHeaderName, tc.incomingMD...)
				ctx = metadata.NewOutgoingContext(ctx, callerMD)
			}

			newCtx, err := c.prepareDirectPathMetadata(ctx, directPathEndpointPrefix)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			md, _ := metadata.FromOutgoingContext(newCtx)
			got := md.Get(featureTrackerHeaderName)
			if diff := cmp.Diff(tc.want, got, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("metadata %s mismatch (-want +got):\n%s", featureTrackerHeaderName, diff)
			}
			if diff := cmp.Diff(tc.incomingMD, callerMD.Get(featureTrackerHeaderName), cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("caller metadata %s modified (-want +got):\n%s", featureTrackerHeaderName, diff)
			}
		})
	}
}

// TestListObjects_UserProject verifies that ListObjects correctly applies the
// withUserProject storageOption to the outgoing context metadata (x-goog-user-project)
// via setUserProjectMetadata, without initiating actual RPC calls.
func TestListObjects_UserProject(t *testing.T) {
	ctx := context.Background()
	c := &grpcStorageClient{
		settings: &settings{},
	}
	it := c.ListObjects(ctx, "bucket", nil, withUserProject("project-id"))

	md, ok := metadata.FromOutgoingContext(it.ctx)
	if !ok {
		t.Fatalf("Expected outgoing metadata in context")
	}

	if got := md.Get("x-goog-user-project"); len(got) == 0 || got[0] != "project-id" {
		t.Errorf("Expected x-goog-user-project to be project-id, got %v", got)
	}
}

func TestNewGRPCStorageClient_NoGlobalTimeout(t *testing.T) {
	ctx := context.Background()
	client, err := newGRPCStorageClient(ctx,
		withClientOptions(
			option.WithoutAuthentication(),
			option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())),
		),
	)
	if err != nil {
		t.Fatalf("newGRPCStorageClient: %v", err)
	}
	defer client.Close()

	// Verify that default/global settings do NOT contain any timeout override,
	// preventing indefinite hangs on metadata operations.
	for _, opt := range client.settings.gax {
		if strings.Contains(fmt.Sprintf("%T", opt), "timeoutOpt") {
			t.Errorf("expected default/global settings to not contain a timeout option, but found: %T (%v)", opt, opt)
		}
	}

	// Helper to verify that a list of CallOptions has a timeout of 0s
	verifyTimeoutIsZero := func(method string, opts []gax.CallOption) {
		var cs gax.CallSettings
		// Apply a dummy non-zero timeout first
		gax.WithTimeout(1 * time.Hour).Resolve(&cs)

		// Apply all options of interest
		for _, opt := range opts {
			opt.Resolve(&cs)
		}

		val := reflect.ValueOf(cs)
		field := val.FieldByName("timeout")
		if !field.IsValid() {
			t.Errorf("method %q: gax.CallSettings structure changed, field 'timeout' not found", method)
			return
		}

		timeout := time.Duration(field.Int())
		if timeout == 1*time.Hour {
			t.Errorf("method %q: expected explicit WithTimeout(0) to keep streams unbounded, but none was found", method)
		} else if timeout != 0 {
			t.Errorf("method %q: expected timeout of 0s, got %v", method, timeout)
		}
	}

	// Verify that all generated streaming CallOptions explicitly contain WithTimeout(0)
	// to keep payload streams (Reads/Writes) completely timeout-free.
	opts := client.raw.CallOptions
	verifyTimeoutIsZero("ReadObject", opts.ReadObject)
	verifyTimeoutIsZero("WriteObject", opts.WriteObject)
	verifyTimeoutIsZero("BidiReadObject", opts.BidiReadObject)
	verifyTimeoutIsZero("BidiWriteObject", opts.BidiWriteObject)
	verifyTimeoutIsZero("CancelResumableWrite", opts.CancelResumableWrite)
}

func TestVerifyChecksums(t *testing.T) {
	helloWorldCRC := crc32.Checksum([]byte("hello world"), crc32cTable)

	tests := []struct {
		desc        string
		msg         *storagepb.BidiReadObjectResponse
		databufs    mem.BufferSlice
		dataOffsets map[int64]bufferSliceOffsets
		initialErrs map[int64]error
		wantErrs    map[int64]string // readID -> substring of error message, or empty if no error expected
	}{
		{
			desc: "nil msg returns early and does not initialize crcErrs",
			msg:  nil,
			databufs: mem.BufferSlice{
				mem.SliceBuffer([]byte("hello world")),
			},
			wantErrs: nil, // stays nil
		},
		{
			desc: "empty databufs with checksum return error",
			msg: &storagepb.BidiReadObjectResponse{
				ObjectDataRanges: []*storagepb.ObjectRangeData{
					{
						ChecksummedData: &storagepb.ChecksummedData{
							Crc32C: &helloWorldCRC,
						},
						ReadRange: &storagepb.ReadRange{ReadId: 1},
					},
				},
			},
			databufs: mem.BufferSlice{},
			wantErrs: map[int64]string{
				1: "storage: checksum mismatch: bad CRC on chunk read: got",
			},
		},
		{
			desc: "missing checksummed data is skipped",
			msg: &storagepb.BidiReadObjectResponse{
				ObjectDataRanges: []*storagepb.ObjectRangeData{
					{
						ReadRange: &storagepb.ReadRange{ReadId: 1},
					},
				},
			},
			databufs: mem.BufferSlice{
				mem.SliceBuffer([]byte("hello world")),
			},
			dataOffsets: map[int64]bufferSliceOffsets{
				1: {startBuf: 0, endBuf: 0, startOff: 0, endOff: 11},
			},
			wantErrs: map[int64]string{}, // initialized but empty
		},
		{
			desc: "missing Crc32C pointer is skipped",
			msg: &storagepb.BidiReadObjectResponse{
				ObjectDataRanges: []*storagepb.ObjectRangeData{
					{
						ChecksummedData: &storagepb.ChecksummedData{},
						ReadRange:       &storagepb.ReadRange{ReadId: 1},
					},
				},
			},
			databufs: mem.BufferSlice{
				mem.SliceBuffer([]byte("hello world")),
			},
			dataOffsets: map[int64]bufferSliceOffsets{
				1: {startBuf: 0, endBuf: 0, startOff: 0, endOff: 11},
			},
			wantErrs: map[int64]string{},
		},
		{
			desc: "single buffer correct checksum",
			msg: &storagepb.BidiReadObjectResponse{
				ObjectDataRanges: []*storagepb.ObjectRangeData{
					{
						ChecksummedData: &storagepb.ChecksummedData{
							Crc32C: &helloWorldCRC,
						},
						ReadRange: &storagepb.ReadRange{ReadId: 1},
					},
				},
			},
			databufs: mem.BufferSlice{
				mem.SliceBuffer([]byte("hello world")),
			},
			dataOffsets: map[int64]bufferSliceOffsets{
				1: {startBuf: 0, endBuf: 0, startOff: 0, endOff: 11},
			},
			wantErrs: map[int64]string{},
		},
		{
			desc: "single buffer incorrect checksum",
			msg: &storagepb.BidiReadObjectResponse{
				ObjectDataRanges: []*storagepb.ObjectRangeData{
					{
						ChecksummedData: &storagepb.ChecksummedData{
							Crc32C: proto.Uint32(12345),
						},
						ReadRange: &storagepb.ReadRange{ReadId: 1},
					},
				},
			},
			databufs: mem.BufferSlice{
				mem.SliceBuffer([]byte("hello world")),
			},
			dataOffsets: map[int64]bufferSliceOffsets{
				1: {startBuf: 0, endBuf: 0, startOff: 0, endOff: 11},
			},
			wantErrs: map[int64]string{
				1: "storage: checksum mismatch: bad CRC on chunk read: got",
			},
		},
		{
			desc: "multiple buffers correct checksum",
			msg: &storagepb.BidiReadObjectResponse{
				ObjectDataRanges: []*storagepb.ObjectRangeData{
					{
						ChecksummedData: &storagepb.ChecksummedData{
							Crc32C: &helloWorldCRC,
						},
						ReadRange: &storagepb.ReadRange{ReadId: 1},
					},
				},
			},
			databufs: mem.BufferSlice{
				mem.SliceBuffer([]byte("prefix hello")),
				mem.SliceBuffer([]byte(" world diff message")),
				mem.SliceBuffer([]byte("suffix")),
			},
			dataOffsets: map[int64]bufferSliceOffsets{
				1: {startBuf: 0, endBuf: 1, startOff: 7, endOff: 6},
			},
			wantErrs: map[int64]string{},
		},
		{
			desc: "multiple buffers incorrect checksum",
			msg: &storagepb.BidiReadObjectResponse{
				ObjectDataRanges: []*storagepb.ObjectRangeData{
					{
						ChecksummedData: &storagepb.ChecksummedData{
							Crc32C: proto.Uint32(12345),
						},
						ReadRange: &storagepb.ReadRange{ReadId: 1},
					},
				},
			},
			databufs: mem.BufferSlice{
				mem.SliceBuffer([]byte("prefix_hello")),
				mem.SliceBuffer([]byte("_world_")),
				mem.SliceBuffer([]byte("suffix")),
			},
			dataOffsets: map[int64]bufferSliceOffsets{
				1: {startBuf: 0, endBuf: 1, startOff: 7, endOff: 6},
			},
			wantErrs: map[int64]string{
				1: "storage: checksum mismatch: bad CRC on chunk read: got",
			},
		},
		{
			desc: "startOff >= endOff empty segment",
			msg: &storagepb.BidiReadObjectResponse{
				ObjectDataRanges: []*storagepb.ObjectRangeData{
					{
						ChecksummedData: &storagepb.ChecksummedData{
							Crc32C: proto.Uint32(0),
						},
						ReadRange: &storagepb.ReadRange{ReadId: 1},
					},
				},
			},
			databufs: mem.BufferSlice{
				mem.SliceBuffer([]byte("hello world")),
			},
			dataOffsets: map[int64]bufferSliceOffsets{
				1: {startBuf: 0, endBuf: 0, startOff: 5, endOff: 5},
			},
			wantErrs: map[int64]string{},
		},
		{
			desc: "multiple ranges mix of results",
			msg: &storagepb.BidiReadObjectResponse{
				ObjectDataRanges: []*storagepb.ObjectRangeData{
					{
						ChecksummedData: &storagepb.ChecksummedData{
							Crc32C: &helloWorldCRC,
						},
						ReadRange: &storagepb.ReadRange{ReadId: 10},
					},
					{
						ChecksummedData: &storagepb.ChecksummedData{
							Crc32C: proto.Uint32(9999),
						},
						ReadRange: &storagepb.ReadRange{ReadId: 20},
					},
					{
						ReadRange: &storagepb.ReadRange{ReadId: 30},
					},
				},
			},
			databufs: mem.BufferSlice{
				mem.SliceBuffer([]byte("hello world")),
			},
			dataOffsets: map[int64]bufferSliceOffsets{
				10: {startBuf: 0, endBuf: 0, startOff: 0, endOff: 11},
				20: {startBuf: 0, endBuf: 0, startOff: 0, endOff: 11},
				30: {startBuf: 0, endBuf: 0, startOff: 0, endOff: 11},
			},
			wantErrs: map[int64]string{
				20: "storage: checksum mismatch: bad CRC on chunk read: got",
			},
		},
		{
			desc: "pre-existing errors are preserved",
			msg: &storagepb.BidiReadObjectResponse{
				ObjectDataRanges: []*storagepb.ObjectRangeData{
					{
						ChecksummedData: &storagepb.ChecksummedData{
							Crc32C: &helloWorldCRC,
						},
						ReadRange: &storagepb.ReadRange{ReadId: 10},
					},
				},
			},
			databufs: mem.BufferSlice{
				mem.SliceBuffer([]byte("hello world")),
			},
			dataOffsets: map[int64]bufferSliceOffsets{
				10: {startBuf: 0, endBuf: 0, startOff: 0, endOff: 11},
			},
			initialErrs: map[int64]error{
				99: fmt.Errorf("some other error"),
			},
			wantErrs: map[int64]string{
				99: "some other error",
				10: "",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.desc, func(t *testing.T) {
			decoder := &readResponseDecoder{
				msg:         tc.msg,
				databufs:    tc.databufs,
				dataOffsets: tc.dataOffsets,
				crcErrs:     tc.initialErrs,
			}

			decoder.verifyChecksums()

			if tc.wantErrs == nil {
				if decoder.crcErrs != nil {
					t.Errorf("expected crcErrs to be nil, got: %v", decoder.crcErrs)
				}
				return
			}

			// Count expected errors (we don't expect errors for empty strings in wantErrs, i.e. 10 is correct)
			var expectedCount int
			for _, wantSubstr := range tc.wantErrs {
				if wantSubstr != "" {
					expectedCount++
				}
			}

			var gotCount int
			for _, err := range decoder.crcErrs {
				if err != nil {
					gotCount++
				}
			}

			if gotCount != expectedCount {
				t.Errorf("mismatched error count: got %v, want %v", decoder.crcErrs, tc.wantErrs)
			}

			for readID, wantSubstr := range tc.wantErrs {
				err, ok := decoder.crcErrs[readID]
				if wantSubstr == "" {
					if ok && err != nil {
						t.Errorf("unexpected error for read ID %d: %v", readID, err)
					}
					continue
				}
				if !ok {
					t.Errorf("expected error for read ID %d, but none was found", readID)
					continue
				}
				if !strings.Contains(err.Error(), wantSubstr) {
					t.Errorf("read ID %d error message: got %q, want it to contain %q", readID, err.Error(), wantSubstr)
				}
			}
		})
	}
}

func TestBidiReadStreamSessionGracefulShutdown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	session := &bidiReadStreamSession{
		reqC:   make(chan *storagepb.BidiReadObjectRequest, 5),
		ctx:    ctx,
		cancel: cancel,
	}

	// Initial shutdown should close reqC and set manualShutdown.
	session.Shutdown()

	if !session.manualShutdown {
		t.Errorf("expected session.manualShutdown to be true")
	}

	select {
	case _, ok := <-session.reqC:
		if ok {
			t.Errorf("expected reqC to be closed")
		}
	default:
		t.Errorf("expected reqC to be closed and readable")
	}

	// Calling Shutdown again should be idempotent and not panic.
	session.Shutdown()
}

func TestGRPCReaderCloseDrainOnCompletion(t *testing.T) {
	var canceled bool
	mockCancel := func() {
		canceled = true
	}

	fakeStream := &fakeBidiReadObjectClient{}
	r := &gRPCReader{
		size:      100,
		seen:      100,
		finalized: true,
		cancel:    mockCancel,
		stream:    fakeStream,
		settings:  &settings{},
	}

	if err := r.Close(); err != nil {
		t.Fatalf("r.Close(): %v", err)
	}

	if !fakeStream.recvd {
		t.Errorf("expected stream.RecvMsg to be drained on completed read Close")
	}
	if !canceled {
		t.Errorf("expected cancel to be called")
	}
	if r.stream != nil {
		t.Errorf("expected r.stream to be nil after Close")
	}
}

func TestGRPCReadObjectReaderCloseDrainOnCompletion(t *testing.T) {
	var canceled bool
	mockCancel := func() {
		canceled = true
	}

	fakeStream := &fakeReadObjectClient{}
	r := &gRPCReadObjectReader{
		size:     100,
		seen:     100,
		cancel:   mockCancel,
		stream:   fakeStream,
		settings: &settings{},
	}

	if err := r.Close(); err != nil {
		t.Fatalf("r.Close(): %v", err)
	}

	if !fakeStream.recvd {
		t.Errorf("expected stream.RecvMsg to be drained on completed read Close")
	}
	if !canceled {
		t.Errorf("expected cancel to be called")
	}
}

type fakeBidiReadObjectClient struct {
	grpc.ClientStream
	recvd bool
}

func (f *fakeBidiReadObjectClient) Context() context.Context {
	return context.Background()
}

func (f *fakeBidiReadObjectClient) RecvMsg(m interface{}) error {
	f.recvd = true
	return io.EOF
}

func (f *fakeBidiReadObjectClient) Send(*storagepb.BidiReadObjectRequest) error {
	return nil
}

func (f *fakeBidiReadObjectClient) Recv() (*storagepb.BidiReadObjectResponse, error) {
	f.recvd = true
	return nil, io.EOF
}

func (f *fakeBidiReadObjectClient) CloseSend() error {
	return nil
}

type fakeReadObjectClient struct {
	grpc.ClientStream
	recvd bool
	msgs  []mem.BufferSlice
}

func (f *fakeReadObjectClient) Context() context.Context {
	return context.Background()
}

func (f *fakeReadObjectClient) RecvMsg(m interface{}) error {
	f.recvd = true
	if len(f.msgs) > 0 {
		dst, ok := m.(*mem.BufferSlice)
		if !ok {
			return fmt.Errorf("unexpected RecvMsg target %T", m)
		}
		*dst = f.msgs[0]
		f.msgs = f.msgs[1:]
		return nil
	}
	return io.EOF
}

func (f *fakeReadObjectClient) Recv() (*storagepb.ReadObjectResponse, error) {
	f.recvd = true
	return nil, io.EOF
}

func TestRangeReaderRemain(t *testing.T) {
	const size = 100
	for _, tc := range []struct {
		desc        string
		startOffset int64
		length      int64
		want        int64
	}{
		{desc: "entire object", startOffset: 0, length: -1, want: size},
		{desc: "entire object with exact length", startOffset: 0, length: size, want: size},
		{desc: "prefix", startOffset: 0, length: 10, want: 10},
		{desc: "range in the middle", startOffset: 40, length: 20, want: 20},
		{desc: "range in the middle with length larger than offset", startOffset: 10, length: 30, want: 30},
		{desc: "range in the middle with offset larger than length", startOffset: 60, length: 10, want: 10},
		{desc: "range ending exactly at end of object", startOffset: 60, length: 40, want: 40},
		{desc: "length past end of object", startOffset: 60, length: 80, want: 40},
		{desc: "length larger than object", startOffset: 60, length: 2 * size, want: 40},
		{desc: "rest of object from offset", startOffset: 60, length: -1, want: 40},
		{desc: "zero length", startOffset: 60, length: 0, want: 0},
		{desc: "offset at end of object", startOffset: size, length: 10, want: 0},
		{desc: "offset past end of object", startOffset: size + 10, length: 10, want: 0},
		{desc: "offset past end of object, rest of object", startOffset: size + 10, length: -1, want: 0},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			if got := rangeReaderRemain(size, tc.startOffset, tc.length); got != tc.want {
				t.Errorf("rangeReaderRemain(%d, %d, %d) = %d, want %d", size, tc.startOffset, tc.length, got, tc.want)
			}
		})
	}
}

// TestRangeReaderRemainLargeObject covers fixed-size range reads deep into a
// multi-GiB object.
func TestRangeReaderRemainLargeObject(t *testing.T) {
	const (
		size   = 4 * 1024 * MiB
		length = 16 * MiB
	)
	for _, offset := range []int64{0, length, 2214592512, 3338665984, size - length} {
		if got := rangeReaderRemain(size, offset, length); got != length {
			t.Errorf("rangeReaderRemain(%d, %d, %d) = %d, want %d", int64(size), offset, int64(length), got, int64(length))
		}
	}
}

// authCredentialsOptions returns the option.WithAuthCredentials options in opts.
func authCredentialsOptions(opts []option.ClientOption) []option.ClientOption {
	credsOptType := reflect.TypeOf(option.WithAuthCredentials(nil))
	var matched []option.ClientOption
	for _, o := range opts {
		if reflect.TypeOf(o) == credsOptType {
			matched = append(matched, o)
		}
	}
	return matched
}

func TestNewGRPCStorageClient_AuthTracingCustomCredentials(t *testing.T) {
	ctx := context.Background()
	t.Setenv(storageOtelTracingDevVar, "true")
	t.Setenv("STORAGE_EMULATOR_HOST", "")
	t.Setenv("STORAGE_EMULATOR_HOST_GRPC", "")
	// Keep the test hermetic: skip DirectPath and GCE metadata probing.
	t.Setenv(directPathDisableEnvVar, "true")

	baseProvider := &staticAuthTokenProvider{token: &auth.Token{Value: "fake-token"}}
	baseCreds := &auth.Credentials{TokenProvider: baseProvider}
	client, err := newGRPCStorageClient(ctx,
		withClientOptions(
			option.WithAuthCredentials(baseCreds),
			WithDisabledClientMetrics(),
		),
	)
	if err != nil {
		t.Fatalf("newGRPCStorageClient: %v", err)
	}
	defer client.Close()

	if got := len(authCredentialsOptions(client.settings.clientOption)); got != 2 {
		t.Errorf("got %d WithAuthCredentials options, want 2 (caller's and traced)", got)
	}
	resolved, err := internaloption.AuthCreds(ctx, client.settings.clientOption)
	if err != nil {
		t.Fatalf("internaloption.AuthCreds: %v", err)
	}
	if resolved == baseCreds {
		t.Fatal("resolved credentials alias the caller's credentials; want a wrapped copy")
	}
	traced, ok := resolved.TokenProvider.(*tracedTokenProvider)
	if !ok {
		t.Fatalf("got resolved TokenProvider %T, want *tracedTokenProvider", resolved.TokenProvider)
	}
	if traced.base != auth.TokenProvider(baseProvider) {
		t.Errorf("got traced base TokenProvider %T, want the caller's provider", traced.base)
	}
	// Caller-owned credentials must not be mutated by client construction.
	if baseCreds.TokenProvider != auth.TokenProvider(baseProvider) {
		t.Errorf("caller-owned credentials were mutated: got TokenProvider %T, want %T", baseCreds.TokenProvider, baseProvider)
	}
}

func TestNewGRPCStorageClient_AuthTracingWithoutAuthentication(t *testing.T) {
	ctx := context.Background()
	t.Setenv(storageOtelTracingDevVar, "true")
	t.Setenv("STORAGE_EMULATOR_HOST", "")
	t.Setenv("STORAGE_EMULATOR_HOST_GRPC", "")

	client, err := newGRPCStorageClient(ctx,
		withClientOptions(
			option.WithoutAuthentication(),
			option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())),
			WithDisabledClientMetrics(),
		),
	)
	if err != nil {
		t.Fatalf("newGRPCStorageClient: %v", err)
	}
	defer client.Close()

	if got := len(authCredentialsOptions(client.settings.clientOption)); got != 0 {
		t.Errorf("got %d WithAuthCredentials options, want 0 with WithoutAuthentication", got)
	}
}

type trackingBuffer struct {
	mem.Buffer
	frees *int
}

func (b *trackingBuffer) Free() {
	*b.frees++
	b.Buffer.Free()
}

type errWriter struct {
	err error
}

func (w errWriter) Write([]byte) (int, error) {
	return 0, w.err
}

type shortWriter struct {
	limit int
}

func (w shortWriter) Write(p []byte) (int, error) {
	if len(p) <= w.limit {
		return len(p), nil
	}
	return w.limit, nil
}

func TestGRPCReader_WriteToErrorClearsCurrMsg(t *testing.T) {
	wantErr := errors.New("downstream write failed")
	data := []byte("hello world")

	newTrackedBidiReader := func(b []byte) (*gRPCReader, *int) {
		var frees int
		buf := &trackingBuffer{Buffer: mem.SliceBuffer(b), frees: &frees}
		r := &gRPCReader{
			size:      int64(len(b)),
			finalized: true,
			stream:    &fakeBidiReadObjectClient{},
			currMsg: &readResponseDecoder{
				databufs: mem.BufferSlice{buf},
				dataOffsets: map[int64]bufferSliceOffsets{
					defaultReadID: {startBuf: 0, startOff: 0, currBuf: 0, currOff: 0, endBuf: 0, endOff: uint64(len(b))},
				},
			},
			settings: &settings{},
		}
		return r, &frees
	}

	newTrackedReadObjectReader := func(b []byte) (*gRPCReadObjectReader, *int) {
		var frees int
		buf := &trackingBuffer{Buffer: mem.SliceBuffer(b), frees: &frees}
		r := &gRPCReadObjectReader{
			size:   int64(len(b)),
			stream: &fakeReadObjectClient{},
			currMsg: &readObjectResponseDecoder{
				databufs: mem.BufferSlice{buf},
				dataOffsets: bufferSliceOffsetsReadObject{
					startBuf: 0, startOff: 0, currBuf: 0, currOff: 0, endBuf: 0, endOff: uint64(len(b)),
				},
			},
			settings: &settings{},
		}
		return r, &frees
	}

	type readWriterTo interface {
		io.Reader
		io.WriterTo
	}
	assertStickyWriteErr := func(t *testing.T, r readWriterTo, currMsgCleared bool, frees *int, want error) {
		t.Helper()
		if !currMsgCleared {
			t.Fatal("r.currMsg != nil after WriteTo error")
		}
		if *frees != 1 {
			t.Fatalf("buffer Free count = %d, want 1", *frees)
		}
		// Subsequent Read and WriteTo must return the sticky write error and not double-free.
		if _, err := r.Read(make([]byte, 8)); !errors.Is(err, want) {
			t.Fatalf("subsequent Read() err = %v, want %v", err, want)
		}
		if _, err := r.WriteTo(io.Discard); !errors.Is(err, want) {
			t.Fatalf("subsequent WriteTo() err = %v, want %v", err, want)
		}
		if *frees != 1 {
			t.Fatalf("buffer Free count after subsequent calls = %d, want 1", *frees)
		}
	}

	t.Run("bidi_reader", func(t *testing.T) {
		r, frees := newTrackedBidiReader(data)
		if _, err := r.WriteTo(errWriter{err: wantErr}); !errors.Is(err, wantErr) {
			t.Fatalf("WriteTo() err = %v, want %v", err, wantErr)
		}
		assertStickyWriteErr(t, r, r.currMsg == nil, frees, wantErr)
	})

	t.Run("read_object_reader", func(t *testing.T) {
		r, frees := newTrackedReadObjectReader(data)
		if _, err := r.WriteTo(errWriter{err: wantErr}); !errors.Is(err, wantErr) {
			t.Fatalf("WriteTo() err = %v, want %v", err, wantErr)
		}
		assertStickyWriteErr(t, r, r.currMsg == nil, frees, wantErr)
	})

	t.Run("read_object_reader_recv_msg", func(t *testing.T) {
		var frees int
		content := []byte("received via stream")
		var inner []byte
		inner = protowire.AppendTag(inner, checksummedDataContentFieldReadObject, protowire.BytesType)
		inner = protowire.AppendBytes(inner, content)
		var wire []byte
		wire = protowire.AppendTag(wire, checksummedDataFieldReadObject, protowire.BytesType)
		wire = protowire.AppendBytes(wire, inner)

		buf := &trackingBuffer{Buffer: mem.SliceBuffer(wire), frees: &frees}
		r := &gRPCReadObjectReader{
			size:     int64(len(content)),
			stream:   &fakeReadObjectClient{msgs: []mem.BufferSlice{{buf}}},
			settings: &settings{},
		}

		if _, err := r.WriteTo(errWriter{err: wantErr}); !errors.Is(err, wantErr) {
			t.Fatalf("WriteTo() err = %v, want %v", err, wantErr)
		}
		assertStickyWriteErr(t, r, r.currMsg == nil, &frees, wantErr)
	})

	t.Run("short_write_without_error", func(t *testing.T) {
		for _, limit := range []int{0, 3} {
			t.Run(fmt.Sprintf("limit=%d", limit), func(t *testing.T) {
				bidiReader, bidiFrees := newTrackedBidiReader(data)
				if n, err := bidiReader.WriteTo(shortWriter{limit: limit}); !errors.Is(err, io.ErrShortWrite) || n != int64(limit) {
					t.Fatalf("bidi WriteTo(limit=%d) = (%d, %v), want (%d, io.ErrShortWrite)", limit, n, err, limit)
				}
				assertStickyWriteErr(t, bidiReader, bidiReader.currMsg == nil, bidiFrees, io.ErrShortWrite)

				roReader, roFrees := newTrackedReadObjectReader(data)
				if n, err := roReader.WriteTo(shortWriter{limit: limit}); !errors.Is(err, io.ErrShortWrite) || n != int64(limit) {
					t.Fatalf("readObject WriteTo(limit=%d) = (%d, %v), want (%d, io.ErrShortWrite)", limit, n, err, limit)
				}
				assertStickyWriteErr(t, roReader, roReader.currMsg == nil, roFrees, io.ErrShortWrite)
			})
		}
	})
}

func TestGRPCReader_ReadClearsCurrMsgWhenDone(t *testing.T) {
	data := []byte("hello world")
	goodCRC := crc32.Checksum(data, crc32cTable)
	badCRC := goodCRC ^ 1

	newTrackedBidiReader := func(size int64, wantCRC uint32) (*gRPCReader, *int) {
		var frees int
		buf := &trackingBuffer{Buffer: mem.SliceBuffer(data), frees: &frees}
		r := &gRPCReader{
			size:            size,
			finalized:       true,
			stream:          &fakeBidiReadObjectClient{},
			wantChunkCRC:    wantCRC,
			chunkCRCPresent: true,
			currMsg: &readResponseDecoder{
				databufs: mem.BufferSlice{buf},
				dataOffsets: map[int64]bufferSliceOffsets{
					defaultReadID: {startBuf: 0, startOff: 0, currBuf: 0, currOff: 0, endBuf: 0, endOff: uint64(len(data))},
				},
			},
			settings: &settings{},
		}
		return r, &frees
	}

	newTrackedReadObjectReader := func(size int64, wantCRC uint32) (*gRPCReadObjectReader, *int) {
		var frees int
		buf := &trackingBuffer{Buffer: mem.SliceBuffer(data), frees: &frees}
		r := &gRPCReadObjectReader{
			size:            size,
			stream:          &fakeReadObjectClient{},
			wantChunkCRC:    wantCRC,
			chunkCRCPresent: true,
			currMsg: &readObjectResponseDecoder{
				databufs: mem.BufferSlice{buf},
				dataOffsets: bufferSliceOffsetsReadObject{
					startBuf: 0, startOff: 0, currBuf: 0, currOff: 0, endBuf: 0, endOff: uint64(len(data)),
				},
			},
			settings: &settings{},
		}
		return r, &frees
	}

	assertClearedAndEOF := func(t *testing.T, r io.Reader, currMsgCleared bool, frees *int) {
		t.Helper()
		if !currMsgCleared {
			t.Fatal("r.currMsg != nil after Read finished message")
		}
		if *frees != 1 {
			t.Fatalf("buffer Free count = %d, want 1", *frees)
		}
		// Subsequent Read must return io.EOF and not double-free the buffer.
		if _, err := r.Read(make([]byte, len(data))); !errors.Is(err, io.EOF) {
			t.Fatalf("subsequent Read() err = %v, want io.EOF", err)
		}
		if *frees != 1 {
			t.Fatalf("buffer Free count after subsequent Read = %d, want 1", *frees)
		}
	}

	t.Run("bidi_reader_success", func(t *testing.T) {
		r, frees := newTrackedBidiReader(int64(len(data)), goodCRC)
		out := make([]byte, len(data))
		n, err := r.Read(out)
		if err != nil || n != len(data) || !bytes.Equal(out, data) {
			t.Fatalf("Read() = (%d, %q, %v), want (%d, %q, nil)", n, out[:n], err, len(data), data)
		}
		assertClearedAndEOF(t, r, r.currMsg == nil, frees)
	})

	t.Run("read_object_reader_success", func(t *testing.T) {
		r, frees := newTrackedReadObjectReader(int64(len(data)), goodCRC)
		out := make([]byte, len(data))
		n, err := r.Read(out)
		if err != nil || n != len(data) || !bytes.Equal(out, data) {
			t.Fatalf("Read() = (%d, %q, %v), want (%d, %q, nil)", n, out[:n], err, len(data), data)
		}
		assertClearedAndEOF(t, r, r.currMsg == nil, frees)
	})

	t.Run("bidi_reader_chunk_crc_error", func(t *testing.T) {
		r, frees := newTrackedBidiReader(int64(len(data))+1, badCRC)
		out := make([]byte, len(data))
		n, err := r.Read(out)
		if !errors.Is(err, errChecksumMismatch) || n != len(data) {
			t.Fatalf("Read() = (%d, %v), want (%d, errChecksumMismatch)", n, err, len(data))
		}
		assertClearedAndEOF(t, r, r.currMsg == nil, frees)
	})

	t.Run("read_object_reader_chunk_crc_error", func(t *testing.T) {
		r, frees := newTrackedReadObjectReader(int64(len(data))+1, badCRC)
		out := make([]byte, len(data))
		n, err := r.Read(out)
		if !errors.Is(err, errChecksumMismatch) || n != len(data) {
			t.Fatalf("Read() = (%d, %v), want (%d, errChecksumMismatch)", n, err, len(data))
		}
		assertClearedAndEOF(t, r, r.currMsg == nil, frees)
	})
}

func TestReadDecoders_ContentEndsAtBufferBoundary(t *testing.T) {
	// Build a ChecksummedData wire payload where Crc32C precedes Content so Content
	// terminates at the exact end of the final mem.BufferSlice (endBuf == len(databufs), endOff == 0).
	buildChecksummedDataWire := func(content []byte, crc uint32) []byte {
		var inner []byte
		inner = protowire.AppendTag(inner, checksummedDataCRC32CField, protowire.Fixed32Type)
		inner = protowire.AppendFixed32(inner, crc)
		inner = protowire.AppendTag(inner, checksummedDataContentField, protowire.BytesType)
		inner = protowire.AppendBytes(inner, content)
		return inner
	}

	splitIntoTrackedBufs := func(raw []byte, chunkSize int, frees *int) mem.BufferSlice {
		var slice mem.BufferSlice
		for i := 0; i < len(raw); i += chunkSize {
			end := min(i+chunkSize, len(raw))
			chunk := append([]byte(nil), raw[i:end]...)
			slice = append(slice, &trackingBuffer{Buffer: mem.SliceBuffer(chunk), frees: frees})
		}
		return slice
	}

	newDecodedReadObject := func(t *testing.T, wire []byte) (*readObjectResponseDecoder, *int, int) {
		t.Helper()
		var frees int
		databufs := splitIntoTrackedBufs(wire, 4, &frees)
		dec := &readObjectResponseDecoder{databufs: databufs}
		if err := dec.readFullObjectResponse(); err != nil {
			t.Fatalf("readFullObjectResponse: %v", err)
		}
		return dec, &frees, len(databufs)
	}

	newDecodedBidiReader := func(t *testing.T, wire []byte, size int64, wantCRC uint32, checkChunkCRC bool) (*gRPCReader, *int, int) {
		t.Helper()
		var frees int
		databufs := splitIntoTrackedBufs(wire, 4, &frees)
		dec := &readResponseDecoder{databufs: databufs}
		if err := dec.readFullObjectResponse(); err != nil {
			t.Fatalf("readFullObjectResponse: %v", err)
		}
		return &gRPCReader{
			size:            size,
			finalized:       checkChunkCRC,
			stream:          &fakeBidiReadObjectClient{},
			currMsg:         dec,
			wantChunkCRC:    wantCRC,
			chunkCRCPresent: checkChunkCRC,
			settings:        &settings{},
		}, &frees, len(databufs)
	}

	content := []byte("exact-boundary-payload")
	wantCRC := crc32.Checksum(content, crc32cTable)

	// ReadObjectResponse: field 1 = ChecksummedData.
	var readObjWire []byte
	readObjWire = protowire.AppendTag(readObjWire, checksummedDataFieldReadObject, protowire.BytesType)
	readObjWire = protowire.AppendBytes(readObjWire, buildChecksummedDataWire(content, wantCRC))

	// BidiReadObjectResponse: field 6 = ObjectRangeData { field 2 = ReadRange{read_id=1}, field 1 = ChecksummedData }.
	var rrWire []byte
	rrWire = protowire.AppendTag(rrWire, 3, protowire.VarintType) // ReadRange.read_id = field 3
	rrWire = protowire.AppendVarint(rrWire, defaultReadID)
	var ordWire []byte
	ordWire = protowire.AppendTag(ordWire, readRangeField, protowire.BytesType)
	ordWire = protowire.AppendBytes(ordWire, rrWire)
	ordWire = protowire.AppendTag(ordWire, checksummedDataField, protowire.BytesType)
	ordWire = protowire.AppendBytes(ordWire, buildChecksummedDataWire(content, wantCRC))
	var bidiWire []byte
	bidiWire = protowire.AppendTag(bidiWire, objectRangeDataField, protowire.BytesType)
	bidiWire = protowire.AppendBytes(bidiWire, ordWire)

	t.Run("readObjectResponseDecoder_Read", func(t *testing.T) {
		dec, frees, wantFrees := newDecodedReadObject(t, readObjWire)
		if dec.dataOffsets.endBuf != wantFrees || dec.dataOffsets.endOff != 0 {
			t.Fatalf("unexpected end offsets: got (%d, %d), want (%d, 0)", dec.dataOffsets.endBuf, dec.dataOffsets.endOff, wantFrees)
		}

		var got []byte
		var gotCRC uint32
		buf := make([]byte, 3)
		for i := 0; !dec.done; i++ {
			if i > len(content)+1 {
				t.Fatalf("readAndUpdateCRC did not finish after %d iterations", i)
			}
			n := dec.readAndUpdateCRC(buf, func(b []byte) { gotCRC = crc32.Update(gotCRC, crc32cTable, b) })
			if n == 0 && !dec.done {
				t.Fatal("readAndUpdateCRC returned 0 bytes with dec.done == false")
			}
			got = append(got, buf[:n]...)
		}
		if !bytes.Equal(got, content) {
			t.Errorf("content = %q, want %q", got, content)
		}
		if gotCRC != wantCRC {
			t.Errorf("crc = %d, want %d", gotCRC, wantCRC)
		}
		if *frees != wantFrees {
			t.Errorf("buffer frees = %d, want %d", *frees, wantFrees)
		}
	})

	t.Run("readObjectResponseDecoder_WriteTo", func(t *testing.T) {
		dec, frees, wantFrees := newDecodedReadObject(t, readObjWire)

		var out bytes.Buffer
		var gotCRC uint32
		n, err := dec.writeToAndUpdateCRC(&out, func(b []byte) { gotCRC = crc32.Update(gotCRC, crc32cTable, b) })
		if err != nil {
			t.Fatalf("writeToAndUpdateCRC: %v", err)
		}
		if n != int64(len(content)) || !bytes.Equal(out.Bytes(), content) {
			t.Errorf("written = %d (%q), want %d (%q)", n, out.Bytes(), len(content), content)
		}
		if !dec.done {
			t.Error("dec.done = false, want true")
		}
		if gotCRC != wantCRC {
			t.Errorf("crc = %d, want %d", gotCRC, wantCRC)
		}
		if *frees != wantFrees {
			t.Errorf("buffer frees = %d, want %d", *frees, wantFrees)
		}
	})

	t.Run("readResponseDecoder_Read", func(t *testing.T) {
		r, frees, wantFrees := newDecodedBidiReader(t, bidiWire, int64(len(content)), wantCRC, true)
		off := r.currMsg.dataOffsets[defaultReadID]
		if off.endBuf != wantFrees || off.endOff != 0 {
			t.Fatalf("unexpected end offsets: got (%d, %d), want (%d, 0)", off.endBuf, off.endOff, wantFrees)
		}

		var got []byte
		buf := make([]byte, 3)
		for i := 0; i <= len(content)+1; i++ {
			n, err := r.Read(buf)
			got = append(got, buf[:n]...)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("gRPCReader.Read: %v", err)
			}
			if n == 0 {
				t.Fatal("gRPCReader.Read returned (0, nil)")
			}
			if i == len(content)+1 {
				t.Fatalf("gRPCReader.Read did not reach EOF after %d iterations", i)
			}
		}
		if !bytes.Equal(got, content) {
			t.Errorf("content = %q, want %q", got, content)
		}
		if r.currMsg != nil {
			t.Error("r.currMsg != nil after Read finished message")
		}
		if *frees != wantFrees {
			t.Errorf("buffer frees = %d, want %d", *frees, wantFrees)
		}
	})

	t.Run("readResponseDecoder_WriteTo", func(t *testing.T) {
		r, frees, wantFrees := newDecodedBidiReader(t, bidiWire, int64(len(content)), wantCRC, true)

		var out bytes.Buffer
		n, err := r.WriteTo(&out)
		if err != nil {
			t.Fatalf("gRPCReader.WriteTo: %v", err)
		}
		if n != int64(len(content)) || !bytes.Equal(out.Bytes(), content) {
			t.Errorf("written = %d (%q), want %d (%q)", n, out.Bytes(), len(content), content)
		}
		if r.currMsg != nil {
			t.Error("r.currMsg != nil after WriteTo finished message")
		}
		if *frees != wantFrees {
			t.Errorf("buffer frees = %d, want %d", *frees, wantFrees)
		}
	})

	t.Run("empty_content_at_buffer_end", func(t *testing.T) {
		var emptyReadObj []byte
		emptyReadObj = protowire.AppendTag(emptyReadObj, checksummedDataFieldReadObject, protowire.BytesType)
		emptyReadObj = protowire.AppendBytes(emptyReadObj, buildChecksummedDataWire(nil, 0))

		var emptyORD []byte
		emptyORD = protowire.AppendTag(emptyORD, readRangeField, protowire.BytesType)
		emptyORD = protowire.AppendBytes(emptyORD, rrWire)
		emptyORD = protowire.AppendTag(emptyORD, checksummedDataField, protowire.BytesType)
		emptyORD = protowire.AppendBytes(emptyORD, buildChecksummedDataWire(nil, 0))
		var emptyBidi []byte
		emptyBidi = protowire.AppendTag(emptyBidi, objectRangeDataField, protowire.BytesType)
		emptyBidi = protowire.AppendBytes(emptyBidi, emptyORD)

		t.Run("readObjectResponseDecoder_Read", func(t *testing.T) {
			dec, frees, wantFrees := newDecodedReadObject(t, emptyReadObj)
			if n := dec.readAndUpdateCRC(make([]byte, 4), func([]byte) {}); n != 0 {
				t.Errorf("readAndUpdateCRC = %d, want 0", n)
			}
			if !dec.done {
				t.Error("dec.done = false, want true")
			}
			if *frees != wantFrees {
				t.Errorf("buffer frees = %d, want %d", *frees, wantFrees)
			}
		})

		t.Run("readObjectResponseDecoder_WriteTo", func(t *testing.T) {
			dec, frees, wantFrees := newDecodedReadObject(t, emptyReadObj)
			var out bytes.Buffer
			if n, err := dec.writeToAndUpdateCRC(&out, func([]byte) {}); err != nil || n != 0 {
				t.Errorf("writeToAndUpdateCRC = (%d, %v), want (0, nil)", n, err)
			}
			if !dec.done {
				t.Error("dec.done = false, want true")
			}
			if *frees != wantFrees {
				t.Errorf("buffer frees = %d, want %d", *frees, wantFrees)
			}
		})

		t.Run("readResponseDecoder_Read", func(t *testing.T) {
			r, frees, wantFrees := newDecodedBidiReader(t, emptyBidi, 1, 0, false)
			if n, err := r.Read(make([]byte, 4)); err != nil || n != 0 {
				t.Errorf("bidi Read = (%d, %v), want (0, nil)", n, err)
			}
			if r.currMsg != nil {
				t.Error("r.currMsg != nil after empty content Read")
			}
			if *frees != wantFrees {
				t.Errorf("bidi Read buffer frees = %d, want %d", *frees, wantFrees)
			}
		})

		t.Run("readResponseDecoder_WriteTo", func(t *testing.T) {
			r, frees, wantFrees := newDecodedBidiReader(t, emptyBidi, 1, 0, false)
			var out bytes.Buffer
			if n, err := r.WriteTo(&out); err != nil || n != 0 {
				t.Errorf("bidi WriteTo = (%d, %v), want (0, nil)", n, err)
			}
			if r.currMsg != nil {
				t.Error("r.currMsg != nil after empty content WriteTo")
			}
			if *frees != wantFrees {
				t.Errorf("bidi WriteTo buffer frees = %d, want %d", *frees, wantFrees)
			}
		})

		t.Run("empty_databufs", func(t *testing.T) {
			// Empty databufs should mark done = true so callers never spin.
			roRead := &readObjectResponseDecoder{}
			if n := roRead.readAndUpdateCRC(make([]byte, 4), func([]byte) {}); n != 0 || !roRead.done {
				t.Errorf("readObjectResponseDecoder.readAndUpdateCRC = (%d, done=%v), want (0, true)", n, roRead.done)
			}
			roWrite := &readObjectResponseDecoder{}
			if n, err := roWrite.writeToAndUpdateCRC(io.Discard, func([]byte) {}); err != nil || n != 0 || !roWrite.done {
				t.Errorf("readObjectResponseDecoder.writeToAndUpdateCRC = (%d, %v, done=%v), want (0, nil, true)", n, err, roWrite.done)
			}

			bidiRead := &readResponseDecoder{}
			if n, found := bidiRead.readAndUpdateCRC(make([]byte, 4), defaultReadID, func([]byte) {}); n != 0 || found || !bidiRead.done {
				t.Errorf("readResponseDecoder.readAndUpdateCRC = (%d, found=%v, done=%v), want (0, false, true)", n, found, bidiRead.done)
			}
			bidiWrite := &readResponseDecoder{}
			if n, found, err := bidiWrite.writeToAndUpdateCRC(io.Discard, defaultReadID, func([]byte) {}); err != nil || n != 0 || found || !bidiWrite.done {
				t.Errorf("readResponseDecoder.writeToAndUpdateCRC = (%d, found=%v, %v, done=%v), want (0, false, nil, true)", n, found, err, bidiWrite.done)
			}
		})
	})
}

// TestGRPCReadReopenPinsGeneration checks that once a read learns the object
// generation, streams opened later request that generation, and that a
// generation set by the user is always used.
func TestGRPCReadReopenPinsGeneration(t *testing.T) {
	data := []byte("0123456789abcdef0123456789abcdef")

	for _, tc := range []struct {
		name string
		bidi bool
		// userGen is the generation set on the ObjectHandle, or 0 for none.
		userGen int64
		read    func(ctx context.Context, o *ObjectHandle) ([]byte, error)
	}{
		{
			name: "ReadObject",
			read: readObject,
		},
		{
			name: "BidiReadObject",
			bidi: true,
			read: readObject,
		},
		{
			name: "MultiRangeDownloader",
			bidi: true,
			read: readWithMRD,
		},
		{
			name:    "ReadObjectUserGeneration",
			userGen: 3,
			read:    readObject,
		},
		{
			name:    "BidiReadObjectUserGeneration",
			bidi:    true,
			userGen: 3,
			read:    readObject,
		},
		{
			name:    "MultiRangeDownloaderUserGeneration",
			bidi:    true,
			userGen: 3,
			read:    readWithMRD,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := &generationServer{data: data, failFirst: true}
			client := newBufconnGRPCClient(t, srv)
			client.tc.(*grpcStorageClient).config.grpcBidiReads = tc.bidi
			client.SetRetry(WithBackoff(gax.Backoff{Initial: 10 * time.Millisecond}))

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			o := client.Bucket("test-bucket").Object("test-object")
			if tc.userGen != 0 {
				o = o.Generation(tc.userGen)
			}
			got, err := tc.read(ctx, o)
			if err != nil {
				t.Fatalf("tc.read() = %v, want nil", err)
			}
			if !bytes.Equal(got, data) {
				t.Errorf("tc.read() data = %q, want %q", got, data)
			}

			wantFirst, wantLater := int64(0), int64(reopenTestGeneration)
			if tc.userGen != 0 {
				wantFirst, wantLater = tc.userGen, tc.userGen
			}
			gens := srv.gotGenerations()
			if len(gens) < 2 {
				t.Fatalf("server saw %d streams, want >= 2", len(gens))
			}
			if gens[0] != wantFirst {
				t.Errorf("stream 1 generation = %d, want %d", gens[0], wantFirst)
			}
			for i, gen := range gens[1:] {
				if gen != wantLater {
					t.Errorf("stream %d generation = %d, want %d", i+2, gen, wantLater)
				}
			}
		})
	}
}

func TestDefaultGRPCOptions_EmulatorEnvAndCustomEndpoint(t *testing.T) {
	// hasGRPCDialOpt relies on defaultGRPCOptions emitting at most one
	// WithGRPCDialOption (the insecure transport credentials option for
	// non-TLS emulator hosts).
	hasGRPCDialOpt := func(opts []option.ClientOption) bool {
		wantType := reflect.TypeOf(option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
		for _, o := range opts {
			if reflect.TypeOf(o) == wantType {
				return true
			}
		}
		return false
	}

	t.Run("emulator_http_uses_insecure", func(t *testing.T) {
		t.Setenv("STORAGE_EMULATOR_HOST_GRPC", "http://localhost:9000")
		opts := defaultGRPCOptions(nil)
		res, err := internaloption.NewUnsafeResolver(opts...)
		if err != nil {
			t.Fatalf("NewUnsafeResolver: %v", err)
		}
		if ep, err := res.ResolvedGRPCEndpoint(); err != nil || ep != "localhost:9000" {
			t.Errorf("ResolvedGRPCEndpoint = (%q, %v), want (%q, nil)", ep, err, "localhost:9000")
		}
		if !res.ResolvedWithoutAuthentication() {
			t.Error("ResolvedWithoutAuthentication = false, want true")
		}
		if !hasGRPCDialOpt(opts) {
			t.Error("expected insecure gRPC dial option for http:// emulator host")
		}
	})

	t.Run("emulator_https_preserves_tls", func(t *testing.T) {
		t.Setenv("STORAGE_EMULATOR_HOST_GRPC", "https://emulator.example.com:443")
		opts := defaultGRPCOptions(nil)
		res, err := internaloption.NewUnsafeResolver(opts...)
		if err != nil {
			t.Fatalf("NewUnsafeResolver: %v", err)
		}
		if ep, err := res.ResolvedGRPCEndpoint(); err != nil || ep != "emulator.example.com:443" {
			t.Errorf("ResolvedGRPCEndpoint = (%q, %v), want (%q, nil)", ep, err, "emulator.example.com:443")
		}
		if !res.ResolvedWithoutAuthentication() {
			t.Error("ResolvedWithoutAuthentication = false, want true")
		}
		if hasGRPCDialOpt(opts) {
			t.Error("unexpected insecure gRPC dial option for https:// emulator host")
		}
	})

	t.Run("custom_endpoint_overrides_emulator_env", func(t *testing.T) {
		t.Setenv("STORAGE_EMULATOR_HOST_GRPC", "http://localhost:9000")
		userOpts := []option.ClientOption{option.WithEndpoint("custom.example.com:443")}
		defaults := defaultGRPCOptions(userOpts)
		combined := append(defaults, userOpts...)
		res, err := internaloption.NewUnsafeResolver(combined...)
		if err != nil {
			t.Fatalf("NewUnsafeResolver: %v", err)
		}
		if ep, err := res.ResolvedGRPCEndpoint(); err != nil || ep != "custom.example.com:443" {
			t.Errorf("ResolvedGRPCEndpoint = (%q, %v), want (%q, nil)", ep, err, "custom.example.com:443")
		}
		if res.ResolvedWithoutAuthentication() {
			t.Error("ResolvedWithoutAuthentication = true, want false when custom endpoint is set")
		}
		if hasGRPCDialOpt(defaults) {
			t.Error("unexpected insecure gRPC dial option when custom endpoint is set")
		}
	})

	t.Run("custom_grpc_conn_overrides_emulator_env", func(t *testing.T) {
		t.Setenv("STORAGE_EMULATOR_HOST_GRPC", "http://localhost:9000")
		userOpts := []option.ClientOption{option.WithGRPCConn(&grpc.ClientConn{})}
		defaults := defaultGRPCOptions(userOpts)
		combined := append(defaults, userOpts...)
		res, err := internaloption.NewUnsafeResolver(combined...)
		if err != nil {
			t.Fatalf("NewUnsafeResolver: %v", err)
		}
		if res.ResolvedWithoutAuthentication() {
			t.Error("ResolvedWithoutAuthentication = true, want false when custom gRPC conn is set")
		}
		if hasGRPCDialOpt(defaults) {
			t.Error("unexpected insecure gRPC dial option when custom gRPC conn is set")
		}
	})

	t.Run("endpoint_resolution_error_fails_closed", func(t *testing.T) {
		t.Setenv("STORAGE_EMULATOR_HOST_GRPC", "http://localhost:9000")
		t.Setenv("GOOGLE_API_USE_MTLS_ENDPOINT", "always")
		userOpts := []option.ClientOption{option.WithUniverseDomain("custom.example.com")}
		userRes, err := internaloption.NewUnsafeResolver(userOpts...)
		if err != nil {
			t.Fatalf("NewUnsafeResolver(userOpts): %v", err)
		}
		if _, err := userRes.ResolvedGRPCEndpoint(); err == nil {
			t.Fatal("expected ResolvedGRPCEndpoint to fail for mTLS + custom universe domain")
		}
		defaults := defaultGRPCOptions(userOpts)
		res, err := internaloption.NewUnsafeResolver(defaults...)
		if err != nil {
			t.Fatalf("NewUnsafeResolver(defaults): %v", err)
		}
		if res.ResolvedWithoutAuthentication() {
			t.Error("ResolvedWithoutAuthentication = true, want false when endpoint resolution fails")
		}
		if hasGRPCDialOpt(defaults) {
			t.Error("unexpected insecure gRPC dial option when endpoint resolution fails")
		}
	})
}

func TestReadDecoders_MalformedPayloadsReturnError(t *testing.T) {
	// Helper to build a length-delimited field with an arbitrary (possibly invalid) length varint.
	appendRawLenField := func(b []byte, num protowire.Number, length uint64, payload []byte) []byte {
		b = protowire.AppendTag(b, num, protowire.BytesType)
		b = protowire.AppendVarint(b, length)
		return append(b, payload...)
	}

	// Helper to split a wire payload into 1-byte BufferSlice chunks so tag/varint
	// peeking, copying, and offset advancement cross buffer boundaries.
	splitWire := func(wire []byte) mem.BufferSlice {
		bufs := make(mem.BufferSlice, 0, len(wire))
		for i := range wire {
			bufs = append(bufs, mem.SliceBuffer(wire[i:i+1]))
		}
		return bufs
	}

	type malformedCase struct {
		name    string
		wire    []byte
		wantErr string
	}

	modes := []struct {
		name string
		bufs func([]byte) mem.BufferSlice
	}{
		{"single", func(w []byte) mem.BufferSlice { return mem.BufferSlice{mem.SliceBuffer(w)} }},
		{"split", splitWire},
	}

	runMalformedCases := func(prefix string, cases []malformedCase, decode func(mem.BufferSlice) error) {
		for _, tc := range cases {
			for _, mode := range modes {
				t.Run(prefix+"/"+mode.name+"/"+tc.name, func(t *testing.T) {
					err := decode(mode.bufs(tc.wire))
					if err == nil {
						t.Fatalf("readFullObjectResponse() = nil, want error containing %q", tc.wantErr)
					}
					if !strings.Contains(err.Error(), tc.wantErr) {
						t.Errorf("readFullObjectResponse() error = %q, want substring %q", err.Error(), tc.wantErr)
					}
				})
			}
		}
	}

	bidiCases := []malformedCase{
		{
			name:    "overflow_object_range_data_length",
			wire:    appendRawLenField(nil, objectRangeDataField, math.MaxUint64, []byte{1, 2}),
			wantErr: "ObjectRangeData length exceeds remaining data",
		},
		{
			name: "truncated_checksummed_data_in_object_range_data",
			wire: func() []byte {
				inner := appendRawLenField(nil, checksummedDataField, 100, []byte{1, 2})
				return appendRawLenField(nil, objectRangeDataField, uint64(len(inner)), inner)
			}(),
			wantErr: "ChecksummedData length exceeds ObjectRangeData",
		},
		{
			name: "truncated_content_bytes",
			wire: func() []byte {
				content := appendRawLenField(nil, checksummedDataContentField, 100, []byte("abc"))
				cd := appendRawLenField(nil, checksummedDataField, uint64(len(content)), content)
				return appendRawLenField(nil, objectRangeDataField, uint64(len(cd)), cd)
			}(),
			wantErr: "invalid BidiReadObjectResponse.ChecksummedData.Content",
		},
		{
			name:    "overflow_metadata_bytes_copy",
			wire:    appendRawLenField(nil, metadataField, math.MaxUint64, []byte{1}),
			wantErr: "invalid BidiReadObjectResponse.Metadata",
		},
		{
			name:    "truncated_metadata_bytes_copy",
			wire:    appendRawLenField(nil, metadataField, 50, []byte("short")),
			wantErr: "invalid BidiReadObjectResponse.Metadata",
		},
		{
			name: "checksummed_data_overruns_submessage_into_trailing_bytes",
			wire: func() []byte {
				// Content claims 6 bytes while ChecksummedData submessage is only 4 bytes;
				// trailing bytes exist in the outer buffer so databufs.Len() check alone would pass.
				content := appendRawLenField(nil, checksummedDataContentField, 6, []byte("ab"))
				cd := appendRawLenField(nil, checksummedDataField, uint64(len(content)), content)
				ord := appendRawLenField(nil, objectRangeDataField, uint64(len(cd)), cd)
				return append(ord, []byte("trailing")...)
			}(),
			wantErr: "ChecksummedData field exceeded submessage boundary",
		},
		{
			name: "checksummed_data_tag_at_submessage_boundary",
			wire: func() []byte {
				// A lone tag byte inside ChecksummedData with no value bytes before endOff.
				tagOnly := protowire.AppendTag(nil, checksummedDataContentField, protowire.BytesType)
				cd := appendRawLenField(nil, checksummedDataField, uint64(len(tagOnly)), tagOnly)
				ord := appendRawLenField(nil, objectRangeDataField, uint64(len(cd)), cd)
				return append(ord, []byte("trailing")...)
			}(),
			wantErr: "ChecksummedData field exceeded submessage boundary",
		},
		{
			name: "object_range_data_read_range_exceeds_submessage",
			wire: func() []byte {
				// ReadRange claims 6 bytes while ObjectRangeData submessage is only 4 bytes;
				// trailing bytes exist in the outer buffer so databufs.Len() check alone would pass.
				rr := appendRawLenField(nil, readRangeField, 6, []byte{0x18, 0x01})
				ord := appendRawLenField(nil, objectRangeDataField, uint64(len(rr)), rr)
				return append(ord, []byte{0x18, 0x02, 0x18, 0x03, 0x18, 0x04}...)
			}(),
			wantErr: "invalid ObjectDataRange.ReadRange",
		},
		{
			name: "object_range_data_overruns_submessage_into_trailing_bytes",
			wire: func() []byte {
				// Unknown bytes field claims 6 bytes while ObjectRangeData submessage is only 4 bytes.
				unk := appendRawLenField(nil, 99, 6, []byte{0x01, 0x02})
				ord := appendRawLenField(nil, objectRangeDataField, uint64(len(unk)), unk)
				return append(ord, []byte("trailing")...)
			}(),
			wantErr: "ObjectRangeData field exceeded submessage boundary",
		},
		{
			name: "object_range_data_tag_at_submessage_boundary",
			wire: func() []byte {
				// A lone tag byte inside ObjectRangeData with no value bytes before endOff.
				tagOnly := protowire.AppendTag(nil, rangeEndField, protowire.VarintType)
				ord := appendRawLenField(nil, objectRangeDataField, uint64(len(tagOnly)), tagOnly)
				return append(ord, []byte("trailing")...)
			}(),
			wantErr: "ObjectRangeData field exceeded submessage boundary",
		},
		{
			name: "invalid_unknown_field_in_object_range_data",
			wire: func() []byte {
				// Unsupported wire type (StartGroupType) inside ObjectRangeData.
				ord := protowire.AppendTag(nil, 99, protowire.StartGroupType)
				ord = append(ord, 0x00)
				return appendRawLenField(nil, objectRangeDataField, uint64(len(ord)), ord)
			}(),
			wantErr: "invalid field in BidiReadObjectResponse.ObjectDataRange",
		},
	}

	runMalformedCases("bidi", bidiCases, func(bufs mem.BufferSlice) error {
		return (&readResponseDecoder{databufs: bufs}).readFullObjectResponse()
	})

	readObjCases := []malformedCase{
		{
			name:    "overflow_checksummed_data_length",
			wire:    appendRawLenField(nil, checksummedDataFieldReadObject, math.MaxUint64, []byte{1, 2}),
			wantErr: "ChecksummedData length exceeds remaining data",
		},
		{
			name: "truncated_content_bytes",
			wire: func() []byte {
				content := appendRawLenField(nil, checksummedDataContentFieldReadObject, 100, []byte("abc"))
				return appendRawLenField(nil, checksummedDataFieldReadObject, uint64(len(content)), content)
			}(),
			wantErr: "invalid ReadObjectResponse.ChecksummedData.Content",
		},
		{
			name:    "overflow_metadata_bytes_copy",
			wire:    appendRawLenField(nil, metadataFieldReadObject, math.MaxUint64, []byte{1}),
			wantErr: "invalid ReadObjectResponse.Metadata",
		},
		{
			name:    "truncated_metadata_bytes_copy",
			wire:    appendRawLenField(nil, metadataFieldReadObject, 50, []byte("short")),
			wantErr: "invalid ReadObjectResponse.Metadata",
		},
		{
			name: "checksummed_data_overruns_submessage_into_trailing_bytes",
			wire: func() []byte {
				content := appendRawLenField(nil, checksummedDataContentFieldReadObject, 6, []byte("ab"))
				cd := appendRawLenField(nil, checksummedDataFieldReadObject, uint64(len(content)), content)
				return append(cd, []byte("trailing")...)
			}(),
			wantErr: "ChecksummedData field exceeded submessage boundary",
		},
		{
			name: "checksummed_data_tag_at_submessage_boundary",
			wire: func() []byte {
				tagOnly := protowire.AppendTag(nil, checksummedDataContentFieldReadObject, protowire.BytesType)
				cd := appendRawLenField(nil, checksummedDataFieldReadObject, uint64(len(tagOnly)), tagOnly)
				return append(cd, []byte("trailing")...)
			}(),
			wantErr: "ChecksummedData field exceeded submessage boundary",
		},
	}

	runMalformedCases("read_object", readObjCases, func(bufs mem.BufferSlice) error {
		return (&readObjectResponseDecoder{databufs: bufs}).readFullObjectResponse()
	})

	t.Run("bounds_guards", func(t *testing.T) {
		type boundsDecoder interface {
			peek() []byte
			copyNextBytes(int) []byte
			advanceOffset(uint64) error
		}
		bufs := splitWire([]byte("abcd"))
		decoders := []struct {
			name string
			dec  boundsDecoder
		}{
			{"bidi", &readResponseDecoder{databufs: bufs}},
			{"read_object", &readObjectResponseDecoder{databufs: bufs}},
		}
		for _, d := range decoders {
			t.Run(d.name, func(t *testing.T) {
				if got := d.dec.copyNextBytes(0); got != nil {
					t.Errorf("copyNextBytes(0) = %v, want nil", got)
				}
				if got := d.dec.copyNextBytes(-1); got != nil {
					t.Errorf("copyNextBytes(-1) = %v, want nil", got)
				}
				if got := d.dec.copyNextBytes(10); string(got) != "abcd" {
					t.Errorf("copyNextBytes(10) = %q, want %q", got, "abcd")
				}
				if err := d.dec.advanceOffset(math.MaxUint64); err == nil {
					t.Error("advanceOffset(MaxUint64) = nil, want error")
				}
				if err := d.dec.advanceOffset(4); err != nil {
					t.Fatalf("advanceOffset(4) = %v, want nil", err)
				}
				if got := d.dec.peek(); got != nil {
					t.Errorf("peek() at EOF = %v, want nil", got)
				}
				if got := d.dec.copyNextBytes(1); got != nil {
					t.Errorf("copyNextBytes(1) at EOF = %v, want nil", got)
				}
				if err := d.dec.advanceOffset(1); err == nil {
					t.Error("advanceOffset(1) at EOF = nil, want error")
				}
			})
		}
	})
}

func TestReadResponseDecoder_UnknownFieldInObjectRangeDataSkipped(t *testing.T) {
	var ord []byte
	ord = protowire.AppendTag(ord, 99, protowire.VarintType)
	ord = protowire.AppendVarint(ord, 42)
	var rr []byte
	rr = protowire.AppendTag(rr, 3, protowire.VarintType)
	rr = protowire.AppendVarint(rr, defaultReadID)
	ord = protowire.AppendTag(ord, readRangeField, protowire.BytesType)
	ord = protowire.AppendBytes(ord, rr)
	var wire []byte
	wire = protowire.AppendTag(wire, objectRangeDataField, protowire.BytesType)
	wire = protowire.AppendBytes(wire, ord)

	dec := &readResponseDecoder{databufs: mem.BufferSlice{mem.SliceBuffer(wire)}}
	if err := dec.readFullObjectResponse(); err != nil {
		t.Fatalf("readFullObjectResponse() err = %v, want nil", err)
	}
	ranges := dec.msg.GetObjectDataRanges()
	if len(ranges) != 1 {
		t.Fatalf("len(ObjectDataRanges) = %d, want 1", len(ranges))
	}
	if got := ranges[0].GetReadRange().GetReadId(); got != defaultReadID {
		t.Errorf("ReadRange.ReadId = %d, want %d", got, defaultReadID)
	}
}

func TestReadResponseDecoder_DuplicateReadIDReturnsError(t *testing.T) {
	tests := []struct {
		name string
		resp *storagepb.BidiReadObjectResponse
	}{
		{
			name: "both_with_content",
			resp: &storagepb.BidiReadObjectResponse{
				ObjectDataRanges: []*storagepb.ObjectRangeData{
					{
						ReadRange:       &storagepb.ReadRange{ReadId: defaultReadID},
						ChecksummedData: &storagepb.ChecksummedData{Content: []byte("first")},
					},
					{
						ReadRange:       &storagepb.ReadRange{ReadId: defaultReadID},
						ChecksummedData: &storagepb.ChecksummedData{Content: []byte("second")},
					},
				},
			},
		},
		{
			name: "second_without_content",
			resp: &storagepb.BidiReadObjectResponse{
				ObjectDataRanges: []*storagepb.ObjectRangeData{
					{
						ReadRange:       &storagepb.ReadRange{ReadId: defaultReadID},
						ChecksummedData: &storagepb.ChecksummedData{Content: []byte("first")},
					},
					{
						ReadRange: &storagepb.ReadRange{ReadId: defaultReadID},
						RangeEnd:  true,
					},
				},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			wire, err := proto.Marshal(tc.resp)
			if err != nil {
				t.Fatalf("proto.Marshal: %v", err)
			}
			dec := &readResponseDecoder{databufs: mem.BufferSlice{mem.SliceBuffer(wire)}}
			err = dec.readFullObjectResponse()
			if err == nil {
				t.Fatal("readFullObjectResponse() = nil, want duplicate read_id error")
			}
			if !strings.Contains(err.Error(), "duplicate read_id") {
				t.Errorf("readFullObjectResponse() error = %q, want substring %q", err.Error(), "duplicate read_id")
			}
		})
	}
}

// TestGRPCReadReopenNotFound checks that a NotFound error when opening or
// reopening a read is reported as ErrObjectNotExist.
func TestGRPCReadReopenNotFound(t *testing.T) {
	data := []byte("0123456789abcdef0123456789abcdef")

	for _, tc := range []struct {
		name         string
		bidi         bool
		notFoundFrom int
		read         func(ctx context.Context, o *ObjectHandle) ([]byte, error)
	}{
		{name: "ReadObject", notFoundFrom: 2, read: readObject},
		{name: "BidiReadObject", bidi: true, notFoundFrom: 2, read: readObject},
		{name: "MultiRangeDownloader", bidi: true, notFoundFrom: 2, read: readWithMRD},
		{name: "MultiRangeDownloaderOpen", bidi: true, notFoundFrom: 1, read: readWithMRD},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := &generationServer{
				data:         data,
				failFirst:    tc.notFoundFrom > 1,
				notFoundFrom: tc.notFoundFrom,
			}
			client := newBufconnGRPCClient(t, srv)
			client.tc.(*grpcStorageClient).config.grpcBidiReads = tc.bidi
			client.SetRetry(WithBackoff(gax.Backoff{Initial: 10 * time.Millisecond}))

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			_, err := tc.read(ctx, client.Bucket("test-bucket").Object("test-object"))
			if !errors.Is(err, ErrObjectNotExist) {
				t.Errorf("tc.read() = %v, want %v", err, ErrObjectNotExist)
			}
			if got := len(srv.gotGenerations()); got != tc.notFoundFrom {
				t.Errorf("server saw %d streams, want %d", got, tc.notFoundFrom)
			}
		})
	}
}

const reopenTestGeneration = 7

// generationServer serves object reads and records the generation requested
// by each stream. The object metadata always reports reopenTestGeneration.
type generationServer struct {
	storagepb.UnimplementedStorageServer
	data []byte
	// failFirst makes the first stream send only metadata and then fail
	// with a retryable error.
	failFirst bool
	// notFoundFrom makes streams at or after this 1-based attempt fail with
	// NotFound (0 never fails with NotFound).
	notFoundFrom int

	mu          sync.Mutex
	generations []int64
}

// recordStream records the generation requested by a new stream and returns
// the 1-based number of that stream.
func (s *generationServer) recordStream(gen int64) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.generations = append(s.generations, gen)
	return len(s.generations)
}

func (s *generationServer) gotGenerations() []int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.generations)
}

func (s *generationServer) metadata() *storagepb.Object {
	return &storagepb.Object{Size: int64(len(s.data)), Generation: reopenTestGeneration}
}

func (s *generationServer) ReadObject(req *storagepb.ReadObjectRequest, stream storagepb.Storage_ReadObjectServer) error {
	n := s.recordStream(req.GetGeneration())
	if s.notFoundFrom > 0 && n >= s.notFoundFrom {
		return status.Error(codes.NotFound, "object not found")
	}
	if n == 1 && s.failFirst {
		if err := stream.Send(&storagepb.ReadObjectResponse{Metadata: s.metadata()}); err != nil {
			return err
		}
		return status.Error(codes.Unavailable, "transient")
	}
	chunk := s.data[req.GetReadOffset():]
	crc := crc32.Checksum(chunk, crc32cTable)
	return stream.Send(&storagepb.ReadObjectResponse{
		Metadata:        s.metadata(),
		ChecksummedData: &storagepb.ChecksummedData{Content: chunk, Crc32C: &crc},
		ContentRange:    &storagepb.ContentRange{Start: req.GetReadOffset(), End: int64(len(s.data)), CompleteLength: int64(len(s.data))},
	})
}

func (s *generationServer) BidiReadObject(stream storagepb.Storage_BidiReadObjectServer) error {
	req, err := stream.Recv()
	if err != nil {
		return err
	}
	n := s.recordStream(req.GetReadObjectSpec().GetGeneration())
	if s.notFoundFrom > 0 && n >= s.notFoundFrom {
		return status.Error(codes.NotFound, "object not found")
	}
	if err := stream.Send(&storagepb.BidiReadObjectResponse{
		Metadata:   s.metadata(),
		ReadHandle: &storagepb.BidiReadHandle{Handle: []byte("handle")},
	}); err != nil {
		return err
	}
	if n == 1 && s.failFirst {
		// Wait for ranges from the MultiRangeDownloader before failing so
		// that it has pending work to resend on the new stream.
		if len(req.GetReadRanges()) == 0 {
			if _, err := stream.Recv(); err != nil {
				return err
			}
		}
		return status.Error(codes.Unavailable, "transient")
	}
	for {
		if err := sendBidiReadRanges(stream, s.data, req.GetReadRanges()); err != nil {
			return err
		}
		req, err = stream.Recv()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// readWithMRD reads all of an object's data with a MultiRangeDownloader.
func readWithMRD(ctx context.Context, o *ObjectHandle) ([]byte, error) {
	mrd, err := o.NewMultiRangeDownloader(ctx)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	var rangeErr error
	mrd.Add(&buf, 0, mrd.Attrs.Size, func(_, _ int64, err error) {
		rangeErr = err
	})
	mrd.Wait()
	if err := mrd.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), rangeErr
}

type sendEOFClientStream struct {
	grpc.ClientStream
	sendErr error
}

func (s *sendEOFClientStream) SendMsg(m any) error {
	return s.sendErr
}

// sendEOFOnFirstStreamInterceptor returns a gRPC stream interceptor that makes
// the first opened stream's SendMsg return io.EOF while delegating RecvMsg to
// the real underlying ClientStream so callers exercise drainStreamSendEOF.
func sendEOFOnFirstStreamInterceptor() grpc.StreamClientInterceptor {
	var streams atomic.Int32
	return func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
		cs, err := streamer(ctx, desc, cc, method, opts...)
		if err != nil {
			return nil, err
		}
		if streams.Add(1) == 1 {
			return &sendEOFClientStream{ClientStream: cs, sendErr: io.EOF}, nil
		}
		return cs, nil
	}
}

type bidiReadSendEOFRedirectServer struct {
	storagepb.UnimplementedStorageServer
	streams atomic.Int32
	data    []byte
}

func (s *bidiReadSendEOFRedirectServer) BidiReadObject(stream storagepb.Storage_BidiReadObjectServer) error {
	if s.streams.Add(1) == 1 {
		st, err := status.New(codes.Aborted, "redirect").WithDetails(&storagepb.BidiReadObjectRedirectedError{
			RoutingToken: proto.String("eof-redirect-token"),
		})
		if err != nil {
			return err
		}
		return st.Err()
	}
	req, err := stream.Recv()
	if err != nil {
		return err
	}
	if got := req.GetReadObjectSpec().GetRoutingToken(); got != "eof-redirect-token" {
		return status.Errorf(codes.InvalidArgument, "routing_token = %q, want %q", got, "eof-redirect-token")
	}
	if len(req.GetReadRanges()) > 0 {
		return sendBidiReadRanges(stream, s.data, req.GetReadRanges())
	}
	if err := stream.Send(&storagepb.BidiReadObjectResponse{
		Metadata: &storagepb.Object{Size: int64(len(s.data))},
	}); err != nil {
		return err
	}
	<-stream.Context().Done()
	return stream.Context().Err()
}

func TestNewRangeReader_BidiReadSendEOFDrainsRedirect(t *testing.T) {
	want := []byte("hello after send eof redirect")
	srv := &bidiReadSendEOFRedirectServer{data: want}
	client := newBufconnGRPCClient(t, srv,
		option.WithGRPCDialOption(grpc.WithChainStreamInterceptor(sendEOFOnFirstStreamInterceptor())),
	)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	r, err := client.Bucket("test-bucket").Object("test-object").NewRangeReader(ctx, 0, -1)
	if err != nil {
		t.Fatalf("NewRangeReader() error = %v, want nil after draining Send io.EOF redirect", err)
	}
	got, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("ReadAll() error = %v", err)
	}
	if err := r.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("read data = %q, want %q", got, want)
	}
	if gotStreams := srv.streams.Load(); gotStreams != 2 {
		t.Errorf("server saw %d streams, want 2", gotStreams)
	}
}

type eofDrainMockStream struct {
	grpc.ClientStream
	sendErr    error
	recvErrs   []error
	recvBufs   [][]byte
	recvCalls  int
	bufferPool mem.BufferPool
}

func (m *eofDrainMockStream) SendMsg(any) error            { return m.sendErr }
func (m *eofDrainMockStream) Header() (metadata.MD, error) { return nil, nil }
func (m *eofDrainMockStream) Trailer() metadata.MD         { return nil }
func (m *eofDrainMockStream) Context() context.Context     { return context.Background() }
func (m *eofDrainMockStream) CloseSend() error             { return nil }

func (m *eofDrainMockStream) RecvMsg(msg any) error {
	idx := m.recvCalls
	m.recvCalls++
	if bufs, ok := msg.(*mem.BufferSlice); ok && idx < len(m.recvBufs) && m.recvBufs[idx] != nil {
		b := m.bufferPool.Get(len(m.recvBufs[idx]))
		copy(*b, m.recvBufs[idx])
		*bufs = append(*bufs, mem.NewBuffer(b, m.bufferPool))
	}
	if idx < len(m.recvErrs) {
		return m.recvErrs[idx]
	}
	return io.EOF
}

func TestDrainStreamSendEOF(t *testing.T) {
	t.Run("non-EOF passthrough", func(t *testing.T) {
		want := status.Error(codes.Unavailable, "boom")
		inner := &eofDrainMockStream{recvErrs: []error{status.Error(codes.Internal, "should not be called")}}
		if got := drainStreamSendEOF(inner, want, nil); got != want {
			t.Fatalf("drainStreamSendEOF() = %v, want %v", got, want)
		}
		if inner.recvCalls != 0 {
			t.Errorf("RecvMsg called %d times, want 0", inner.recvCalls)
		}
	})

	t.Run("nil stream passthrough", func(t *testing.T) {
		if got := drainStreamSendEOF(nil, io.EOF, nil); !errors.Is(got, io.EOF) {
			t.Fatalf("drainStreamSendEOF(nil, io.EOF) = %v, want io.EOF", got)
		}
	})

	t.Run("typed-nil BufferSlice does not panic", func(t *testing.T) {
		wantErr := status.Error(codes.Unavailable, "closed")
		inner := &eofDrainMockStream{recvErrs: []error{wantErr}}
		var nilBufs *mem.BufferSlice
		if got := drainStreamSendEOF(inner, io.EOF, nilBufs); status.Code(got) != codes.Unavailable {
			t.Fatalf("drainStreamSendEOF() = %v, want codes.Unavailable", got)
		}
	})

	t.Run("multi-message drain frees BufferSlice each iteration", func(t *testing.T) {
		var pool testBufferPool
		wantErr := status.Error(codes.PermissionDenied, "denied")
		inner := &eofDrainMockStream{
			recvErrs:   []error{nil, nil, wantErr},
			recvBufs:   [][]byte{make([]byte, 4096), make([]byte, 4096), nil},
			bufferPool: &pool,
		}
		var databufs mem.BufferSlice
		got := drainStreamSendEOF(inner, io.EOF, &databufs)
		if status.Code(got) != codes.PermissionDenied {
			t.Fatalf("drainStreamSendEOF() = %v, want codes.PermissionDenied", got)
		}
		if inner.recvCalls != 3 {
			t.Errorf("RecvMsg calls = %d, want 3", inner.recvCalls)
		}
		allocs, frees := pool.getAllocsAndFrees()
		if frees != allocs || frees != 2*4096 {
			t.Errorf("testBufferPool allocs=%d frees=%d, want both %d", allocs, frees, 2*4096)
		}
		if databufs != nil {
			t.Errorf("databufs = %v, want nil after drain", databufs)
		}
	})
}

func TestChunkCRCForReadID(t *testing.T) {
	crc1 := uint32(111)
	crc2 := uint32(222)
	msg := &storagepb.BidiReadObjectResponse{
		ObjectDataRanges: []*storagepb.ObjectRangeData{
			{
				ReadRange:       &storagepb.ReadRange{ReadId: 2},
				ChecksummedData: &storagepb.ChecksummedData{Crc32C: &crc2},
			},
			{
				ReadRange:       &storagepb.ReadRange{ReadId: defaultReadID},
				ChecksummedData: &storagepb.ChecksummedData{Crc32C: &crc1},
			},
			{
				ReadRange:       &storagepb.ReadRange{ReadId: 3},
				ChecksummedData: nil,
			},
			{
				ReadRange:       &storagepb.ReadRange{ReadId: 4},
				ChecksummedData: &storagepb.ChecksummedData{Crc32C: nil},
			},
		},
	}
	got, ok := chunkCRCForReadID(msg, defaultReadID)
	if !ok || got != crc1 {
		t.Errorf("chunkCRCForReadID(msg, %d) = (%d, %v), want (%d, true)", defaultReadID, got, ok, crc1)
	}
	if _, ok := chunkCRCForReadID(msg, 3); ok {
		t.Errorf("chunkCRCForReadID(msg, 3) (nil ChecksummedData) = true, want false")
	}
	if _, ok := chunkCRCForReadID(msg, 4); ok {
		t.Errorf("chunkCRCForReadID(msg, 4) (nil Crc32C) = true, want false")
	}
	if _, ok := chunkCRCForReadID(msg, 99); ok {
		t.Errorf("chunkCRCForReadID(msg, 99) = true, want false")
	}
	if _, ok := chunkCRCForReadID(nil, defaultReadID); ok {
		t.Errorf("chunkCRCForReadID(nil, %d) = true, want false", defaultReadID)
	}
}

func TestGRPCReader_SetChunkCRC(t *testing.T) {
	crc := uint32(0x12345678)
	withCRC := &storagepb.BidiReadObjectResponse{
		ObjectDataRanges: []*storagepb.ObjectRangeData{
			{
				ReadRange:       &storagepb.ReadRange{ReadId: defaultReadID},
				ChecksummedData: &storagepb.ChecksummedData{Crc32C: &crc},
			},
		},
	}
	withoutCRC := &storagepb.BidiReadObjectResponse{
		ObjectDataRanges: []*storagepb.ObjectRangeData{
			{
				ReadRange:       &storagepb.ReadRange{ReadId: defaultReadID},
				ChecksummedData: &storagepb.ChecksummedData{},
			},
		},
	}

	r := &gRPCReader{gotChunkCRC: 99}
	r.setChunkCRC(withCRC)
	if !r.chunkCRCPresent || r.wantChunkCRC != crc || r.gotChunkCRC != 0 {
		t.Fatalf("setChunkCRC(withCRC) = (present=%v, want=%x, got=%x), want (true, %x, 0)", r.chunkCRCPresent, r.wantChunkCRC, r.gotChunkCRC, crc)
	}

	r.gotChunkCRC = 42
	r.setChunkCRC(withoutCRC)
	if r.chunkCRCPresent || r.wantChunkCRC != 0 || r.gotChunkCRC != 0 {
		t.Fatalf("setChunkCRC(withoutCRC) = (present=%v, want=%x, got=%x), want (false, 0, 0)", r.chunkCRCPresent, r.wantChunkCRC, r.gotChunkCRC)
	}

	disabled := &gRPCReader{disableCRCCheck: true, gotChunkCRC: 7, wantChunkCRC: 8, chunkCRCPresent: true}
	disabled.setChunkCRC(withCRC)
	if !disabled.chunkCRCPresent || disabled.wantChunkCRC != 8 || disabled.gotChunkCRC != 7 {
		t.Fatalf("setChunkCRC with disableCRCCheck mutated state: (present=%v, want=%d, got=%d)", disabled.chunkCRCPresent, disabled.wantChunkCRC, disabled.gotChunkCRC)
	}
}
