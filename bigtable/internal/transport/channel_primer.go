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
	"fmt"
	"net/url"

	btpb "cloud.google.com/go/bigtable/apiv2/bigtablepb"
	btopt "cloud.google.com/go/bigtable/internal/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

// ChannelPrimer warms a freshly-dialed Bigtable channel before it is put
// into rotation. The pool's connection factory consults the registered
// primer after every successful dial; a nil ChannelPrimer means the pool
// skips priming entirely and hands the raw connection straight to the
// pool.
//
// Implementations differ in HOW the channel is warmed:
//   - pingAndWarmChannelPrimer issues a PingAndWarm against the configured
//     instance / app profile with the supplied feature-flag metadata
//     (used by the classic channel pool factory).
//   - getClientConfigChannelPrimer issues a GetClientConfiguration against
//     the configured instance / app profile (used by session channel pools
//     so newly dialed channels complete transport/ALTS setup before serving
//     OpenSession streams).
//   - NoOpChannelPrimer skips priming entirely. Prefer this over nil at
//     construction sites where "no priming" is a deliberate choice (e.g.
//     unit tests) rather than a placeholder waiting for a real primer.
type ChannelPrimer interface {
	// Prime warms conn so the next request served by it does not pay the
	// first-RPC connection-setup cost. The factory wraps Prime in a retry
	// loop, so transient errors should propagate as-is.
	Prime(ctx context.Context, conn *BigtableConn) error
}

// NoOpChannelPrimer explicitly disables per-connection priming.
// Passing NoOpChannelPrimer{} makes the "no priming" choice explicit at
// the construction site instead of relying on nil-as-sentinel.
type NoOpChannelPrimer struct{}

// Prime is a no-op — the channel is returned unprimed.
func (NoOpChannelPrimer) Prime(_ context.Context, _ *BigtableConn) error {
	return nil
}

// pingAndWarmChannelPrimer primes a channel by issuing a PingAndWarm RPC
// against the configured instance + app profile, carrying the supplied
// feature-flag metadata. Stateless aside from the configured identifiers,
// so a single primer instance is shared across all dials in a pool.
type pingAndWarmChannelPrimer struct {
	instanceName   string
	appProfile     string
	featureFlagsMD metadata.MD
}

// newPingAndWarmChannelPrimer constructs the today-default channel primer.
func newPingAndWarmChannelPrimer(instanceName, appProfile string, featureFlagsMD metadata.MD) *pingAndWarmChannelPrimer {
	return &pingAndWarmChannelPrimer{
		instanceName:   instanceName,
		appProfile:     appProfile,
		featureFlagsMD: featureFlagsMD,
	}
}

// Prime delegates to BigtableConn.Prime, which sends PingAndWarm and
// records the ALTS / IP-protocol observations on conn as a side effect.
//
// A NotFound response is treated as a successful prime: the server
// returns NotFound for a valid but empty instance ("No tables found for
// instance ..."), and blocking client creation in that case would
// prevent admin flows (create the first table, migrations). Typo'd
// instance names also produce NotFound but surface on the first real
// RPC, so nothing is silently masked here.
func (p *pingAndWarmChannelPrimer) Prime(ctx context.Context, conn *BigtableConn) error {
	err := conn.Prime(ctx, p.instanceName, p.appProfile, p.featureFlagsMD)
	if err != nil && status.Code(err) == codes.NotFound {
		btopt.Debugf(nil, "bigtable_connpool: PingAndWarm returned NotFound (instance likely empty); treating as primed: %v", err)
		return nil
	}
	return err
}

// getClientConfigChannelPrimer primes a session channel by issuing a single
// GetClientConfiguration RPC against the configured instance and app profile,
// carrying the supplied feature-flag / routing metadata. Stateless aside from
// the configured identifiers, so a single primer instance is shared across all
// dials in a pool.
type getClientConfigChannelPrimer struct {
	instanceName   string
	appProfile     string
	featureFlagsMD metadata.MD
}

// NewGetClientConfigChannelPrimer constructs a ChannelPrimer that warms freshly
// dialed session channels using GetClientConfiguration.
func NewGetClientConfigChannelPrimer(instanceName, appProfile string, featureFlagsMD metadata.MD) ChannelPrimer {
	return &getClientConfigChannelPrimer{
		instanceName:   instanceName,
		appProfile:     appProfile,
		featureFlagsMD: featureFlagsMD,
	}
}

// Prime issues a single GetClientConfiguration RPC on conn and records the
// observed peer IP protocol and ALTS state on conn via recordProbePeer.
//
// PermissionDenied, Unimplemented, and NotFound are treated as primed: the
// server still completed the transport/ALTS handshake and responded on the
// channel, and failing channel creation on those statuses would break
// bootstrap credentials, empty instances, or stub servers that do not
// implement GetClientConfiguration.
func (p *getClientConfigChannelPrimer) Prime(ctx context.Context, conn *BigtableConn) error {
	client := btpb.NewBigtableClient(conn.ClientConn)
	req := &btpb.GetClientConfigurationRequest{
		InstanceName: p.instanceName,
		AppProfileId: p.appProfile,
	}

	originalMD, hasOriginal := metadata.FromOutgoingContext(ctx)
	extraMD := make([]metadata.MD, 0, 4)
	if hasOriginal {
		extraMD = append(extraMD, originalMD)
	}
	if len(originalMD.Get(ResourcePrefixHeader)) == 0 && len(p.featureFlagsMD.Get(ResourcePrefixHeader)) == 0 && p.instanceName != "" {
		extraMD = append(extraMD, metadata.Pairs(ResourcePrefixHeader, p.instanceName))
	}
	if len(originalMD.Get(RequestParamsHeader)) == 0 && len(p.featureFlagsMD.Get(RequestParamsHeader)) == 0 && p.instanceName != "" {
		extraMD = append(extraMD, metadata.Pairs(RequestParamsHeader,
			fmt.Sprintf("instance_name=%s&app_profile_id=%s",
				url.QueryEscape(p.instanceName), url.QueryEscape(p.appProfile))))
	}
	if p.featureFlagsMD.Len() > 0 {
		extraMD = append(extraMD, p.featureFlagsMD)
	}
	if len(extraMD) > 0 {
		ctx = metadata.NewOutgoingContext(ctx, metadata.Join(extraMD...))
	}

	primeCtx, cancel := context.WithTimeout(ctx, getClientConfigRPCTimeout)
	defer cancel()

	var pr peer.Peer
	_, err := client.GetClientConfiguration(primeCtx, req, grpc.Peer(&pr))
	recordProbePeer(conn, &pr)
	if err == nil {
		return nil
	}
	switch status.Code(err) {
	case codes.PermissionDenied, codes.Unimplemented, codes.NotFound:
		btopt.Debugf(nil, "bigtable_connpool: GetClientConfiguration prime returned %v; treating as primed: %v", status.Code(err), err)
		return nil
	default:
		return err
	}
}
