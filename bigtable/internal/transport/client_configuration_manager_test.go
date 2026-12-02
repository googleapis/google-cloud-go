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
	"testing"
	"time"

	bigtablepb "cloud.google.com/go/bigtable/apiv2/bigtablepb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
)

type mockBigtableClient struct {
	bigtablepb.BigtableClient
	getConfigFunc func(ctx context.Context, req *bigtablepb.GetClientConfigurationRequest) (*bigtablepb.ClientConfiguration, error)
}

func (m *mockBigtableClient) GetClientConfiguration(ctx context.Context, req *bigtablepb.GetClientConfigurationRequest, opts ...grpc.CallOption) (*bigtablepb.ClientConfiguration, error) {
	if m.getConfigFunc != nil {
		return m.getConfigFunc(ctx, req)
	}
	return nil, status.Error(codes.Unimplemented, "not implemented")
}

func TestNewClientConfigurationManager(t *testing.T) {
	client := &mockBigtableClient{}
	manager := NewClientConfigurationManager(client, "instance", "profile", nil, nil)

	if manager == nil {
		t.Fatal("Expected manager to be non-nil")
	}

	if got := maxRPCRetryCount(manager.getConfig()); got != 5 {
		t.Errorf("Expected MaxRpcRetryCount to be 5, got %d", got)
	}
}

func TestManagerPoll_Success(t *testing.T) {
	client := &mockBigtableClient{}
	expectedCfg := &bigtablepb.ClientConfiguration{
		Polling: &bigtablepb.ClientConfiguration_PollingConfiguration_{
			PollingConfiguration: &bigtablepb.ClientConfiguration_PollingConfiguration{
				PollingInterval: durationpb.New(600 * time.Second),
			},
		},
	}

	client.getConfigFunc = func(ctx context.Context, req *bigtablepb.GetClientConfigurationRequest) (*bigtablepb.ClientConfiguration, error) {
		return expectedCfg, nil
	}

	manager := NewClientConfigurationManager(client, "instance", "profile", nil, nil)
	manager.poll(context.Background())

	if got := pollingInterval(manager.getConfig()); got != 600*time.Second {
		t.Errorf("Expected polling interval to be 600s, got %v", got)
	}
}

// TestManagerPoll_SessionConfigurationDebugTags asserts the two mutually-
// exclusive debug tags that discriminate SessionClientConfiguration
// health on a successful poll:
//   - tagClientConfigSessionConfigurationNull when the response has no
//     SessionConfiguration at all (e.g. control-plane config never landed).
//   - tagClientConfigSessionLoadZero when SessionConfiguration is present
//     but session_load is 0 (explicit opt-out from the session data path).
//
// A response with a nonzero session_load must emit neither tag.
func TestManagerPoll_SessionConfigurationDebugTags(t *testing.T) {
	tests := []struct {
		name        string
		resp        *bigtablepb.ClientConfiguration
		wantNullTag int64
		wantZeroTag int64
	}{
		{
			name:        "null_session_configuration",
			resp:        &bigtablepb.ClientConfiguration{},
			wantNullTag: 1,
			wantZeroTag: 0,
		},
		{
			name: "session_load_zero",
			resp: &bigtablepb.ClientConfiguration{
				SessionConfiguration: &bigtablepb.SessionClientConfiguration{SessionLoad: 0},
			},
			wantNullTag: 0,
			wantZeroTag: 1,
		},
		{
			name: "deprecated_session_load_ignored_when_diversion_absent",
			resp: &bigtablepb.ClientConfiguration{
				SessionConfiguration: &bigtablepb.SessionClientConfiguration{SessionLoad: 0.5},
			},
			wantNullTag: 0,
			wantZeroTag: 1,
		},
		{
			name: "global_diversion_nonzero",
			resp: &bigtablepb.ClientConfiguration{
				SessionConfiguration: &bigtablepb.SessionClientConfiguration{
					SessionDiversionConfiguration: &bigtablepb.SessionDiversionConfiguration{
						DiversionStrategy: &bigtablepb.SessionDiversionConfiguration_GlobalDiversion{
							GlobalDiversion: &bigtablepb.SessionScopeDiversionConfiguration{SessionLoad: 0.5},
						},
					},
				},
			},
			wantNullTag: 0,
			wantZeroTag: 0,
		},
		{
			name: "per_scope_diversion_nonzero",
			resp: &bigtablepb.ClientConfiguration{
				SessionConfiguration: &bigtablepb.SessionClientConfiguration{
					SessionDiversionConfiguration: &bigtablepb.SessionDiversionConfiguration{
						DiversionStrategy: &bigtablepb.SessionDiversionConfiguration_PerScopeDiversion_{
							PerScopeDiversion: &bigtablepb.SessionDiversionConfiguration_PerScopeDiversion{
								ScopeDiversions: map[string]*bigtablepb.SessionScopeDiversionConfiguration{
									"method:Bigtable.ReadRow": {SessionLoad: 0.5},
								},
							},
						},
					},
				},
			},
			wantNullTag: 0,
			wantZeroTag: 0,
		},
		{
			name: "per_scope_diversion_all_zero",
			resp: &bigtablepb.ClientConfiguration{
				SessionConfiguration: &bigtablepb.SessionClientConfiguration{
					SessionDiversionConfiguration: &bigtablepb.SessionDiversionConfiguration{
						DiversionStrategy: &bigtablepb.SessionDiversionConfiguration_PerScopeDiversion_{
							PerScopeDiversion: &bigtablepb.SessionDiversionConfiguration_PerScopeDiversion{
								ScopeDiversions: map[string]*bigtablepb.SessionScopeDiversionConfiguration{
									"method:Bigtable.ReadRow": {SessionLoad: 0.0},
								},
							},
						},
					},
				},
			},
			wantNullTag: 0,
			wantZeroTag: 1,
		},
		{
			name: "diversion_config_ignores_deprecated_session_load",
			resp: &bigtablepb.ClientConfiguration{
				SessionConfiguration: &bigtablepb.SessionClientConfiguration{
					SessionLoad: 0.5,
					SessionDiversionConfiguration: &bigtablepb.SessionDiversionConfiguration{
						DiversionStrategy: &bigtablepb.SessionDiversionConfiguration_PerScopeDiversion_{
							PerScopeDiversion: &bigtablepb.SessionDiversionConfiguration_PerScopeDiversion{
								ScopeDiversions: map[string]*bigtablepb.SessionScopeDiversionConfiguration{
									"method:Bigtable.ReadRow": {SessionLoad: 0.0},
								},
							},
						},
					},
				},
			},
			wantNullTag: 0,
			wantZeroTag: 1,
		},
		{
			name: "empty_diversion_config_ignores_deprecated_session_load",
			resp: &bigtablepb.ClientConfiguration{
				SessionConfiguration: &bigtablepb.SessionClientConfiguration{
					SessionLoad:                   0.5,
					SessionDiversionConfiguration: &bigtablepb.SessionDiversionConfiguration{},
				},
			},
			wantNullTag: 0,
			wantZeroTag: 1,
		},
		{
			name: "unserved_scope_counts_as_zero_load",
			resp: &bigtablepb.ClientConfiguration{
				SessionConfiguration: &bigtablepb.SessionClientConfiguration{
					SessionDiversionConfiguration: &bigtablepb.SessionDiversionConfiguration{
						DiversionStrategy: &bigtablepb.SessionDiversionConfiguration_PerScopeDiversion_{
							PerScopeDiversion: &bigtablepb.SessionDiversionConfiguration_PerScopeDiversion{
								ScopeDiversions: map[string]*bigtablepb.SessionScopeDiversionConfiguration{
									"method:Bigtable.SampleRowKeys": {SessionLoad: 1.0},
								},
							},
						},
					},
				},
			},
			wantNullTag: 0,
			wantZeroTag: 1,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client := &mockBigtableClient{}
			manager := NewClientConfigurationManager(client, "instance", "profile", nil, nil)
			client.getConfigFunc = func(ctx context.Context, req *bigtablepb.GetClientConfigurationRequest) (*bigtablepb.ClientConfiguration, error) {
				return tc.resp, nil
			}
			resetDebugTagCountsForTest()
			manager.poll(context.Background())
			counts := snapshotDebugTagCounts()
			if got := counts[tagClientConfigSessionConfigurationNull]; got != tc.wantNullTag {
				t.Errorf("%s: count = %d, want %d", tagClientConfigSessionConfigurationNull, got, tc.wantNullTag)
			}
			if got := counts[tagClientConfigSessionLoadZero]; got != tc.wantZeroTag {
				t.Errorf("%s: count = %d, want %d", tagClientConfigSessionLoadZero, got, tc.wantZeroTag)
			}
		})
	}
}

func TestManagerPoll_FailureKeepsOldConfig(t *testing.T) {
	client := &mockBigtableClient{}
	manager := NewClientConfigurationManager(client, "instance", "profile", nil, nil)

	// Set a valid until time in the future
	manager.validUntil = time.Now().Add(time.Hour)

	client.getConfigFunc = func(ctx context.Context, req *bigtablepb.GetClientConfigurationRequest) (*bigtablepb.ClientConfiguration, error) {
		return nil, status.Error(codes.Unavailable, "service unavailable")
	}

	manager.poll(context.Background())

	cfg := manager.getConfig()
	if !proto.Equal(cfg, manager.defaultConfig) {
		t.Error("Expected config to be equivalent to default config on failure before expiration")
	}
}

func TestManagerPoll_FailureFallbackToDefault(t *testing.T) {
	client := &mockBigtableClient{}
	manager := NewClientConfigurationManager(client, "instance", "profile", nil, nil)

	// Set a valid until time in the past
	manager.validUntil = time.Now().Add(-time.Hour)

	// Change current config to something non-default.
	manager.currentConfig = &bigtablepb.ClientConfiguration{}

	client.getConfigFunc = func(ctx context.Context, req *bigtablepb.GetClientConfigurationRequest) (*bigtablepb.ClientConfiguration, error) {
		return nil, status.Error(codes.Unavailable, "service unavailable")
	}

	manager.poll(context.Background())

	cfg := manager.getConfig()
	if !proto.Equal(cfg, manager.defaultConfig) {
		t.Error("Expected config to fallback to default config on failure after expiration")
	}
}

func TestManagerNotifyListeners(t *testing.T) {
	client := &mockBigtableClient{}
	manager := NewClientConfigurationManager(client, "instance", "profile", nil, nil)

	var wg sync.WaitGroup
	wg.Add(2) // Expect two notifications: immediate, and after poll
	var receivedConfigs []*bigtablepb.ClientConfiguration
	var receivedSeqs []int64

	manager.addListener(func(cfg *bigtablepb.ClientConfiguration, seq int64) {
		receivedConfigs = append(receivedConfigs, cfg)
		receivedSeqs = append(receivedSeqs, seq)
		wg.Done()
	})

	expectedCfg := &bigtablepb.ClientConfiguration{
		Polling: &bigtablepb.ClientConfiguration_PollingConfiguration_{
			PollingConfiguration: &bigtablepb.ClientConfiguration_PollingConfiguration{
				PollingInterval: durationpb.New(600 * time.Second),
			},
		},
	}

	client.getConfigFunc = func(ctx context.Context, req *bigtablepb.GetClientConfigurationRequest) (*bigtablepb.ClientConfiguration, error) {
		return expectedCfg, nil
	}

	manager.poll(context.Background())
	wg.Wait()

	if len(receivedConfigs) != 2 {
		t.Fatalf("Expected 2 notifications, got %d", len(receivedConfigs))
	}

	// First config should be equivalent to default config
	if !proto.Equal(receivedConfigs[0], manager.defaultConfig) {
		t.Error("Expected first notification to have default config")
	}

	// Second config should have the updated polling interval
	if got := pollingInterval(receivedConfigs[1]); got != 600*time.Second {
		t.Errorf("Expected second notification to have polling interval 600s, got %v", got)
	}

	if len(receivedSeqs) != 2 {
		t.Fatalf("Expected 2 sequences, got %d", len(receivedSeqs))
	}
	if receivedSeqs[0] != 0 {
		t.Errorf("Expected first sequence to be 0, got %d", receivedSeqs[0])
	}
	if receivedSeqs[1] != 1 {
		t.Errorf("Expected second sequence to be 1, got %d", receivedSeqs[1])
	}
}

func TestManagerPoll_UnchangedConfigSkipsListenerFire(t *testing.T) {
	client := &mockBigtableClient{}
	sameCfg := &bigtablepb.ClientConfiguration{
		Polling: &bigtablepb.ClientConfiguration_PollingConfiguration_{
			PollingConfiguration: &bigtablepb.ClientConfiguration_PollingConfiguration{
				PollingInterval: durationpb.New(600 * time.Second),
			},
		},
	}
	client.getConfigFunc = func(ctx context.Context, req *bigtablepb.GetClientConfigurationRequest) (*bigtablepb.ClientConfiguration, error) {
		return sameCfg, nil
	}

	manager := NewClientConfigurationManager(client, "instance", "profile", nil, nil)

	var mu sync.Mutex
	var seqs []int64
	manager.addListener(func(cfg *bigtablepb.ClientConfiguration, seq int64) {
		mu.Lock()
		seqs = append(seqs, seq)
		mu.Unlock()
	})

	// Three back-to-back polls, all returning sameCfg. After the first poll
	// transitions default -> sameCfg, the next two polls return identical
	// configs and must not fire the listener again.
	manager.poll(context.Background())
	manager.poll(context.Background())
	manager.poll(context.Background())

	mu.Lock()
	defer mu.Unlock()
	// Expect seqs == [0, 1]: bootstrap fire (seq=0, default) + first poll
	// (default -> sameCfg, seq=1). Polls 2 and 3 are no-ops.
	if len(seqs) != 2 {
		t.Fatalf("Expected 2 listener fires (bootstrap + first poll), got %d (seqs=%v)", len(seqs), seqs)
	}
	if seqs[0] != 0 || seqs[1] != 1 {
		t.Errorf("Expected seqs [0 1], got %v", seqs)
	}
	manager.mu.RLock()
	gotSeq := manager.configSeq
	manager.mu.RUnlock()
	if gotSeq != 1 {
		t.Errorf("Expected configSeq=1 after unchanged polls, got %d", gotSeq)
	}
}

func TestManagerPoll_UnchangedConfigRefreshesValidity(t *testing.T) {
	client := &mockBigtableClient{}
	cfg := &bigtablepb.ClientConfiguration{
		Polling: &bigtablepb.ClientConfiguration_PollingConfiguration_{
			PollingConfiguration: &bigtablepb.ClientConfiguration_PollingConfiguration{
				PollingInterval:  durationpb.New(600 * time.Second),
				ValidityDuration: durationpb.New(2 * time.Hour),
			},
		},
	}
	client.getConfigFunc = func(ctx context.Context, req *bigtablepb.GetClientConfigurationRequest) (*bigtablepb.ClientConfiguration, error) {
		return cfg, nil
	}

	manager := NewClientConfigurationManager(client, "instance", "profile", nil, nil)

	// First poll: transitions default -> cfg, sets validUntil ~= now + 2h.
	manager.poll(context.Background())

	// Backdate validUntil so we can verify the next no-op poll refreshes it.
	manager.mu.Lock()
	manager.validUntil = time.Now().Add(-time.Minute)
	manager.mu.Unlock()

	manager.poll(context.Background())

	manager.mu.RLock()
	validUntil := manager.validUntil
	manager.mu.RUnlock()
	// A refreshed validity window must be at least ~1h59m into the future
	// (2h ValidityDuration minus generous slop for slow CI).
	if min := time.Now().Add(time.Hour + 50*time.Minute); validUntil.Before(min) {
		t.Errorf("Expected unchanged poll to refresh validUntil >= %v, got %v", min, validUntil)
	}
}

func TestGetConfig_ReturnsCopy(t *testing.T) {
	client := &mockBigtableClient{}
	manager := NewClientConfigurationManager(client, "instance", "profile", nil, nil)

	// getConfig returns a proto.Clone, so mutations on the returned message
	// must not reach the manager's stored currentConfig.
	cfg1 := manager.getConfig()
	cfg1.GetPollingConfiguration().MaxRpcRetryCount = 999

	cfg2 := manager.getConfig()
	if got := cfg2.GetPollingConfiguration().GetMaxRpcRetryCount(); got == 999 {
		t.Error("Expected modifications to returned config to not affect manager state")
	}
}

func TestClose_DoubleCloseDoesNotPanic(t *testing.T) {
	client := &mockBigtableClient{}
	manager := NewClientConfigurationManager(client, "instance", "profile", nil, nil)

	// First Close performs the actual teardown; second Close must be a no-op
	// rather than panicking with "close of closed channel".
	manager.Close()
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("Second Close() panicked: %v", r)
		}
	}()
	manager.Close()

	if !manager.isClosed() {
		t.Error("Expected manager to report closed after Close()")
	}
}

func TestClose_SuppressesListenerCallbacks(t *testing.T) {
	client := &mockBigtableClient{}
	manager := NewClientConfigurationManager(client, "instance", "profile", nil, nil)

	// Listener captures invocations made AFTER Close().
	var mu sync.Mutex
	var callsAfterClose int
	manager.addListener(func(cfg *bigtablepb.ClientConfiguration, seq int64) {
		mu.Lock()
		defer mu.Unlock()
		if manager.isClosed() {
			callsAfterClose++
		}
	})

	// Drive a poll that, on the happy path, would fire listeners. Close
	// flips the gate first; poll() must observe it and skip the fire.
	client.getConfigFunc = func(ctx context.Context, req *bigtablepb.GetClientConfigurationRequest) (*bigtablepb.ClientConfiguration, error) {
		return &bigtablepb.ClientConfiguration{
			Polling: &bigtablepb.ClientConfiguration_PollingConfiguration_{
				PollingConfiguration: &bigtablepb.ClientConfiguration_PollingConfiguration{
					PollingInterval: durationpb.New(600 * time.Second),
				},
			},
		}, nil
	}

	manager.Close()
	manager.poll(context.Background())

	mu.Lock()
	defer mu.Unlock()
	if callsAfterClose != 0 {
		t.Errorf("Expected no listener calls after Close(), got %d", callsAfterClose)
	}
}

func TestClose_WaitsForInFlightPolls(t *testing.T) {
	client := &mockBigtableClient{}
	manager := NewClientConfigurationManager(client, "instance", "profile", nil, nil)

	// Block the RPC so the poll() launched by Start() is in-flight when
	// Close() is called. Close() must wait for it before returning.
	rpcStarted := make(chan struct{})
	releaseRPC := make(chan struct{})
	client.getConfigFunc = func(ctx context.Context, req *bigtablepb.GetClientConfigurationRequest) (*bigtablepb.ClientConfiguration, error) {
		close(rpcStarted)
		<-releaseRPC
		return nil, status.Error(codes.Unavailable, "unavailable")
	}

	// Pin currentConfig to a proto that explicitly declares 0 retries so the
	// poll terminates after a single attempt (matches the pre-rewrite test).
	// The PollingConfiguration case being set at all is what tells the
	// helper to honor the 0 verbatim instead of falling back to the default.
	manager.currentConfig = &bigtablepb.ClientConfiguration{
		Polling: &bigtablepb.ClientConfiguration_PollingConfiguration_{
			PollingConfiguration: &bigtablepb.ClientConfiguration_PollingConfiguration{
				MaxRpcRetryCount: 0,
			},
		},
	}

	manager.Start(context.Background())
	<-rpcStarted

	closeReturned := make(chan struct{})
	go func() {
		manager.Close()
		close(closeReturned)
	}()

	// Close() must not return while the poll() is in flight.
	select {
	case <-closeReturned:
		t.Fatal("Close() returned before in-flight poll completed")
	case <-time.After(50 * time.Millisecond):
	}

	close(releaseRPC)

	select {
	case <-closeReturned:
	case <-time.After(time.Second):
		t.Fatal("Close() did not return after in-flight poll completed")
	}
}

func TestAddSessionDiversionListener_UnregisterStopsCallbacks(t *testing.T) {
	client := &mockBigtableClient{}
	manager := NewClientConfigurationManager(client, "instance", "profile", nil, nil)

	var mu sync.Mutex
	var totalCalls int
	unregister := manager.AddSessionDiversionListener(func(*bigtablepb.SessionClientConfiguration) {
		mu.Lock()
		defer mu.Unlock()
		totalCalls++
	})

	// No immediate fire (seq=0 suppression); confirm baseline is 0.
	mu.Lock()
	if totalCalls != 0 {
		mu.Unlock()
		t.Fatalf("listener fired %d times at registration; want 0 (seq=0 suppression)", totalCalls)
	}
	mu.Unlock()

	unregister()

	// Now drive a successful poll. The listener was removed, so its counter
	// must stay at 0 even though the manager re-notifies all currently
	// registered listeners.
	client.getConfigFunc = func(ctx context.Context, req *bigtablepb.GetClientConfigurationRequest) (*bigtablepb.ClientConfiguration, error) {
		return &bigtablepb.ClientConfiguration{
			SessionConfiguration: &bigtablepb.SessionClientConfiguration{
				SessionDiversionConfiguration: &bigtablepb.SessionDiversionConfiguration{
					DiversionStrategy: &bigtablepb.SessionDiversionConfiguration_GlobalDiversion{
						GlobalDiversion: &bigtablepb.SessionScopeDiversionConfiguration{
							SessionLoad: 0.75,
						},
					},
				},
			},
		}, nil
	}
	manager.poll(context.Background())

	mu.Lock()
	defer mu.Unlock()
	if totalCalls != 0 {
		t.Errorf("listener fired %d times after unregister; want 0", totalCalls)
	}
}

func TestAddSessionPoolListener_SkipsOnUnchangedSlice(t *testing.T) {
	// Two distinct configs that differ on PollingInterval (so the whole-
	// config diff in poll() lets the fan-out through) but carry the same
	// SessionPool slice. The per-listener extractor diff must suppress the
	// second SP delivery.
	const (
		minCount = 10
		maxCount = 200
	)
	configs := []*bigtablepb.ClientConfiguration{
		{
			Polling: &bigtablepb.ClientConfiguration_PollingConfiguration_{
				PollingConfiguration: &bigtablepb.ClientConfiguration_PollingConfiguration{
					PollingInterval: durationpb.New(600 * time.Second),
				},
			},
			SessionConfiguration: &bigtablepb.SessionClientConfiguration{
				SessionLoad: 0.5,
				SessionPoolConfiguration: &bigtablepb.SessionClientConfiguration_SessionPoolConfiguration{
					MinSessionCount: minCount,
					MaxSessionCount: maxCount,
				},
			},
		},
		{
			Polling: &bigtablepb.ClientConfiguration_PollingConfiguration_{
				PollingConfiguration: &bigtablepb.ClientConfiguration_PollingConfiguration{
					PollingInterval: durationpb.New(900 * time.Second),
				},
			},
			SessionConfiguration: &bigtablepb.SessionClientConfiguration{
				SessionLoad: 0.7, // changed — but SP slice still identical
				SessionPoolConfiguration: &bigtablepb.SessionClientConfiguration_SessionPoolConfiguration{
					MinSessionCount: minCount,
					MaxSessionCount: maxCount,
				},
			},
		},
	}
	var idx int
	var idxMu sync.Mutex
	client := &mockBigtableClient{
		getConfigFunc: func(ctx context.Context, req *bigtablepb.GetClientConfigurationRequest) (*bigtablepb.ClientConfiguration, error) {
			idxMu.Lock()
			defer idxMu.Unlock()
			cfg := configs[idx]
			if idx+1 < len(configs) {
				idx++
			}
			return cfg, nil
		},
	}
	manager := NewClientConfigurationManager(client, "instance", "profile", nil, nil)

	var mu sync.Mutex
	var deliveries []*bigtablepb.SessionClientConfiguration_SessionPoolConfiguration
	manager.AddSessionPoolListener(func(sp *bigtablepb.SessionClientConfiguration_SessionPoolConfiguration) {
		mu.Lock()
		deliveries = append(deliveries, sp)
		mu.Unlock()
	})

	manager.poll(context.Background()) // default SP -> {10, 200}: fires
	manager.poll(context.Background()) // {10, 200} -> {10, 200}: must skip

	mu.Lock()
	defer mu.Unlock()
	// Expect 2 deliveries: bootstrap (default SP) + first poll (default ->
	// {10, 200}). The second poll changes the whole config but not the SP
	// slice, so the per-listener diff must suppress that fire.
	if len(deliveries) != 2 {
		t.Fatalf("AddSessionPoolListener fired %d times, want 2 (bootstrap + first poll only)", len(deliveries))
	}
	if got := deliveries[1].GetMinSessionCount(); got != minCount {
		t.Errorf("post-first-poll MinSessionCount = %d, want %d", got, minCount)
	}
}

func TestManagerPoll_StopPollingFlagsCurrentConfig(t *testing.T) {
	client := &mockBigtableClient{
		getConfigFunc: func(ctx context.Context, req *bigtablepb.GetClientConfigurationRequest) (*bigtablepb.ClientConfiguration, error) {
			return &bigtablepb.ClientConfiguration{
				Polling: &bigtablepb.ClientConfiguration_StopPolling{StopPolling: true},
			}, nil
		},
	}
	manager := NewClientConfigurationManager(client, "instance", "profile", nil, nil)
	manager.poll(context.Background())

	if !manager.getConfig().GetStopPolling() {
		t.Fatalf("expected currentConfig StopPolling=true after StopPolling response, got false")
	}
}

func TestAddSessionDiversionListener(t *testing.T) {
	configs := []*bigtablepb.ClientConfiguration{
		{
			Polling: &bigtablepb.ClientConfiguration_PollingConfiguration_{
				PollingConfiguration: &bigtablepb.ClientConfiguration_PollingConfiguration{
					PollingInterval: durationpb.New(600 * time.Second),
				},
			},
			SessionConfiguration: &bigtablepb.SessionClientConfiguration{
				SessionDiversionConfiguration: &bigtablepb.SessionDiversionConfiguration{
					DiversionStrategy: &bigtablepb.SessionDiversionConfiguration_PerScopeDiversion_{
						PerScopeDiversion: &bigtablepb.SessionDiversionConfiguration_PerScopeDiversion{
							ScopeDiversions: map[string]*bigtablepb.SessionScopeDiversionConfiguration{
								"method:Bigtable.ReadRow":   {SessionLoad: 1.0},
								"method:Bigtable.MutateRow": {SessionLoad: 0.5},
							},
						},
					},
				},
			},
		},
		{
			Polling: &bigtablepb.ClientConfiguration_PollingConfiguration_{
				PollingConfiguration: &bigtablepb.ClientConfiguration_PollingConfiguration{
					PollingInterval: durationpb.New(900 * time.Second),
				},
			},
			SessionConfiguration: &bigtablepb.SessionClientConfiguration{
				// Deprecated session_load and unserved scopes are ignored when
				// SessionDiversionConfiguration is present, so changing them
				// must not re-fire the diversion listener.
				SessionLoad: 0.9,
				SessionDiversionConfiguration: &bigtablepb.SessionDiversionConfiguration{
					DiversionStrategy: &bigtablepb.SessionDiversionConfiguration_PerScopeDiversion_{
						PerScopeDiversion: &bigtablepb.SessionDiversionConfiguration_PerScopeDiversion{
							ScopeDiversions: map[string]*bigtablepb.SessionScopeDiversionConfiguration{
								"method:Bigtable.ReadRow":   {SessionLoad: 1.0},
								"method:Bigtable.MutateRow": {SessionLoad: 0.5},
								"method:Bigtable.ReadRows":  {SessionLoad: 1.0},
							},
						},
					},
				},
			},
		},
		{
			Polling: &bigtablepb.ClientConfiguration_PollingConfiguration_{
				PollingConfiguration: &bigtablepb.ClientConfiguration_PollingConfiguration{
					PollingInterval: durationpb.New(1200 * time.Second),
				},
			},
			SessionConfiguration: &bigtablepb.SessionClientConfiguration{
				SessionDiversionConfiguration: &bigtablepb.SessionDiversionConfiguration{
					DiversionStrategy: &bigtablepb.SessionDiversionConfiguration_PerScopeDiversion_{
						PerScopeDiversion: &bigtablepb.SessionDiversionConfiguration_PerScopeDiversion{
							ScopeDiversions: map[string]*bigtablepb.SessionScopeDiversionConfiguration{
								"method:Bigtable.ReadRow":   {SessionLoad: 1.0},
								"method:Bigtable.MutateRow": {SessionLoad: 1.0},
							},
						},
					},
				},
			},
		},
		{
			Polling: &bigtablepb.ClientConfiguration_PollingConfiguration_{
				PollingConfiguration: &bigtablepb.ClientConfiguration_PollingConfiguration{
					PollingInterval: durationpb.New(1500 * time.Second),
				},
			},
			SessionConfiguration: &bigtablepb.SessionClientConfiguration{
				SessionDiversionConfiguration: &bigtablepb.SessionDiversionConfiguration{
					DiversionStrategy: &bigtablepb.SessionDiversionConfiguration_PerScopeDiversion_{
						PerScopeDiversion: &bigtablepb.SessionDiversionConfiguration_PerScopeDiversion{
							ScopeDiversions: map[string]*bigtablepb.SessionScopeDiversionConfiguration{
								"method:Bigtable.ReadRow":   {SessionLoad: 1.0},
								"method:Bigtable.MutateRow": {SessionLoad: 1.0},
							},
						},
					},
				},
			},
		},
	}

	var idx int
	var idxMu sync.Mutex
	client := &mockBigtableClient{
		getConfigFunc: func(ctx context.Context, req *bigtablepb.GetClientConfigurationRequest) (*bigtablepb.ClientConfiguration, error) {
			idxMu.Lock()
			defer idxMu.Unlock()
			cfg := configs[idx]
			if idx+1 < len(configs) {
				idx++
			}
			return cfg, nil
		},
	}
	manager := NewClientConfigurationManager(client, "instance", "profile", nil, nil)

	var mu sync.Mutex
	var deliveries []*bigtablepb.SessionClientConfiguration
	unregister := manager.AddSessionDiversionListener(func(sc *bigtablepb.SessionClientConfiguration) {
		mu.Lock()
		deliveries = append(deliveries, sc)
		mu.Unlock()
	})
	defer unregister()

	// Must not fire at registration (seq=0 suppression).
	mu.Lock()
	if len(deliveries) != 0 {
		mu.Unlock()
		t.Fatalf("AddSessionDiversionListener fired at registration time; want 0")
	}
	mu.Unlock()

	manager.poll(context.Background()) // fires (#1: MutateRow=0.5)
	manager.poll(context.Background()) // unchanged served scopes -> skipped
	manager.poll(context.Background()) // MutateRow 0.5 -> 1.0 -> fires (#2)
	manager.poll(context.Background()) // unchanged after update -> skipped

	mu.Lock()
	defer mu.Unlock()
	if len(deliveries) != 2 {
		t.Fatalf("AddSessionDiversionListener deliveries = %d, want 2", len(deliveries))
	}
	psd0 := deliveries[0].GetSessionDiversionConfiguration().GetPerScopeDiversion()
	if psd0 == nil {
		t.Fatal("expected PerScopeDiversion in first delivered SessionClientConfiguration")
	}
	if got := psd0.GetScopeDiversions()["method:Bigtable.ReadRow"].GetSessionLoad(); got != 1.0 {
		t.Errorf("first delivery ReadRow SessionLoad = %v, want 1.0", got)
	}
	if got := psd0.GetScopeDiversions()["method:Bigtable.MutateRow"].GetSessionLoad(); got != 0.5 {
		t.Errorf("first delivery MutateRow SessionLoad = %v, want 0.5", got)
	}
	psd1 := deliveries[1].GetSessionDiversionConfiguration().GetPerScopeDiversion()
	if psd1 == nil {
		t.Fatal("expected PerScopeDiversion in second delivered SessionClientConfiguration")
	}
	if got := psd1.GetScopeDiversions()["method:Bigtable.MutateRow"].GetSessionLoad(); got != 1.0 {
		t.Errorf("second delivery MutateRow SessionLoad = %v, want 1.0", got)
	}
}

func TestAddSessionDiversionListener_DropsOutOfOrderSeq(t *testing.T) {
	manager := NewClientConfigurationManager(&mockBigtableClient{}, "instance", "profile", nil, nil)

	var mu sync.Mutex
	var deliveries []*bigtablepb.SessionClientConfiguration
	unregister := manager.AddSessionDiversionListener(func(sc *bigtablepb.SessionClientConfiguration) {
		mu.Lock()
		deliveries = append(deliveries, sc)
		mu.Unlock()
	})
	defer unregister()

	// Snapshot the internal raw listener registered by AddSessionDiversionListener
	// so we can simulate overlapping poll() invocations arriving out of seq order.
	manager.mu.RLock()
	if len(manager.listeners) != 1 {
		manager.mu.RUnlock()
		t.Fatalf("len(manager.listeners) = %d, want 1", len(manager.listeners))
	}
	var rawListener func(*bigtablepb.ClientConfiguration, int64)
	for _, fn := range manager.listeners {
		rawListener = fn
	}
	manager.mu.RUnlock()

	cfgSeq2 := &bigtablepb.ClientConfiguration{
		SessionConfiguration: &bigtablepb.SessionClientConfiguration{
			SessionDiversionConfiguration: &bigtablepb.SessionDiversionConfiguration{
				DiversionStrategy: &bigtablepb.SessionDiversionConfiguration_GlobalDiversion{
					GlobalDiversion: &bigtablepb.SessionScopeDiversionConfiguration{SessionLoad: 1.0},
				},
			},
		},
	}
	cfgSeq1Stale := &bigtablepb.ClientConfiguration{
		SessionConfiguration: &bigtablepb.SessionClientConfiguration{
			SessionDiversionConfiguration: &bigtablepb.SessionDiversionConfiguration{
				DiversionStrategy: &bigtablepb.SessionDiversionConfiguration_GlobalDiversion{
					GlobalDiversion: &bigtablepb.SessionScopeDiversionConfiguration{SessionLoad: 0.25},
				},
			},
		},
	}

	// Deliver newer seq=2 first, then stale seq=1; seq=1 must be dropped without
	// overwriting prevLoads or invoking listener.
	rawListener(cfgSeq2, 2)
	rawListener(cfgSeq1Stale, 1)
	// A subsequent seq=3 with the same 1.0 load must also be suppressed, proving
	// stale seq=1 did not overwrite prevLoads.
	rawListener(cfgSeq2, 3)

	mu.Lock()
	defer mu.Unlock()
	if len(deliveries) != 1 {
		t.Fatalf("deliveries = %d, want 1 (stale seq=1 and unchanged seq=3 must be dropped)", len(deliveries))
	}
	if got := deliveries[0].GetSessionDiversionConfiguration().GetGlobalDiversion().GetSessionLoad(); got != 1.0 {
		t.Errorf("delivered GlobalDiversion SessionLoad = %v, want 1.0", got)
	}
}

// TestManagerNotifyListeners_Race was removed when addListener and
// notifyListeners moved to serializing fires under m.notifyMu. The race it
// guarded against — poll() fan-out interleaving with addListener's initial
// fire and delivering seq=N+1 before seq=N — is structurally prevented now:
// addListener and notifyListeners both serialize on m.notifyMu (without
// holding m.mu across callbacks), so listeners observe seq monotonically.

// TestAddChannelPoolConfigListener_FiresOnUpdate exercises the
// bootstrap-fire + poll-driven-fire path for the channel-pool config
// listener. Mirrors TestAddSessionPoolListener_SkipsOnUnchangedSlice's
// shape: two polls whose ChannelPoolConfiguration is byte-identical must
// only produce one poll-driven delivery, because the per-listener proto
// diff suppresses the no-op second update.
func TestAddChannelPoolConfigListener_FiresOnUpdate(t *testing.T) {
	const (
		minServers = 4
		maxServers = 40
		perServer  = 8
	)
	configs := []*bigtablepb.ClientConfiguration{
		{
			Polling: &bigtablepb.ClientConfiguration_PollingConfiguration_{
				PollingConfiguration: &bigtablepb.ClientConfiguration_PollingConfiguration{
					PollingInterval: durationpb.New(600 * time.Second),
				},
			},
			SessionConfiguration: &bigtablepb.SessionClientConfiguration{
				ChannelConfiguration: &bigtablepb.SessionClientConfiguration_ChannelPoolConfiguration{
					MinServerCount:        minServers,
					MaxServerCount:        maxServers,
					PerServerSessionCount: perServer,
				},
			},
		},
		{
			Polling: &bigtablepb.ClientConfiguration_PollingConfiguration_{
				PollingConfiguration: &bigtablepb.ClientConfiguration_PollingConfiguration{
					PollingInterval: durationpb.New(900 * time.Second),
				},
			},
			SessionConfiguration: &bigtablepb.SessionClientConfiguration{
				ChannelConfiguration: &bigtablepb.SessionClientConfiguration_ChannelPoolConfiguration{
					MinServerCount:        minServers,
					MaxServerCount:        maxServers,
					PerServerSessionCount: perServer, // unchanged — must not fire
				},
			},
		},
	}
	var idx int
	var idxMu sync.Mutex
	client := &mockBigtableClient{
		getConfigFunc: func(ctx context.Context, req *bigtablepb.GetClientConfigurationRequest) (*bigtablepb.ClientConfiguration, error) {
			idxMu.Lock()
			defer idxMu.Unlock()
			cfg := configs[idx]
			if idx+1 < len(configs) {
				idx++
			}
			return cfg, nil
		},
	}
	manager := NewClientConfigurationManager(client, "instance", "profile", nil, nil)

	var mu sync.Mutex
	var deliveries []*bigtablepb.SessionClientConfiguration_ChannelPoolConfiguration
	manager.AddChannelPoolConfigListener(func(cp *bigtablepb.SessionClientConfiguration_ChannelPoolConfiguration) {
		mu.Lock()
		deliveries = append(deliveries, cp)
		mu.Unlock()
	})

	manager.poll(context.Background()) // default -> {4, 40, 8}: fires
	manager.poll(context.Background()) // {4, 40, 8} -> {4, 40, 8}: must skip

	mu.Lock()
	defer mu.Unlock()
	// Expect 2 deliveries: bootstrap (default) + first poll (default ->
	// {4, 40, 8}). The second poll changes the whole config but not the
	// channel-pool tuple, so the per-listener diff must suppress that fire.
	if len(deliveries) != 2 {
		t.Fatalf("AddChannelPoolConfigListener fired %d times, want 2 (bootstrap + first poll only)", len(deliveries))
	}
	if got := deliveries[1].GetMinServerCount(); got != minServers {
		t.Errorf("post-first-poll MinServerCount = %d, want %d", got, minServers)
	}
	if got := deliveries[1].GetMaxServerCount(); got != maxServers {
		t.Errorf("post-first-poll MaxServerCount = %d, want %d", got, maxServers)
	}
	if got := deliveries[1].GetPerServerSessionCount(); got != perServer {
		t.Errorf("post-first-poll PerServerSessionCount = %d, want %d", got, perServer)
	}
}

func TestListeners_IgnoreOutOfOrderSeq(t *testing.T) {
	poll1Entered := make(chan struct{})
	allowPoll1Return := make(chan struct{})
	var call int
	var callMu sync.Mutex

	cfgFor := func(load float32, minSessions, maxSessions, minServers int32) *bigtablepb.ClientConfiguration {
		return &bigtablepb.ClientConfiguration{
			SessionConfiguration: &bigtablepb.SessionClientConfiguration{
				SessionDiversionConfiguration: &bigtablepb.SessionDiversionConfiguration{
					DiversionStrategy: &bigtablepb.SessionDiversionConfiguration_GlobalDiversion{
						GlobalDiversion: &bigtablepb.SessionScopeDiversionConfiguration{SessionLoad: load},
					},
				},
				SessionPoolConfiguration: &bigtablepb.SessionClientConfiguration_SessionPoolConfiguration{
					MinSessionCount: minSessions,
					MaxSessionCount: maxSessions,
				},
				ChannelConfiguration: &bigtablepb.SessionClientConfiguration_ChannelPoolConfiguration{
					MinServerCount:        minServers,
					MaxServerCount:        minServers * 10,
					PerServerSessionCount: 4,
				},
			},
		}
	}

	client := &mockBigtableClient{
		getConfigFunc: func(ctx context.Context, req *bigtablepb.GetClientConfigurationRequest) (*bigtablepb.ClientConfiguration, error) {
			callMu.Lock()
			call++
			n := call
			callMu.Unlock()
			if n == 1 {
				close(poll1Entered)
				<-allowPoll1Return
				return cfgFor(0.25, 10, 100, 2), nil
			}
			return cfgFor(0.75, 20, 200, 4), nil
		},
	}
	manager := NewClientConfigurationManager(client, "instance", "profile", nil, nil)

	var mu sync.Mutex
	var loads []float32
	var mins []int32
	var minServers []int32
	manager.AddSessionDiversionListener(func(sc *bigtablepb.SessionClientConfiguration) {
		mu.Lock()
		loads = append(loads, sc.GetSessionDiversionConfiguration().GetGlobalDiversion().GetSessionLoad())
		mu.Unlock()
	})
	manager.AddSessionPoolListener(func(sp *bigtablepb.SessionClientConfiguration_SessionPoolConfiguration) {
		mu.Lock()
		mins = append(mins, sp.GetMinSessionCount())
		mu.Unlock()
	})
	manager.AddChannelPoolConfigListener(func(cp *bigtablepb.SessionClientConfiguration_ChannelPoolConfiguration) {
		mu.Lock()
		minServers = append(minServers, cp.GetMinServerCount())
		mu.Unlock()
	})

	// Simulate an out-of-order listener delivery directly via m.listeners:
	// seq=2 arrives before stale seq=1.
	manager.mu.RLock()
	var cbs []configListener
	for _, l := range manager.listeners {
		cbs = append(cbs, l)
	}
	manager.mu.RUnlock()

	cfgSeq2 := cfgFor(0.75, 20, 200, 4)
	cfgSeq1 := cfgFor(0.25, 10, 100, 2)
	for _, cb := range cbs {
		cb(cfgSeq2, 2)
		cb(cfgSeq1, 1) // stale seq must be ignored without holding diffMu across callback
	}

	mu.Lock()
	gotLoads := append([]float32(nil), loads...)
	gotMins := append([]int32(nil), mins...)
	gotMinServers := append([]int32(nil), minServers...)
	mu.Unlock()

	if len(gotLoads) != 1 || gotLoads[0] != 0.75 {
		t.Fatalf("SessionDiversion deliveries = %v, want [0.75] (stale seq=1 must be dropped)", gotLoads)
	}
	// mins[0] is bootstrap default, mins[1] is seq=2 (20); seq=1 (10) must be dropped.
	if len(gotMins) != 2 || gotMins[1] != 20 {
		t.Fatalf("SessionPool MinSessionCount deliveries = %v, want [<default>, 20]", gotMins)
	}
	// minServers[0] is bootstrap default, minServers[1] is seq=2 (4); seq=1 (2) must be dropped.
	if len(gotMinServers) != 2 || gotMinServers[1] != 4 {
		t.Fatalf("ChannelPool MinServerCount deliveries = %v, want [<default>, 4]", gotMinServers)
	}

	// Also exercise concurrent poll() calls to verify notifyListeners monotonicity.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		manager.poll(context.Background())
	}()
	<-poll1Entered
	go func() {
		defer wg.Done()
		manager.poll(context.Background())
	}()
	close(allowPoll1Return)
	wg.Wait()
}

func TestListenerCallback_SnapshotAndUnregisterDoNotDeadlock(t *testing.T) {
	client := &mockBigtableClient{
		getConfigFunc: func(ctx context.Context, req *bigtablepb.GetClientConfigurationRequest) (*bigtablepb.ClientConfiguration, error) {
			return &bigtablepb.ClientConfiguration{
				SessionConfiguration: &bigtablepb.SessionClientConfiguration{
					SessionPoolConfiguration: &bigtablepb.SessionClientConfiguration_SessionPoolConfiguration{
						MinSessionCount: 15,
						MaxSessionCount: 150,
					},
				},
			}, nil
		},
	}
	manager := NewClientConfigurationManager(client, "instance", "profile", nil, nil)

	var unreg func()
	var calls int
	unreg = manager.AddSessionPoolListener(func(sp *bigtablepb.SessionClientConfiguration_SessionPoolConfiguration) {
		_ = manager.Snapshot()
		calls++
		if calls == 2 && unreg != nil {
			unreg()
		}
	})

	manager.poll(context.Background())
	if calls != 2 {
		t.Fatalf("listener calls = %d, want 2 (bootstrap + first poll)", calls)
	}
}
