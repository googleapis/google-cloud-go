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
	"errors"
	"fmt"

	"cloud.google.com/go/spanner/internal"
	"go.opentelemetry.io/otel"
	otelcodes "go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/api/googleapi"
	"google.golang.org/grpc/status"
)

const (
	defaultTracerName = "cloud.google.com/go/spanner"
	gcpClientRepo     = "googleapis/google-cloud-go"
	gcpClientArtifact = "cloud.google.com/go/spanner"
	// GcpResourceNamePrefix is the prefix for Spanner GCP resource names span attribute.
	GcpResourceNamePrefix = "//spanner.googleapis.com/"
)

func tracer() trace.Tracer {
	return otel.Tracer(defaultTracerName, trace.WithInstrumentationVersion(internal.Version))
}

// startSpan creates a span and a context.Context containing the newly-created span.
// If the context.Context provided in `ctx` contains a span then the newly-created
// span will be a child of that span, otherwise it will be a root span.
// The span is created with t, or with the global tracer if t is nil.
func startSpan(ctx context.Context, t trace.Tracer, name string, opts ...trace.SpanStartOption) (context.Context, trace.Span) {
	if t == nil {
		t = tracer()
	}
	name = prependPackageName(name)
	ctx, span := t.Start(ctx, name, opts...)
	return ctx, span
}

// spanTracer returns the tracer for the spans of a client, or nil if the
// global tracer should be used.
func (ot *openTelemetryConfig) spanTracer() trace.Tracer {
	if ot == nil {
		return nil
	}
	return ot.tracer
}

// startSpan starts a span with the tracer and the common span start options of
// a client. The global tracer is used if ot is nil.
func (ot *openTelemetryConfig) startSpan(ctx context.Context, name string) (context.Context, trace.Span) {
	if ot == nil {
		return startSpan(ctx, nil, name)
	}
	return startSpan(ctx, ot.tracer, name, ot.commonTraceStartOptions...)
}

// endSpan retrieves the current span from ctx and completes the span.
// If an error occurs, the error is recorded as an exception span event for this span,
// and the span status is set in the form of a code and a description.
func endSpan(ctx context.Context, err error) {
	span := trace.SpanFromContext(ctx)
	if err != nil {
		span.SetStatus(otelcodes.Error, toOpenTelemetryStatusDescription(err))
		span.RecordError(err)
	}
	span.End()
}

// toOpenTelemetryStatus converts an error to an equivalent OpenTelemetry status description.
func toOpenTelemetryStatusDescription(err error) string {
	var err2 *googleapi.Error
	if ok := errors.As(err, &err2); ok {
		return err2.Message
	} else if s, ok := status.FromError(err); ok {
		return s.Message()
	} else {
		return err.Error()
	}
}

func prependPackageName(spanName string) string {
	return fmt.Sprintf("%s.%s", gcpClientArtifact, spanName)
}
