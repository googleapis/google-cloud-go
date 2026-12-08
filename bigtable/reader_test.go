/*
Copyright 2016 Google LLC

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

package bigtable

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	btspb "cloud.google.com/go/bigtable/apiv2/bigtablepb"
	"cloud.google.com/go/internal/testutil"
	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// Indicates that a field in the proto should be omitted, rather than included
// as a wrapped empty string.
const nilStr = "<>"

func TestSingleCell(t *testing.T) {
	cr := newChunkReader()

	// All in one cell
	row, err := cr.Process(cc("rk", "fm", "col", 1, "value", 0, true, []string{}))
	if err != nil {
		t.Fatalf("Processing chunk: %v", err)
	}
	if row == nil {
		t.Fatalf("Missing row")
	}
	if len(row["fm"]) != 1 {
		t.Fatalf("Family name length mismatch %d, %d", 1, len(row["fm"]))
	}
	want := []ReadItem{ri("rk", "fm", "col", 1, "value", []string{})}
	if !testutil.Equal(row["fm"], want) {
		t.Fatalf("Incorrect ReadItem: got: %v\nwant: %v\n", row["fm"], want)
	}
	if err := cr.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestMultipleCells(t *testing.T) {
	cr := newChunkReader()

	mustProcess(t, cr, cc("rs", "fm1", "col1", 0, "val1", 0, false, []string{}))
	mustProcess(t, cr, cc("rs", "fm1", "col1", 1, "val2", 0, false, []string{}))
	mustProcess(t, cr, cc("rs", "fm1", "col2", 0, "val3", 0, false, []string{}))
	mustProcess(t, cr, cc("rs", "fm2", "col1", 0, "val4", 0, false, []string{}))
	row, err := cr.Process(cc("rs", "fm2", "col2", 1, "extralongval5", 0, true, []string{}))
	if err != nil {
		t.Fatalf("Processing chunk: %v", err)
	}
	if row == nil {
		t.Fatalf("Missing row")
	}

	want := []ReadItem{
		ri("rs", "fm1", "col1", 0, "val1", []string{}),
		ri("rs", "fm1", "col1", 1, "val2", []string{}),
		ri("rs", "fm1", "col2", 0, "val3", []string{}),
	}
	if !testutil.Equal(row["fm1"], want) {
		t.Fatalf("Incorrect ReadItem: got: %v\nwant: %v\n", row["fm1"], want)
	}
	want = []ReadItem{
		ri("rs", "fm2", "col1", 0, "val4", []string{}),
		ri("rs", "fm2", "col2", 1, "extralongval5", []string{}),
	}
	if !testutil.Equal(row["fm2"], want) {
		t.Fatalf("Incorrect ReadItem: got: %v\nwant: %v\n", row["fm2"], want)
	}
	if err := cr.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestSplitCells(t *testing.T) {
	cr := newChunkReader()

	mustProcess(t, cr, cc("rs", "fm1", "col1", 0, "hello ", 11, false, []string{}))
	mustProcess(t, cr, ccData("world", 0, false))
	row, err := cr.Process(cc("rs", "fm1", "col2", 0, "val2", 0, true, []string{}))
	if err != nil {
		t.Fatalf("Processing chunk: %v", err)
	}
	if row == nil {
		t.Fatalf("Missing row")
	}

	want := []ReadItem{
		ri("rs", "fm1", "col1", 0, "hello world", []string{}),
		ri("rs", "fm1", "col2", 0, "val2", []string{}),
	}
	if !testutil.Equal(row["fm1"], want) {
		t.Fatalf("Incorrect ReadItem: got: %v\nwant: %v\n", row["fm1"], want)
	}
	if err := cr.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestMultipleRows(t *testing.T) {
	cr := newChunkReader()

	row, err := cr.Process(cc("rs1", "fm1", "col1", 1, "val1", 0, true, []string{}))
	if err != nil {
		t.Fatalf("Processing chunk: %v", err)
	}
	want := []ReadItem{ri("rs1", "fm1", "col1", 1, "val1", []string{})}
	if !testutil.Equal(row["fm1"], want) {
		t.Fatalf("Incorrect ReadItem: got: %v\nwant: %v\n", row["fm1"], want)
	}

	row, err = cr.Process(cc("rs2", "fm2", "col2", 2, "val2", 0, true, []string{}))
	if err != nil {
		t.Fatalf("Processing chunk: %v", err)
	}
	want = []ReadItem{ri("rs2", "fm2", "col2", 2, "val2", []string{})}
	if !testutil.Equal(row["fm2"], want) {
		t.Fatalf("Incorrect ReadItem: got: %v\nwant: %v\n", row["fm2"], want)
	}

	if err := cr.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestBlankQualifier(t *testing.T) {
	cr := newChunkReader()

	row, err := cr.Process(cc("rs1", "fm1", "", 1, "val1", 0, true, []string{}))
	if err != nil {
		t.Fatalf("Processing chunk: %v", err)
	}
	want := []ReadItem{ri("rs1", "fm1", "", 1, "val1", []string{})}
	if !testutil.Equal(row["fm1"], want) {
		t.Fatalf("Incorrect ReadItem: got: %v\nwant: %v\n", row["fm1"], want)
	}

	row, err = cr.Process(cc("rs2", "fm2", "col2", 2, "val2", 0, true, []string{}))
	if err != nil {
		t.Fatalf("Processing chunk: %v", err)
	}
	want = []ReadItem{ri("rs2", "fm2", "col2", 2, "val2", []string{})}
	if !testutil.Equal(row["fm2"], want) {
		t.Fatalf("Incorrect ReadItem: got: %v\nwant: %v\n", row["fm2"], want)
	}

	if err := cr.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestLabels(t *testing.T) {
	cr := newChunkReader()

	mustProcess(t, cr, cc("rs1", "fm1", "col1", 0, "hello ", 11, false, []string{"test-label"}))
	row := mustProcess(t, cr, ccData("world", 0, true))
	want := []ReadItem{
		ri("rs1", "fm1", "col1", 0, "hello world", []string{"test-label"}),
	}
	if !testutil.Equal(row["fm1"], want) {
		t.Fatalf("Incorrect ReadItem: got: %v\nwant: %v\n", row["fm1"], want)
	}

	row, err := cr.Process(cc("rs2", "fm1", "", 1, "val1", 0, true, []string{"test-label2"}))
	if err != nil {
		t.Fatalf("Processing chunk: %v", err)
	}
	want = []ReadItem{ri("rs2", "fm1", "", 1, "val1", []string{"test-label2"})}
	if !testutil.Equal(row["fm1"], want) {
		t.Fatalf("Incorrect ReadItem: got: %v\nwant: %v\n", row["fm1"], want)
	}

	if err := cr.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestReset(t *testing.T) {
	cr := newChunkReader()
	mustProcess(t, cr, cc("rs", "fm1", "col1", 0, "val1", 0, false, []string{}))
	mustProcess(t, cr, cc("rs", "fm1", "col1", 1, "val2", 0, false, []string{}))
	mustProcess(t, cr, cc("rs", "fm1", "col2", 0, "val3", 0, false, []string{}))
	mustProcess(t, cr, ccReset())
	row := mustProcess(t, cr, cc("rs1", "fm1", "col1", 1, "val1", 0, true, []string{}))
	want := []ReadItem{ri("rs1", "fm1", "col1", 1, "val1", []string{})}
	if !testutil.Equal(row["fm1"], want) {
		t.Fatalf("Reset: got: %v\nwant: %v\n", row["fm1"], want)
	}
	if err := cr.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestNewFamEmptyQualifier(t *testing.T) {
	cr := newChunkReader()

	mustProcess(t, cr, cc("rs", "fm1", "col1", 0, "val1", 0, false, []string{}))
	_, err := cr.Process(cc(nilStr, "fm2", nilStr, 0, "val2", 0, true, []string{}))
	if err == nil {
		t.Fatalf("Expected error on second chunk with no qualifier set")
	}
}

func TestProcessLastScannedRowKey_OrderValidation(t *testing.T) {
	tests := []struct {
		name           string
		reversed       bool
		initialRow     string
		scannedKey     []byte
		subsequentRow  string
		wantScannedErr bool
		wantChunkErr   bool
		wantLastKey    string
	}{
		{
			name:          "forward_advances_watermark_and_allows_greater_row",
			initialRow:    "b",
			scannedKey:    []byte("m"),
			subsequentRow: "n",
			wantLastKey:   "n",
		},
		{
			name:          "forward_advances_watermark_and_rejects_stale_row",
			initialRow:    "b",
			scannedKey:    []byte("m"),
			subsequentRow: "f",
			wantChunkErr:  true,
			wantLastKey:   "m",
		},
		{
			name:           "forward_rejects_equal_scanned_key",
			initialRow:     "m",
			scannedKey:     []byte("m"),
			wantScannedErr: true,
			wantLastKey:    "m",
		},
		{
			name:           "forward_rejects_smaller_scanned_key",
			initialRow:     "m",
			scannedKey:     []byte("d"),
			wantScannedErr: true,
			wantLastKey:    "m",
		},
		{
			name:          "forward_ignores_empty_byte_slice",
			initialRow:    "m",
			scannedKey:    []byte{},
			subsequentRow: "n",
			wantLastKey:   "n",
		},
		{
			name:          "reverse_advances_watermark_and_allows_smaller_row",
			reversed:      true,
			initialRow:    "m",
			scannedKey:    []byte("f"),
			subsequentRow: "d",
			wantLastKey:   "d",
		},
		{
			name:          "reverse_advances_watermark_and_rejects_stale_row",
			reversed:      true,
			initialRow:    "m",
			scannedKey:    []byte("f"),
			subsequentRow: "h",
			wantChunkErr:  true,
			wantLastKey:   "f",
		},
		{
			name:           "reverse_rejects_greater_scanned_key",
			reversed:       true,
			initialRow:     "f",
			scannedKey:     []byte("m"),
			wantScannedErr: true,
			wantLastKey:    "f",
		},
		{
			name:          "reverse_ignores_empty_byte_slice",
			reversed:      true,
			initialRow:    "m",
			scannedKey:    []byte{},
			subsequentRow: "f",
			wantLastKey:   "f",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cr := newChunkReader()
			if tc.reversed {
				cr = newReverseChunkReader()
			}
			if tc.initialRow != "" {
				mustProcess(t, cr, cc(tc.initialRow, "fm", "col", 1, "val", 0, true, nil))
			}

			err := cr.ProcessLastScannedRowKey(tc.scannedKey)
			if (err != nil) != tc.wantScannedErr {
				t.Fatalf("ProcessLastScannedRowKey(%q) error = %v, wantErr %v", tc.scannedKey, err, tc.wantScannedErr)
			}

			if tc.subsequentRow != "" {
				_, chunkErr := cr.Process(cc(tc.subsequentRow, "fm", "col", 1, "val", 0, true, nil))
				if (chunkErr != nil) != tc.wantChunkErr {
					t.Errorf("Process(%q) error = %v, wantErr %v", tc.subsequentRow, chunkErr, tc.wantChunkErr)
				}
			}

			if cr.lastKey != tc.wantLastKey {
				t.Errorf("chunkReader.lastKey = %q, want %q", cr.lastKey, tc.wantLastKey)
			}
		})
	}
}

func TestProcessLastScannedRowKey_MidRowRejected(t *testing.T) {
	tests := []struct {
		name      string
		valueSize int32
	}{
		{name: "row_in_progress", valueSize: 0},
		{name: "cell_in_progress", valueSize: 10},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cr := newChunkReader()
			mustProcess(t, cr, cc("a", "fm", "col", 1, "val", tc.valueSize, false, nil))

			if err := cr.ProcessLastScannedRowKey([]byte("b")); err == nil {
				t.Errorf("ProcessLastScannedRowKey(%q) in state %d = nil, want non-nil error", "b", cr.state)
			}
		})
	}
}

func mustProcess(t *testing.T, cr *chunkReader, cc *btspb.ReadRowsResponse_CellChunk) Row {
	row, err := cr.Process(cc)
	if err != nil {
		t.Fatal(err)
	}
	return row
}

// The read rows acceptance test reads a json file specifying a number of tests,
// each consisting of one or more cell chunk text protos and one or more resulting
// cells or errors.
type AcceptanceTest struct {
	Tests []TestCase `json:"tests"`
}

type TestCase struct {
	Name    string       `json:"name"`
	Chunks  []string     `json:"chunks"`
	Results []TestResult `json:"results"`
}

type TestResult struct {
	RK    string `json:"rk"`
	FM    string `json:"fm"`
	Qual  string `json:"qual"`
	TS    int64  `json:"ts"`
	Value string `json:"value"`
	Error bool   `json:"error"` // If true, expect an error. Ignore any other field.
}

func TestAcceptance(t *testing.T) {
	testJSON, err := os.ReadFile("./testdata/read-rows-acceptance-test.json")
	if err != nil {
		t.Fatalf("could not open acceptance test file %v", err)
	}

	var accTest AcceptanceTest
	err = json.Unmarshal(testJSON, &accTest)
	if err != nil {
		t.Fatalf("could not parse acceptance test file: %v", err)
	}

	for _, test := range accTest.Tests {
		runTestCase(t, test)
	}
}

func runTestCase(t *testing.T, test TestCase) {
	// Increment an index into the result array as we get results
	cr := newChunkReader()
	var results []TestResult
	var seenErr bool
	for _, chunkText := range test.Chunks {
		// Parse and pass each cell chunk to the ChunkReader
		cc := &btspb.ReadRowsResponse_CellChunk{}
		err := prototext.Unmarshal([]byte(chunkText), cc)
		if err != nil {
			t.Errorf("[%s] failed to unmarshal text proto: %s\n%s", test.Name, chunkText, err)
			return
		}
		row, err := cr.Process(cc)
		if err != nil {
			results = append(results, TestResult{Error: true})
			seenErr = true
			break
		} else {
			// Turn the Row into TestResults
			for fm, ris := range row {
				for _, ri := range ris {
					tr := TestResult{
						RK:    ri.Row,
						FM:    fm,
						Qual:  strings.Split(ri.Column, ":")[1],
						TS:    int64(ri.Timestamp),
						Value: string(ri.Value),
					}
					results = append(results, tr)
				}
			}
		}
	}

	// Only Close if we don't have an error yet, otherwise Close: is expected.
	if !seenErr {
		err := cr.Close()
		if err != nil {
			results = append(results, TestResult{Error: true})
		}
	}

	got := toSet(results)
	want := toSet(test.Results)
	if !testutil.Equal(got, want) {
		t.Fatalf("[%s]: got: %v\nwant: %v\n", test.Name, got, want)
	}
}

func toSet(res []TestResult) map[TestResult]bool {
	set := make(map[TestResult]bool)
	for _, tr := range res {
		set[tr] = true
	}
	return set
}

// ri returns a ReadItem for the given components
func ri(rk string, fm string, qual string, ts int64, val string, labels []string) ReadItem {
	return ReadItem{Row: rk, Column: fmt.Sprintf("%s:%s", fm, qual), Value: []byte(val), Timestamp: Timestamp(ts), Labels: labels}
}

// cc returns a CellChunk proto
func cc(rk string, fm string, qual string, ts int64, val string, size int32, commit bool, labels []string) *btspb.ReadRowsResponse_CellChunk {
	// The components of the cell key are wrapped and can be null or empty
	var rkWrapper []byte
	if rk == nilStr {
		rkWrapper = nil
	} else {
		rkWrapper = []byte(rk)
	}

	var fmWrapper *wrapperspb.StringValue
	if fm != nilStr {
		fmWrapper = &wrapperspb.StringValue{Value: fm}
	} else {
		fmWrapper = nil
	}

	var qualWrapper *wrapperspb.BytesValue
	if qual != nilStr {
		qualWrapper = &wrapperspb.BytesValue{Value: []byte(qual)}
	} else {
		qualWrapper = nil
	}

	return &btspb.ReadRowsResponse_CellChunk{
		RowKey:          rkWrapper,
		FamilyName:      fmWrapper,
		Qualifier:       qualWrapper,
		TimestampMicros: ts,
		Value:           []byte(val),
		ValueSize:       size,
		RowStatus:       &btspb.ReadRowsResponse_CellChunk_CommitRow{CommitRow: commit},
		Labels:          labels,
	}
}

// ccData returns a CellChunk with only a value and size
func ccData(val string, size int32, commit bool) *btspb.ReadRowsResponse_CellChunk {
	return cc(nilStr, nilStr, nilStr, 0, val, size, commit, []string{})
}

// ccReset returns a CellChunk with RestRow set to true
func ccReset() *btspb.ReadRowsResponse_CellChunk {
	return &btspb.ReadRowsResponse_CellChunk{
		RowStatus: &btspb.ReadRowsResponse_CellChunk_ResetRow{ResetRow: true}}
}

func TestMakeFullReadStats_NilSubMessagesSafe(t *testing.T) {
	tests := []struct {
		name  string
		input *btspb.RequestStats
		want  FullReadStats
	}{
		{
			name:  "nil_request_stats",
			input: nil,
		},
		{
			name:  "empty_request_stats",
			input: &btspb.RequestStats{},
		},
		{
			name: "nil_iteration_and_latency_stats",
			input: &btspb.RequestStats{
				StatsView: &btspb.RequestStats_FullReadStatsView{
					FullReadStatsView: &btspb.FullReadStatsView{},
				},
			},
		},
		{
			name: "nil_frontend_server_latency",
			input: &btspb.RequestStats{
				StatsView: &btspb.RequestStats_FullReadStatsView{
					FullReadStatsView: &btspb.FullReadStatsView{
						ReadIterationStats: &btspb.ReadIterationStats{
							RowsReturnedCount: 3,
							RowsSeenCount:     5,
						},
						RequestLatencyStats: &btspb.RequestLatencyStats{},
					},
				},
			},
			want: FullReadStats{
				ReadIterationStats: ReadIterationStats{
					RowsReturnedCount: 3,
					RowsSeenCount:     5,
				},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := makeFullReadStats(tc.input)
			if !testutil.Equal(got, tc.want) {
				t.Errorf("makeFullReadStats(%s) = %+v, want %+v", tc.name, got, tc.want)
			}
		})
	}
}

func TestValidateNewRow_MalformedFirstChunkAndEmptyKey(t *testing.T) {
	tests := []struct {
		name          string
		reversed      bool
		initialRow    string
		chunk         *btspb.ReadRowsResponse_CellChunk
		wantErrSubstr string
	}{
		{
			name:          "commit_with_positive_value_size",
			chunk:         cc("rk", "fm", "col", 1, "part1", 10, true, nil),
			wantErrSubstr: "commit row found in between chunks in a cell",
		},
		{
			name: "missing_keys_with_commit_and_positive_value_size",
			chunk: &btspb.ReadRowsResponse_CellChunk{
				ValueSize: 10,
				RowStatus: &btspb.ReadRowsResponse_CellChunk_CommitRow{CommitRow: true},
			},
			wantErrSubstr: "missing key field for new row",
		},
		{
			name:          "negative_value_size",
			chunk:         cc("rk", "fm", "col", 1, "val", -1, true, nil),
			wantErrSubstr: "negative value_size",
		},
		{
			name:          "non_nil_empty_row_key_forward_first_row",
			chunk:         cc("", "fm", "col", 1, "val", 0, true, nil),
			wantErrSubstr: "missing key field for new row",
		},
		{
			name:          "non_nil_empty_row_key_reverse_first_row",
			reversed:      true,
			chunk:         cc("", "fm", "col", 1, "val", 0, true, nil),
			wantErrSubstr: "missing key field for new row",
		},
		{
			name:          "non_nil_empty_row_key_forward_second_row",
			initialRow:    "a",
			chunk:         cc("", "fm", "col", 1, "val", 0, true, nil),
			wantErrSubstr: "missing key field for new row",
		},
		{
			name:          "non_nil_empty_row_key_reverse_second_row",
			reversed:      true,
			initialRow:    "m",
			chunk:         cc("", "fm", "col", 1, "val", 0, true, nil),
			wantErrSubstr: "missing key field for new row",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cr := newChunkReader()
			if tc.reversed {
				cr = newReverseChunkReader()
			}
			if tc.initialRow != "" {
				mustProcess(t, cr, cc(tc.initialRow, "fm", "col", 1, "val", 0, true, nil))
			}
			row, err := cr.Process(tc.chunk)
			if err == nil {
				t.Fatalf("Process(%s) = (%v, nil), want error containing %q", tc.name, row, tc.wantErrSubstr)
			}
			if !strings.Contains(err.Error(), tc.wantErrSubstr) {
				t.Errorf("Process(%s) error = %q, want substring %q", tc.name, err.Error(), tc.wantErrSubstr)
			}
			if cr.lastKey != tc.initialRow {
				t.Errorf("chunkReader.lastKey = %q, want %q", cr.lastKey, tc.initialRow)
			}
		})
	}
}

func TestChunkReader_EmptyNonNilSlicesAndNegativeValueSize(t *testing.T) {
	t.Run("row_in_progress_empty_non_nil_row_key", func(t *testing.T) {
		cr := newChunkReader()
		mustProcess(t, cr, cc("rk", "fm", "col1", 1, "v1", 0, false, nil))
		row := mustProcess(t, cr, cc("", nilStr, "col2", 2, "v2", 0, true, nil))
		want := []ReadItem{
			ri("rk", "fm", "col1", 1, "v1", nil),
			ri("rk", "fm", "col2", 2, "v2", nil),
		}
		if !testutil.Equal(row["fm"], want) {
			t.Fatalf("row[fm] = %v, want %v", row["fm"], want)
		}
		if err := cr.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})

	t.Run("cell_in_progress_empty_non_nil_row_key", func(t *testing.T) {
		cr := newChunkReader()
		mustProcess(t, cr, cc("rk", "fm", "col1", 1, "hello ", 11, false, nil))
		row := mustProcess(t, cr, cc("", nilStr, nilStr, 0, "world", 0, true, nil))
		want := []ReadItem{
			ri("rk", "fm", "col1", 1, "hello world", nil),
		}
		if !testutil.Equal(row["fm"], want) {
			t.Fatalf("row[fm] = %v, want %v", row["fm"], want)
		}
		if err := cr.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})

	t.Run("reset_row_with_empty_non_nil_slices", func(t *testing.T) {
		cr := newChunkReader()
		mustProcess(t, cr, cc("rk", "fm", "col1", 1, "v1", 0, false, nil))
		resetChunk := &btspb.ReadRowsResponse_CellChunk{
			RowKey:    []byte{},
			Value:     []byte{},
			Labels:    []string{},
			RowStatus: &btspb.ReadRowsResponse_CellChunk_ResetRow{ResetRow: true},
		}
		if row, err := cr.Process(resetChunk); err != nil || row != nil {
			t.Fatalf("Process(reset with empty slices) = (%v, %v), want (nil, nil)", row, err)
		}
		if err := cr.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})

	t.Run("negative_value_size_in_progress", func(t *testing.T) {
		cr := newChunkReader()
		mustProcess(t, cr, cc("rk", "fm", "col1", 1, "v1", 0, false, nil))
		_, err := cr.Process(cc(nilStr, nilStr, "col2", 2, "v2", -5, true, nil))
		if err == nil || !strings.Contains(err.Error(), "negative value_size") {
			t.Fatalf("Process(negative value_size) error = %v, want substring %q", err, "negative value_size")
		}
	})
}
