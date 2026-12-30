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
	"log"

	btopt "cloud.google.com/go/bigtable/internal/option"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

const (
	// channelFallbackCountMetricName is the OTel instrument name for counting
	// channel pool fallback transitions. Under clientMeterName
	// ("bigtable.googleapis.com/internal/client/") this exports to Cloud
	// Monitoring as "bigtable.googleapis.com/internal/client/channel_fallback_count",
	// matching Java's ClientChannelPoolFallbackCount.
	channelFallbackCountMetricName = "channel_fallback_count"
)

// ChannelFallbackReason identifies why FallbackChannelPool switched between
// its primary and fallback pools. Values match Java's
// PoolFallbackListener.ChannelFallbackReason enum names for cross-client
// metric parity.
type ChannelFallbackReason string

const (
	// ChannelFallbackReasonErrorRate indicates fallback from the primary pool
	// to the fallback pool because the session-open failure rate met or
	// exceeded the configured threshold.
	ChannelFallbackReasonErrorRate ChannelFallbackReason = "ERROR_RATE"

	// ChannelFallbackReasonFallbackDisable indicates switching back from the
	// fallback pool to the primary pool because fallback was disabled via
	// configuration update.
	ChannelFallbackReasonFallbackDisable ChannelFallbackReason = "FALLBACK_DISABLE"
)

// PoolFallbackListener observes FallbackChannelPool switches between its
// primary and fallback pools. Implementations must not block and must not
// synchronously call back into FallbackChannelPool.
type PoolFallbackListener interface {
	OnFallback(from, to string, reason ChannelFallbackReason)
}

// PoolFallbackListenerFunc adapts a function to PoolFallbackListener.
type PoolFallbackListenerFunc func(from, to string, reason ChannelFallbackReason)

// OnFallback calls f(from, to, reason) when f is non-nil.
func (f PoolFallbackListenerFunc) OnFallback(from, to string, reason ChannelFallbackReason) {
	if f != nil {
		f(from, to, reason)
	}
}

type noopPoolFallbackListener struct{}

func (noopPoolFallbackListener) OnFallback(string, string, ChannelFallbackReason) {}

type metricPoolFallbackListener struct {
	counter metric.Int64Counter
}

func (l *metricPoolFallbackListener) OnFallback(from, to string, reason ChannelFallbackReason) {
	l.counter.Add(
		context.Background(),
		1,
		metric.WithAttributes(
			attribute.String("from", from),
			attribute.String("to", to),
			attribute.String("reason", string(reason)),
		),
	)
}

// NewChannelFallbackMetricListener constructs a PoolFallbackListener that
// records fallback events on the "channel_fallback_count" OTel Int64Counter
// under clientMeterName. Returns a no-op listener when meterProvider is nil
// or instrument creation fails so callers never have to nil-check.
func NewChannelFallbackMetricListener(meterProvider metric.MeterProvider, logger *log.Logger) PoolFallbackListener {
	if meterProvider == nil {
		return noopPoolFallbackListener{}
	}
	counter, err := meterProvider.Meter(clientMeterName).Int64Counter(
		channelFallbackCountMetricName,
		metric.WithDescription("Number of fallback occurrences."),
		metric.WithUnit("1"),
	)
	if err != nil {
		btopt.Debugf(logger, "bigtable_connpool: failed to create %s counter: %v", channelFallbackCountMetricName, err)
		return noopPoolFallbackListener{}
	}
	return &metricPoolFallbackListener{counter: counter}
}
