// Copyright 2025 Google LLC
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

package spanner

import (
	"context"
	"sort"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/internal/testutil"
	"cloud.google.com/go/spanner/apiv1/spannerpb"
	"cloud.google.com/go/spanner/internal"
	stestutil "cloud.google.com/go/spanner/internal/testutil"
	"github.com/google/go-cmp/cmp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/instrumentation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

func TestTraceSpannerTraceStartEndSpan(t *testing.T) {
	ctx := context.Background()
	e := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(e))
	defer tp.Shutdown(ctx)
	otel.SetTracerProvider(tp)

	spanName := "spanner.TestTrace.TestSpannerTraceStartEndSpan"
	addAttrs := attribute.String("foo", "bar")
	spanStartOpts := []trace.SpanStartOption{
		trace.WithAttributes(
			attribute.String("gcp.client.version", internal.Version),
			attribute.String("gcp.client.repo", gcpClientRepo),
			attribute.String("gcp.client.artifact", gcpClientArtifact),
		),
		trace.WithAttributes(addAttrs),
	}
	newAttrs := attribute.Int("fakeKey", 800)

	ctx, span := startSpan(ctx, nil, spanName, spanStartOpts...)
	span.SetAttributes(newAttrs)
	endSpan(ctx, nil)

	spans := e.GetSpans()
	if len(spans) != 1 {
		t.Errorf("expected one span, got %d", len(spans))
	}

	// Test StartSpanOption and Cloud Trace adoption common attributes are appended.
	// Test startSpan returns the span and additional attributes can be set.
	wantSpan := createWantSpanStub(spanName)
	wantSpan.Attributes = append(wantSpan.Attributes, addAttrs)
	wantSpan.Attributes = append(wantSpan.Attributes, newAttrs)
	opts := []cmp.Option{
		cmp.Comparer(spanAttributesComparer),
	}
	for _, span := range spans {
		if diff := testutil.Diff(span, wantSpan, opts...); diff != "" {
			t.Errorf("diff: -got, +want:\n%s\n", diff)
		}
	}
	e.Reset()
}

func TestTraceStartSpanUsesGivenTracer(t *testing.T) {
	ctx := context.Background()
	globalExporter := tracetest.NewInMemoryExporter()
	globalProvider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(globalExporter))
	defer globalProvider.Shutdown(ctx)
	origProvider := otel.GetTracerProvider()
	t.Cleanup(func() { otel.SetTracerProvider(origProvider) })
	otel.SetTracerProvider(globalProvider)
	clientExporter := tracetest.NewInMemoryExporter()
	clientProvider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(clientExporter))
	defer clientProvider.Shutdown(ctx)
	ot := &openTelemetryConfig{tracer: clientProvider.Tracer(defaultTracerName)}

	ctx, _ = startSpan(ctx, ot.spanTracer(), "TestSpan")
	endSpan(ctx, nil)

	if g, w := len(clientExporter.GetSpans()), 1; g != w {
		t.Fatalf("client span count mismatch\n Got: %v\nWant: %v", g, w)
	}
	if g, w := len(globalExporter.GetSpans()), 0; g != w {
		t.Fatalf("global span count mismatch\n Got: %v\nWant: %v", g, w)
	}
}

func TestTraceNilConfig(t *testing.T) {
	t.Parallel()
	var ot *openTelemetryConfig
	if g := ot.spanTracer(); g != nil {
		t.Fatalf("tracer mismatch\n Got: %v\nWant: nil", g)
	}
	ctx, span := ot.startSpan(context.Background(), "TestSpan")
	if span == nil {
		t.Fatal("missing span")
	}
	endSpan(ctx, nil)
}

func TestTraceClientSpansUseClientTracer(t *testing.T) {
	ctx := context.Background()
	server, client, teardown := setupMockedTestServer(t)
	defer teardown()
	globalRecorder := tracetest.NewSpanRecorder()
	globalProvider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(globalRecorder))
	defer globalProvider.Shutdown(ctx)
	origProvider := otel.GetTracerProvider()
	t.Cleanup(func() { otel.SetTracerProvider(origProvider) })
	otel.SetTracerProvider(globalProvider)
	update := NewStatement(stestutil.UpdateBarSetFoo)
	mutation := Insert("Foo", []string{"Bar"}, []any{1})

	for _, tc := range []struct {
		name string
		run  func(t *testing.T)
		want []string
	}{
		{
			name: "query",
			run: func(t *testing.T) {
				if err := client.Single().Query(ctx, NewStatement(stestutil.SelectFooFromBar)).Do(func(*Row) error { return nil }); err != nil {
					t.Fatal(err)
				}
			},
			want: []string{"Query", "RowIterator"},
		},
		{
			name: "read",
			run: func(t *testing.T) {
				if err := client.Single().Read(ctx, "Albums", AllKeys(), []string{"SingerId", "AlbumId", "AlbumTitle"}).Do(func(*Row) error { return nil }); err != nil {
					t.Fatal(err)
				}
			},
			want: []string{"Read", "RowIterator"},
		},
		{
			name: "read/write transaction",
			run: func(t *testing.T) {
				if _, err := client.ReadWriteTransaction(ctx, func(ctx context.Context, tx *ReadWriteTransaction) error {
					if _, err := tx.Update(ctx, update); err != nil {
						return err
					}
					_, err := tx.BatchUpdate(ctx, []Statement{update})
					return err
				}); err != nil {
					t.Fatal(err)
				}
			},
			want: []string{"ReadWriteTransaction", "Update", "BatchUpdate"},
		},
		{
			name: "read/write transaction with options",
			run: func(t *testing.T) {
				if _, err := client.ReadWriteTransactionWithOptions(ctx, func(context.Context, *ReadWriteTransaction) error { return nil }, TransactionOptions{}); err != nil {
					t.Fatal(err)
				}
			},
			want: []string{"ReadWriteTransactionWithOptions"},
		},
		{
			name: "apply",
			run: func(t *testing.T) {
				if _, err := client.Apply(ctx, []*Mutation{mutation}); err != nil {
					t.Fatal(err)
				}
			},
			want: []string{"Apply"},
		},
		{
			name: "partitioned update",
			run: func(t *testing.T) {
				if _, err := client.PartitionedUpdate(ctx, update); err != nil {
					t.Fatal(err)
				}
			},
			want: []string{"PartitionedUpdate"},
		},
		{
			name: "batch write",
			run: func(t *testing.T) {
				if err := client.BatchWrite(ctx, []*MutationGroup{{Mutations: []*Mutation{mutation}}}).Do(func(*spannerpb.BatchWriteResponse) error { return nil }); err != nil {
					t.Fatal(err)
				}
			},
			want: []string{"BatchWrite", "BatchWriteResponseIterator"},
		},
		{
			name: "create session",
			run: func(t *testing.T) {
				client.sm.mu.Lock()
				creation := client.sm.ensureMultiplexedSessionCreationLocked(true)
				client.sm.mu.Unlock()
				<-creation.done
			},
			want: []string{"CreateSession"},
		},
		{
			name: "batch read",
			run: func(t *testing.T) {
				txn, err := client.BatchReadOnlyTransaction(ctx, StrongRead())
				if err != nil {
					t.Fatal(err)
				}
				defer txn.Cleanup(ctx)
				partitions, err := txn.PartitionQuery(ctx, NewStatement(stestutil.SelectFooFromBar), PartitionOptions{MaxPartitions: 1})
				if err != nil {
					t.Fatal(err)
				}
				if g, w := len(partitions), 1; g != w {
					t.Fatalf("partition count mismatch\n Got: %v\nWant: %v", g, w)
				}
				if err := server.TestSpanner.PutPartitionResult(partitions[0].pt, server.CreateSingleRowSingersResult(0)); err != nil {
					t.Fatal(err)
				}
				if err := txn.Execute(ctx, partitions[0]).Do(func(*Row) error { return nil }); err != nil {
					t.Fatal(err)
				}
			},
			want: []string{"RowIterator"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := tracetest.NewSpanRecorder()
			provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
			defer provider.Shutdown(ctx)
			client.otConfig.tracer = provider.Tracer(defaultTracerName)
			defer func() { client.otConfig.tracer = nil }()
			globalRecorder.Reset()

			tc.run(t)

			started := make(map[string]bool)
			for _, span := range recorder.Started() {
				started[span.Name()] = true
			}
			for _, name := range tc.want {
				if !started[prependPackageName(name)] {
					t.Errorf("span %q was not created with the client tracer, got %v", name, started)
				}
			}
			for _, span := range globalRecorder.Started() {
				if strings.HasPrefix(span.Name(), gcpClientArtifact+".") {
					t.Errorf("span %q was created with the global tracer", span.Name())
				}
			}
		})
	}
}

func TestTraceClientsUseTheirOwnTracer(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	var recorders []*tracetest.SpanRecorder
	var clients []*Client
	for i := 0; i < 2; i++ {
		_, client, teardown := setupMockedTestServer(t)
		defer teardown()
		recorder := tracetest.NewSpanRecorder()
		provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
		defer provider.Shutdown(ctx)
		client.otConfig.tracer = provider.Tracer(defaultTracerName)
		recorders = append(recorders, recorder)
		clients = append(clients, client)
	}

	for i, client := range clients {
		for j := 0; j <= i; j++ {
			if err := client.Single().Query(ctx, NewStatement(stestutil.SelectFooFromBar)).Do(func(*Row) error { return nil }); err != nil {
				t.Fatal(err)
			}
		}
	}

	for i, recorder := range recorders {
		queries := 0
		for _, span := range recorder.Started() {
			if span.Name() == prependPackageName("Query") {
				queries++
			}
		}
		if g, w := queries, i+1; g != w {
			t.Errorf("query span count of client %d mismatch\n Got: %v\nWant: %v", i, g, w)
		}
	}
}

func createWantSpanStub(spanName string) tracetest.SpanStub {
	return tracetest.SpanStub{
		Name: prependPackageName(spanName),
		Attributes: []attribute.KeyValue{
			attribute.String("gcp.client.version", internal.Version),
			attribute.String("gcp.client.repo", gcpClientRepo),
			attribute.String("gcp.client.artifact", gcpClientArtifact),
		},
		InstrumentationLibrary: instrumentation.Scope{
			Name:    "cloud.google.com/go/spanner",
			Version: internal.Version,
		},
	}
}

func spanAttributesComparer(a, b tracetest.SpanStub) bool {
	if a.Name != b.Name {
		return false
	}
	if len(a.Attributes) != len(b.Attributes) {
		return false
	}
	if a.InstrumentationLibrary != b.InstrumentationLibrary {
		return false
	}
	return true
}

func BenchmarkSetSpanAttributes(b *testing.B) {
	testCases := []struct {
		name string
		req  any
	}{
		{
			name: "ExecuteSqlRequest",
			req: &spannerpb.ExecuteSqlRequest{
				RequestOptions: &spannerpb.RequestOptions{
					TransactionTag: "tx-tag-1",
					RequestTag:     "req-tag-1",
				},
				Sql: "SELECT 1",
			},
		},
		{
			name: "ExecuteBatchDmlRequest",
			req: &spannerpb.ExecuteBatchDmlRequest{
				RequestOptions: &spannerpb.RequestOptions{
					TransactionTag: "tx-tag-2",
					RequestTag:     "req-tag-2",
				},
				Statements: []*spannerpb.ExecuteBatchDmlRequest_Statement{
					{Sql: "UPDATE t SET c = 1"},
					{Sql: "UPDATE t2 SET c = 2"},
				},
			},
		},
		{
			name: "ReadRequest",
			req: &spannerpb.ReadRequest{
				RequestOptions: &spannerpb.RequestOptions{
					TransactionTag: "tx-tag-3",
					RequestTag:     "req-tag-3",
				},
				Table: "MyTable",
			},
		},
		{
			name: "CommitRequest",
			req: &spannerpb.CommitRequest{
				RequestOptions: &spannerpb.RequestOptions{
					TransactionTag: "tx-tag-4",
					RequestTag:     "req-tag-4",
				},
			},
		},
		{
			name: "PartitionQueryRequest",
			req: &spannerpb.PartitionQueryRequest{
				Sql: "SELECT * FROM Table",
			},
		},
		{
			name: "PartitionReadRequest",
			req: &spannerpb.PartitionReadRequest{
				Table: "AnotherTable",
			},
		},
		{
			name: "BatchWriteRequest - no attributes",
			req:  &spannerpb.BatchWriteRequest{},
		},
		{
			name: "Empty struct - no attributes",
			req:  struct{}{},
		},
	}

	for _, tc := range testCases {
		b.Run(tc.name, func(b *testing.B) {
			// Benchmark with a recording span.
			b.Run("recording", func(b *testing.B) {
				recorder := tracetest.NewSpanRecorder()
				provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
				tracer := provider.Tracer("test-tracer")
				_, span := tracer.Start(context.Background(), "test-span")

				b.ReportAllocs()
				b.ResetTimer()

				timings := make([]time.Duration, b.N)
				for i := 0; i < b.N; i++ {
					start := time.Now()
					setSpanAttributes(span, tc.req)
					timings[i] = time.Since(start)
				}

				b.StopTimer()

				if len(timings) > 0 {
					sort.Slice(timings, func(i, j int) bool { return timings[i] < timings[j] })
					p50 := timings[int(float64(len(timings)-1)*0.50)]
					p90 := timings[int(float64(len(timings)-1)*0.90)]
					p99 := timings[int(float64(len(timings)-1)*0.99)]
					b.ReportMetric(float64(p50.Nanoseconds()), "p50-ns/op")
					b.ReportMetric(float64(p90.Nanoseconds()), "p90-ns/op")
					b.ReportMetric(float64(p99.Nanoseconds()), "p99-ns/op")
				}
			})

			// Benchmark with a non-recording span.
			b.Run("not-recording", func(b *testing.B) {
				noopTracerProvider := trace.NewNoopTracerProvider()
				tracer := noopTracerProvider.Tracer("test-tracer")
				_, span := tracer.Start(context.Background(), "test-span")

				b.ReportAllocs()
				b.ResetTimer()
				timings := make([]time.Duration, b.N)
				for i := 0; i < b.N; i++ {
					start := time.Now()
					setSpanAttributes(span, tc.req)
					timings[i] = time.Since(start)
				}
				b.StopTimer()

				if len(timings) > 0 {
					sort.Slice(timings, func(i, j int) bool { return timings[i] < timings[j] })
					p50 := timings[int(float64(len(timings)-1)*0.50)]
					p90 := timings[int(float64(len(timings)-1)*0.90)]
					p99 := timings[int(float64(len(timings)-1)*0.99)]
					b.ReportMetric(float64(p50.Nanoseconds()), "p50-ns/op")
					b.ReportMetric(float64(p90.Nanoseconds()), "p90-ns/op")
					b.ReportMetric(float64(p99.Nanoseconds()), "p99-ns/op")
				}
			})
		})
	}
}
