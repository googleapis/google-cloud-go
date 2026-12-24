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

package accelerator

import (
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"

	v2pb "cloud.google.com/go/bigtable/apiv2/bigtablepb"
	"cloud.google.com/go/bigtable/internal/accelerator/adapters"
	"cloud.google.com/go/bigtable/internal/session"
	btransport "cloud.google.com/go/bigtable/internal/transport"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	gmetadata "google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// channelConn is implemented by both *Channel (session-only) and
// *FallbackChannel (session + classic). Server.channel uses this interface so
// either can be passed to NewServer without a code change at the call site.
type channelConn interface {
	grpc.ClientConnInterface
	Close() error
}

var _ channelConn = (*Channel)(nil)
var _ channelConn = (*FallbackChannel)(nil)

// FallbackChannel wraps a session Channel with a bigtable.Client classic
// fallback. On codes.Unimplemented from the session backend (indicating the
// target (instance, appProfile) does not support session serving) it
// transparently retries the RPC via the classic path. A sticky breaker prevents
// re-trying session for that (instance, appProfile) after the first backend
// Unimplemented so subsequent RPCs skip session entirely.
//
// The sticky flag is scoped to (instance, appProfile), not the entire instance:
// session enablement / allowlisting can differ across app profiles on the same
// instance, so routing a tripped (instance, appProfile) to classic allows other
// app profiles and instances in the same daemon to continue using sessions.
//
// UNIMPLEMENTED that originates inside the daemon (unsupported request shapes
// from validateSingleRowReadRequest, or methods the daemon does not serve) is
// NOT caught here — it propagates to the caller as-is, letting the Python
// client's per-method breaker handle it. Only backend-originated
// Unimplemented (from RecvMsg, after a valid session dispatch) trips the
// sticky flag and redirects to classic.
type FallbackChannel struct {
	session        *Channel
	classic        *classicFallback
	tripped        atomic.Bool
	trippedClients sync.Map // clientKey (project, instance, appProfile) -> bool
}

// NewFallbackChannel constructs a FallbackChannel. It dials a new
// bigtable.Client (classic path) in addition to the caller-supplied session
// Channel. project, instance, appProfile, and opts should match those used
// to construct the session Channel so both paths dial the same Bigtable scope
// with the same credentials.
func NewFallbackChannel(ctx context.Context, session *Channel, project, instance, appProfile string, opts ...option.ClientOption) (*FallbackChannel, error) {
	cf, err := newClassicFallback(ctx, project, instance, appProfile, opts...)
	if err != nil {
		return nil, err
	}
	return &FallbackChannel{session: session, classic: cf}, nil
}

func (fc *FallbackChannel) isPinnedClient() bool {
	if fc.session != nil {
		return fc.session.instance != "" && fc.session.appProfile != ""
	}
	if fc.classic != nil {
		return fc.classic.instance != "" && fc.classic.appProfile != ""
	}
	return true
}

func (fc *FallbackChannel) isClientTripped(project, instanceID, appProfile string) bool {
	if fc.tripped.Load() {
		return true
	}
	if instanceID != "" {
		_, ok := fc.trippedClients.Load(clientKey{project: project, instance: instanceID, appProfile: appProfile})
		return ok
	}
	return false
}

func (fc *FallbackChannel) tripClient(project, instanceID, appProfile string) {
	if fc.isPinnedClient() || instanceID == "" {
		fc.tripped.Store(true)
		if instanceID != "" {
			fc.trippedClients.Store(clientKey{project: project, instance: instanceID, appProfile: appProfile}, true)
		}
		if fc.session != nil {
			fc.session.closeAsync()
		}
		return
	}
	fc.trippedClients.Store(clientKey{project: project, instance: instanceID, appProfile: appProfile}, true)
	if fc.session != nil {
		fc.session.closeClient(project, instanceID, appProfile)
	}
}

// shouldFallbackAfterTrip reports whether err came from session teardown
// triggered by a concurrent tripClient call for (project, instanceID,
// appProfile) (rather than caller cancellation or an unrelated server error).
func (fc *FallbackChannel) shouldFallbackAfterTrip(ctx context.Context, project, instanceID, appProfile string, err error) bool {
	if ctx.Err() != nil || !fc.isClientTripped(project, instanceID, appProfile) {
		return false
	}
	return errors.Is(err, session.ErrClientClosed) ||
		errors.Is(err, btransport.ErrPoolClosed) ||
		status.Code(err) == codes.Unavailable
}

func extractInstanceFromMutateRowReq(req *v2pb.MutateRowRequest) string {
	res, err := adapters.DefaultMutateRowRequestAdapter.ExtractResource(req)
	if err != nil {
		return ""
	}
	_, instanceID, _, _ := splitResourceName(res.Name)
	return instanceID
}

// extractScopeFromReadRowsReq returns the project and instance req's resource
// name targets, or empty strings if the name is malformed.
func extractScopeFromReadRowsReq(req *v2pb.ReadRowsRequest) (project, instanceID string) {
	res, err := adapters.DefaultReadRowRequestAdapter.ExtractResource(req)
	if err != nil {
		return "", ""
	}
	project, instanceID, _, _ = splitResourceName(res.Name)
	return project, instanceID
}

// Invoke implements grpc.ClientConnInterface for unary RPCs (MutateRow).
// Session is tried first when the target instance is not tripped and the
// server-driven SessionLoad diverter selects the session path; on
// codes.Unimplemented the sticky flag is set and classic is used instead.
func (fc *FallbackChannel) Invoke(ctx context.Context, method string, args, reply interface{}, opts ...grpc.CallOption) error {
	if method != v2pb.Bigtable_MutateRow_FullMethodName {
		return status.Errorf(codes.Unimplemented, "accelerator fallback: unary method %s not supported", method)
	}
	req, ok := args.(*v2pb.MutateRowRequest)
	if !ok {
		return status.Errorf(codes.Internal, "accelerator fallback: unexpected request type %T for MutateRow", args)
	}

	resource, err := adapters.DefaultMutateRowRequestAdapter.ExtractResource(req)
	if err != nil {
		return err
	}
	project, instanceID, appProfile, err := fc.session.validateResource(resource)
	if err != nil {
		return err
	}
	if !fc.isClientTripped(project, instanceID, appProfile) {
		useSession, err := fc.session.useSessionForMethod(ctx, project, instanceID, appProfile, btransport.ScopeMethodMutateRow)
		if err != nil {
			if !fc.shouldFallbackAfterTrip(ctx, project, instanceID, appProfile, err) {
				return err
			}
			useSession = false
		}
		if useSession {
			err := fc.session.Invoke(ctx, method, args, reply, opts...)
			if err == nil {
				return nil
			}
			if status.Code(err) == codes.Unimplemented {
				fc.tripClient(project, instanceID, appProfile)
			} else if !fc.shouldFallbackAfterTrip(ctx, project, instanceID, appProfile, err) {
				return err
			}
		}
	}

	return fc.classic.MutateRow(ctx, resource, req)
}

// NewStream implements grpc.ClientConnInterface for streaming RPCs (ReadRows).
// Returns a fallbackReadRowsStream that tries session first and falls back to
// classic on codes.Unimplemented from the session backend.
func (fc *FallbackChannel) NewStream(ctx context.Context, desc *grpc.StreamDesc, method string, opts ...grpc.CallOption) (grpc.ClientStream, error) {
	if method != v2pb.Bigtable_ReadRows_FullMethodName {
		return nil, status.Errorf(codes.Unimplemented, "accelerator fallback: streaming method %s not supported", method)
	}

	if fc.tripped.Load() {
		return &fallbackReadRowsStream{ctx: ctx, fc: fc}, nil
	}
	// Channel.NewStream for ReadRows always succeeds — it returns a
	// readRowsClientStream immediately without contacting the backend.
	// Unimplemented only surfaces later from RecvMsg when the backend rejects
	// the session dispatch. Propagate any unexpected error as-is.
	inner, err := fc.session.NewStream(ctx, desc, method, opts...)
	if err != nil {
		return nil, err
	}
	return &fallbackReadRowsStream{ctx: ctx, fc: fc, inner: inner}, nil
}

// Close shuts down both the session Channel and the classic fallback.
func (fc *FallbackChannel) Close() error {
	return errors.Join(fc.session.Close(), fc.classic.Close())
}

// fallbackReadRowsStream implements grpc.ClientStream for the ReadRows RPC.
// It tries the session stream (inner) first and transparently retries via the
// classic bigtable.Client when the session backend returns Unimplemented.
//
// Concurrency contract: same as readRowsClientStream — drive sequentially from
// a single goroutine. SendMsg must be called exactly once before RecvMsg.
//
// Two kinds of UNIMPLEMENTED are distinguished by where they appear:
//
//   - From inner.SendMsg: the request shape is not supported by session (e.g. a
//     range scan or reversed read). This error propagates to the caller as-is;
//     the sticky breaker is NOT set. The caller (Python client) handles it with
//     its per-method native fallback.
//
//   - From inner.RecvMsg: the session backend returned Unimplemented, meaning
//     the instance does not have session serving enabled. The sticky breaker is
//     set and the same request is immediately retried via classic.
type fallbackReadRowsStream struct {
	ctx context.Context
	fc  *FallbackChannel

	// inner is nil when fc was already tripped at NewStream time or when
	// NewStream itself returned Unimplemented; otherwise it is the session stream.
	inner grpc.ClientStream

	// req is buffered from SendMsg for use in the classic fallback path.
	req        *v2pb.ReadRowsRequest
	project    string
	instanceID string
	appProfile string
	sent       bool

	// Terminal state.
	done        bool
	terminalErr error
}

func (s *fallbackReadRowsStream) Header() (gmetadata.MD, error) {
	if s.inner != nil {
		return s.inner.Header()
	}
	return nil, nil
}
func (s *fallbackReadRowsStream) Trailer() gmetadata.MD {
	if s.inner != nil {
		return s.inner.Trailer()
	}
	return nil
}
func (s *fallbackReadRowsStream) CloseSend() error {
	if s.inner != nil {
		return s.inner.CloseSend()
	}
	return nil
}
func (s *fallbackReadRowsStream) Context() context.Context { return s.ctx }

// SendMsg buffers the request and forwards it to the session stream (if any).
// An Unimplemented from the session stream means the request shape is not
// supported — that error propagates directly; the sticky breaker is not set.
func (s *fallbackReadRowsStream) SendMsg(m any) error {
	if s.sent {
		return status.Error(codes.Internal, "accelerator fallback: ReadRows SendMsg called more than once")
	}
	req, ok := m.(*v2pb.ReadRowsRequest)
	if !ok {
		return status.Errorf(codes.Internal, "accelerator fallback: unexpected request type %T for ReadRows", m)
	}
	s.req = req
	s.sent = true

	// Validate request shape before consulting the diverter or dialing a
	// session client so unsupported shapes (multi-row, range scans, reversed)
	// return codes.Unimplemented without skewing Diverter pick counts or
	// reaching classicFallback.ReadRow.
	if err := validateSingleRowReadRequest(req); err != nil {
		return err
	}

	if s.inner != nil && s.fc != nil && s.fc.session != nil {
		resource, err := adapters.DefaultReadRowRequestAdapter.ExtractResource(req)
		if err != nil {
			return err
		}
		project, instanceID, appProfile, err := s.fc.session.validateResource(resource)
		if err != nil {
			return err
		}
		s.project = project
		s.instanceID = instanceID
		s.appProfile = appProfile
		if s.fc.isClientTripped(project, instanceID, appProfile) {
			s.inner = nil
		} else {
			useSession, err := s.fc.session.useSessionForMethod(s.ctx, project, instanceID, appProfile, btransport.ScopeMethodReadRow)
			if err != nil {
				if !s.fc.shouldFallbackAfterTrip(s.ctx, project, instanceID, appProfile, err) {
					return err
				}
				useSession = false
			}
			if !useSession {
				s.inner = nil
			}
		}
	}
	if s.inner == nil {
		return nil
	}
	// Forward to session. Any error — including Unimplemented for unsupported
	// shapes — propagates to the caller. Do NOT catch Unimplemented here: a
	// shape-based Unimplemented is per-request, not an instance-level condition,
	// and the caller's native fallback handles it.
	return s.inner.SendMsg(req)
}

// RecvMsg drives the session stream on the first call; if the session backend
// returns Unimplemented it trips the sticky flag and retries via classic.
func (s *fallbackReadRowsStream) RecvMsg(m any) error {
	if s.done {
		return s.terminalErr
	}
	if !s.sent {
		return status.Error(codes.Internal, "accelerator fallback: ReadRows RecvMsg called before SendMsg")
	}
	resp, ok := m.(*v2pb.ReadRowsResponse)
	if !ok {
		return status.Errorf(codes.Internal, "accelerator fallback: unexpected reply type %T for ReadRows", m)
	}

	if s.inner != nil {
		err := s.inner.RecvMsg(resp)
		if err == nil {
			// Successful session response. This includes the missing-row case:
			// readRowsClientStream always returns nil on its first RecvMsg call
			// (even when the row was not found), setting resp to an empty
			// ReadRowsResponse with no chunks. io.EOF is only returned on a
			// subsequent call, which is guarded by s.done above and never reached.
			s.done = true
			s.terminalErr = io.EOF
			return nil
		}
		proj, inst, ap := s.resolvedClientKey()
		switch {
		case status.Code(err) == codes.Unimplemented:
			// Backend-originated Unimplemented: (instance, appProfile) lacks session serving.
			// Trip the sticky breaker for this (instance, appProfile) and fall through to classic below.
			s.fc.tripClient(proj, inst, ap)
			s.inner = nil
		case s.fc.shouldFallbackAfterTrip(s.ctx, proj, inst, ap, err):
			s.inner = nil
		default:
			return s.terminate(err)
		}
	}

	// Classic path: bigtable.Client.ReadRow with full client retry logic.
	resource, err := adapters.DefaultReadRowRequestAdapter.ExtractResource(s.req)
	if err != nil {
		return s.terminate(err)
	}
	classicResp, err := s.fc.classic.ReadRow(s.ctx, resource, s.req)
	if err != nil {
		return s.terminate(err)
	}
	proto.Reset(resp)
	if classicResp != nil {
		proto.Merge(resp, classicResp)
	}
	s.done = true
	s.terminalErr = io.EOF
	return nil
}

func (s *fallbackReadRowsStream) resolvedClientKey() (project, instanceID, appProfile string) {
	if s.instanceID != "" {
		return s.project, s.instanceID, s.appProfile
	}
	if s.req == nil {
		return "", "", ""
	}
	project, instanceID = extractScopeFromReadRowsReq(s.req)
	appProfile = s.req.GetAppProfileId()
	if s.fc != nil && s.fc.session != nil {
		if resolved, err := s.fc.session.resolveAppProfile(appProfile); err == nil {
			appProfile = resolved
		}
	}
	return project, instanceID, appProfile
}

func (s *fallbackReadRowsStream) terminate(err error) error {
	s.done = true
	s.terminalErr = err
	return err
}
