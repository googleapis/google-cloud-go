// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package requestid

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/googleapis/gax-go/v2"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

const (
	testCustomID  = "1.0123456789abcdef.9.4.12.1"
	testCustomKey = "1.0123456789abcdef.9.4.12"
)

// rawGRPCOpt assigns a pre-allocated []grpc.CallOption slice directly onto cs.GRPC
// without copying, exercising spare-capacity clipping on shared backing arrays.
type rawGRPCOpt []grpc.CallOption

func (o rawGRPCOpt) Resolve(cs *gax.CallSettings) {
	cs.GRPC = o
}

type fakeClientStream struct {
	grpc.ClientStream
	recvErr error
}

func (f *fakeClientStream) RecvMsg(any) error { return f.recvErr }
func (f *fakeClientStream) SendMsg(any) error { return f.recvErr }

func TestRandIDForProcess_IsHex(t *testing.T) {
	t.Parallel()

	pid := RandIDForProcess()
	if w, g := 16, len(pid); w != g {
		t.Fatalf("RandIDForProcess() length mismatch (%q)\n Want: %d\n  Got: %d", pid, w, g)
	}
	if _, err := hex.DecodeString(pid); err != nil {
		t.Fatalf("RandIDForProcess() = %q is not valid hex: %v", pid, err)
	}
}

func TestNewTracker_NilNthRequestPanics(t *testing.T) {
	t.Parallel()

	defer func() {
		if r := recover(); r == nil {
			t.Fatal("expected NewTracker with nil nthRequest to panic")
		}
	}()
	_ = NewTracker(1, 1, nil)
}

func TestRequestID_LogicalRequestKey(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		in   RequestID
		want string
	}{
		{name: "standard 6-segment request ID", in: "1.proc.7.3.19.4", want: "1.proc.7.3.19"},
		{name: "empty string", in: "", want: ""},
		{name: "no dot separator", in: "nodots", want: "nodots"},
		{name: "trailing dot", in: "a.", want: "a"},
		{name: "leading dot", in: ".1", want: ""},
		{name: "single dot", in: ".", want: ""},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if w, g := tc.want, tc.in.LogicalRequestKey(); w != g {
				t.Fatalf("RequestID(%q).LogicalRequestKey() mismatch\n Want: %q\n  Got: %q", tc.in, w, g)
			}
		})
	}
}

func TestWrap_RequestIDForAttempt(t *testing.T) {
	t.Parallel()

	var nth atomic.Uint32
	wrap := NewTracker(7, 3, &nth).NewWrap()
	first, opt := wrap.RequestIDForAttempt(1)
	second, _ := wrap.RequestIDForAttempt(2)
	key := "1." + RandIDForProcess() + ".7.3.1"
	if first != key+".1" || second != key+".2" || nth.Load() != 1 {
		t.Fatalf("attempt IDs = (%q, %q), ordinal = %d; want %s.1, %s.2 and one ordinal", first, second, nth.Load(), key, key)
	}
	// Resolving an earlier option after a retry must still send its original ID.
	var settings gax.CallSettings
	opt.Resolve(&settings)
	if got, md, ok := extractRequestIDOption(settings.GRPC); !ok || string(got) != first || md != nil {
		t.Fatalf("request-ID option = (%q, %v, %t), want (%q, nil, true)", got, md, ok, first)
	}
}

func TestWrap_LogicalRequestKey(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		buildWrap func() *Wrap
		wantEmpty bool
	}{
		{
			name:      "nil Wrap",
			buildWrap: func() *Wrap { return nil },
			wantEmpty: true,
		},
		{
			name:      "zero Wrap",
			buildWrap: func() *Wrap { return &Wrap{} },
			wantEmpty: true,
		},
		{
			name: "populated Wrap matches wire attempt key",
			buildWrap: func() *Wrap {
				var nth atomic.Uint32
				return NewTracker(7, 3, &nth).NewWrap()
			},
			wantEmpty: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := tc.buildWrap()
			gotKey := w.LogicalRequestKey()
			if tc.wantEmpty {
				if want, got := "", gotKey; want != got {
					t.Fatalf("Wrap.LogicalRequestKey() mismatch\n Want: %q\n  Got: %q", want, got)
				}
				return
			}
			wantKey := "1." + RandIDForProcess() + ".7.3.1"
			if wantKey != gotKey {
				t.Fatalf("Wrap.LogicalRequestKey() mismatch\n Want: %q\n  Got: %q", wantKey, gotKey)
			}
			var cs gax.CallSettings
			w.WithNextRetryAttempt(2).Resolve(&cs)
			_, wireID, ok := GRPCCallOptionsToRequestID(cs.GRPC)
			if !ok {
				t.Fatal("GRPCCallOptionsToRequestID() returned found=false, want true")
			}
			if want, got := gotKey, wireID.LogicalRequestKey(); want != got {
				t.Fatalf("wireID.LogicalRequestKey() mismatch (wireID=%q)\n Want: %q\n  Got: %q", wireID, want, got)
			}
		})
	}
}

func TestGRPCCallOptionsToRequestID(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		buildOpts func() []grpc.CallOption
		wantFound bool
		wantID    RequestID
		wantTag   string
	}{
		{
			name:      "nil options",
			buildOpts: func() []grpc.CallOption { return nil },
		},
		{
			name:      "empty options",
			buildOpts: func() []grpc.CallOption { return []grpc.CallOption{} },
		},
		{
			name: "non-request-ID options only",
			buildOpts: func() []grpc.CallOption {
				md := metadata.Pairs("x-other", "value")
				return []grpc.CallOption{grpc.MaxCallRecvMsgSize(1024), grpc.Header(&md)}
			},
		},
		{
			name: "nil HeaderAddr only",
			buildOpts: func() []grpc.CallOption {
				return []grpc.CallOption{grpc.Header(nil)}
			},
		},
		{
			name: "empty header value only",
			buildOpts: func() []grpc.CallOption {
				empty := metadata.MD{Header: []string{""}}
				return []grpc.CallOption{grpc.Header(&empty)}
			},
		},
		{
			name: "empty literal option only",
			buildOpts: func() []grpc.CallOption {
				return []grpc.CallOption{literalRequestIDGRPCOption{}}
			},
		},
		{
			name: "two headers last wins",
			buildOpts: func() []grpc.CallOption {
				md1 := metadata.MD{Header: []string{"1.first.1.1.1.1"}, "x-tag": []string{"first"}}
				md2 := metadata.MD{Header: []string{"1.second.2.2.2.2"}, "x-tag": []string{"second"}}
				return []grpc.CallOption{grpc.Header(&md1), grpc.Header(&md2)}
			},
			wantFound: true,
			wantID:    "1.second.2.2.2.2",
			wantTag:   "second",
		},
		{
			name: "header then literal last wins",
			buildOpts: func() []grpc.CallOption {
				md1 := metadata.MD{Header: []string{"1.first.1.1.1.1"}, "x-tag": []string{"first"}}
				return []grpc.CallOption{grpc.Header(&md1), literalRequestIDGRPCOption{reqID: testCustomID}}
			},
			wantFound: true,
			wantID:    testCustomID,
		},
		{
			name: "literal then header last wins",
			buildOpts: func() []grpc.CallOption {
				md1 := metadata.MD{Header: []string{"1.first.1.1.1.1"}, "x-tag": []string{"first"}}
				return []grpc.CallOption{literalRequestIDGRPCOption{reqID: testCustomID}, grpc.Header(&md1)}
			},
			wantFound: true,
			wantID:    "1.first.1.1.1.1",
			wantTag:   "first",
		},
		{
			name: "two literals last wins",
			buildOpts: func() []grpc.CallOption {
				return []grpc.CallOption{
					literalRequestIDGRPCOption{reqID: "1.first.1.1.1.1"},
					literalRequestIDGRPCOption{reqID: "1.second.2.2.2.2"},
				}
			},
			wantFound: true,
			wantID:    "1.second.2.2.2.2",
		},
		{
			name: "trailing nil HeaderAddr falls back to earlier valid header",
			buildOpts: func() []grpc.CallOption {
				md1 := metadata.MD{Header: []string{"1.first.1.1.1.1"}, "x-tag": []string{"first"}}
				return []grpc.CallOption{grpc.Header(&md1), grpc.Header(nil)}
			},
			wantFound: true,
			wantID:    "1.first.1.1.1.1",
			wantTag:   "first",
		},
		{
			name: "trailing empty header value falls back to earlier valid option",
			buildOpts: func() []grpc.CallOption {
				empty := metadata.MD{Header: []string{""}}
				return []grpc.CallOption{literalRequestIDGRPCOption{reqID: testCustomID}, grpc.Header(&empty)}
			},
			wantFound: true,
			wantID:    testCustomID,
		},
		{
			name: "trailing empty literal falls back to earlier valid header",
			buildOpts: func() []grpc.CallOption {
				md1 := metadata.MD{Header: []string{"1.first.1.1.1.1"}, "x-tag": []string{"first"}}
				return []grpc.CallOption{grpc.Header(&md1), literalRequestIDGRPCOption{}}
			},
			wantFound: true,
			wantID:    "1.first.1.1.1.1",
			wantTag:   "first",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			opts := tc.buildOpts()

			gotExtractID, gotExtractFound := extractRequestID(opts)
			if tc.wantFound != gotExtractFound || tc.wantID != gotExtractID {
				t.Fatalf("extractRequestID() mismatch\n Want: (%q, %v)\n  Got: (%q, %v)", tc.wantID, tc.wantFound, gotExtractID, gotExtractFound)
			}

			gotMD, gotID, gotFound := GRPCCallOptionsToRequestID(opts)
			if tc.wantFound != gotFound || tc.wantID != gotID {
				t.Fatalf("GRPCCallOptionsToRequestID() mismatch\n Want: (%q, %v)\n  Got: (%q, %v)", tc.wantID, tc.wantFound, gotID, gotFound)
			}
			if !tc.wantFound {
				if len(gotMD) != 0 {
					t.Fatalf("GRPCCallOptionsToRequestID() metadata when not found\n Want: empty\n  Got: %#v", gotMD)
				}
				return
			}
			if w, g := []string{string(tc.wantID)}, gotMD.Get(Header); !cmp.Equal(w, g) {
				t.Fatalf("GRPCCallOptionsToRequestID() header metadata mismatch\n Want: %v\n  Got: %v", w, g)
			}
			if tc.wantTag != "" {
				if w, g := []string{tc.wantTag}, gotMD.Get("x-tag"); !cmp.Equal(w, g) {
					t.Fatalf("GRPCCallOptionsToRequestID() x-tag mismatch\n Want: %v\n  Got: %v", w, g)
				}
			}
		})
	}
}

func TestLogicalRequestKeyFromCallOptions(t *testing.T) {
	t.Parallel()

	const (
		secondID   = "1.fedcba9876543210.8.2.99.3"
		secondKey  = "1.fedcba9876543210.8.2.99"
		logicalKey = "1.proc.9.2.44"
		headerID   = "1.hdr.3.4.5.1"
		headerKey  = "1.hdr.3.4.5"
	)
	wrapKey := "1." + RandIDForProcess() + ".2.4.1"

	tests := []struct {
		name      string
		buildOpts func(nth *atomic.Uint32) []gax.CallOption
		want      string
	}{
		{
			name:      "nil slice",
			buildOpts: func(*atomic.Uint32) []gax.CallOption { return nil },
			want:      "",
		},
		{
			name:      "empty slice",
			buildOpts: func(*atomic.Uint32) []gax.CallOption { return []gax.CallOption{} },
			want:      "",
		},
		{
			name:      "single nil option",
			buildOpts: func(*atomic.Uint32) []gax.CallOption { return []gax.CallOption{nil} },
			want:      "",
		},
		{
			name: "nil entries surrounding WithRequestID",
			buildOpts: func(*atomic.Uint32) []gax.CallOption {
				return []gax.CallOption{nil, WithRequestID(testCustomID), nil}
			},
			want: testCustomKey,
		},
		{
			name: "single Wrap option",
			buildOpts: func(nth *atomic.Uint32) []gax.CallOption {
				return []gax.CallOption{NewTracker(2, 4, nth).NewWrap().WithNextRetryAttempt(1)}
			},
			want: wrapKey,
		},
		{
			name: "single LogicalWrap option",
			buildOpts: func(*atomic.Uint32) []gax.CallOption {
				return []gax.CallOption{LogicalWrap{LogicalKey: logicalKey}.WithNextRetryAttempt(2)}
			},
			want: logicalKey,
		},
		{
			name: "single WithRequestID",
			buildOpts: func(*atomic.Uint32) []gax.CallOption {
				return []gax.CallOption{WithRequestID(testCustomID)}
			},
			want: testCustomKey,
		},
		{
			name: "single empty WithRequestID",
			buildOpts: func(*atomic.Uint32) []gax.CallOption {
				return []gax.CallOption{WithRequestID("")}
			},
			want: "",
		},
		{
			name: "single unresolved retryer returns empty without advancing nthRequest",
			buildOpts: func(nth *atomic.Uint32) []gax.CallOption {
				return NewTracker(2, 4, nth).OptsWithNextRequestID(nil)
			},
			want: "",
		},
		{
			name: "single zero callOption (nil md)",
			buildOpts: func(*atomic.Uint32) []gax.CallOption {
				return []gax.CallOption{callOption{}}
			},
			want: "",
		},
		{
			name: "single callOption missing request-ID header",
			buildOpts: func(*atomic.Uint32) []gax.CallOption {
				md := metadata.Pairs("x-other", "v")
				return []gax.CallOption{callOption{md: &md}}
			},
			want: "",
		},
		{
			name: "single callOption with empty header value",
			buildOpts: func(*atomic.Uint32) []gax.CallOption {
				md := metadata.MD{Header: []string{""}}
				return []gax.CallOption{callOption{md: &md}}
			},
			want: "",
		},
		{
			name: "multiple WithRequestID last wins",
			buildOpts: func(*atomic.Uint32) []gax.CallOption {
				return []gax.CallOption{WithRequestID(testCustomID), WithRequestID(secondID)}
			},
			want: secondKey,
		},
		{
			name: "Wrap then WithRequestID last wins",
			buildOpts: func(nth *atomic.Uint32) []gax.CallOption {
				w := NewTracker(2, 4, nth).NewWrap()
				return []gax.CallOption{w.WithNextRetryAttempt(1), WithRequestID(testCustomID)}
			},
			want: testCustomKey,
		},
		{
			name: "WithRequestID then Wrap last wins",
			buildOpts: func(nth *atomic.Uint32) []gax.CallOption {
				w := NewTracker(2, 4, nth).NewWrap()
				return []gax.CallOption{WithRequestID(testCustomID), w.WithNextRetryAttempt(1)}
			},
			want: wrapKey,
		},
		{
			name: "LogicalWrap then WithRequestID last wins",
			buildOpts: func(*atomic.Uint32) []gax.CallOption {
				return []gax.CallOption{
					LogicalWrap{LogicalKey: logicalKey}.WithNextRetryAttempt(1),
					WithRequestID(testCustomID),
				}
			},
			want: testCustomKey,
		},
		{
			name: "WithRequestID then LogicalWrap last wins",
			buildOpts: func(*atomic.Uint32) []gax.CallOption {
				return []gax.CallOption{
					WithRequestID(testCustomID),
					LogicalWrap{LogicalKey: logicalKey}.WithNextRetryAttempt(3),
				}
			},
			want: logicalKey,
		},
		{
			name: "WithRequestID then retryer strips prior key without advancing nthRequest",
			buildOpts: func(nth *atomic.Uint32) []gax.CallOption {
				retryer := NewTracker(2, 4, nth).OptsWithNextRequestID(nil)[0]
				return []gax.CallOption{WithRequestID(testCustomID), retryer}
			},
			want: "",
		},
		{
			name: "retryer then WithRequestID last wins without advancing nthRequest",
			buildOpts: func(nth *atomic.Uint32) []gax.CallOption {
				retryer := NewTracker(2, 4, nth).OptsWithNextRequestID(nil)[0]
				return []gax.CallOption{retryer, WithRequestID(testCustomID)}
			},
			want: testCustomKey,
		},
		{
			name: "WithRequestID then gax.WithGRPCOptions carrying Header last wins",
			buildOpts: func(*atomic.Uint32) []gax.CallOption {
				md := metadata.MD{Header: []string{headerID}}
				return []gax.CallOption{WithRequestID(testCustomID), gax.WithGRPCOptions(grpc.Header(&md))}
			},
			want: headerKey,
		},
		{
			name: "WithRequestID then trailing unrelated gax.WithGRPCOptions resets to empty",
			buildOpts: func(*atomic.Uint32) []gax.CallOption {
				return []gax.CallOption{WithRequestID(testCustomID), gax.WithGRPCOptions(grpc.MaxCallRecvMsgSize(1024))}
			},
			want: "",
		},
		{
			name: "gax.WithGRPCOptions carrying Header then empty WithRequestID preserves header",
			buildOpts: func(*atomic.Uint32) []gax.CallOption {
				md := metadata.MD{Header: []string{headerID}}
				return []gax.CallOption{gax.WithGRPCOptions(grpc.Header(&md)), WithRequestID("")}
			},
			want: headerKey,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var nth atomic.Uint32
			opts := tc.buildOpts(&nth)
			nthBefore := nth.Load()

			if w, g := tc.want, LogicalRequestKeyFromCallOptions(opts); w != g {
				t.Fatalf("LogicalRequestKeyFromCallOptions() mismatch\n Want: %q\n  Got: %q", w, g)
			}
			if w, g := nthBefore, nth.Load(); w != g {
				t.Fatalf("LogicalRequestKeyFromCallOptions() mutated nthRequest\n Want: %d\n  Got: %d", w, g)
			}
		})
	}
}

func TestTracker_OptsWithNextRequestID_Permutations(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		buildPriors  func(tr Tracker) []gax.CallOption
		wantHaveID   bool
		wantAppended bool
		wantWireID   string // empty means tracker-generated request ID
	}{
		{
			name:         "nil priors appends retryer",
			buildPriors:  func(Tracker) []gax.CallOption { return nil },
			wantHaveID:   false,
			wantAppended: true,
		},
		{
			name: "Wrap option suppresses retryer",
			buildPriors: func(tr Tracker) []gax.CallOption {
				return []gax.CallOption{tr.NewWrap().WithNextRetryAttempt(1)}
			},
			wantHaveID:   true,
			wantAppended: false,
			wantWireID:   "1." + RandIDForProcess() + ".2.4.1.1",
		},
		{
			name: "WithRequestID suppresses retryer",
			buildPriors: func(Tracker) []gax.CallOption {
				return []gax.CallOption{WithRequestID(testCustomID)}
			},
			wantHaveID:   true,
			wantAppended: false,
			wantWireID:   testCustomID,
		},
		{
			name: "empty WithRequestID appends retryer",
			buildPriors: func(Tracker) []gax.CallOption {
				return []gax.CallOption{WithRequestID("")}
			},
			wantHaveID:   false,
			wantAppended: true,
		},
		{
			name: "Wrap followed by unrelated gax.WithGRPCOptions appends retryer",
			buildPriors: func(tr Tracker) []gax.CallOption {
				return []gax.CallOption{
					tr.NewWrap().WithNextRetryAttempt(1),
					gax.WithGRPCOptions(grpc.MaxCallRecvMsgSize(1024)),
				}
			},
			wantHaveID:   false,
			wantAppended: true,
		},
		{
			name: "WithRequestID followed by unrelated gax.WithGRPCOptions appends retryer",
			buildPriors: func(Tracker) []gax.CallOption {
				return []gax.CallOption{
					WithRequestID(testCustomID),
					gax.WithGRPCOptions(grpc.MaxCallRecvMsgSize(1024)),
				}
			},
			wantHaveID:   false,
			wantAppended: true,
		},
		{
			name: "gax.WithGRPCOptions(Header) followed by empty WithRequestID suppresses retryer",
			buildPriors: func(Tracker) []gax.CallOption {
				md := metadata.MD{Header: []string{"1.hdr.1.1.1.1"}}
				return []gax.CallOption{gax.WithGRPCOptions(grpc.Header(&md)), WithRequestID("")}
			},
			wantHaveID:   true,
			wantAppended: false,
			wantWireID:   "1.hdr.1.1.1.1",
		},
		{
			name: "WithRequestID followed by retryer is idempotent",
			buildPriors: func(tr Tracker) []gax.CallOption {
				retryer := tr.OptsWithNextRequestID(nil)[0]
				return []gax.CallOption{WithRequestID(testCustomID), retryer}
			},
			wantHaveID:   true,
			wantAppended: false,
		},
		{
			name: "retryer followed by WithRequestID is idempotent and keeps WithRequestID",
			buildPriors: func(tr Tracker) []gax.CallOption {
				retryer := tr.OptsWithNextRequestID(nil)[0]
				return []gax.CallOption{retryer, WithRequestID(testCustomID)}
			},
			wantHaveID:   true,
			wantAppended: false,
			wantWireID:   testCustomID,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var nth atomic.Uint32
			tr := NewTracker(2, 4, &nth)
			priors := tc.buildPriors(tr)
			nthBefore := nth.Load()

			if w, g := tc.wantHaveID, callOptionsHaveRequestID(priors); w != g {
				t.Fatalf("callOptionsHaveRequestID() mismatch\n Want: %v\n  Got: %v", w, g)
			}

			got := tr.OptsWithNextRequestID(priors)
			wantLen := len(priors)
			if tc.wantAppended {
				wantLen++
			}
			if wantLen != len(got) {
				t.Fatalf("len(OptsWithNextRequestID()) mismatch\n Want: %d\n  Got: %d", wantLen, len(got))
			}

			// Calling OptsWithNextRequestID a second time must be idempotent and never advance nthRequest.
			gotAgain := tr.OptsWithNextRequestID(got)
			if len(got) != len(gotAgain) {
				t.Fatalf("second OptsWithNextRequestID() len mismatch\n Want: %d\n  Got: %d", len(got), len(gotAgain))
			}
			if w, g := nthBefore, nth.Load(); w != g {
				t.Fatalf("OptsWithNextRequestID() inspection mutated nthRequest\n Want: %d\n  Got: %d", w, g)
			}

			var cs gax.CallSettings
			for _, o := range got {
				o.Resolve(&cs)
			}
			gotID, found := extractRequestID(cs.GRPC)
			if !found {
				t.Fatal("expected resolved CallOptions to carry an x-goog-spanner-request-id")
			}
			if tc.wantWireID != "" {
				if w, g := tc.wantWireID, string(gotID); w != g {
					t.Fatalf("resolved wire request ID mismatch\n Want: %q\n  Got: %q", w, g)
				}
			} else {
				wantGenerated := tr.formatRequestID(nthBefore+1, 1)
				if wantGenerated != string(gotID) {
					t.Fatalf("generated wire request ID mismatch\n Want: %q\n  Got: %q", wantGenerated, gotID)
				}
			}
		})
	}
}

func TestCallOption_Resolve_OverridesAndStripsPriorOptions(t *testing.T) {
	t.Parallel()

	const (
		secondID   = "1.fedcba9876543210.8.2.99.3"
		logicalKey = "1.proc.9.2.44"
	)

	tests := []struct {
		name string
		run  func(t *testing.T) (cs gax.CallSettings, wantWireID string, wantReqIDOpts int, wantNonReqIDOpts int)
	}{
		{
			name: "zero callOption preserves existing request ID",
			run: func(*testing.T) (gax.CallSettings, string, int, int) {
				var cs gax.CallSettings
				LogicalWrap{LogicalKey: logicalKey}.WithNextRetryAttempt(3).Resolve(&cs)
				callOption{}.Resolve(&cs)
				return cs, logicalKey + ".3", 1, 0
			},
		},
		{
			name: "empty WithRequestID preserves preceding grpc.Header request ID",
			run: func(*testing.T) (gax.CallSettings, string, int, int) {
				md := metadata.MD{Header: []string{"1.hdr.1.1.1.1"}}
				cs := gax.CallSettings{GRPC: []grpc.CallOption{grpc.Header(&md)}}
				WithRequestID("").Resolve(&cs)
				return cs, "1.hdr.1.1.1.1", 1, 0
			},
		},
		{
			name: "LogicalWrap overrides Wrap",
			run: func(*testing.T) (gax.CallSettings, string, int, int) {
				var nth atomic.Uint32
				var cs gax.CallSettings
				NewTracker(2, 4, &nth).NewWrap().WithNextRetryAttempt(1).Resolve(&cs)
				LogicalWrap{LogicalKey: logicalKey}.WithNextRetryAttempt(3).Resolve(&cs)
				return cs, logicalKey + ".3", 1, 0
			},
		},
		{
			name: "Wrap overrides WithRequestID and strips literal option",
			run: func(*testing.T) (gax.CallSettings, string, int, int) {
				var nth atomic.Uint32
				tr := NewTracker(7, 3, &nth)
				var cs gax.CallSettings
				WithRequestID(testCustomID).Resolve(&cs)
				tr.NewWrap().WithNextRetryAttempt(3).Resolve(&cs)
				return cs, tr.formatRequestID(1, 3), 1, 0
			},
		},
		{
			name: "LogicalWrap overrides WithRequestID",
			run: func(*testing.T) (gax.CallSettings, string, int, int) {
				var cs gax.CallSettings
				WithRequestID(testCustomID).Resolve(&cs)
				LogicalWrap{LogicalKey: logicalKey}.WithNextRetryAttempt(2).Resolve(&cs)
				return cs, logicalKey + ".2", 1, 0
			},
		},
		{
			name: "WithRequestID overrides LogicalWrap",
			run: func(*testing.T) (gax.CallSettings, string, int, int) {
				var cs gax.CallSettings
				LogicalWrap{LogicalKey: logicalKey}.WithNextRetryAttempt(2).Resolve(&cs)
				WithRequestID(testCustomID).Resolve(&cs)
				return cs, testCustomID, 1, 0
			},
		},
		{
			name: "second WithRequestID overrides first",
			run: func(*testing.T) (gax.CallSettings, string, int, int) {
				var cs gax.CallSettings
				WithRequestID(testCustomID).Resolve(&cs)
				WithRequestID(secondID).Resolve(&cs)
				return cs, secondID, 1, 0
			},
		},
		{
			name: "WithRequestID strips multiple prior Header and literal options",
			run: func(*testing.T) (gax.CallSettings, string, int, int) {
				md1 := metadata.MD{Header: []string{"1.a.1.1.1.1"}}
				md2 := metadata.MD{Header: []string{"1.b.2.2.2.2"}}
				respMD := metadata.MD{}
				cs := gax.CallSettings{
					GRPC: []grpc.CallOption{
						grpc.MaxCallRecvMsgSize(2048),
						grpc.Header(&md1),
						grpc.Header(&respMD),
						literalRequestIDGRPCOption{reqID: "1.c.3.3.3.3"},
						grpc.Header(&md2),
					},
				}
				WithRequestID(testCustomID).Resolve(&cs)
				return cs, testCustomID, 1, 2
			},
		},
		{
			name: "retryerWithRequestID strips multiple prior Header and literal options",
			run: func(*testing.T) (gax.CallSettings, string, int, int) {
				var nth atomic.Uint32
				tr := NewTracker(5, 2, &nth)
				md1 := metadata.MD{Header: []string{"1.a.1.1.1.1"}}
				md2 := metadata.MD{Header: []string{"1.b.2.2.2.2"}}
				respMD := metadata.MD{}
				cs := gax.CallSettings{
					GRPC: []grpc.CallOption{
						grpc.MaxCallRecvMsgSize(2048),
						grpc.Header(&md1),
						grpc.Header(&respMD),
						literalRequestIDGRPCOption{reqID: testCustomID},
						grpc.Header(&md2),
					},
				}
				tr.OptsWithNextRequestID(nil)[0].Resolve(&cs)
				return cs, tr.formatRequestID(1, 1), 1, 2
			},
		},
		{
			name: "WithRequestID then retryer strips literal option and uses retryer ID",
			run: func(t *testing.T) (gax.CallSettings, string, int, int) {
				var nth atomic.Uint32
				tr := NewTracker(5, 2, &nth)
				retryer := tr.OptsWithNextRequestID(nil)[0]
				var cs gax.CallSettings
				WithRequestID(testCustomID).Resolve(&cs)
				retryer.Resolve(&cs)
				if w, g := uint32(1), nth.Load(); w != g {
					t.Fatalf("nthRequest after Resolve mismatch\n Want: %d\n  Got: %d", w, g)
				}
				return cs, tr.formatRequestID(1, 1), 1, 0
			},
		},
		{
			name: "retryer then WithRequestID strips retryer Header and uses literal ID",
			run: func(*testing.T) (gax.CallSettings, string, int, int) {
				var nth atomic.Uint32
				tr := NewTracker(5, 2, &nth)
				retryer := tr.OptsWithNextRequestID(nil)[0]
				var cs gax.CallSettings
				retryer.Resolve(&cs)
				WithRequestID(testCustomID).Resolve(&cs)
				return cs, testCustomID, 1, 0
			},
		},
		{
			name: "WithRequestID followed by appended grpc.Header resolves header last-wins",
			run: func(*testing.T) (gax.CallSettings, string, int, int) {
				md := metadata.MD{Header: []string{"1.hdr.9.8.7.1"}}
				var cs gax.CallSettings
				WithRequestID(testCustomID).Resolve(&cs)
				cs.GRPC = append(cs.GRPC, grpc.Header(&md))
				return cs, "1.hdr.9.8.7.1", 2, 0
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cs, wantWireID, wantReqIDOpts, wantNonReqIDOpts := tc.run(t)

			gotID, found := extractRequestID(cs.GRPC)
			if !found || wantWireID != string(gotID) {
				t.Fatalf("extractRequestID() mismatch\n Want: (%q, true)\n  Got: (%q, %v)", wantWireID, gotID, found)
			}

			var reqIDOpts, nonReqIDOpts int
			for _, gopt := range cs.GRPC {
				if isRequestIDGRPCOption(gopt) {
					reqIDOpts++
				} else {
					nonReqIDOpts++
				}
			}
			if wantReqIDOpts != reqIDOpts {
				t.Fatalf("request-ID gRPC option count mismatch\n Want: %d\n  Got: %d", wantReqIDOpts, reqIDOpts)
			}
			if wantNonReqIDOpts != nonReqIDOpts {
				t.Fatalf("non-request-ID gRPC option count mismatch\n Want: %d\n  Got: %d", wantNonReqIDOpts, nonReqIDOpts)
			}
		})
	}
}

func TestWithRequestID_PreservesUnrelatedHeaderCallOption(t *testing.T) {
	t.Parallel()

	sharedOpt := WithRequestID(testCustomID)
	var cs gax.CallSettings
	seed := metadata.MD{Header: []string{"1.seed.1.1.1.1"}}
	respMD := metadata.MD{}
	cs.GRPC = []grpc.CallOption{grpc.Header(&seed), grpc.Header(&respMD)}
	sharedOpt.Resolve(&cs)

	var headerOpts []grpc.HeaderCallOption
	for _, gopt := range cs.GRPC {
		if hdr, ok := gopt.(grpc.HeaderCallOption); ok {
			headerOpts = append(headerOpts, hdr)
		}
	}
	if len(headerOpts) != 1 || headerOpts[0].HeaderAddr != &respMD {
		t.Fatalf("remaining grpc.HeaderCallOptions mismatch\n Want: 1 option pointing to respMD\n  Got: %#v", headerOpts)
	}

	// Simulate gRPC overwriting the response header metadata on attempt 1.
	*headerOpts[0].HeaderAddr = metadata.Pairs("server-timing", "gfet4t7; dur=1.2")
	if gotID, found := extractRequestID(cs.GRPC); !found || string(gotID) != testCustomID {
		t.Fatalf("extractRequestID() after response header mutation mismatch\n Want: (%q, true)\n  Got: (%q, %v)", testCustomID, gotID, found)
	}
	if w, g := []string{"gfet4t7; dur=1.2"}, respMD.Get("server-timing"); !cmp.Equal(w, g) {
		t.Fatalf("unrelated response header mismatch\n Want: %v\n  Got: %v", w, g)
	}
}

func TestWithRequestID_NilRetryFactoryNotEagerlyInvoked(t *testing.T) {
	t.Parallel()

	var nth atomic.Uint32
	tr := NewTracker(7, 3, &nth)
	sharedOpt := WithRequestID(testCustomID)
	emptyOpt := WithRequestID("")

	var retryFactoryCalls atomic.Int32
	nilRetryOpt := gax.WithRetry(func() gax.Retryer {
		retryFactoryCalls.Add(1)
		return nil
	})

	var csNilRetry gax.CallSettings
	nilRetryOpt.Resolve(&csNilRetry)
	sharedOpt.Resolve(&csNilRetry)
	_ = LogicalRequestKeyFromCallOptions([]gax.CallOption{nilRetryOpt, sharedOpt})

	suppressed := tr.OptsWithNextRequestID([]gax.CallOption{nilRetryOpt, sharedOpt})
	if w, g := 2, len(suppressed); w != g {
		t.Fatalf("OptsWithNextRequestID with non-empty WithRequestID len mismatch\n Want: %d\n  Got: %d", w, g)
	}
	appended := tr.OptsWithNextRequestID([]gax.CallOption{nilRetryOpt, emptyOpt})
	if w, g := 3, len(appended); w != g {
		t.Fatalf("OptsWithNextRequestID with empty WithRequestID len mismatch\n Want: %d\n  Got: %d", w, g)
	}
	if w, g := int32(0), retryFactoryCalls.Load(); w != g {
		t.Fatalf("retry factory invocation count during Resolve/inspection mismatch\n Want: %d\n  Got: %d", w, g)
	}
	if got := csNilRetry.Retry(); got != nil {
		t.Fatalf("csNilRetry.Retry() mismatch\n Want: nil\n  Got: %v", got)
	}
}

func TestRetryerWithRequestID_IncrementsAttemptAcrossUnaryRetries(t *testing.T) {
	t.Parallel()

	var nth atomic.Uint32
	tr := NewTracker(3, 5, &nth)
	inj := NewHeaderInjector(nil)

	var (
		attempts    atomic.Int32
		seenWireIDs []string
	)
	retryOpt := gax.WithRetry(func() gax.Retryer {
		return WrapRetryFn(func(error) (time.Duration, bool) {
			return time.Nanosecond, true
		})
	})
	callOpts := tr.OptsWithNextRequestID([]gax.CallOption{retryOpt})

	err := gax.Invoke(context.Background(), func(ctx context.Context, settings gax.CallSettings) error {
		return inj.InterceptUnary(ctx, "/google.spanner.v1.Spanner/ExecuteSql", nil, nil, nil,
			func(callCtx context.Context, _ string, _, _ any, _ *grpc.ClientConn, _ ...grpc.CallOption) error {
				if md, ok := metadata.FromOutgoingContext(callCtx); ok {
					if vals := md.Get(Header); len(vals) > 0 {
						seenWireIDs = append(seenWireIDs, vals[0])
					}
				}
				if attempts.Add(1) < 3 {
					return errors.New("transient unary error")
				}
				return nil
			},
			settings.GRPC...,
		)
	}, callOpts...)
	if err != nil {
		t.Fatalf("gax.Invoke() returned unexpected error: %v", err)
	}

	wantWireIDs := []string{
		tr.formatRequestID(1, 1),
		tr.formatRequestID(1, 2),
		tr.formatRequestID(1, 3),
	}
	if diff := cmp.Diff(wantWireIDs, seenWireIDs); diff != "" {
		t.Fatalf("wire request IDs across retries mismatch (-want +got):\n%s", diff)
	}
	if w, g := uint32(1), nth.Load(); w != g {
		t.Fatalf("nthRequest after 3 retry attempts mismatch\n Want: %d\n  Got: %d", w, g)
	}
}

func TestWithRequestID_PreservedAcrossUnaryRetriesWithTrailingWithRetry(t *testing.T) {
	t.Parallel()

	sharedOpt := WithRequestID(testCustomID)
	var (
		attempts    atomic.Int32
		seenWireIDs []string
	)
	inj := NewHeaderInjector(nil)
	err := gax.Invoke(context.Background(), func(ctx context.Context, settings gax.CallSettings) error {
		return inj.InterceptUnary(ctx, "/google.spanner.v1.Spanner/ExecuteSql", nil, nil, nil,
			func(callCtx context.Context, _ string, _, _ any, _ *grpc.ClientConn, _ ...grpc.CallOption) error {
				if md, ok := metadata.FromOutgoingContext(callCtx); ok {
					if vals := md.Get(Header); len(vals) > 0 {
						seenWireIDs = append(seenWireIDs, vals[0])
					}
				}
				if attempts.Add(1) == 1 {
					return errors.New("transient attempt 1")
				}
				return nil
			},
			settings.GRPC...,
		)
	}, sharedOpt, gax.WithRetry(func() gax.Retryer {
		return WrapRetryFn(func(error) (time.Duration, bool) { return time.Nanosecond, true })
	}))
	if err != nil {
		t.Fatalf("gax.Invoke() returned unexpected error: %v", err)
	}
	wantWireIDs := []string{testCustomID, testCustomID}
	if diff := cmp.Diff(wantWireIDs, seenWireIDs); diff != "" {
		t.Fatalf("wire request IDs across retries mismatch (-want +got):\n%s", diff)
	}
}

func TestWithRequestID_ConcurrentRetriesAndHeaderOverwriteNoRace(t *testing.T) {
	t.Parallel()

	sharedOpt := WithRequestID(testCustomID)
	inj := NewHeaderInjector(nil)

	// Shared spare-capacity slices exercised concurrently by Resolve.
	sharedRaw := make([]grpc.CallOption, 1, 8)
	sharedRaw[0] = grpc.MaxCallRecvMsgSize(1024)
	sharedSeeded := make([]grpc.CallOption, 1, 8)
	seedShared := metadata.MD{Header: []string{"1.seed.1.1.1.1"}}
	sharedSeeded[0] = grpc.Header(&seedShared)

	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 32; i++ {
				for _, baseSlice := range [][]grpc.CallOption{sharedRaw, sharedSeeded} {
					cs := gax.CallSettings{GRPC: baseSlice}
					sharedOpt.Resolve(&cs)
					gotID, found := extractRequestID(cs.GRPC)
					if !found || string(gotID) != testCustomID {
						t.Errorf("goroutine %d Resolve mismatch\n Want: (%q, true)\n  Got: (%q, %v)", id, testCustomID, gotID, found)
						return
					}
				}

				// Run a retried gax.Invoke sharing sharedOpt while simulating gRPC
				// overwriting a per-RPC grpc.Header(&respMD) on attempt 1.
				respMD := metadata.MD{}
				var attempt atomic.Int32
				var seenIDs []string
				err := gax.Invoke(context.Background(), func(ctx context.Context, settings gax.CallSettings) error {
					return inj.InterceptUnary(ctx, "/google.spanner.v1.Spanner/ExecuteSql", nil, nil, nil,
						func(callCtx context.Context, _ string, _, _ any, _ *grpc.ClientConn, callOpts ...grpc.CallOption) error {
							if md, ok := metadata.FromOutgoingContext(callCtx); ok {
								if vals := md.Get(Header); len(vals) > 0 {
									seenIDs = append(seenIDs, vals[0])
								}
							}
							for _, o := range callOpts {
								if hdr, ok := o.(grpc.HeaderCallOption); ok && hdr.HeaderAddr != nil {
									*hdr.HeaderAddr = metadata.Pairs("server-timing", fmt.Sprintf("gfet4t7; dur=%d", id))
								}
							}
							if attempt.Add(1) == 1 {
								return errors.New("transient attempt 1")
							}
							return nil
						},
						settings.GRPC...,
					)
				},
					gax.WithGRPCOptions(grpc.Header(&respMD)),
					sharedOpt,
					gax.WithRetry(func() gax.Retryer {
						return WrapRetryFn(func(error) (time.Duration, bool) { return time.Nanosecond, true })
					}),
				)
				if err != nil {
					t.Errorf("goroutine %d gax.Invoke() error: %v", id, err)
					return
				}
				if w := []string{testCustomID, testCustomID}; !cmp.Equal(w, seenIDs) {
					t.Errorf("goroutine %d retry wire IDs mismatch\n Want: %v\n  Got: %v", id, w, seenIDs)
					return
				}
				if w, g := []string{fmt.Sprintf("gfet4t7; dur=%d", id)}, respMD.Get("server-timing"); !cmp.Equal(w, g) {
					t.Errorf("goroutine %d respMD server-timing mismatch\n Want: %v\n  Got: %v", id, w, g)
					return
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestCallOptions_ConcurrentSharedGRPCOptionsNoRace(t *testing.T) {
	t.Parallel()

	// 1. Realistic shared gax.WithGRPCOptions without a request-ID header (len=1, cap=1):
	//    catches in-place opts[:0] mutation on the !hasReqID branch.
	sharedNoReqID := gax.WithGRPCOptions(grpc.MaxCallRecvMsgSize(4096))

	// 2. Shared non-copying slice with spare capacity (len=1, cap=8) and no request-ID header:
	//    catches dropping opts[:len:len] in stripRequestIDGRPCOptions and dropping
	//    cs.GRPC[:len:len] in retryerWithRequestID.Resolve.
	sharedRaw := make(rawGRPCOpt, 1, 8)
	sharedRaw[0] = grpc.MaxCallRecvMsgSize(4096)

	// 3. Shared gax.WithGRPCOptions carrying a seeded request-ID header:
	//    catches in-place opts[:0] mutation on the hasReqID branch.
	seedMD := metadata.MD{Header: []string{"1.seed.1.1.1.1"}}
	sharedSeeded := gax.WithGRPCOptions(grpc.MaxCallRecvMsgSize(4096), grpc.Header(&seedMD))

	// 4. Shared gax.CallOption slice with spare capacity (len=1, cap=4):
	//    catches dropping priors[:len:len] in OptsWithNextRequestID.
	sharedPriors := make([]gax.CallOption, 1, 4)
	sharedPriors[0] = sharedRaw

	var nth atomic.Uint32
	tr := NewTracker(1, 2, &nth)
	proc := RandIDForProcess()

	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				// Case A: !hasReqID via realistic gax.WithGRPCOptions.
				w1 := tr.NewWrap()
				var csA gax.CallSettings
				sharedNoReqID.Resolve(&csA)
				w1.WithNextRetryAttempt(1).Resolve(&csA)
				wantA := fmt.Sprintf("1.%s.1.2.%d.1", proc, w1.nthRequest)
				if _, got, ok := GRPCCallOptionsToRequestID(csA.GRPC); !ok || string(got) != wantA {
					t.Errorf("goroutine %d case A mismatch\n Want: (%q, true)\n  Got: (%q, %v)", id, wantA, got, ok)
					return
				}

				// Case B: !hasReqID with spare capacity on cs.GRPC.
				w2 := tr.NewWrap()
				var csB gax.CallSettings
				sharedRaw.Resolve(&csB)
				w2.WithNextRetryAttempt(1).Resolve(&csB)
				wantB := fmt.Sprintf("1.%s.1.2.%d.1", proc, w2.nthRequest)
				if _, got, ok := GRPCCallOptionsToRequestID(csB.GRPC); !ok || string(got) != wantB {
					t.Errorf("goroutine %d case B mismatch\n Want: (%q, true)\n  Got: (%q, %v)", id, wantB, got, ok)
					return
				}

				// Case C: hasReqID override replacing seeded request-ID option.
				w3 := tr.NewWrap()
				var csC gax.CallSettings
				sharedSeeded.Resolve(&csC)
				w3.WithNextRetryAttempt(1).Resolve(&csC)
				wantC := fmt.Sprintf("1.%s.1.2.%d.1", proc, w3.nthRequest)
				if _, got, ok := GRPCCallOptionsToRequestID(csC.GRPC); !ok || string(got) != wantC {
					t.Errorf("goroutine %d case C mismatch\n Want: (%q, true)\n  Got: (%q, %v)", id, wantC, got, ok)
					return
				}

				// Case D: unary OptsWithNextRequestID + retryerWithRequestID.Resolve
				// on shared priors (cap=4) and shared cs.GRPC (cap=8).
				var csD gax.CallSettings
				for _, o := range tr.OptsWithNextRequestID(sharedPriors) {
					o.Resolve(&csD)
				}
				if _, got, ok := GRPCCallOptionsToRequestID(csD.GRPC); !ok || got == "" {
					t.Errorf("goroutine %d case D missing unary reqID\n Want: non-empty, true\n  Got: (%q, %v)", id, got, ok)
					return
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestHeaderInjector_InterceptUnary(t *testing.T) {
	t.Parallel()

	origErr := errors.New("rpc boom")

	tests := []struct {
		name             string
		newInjector      func(augmentCalls *atomic.Int32) *HeaderInjector
		includeReqIDOpt  bool
		invokerErr       error
		wantHeader       string
		wantAugmentCalls int32
		wantExactErr     error
		wantErrContains  string
	}{
		{
			name: "augments non-EOF error and injects header",
			newInjector: func(augmentCalls *atomic.Int32) *HeaderInjector {
				return NewHeaderInjector(func(err error, reqID string) error {
					augmentCalls.Add(1)
					return errors.New(err.Error() + " [reqID=" + reqID + "]")
				})
			},
			includeReqIDOpt:  true,
			invokerErr:       origErr,
			wantHeader:       testCustomID,
			wantAugmentCalls: 1,
			wantErrContains:  "[reqID=" + testCustomID + "]",
		},
		{
			name: "skips io.EOF without invoking augmenter",
			newInjector: func(augmentCalls *atomic.Int32) *HeaderInjector {
				return NewHeaderInjector(func(err error, reqID string) error {
					augmentCalls.Add(1)
					return errors.New("should not wrap EOF")
				})
			},
			includeReqIDOpt:  true,
			invokerErr:       io.EOF,
			wantHeader:       testCustomID,
			wantAugmentCalls: 0,
			wantExactErr:     io.EOF,
		},
		{
			name: "nil error does not invoke augmenter",
			newInjector: func(augmentCalls *atomic.Int32) *HeaderInjector {
				return NewHeaderInjector(func(err error, reqID string) error {
					augmentCalls.Add(1)
					return errors.New("should not wrap nil")
				})
			},
			includeReqIDOpt:  true,
			invokerErr:       nil,
			wantHeader:       testCustomID,
			wantAugmentCalls: 0,
			wantExactErr:     nil,
		},
		{
			name: "no request-ID option injects no header and skips augmenter",
			newInjector: func(augmentCalls *atomic.Int32) *HeaderInjector {
				return NewHeaderInjector(func(err error, reqID string) error {
					augmentCalls.Add(1)
					return errors.New("should not augment without request ID")
				})
			},
			includeReqIDOpt:  false,
			invokerErr:       origErr,
			wantHeader:       "",
			wantAugmentCalls: 0,
			wantExactErr:     origErr,
		},
		{
			name: "nil-returning augmenter preserves original error",
			newInjector: func(augmentCalls *atomic.Int32) *HeaderInjector {
				return NewHeaderInjector(func(error, string) error {
					augmentCalls.Add(1)
					return nil
				})
			},
			includeReqIDOpt:  true,
			invokerErr:       origErr,
			wantHeader:       testCustomID,
			wantAugmentCalls: 1,
			wantExactErr:     origErr,
		},
		{
			name: "nil augmenter injects header and preserves error",
			newInjector: func(*atomic.Int32) *HeaderInjector {
				return NewHeaderInjector(nil)
			},
			includeReqIDOpt:  true,
			invokerErr:       origErr,
			wantHeader:       testCustomID,
			wantAugmentCalls: 0,
			wantExactErr:     origErr,
		},
		{
			name: "nil HeaderInjector injects header and preserves error",
			newInjector: func(*atomic.Int32) *HeaderInjector {
				return nil
			},
			includeReqIDOpt:  true,
			invokerErr:       origErr,
			wantHeader:       testCustomID,
			wantAugmentCalls: 0,
			wantExactErr:     origErr,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var augmentCalls atomic.Int32
			inj := tc.newInjector(&augmentCalls)

			var cs gax.CallSettings
			if tc.includeReqIDOpt {
				WithRequestID(testCustomID).Resolve(&cs)
			}

			var seenHeader string
			gotErr := inj.InterceptUnary(
				context.Background(),
				"/google.spanner.v1.Spanner/ExecuteSql",
				nil,
				nil,
				nil,
				func(ctx context.Context, _ string, _, _ any, _ *grpc.ClientConn, _ ...grpc.CallOption) error {
					if md, ok := metadata.FromOutgoingContext(ctx); ok {
						if vals := md.Get(Header); len(vals) > 0 {
							seenHeader = vals[0]
						}
					}
					return tc.invokerErr
				},
				cs.GRPC...,
			)

			if tc.wantHeader != seenHeader {
				t.Fatalf("outgoing %s header mismatch\n Want: %q\n  Got: %q", Header, tc.wantHeader, seenHeader)
			}
			if tc.wantAugmentCalls != augmentCalls.Load() {
				t.Fatalf("augmenter call count mismatch\n Want: %d\n  Got: %d", tc.wantAugmentCalls, augmentCalls.Load())
			}
			if tc.wantErrContains != "" {
				if gotErr == nil || !strings.Contains(gotErr.Error(), tc.wantErrContains) {
					t.Fatalf("InterceptUnary() error mismatch\n Want: containing %q\n  Got: %v", tc.wantErrContains, gotErr)
				}
				return
			}
			if tc.wantExactErr != gotErr {
				t.Fatalf("InterceptUnary() error mismatch\n Want: %v\n  Got: %v", tc.wantExactErr, gotErr)
			}
		})
	}
}

func TestHeaderInjector_InterceptStream(t *testing.T) {
	t.Parallel()

	openErr := errors.New("stream open boom")
	msgErr := errors.New("stream msg boom")

	tests := []struct {
		name             string
		newInjector      func(augmentedIDs *[]string) *HeaderInjector
		includeReqIDOpt  bool
		returnStream     bool
		openErr          error
		wantHeader       string
		wantOpenContains string
		wantExactOpenErr error
		wantUnwrapped    bool
		checkStreamOps   bool
		wantAugmentedIDs []string
	}{
		{
			name: "wraps stream with WithRequestID and augments SendMsg and RecvMsg while skipping io.EOF",
			newInjector: func(augmentedIDs *[]string) *HeaderInjector {
				return NewHeaderInjector(func(err error, reqID string) error {
					*augmentedIDs = append(*augmentedIDs, reqID)
					return errors.New(err.Error() + " req=" + reqID)
				})
			},
			includeReqIDOpt:  true,
			returnStream:     true,
			wantHeader:       testCustomID,
			checkStreamOps:   true,
			wantAugmentedIDs: []string{testCustomID, testCustomID},
		},
		{
			name: "streamer error with nil ClientStream augments open error",
			newInjector: func(augmentedIDs *[]string) *HeaderInjector {
				return NewHeaderInjector(func(err error, reqID string) error {
					*augmentedIDs = append(*augmentedIDs, reqID)
					return errors.New(err.Error() + " req=" + reqID)
				})
			},
			includeReqIDOpt:  true,
			returnStream:     false,
			openErr:          openErr,
			wantHeader:       testCustomID,
			wantOpenContains: "req=" + testCustomID,
			wantAugmentedIDs: []string{testCustomID},
		},
		{
			name: "streamer error with non-nil ClientStream augments open error and stream errors",
			newInjector: func(augmentedIDs *[]string) *HeaderInjector {
				return NewHeaderInjector(func(err error, reqID string) error {
					*augmentedIDs = append(*augmentedIDs, reqID)
					return errors.New(err.Error() + " req=" + reqID)
				})
			},
			includeReqIDOpt:  true,
			returnStream:     true,
			openErr:          openErr,
			wantHeader:       testCustomID,
			wantOpenContains: "req=" + testCustomID,
			checkStreamOps:   true,
			wantAugmentedIDs: []string{testCustomID, testCustomID, testCustomID},
		},
		{
			name: "no request-ID option injects no header, returns unwrapped stream, and skips augmenter",
			newInjector: func(augmentedIDs *[]string) *HeaderInjector {
				return NewHeaderInjector(func(err error, reqID string) error {
					*augmentedIDs = append(*augmentedIDs, reqID)
					return errors.New("should not augment without request ID")
				})
			},
			includeReqIDOpt:  false,
			returnStream:     true,
			openErr:          openErr,
			wantHeader:       "",
			wantExactOpenErr: openErr,
			wantUnwrapped:    true,
		},
		{
			name: "nil augmenter injects header and returns unwrapped stream",
			newInjector: func(*[]string) *HeaderInjector {
				return NewHeaderInjector(nil)
			},
			includeReqIDOpt: true,
			returnStream:    true,
			wantHeader:      testCustomID,
			wantUnwrapped:   true,
		},
		{
			name: "nil HeaderInjector injects header and returns unwrapped stream",
			newInjector: func(*[]string) *HeaderInjector {
				return nil
			},
			includeReqIDOpt: true,
			returnStream:    true,
			wantHeader:      testCustomID,
			wantUnwrapped:   true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var augmentedIDs []string
			inj := tc.newInjector(&augmentedIDs)

			var cs gax.CallSettings
			if tc.includeReqIDOpt {
				WithRequestID(testCustomID).Resolve(&cs)
			}

			var rawStream *fakeClientStream
			if tc.returnStream {
				rawStream = &fakeClientStream{recvErr: msgErr}
			}

			var seenHeader string
			st, gotErr := inj.InterceptStream(
				context.Background(),
				&grpc.StreamDesc{ServerStreams: true},
				nil,
				"/google.spanner.v1.Spanner/ExecuteStreamingSql",
				func(callCtx context.Context, _ *grpc.StreamDesc, _ *grpc.ClientConn, _ string, _ ...grpc.CallOption) (grpc.ClientStream, error) {
					if md, ok := metadata.FromOutgoingContext(callCtx); ok {
						if vals := md.Get(Header); len(vals) > 0 {
							seenHeader = vals[0]
						}
					}
					if rawStream == nil {
						return nil, tc.openErr
					}
					return rawStream, tc.openErr
				},
				cs.GRPC...,
			)

			if tc.wantHeader != seenHeader {
				t.Fatalf("outgoing %s header mismatch\n Want: %q\n  Got: %q", Header, tc.wantHeader, seenHeader)
			}
			if tc.wantOpenContains != "" {
				if gotErr == nil || !strings.Contains(gotErr.Error(), tc.wantOpenContains) {
					t.Fatalf("InterceptStream() error mismatch\n Want: containing %q\n  Got: %v", tc.wantOpenContains, gotErr)
				}
			} else if tc.wantExactOpenErr != gotErr {
				t.Fatalf("InterceptStream() error mismatch\n Want: %v\n  Got: %v", tc.wantExactOpenErr, gotErr)
			}
			if tc.wantUnwrapped && st != rawStream {
				t.Fatalf("InterceptStream() returned wrapped stream\n Want: %T (%p)\n  Got: %T (%p)", rawStream, rawStream, st, st)
			}
			if tc.checkStreamOps {
				if sErr := st.SendMsg(nil); sErr == nil || !strings.Contains(sErr.Error(), testCustomID) {
					t.Fatalf("SendMsg() error mismatch\n Want: containing %q\n  Got: %v", testCustomID, sErr)
				}
				if rErr := st.RecvMsg(nil); rErr == nil || !strings.Contains(rErr.Error(), testCustomID) {
					t.Fatalf("RecvMsg() error mismatch\n Want: containing %q\n  Got: %v", testCustomID, rErr)
				}
				rawStream.recvErr = io.EOF
				if eofErr := st.RecvMsg(nil); eofErr != io.EOF {
					t.Fatalf("RecvMsg(io.EOF) mismatch\n Want: %v\n  Got: %v", io.EOF, eofErr)
				}
			}
			if diff := cmp.Diff(tc.wantAugmentedIDs, augmentedIDs); diff != "" {
				t.Fatalf("augmented request IDs mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestHeaderInjector_RecordsOpenTelemetrySpanAttribute(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		stream          bool
		includeReqIDOpt bool
		wantAttr        string
	}{
		{
			name:            "unary with request ID records span attribute",
			stream:          false,
			includeReqIDOpt: true,
			wantAttr:        testCustomID,
		},
		{
			name:            "stream with request ID records span attribute",
			stream:          true,
			includeReqIDOpt: true,
			wantAttr:        testCustomID,
		},
		{
			name:            "unary without request ID does not record span attribute",
			stream:          false,
			includeReqIDOpt: false,
			wantAttr:        "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			recorder := tracetest.NewSpanRecorder()
			provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
			defer func() { _ = provider.Shutdown(context.Background()) }()
			ctx, span := provider.Tracer("test").Start(context.Background(), "rpc")

			var cs gax.CallSettings
			if tc.includeReqIDOpt {
				WithRequestID(testCustomID).Resolve(&cs)
			}

			inj := NewHeaderInjector(nil)
			if tc.stream {
				_, err := inj.InterceptStream(
					ctx,
					&grpc.StreamDesc{ServerStreams: true},
					nil,
					"/google.spanner.v1.Spanner/ExecuteStreamingSql",
					func(context.Context, *grpc.StreamDesc, *grpc.ClientConn, string, ...grpc.CallOption) (grpc.ClientStream, error) {
						return &fakeClientStream{}, nil
					},
					cs.GRPC...,
				)
				if err != nil {
					t.Fatalf("InterceptStream() unexpected error: %v", err)
				}
			} else {
				err := inj.InterceptUnary(
					ctx,
					"/google.spanner.v1.Spanner/ExecuteSql",
					nil,
					nil,
					nil,
					func(context.Context, string, any, any, *grpc.ClientConn, ...grpc.CallOption) error {
						return nil
					},
					cs.GRPC...,
				)
				if err != nil {
					t.Fatalf("InterceptUnary() unexpected error: %v", err)
				}
			}
			span.End()

			ended := recorder.Ended()
			if w, g := 1, len(ended); w != g {
				t.Fatalf("ended span count mismatch\n Want: %d\n  Got: %d", w, g)
			}
			var (
				gotAttr   string
				foundAttr bool
			)
			for _, attr := range ended[0].Attributes() {
				if string(attr.Key) == spanAttr {
					gotAttr = attr.Value.AsString()
					foundAttr = true
				}
			}
			wantFound := tc.wantAttr != ""
			if wantFound != foundAttr || tc.wantAttr != gotAttr {
				t.Fatalf("span attribute %s mismatch\n Want: (%q, %v)\n  Got: (%q, %v)", spanAttr, tc.wantAttr, wantFound, gotAttr, foundAttr)
			}
		})
	}
}

func BenchmarkExtractRequestID(b *testing.B) {
	var literalCS gax.CallSettings
	WithRequestID(testCustomID).Resolve(&literalCS)
	md := metadata.MD{Header: []string{testCustomID}}

	cases := []struct {
		name string
		opts []grpc.CallOption
	}{
		{name: "literalRequestIDGRPCOption", opts: literalCS.GRPC},
		{name: "grpcHeaderCallOption", opts: []grpc.CallOption{grpc.Header(&md)}},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if id, ok := extractRequestID(tc.opts); !ok || id == "" {
					b.Fatal("expected request ID")
				}
			}
		})
	}
}

func TestFormatAttemptRequestID(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		id      string
		attempt uint32
		want    string
	}{
		{name: "empty request ID", id: "", attempt: 2, want: ""},
		{name: "first attempt unchanged", id: "1.abc.1.1.5.1", attempt: 1, want: "1.abc.1.1.5.1"},
		{name: "zero attempt unchanged", id: "1.abc.1.1.5.1", attempt: 0, want: "1.abc.1.1.5.1"},
		{name: "increments standard request ID", id: "1.abc.1.1.5.1", attempt: 3, want: "1.abc.1.1.5.3"},
		{name: "increments non-1 base attempt", id: "custom.10.2", attempt: 3, want: "custom.10.4"},
		{name: "non-numeric suffix unchanged", id: "custom.req", attempt: 2, want: "custom.req"},
		{name: "zero suffix unchanged", id: "custom.0", attempt: 2, want: "custom.0"},
		{name: "trailing dot unchanged", id: "custom.", attempt: 2, want: "custom."},
		{name: "dots only unchanged", id: "...", attempt: 2, want: "..."},
		{name: "no dot unchanged", id: "nodots", attempt: 2, want: "nodots"},
		{name: "uint32 overflow unchanged", id: "1.abc.1.1.1.4294967295", attempt: 2, want: "1.abc.1.1.1.4294967295"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got := FormatAttemptRequestID(tc.id, tc.attempt)
			if got != tc.want {
				t.Fatalf("FormatAttemptRequestID(%q, %d) mismatch\n Want: %q\n  Got: %q", tc.id, tc.attempt, tc.want, got)
			}
			if wantKey, gotKey := RequestID(tc.id).LogicalRequestKey(), RequestID(got).LogicalRequestKey(); wantKey != gotKey {
				t.Fatalf("LogicalRequestKey() changed for (%q, %d)\n Want: %q\n  Got: %q", tc.id, tc.attempt, wantKey, gotKey)
			}
		})
	}
}
