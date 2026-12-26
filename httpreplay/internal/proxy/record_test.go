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

package proxy

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"testing/synctest"
)

func TestCloseInSynctest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()
	filename := filepath.Join(t.TempDir(), "test.replay")

	for _, test := range []struct {
		name string
		open func(string, int) (*Proxy, error)
	}{
		{"ForRecording", ForRecording},
		{"ForReplaying", ForReplaying}, // replays the log recorded above
	} {
		t.Run(test.name, func(t *testing.T) {
			// synctest.Test only returns once all goroutines of the proxy have ended.
			synctest.Test(t, func(t *testing.T) {
				p, err := test.open(filename, 0)
				if err != nil {
					t.Fatal(err)
				}
				tr := p.Transport()
				res, err := (&http.Client{Transport: tr}).Get(srv.URL)
				if err != nil {
					t.Fatal(err)
				}
				res.Body.Close()
				tr.CloseIdleConnections()
				if err := p.Close(); err != nil {
					t.Fatal(err)
				}
			})
		})
	}
}
