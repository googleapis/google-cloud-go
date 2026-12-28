/*
Copyright 2026 Google LLC

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package internal

import (
	"context"
	"testing"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/stats"
)

func BenchmarkTracer_RecordAttemptAndOperation(b *testing.B) {
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	tf, err := NewFactoryForTest("proj", "inst", "app-profile", mp)
	if err != nil {
		b.Fatalf("NewFactoryForTest: %v", err)
	}
	ctx := context.Background()

	// Warm up OTel SDK internal aggregation state + attribute cache.
	warm := func() {
		mt := tf.CreateTracer(ctx, "my-table", false)
		mt.SetMethod("ReadRow")
		mt.RecordAttemptStart()
		att := mt.CurrAttempt()
		att.SetClusterID("cluster-1")
		att.SetZoneID("us-east4-a")
		att.SetTransportType("session_directpath")
		att.SetTransportRegion("us-east4")
		att.SetTransportZone("us-east4-a")
		att.SetTransportSubZone("us-east4-a-1")
		att.SetClientBlockingLatency(0.05)
		mt.RecordAttemptCompletionWithMetadata(nil, nil, nil)
		mt.SetCurrOpStatus(codes.OK)
		mt.RecordOperationCompletion()
	}
	for i := 0; i < 4; i++ {
		warm()
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		mt := tf.CreateTracer(ctx, "my-table", false)
		mt.SetMethod("ReadRow")
		mt.RecordAttemptStart()
		att := mt.CurrAttempt()
		att.SetClusterID("cluster-1")
		att.SetZoneID("us-east4-a")
		att.SetTransportType("session_directpath")
		att.SetTransportRegion("us-east4")
		att.SetTransportZone("us-east4-a")
		att.SetTransportSubZone("us-east4-a-1")
		att.SetClientBlockingLatency(0.05)
		mt.RecordAttemptCompletionWithMetadata(nil, nil, nil)
		mt.SetCurrOpStatus(codes.OK)
		mt.RecordOperationCompletion()
	}
}

func BenchmarkTracer_RecordOnly(b *testing.B) {
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	tf, err := NewFactoryForTest("proj", "inst", "app-profile", mp)
	if err != nil {
		b.Fatalf("NewFactoryForTest: %v", err)
	}
	ctx := context.Background()
	mt := tf.CreateTracer(ctx, "my-table", false)
	mt.SetMethod("ReadRow")

	runOnce := func() {
		mt.currOp.attemptCount = 0
		mt.RecordAttemptStart()
		att := mt.CurrAttempt()
		att.SetClusterID("cluster-1")
		att.SetZoneID("us-east4-a")
		att.SetTransportType("session_directpath")
		att.SetTransportRegion("us-east4")
		att.SetTransportZone("us-east4-a")
		att.SetTransportSubZone("us-east4-a-1")
		att.SetClientBlockingLatency(0.05)
		mt.RecordAttemptCompletionWithMetadata(nil, nil, nil)
		mt.SetCurrOpStatus(codes.OK)
		mt.RecordOperationCompletion()
	}
	for i := 0; i < 4; i++ {
		runOnce()
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		runOnce()
	}
}

func BenchmarkStatsHandler_HandleRPC_NoTracer(b *testing.B) {
	ctx := context.Background()
	ev := &stats.InPayload{Client: true}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		SharedStatsHandler.HandleRPC(ctx, ev)
	}
}

func BenchmarkTracer_RecordAttemptAndOperation_Parallel(b *testing.B) {
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	tf, err := NewFactoryForTest("proj", "inst", "app-profile", mp)
	if err != nil {
		b.Fatalf("NewFactoryForTest: %v", err)
	}
	ctx := context.Background()

	runOnce := func() {
		mt := tf.CreateTracer(ctx, "my-table", false)
		mt.SetMethod("ReadRow")
		mt.RecordAttemptStart()
		att := mt.CurrAttempt()
		att.SetClusterID("cluster-1")
		att.SetZoneID("us-east4-a")
		att.SetTransportType("session_directpath")
		att.SetTransportRegion("us-east4")
		att.SetTransportZone("us-east4-a")
		att.SetTransportSubZone("us-east4-a-1")
		att.SetClientBlockingLatency(0.05)
		mt.RecordAttemptCompletionWithMetadata(nil, nil, nil)
		mt.SetCurrOpStatus(codes.OK)
		mt.RecordOperationCompletion()
	}
	for i := 0; i < 4; i++ {
		runOnce()
	}

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			runOnce()
		}
	})
}
