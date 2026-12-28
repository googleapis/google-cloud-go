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
	"strings"
	"testing"

	pb "cloud.google.com/go/firestore/apiv1/firestorepb"
	"github.com/google/go-cmp/cmp"
	"google.golang.org/protobuf/testing/protocmp"
)

func TestAddWindowFieldsStage(t *testing.T) {
	client := &Client{projectID: "p", databaseID: "(default)"}
	var nilRawOpts RawOptions
	var nilRawOptsPtr *RawOptions

	tests := []struct {
		name     string
		pipeline *Pipeline
		want     *pb.Pipeline_Stage
	}{
		{
			name: "global_window_single_aggregate",
			pipeline: client.Pipeline().Collection("books").
				AddWindowFields(WindowFields(CountAll().As("total"))),
			want: &pb.Pipeline_Stage{
				Name: "add_window_fields",
				Args: []*pb.Value{
					{ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{}}},
					{ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{Fields: map[string]*pb.Value{
						"total": {ValueType: &pb.Value_FunctionValue{FunctionValue: &pb.Function{Name: "count"}}},
					}}}},
				},
			},
		},
		{
			name: "partition_sort_aggregates_and_rank",
			pipeline: client.Pipeline().Collection("books").
				AddWindowFields(
					WindowFields(
						Sum("price").As("running_total"),
						FieldOf("rating").Average().As("running_avg"),
						Rank().As("pub_rank"),
					),
					WithAddWindowFieldsPartition("genre", FieldPath{"author", "country"}, ToLower("title")),
					WithAddWindowFieldsSort(FieldOf("published").Ascending()),
				),
			want: &pb.Pipeline_Stage{
				Name: "add_window_fields",
				Args: []*pb.Value{
					{ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{Fields: map[string]*pb.Value{
						"partition": {ValueType: &pb.Value_ArrayValue{ArrayValue: &pb.ArrayValue{Values: []*pb.Value{
							{ValueType: &pb.Value_FieldReferenceValue{FieldReferenceValue: "genre"}},
							{ValueType: &pb.Value_FieldReferenceValue{FieldReferenceValue: "author.country"}},
							{ValueType: &pb.Value_FunctionValue{FunctionValue: &pb.Function{
								Name: "to_lower",
								Args: []*pb.Value{{ValueType: &pb.Value_FieldReferenceValue{FieldReferenceValue: "title"}}},
							}}},
						}}}},
						"sort": {ValueType: &pb.Value_ArrayValue{ArrayValue: &pb.ArrayValue{Values: []*pb.Value{
							{ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{Fields: map[string]*pb.Value{
								"direction":  {ValueType: &pb.Value_StringValue{StringValue: "ascending"}},
								"expression": {ValueType: &pb.Value_FieldReferenceValue{FieldReferenceValue: "published"}},
							}}}},
						}}}},
					}}}},
					{ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{Fields: map[string]*pb.Value{
						"running_total": {ValueType: &pb.Value_FunctionValue{FunctionValue: &pb.Function{
							Name: "sum",
							Args: []*pb.Value{{ValueType: &pb.Value_FieldReferenceValue{FieldReferenceValue: "price"}}},
						}}},
						"running_avg": {ValueType: &pb.Value_FunctionValue{FunctionValue: &pb.Function{
							Name: "average",
							Args: []*pb.Value{{ValueType: &pb.Value_FieldReferenceValue{FieldReferenceValue: "rating"}}},
						}}},
						"pub_rank": {ValueType: &pb.Value_FunctionValue{FunctionValue: &pb.Function{
							Name: "rank",
						}}},
					}}}},
				},
			},
		},
		{
			name: "multiple_partition_and_sort_calls_append_in_order",
			pipeline: client.Pipeline().Collection("books").
				AddWindowFields(
					WindowFields(CountAll().As("running_count")),
					WithAddWindowFieldsPartition("genre"),
					WithAddWindowFieldsPartition("author"),
					WithAddWindowFieldsSort(FieldOf("published").Ascending()),
					WithAddWindowFieldsSort(Descending(FieldOf("rating"))),
				),
			want: &pb.Pipeline_Stage{
				Name: "add_window_fields",
				Args: []*pb.Value{
					{ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{Fields: map[string]*pb.Value{
						"partition": {ValueType: &pb.Value_ArrayValue{ArrayValue: &pb.ArrayValue{Values: []*pb.Value{
							{ValueType: &pb.Value_FieldReferenceValue{FieldReferenceValue: "genre"}},
							{ValueType: &pb.Value_FieldReferenceValue{FieldReferenceValue: "author"}},
						}}}},
						"sort": {ValueType: &pb.Value_ArrayValue{ArrayValue: &pb.ArrayValue{Values: []*pb.Value{
							{ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{Fields: map[string]*pb.Value{
								"direction":  {ValueType: &pb.Value_StringValue{StringValue: "ascending"}},
								"expression": {ValueType: &pb.Value_FieldReferenceValue{FieldReferenceValue: "published"}},
							}}}},
							{ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{Fields: map[string]*pb.Value{
								"direction":  {ValueType: &pb.Value_StringValue{StringValue: "descending"}},
								"expression": {ValueType: &pb.Value_FieldReferenceValue{FieldReferenceValue: "rating"}},
							}}}},
						}}}},
					}}}},
					{ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{Fields: map[string]*pb.Value{
						"running_count": {ValueType: &pb.Value_FunctionValue{FunctionValue: &pb.Function{Name: "count"}}},
					}}}},
				},
			},
		},
		{
			name: "empty_and_nil_options_omitted",
			pipeline: client.Pipeline().Collection("books").
				AddWindowFields(
					WindowFields(CountAll().As("total")),
					nil,
					nilRawOpts,
					nilRawOptsPtr,
					WithAddWindowFieldsPartition(),
					WithAddWindowFieldsSort(),
				),
			want: &pb.Pipeline_Stage{
				Name: "add_window_fields",
				Args: []*pb.Value{
					{ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{}}},
					{ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{Fields: map[string]*pb.Value{
						"total": {ValueType: &pb.Value_FunctionValue{FunctionValue: &pb.Function{Name: "count"}}},
					}}}},
				},
			},
		},
		{
			name: "raw_options_do_not_collide_with_window_spec",
			pipeline: client.Pipeline().Collection("books").
				AddWindowFields(
					WindowFields(CountAll().As("total")),
					WithAddWindowFieldsPartition("genre"),
					RawOptions{
						"custom_opt": "val",
						"partition":  "raw_partition",
						"sort":       "raw_sort",
					},
				),
			want: &pb.Pipeline_Stage{
				Name: "add_window_fields",
				Args: []*pb.Value{
					{ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{Fields: map[string]*pb.Value{
						"partition": {ValueType: &pb.Value_ArrayValue{ArrayValue: &pb.ArrayValue{Values: []*pb.Value{
							{ValueType: &pb.Value_FieldReferenceValue{FieldReferenceValue: "genre"}},
						}}}},
					}}}},
					{ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{Fields: map[string]*pb.Value{
						"total": {ValueType: &pb.Value_FunctionValue{FunctionValue: &pb.Function{Name: "count"}}},
					}}}},
				},
				Options: map[string]*pb.Value{
					"custom_opt": {ValueType: &pb.Value_StringValue{StringValue: "val"}},
					"partition":  {ValueType: &pb.Value_StringValue{StringValue: "raw_partition"}},
					"sort":       {ValueType: &pb.Value_StringValue{StringValue: "raw_sort"}},
				},
			},
		},
		{
			name: "raw_options_pointer_does_not_collide_with_window_spec",
			pipeline: client.Pipeline().Collection("books").
				AddWindowFields(
					WindowFields(CountAll().As("total")),
					WithAddWindowFieldsPartition("genre"),
					&RawOptions{
						"custom_opt": "val",
						"partition":  "raw_partition",
						"sort":       "raw_sort",
					},
				),
			want: &pb.Pipeline_Stage{
				Name: "add_window_fields",
				Args: []*pb.Value{
					{ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{Fields: map[string]*pb.Value{
						"partition": {ValueType: &pb.Value_ArrayValue{ArrayValue: &pb.ArrayValue{Values: []*pb.Value{
							{ValueType: &pb.Value_FieldReferenceValue{FieldReferenceValue: "genre"}},
						}}}},
					}}}},
					{ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{Fields: map[string]*pb.Value{
						"total": {ValueType: &pb.Value_FunctionValue{FunctionValue: &pb.Function{Name: "count"}}},
					}}}},
				},
				Options: map[string]*pb.Value{
					"custom_opt": {ValueType: &pb.Value_StringValue{StringValue: "val"}},
					"partition":  {ValueType: &pb.Value_StringValue{StringValue: "raw_partition"}},
					"sort":       {ValueType: &pb.Value_StringValue{StringValue: "raw_sort"}},
				},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotPb, err := tc.pipeline.toProto()
			if err != nil {
				t.Fatalf("toProto() unexpected error: %v", err)
			}
			if len(gotPb.Stages) != 2 {
				t.Fatalf("len(toProto().Stages) = %d, want 2", len(gotPb.Stages))
			}
			if diff := cmp.Diff(tc.want, gotPb.Stages[1], protocmp.Transform()); diff != "" {
				t.Errorf("toProto() stage mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestAddWindowFieldsClonesInputSlice(t *testing.T) {
	client := &Client{projectID: "p", databaseID: "(default)"}
	fields := WindowFields(CountAll().As("first"))
	p := client.Pipeline().Collection("books").AddWindowFields(fields)

	fields[0] = CountAll().As("mutated")

	gotPb, err := p.toProto()
	if err != nil {
		t.Fatalf("toProto() unexpected error: %v", err)
	}
	gotFields := gotPb.Stages[1].GetArgs()[1].GetMapValue().GetFields()
	if _, ok := gotFields["first"]; !ok {
		t.Errorf("toProto() fields = %v, want key %q preserved after caller slice mutation", gotFields, "first")
	}
}

func TestAddWindowFieldsErrorDoesNotMutateReceiver(t *testing.T) {
	client := &Client{projectID: "p", databaseID: "(default)"}
	base := client.Pipeline().Collection("books")

	bad := base.AddWindowFields(nil)
	if _, err := bad.toProto(); err == nil {
		t.Fatal("bad.toProto() succeeded, want error")
	}
	if _, err := base.toProto(); err != nil {
		t.Fatalf("base.toProto() unexpected error after failed AddWindowFields: %v", err)
	}
	good := base.AddWindowFields(WindowFields(CountAll().As("total")))
	if _, err := good.toProto(); err != nil {
		t.Fatalf("good.toProto() unexpected error after failed AddWindowFields: %v", err)
	}
}

func TestAddWindowFieldsClonesOptionInputs(t *testing.T) {
	client := &Client{projectID: "p", databaseID: "(default)"}

	fp := FieldPath{"meta", "region"}
	partFields := []any{"genre", fp}
	partOpt := WithAddWindowFieldsPartition(partFields...)
	partFields[0] = "mutated_genre"

	orders := []Ordering{FieldOf("price").Ascending()}
	sortOpt := WithAddWindowFieldsSort(orders...)
	orders[0] = FieldOf("mutated_sort").Descending()

	p := client.Pipeline().Collection("books").
		AddWindowFields(WindowFields(CountAll().As("c")), partOpt, sortOpt)
	fp[0] = "mutated_meta"

	gotPb, err := p.toProto()
	if err != nil {
		t.Fatalf("toProto() unexpected error: %v", err)
	}
	wantSpec := &pb.Value{ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{Fields: map[string]*pb.Value{
		"partition": {ValueType: &pb.Value_ArrayValue{ArrayValue: &pb.ArrayValue{Values: []*pb.Value{
			{ValueType: &pb.Value_FieldReferenceValue{FieldReferenceValue: "genre"}},
			{ValueType: &pb.Value_FieldReferenceValue{FieldReferenceValue: "meta.region"}},
		}}}},
		"sort": {ValueType: &pb.Value_ArrayValue{ArrayValue: &pb.ArrayValue{Values: []*pb.Value{
			{ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{Fields: map[string]*pb.Value{
				"direction":  {ValueType: &pb.Value_StringValue{StringValue: "ascending"}},
				"expression": {ValueType: &pb.Value_FieldReferenceValue{FieldReferenceValue: "price"}},
			}}}},
		}}}},
	}}}}
	if diff := cmp.Diff(wantSpec, gotPb.Stages[1].GetArgs()[0], protocmp.Transform()); diff != "" {
		t.Errorf("window spec mismatch after caller mutation (-want +got):\n%s", diff)
	}
}

func TestAddWindowFieldsErrors(t *testing.T) {
	client := &Client{projectID: "p", databaseID: "(default)"}
	var nilAliasedAgg *AliasedAggregate
	var nilAliasedWin *AliasedWindowFunction
	var nilFieldExpr *field

	tests := []struct {
		name     string
		pipeline *Pipeline
		wantErr  string
	}{
		{
			name:     "empty_window_fields",
			pipeline: client.Pipeline().Collection("books").AddWindowFields(WindowFields()),
			wantErr:  "requires at least one window field",
		},
		{
			name:     "nil_window_fields_slice",
			pipeline: client.Pipeline().Collection("books").AddWindowFields(nil),
			wantErr:  "requires at least one window field",
		},
		{
			name:     "nil_window_field",
			pipeline: client.Pipeline().Collection("books").AddWindowFields(WindowFields(nil)),
			wantErr:  "window field cannot be nil",
		},
		{
			name:     "typed_nil_aliased_aggregate",
			pipeline: client.Pipeline().Collection("books").AddWindowFields(WindowFields(nilAliasedAgg)),
			wantErr:  "window field cannot be nil",
		},
		{
			name:     "typed_nil_aliased_window_function",
			pipeline: client.Pipeline().Collection("books").AddWindowFields(WindowFields(nilAliasedWin)),
			wantErr:  "window field cannot be nil",
		},
		{
			name:     "zero_value_aliased_aggregate",
			pipeline: client.Pipeline().Collection("books").AddWindowFields(WindowFields(&AliasedAggregate{})),
			wantErr:  "aliased aggregate cannot be nil",
		},
		{
			name:     "zero_value_aliased_window_function",
			pipeline: client.Pipeline().Collection("books").AddWindowFields(WindowFields(&AliasedWindowFunction{})),
			wantErr:  "aliased window function cannot be nil",
		},
		{
			name:     "duplicate_alias_across_aggregate_and_window_function",
			pipeline: client.Pipeline().Collection("books").AddWindowFields(WindowFields(CountAll().As("dup"), Rank().As("dup"))),
			wantErr:  `duplicate alias "dup"`,
		},
		{
			name:     "propagated_aggregate_error",
			pipeline: client.Pipeline().Collection("books").AddWindowFields(WindowFields(Sum(123).As("s"))),
			wantErr:  `error converting aggregate for alias "s"`,
		},
		{
			name:     "empty_partition_string",
			pipeline: client.Pipeline().Collection("books").AddWindowFields(WindowFields(CountAll().As("c")), WithAddWindowFieldsPartition("")),
			wantErr:  "path cannot be empty",
		},
		{
			name:     "empty_partition_field_path",
			pipeline: client.Pipeline().Collection("books").AddWindowFields(WindowFields(CountAll().As("c")), WithAddWindowFieldsPartition(FieldPath{})),
			wantErr:  "empty field path",
		},
		{
			name:     "invalid_partition_type",
			pipeline: client.Pipeline().Collection("books").AddWindowFields(WindowFields(CountAll().As("c")), WithAddWindowFieldsPartition(123)),
			wantErr:  "invalid argument type for stage AddWindowFields",
		},
		{
			name:     "nil_partition_value",
			pipeline: client.Pipeline().Collection("books").AddWindowFields(WindowFields(CountAll().As("c")), WithAddWindowFieldsPartition(nil)),
			wantErr:  "invalid argument type for stage AddWindowFields",
		},
		{
			name:     "typed_nil_partition_expression",
			pipeline: client.Pipeline().Collection("books").AddWindowFields(WindowFields(CountAll().As("c")), WithAddWindowFieldsPartition(nilFieldExpr)),
			wantErr:  "partition expression cannot be nil",
		},
		{
			name:     "invalid_partition_expression",
			pipeline: client.Pipeline().Collection("books").AddWindowFields(WindowFields(CountAll().As("c")), WithAddWindowFieldsPartition(FieldOf("a..b"))),
			wantErr:  "empty component",
		},
		{
			name:     "nil_sort_expression",
			pipeline: client.Pipeline().Collection("books").AddWindowFields(WindowFields(CountAll().As("c")), WithAddWindowFieldsSort(Ordering{Direction: OrderingAsc})),
			wantErr:  "ordering with nil expression",
		},
		{
			name:     "typed_nil_sort_expression",
			pipeline: client.Pipeline().Collection("books").AddWindowFields(WindowFields(CountAll().As("c")), WithAddWindowFieldsSort(Ordering{Expr: nilFieldExpr, Direction: OrderingAsc})),
			wantErr:  "ordering with nil expression",
		},
		{
			name:     "invalid_sort_expression",
			pipeline: client.Pipeline().Collection("books").AddWindowFields(WindowFields(CountAll().As("c")), WithAddWindowFieldsSort(FieldOf("a..b").Ascending())),
			wantErr:  "empty component",
		},
		{
			name:     "invalid_raw_option_value",
			pipeline: client.Pipeline().Collection("books").AddWindowFields(WindowFields(CountAll().As("c")), RawOptions{"bad": make(chan int)}),
			wantErr:  `error converting stage option "bad"`,
		},
		{
			name:     "prior_pipeline_error_preserved",
			pipeline: client.Pipeline().Collection("books").Aggregate(nil).AddWindowFields(nil),
			wantErr:  "requires at least one accumulator",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tc.pipeline.toProto()
			if err == nil {
				t.Fatalf("toProto() succeeded, want error containing %q", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("toProto() error = %q, want substring %q", err.Error(), tc.wantErr)
			}
		})
	}
}
