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

package credentials

import (
	"context"
	"errors"
	"testing"

	"cloud.google.com/go/auth"
	"cloud.google.com/go/auth/internal/regionalaccessboundary"
)

type staticTokenProvider struct{}

func (staticTokenProvider) Token(context.Context) (*auth.Token, error) {
	return &auth.Token{Value: "token"}, nil
}

func TestWrapWithRAB(t *testing.T) {
	base := staticTokenProvider{}
	saConfig := func() (regionalaccessboundary.ConfigProvider, error) {
		return regionalaccessboundary.NewServiceAccountConfigProvider("sa@project.iam.gserviceaccount.com", ""), nil
	}

	t.Run("disabled does not build config", func(t *testing.T) {
		t.Setenv("GOOGLE_AUTH_TRUST_BOUNDARY_ENABLED", "")
		called := false
		got := wrapWithRAB(&DetectOptions{}, base, func() (regionalaccessboundary.ConfigProvider, error) {
			called = true
			return saConfig()
		})
		if called {
			t.Error("wrapWithRAB() built the config provider while RAB is disabled")
		}
		if got != base {
			t.Errorf("wrapWithRAB() = %T, want the base token provider", got)
		}
	})

	t.Run("enabled wraps with RAB provider", func(t *testing.T) {
		t.Setenv("GOOGLE_AUTH_TRUST_BOUNDARY_ENABLED", "true")
		got := wrapWithRAB(&DetectOptions{}, base, saConfig)
		if _, ok := got.(*regionalaccessboundary.DataProvider); !ok {
			t.Errorf("wrapWithRAB() = %T, want *regionalaccessboundary.DataProvider", got)
		}
	})

	t.Run("config error falls back to base provider", func(t *testing.T) {
		t.Setenv("GOOGLE_AUTH_TRUST_BOUNDARY_ENABLED", "true")
		got := wrapWithRAB(&DetectOptions{}, base, func() (regionalaccessboundary.ConfigProvider, error) {
			return nil, errors.New("bad audience")
		})
		if got != base {
			t.Errorf("wrapWithRAB() = %T, want the base token provider", got)
		}
	})
}
