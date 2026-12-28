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

package firestore

import (
	"context"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func testIntegrationPipelineWindow(t *testing.T) {
	skipIfEdition(t, "Pipeline queries", editionStandard)

	ctx := t.Context()
	client := integrationClient(t)
	coll := client.Collection(collectionIDs.New())
	t.Cleanup(func() {
		deleteCollection(context.Background(), coll)
	})

	baseTime := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	docs := []map[string]any{
		{"item": "apple", "category": "fruit", "price": 10, "sold_at": baseTime.Add(1 * time.Hour), "meta": map[string]any{"region": "west"}},
		{"item": "banana", "category": "fruit", "price": 10, "sold_at": baseTime.Add(2 * time.Hour), "meta": map[string]any{"region": "east"}},
		{"item": "cherry", "category": "fruit", "price": 25, "sold_at": baseTime.Add(26 * time.Hour), "meta": map[string]any{"region": "west"}},
		{"item": "carrot", "category": "veg", "price": 5, "sold_at": baseTime, "meta": map[string]any{"region": "east"}},
		{"item": "kale", "category": "veg", "price": 15, "sold_at": baseTime.Add(5 * time.Hour), "meta": map[string]any{"region": "west"}},
	}
	for _, d := range docs {
		id := d["item"].(string)
		if _, err := coll.Doc(id).Create(ctx, d); err != nil {
			t.Fatalf("Create(%q) failed: %v", id, err)
		}
	}

	tests := []struct {
		name     string
		pipeline *Pipeline
		want     []map[string]any
	}{
		{
			name: "global_window_preserves_fields",
			pipeline: client.Pipeline().Collection(coll.ID).
				AddWindowFields(WindowFields(
					CountAll().As("total_count"),
					Sum("price").As("total_price"),
				)).
				Sort(Orders(FieldOf("item").Ascending())),
			want: []map[string]any{
				{"item": "apple", "category": "fruit", "price": int64(10), "sold_at": baseTime.Add(1 * time.Hour), "meta": map[string]any{"region": "west"}, "total_count": int64(5), "total_price": int64(65)},
				{"item": "banana", "category": "fruit", "price": int64(10), "sold_at": baseTime.Add(2 * time.Hour), "meta": map[string]any{"region": "east"}, "total_count": int64(5), "total_price": int64(65)},
				{"item": "carrot", "category": "veg", "price": int64(5), "sold_at": baseTime, "meta": map[string]any{"region": "east"}, "total_count": int64(5), "total_price": int64(65)},
				{"item": "cherry", "category": "fruit", "price": int64(25), "sold_at": baseTime.Add(26 * time.Hour), "meta": map[string]any{"region": "west"}, "total_count": int64(5), "total_price": int64(65)},
				{"item": "kale", "category": "veg", "price": int64(15), "sold_at": baseTime.Add(5 * time.Hour), "meta": map[string]any{"region": "west"}, "total_count": int64(5), "total_price": int64(65)},
			},
		},
		{
			name: "partition_aggregates",
			pipeline: client.Pipeline().Collection(coll.ID).
				AddWindowFields(
					WindowFields(
						Sum("price").As("cat_sum"),
						Average("price").As("cat_avg"),
						CountAll().As("cat_count"),
					),
					WithAddWindowFieldsPartition("category"),
				).
				Sort(Orders(FieldOf("item").Ascending())).
				Select(Fields("item", "cat_sum", "cat_avg", "cat_count")),
			want: []map[string]any{
				{"item": "apple", "cat_sum": int64(45), "cat_avg": float64(15), "cat_count": int64(3)},
				{"item": "banana", "cat_sum": int64(45), "cat_avg": float64(15), "cat_count": int64(3)},
				{"item": "carrot", "cat_sum": int64(20), "cat_avg": float64(10), "cat_count": int64(2)},
				{"item": "cherry", "cat_sum": int64(45), "cat_avg": float64(15), "cat_count": int64(3)},
				{"item": "kale", "cat_sum": int64(20), "cat_avg": float64(10), "cat_count": int64(2)},
			},
		},
		{
			name: "partition_field_path_and_expression",
			pipeline: client.Pipeline().Collection(coll.ID).
				AddWindowFields(
					WindowFields(CountAll().As("group_count")),
					WithAddWindowFieldsPartition(FieldPath{"meta", "region"}, ToLower("category")),
				).
				Sort(Orders(FieldOf("item").Ascending())).
				Select(Fields("item", "group_count")),
			want: []map[string]any{
				{"item": "apple", "group_count": int64(2)},
				{"item": "banana", "group_count": int64(1)},
				{"item": "carrot", "group_count": int64(1)},
				{"item": "cherry", "group_count": int64(2)},
				{"item": "kale", "group_count": int64(1)},
			},
		},
		{
			name: "sorted_default_running_window_includes_ties",
			pipeline: client.Pipeline().Collection(coll.ID).
				AddWindowFields(
					WindowFields(Sum("price").As("running_sum")),
					WithAddWindowFieldsPartition("category"),
					WithAddWindowFieldsSort(FieldOf("price").Ascending()),
				).
				Sort(Orders(FieldOf("item").Ascending())).
				Select(Fields("item", "running_sum")),
			want: []map[string]any{
				{"item": "apple", "running_sum": int64(20)},
				{"item": "banana", "running_sum": int64(20)},
				{"item": "carrot", "running_sum": int64(5)},
				{"item": "cherry", "running_sum": int64(45)},
				{"item": "kale", "running_sum": int64(20)},
			},
		},
		{
			name: "rank_partitioned_with_ties",
			pipeline: client.Pipeline().Collection(coll.ID).
				AddWindowFields(
					WindowFields(Rank().As("price_rank")),
					WithAddWindowFieldsPartition("category"),
					WithAddWindowFieldsSort(FieldOf("price").Ascending()),
				).
				Sort(Orders(FieldOf("item").Ascending())).
				Select(Fields("item", "price_rank")),
			want: []map[string]any{
				{"item": "apple", "price_rank": int64(1)},
				{"item": "banana", "price_rank": int64(1)},
				{"item": "carrot", "price_rank": int64(1)},
				{"item": "cherry", "price_rank": int64(3)},
				{"item": "kale", "price_rank": int64(2)},
			},
		},
		{
			name: "rank_global_descending",
			pipeline: client.Pipeline().Collection(coll.ID).
				AddWindowFields(
					WindowFields(Rank().As("price_rank")),
					WithAddWindowFieldsSort(Descending(FieldOf("price"))),
				).
				Sort(Orders(FieldOf("item").Ascending())).
				Select(Fields("item", "price_rank")),
			want: []map[string]any{
				{"item": "apple", "price_rank": int64(3)},
				{"item": "banana", "price_rank": int64(3)},
				{"item": "carrot", "price_rank": int64(5)},
				{"item": "cherry", "price_rank": int64(1)},
				{"item": "kale", "price_rank": int64(2)},
			},
		},
		{
			name: "document_frame_numeric_offsets",
			pipeline: client.Pipeline().Collection(coll.ID).
				AddWindowFields(
					WindowFields(Sum("price").As("win_sum")),
					WithAddWindowFieldsSort(FieldOf("item").Ascending()),
					WithAddWindowFieldsFrame(DocumentWindowFrame{Preceding: 1, Following: 1}),
				).
				Sort(Orders(FieldOf("item").Ascending())).
				Select(Fields("item", "win_sum")),
			want: []map[string]any{
				{"item": "apple", "win_sum": int64(20)},
				{"item": "banana", "win_sum": int64(25)},
				{"item": "carrot", "win_sum": int64(40)},
				{"item": "cherry", "win_sum": int64(45)},
				{"item": "kale", "win_sum": int64(40)},
			},
		},
		{
			name: "document_frame_negative_offset",
			pipeline: client.Pipeline().Collection(coll.ID).
				AddWindowFields(
					WindowFields(
						CountAll().As("prev_count"),
						Sum("price").As("prev_sum"),
					),
					WithAddWindowFieldsSort(FieldOf("item").Ascending()),
					WithAddWindowFieldsFrame(DocumentWindowFrame{Preceding: 2, Following: -1}),
				).
				Sort(Orders(FieldOf("item").Ascending())).
				Select(Fields("item", "prev_count", "prev_sum")),
			want: []map[string]any{
				{"item": "apple", "prev_count": int64(0), "prev_sum": nil},
				{"item": "banana", "prev_count": int64(1), "prev_sum": int64(10)},
				{"item": "carrot", "prev_count": int64(2), "prev_sum": int64(20)},
				{"item": "cherry", "prev_count": int64(2), "prev_sum": int64(15)},
				{"item": "kale", "prev_count": int64(2), "prev_sum": int64(30)},
			},
		},
		{
			name: "document_frame_current_excludes_ties",
			pipeline: client.Pipeline().Collection(coll.ID).
				AddWindowFields(
					WindowFields(
						CountAll().As("win_count"),
						Sum("price").As("win_sum"),
					),
					WithAddWindowFieldsPartition("category"),
					WithAddWindowFieldsSort(FieldOf("price").Ascending()),
					WithAddWindowFieldsFrame(DocumentWindowFrame{
						Preceding: WindowBoundCurrent,
						Following: WindowBoundCurrent,
					}),
				).
				Sort(Orders(FieldOf("item").Ascending())).
				Select(Fields("item", "win_count", "win_sum")),
			want: []map[string]any{
				{"item": "apple", "win_count": int64(1), "win_sum": int64(10)},
				{"item": "banana", "win_count": int64(1), "win_sum": int64(10)},
				{"item": "carrot", "win_count": int64(1), "win_sum": int64(5)},
				{"item": "cherry", "win_count": int64(1), "win_sum": int64(25)},
				{"item": "kale", "win_count": int64(1), "win_sum": int64(15)},
			},
		},
		{
			name: "document_frame_unsorted",
			pipeline: client.Pipeline().Collection(coll.ID).
				AddWindowFields(
					WindowFields(CountAll().As("pos")),
					WithAddWindowFieldsFrame(DocumentWindowFrame{
						Preceding: WindowBoundUnbounded,
						Following: WindowBoundCurrent,
					}),
				).
				Select(Fields("pos")).
				Sort(Orders(FieldOf("pos").Ascending())),
			want: []map[string]any{
				{"pos": int64(1)},
				{"pos": int64(2)},
				{"pos": int64(3)},
				{"pos": int64(4)},
				{"pos": int64(5)},
			},
		},
		{
			name: "range_frame_numeric_offsets",
			pipeline: client.Pipeline().Collection(coll.ID).
				AddWindowFields(
					WindowFields(Sum("price").As("win_sum")),
					WithAddWindowFieldsSort(FieldOf("price").Divide(2.0).Ascending()),
					WithAddWindowFieldsFrame(RangeWindowFrame{Preceding: 5, Following: 2.5}),
				).
				Sort(Orders(FieldOf("item").Ascending())).
				Select(Fields("item", "win_sum")),
			want: []map[string]any{
				{"item": "apple", "win_sum": int64(40)},
				{"item": "banana", "win_sum": int64(40)},
				{"item": "carrot", "win_sum": int64(25)},
				{"item": "cherry", "win_sum": int64(40)},
				{"item": "kale", "win_sum": int64(40)},
			},
		},
		{
			name: "range_frame_current_includes_ties",
			pipeline: client.Pipeline().Collection(coll.ID).
				AddWindowFields(
					WindowFields(
						CountAll().As("win_count"),
						Sum("price").As("win_sum"),
					),
					WithAddWindowFieldsPartition("category"),
					WithAddWindowFieldsSort(FieldOf("price").Ascending()),
					WithAddWindowFieldsFrame(RangeWindowFrame{
						Preceding: WindowBoundCurrent,
						Following: WindowBoundCurrent,
					}),
				).
				Sort(Orders(FieldOf("item").Ascending())).
				Select(Fields("item", "win_count", "win_sum")),
			want: []map[string]any{
				{"item": "apple", "win_count": int64(2), "win_sum": int64(20)},
				{"item": "banana", "win_count": int64(2), "win_sum": int64(20)},
				{"item": "carrot", "win_count": int64(1), "win_sum": int64(5)},
				{"item": "cherry", "win_count": int64(1), "win_sum": int64(25)},
				{"item": "kale", "win_count": int64(1), "win_sum": int64(15)},
			},
		},
		{
			name: "range_frame_symbolic_multiple_non_numeric_sorts",
			pipeline: client.Pipeline().Collection(coll.ID).
				AddWindowFields(
					WindowFields(CountAll().As("running_count")),
					WithAddWindowFieldsSort(FieldOf("category").Ascending(), FieldOf("item").Ascending()),
					WithAddWindowFieldsFrame(RangeWindowFrame{
						Preceding: WindowBoundUnbounded,
						Following: WindowBoundCurrent,
					}),
				).
				Sort(Orders(FieldOf("item").Ascending())).
				Select(Fields("item", "running_count")),
			want: []map[string]any{
				{"item": "apple", "running_count": int64(1)},
				{"item": "banana", "running_count": int64(2)},
				{"item": "carrot", "running_count": int64(4)},
				{"item": "cherry", "running_count": int64(3)},
				{"item": "kale", "running_count": int64(5)},
			},
		},
		{
			name: "range_frame_descending_reverses_offsets",
			pipeline: client.Pipeline().Collection(coll.ID).
				AddWindowFields(
					WindowFields(Sum("price").As("win_sum")),
					WithAddWindowFieldsSort(FieldOf("price").Descending()),
					WithAddWindowFieldsFrame(RangeWindowFrame{Preceding: 10, Following: 5}),
				).
				Sort(Orders(FieldOf("item").Ascending())).
				Select(Fields("item", "win_sum")),
			want: []map[string]any{
				{"item": "apple", "win_sum": int64(40)},
				{"item": "banana", "win_sum": int64(40)},
				{"item": "carrot", "win_sum": int64(40)},
				{"item": "cherry", "win_sum": int64(25)},
				{"item": "kale", "win_sum": int64(60)},
			},
		},
		{
			name: "range_frame_time_unit_hour",
			pipeline: client.Pipeline().Collection(coll.ID).
				AddWindowFields(
					WindowFields(Sum("price").As("win_sum")),
					WithAddWindowFieldsSort(FieldOf("sold_at").Ascending()),
					WithAddWindowFieldsFrame(RangeWindowFrame{
						Preceding: 2,
						Following: WindowBoundCurrent,
						Unit:      "hour",
					}),
				).
				Sort(Orders(FieldOf("item").Ascending())).
				Select(Fields("item", "win_sum")),
			want: []map[string]any{
				{"item": "apple", "win_sum": int64(15)},
				{"item": "banana", "win_sum": int64(25)},
				{"item": "carrot", "win_sum": int64(5)},
				{"item": "cherry", "win_sum": int64(25)},
				{"item": "kale", "win_sum": int64(15)},
			},
		},
		{
			name: "range_frame_time_unit_day",
			pipeline: client.Pipeline().Collection(coll.ID).
				AddWindowFields(
					WindowFields(Sum("price").As("win_sum")),
					WithAddWindowFieldsSort(FieldOf("sold_at").Ascending()),
					WithAddWindowFieldsFrame(RangeWindowFrame{
						Preceding: 1,
						Following: 0,
						Unit:      "day",
					}),
				).
				Sort(Orders(FieldOf("item").Ascending())).
				Select(Fields("item", "win_sum")),
			want: []map[string]any{
				{"item": "apple", "win_sum": int64(15)},
				{"item": "banana", "win_sum": int64(25)},
				{"item": "carrot", "win_sum": int64(5)},
				{"item": "cherry", "win_sum": int64(50)},
				{"item": "kale", "win_sum": int64(40)},
			},
		},
		{
			name: "over_mixed_frames_unframed_and_rank",
			pipeline: client.Pipeline().Collection(coll.ID).
				AddWindowFields(
					WindowFields(
						Rank().As("price_rank"),
						Sum("price").As("default_running_sum"),
						CountAll().Over(DocumentWindowFrame{
							Preceding: WindowBoundCurrent,
							Following: WindowBoundCurrent,
						}).As("doc_self_count"),
						FieldOf("price").Sum().Over(DocumentWindowFrame{
							Preceding: WindowBoundUnbounded,
							Following: WindowBoundUnbounded,
						}).As("total_sum"),
						Sum("price").Over(RangeWindowFrame{
							Preceding: 5,
							Following: 0,
						}).As("range_sum"),
					),
					WithAddWindowFieldsSort(FieldOf("price").Ascending()),
				).
				Sort(Orders(FieldOf("item").Ascending())).
				Select(Fields("item", "price_rank", "default_running_sum", "doc_self_count", "total_sum", "range_sum")),
			want: []map[string]any{
				{"item": "apple", "price_rank": int64(2), "default_running_sum": int64(25), "doc_self_count": int64(1), "total_sum": int64(65), "range_sum": int64(25)},
				{"item": "banana", "price_rank": int64(2), "default_running_sum": int64(25), "doc_self_count": int64(1), "total_sum": int64(65), "range_sum": int64(25)},
				{"item": "carrot", "price_rank": int64(1), "default_running_sum": int64(5), "doc_self_count": int64(1), "total_sum": int64(65), "range_sum": int64(5)},
				{"item": "cherry", "price_rank": int64(5), "default_running_sum": int64(65), "doc_self_count": int64(1), "total_sum": int64(65), "range_sum": int64(25)},
				{"item": "kale", "price_rank": int64(4), "default_running_sum": int64(40), "doc_self_count": int64(1), "total_sum": int64(65), "range_sum": int64(35)},
			},
		},
		{
			name: "over_distinct_document_and_time_range_frames",
			pipeline: client.Pipeline().Collection(coll.ID).
				AddWindowFields(
					WindowFields(
						Sum("price").Over(DocumentWindowFrame{
							Preceding: 1,
							Following: WindowBoundCurrent,
						}).As("last_two_sum"),
						Sum("price").Over(RangeWindowFrame{
							Preceding: 2,
							Following: WindowBoundCurrent,
							Unit:      "hour",
						}).As("last_2h_sum"),
					),
					WithAddWindowFieldsSort(FieldOf("sold_at").Ascending()),
				).
				Sort(Orders(FieldOf("item").Ascending())).
				Select(Fields("item", "last_two_sum", "last_2h_sum")),
			want: []map[string]any{
				{"item": "apple", "last_two_sum": int64(15), "last_2h_sum": int64(15)},
				{"item": "banana", "last_two_sum": int64(20), "last_2h_sum": int64(25)},
				{"item": "carrot", "last_two_sum": int64(5), "last_2h_sum": int64(5)},
				{"item": "cherry", "last_two_sum": int64(40), "last_2h_sum": int64(25)},
				{"item": "kale", "last_two_sum": int64(25), "last_2h_sum": int64(15)},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			results, err := tc.pipeline.Execute(t.Context()).Results().GetAll()
			if err != nil {
				t.Fatalf("Execute().Results().GetAll() unexpected error: %v", err)
			}
			got := make([]map[string]any, len(results))
			for i, r := range results {
				got[i] = r.Data()
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("results mismatch (-want +got):\n%s", diff)
			}
		})
	}

	errTests := []struct {
		name     string
		pipeline *Pipeline
	}{
		{
			name: "rank_without_sort",
			pipeline: client.Pipeline().Collection(coll.ID).
				AddWindowFields(WindowFields(Rank().As("r"))),
		},
		{
			name: "range_frame_without_sort",
			pipeline: client.Pipeline().Collection(coll.ID).
				AddWindowFields(
					WindowFields(CountAll().As("c")),
					WithAddWindowFieldsFrame(RangeWindowFrame{
						Preceding: WindowBoundUnbounded,
						Following: WindowBoundCurrent,
					}),
				),
		},
		{
			name: "range_frame_offset_with_multiple_sorts",
			pipeline: client.Pipeline().Collection(coll.ID).
				AddWindowFields(
					WindowFields(CountAll().As("c")),
					WithAddWindowFieldsSort(FieldOf("price").Ascending(), FieldOf("item").Ascending()),
					WithAddWindowFieldsFrame(RangeWindowFrame{Preceding: 5, Following: 0}),
				),
		},
		{
			name: "range_frame_invalid_unit_isoweek",
			pipeline: client.Pipeline().Collection(coll.ID).
				AddWindowFields(
					WindowFields(CountAll().As("c")),
					WithAddWindowFieldsSort(FieldOf("sold_at").Ascending()),
					WithAddWindowFieldsFrame(RangeWindowFrame{Preceding: 1, Following: 0, Unit: "isoweek"}),
				),
		},
		{
			name: "range_frame_invalid_unit_days",
			pipeline: client.Pipeline().Collection(coll.ID).
				AddWindowFields(
					WindowFields(CountAll().As("c")),
					WithAddWindowFieldsSort(FieldOf("sold_at").Ascending()),
					WithAddWindowFieldsFrame(RangeWindowFrame{Preceding: 1, Following: 0, Unit: "days"}),
				),
		},
		{
			name: "range_frame_float_offset_with_unit",
			pipeline: client.Pipeline().Collection(coll.ID).
				AddWindowFields(
					WindowFields(CountAll().As("c")),
					WithAddWindowFieldsSort(FieldOf("sold_at").Ascending()),
					WithAddWindowFieldsFrame(RangeWindowFrame{Preceding: 1.5, Following: 0, Unit: "hour"}),
				),
		},
		{
			name: "range_frame_unit_with_non_timestamp_sort",
			pipeline: client.Pipeline().Collection(coll.ID).
				AddWindowFields(
					WindowFields(CountAll().As("c")),
					WithAddWindowFieldsSort(FieldOf("price").Ascending()),
					WithAddWindowFieldsFrame(RangeWindowFrame{Preceding: 1, Following: 0, Unit: "hour"}),
				),
		},
		{
			name: "rank_with_stage_frame",
			pipeline: client.Pipeline().Collection(coll.ID).
				AddWindowFields(
					WindowFields(Rank().As("r")),
					WithAddWindowFieldsSort(FieldOf("price").Ascending()),
					WithAddWindowFieldsFrame(DocumentWindowFrame{
						Preceding: WindowBoundUnbounded,
						Following: WindowBoundCurrent,
					}),
				),
		},
		{
			name: "frame_inverted_bounds",
			pipeline: client.Pipeline().Collection(coll.ID).
				AddWindowFields(
					WindowFields(CountAll().As("c")),
					WithAddWindowFieldsSort(FieldOf("item").Ascending()),
					WithAddWindowFieldsFrame(DocumentWindowFrame{Preceding: -2, Following: 1}),
				),
		},
		{
			name: "over_combined_with_stage_frame",
			pipeline: client.Pipeline().Collection(coll.ID).
				AddWindowFields(
					WindowFields(Sum("price").Over(DocumentWindowFrame{Preceding: 1, Following: 0}).As("s")),
					WithAddWindowFieldsSort(FieldOf("item").Ascending()),
					WithAddWindowFieldsFrame(DocumentWindowFrame{
						Preceding: WindowBoundUnbounded,
						Following: WindowBoundCurrent,
					}),
				),
		},
		{
			name: "over_range_frame_without_sort",
			pipeline: client.Pipeline().Collection(coll.ID).
				AddWindowFields(
					WindowFields(Sum("price").Over(RangeWindowFrame{Preceding: 5, Following: 0}).As("s")),
				),
		},
	}

	for _, tc := range errTests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tc.pipeline.Execute(t.Context()).Results().GetAll()
			if got := status.Code(err); got != codes.InvalidArgument {
				t.Errorf("Execute() error code = %v (err: %v), want %v", got, err, codes.InvalidArgument)
			}
		})
	}
}
