// Copyright 2023 Google LLC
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

package transport

import (
	"context"
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"testing"

	"cloud.google.com/go/auth"
	"cloud.google.com/go/auth/credentials"
	"cloud.google.com/go/auth/internal"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/baggage"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

// TestCloneDetectOptions_FieldTest is meant to fail every time a new field is
// added to the detect.Options type. This tests exists to make sure the
// CloneDetectOptions function is updated to copy over any new fields in the
// future. To make the test pass simply bump the int, but please also clone the
// relevant fields.
func TestCloneDetectOptions_FieldTest(t *testing.T) {
	const WantNumberOfFields = 15
	o := credentials.DetectOptions{}
	got := reflect.TypeOf(o).NumField()
	if got != WantNumberOfFields {
		t.Errorf("if this fails please read comment above the test: got %v, want %v", got, WantNumberOfFields)
	}
}

func TestCloneDetectOptions(t *testing.T) {
	oldDo := &credentials.DetectOptions{
		TokenBindingType:    credentials.MTLSHardBinding,
		Audience:            "aud",
		Subject:             "sub",
		EarlyTokenRefresh:   42,
		DisableAsyncRefresh: true,
		TokenURL:            "TokenURL",
		STSAudience:         "STSAudience",
		CredentialsFile:     "CredentialsFile",
		UseSelfSignedJWT:    true,
		CredentialsJSON:     []byte{1, 2, 3, 4, 5},
		Scopes:              []string{"a", "b"},
		Client:              &http.Client{},
		AuthHandlerOptions: &auth.AuthorizationHandlerOptions{
			Handler: func(authCodeURL string) (code string, state string, err error) {
				return "", "", nil
			},
			State: "state",
			PKCEOpts: &auth.PKCEOptions{
				Challenge:       "Challenge",
				ChallengeMethod: "ChallengeMethod",
				Verifier:        "Verifier",
			},
		},
	}
	newDo := CloneDetectOptions(oldDo)

	// Simple fields
	if got, want := newDo.TokenBindingType, oldDo.TokenBindingType; got != want {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got, want := newDo.Audience, oldDo.Audience; got != want {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got, want := newDo.Subject, oldDo.Subject; got != want {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got, want := newDo.EarlyTokenRefresh, oldDo.EarlyTokenRefresh; got != want {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got, want := newDo.DisableAsyncRefresh, oldDo.DisableAsyncRefresh; got != want {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got, want := newDo.TokenURL, oldDo.TokenURL; got != want {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got, want := newDo.STSAudience, oldDo.STSAudience; got != want {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got, want := newDo.CredentialsFile, oldDo.CredentialsFile; got != want {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got, want := newDo.UseSelfSignedJWT, oldDo.UseSelfSignedJWT; got != want {
		t.Fatalf("got %v, want %v", got, want)
	}

	// Slices
	if got, want := len(newDo.CredentialsJSON), len(oldDo.CredentialsJSON); got != want {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got, want := newDo.CredentialsJSON, oldDo.CredentialsJSON; reflect.ValueOf(got).Pointer() == reflect.ValueOf(want).Pointer() {
		t.Fatalf("CredentialsJSON should not reference the same slice")
	}
	if got, want := len(newDo.Scopes), len(oldDo.Scopes); got != want {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got, want := newDo.Scopes, oldDo.Scopes; reflect.ValueOf(got).Pointer() == reflect.ValueOf(want).Pointer() {
		t.Fatalf("Scopes should not reference the same slice")
	}

	// Pointer types that should be the same memory
	if got, want := newDo.Client, oldDo.Client; reflect.ValueOf(got).Pointer() != reflect.ValueOf(want).Pointer() {
		t.Fatalf("Scopes should not reference the same slice")
	}
	if got, want := newDo.AuthHandlerOptions, oldDo.AuthHandlerOptions; reflect.ValueOf(got).Pointer() != reflect.ValueOf(want).Pointer() {
		t.Fatalf("Scopes should not reference the same slice")
	}
}

func TestStaticTelemetryAttributes_KnownKeys(t *testing.T) {
	// Existing keys are used by generated code and cannot be removed or modified.
	// New keys may be added, but they will need to also be added to
	// auth/internal/transport/transport.go and transport wrappers
	// auth/httptransport/transport.go and auth/grpctransport/grpctransport.go
	// before they will appear in telemetry.
	want := []string{
		"gcp.client.service",
		"gcp.client.version",
		"gcp.client.repo",
		"gcp.client.artifact",
		"gcp.client.language",
		"url.domain",
	}
	if !reflect.DeepEqual(knownKeys, want) {
		t.Errorf("got %v, want %v", knownKeys, want)
	}
}

func TestDefaultHTTPClientWithTLS_DisablesRedirects(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirected" {
			t.Error("client unexpectedly followed redirect")
			w.WriteHeader(http.StatusOK)
			return
		}
		http.Redirect(w, r, "/redirected", http.StatusFound)
	}))
	defer ts.Close()

	client := DefaultHTTPClientWithTLS(&tls.Config{})
	resp, err := client.Get(ts.URL)
	if err != nil {
		t.Fatalf("client.Get() = %v, want nil", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusFound {
		t.Errorf("got status %d, want %d", resp.StatusCode, http.StatusFound)
	}
	if got, want := resp.Header.Get("Location"), "/redirected"; got != want {
		t.Errorf("got Location %q, want %q", got, want)
	}
}

func TestDefaultPropagator(t *testing.T) {
	orig := otel.GetTextMapPropagator()
	if orig == nil || len(orig.Fields()) == 0 {
		orig = propagation.NewCompositeTextMapPropagator()
	}
	t.Cleanup(func() { otel.SetTextMapPropagator(orig) })

	traceID, err := trace.TraceIDFromHex("4bf92f3577b34da6a3ce929d0e0e4736")
	if err != nil {
		t.Fatalf("TraceIDFromHex: %v", err)
	}
	spanID, err := trace.SpanIDFromHex("00f067aa0ba902b7")
	if err != nil {
		t.Fatalf("SpanIDFromHex: %v", err)
	}
	ts, err := trace.ParseTraceState("rojo=00f067aa0ba902b7")
	if err != nil {
		t.Fatalf("ParseTraceState: %v", err)
	}
	sampledCtx := trace.ContextWithSpanContext(context.Background(), trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    traceID,
		SpanID:     spanID,
		TraceFlags: trace.FlagsSampled,
		TraceState: ts,
	}))
	unsampledCtx := trace.ContextWithSpanContext(context.Background(), trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: traceID,
		SpanID:  spanID,
	}))
	member, err := baggage.NewMember("k", "v")
	if err != nil {
		t.Fatalf("NewMember: %v", err)
	}
	bag, err := baggage.New(member)
	if err != nil {
		t.Fatalf("baggage.New: %v", err)
	}
	bagCtx := baggage.ContextWithBaggage(sampledCtx, bag)

	const existingTraceparent = "00-11111111111111111111111111111111-2222222222222222-01"

	tests := []struct {
		name            string
		otelPropagators string
		global          propagation.TextMapPropagator
		ctx             context.Context
		initialHeaders  http.Header
		wantTraceparent string
		wantTracestate  string
		wantBaggage     string
		wantFields      []string
	}{
		{
			name:            "nil global falls back to W3C sampled",
			global:          nil,
			ctx:             bagCtx,
			wantTraceparent: "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
			wantTracestate:  "rojo=00f067aa0ba902b7",
			wantFields:      []string{"traceparent", "tracestate"},
		},
		{
			name:            "empty global falls back to W3C sampled",
			global:          propagation.NewCompositeTextMapPropagator(),
			ctx:             bagCtx,
			wantTraceparent: "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
			wantTracestate:  "rojo=00f067aa0ba902b7",
			wantFields:      []string{"traceparent", "tracestate"},
		},
		{
			name:            "empty global falls back to W3C unsampled",
			global:          propagation.NewCompositeTextMapPropagator(),
			ctx:             unsampledCtx,
			wantTraceparent: "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-00",
			wantFields:      []string{"traceparent", "tracestate"},
		},
		{
			name:       "empty global skips invalid span",
			global:     propagation.NewCompositeTextMapPropagator(),
			ctx:        context.Background(),
			wantFields: []string{"traceparent", "tracestate"},
		},
		{
			name:            "fallback preserves existing traceparent and skips tracestate",
			global:          propagation.NewCompositeTextMapPropagator(),
			ctx:             sampledCtx,
			initialHeaders:  http.Header{"Traceparent": {existingTraceparent}},
			wantTraceparent: existingTraceparent,
			wantFields:      []string{"traceparent", "tracestate"},
		},
		{
			name:            "explicit TraceContext overwrites preset traceparent",
			global:          propagation.TraceContext{},
			ctx:             sampledCtx,
			initialHeaders:  http.Header{"Traceparent": {existingTraceparent}},
			wantTraceparent: "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
			wantTracestate:  "rojo=00f067aa0ba902b7",
			wantFields:      []string{"traceparent", "tracestate"},
		},
		{
			name:        "non-empty global propagator takes precedence",
			global:      propagation.Baggage{},
			ctx:         bagCtx,
			wantBaggage: "k=v",
			wantFields:  []string{"baggage"},
		},
		{
			name:            "non-empty composite global propagator takes precedence",
			global:          propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{}),
			ctx:             bagCtx,
			wantTraceparent: "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
			wantTracestate:  "rojo=00f067aa0ba902b7",
			wantBaggage:     "k=v",
			wantFields:      []string{"traceparent", "tracestate", "baggage"},
		},
		{
			name:            "OTEL_PROPAGATORS=none suppresses fallback",
			otelPropagators: "none",
			global:          propagation.NewCompositeTextMapPropagator(),
			ctx:             bagCtx,
		},
		{
			name:            "OTEL_PROPAGATORS mixed list containing none suppresses fallback",
			otelPropagators: "b3, NONE , tracecontext",
			global:          nil,
			ctx:             bagCtx,
		},
		{
			name:            "OTEL_PROPAGATORS comma-only value still falls back when global is empty",
			otelPropagators: " , ",
			global:          propagation.NewCompositeTextMapPropagator(),
			ctx:             bagCtx,
			wantTraceparent: "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
			wantTracestate:  "rojo=00f067aa0ba902b7",
			wantFields:      []string{"traceparent", "tracestate"},
		},
		{
			name:            "OTEL_PROPAGATORS=b3 without tracecontext suppresses fallback",
			otelPropagators: "b3",
			global:          propagation.NewCompositeTextMapPropagator(),
			ctx:             bagCtx,
		},
		{
			name:            "OTEL_PROPAGATORS with tracecontext still falls back when global is empty",
			otelPropagators: "tracecontext,baggage",
			global:          propagation.NewCompositeTextMapPropagator(),
			ctx:             bagCtx,
			wantTraceparent: "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
			wantTracestate:  "rojo=00f067aa0ba902b7",
			wantFields:      []string{"traceparent", "tracestate"},
		},
		{
			name:            "programmatic non-empty global propagator overrides OTEL_PROPAGATORS=none",
			otelPropagators: "none",
			global:          propagation.Baggage{},
			ctx:             bagCtx,
			wantBaggage:     "k=v",
			wantFields:      []string{"baggage"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("OTEL_PROPAGATORS", tc.otelPropagators)
			otel.SetTextMapPropagator(tc.global)
			p := DefaultPropagator()
			h := http.Header{}
			for k, vals := range tc.initialHeaders {
				h[k] = append([]string(nil), vals...)
			}
			p.Inject(tc.ctx, propagation.HeaderCarrier(h))
			if got := h.Get("traceparent"); got != tc.wantTraceparent {
				t.Errorf("traceparent = %q, want %q", got, tc.wantTraceparent)
			}
			if got := h.Get("tracestate"); got != tc.wantTracestate {
				t.Errorf("tracestate = %q, want %q", got, tc.wantTracestate)
			}
			if got := h.Get("baggage"); got != tc.wantBaggage {
				t.Errorf("baggage = %q, want %q", got, tc.wantBaggage)
			}
			gotFields := slices.Clone(p.Fields())
			wantFields := slices.Clone(tc.wantFields)
			slices.Sort(gotFields)
			slices.Sort(wantFields)
			if !slices.Equal(gotFields, wantFields) {
				t.Errorf("Fields() = %v, want %v", gotFields, wantFields)
			}
		})
	}

	t.Run("inject and extract delegate dynamically", func(t *testing.T) {
		t.Setenv("OTEL_PROPAGATORS", "")
		otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator())
		p := DefaultPropagator()
		carrier := propagation.MapCarrier{"traceparent": existingTraceparent, "baggage": "k=v"}

		h := http.Header{}
		p.Inject(bagCtx, propagation.HeaderCarrier(h))
		if got, want := h.Get("Traceparent"), "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"; got != want {
			t.Errorf("fallback Inject traceparent = %q, want %q", got, want)
		}
		if got := h.Get("Baggage"); got != "" {
			t.Errorf("fallback Inject baggage = %q, want empty", got)
		}
		extracted := p.Extract(context.Background(), carrier)
		if got := trace.SpanContextFromContext(extracted).TraceID().String(); got != "11111111111111111111111111111111" {
			t.Errorf("fallback Extract TraceID = %q, want 11111111111111111111111111111111", got)
		}
		if got := baggage.FromContext(extracted).Len(); got != 0 {
			t.Errorf("fallback Extract baggage len = %d, want 0", got)
		}

		otel.SetTextMapPropagator(propagation.Baggage{})
		h = http.Header{}
		p.Inject(bagCtx, propagation.HeaderCarrier(h))
		if got := h.Get("Traceparent"); got != "" {
			t.Errorf("late custom Inject traceparent = %q, want empty", got)
		}
		if got := h.Get("Baggage"); got != "k=v" {
			t.Errorf("late custom Inject baggage = %q, want k=v", got)
		}
		extracted = p.Extract(context.Background(), carrier)
		if trace.SpanContextFromContext(extracted).IsValid() {
			t.Errorf("expected custom Baggage propagator Extract not to populate span context")
		}
		if got := baggage.FromContext(extracted).Member("k").Value(); got != "v" {
			t.Errorf("custom Extract baggage k = %q, want v", got)
		}

		otel.SetTextMapPropagator(nil)
		h = http.Header{}
		p.Inject(bagCtx, propagation.HeaderCarrier(h))
		if got, want := h.Get("Traceparent"), "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"; got != want {
			t.Errorf("nil Inject traceparent = %q, want %q", got, want)
		}
		extracted = p.Extract(context.Background(), carrier)
		if got := trace.SpanContextFromContext(extracted).TraceID().String(); got != "11111111111111111111111111111111" {
			t.Errorf("nil Extract TraceID = %q, want 11111111111111111111111111111111", got)
		}
		if got := baggage.FromContext(extracted).Len(); got != 0 {
			t.Errorf("nil Extract baggage len = %d, want 0", got)
		}

		t.Setenv("OTEL_PROPAGATORS", "none")
		pNone := DefaultPropagator()
		otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator())
		extracted = pNone.Extract(context.Background(), carrier)
		if trace.SpanContextFromContext(extracted).IsValid() {
			t.Errorf("expected OTEL_PROPAGATORS=none Extract not to populate span context")
		}
		if got := baggage.FromContext(extracted).Len(); got != 0 {
			t.Errorf("OTEL_PROPAGATORS=none Extract baggage len = %d, want 0", got)
		}

		otel.SetTextMapPropagator(propagation.Baggage{})
		h = http.Header{}
		pNone.Inject(bagCtx, propagation.HeaderCarrier(h))
		if got := h.Get("Baggage"); got != "k=v" {
			t.Errorf("late custom Inject under OTEL_PROPAGATORS=none baggage = %q, want k=v", got)
		}
		extracted = pNone.Extract(context.Background(), carrier)
		if trace.SpanContextFromContext(extracted).IsValid() {
			t.Errorf("expected custom Baggage propagator Extract under OTEL_PROPAGATORS=none not to populate span context")
		}
		if got := baggage.FromContext(extracted).Member("k").Value(); got != "v" {
			t.Errorf("custom Extract under OTEL_PROPAGATORS=none baggage k = %q, want v", got)
		}
	})

	t.Run("invalid span does not touch nil carrier", func(t *testing.T) {
		t.Setenv("OTEL_PROPAGATORS", "")
		otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator())
		DefaultPropagator().Inject(context.Background(), nil)
	})

	t.Run("non-HeaderCarrier injects and preserves lowercase traceparent", func(t *testing.T) {
		t.Setenv("OTEL_PROPAGATORS", "")
		otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator())
		p := DefaultPropagator()

		empty := propagation.MapCarrier{}
		p.Inject(sampledCtx, empty)
		if got, want := empty["traceparent"], "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"; got != want {
			t.Errorf("MapCarrier empty traceparent = %q, want %q", got, want)
		}
		if got, want := empty["tracestate"], "rojo=00f067aa0ba902b7"; got != want {
			t.Errorf("MapCarrier empty tracestate = %q, want %q", got, want)
		}

		preset := propagation.MapCarrier{"traceparent": existingTraceparent}
		p.Inject(sampledCtx, preset)
		if got := preset["traceparent"]; got != existingTraceparent {
			t.Errorf("MapCarrier preset traceparent = %q, want %q", got, existingTraceparent)
		}
		if got := preset["tracestate"]; got != "" {
			t.Errorf("MapCarrier preset tracestate = %q, want empty", got)
		}
	})

	t.Run("OTEL_PROPAGATORS is snapshotted when DefaultPropagator is created", func(t *testing.T) {
		otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator())
		carrier := propagation.MapCarrier{"traceparent": existingTraceparent}

		t.Setenv("OTEL_PROPAGATORS", "")
		pEnabled := DefaultPropagator()
		t.Setenv("OTEL_PROPAGATORS", "none")

		h := http.Header{}
		pEnabled.Inject(sampledCtx, propagation.HeaderCarrier(h))
		if got, want := h.Get("Traceparent"), "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"; got != want {
			t.Errorf("snapshotted enabled Inject traceparent = %q, want %q", got, want)
		}
		if got := trace.SpanContextFromContext(pEnabled.Extract(context.Background(), carrier)).TraceID().String(); got != "11111111111111111111111111111111" {
			t.Errorf("snapshotted enabled Extract TraceID = %q, want 11111111111111111111111111111111", got)
		}
		if got, want := pEnabled.Fields(), []string{"traceparent", "tracestate"}; !reflect.DeepEqual(got, want) {
			t.Errorf("snapshotted enabled Fields() = %v, want %v", got, want)
		}

		pDisabled := DefaultPropagator()
		t.Setenv("OTEL_PROPAGATORS", "")

		h2 := http.Header{}
		pDisabled.Inject(sampledCtx, propagation.HeaderCarrier(h2))
		if got := h2.Get("Traceparent"); got != "" {
			t.Errorf("snapshotted disabled Inject traceparent = %q, want empty", got)
		}
		if trace.SpanContextFromContext(pDisabled.Extract(context.Background(), carrier)).IsValid() {
			t.Errorf("snapshotted disabled Extract unexpectedly populated span context")
		}
		if got := pDisabled.Fields(); len(got) != 0 {
			t.Errorf("snapshotted disabled Fields() = %v, want empty", got)
		}
	})
}

func TestResolveUniverseDomain(t *testing.T) {
	tests := []struct {
		name     string
		override string
		envVar   string
		want     string
	}{
		{
			name: "default when unset",
			want: internal.DefaultUniverseDomain,
		},
		{
			name:     "explicit override",
			override: "example.com",
			want:     "example.com",
		},
		{
			name:   "env var fallback",
			envVar: "env.example.com",
			want:   "env.example.com",
		},
		{
			name:     "explicit override takes precedence over env var",
			override: "example.com",
			envVar:   "env.example.com",
			want:     "example.com",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(internal.UniverseDomainEnvVar, tc.envVar)
			if got := ResolveUniverseDomain(tc.override); got != tc.want {
				t.Errorf("ResolveUniverseDomain(%q) = %q, want %q", tc.override, got, tc.want)
			}
		})
	}
}
