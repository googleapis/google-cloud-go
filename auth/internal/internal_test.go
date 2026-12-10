// Copyright 2024 Google LLC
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
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"cloud.google.com/go/compute/metadata"
)

func TestComputeUniverseDomainProvider(t *testing.T) {
	fatalErr := errors.New("fatal error")
	notDefinedError := metadata.NotDefinedError("universe/universe_domain")
	testCases := []struct {
		name    string
		getFunc func(context.Context, *metadata.Client) (string, error)
		want    string
		wantErr error
	}{
		{
			name: "test error",
			getFunc: func(context.Context, *metadata.Client) (string, error) {
				return "", fatalErr
			},
			want:    "",
			wantErr: fatalErr,
		},
		{
			name: "test error 404",
			getFunc: func(context.Context, *metadata.Client) (string, error) {
				return "", notDefinedError
			},
			want:    DefaultUniverseDomain,
			wantErr: nil,
		},
		{
			name: "test valid",
			getFunc: func(context.Context, *metadata.Client) (string, error) {
				return "example.com", nil
			},
			want:    "example.com",
			wantErr: nil,
		},
		{
			name: "test wrapped error 404",
			getFunc: func(context.Context, *metadata.Client) (string, error) {
				return "", fmt.Errorf("wrapped: %w", notDefinedError)
			},
			want:    DefaultUniverseDomain,
			wantErr: nil,
		},
		{
			name: "test valid with trailing newline",
			getFunc: func(context.Context, *metadata.Client) (string, error) {
				return "example.com\n", nil
			},
			want:    "example.com",
			wantErr: nil,
		},
		{
			name: "test empty defaults to GDU",
			getFunc: func(context.Context, *metadata.Client) (string, error) {
				return "", nil
			},
			want:    DefaultUniverseDomain,
			wantErr: nil,
		},
		{
			name: "test whitespace defaults to GDU",
			getFunc: func(context.Context, *metadata.Client) (string, error) {
				return "  \n", nil
			},
			want:    DefaultUniverseDomain,
			wantErr: nil,
		},
	}

	oldGet := httpGetMetadataUniverseDomain
	defer func() {
		httpGetMetadataUniverseDomain = oldGet
	}()
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			httpGetMetadataUniverseDomain = tc.getFunc
			c := ComputeUniverseDomainProvider{}
			got, err := c.GetProperty(context.Background())
			if err != tc.wantErr {
				t.Errorf("got error %v; want error %v", err, tc.wantErr)
			}
			if got != tc.want {
				t.Errorf("got %v; want %v", got, tc.want)
			}
		})
	}
}

func TestComputeUniverseDomainProvider_CachingAndRetry(t *testing.T) {
	oldGet := httpGetMetadataUniverseDomain
	t.Cleanup(func() {
		httpGetMetadataUniverseDomain = oldGet
	})

	transientErr := errors.New("transient mds error")
	calls := 0
	httpGetMetadataUniverseDomain = func(context.Context, *metadata.Client) (string, error) {
		calls++
		if calls == 1 {
			return "", transientErr
		}
		return "example.com\n", nil
	}

	c := &ComputeUniverseDomainProvider{}

	// First call fails and must not poison subsequent lookups.
	if got, err := c.GetProperty(context.Background()); !errors.Is(err, transientErr) || got != "" {
		t.Fatalf("first GetProperty() = (%q, %v), want (\"\", %v)", got, err, transientErr)
	}
	// Second call succeeds and caches the result.
	if got, err := c.GetProperty(context.Background()); err != nil || got != "example.com" {
		t.Fatalf("second GetProperty() = (%q, %v), want (%q, nil)", got, err, "example.com")
	}
	// Third call hits the cache without invoking MDS again.
	if got, err := c.GetProperty(context.Background()); err != nil || got != "example.com" {
		t.Fatalf("third GetProperty() = (%q, %v), want (%q, nil)", got, err, "example.com")
	}
	if calls != 2 {
		t.Errorf("httpGetMetadataUniverseDomain calls = %d, want 2", calls)
	}
}

type fakeClonableTransport struct {
	clone *http.Transport
}

func (t *fakeClonableTransport) Clone() *http.Transport {
	return t.clone
}

func (t *fakeClonableTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("not implemented")
}

type fakeTransport struct{}

func (t *fakeTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("not implemented")
}

func TestDefaultClient(t *testing.T) {
	transportBeforeTest := http.DefaultTransport
	defer func() { http.DefaultTransport = transportBeforeTest }()

	got := DefaultClient()
	if got.Transport == http.DefaultTransport {
		t.Errorf("DefaultClient() = %v, expected a clone of http.DefaultTransport", got)
	}
	if got.CheckRedirect == nil || got.CheckRedirect(nil, nil) != http.ErrUseLastResponse {
		t.Errorf("DefaultClient().CheckRedirect did not return http.ErrUseLastResponse")
	}

	cloneTransport := &http.Transport{}
	http.DefaultTransport = &fakeClonableTransport{clone: cloneTransport}
	got = DefaultClient()
	if got.Transport != cloneTransport {
		t.Errorf("DefaultClient() = %v, want %v", got, cloneTransport)
	}
	if got.CheckRedirect == nil || got.CheckRedirect(nil, nil) != http.ErrUseLastResponse {
		t.Errorf("DefaultClient().CheckRedirect did not return http.ErrUseLastResponse")
	}

	fakeTransport := &fakeTransport{}
	http.DefaultTransport = fakeTransport
	got = DefaultClient()
	if got.Transport != fakeTransport {
		t.Errorf("DefaultClient() = %v, want %v", got, fakeTransport)
	}
	if got.CheckRedirect == nil || got.CheckRedirect(nil, nil) != http.ErrUseLastResponse {
		t.Errorf("DefaultClient().CheckRedirect did not return http.ErrUseLastResponse")
	}
}

func TestDefaultClient_DisablesRedirects(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirected" {
			t.Error("client unexpectedly followed redirect")
			w.WriteHeader(http.StatusOK)
			return
		}
		http.Redirect(w, r, "/redirected", http.StatusFound)
	}))
	defer ts.Close()

	client := DefaultClient()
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

func TestNewRegionalAccessBoundaryData(t *testing.T) {
	tests := []struct {
		name             string
		locations        []string
		encodedLocations string
		wantLocations    []string
		wantEncoded      string
	}{
		{
			name:             "Standard data",
			locations:        []string{"us-central1", "europe-west1"},
			encodedLocations: "0xABC123",
			wantLocations:    []string{"us-central1", "europe-west1"},
			wantEncoded:      "0xABC123",
		},
		{
			name:             "Empty locations, with encoded locations",
			locations:        []string{},
			encodedLocations: "0xDEF456",
			wantLocations:    []string{},
			wantEncoded:      "0xDEF456",
		},
		{
			name:             "Nil locations, with encoded locations",
			locations:        nil,
			encodedLocations: "0xGHI789",
			wantLocations:    []string{}, // Expect empty slice, not nil
			wantEncoded:      "0xGHI789",
		},
		{
			name:             "Empty string encoded locations",
			locations:        []string{},
			encodedLocations: "",
			wantLocations:    []string{},
			wantEncoded:      "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data := NewRegionalAccessBoundaryData(tt.locations, tt.encodedLocations)

			if got := data.EncodedLocations; got != tt.wantEncoded {
				t.Errorf("NewRegionalAccessBoundaryData().EncodedLocations = %q, want %q", got, tt.wantEncoded)
			}

			gotLocations := data.Locations
			if !reflect.DeepEqual(gotLocations, tt.wantLocations) {
				t.Errorf("NewRegionalAccessBoundaryData().Locations = %v, want %v", gotLocations, tt.wantLocations)
			}
		})
	}
}

func TestRegionalAccessBoundaryHeader(t *testing.T) {
	tests := []struct {
		name        string
		tbd         RegionalAccessBoundaryData
		wantValue   string
		wantPresent bool
	}{
		{
			name:        "empty data",
			tbd:         RegionalAccessBoundaryData{},
			wantValue:   "",
			wantPresent: false,
		},
		{
			name:        "regular data",
			tbd:         *NewRegionalAccessBoundaryData(nil, "some-encoded-locations"),
			wantValue:   "some-encoded-locations",
			wantPresent: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotValue, gotPresent := tt.tbd.RegionalAccessBoundaryHeader()
			if gotValue != tt.wantValue {
				t.Errorf("RegionalAccessBoundaryHeader() gotValue = %v, want %v", gotValue, tt.wantValue)
			}
			if gotPresent != tt.wantPresent {
				t.Errorf("RegionalAccessBoundaryHeader() gotPresent = %v, want %v", gotPresent, tt.wantPresent)
			}
		})
	}
}
