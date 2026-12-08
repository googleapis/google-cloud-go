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
	"encoding/base64"
	"testing"

	btpb "cloud.google.com/go/bigtable/apiv2/bigtablepb"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/stats"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func collectAttemptTransportAndConnErr(t *testing.T, reader *sdkmetric.ManualReader) (transportType string, gotTransport bool, connErr int64, gotConnErr bool) {
	t.Helper()
	rm := metricdata.ResourceMetrics{}
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("reader.Collect: %v", err)
	}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			switch m.Name {
			case MetricNameAttemptLatencies2:
				if hist, ok := m.Data.(metricdata.Histogram[float64]); ok && len(hist.DataPoints) > 0 {
					if v, ok := hist.DataPoints[0].Attributes.Value(attribute.Key(MetricTransportType)); ok {
						transportType = v.AsString()
						gotTransport = true
					}
				}
			case MetricNameConnErrCount:
				if sum, ok := m.Data.(metricdata.Sum[int64]); ok {
					for _, dp := range sum.DataPoints {
						connErr += dp.Value
					}
					gotConnErr = true
				}
			}
		}
	}
	return transportType, gotTransport, connErr, gotConnErr
}

func TestTracer_ClassicVsSessionTransportTypeAndConnErr(t *testing.T) {
	errUnavail := status.Error(codes.Unavailable, "connection failed")

	t.Run("ClassicPreHeaderFailure", func(t *testing.T) {
		reader := sdkmetric.NewManualReader()
		mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
		tf, err := NewFactoryForTest("proj", "inst", "app", mp)
		if err != nil {
			t.Fatalf("NewFactoryForTest: %v", err)
		}
		mt := tf.CreateTracer(context.Background(), "tbl", false)
		mt.SetMethod("ReadRow")
		mt.RecordAttemptStart()
		mt.RecordAttemptCompletion(errUnavail)

		tt, gotTT, connErr, gotConn := collectAttemptTransportAndConnErr(t, reader)
		if !gotTT || tt != "" {
			t.Errorf("attempt_latencies2 transport_type = (%q, %v), want (%q, true)", tt, gotTT, "")
		}
		if !gotConn || connErr != 1 {
			t.Errorf("connectivity_error_count = (%d, %v), want (1, true)", connErr, gotConn)
		}
	})

	t.Run("ClassicPeerInfoUnknown", func(t *testing.T) {
		reader := sdkmetric.NewManualReader()
		mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
		tf, err := NewFactoryForTest("proj", "inst", "app", mp)
		if err != nil {
			t.Fatalf("NewFactoryForTest: %v", err)
		}
		// Set a non-default field so proto3 marshaling produces non-empty bytes;
		// TRANSPORT_TYPE_UNKNOWN (0) alone marshals to []byte{} and is treated as absent.
		raw, err := proto.Marshal(&btpb.PeerInfo{
			TransportType:             btpb.PeerInfo_TRANSPORT_TYPE_UNKNOWN,
			ApplicationFrontendRegion: "us-central1",
		})
		if err != nil {
			t.Fatalf("proto.Marshal: %v", err)
		}
		mt := tf.CreateTracer(context.Background(), "tbl", false)
		mt.SetMethod("ReadRow")
		ctx := NewContext(context.Background(), mt)
		mt.RecordAttemptStart()
		sh := &StatsHandler{}
		sh.HandleRPC(ctx, &stats.InHeader{
			Client: true,
			Header: metadata.MD{PeerInfoMDKey: []string{base64.RawURLEncoding.EncodeToString(raw)}},
		})
		mt.RecordAttemptCompletion(nil)

		tt, gotTT, connErr, gotConn := collectAttemptTransportAndConnErr(t, reader)
		if !gotTT || tt != "unknown" {
			t.Errorf("attempt_latencies2 transport_type = (%q, %v), want (%q, true)", tt, gotTT, "unknown")
		}
		if !gotConn || connErr != 0 {
			t.Errorf("connectivity_error_count = (%d, %v), want (0, true)", connErr, gotConn)
		}
	})

	t.Run("SessionPreHandshakeFailureCountsConnErr", func(t *testing.T) {
		reader := sdkmetric.NewManualReader()
		mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
		tf, err := NewFactoryForTest("proj", "inst", "app", mp)
		if err != nil {
			t.Fatalf("NewFactoryForTest: %v", err)
		}
		mt := tf.CreateTracer(context.Background(), "tbl", false)
		mt.SetMethod("ReadRow")
		mt.RecordAttemptStart()
		mt.CurrAttempt().SetTransportType(TransportTypeName(btpb.PeerInfo_TRANSPORT_TYPE_SESSION_UNKNOWN))
		mt.RecordAttemptCompletion(errUnavail)

		tt, gotTT, connErr, gotConn := collectAttemptTransportAndConnErr(t, reader)
		if !gotTT || tt != "session_unknown" {
			t.Errorf("attempt_latencies2 transport_type = (%q, %v), want (%q, true)", tt, gotTT, "session_unknown")
		}
		if !gotConn || connErr != 1 {
			t.Errorf("connectivity_error_count = (%d, %v), want (1, true)", connErr, gotConn)
		}
	})

	t.Run("SessionPeerInfoPresentClearsConnErr", func(t *testing.T) {
		reader := sdkmetric.NewManualReader()
		mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
		tf, err := NewFactoryForTest("proj", "inst", "app", mp)
		if err != nil {
			t.Fatalf("NewFactoryForTest: %v", err)
		}
		mt := tf.CreateTracer(context.Background(), "tbl", false)
		mt.SetMethod("ReadRow")
		mt.RecordAttemptStart()
		mt.CurrAttempt().SetTransportType(TransportTypeName(btpb.PeerInfo_TRANSPORT_TYPE_SESSION_UNKNOWN))
		mt.CurrAttempt().MarkPeerInfoPresent()
		mt.RecordAttemptCompletion(nil)

		tt, gotTT, connErr, gotConn := collectAttemptTransportAndConnErr(t, reader)
		if !gotTT || tt != "session_unknown" {
			t.Errorf("attempt_latencies2 transport_type = (%q, %v), want (%q, true)", tt, gotTT, "session_unknown")
		}
		if !gotConn || connErr != 0 {
			t.Errorf("connectivity_error_count = (%d, %v), want (0, true)", connErr, gotConn)
		}
	})
}
