//go:build !disable_grpc_modules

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

package storage

import (
	"reflect"
	"slices"
	"testing"

	"github.com/google/go-cmp/cmp"
	"google.golang.org/grpc/resolver"
)

// TestC2PResolverBuilderContract pins grpc-go's registered google-c2p builder
// method set so a dependency upgrade that adds optional interfaces (such as
// resolver.AuthorityOverrider) fails loudly in tests.
func TestC2PResolverBuilderContract(t *testing.T) {
	b := resolver.Get(directPathScheme)
	if b == nil {
		t.Fatalf("resolver.Get(%q) = nil, want registered google-c2p builder", directPathScheme)
	}
	if _, ok := b.(resolver.AuthorityOverrider); ok {
		t.Fatalf("resolver.Get(%q) implements resolver.AuthorityOverrider; interconnectMetricsResolver must preserve it", directPathScheme)
	}
	typ := reflect.TypeOf(b)
	var methods []string
	for i := range typ.NumMethod() {
		methods = append(methods, typ.Method(i).Name)
	}
	slices.Sort(methods)
	want := []string{"Build", "Scheme"}
	if diff := cmp.Diff(want, methods); diff != "" {
		t.Errorf("resolver.Get(%q) method set mismatch (-want +got):\n%s", directPathScheme, diff)
	}
}
