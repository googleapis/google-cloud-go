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

package internal

import (
	"context"
	"sync"

	spb "cloud.google.com/go/bigtable/apiv2/bigtablepb"
	btopt "cloud.google.com/go/bigtable/internal/option"
	gtransport "google.golang.org/api/transport/grpc"
	"google.golang.org/grpc"
)

var (
	_ gtransport.ConnPool      = (*ManagedSessionChannelPool)(nil)
	_ ChannelPoolConfigUpdater = (*ManagedSessionChannelPool)(nil)
	_ poolStarter              = (*ManagedSessionChannelPool)(nil)
)

// ManagedSessionChannelPool pairs a session-client BigtableChannelPool with
// its lifecycle scale monitor (SessionAwareScaleMonitor by default, or
// DynamicScaleMonitor when session-aware sizing is disabled).
//
// Bundling the pool and its monitor behind gtransport.ConnPool and
// ChannelPoolConfigUpdater lets both the primary DirectAccess pool and a
// lazily created CloudPath fallback pool inside FallbackChannelPool share
// uniform Start / UpdateConfig / Close lifecycle ordering: the scale monitor
// always stops before the underlying BigtableChannelPool closes.
type ManagedSessionChannelPool struct {
	pool *BigtableChannelPool
	sam  *SessionAwareScaleMonitor
	dsm  *DynamicScaleMonitor

	mu      sync.Mutex
	started bool
	closed  bool
}

// NewManagedSessionChannelPool wraps pool with either a
// SessionAwareScaleMonitor (disableSessionAware == false) or a
// DynamicScaleMonitor (disableSessionAware == true). Call Start(ctx) to start
// the scale monitor and Close() to stop it and close pool.
func NewManagedSessionChannelPool(pool *BigtableChannelPool, disableSessionAware bool) *ManagedSessionChannelPool {
	m := &ManagedSessionChannelPool{pool: pool}
	if pool == nil {
		return m
	}
	if disableSessionAware {
		m.dsm = NewDynamicScaleMonitor(btopt.DefaultDynamicChannelPoolConfig(), pool)
	} else {
		m.sam = NewSessionAwareScaleMonitor(pool)
	}
	return m
}

// Start starts the attached scale monitor. Idempotent and safe to call after
// Close (becomes a no-op).
func (m *ManagedSessionChannelPool) Start(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.started || m.closed || m.pool == nil {
		return
	}
	m.started = true
	if m.sam != nil {
		m.sam.Start(ctx)
	}
	if m.dsm != nil {
		m.dsm.Start(ctx)
	}
}

// UpdateConfig forwards server-driven ChannelPoolConfiguration sizing updates
// to the SessionAwareScaleMonitor (no-op when session-aware sizing is disabled).
func (m *ManagedSessionChannelPool) UpdateConfig(cfg *spb.SessionClientConfiguration_ChannelPoolConfiguration) {
	if m.sam == nil || cfg == nil {
		return
	}
	if err := m.sam.OnConfig(cfg); err != nil {
		btopt.Debugf(nil, "bigtable_session: ignoring invalid ChannelPoolConfiguration update: %v", err)
	}
}

// Close stops the attached scale monitor before closing the underlying
// BigtableChannelPool. Safe to call multiple times; subsequent calls return nil.
func (m *ManagedSessionChannelPool) Close() error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	m.closed = true
	started := m.started
	m.mu.Unlock()

	if started {
		if m.sam != nil {
			m.sam.Stop()
		}
		if m.dsm != nil {
			m.dsm.Stop()
		}
	}
	if m.pool != nil {
		return m.pool.Close()
	}
	return nil
}

// ChannelPool returns the underlying BigtableChannelPool.
func (m *ManagedSessionChannelPool) ChannelPool() *BigtableChannelPool {
	return m.pool
}

// IsDirectAccess reports whether the underlying pool initialized on DirectAccess.
func (m *ManagedSessionChannelPool) IsDirectAccess() bool {
	return m.pool != nil && m.pool.IsDirectAccess()
}

// Invoke delegates to the underlying BigtableChannelPool.
func (m *ManagedSessionChannelPool) Invoke(ctx context.Context, method string, args any, reply any, opts ...grpc.CallOption) error {
	return m.pool.Invoke(ctx, method, args, reply, opts...)
}

// NewStream delegates to the underlying BigtableChannelPool.
func (m *ManagedSessionChannelPool) NewStream(ctx context.Context, desc *grpc.StreamDesc, method string, opts ...grpc.CallOption) (grpc.ClientStream, error) {
	return m.pool.NewStream(ctx, desc, method, opts...)
}

// Conn delegates to the underlying BigtableChannelPool.
func (m *ManagedSessionChannelPool) Conn() *grpc.ClientConn {
	return m.pool.Conn()
}

// Num delegates to the underlying BigtableChannelPool.
func (m *ManagedSessionChannelPool) Num() int {
	return m.pool.Num()
}
