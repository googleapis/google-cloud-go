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

	docs := []map[string]any{
		{"item": "apple", "category": "fruit", "price": 10, "meta": map[string]any{"region": "west"}},
		{"item": "banana", "category": "fruit", "price": 10, "meta": map[string]any{"region": "east"}},
		{"item": "cherry", "category": "fruit", "price": 25, "meta": map[string]any{"region": "west"}},
		{"item": "carrot", "category": "veg", "price": 5, "meta": map[string]any{"region": "east"}},
		{"item": "kale", "category": "veg", "price": 15, "meta": map[string]any{"region": "west"}},
	}
	batch := client.Batch()
	for _, d := range docs {
		batch.Set(coll.Doc(d["item"].(string)), d)
	}
	if _, err := batch.Commit(ctx); err != nil {
		t.Fatalf("batch.Commit() failed: %v", err)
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
				Sort(Orders(FieldOf("item").Ascending())).
				Select(Fields("item", "category", "price", "total_count", "total_price")),
			want: []map[string]any{
				{"item": "apple", "category": "fruit", "price": int64(10), "total_count": int64(5), "total_price": int64(65)},
				{"item": "banana", "category": "fruit", "price": int64(10), "total_count": int64(5), "total_price": int64(65)},
				{"item": "carrot", "category": "veg", "price": int64(5), "total_count": int64(5), "total_price": int64(65)},
				{"item": "cherry", "category": "fruit", "price": int64(25), "total_count": int64(5), "total_price": int64(65)},
				{"item": "kale", "category": "veg", "price": int64(15), "total_count": int64(5), "total_price": int64(65)},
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
			name: "rank_with_multiple_sorts",
			pipeline: client.Pipeline().Collection(coll.ID).
				AddWindowFields(
					WindowFields(Rank().As("r")),
					WithAddWindowFieldsSort(FieldOf("price").Ascending(), FieldOf("item").Ascending()),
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
