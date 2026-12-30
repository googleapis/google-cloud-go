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
	"sync/atomic"
	"testing"
	"testing/synctest"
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
	// Wrapped in synctest.Test so fetchClientConfiguration's exponential
	// backoff (time.After up to maxBackoffSeconds per retry × default
	// MaxRpcRetryCount=5) uses the bubble's fake clock — finishes in
	// milliseconds instead of tens of seconds of real sleep. Callers of
	// manager.Start(ctx) inside a synctest bubble would deadlock; this
	// test only calls manager.poll synchronously so no goroutine
	// escapes the bubble.
	synctest.Test(t, func(t *testing.T) {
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
	})
}

func TestManagerPoll_FailureFallbackToDefault(t *testing.T) {
	// See TestManagerPoll_FailureKeepsOldConfig — synctest bubble
	// virtualizes the retry backoff.
	synctest.Test(t, func(t *testing.T) {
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
	})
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

func TestManagerPoll_PerPollTimeoutExpiresLeaseToDefault(t *testing.T) {
	client := &mockBigtableClient{
		getConfigFunc: func(ctx context.Context, req *bigtablepb.GetClientConfigurationRequest) (*bigtablepb.ClientConfiguration, error) {
			<-ctx.Done()
			return nil, status.FromContextError(ctx.Err()).Err()
		},
	}
	manager := NewClientConfigurationManager(client, "instance", "profile", nil, nil)
	manager.ctx, manager.cancel = context.WithCancel(context.Background())
	defer manager.cancel()

	// Seed an expired non-default config with 0 retries so a timed-out pollCtx
	// terminates immediately without manager.ctx being cancelled.
	manager.currentConfig = &bigtablepb.ClientConfiguration{
		Polling: &bigtablepb.ClientConfiguration_PollingConfiguration_{
			PollingConfiguration: &bigtablepb.ClientConfiguration_PollingConfiguration{
				MaxRpcRetryCount: 0,
			},
		},
		SessionConfiguration: &bigtablepb.SessionClientConfiguration{
			SessionDiversionConfiguration: &bigtablepb.SessionDiversionConfiguration{
				DiversionStrategy: &bigtablepb.SessionDiversionConfiguration_GlobalDiversion{
					GlobalDiversion: &bigtablepb.SessionScopeDiversionConfiguration{
						SessionLoad: 0.75,
					},
				},
			},
		},
	}
	manager.validUntil = time.Now().Add(-time.Second)

	pollCtx, cancel := context.WithTimeout(manager.ctx, 10*time.Millisecond)
	defer cancel()
	manager.poll(pollCtx)

	if !proto.Equal(manager.getConfig(), manager.defaultConfig) {
		t.Fatalf("expected expired config to fall back to defaultConfig on per-poll timeout, got %v", manager.getConfig())
	}
	if snap := manager.Snapshot(); snap.LastErr == nil {
		t.Fatal("expected LastErr to be recorded on per-poll timeout")
	}
}

func TestManagerPoll_ParentCtxCancelSkipsFallback(t *testing.T) {
	client := &mockBigtableClient{
		getConfigFunc: func(ctx context.Context, req *bigtablepb.GetClientConfigurationRequest) (*bigtablepb.ClientConfiguration, error) {
			<-ctx.Done()
			return nil, status.FromContextError(ctx.Err()).Err()
		},
	}
	manager := NewClientConfigurationManager(client, "instance", "profile", nil, nil)
	manager.ctx, manager.cancel = context.WithCancel(context.Background())

	seeded := &bigtablepb.ClientConfiguration{
		Polling: &bigtablepb.ClientConfiguration_PollingConfiguration_{
			PollingConfiguration: &bigtablepb.ClientConfiguration_PollingConfiguration{
				MaxRpcRetryCount: 0,
			},
		},
		SessionConfiguration: &bigtablepb.SessionClientConfiguration{SessionLoad: 0.75},
	}
	manager.currentConfig = seeded
	manager.validUntil = time.Now().Add(-time.Second)

	manager.cancel()
	pollCtx, cancel := context.WithTimeout(manager.ctx, time.Second)
	defer cancel()
	manager.poll(pollCtx)

	if !proto.Equal(manager.getConfig(), seeded) {
		t.Fatalf("expected parent ctx cancellation to skip fallback, got %v", manager.getConfig())
	}
	if snap := manager.Snapshot(); snap.LastErr != nil {
		t.Fatalf("expected LastErr to remain nil on parent ctx cancellation, got %v", snap.LastErr)
	}
}

func TestManagerPoll_StopPollingSetsMaxValidityAndRetainsConfig(t *testing.T) {
	stopCfg := &bigtablepb.ClientConfiguration{
		Polling: &bigtablepb.ClientConfiguration_StopPolling{StopPolling: true},
		SessionConfiguration: &bigtablepb.SessionClientConfiguration{
			SessionDiversionConfiguration: &bigtablepb.SessionDiversionConfiguration{
				DiversionStrategy: &bigtablepb.SessionDiversionConfiguration_GlobalDiversion{
					GlobalDiversion: &bigtablepb.SessionScopeDiversionConfiguration{
						SessionLoad: 0.75,
					},
				},
			},
		},
	}
	if got := validityDuration(stopCfg); got != maxValidityDuration {
		t.Fatalf("validityDuration(StopPolling) = %v, want %v", got, maxValidityDuration)
	}

	client := &mockBigtableClient{
		getConfigFunc: func(ctx context.Context, req *bigtablepb.GetClientConfigurationRequest) (*bigtablepb.ClientConfiguration, error) {
			return stopCfg, nil
		},
	}
	manager := NewClientConfigurationManager(client, "instance", "profile", nil, nil)
	// Start from a short finite lease so we verify StopPolling extends validUntil
	// to maxValidityDuration instead of inheriting or expiring the prior lease.
	manager.validUntil = time.Now().Add(10 * time.Millisecond)

	before := time.Now()
	manager.Start(context.Background())
	defer manager.Close()

	// pollingLoop runs one eager poll, observes StopPolling, and exits.
	done := make(chan struct{})
	go func() {
		manager.pollsWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("pollingLoop did not exit after StopPolling response")
	}

	if !proto.Equal(manager.getConfig(), stopCfg) {
		t.Fatalf("expected StopPolling config to remain active, got %v", manager.getConfig())
	}
	snap := manager.Snapshot()
	if minValidUntil := before.Add(maxValidityDuration - time.Minute); snap.ValidUntil.Before(minValidUntil) {
		t.Errorf("StopPolling ValidUntil = %v, want >= %v", snap.ValidUntil, minValidUntil)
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

// TestManagerNotifyListeners_Race and per-listener out-of-order seq tests were
// removed because pollingLoop is now the sole caller of poll() (preventing
// overlapping polls) and addListener / notifyListeners serialize all fires
// under m.notifyMu (without holding m.mu across callbacks), so listeners
// observe strictly monotonic seq values by construction.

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

func TestAddListenerAndPoll_MonotonicSeqOrder(t *testing.T) {
	pollCfg := &bigtablepb.ClientConfiguration{
		SessionConfiguration: &bigtablepb.SessionClientConfiguration{
			SessionPoolConfiguration: &bigtablepb.SessionClientConfiguration_SessionPoolConfiguration{
				MinSessionCount: 20,
				MaxSessionCount: 200,
			},
		},
	}
	client := &mockBigtableClient{
		getConfigFunc: func(ctx context.Context, req *bigtablepb.GetClientConfigurationRequest) (*bigtablepb.ClientConfiguration, error) {
			return pollCfg, nil
		},
	}
	manager := NewClientConfigurationManager(client, "instance", "profile", nil, nil)

	inBootstrap := make(chan struct{})
	releaseBootstrap := make(chan struct{})
	var seqs []int64
	var active atomic.Int32
	var overlapped atomic.Bool

	addDone := make(chan struct{})
	go func() {
		defer close(addDone)
		manager.addListener(func(cfg *bigtablepb.ClientConfiguration, seq int64) {
			if active.Add(1) > 1 {
				overlapped.Store(true)
			}
			defer active.Add(-1)
			seqs = append(seqs, seq)
			if seq == 0 {
				close(inBootstrap)
				<-releaseBootstrap
			}
		})
	}()

	<-inBootstrap

	// Trigger poll() while addListener's bootstrap callback (seq=0) is still
	// running. poll() can acquire m.mu to update configSeq=1 immediately, then
	// must wait on m.notifyMu before delivering seq=1.
	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		manager.poll(context.Background())
	}()

	deadline := time.Now().Add(2 * time.Second)
	for manager.Snapshot().ConfigSeq < 1 {
		if time.Now().After(deadline) {
			close(releaseBootstrap)
			t.Fatal("timed out waiting for poll() to update configSeq while bootstrap callback was blocked")
		}
		time.Sleep(time.Millisecond)
	}

	close(releaseBootstrap)
	<-addDone
	<-pollDone

	if overlapped.Load() {
		t.Fatal("listener callback invocations overlapped across addListener and poll")
	}
	if len(seqs) != 2 || seqs[0] != 0 || seqs[1] != 1 {
		t.Fatalf("observed seqs = %v, want [0 1]", seqs)
	}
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
