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

package stream

import (
	"strings"
	"testing"
	"time"

	sppb "cloud.google.com/go/spanner/apiv1/spannerpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	proto3 "google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func testMetadata(cols ...string) *sppb.ResultSetMetadata {
	fields := make([]*sppb.StructType_Field, len(cols))
	for i, name := range cols {
		fields[i] = &sppb.StructType_Field{
			Name: name,
			Type: &sppb.Type{Code: sppb.TypeCode_STRING},
		}
	}
	return &sppb.ResultSetMetadata{
		RowType: &sppb.StructType{Fields: fields},
	}
}

func TestPartialResultSetDecoderMidRowSplitAndZeroCopy(t *testing.T) {
	t.Parallel()

	var dec PartialResultSetDecoder
	readTS := time.Date(2026, 4, 5, 6, 7, 8, 900, time.UTC)
	md := testMetadata("c0", "c1")
	md.Transaction = &sppb.Transaction{
		Id:            []byte("tx-1"),
		ReadTimestamp: timestamppb.New(readTS),
	}

	// Chunk 1: 1 complete row + 1 trailing partial column.
	c1 := &sppb.PartialResultSet{
		Metadata: md,
		Values: []*proto3.Value{
			proto3.NewStringValue("r0c0"),
			proto3.NewStringValue("r0c1"),
			proto3.NewStringValue("r1c0"),
		},
	}
	rows, _, err := dec.Add(c1)
	if err != nil {
		t.Fatalf("Add(c1) unexpected error: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("Add(c1) row count mismatch\nGot:  %d\nWant: 1", len(rows))
	}
	if &rows[0][0] != &c1.Values[0] {
		t.Fatalf("Add(c1) expected complete row to alias chunk Values without copying")
	}
	if dec.Done() {
		t.Fatalf("Done() after partial row\nGot:  true\nWant: false")
	}
	if got := dec.Timestamp(); !got.Equal(readTS) {
		t.Fatalf("Timestamp() mismatch\nGot:  %v\nWant: %v", got, readTS)
	}

	// Chunk 2: completes row 1 (c1), plus 2 complete rows directly in c2.
	c2 := &sppb.PartialResultSet{
		Values: []*proto3.Value{
			proto3.NewStringValue("r1c1"),
			proto3.NewStringValue("r2c0"),
			proto3.NewStringValue("r2c1"),
			proto3.NewStringValue("r3c0"),
			proto3.NewStringValue("r3c1"),
		},
	}
	rows, _, err = dec.AppendRows(rows, c2)
	if err != nil {
		t.Fatalf("AppendRows(c2) unexpected error: %v", err)
	}
	if len(rows) != 4 {
		t.Fatalf("total row count mismatch\nGot:  %d\nWant: 4", len(rows))
	}
	if !dec.Done() {
		t.Fatalf("Done() after completing all rows\nGot:  false\nWant: true")
	}
	if &rows[2][0] != &c2.Values[1] || &rows[3][0] != &c2.Values[3] {
		t.Fatalf("AppendRows(c2) expected non-boundary complete rows to alias chunk Values")
	}

	want := [][2]string{
		{"r0c0", "r0c1"},
		{"r1c0", "r1c1"},
		{"r2c0", "r2c1"},
		{"r3c0", "r3c1"},
	}
	for i, w := range want {
		if got0, got1 := rows[i][0].GetStringValue(), rows[i][1].GetStringValue(); got0 != w[0] || got1 != w[1] {
			t.Fatalf("row[%d] mismatch\nGot:  [%q, %q]\nWant: [%q, %q]", i, got0, got1, w[0], w[1])
		}
	}
}

func TestPartialResultSetDecoderMultiChunkValue(t *testing.T) {
	t.Parallel()

	var dec PartialResultSetDecoder
	chunks := []*sppb.PartialResultSet{
		{
			Metadata:     testMetadata("c0", "c1"),
			Values:       []*proto3.Value{proto3.NewStringValue("k1"), proto3.NewStringValue("hel")},
			ChunkedValue: true,
		},
		{
			Values:       []*proto3.Value{proto3.NewStringValue("lo ")},
			ChunkedValue: true,
		},
		{
			Values: []*proto3.Value{proto3.NewStringValue("world")},
		},
	}

	var rows [][]*proto3.Value
	for i, c := range chunks {
		var err error
		rows, _, err = dec.AppendRows(rows, c)
		if err != nil {
			t.Fatalf("AppendRows(chunk %d) unexpected error: %v", i, err)
		}
	}
	if !dec.Done() {
		t.Fatalf("Done() mismatch\nGot:  false\nWant: true")
	}
	if len(rows) != 1 {
		t.Fatalf("row count mismatch\nGot:  %d\nWant: 1", len(rows))
	}
	if got := rows[0][1].GetStringValue(); got != "hello world" {
		t.Fatalf("merged string mismatch\nGot:  %q\nWant: %q", got, "hello world")
	}
}

func TestPartialResultSetDecoderErrors(t *testing.T) {
	t.Parallel()

	t.Run("missing row type", func(t *testing.T) {
		t.Parallel()

		var dec PartialResultSetDecoder
		_, _, err := dec.Add(&sppb.PartialResultSet{Values: []*proto3.Value{proto3.NewStringValue("x")}})
		if status.Code(err) != codes.Internal {
			t.Fatalf("error code mismatch\nGot:  %v\nWant: %v", status.Code(err), codes.Internal)
		}
	})

	t.Run("chunked empty row", func(t *testing.T) {
		t.Parallel()

		dec := PartialResultSetDecoder{
			fields:  testMetadata("c0").RowType.Fields,
			chunked: true,
		}
		_, _, err := dec.Add(&sppb.PartialResultSet{Values: []*proto3.Value{proto3.NewStringValue("x")}})
		if err != ErrChunkedEmptyRow {
			t.Fatalf("error mismatch\nGot:  %v\nWant: %v", err, ErrChunkedEmptyRow)
		}
	})
}

func TestMergeValues(t *testing.T) {
	t.Parallel()

	listVal := func(vals ...*proto3.Value) *proto3.Value {
		return &proto3.Value{Kind: &proto3.Value_ListValue{ListValue: &proto3.ListValue{Values: vals}}}
	}

	t.Run("merges strings inside lists and keeps distinct boundary kinds separate", func(t *testing.T) {
		t.Parallel()

		a := listVal(proto3.NewStringValue("ab"))
		b := listVal(proto3.NewStringValue("cd"), proto3.NewNullValue())
		merged, err := MergeValues(a, b)
		if err != nil {
			t.Fatalf("MergeValues() unexpected error: %v", err)
		}
		got := merged.GetListValue().GetValues()
		if len(got) != 2 || got[0].GetStringValue() != "abcd" {
			t.Fatalf("merged list mismatch\nGot:  %v\nWant: [\"abcd\", null]", got)
		}

		// Distinct boundary kinds (string followed by list) concatenate without error.
		mixed, err := MergeValues(listVal(proto3.NewStringValue("s")), listVal(listVal(proto3.NewStringValue("nested"))))
		if err != nil {
			t.Fatalf("MergeValues(mixed boundary) unexpected error: %v", err)
		}
		if gotLen := len(mixed.GetListValue().GetValues()); gotLen != 2 {
			t.Fatalf("mixed list length mismatch\nGot:  %d\nWant: 2", gotLen)
		}

		// Empty-list boundaries and nested recursive list merges.
		if got, err := MergeValues(listVal(), listVal(proto3.NewStringValue("x"))); err != nil || len(got.GetListValue().GetValues()) != 1 {
			t.Fatalf("MergeValues(empty, non-empty) mismatch\nGot:  (%v, %v)\nWant: 1 element, nil err", got, err)
		}
		if got, err := MergeValues(listVal(proto3.NewStringValue("x")), listVal()); err != nil || len(got.GetListValue().GetValues()) != 1 {
			t.Fatalf("MergeValues(non-empty, empty) mismatch\nGot:  (%v, %v)\nWant: 1 element, nil err", got, err)
		}
		nested, err := MergeValues(listVal(listVal(proto3.NewStringValue("hi"))), listVal(listVal(proto3.NewStringValue("!"))))
		if err != nil {
			t.Fatalf("MergeValues(nested list) unexpected error: %v", err)
		}
		if got := nested.GetListValue().GetValues()[0].GetListValue().GetValues()[0].GetStringValue(); got != "hi!" {
			t.Fatalf("nested merged value mismatch\nGot:  %q\nWant: %q", got, "hi!")
		}
	})

	errCases := []struct {
		name       string
		a, b       *proto3.Value
		wantSubstr string
	}{
		{name: "nil a", a: nil, b: proto3.NewStringValue("x"), wantSubstr: "unsupported type merge"},
		{name: "nil b", a: proto3.NewStringValue("x"), b: nil, wantSubstr: "incompatible type"},
		{name: "unsupported a with nil b", a: proto3.NewNumberValue(1), b: nil, wantSubstr: "unsupported type merge"},
		{name: "typed nil string a", a: &proto3.Value{Kind: (*proto3.Value_StringValue)(nil)}, b: proto3.NewStringValue("x"), wantSubstr: "unsupported type merge"},
		{name: "typed nil string b", a: proto3.NewStringValue("x"), b: &proto3.Value{Kind: (*proto3.Value_StringValue)(nil)}, wantSubstr: "unsupported type merge"},
		{name: "typed nil list a", a: &proto3.Value{Kind: (*proto3.Value_ListValue)(nil)}, b: listVal(), wantSubstr: "unsupported type merge"},
		{name: "typed nil list b", a: listVal(), b: &proto3.Value{Kind: (*proto3.Value_ListValue)(nil)}, wantSubstr: "unsupported type merge"},
		{name: "list followed by string", a: listVal(), b: proto3.NewStringValue("x"), wantSubstr: "incompatible type"},
		{name: "incompatible kinds", a: proto3.NewStringValue("x"), b: proto3.NewNullValue(), wantSubstr: "incompatible type"},
		{name: "unsupported scalar", a: proto3.NewNumberValue(1), b: proto3.NewNumberValue(2), wantSubstr: "unsupported type merge"},
	}
	for _, tc := range errCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, err := MergeValues(tc.a, tc.b)
			if status.Code(err) != codes.FailedPrecondition {
				t.Fatalf("MergeValues() error code mismatch\nGot:  %v\nWant: %v", status.Code(err), codes.FailedPrecondition)
			}
			if !strings.Contains(err.Error(), tc.wantSubstr) {
				t.Fatalf("MergeValues() error message mismatch\nGot:  %q\nWant substring: %q", err.Error(), tc.wantSubstr)
			}
		})
	}
}
