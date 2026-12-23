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

package accelerator

import (
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	testProject  = "p"
	testInstance = "i"
)

// scopedTestChannel returns a Channel with only the scope the resource-name
// parsers depend on (no session.Client dialed).
func scopedTestChannel() *Channel {
	return &Channel{
		project:     testProject,
		instance:    testInstance,
		scopePrefix: scopePrefixFor(testProject, testInstance),
	}
}

func projectScopedTestChannel() *Channel {
	return &Channel{
		project:     testProject,
		scopePrefix: scopePrefixFor(testProject, ""),
	}
}

func TestParseTableName(t *testing.T) {
	cases := []struct {
		name     string
		in       string
		wantInst string
		wantLeaf string
		wantCode codes.Code
	}{
		{"in-scope", "projects/p/instances/i/tables/t", "i", "t", codes.OK},
		{"wrong-project", "projects/other/instances/i/tables/t", "", "", codes.InvalidArgument},
		{"wrong-instance", "projects/p/instances/other/tables/t", "", "", codes.InvalidArgument},
		{"not-a-table", "projects/p/instances/i/materializedViews/mv", "", "", codes.InvalidArgument},
		{"empty-leaf", "projects/p/instances/i/tables/", "", "", codes.InvalidArgument},
		{"extra-segment", "projects/p/instances/i/tables/t/authorizedViews/v", "", "", codes.InvalidArgument},
		{"bare-leaf", "t", "", "", codes.InvalidArgument},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotInst, got, err := scopedTestChannel().parseTableName(tc.in)
			if status.Code(err) != tc.wantCode {
				t.Fatalf("parseTableName(%q) code = %v; want %v (err=%v)", tc.in, status.Code(err), tc.wantCode, err)
			}
			if gotInst != tc.wantInst || got != tc.wantLeaf {
				t.Errorf("parseTableName(%q) = (%q, %q); want (%q, %q)", tc.in, gotInst, got, tc.wantInst, tc.wantLeaf)
			}
		})
	}
}

func TestParseTableName_ProjectScoped(t *testing.T) {
	cases := []struct {
		name     string
		in       string
		wantInst string
		wantLeaf string
		wantCode codes.Code
	}{
		{"instance-a", "projects/p/instances/inst-a/tables/t1", "inst-a", "t1", codes.OK},
		{"instance-b", "projects/p/instances/inst-b/tables/t2", "inst-b", "t2", codes.OK},
		{"wrong-project", "projects/other/instances/inst-a/tables/t1", "", "", codes.InvalidArgument},
		{"empty-instance", "projects/p/instances//tables/t1", "", "", codes.InvalidArgument},
		{"missing-tables-seg", "projects/p/instances/inst-a", "", "", codes.InvalidArgument},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotInst, got, err := projectScopedTestChannel().parseTableName(tc.in)
			if status.Code(err) != tc.wantCode {
				t.Fatalf("parseTableName(%q) code = %v; want %v (err=%v)", tc.in, status.Code(err), tc.wantCode, err)
			}
			if gotInst != tc.wantInst || got != tc.wantLeaf {
				t.Errorf("parseTableName(%q) = (%q, %q); want (%q, %q)", tc.in, gotInst, got, tc.wantInst, tc.wantLeaf)
			}
		})
	}
}

func TestParseAuthorizedViewName(t *testing.T) {
	cases := []struct {
		name      string
		in        string
		wantInst  string
		wantTable string
		wantView  string
		wantCode  codes.Code
	}{
		{"in-scope", "projects/p/instances/i/tables/t/authorizedViews/v", "i", "t", "v", codes.OK},
		{"wrong-project", "projects/other/instances/i/tables/t/authorizedViews/v", "", "", "", codes.InvalidArgument},
		{"missing-view", "projects/p/instances/i/tables/t", "", "", "", codes.InvalidArgument},
		{"empty-view", "projects/p/instances/i/tables/t/authorizedViews/", "", "", "", codes.InvalidArgument},
		{"empty-table", "projects/p/instances/i/tables//authorizedViews/v", "", "", "", codes.InvalidArgument},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotInst, gotT, gotV, err := scopedTestChannel().parseAuthorizedViewName(tc.in)
			if status.Code(err) != tc.wantCode {
				t.Fatalf("parseAuthorizedViewName(%q) code = %v; want %v (err=%v)", tc.in, status.Code(err), tc.wantCode, err)
			}
			if gotInst != tc.wantInst || gotT != tc.wantTable || gotV != tc.wantView {
				t.Errorf("parseAuthorizedViewName(%q) = (%q, %q, %q); want (%q, %q, %q)", tc.in, gotInst, gotT, gotV, tc.wantInst, tc.wantTable, tc.wantView)
			}
		})
	}
}

func TestParseMaterializedViewName(t *testing.T) {
	cases := []struct {
		name     string
		in       string
		wantInst string
		wantLeaf string
		wantCode codes.Code
	}{
		{"in-scope", "projects/p/instances/i/materializedViews/mv", "i", "mv", codes.OK},
		{"wrong-instance", "projects/p/instances/other/materializedViews/mv", "", "", codes.InvalidArgument},
		{"not-a-mat-view", "projects/p/instances/i/tables/t", "", "", codes.InvalidArgument},
		{"empty-leaf", "projects/p/instances/i/materializedViews/", "", "", codes.InvalidArgument},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotInst, got, err := scopedTestChannel().parseMaterializedViewName(tc.in)
			if status.Code(err) != tc.wantCode {
				t.Fatalf("parseMaterializedViewName(%q) code = %v; want %v (err=%v)", tc.in, status.Code(err), tc.wantCode, err)
			}
			if gotInst != tc.wantInst || got != tc.wantLeaf {
				t.Errorf("parseMaterializedViewName(%q) = (%q, %q); want (%q, %q)", tc.in, gotInst, got, tc.wantInst, tc.wantLeaf)
			}
		})
	}
}

// With no pinned project, any well-formed project is in scope.
func TestParseResourceNames_NoPinnedProject(t *testing.T) {
	ch := &Channel{scopePrefix: scopePrefixFor("", "")}
	cases := []struct {
		name     string
		in       string
		wantInst string
		wantLeaf string
		wantCode codes.Code
	}{
		{"project-1", "projects/p1/instances/i/tables/t", "i", "t", codes.OK},
		{"project-2", "projects/p2/instances/i/tables/t", "i", "t", codes.OK},
		{"empty-project", "projects//instances/i/tables/t", "", "", codes.InvalidArgument},
		{"multi-segment-project", "projects/a/b/instances/i/tables/t", "", "", codes.InvalidArgument},
		{"empty-instance", "projects/p1/instances//tables/t", "", "", codes.InvalidArgument},
		{"missing-leaf", "projects/p1/instances/i", "", "", codes.InvalidArgument},
		{"not-a-table", "projects/p1/instances/i/materializedViews/mv", "", "", codes.InvalidArgument},
		{"bare-leaf", "t", "", "", codes.InvalidArgument},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotInst, got, err := ch.parseTableName(tc.in)
			if status.Code(err) != tc.wantCode {
				t.Fatalf("parseTableName(%q) code = %v; want %v (err=%v)", tc.in, status.Code(err), tc.wantCode, err)
			}
			if gotInst != tc.wantInst || got != tc.wantLeaf {
				t.Errorf("parseTableName(%q) = (%q, %q); want (%q, %q)", tc.in, gotInst, got, tc.wantInst, tc.wantLeaf)
			}
		})
	}

	if inst, tbl, view, err := ch.parseAuthorizedViewName("projects/p2/instances/i/tables/t/authorizedViews/v"); err != nil || inst != "i" || tbl != "t" || view != "v" {
		t.Errorf("parseAuthorizedViewName = (%q, %q, %q, %v); want (i, t, v, nil)", inst, tbl, view, err)
	}
	if inst, view, err := ch.parseMaterializedViewName("projects/p2/instances/i/materializedViews/mv"); err != nil || inst != "i" || view != "mv" {
		t.Errorf("parseMaterializedViewName = (%q, %q, %v); want (i, mv, nil)", inst, view, err)
	}
}

func TestSplitResourceName(t *testing.T) {
	cases := []struct {
		in                           string
		wantProject, wantInst, wantR string
		wantOK                       bool
	}{
		{"projects/p/instances/i/tables/t", "p", "i", "tables/t", true},
		{"projects/p/instances/i/tables/t/authorizedViews/v", "p", "i", "tables/t/authorizedViews/v", true},
		{"projects/p/instances/i", "", "", "", false},
		{"projects//instances/i/tables/t", "", "", "", false},
		{"projects/a/b/instances/i/tables/t", "", "", "", false},
		{"instances/i/tables/t", "", "", "", false},
	}
	for _, tc := range cases {
		project, inst, rest, ok := splitResourceName(tc.in)
		if project != tc.wantProject || inst != tc.wantInst || rest != tc.wantR || ok != tc.wantOK {
			t.Errorf("splitResourceName(%q) = (%q, %q, %q, %v); want (%q, %q, %q, %v)",
				tc.in, project, inst, rest, ok, tc.wantProject, tc.wantInst, tc.wantR, tc.wantOK)
		}
	}
}
