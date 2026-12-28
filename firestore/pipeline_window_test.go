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

func TestAddWindowFieldsFrames(t *testing.T) {
	client := &Client{projectID: "p", databaseID: "(default)"}

	tests := []struct {
		name        string
		opts        []AddWindowFieldsOption
		wantSpec    map[string]*pb.Value
		wantOptions map[string]*pb.Value
	}{
		{
			name: "document_frame_symbolic_bounds",
			opts: []AddWindowFieldsOption{
				WithAddWindowFieldsFrame(DocumentWindowFrame{
					Preceding: WindowBoundUnbounded,
					Following: WindowBoundCurrent,
				}),
			},
			wantSpec: map[string]*pb.Value{
				"documents": {ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{Fields: map[string]*pb.Value{
					"preceding": {ValueType: &pb.Value_StringValue{StringValue: "unbounded"}},
					"following": {ValueType: &pb.Value_StringValue{StringValue: "current"}},
				}}}},
			},
		},
		{
			name: "document_frame_int_and_negative_offsets",
			opts: []AddWindowFieldsOption{
				WithAddWindowFieldsFrame(DocumentWindowFrame{
					Preceding: 2,
					Following: -1,
				}),
			},
			wantSpec: map[string]*pb.Value{
				"documents": {ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{Fields: map[string]*pb.Value{
					"preceding": {ValueType: &pb.Value_IntegerValue{IntegerValue: 2}},
					"following": {ValueType: &pb.Value_IntegerValue{IntegerValue: -1}},
				}}}},
			},
		},
		{
			name: "document_frame_pointer",
			opts: []AddWindowFieldsOption{
				WithAddWindowFieldsFrame(&DocumentWindowFrame{
					Preceding: int32(1),
					Following: uint16(3),
				}),
			},
			wantSpec: map[string]*pb.Value{
				"documents": {ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{Fields: map[string]*pb.Value{
					"preceding": {ValueType: &pb.Value_IntegerValue{IntegerValue: 1}},
					"following": {ValueType: &pb.Value_IntegerValue{IntegerValue: 3}},
				}}}},
			},
		},
		{
			name: "document_frame_expression_bounds",
			opts: []AddWindowFieldsOption{
				WithAddWindowFieldsFrame(DocumentWindowFrame{
					Preceding: ConstantOf(2),
					Following: FieldOf("ahead"),
				}),
			},
			wantSpec: map[string]*pb.Value{
				"documents": {ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{Fields: map[string]*pb.Value{
					"preceding": {ValueType: &pb.Value_IntegerValue{IntegerValue: 2}},
					"following": {ValueType: &pb.Value_FieldReferenceValue{FieldReferenceValue: "ahead"}},
				}}}},
			},
		},
		{
			name: "range_frame_float_bounds_omits_empty_unit",
			opts: []AddWindowFieldsOption{
				WithAddWindowFieldsFrame(RangeWindowFrame{
					Preceding: float32(1.5),
					Following: float64(2.5),
				}),
			},
			wantSpec: map[string]*pb.Value{
				"range": {ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{Fields: map[string]*pb.Value{
					"preceding": {ValueType: &pb.Value_DoubleValue{DoubleValue: 1.5}},
					"following": {ValueType: &pb.Value_DoubleValue{DoubleValue: 2.5}},
				}}}},
			},
		},
		{
			name: "range_frame_negative_and_symbolic",
			opts: []AddWindowFieldsOption{
				WithAddWindowFieldsFrame(RangeWindowFrame{
					Preceding: -1,
					Following: WindowBoundUnbounded,
				}),
			},
			wantSpec: map[string]*pb.Value{
				"range": {ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{Fields: map[string]*pb.Value{
					"preceding": {ValueType: &pb.Value_IntegerValue{IntegerValue: -1}},
					"following": {ValueType: &pb.Value_StringValue{StringValue: "unbounded"}},
				}}}},
			},
		},
		{
			name: "range_frame_with_unit",
			opts: []AddWindowFieldsOption{
				WithAddWindowFieldsFrame(RangeWindowFrame{
					Preceding: int64(12),
					Following: WindowBoundCurrent,
					Unit:      "hour",
				}),
			},
			wantSpec: map[string]*pb.Value{
				"range": {ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{Fields: map[string]*pb.Value{
					"preceding": {ValueType: &pb.Value_IntegerValue{IntegerValue: 12}},
					"following": {ValueType: &pb.Value_StringValue{StringValue: "current"}},
					"unit":      {ValueType: &pb.Value_StringValue{StringValue: "hour"}},
				}}}},
			},
		},
		{
			name: "range_frame_pointer_and_expression",
			opts: []AddWindowFieldsOption{
				WithAddWindowFieldsFrame(&RangeWindowFrame{
					Preceding: FieldOf("back"),
					Following: ConstantOf(5),
					Unit:      "day",
				}),
			},
			wantSpec: map[string]*pb.Value{
				"range": {ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{Fields: map[string]*pb.Value{
					"preceding": {ValueType: &pb.Value_FieldReferenceValue{FieldReferenceValue: "back"}},
					"following": {ValueType: &pb.Value_IntegerValue{IntegerValue: 5}},
					"unit":      {ValueType: &pb.Value_StringValue{StringValue: "day"}},
				}}}},
			},
		},
		{
			name: "range_frame_forwards_custom_bound_and_unit",
			opts: []AddWindowFieldsOption{
				WithAddWindowFieldsFrame(RangeWindowFrame{
					Preceding: WindowBound("future"),
					Following: WindowBoundCurrent,
					Unit:      "isoweek",
				}),
			},
			wantSpec: map[string]*pb.Value{
				"range": {ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{Fields: map[string]*pb.Value{
					"preceding": {ValueType: &pb.Value_StringValue{StringValue: "future"}},
					"following": {ValueType: &pb.Value_StringValue{StringValue: "current"}},
					"unit":      {ValueType: &pb.Value_StringValue{StringValue: "isoweek"}},
				}}}},
			},
		},
		{
			name: "partition_sort_and_frame_combined",
			opts: []AddWindowFieldsOption{
				WithAddWindowFieldsPartition("genre"),
				WithAddWindowFieldsSort(FieldOf("published").Ascending()),
				WithAddWindowFieldsFrame(RangeWindowFrame{
					Preceding: 7,
					Following: WindowBoundCurrent,
					Unit:      "day",
				}),
			},
			wantSpec: map[string]*pb.Value{
				"partition": {ValueType: &pb.Value_ArrayValue{ArrayValue: &pb.ArrayValue{Values: []*pb.Value{
					{ValueType: &pb.Value_FieldReferenceValue{FieldReferenceValue: "genre"}},
				}}}},
				"sort": {ValueType: &pb.Value_ArrayValue{ArrayValue: &pb.ArrayValue{Values: []*pb.Value{
					{ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{Fields: map[string]*pb.Value{
						"direction":  {ValueType: &pb.Value_StringValue{StringValue: "ascending"}},
						"expression": {ValueType: &pb.Value_FieldReferenceValue{FieldReferenceValue: "published"}},
					}}}},
				}}}},
				"range": {ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{Fields: map[string]*pb.Value{
					"preceding": {ValueType: &pb.Value_IntegerValue{IntegerValue: 7}},
					"following": {ValueType: &pb.Value_StringValue{StringValue: "current"}},
					"unit":      {ValueType: &pb.Value_StringValue{StringValue: "day"}},
				}}}},
			},
		},
		{
			name: "last_frame_option_wins",
			opts: []AddWindowFieldsOption{
				WithAddWindowFieldsFrame(DocumentWindowFrame{Preceding: 1, Following: 1}),
				WithAddWindowFieldsFrame(RangeWindowFrame{Preceding: 5, Following: 0}),
			},
			wantSpec: map[string]*pb.Value{
				"range": {ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{Fields: map[string]*pb.Value{
					"preceding": {ValueType: &pb.Value_IntegerValue{IntegerValue: 5}},
					"following": {ValueType: &pb.Value_IntegerValue{IntegerValue: 0}},
				}}}},
			},
		},
		{
			name: "raw_options_frame_does_not_collide",
			opts: []AddWindowFieldsOption{
				WithAddWindowFieldsFrame(DocumentWindowFrame{Preceding: 1, Following: 0}),
				RawOptions{"frame": "raw_frame", "documents": "raw_docs"},
				&RawOptions{"range": "raw_range"},
			},
			wantSpec: map[string]*pb.Value{
				"documents": {ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{Fields: map[string]*pb.Value{
					"preceding": {ValueType: &pb.Value_IntegerValue{IntegerValue: 1}},
					"following": {ValueType: &pb.Value_IntegerValue{IntegerValue: 0}},
				}}}},
			},
			wantOptions: map[string]*pb.Value{
				"frame":     {ValueType: &pb.Value_StringValue{StringValue: "raw_frame"}},
				"documents": {ValueType: &pb.Value_StringValue{StringValue: "raw_docs"}},
				"range":     {ValueType: &pb.Value_StringValue{StringValue: "raw_range"}},
			},
		},
		{
			name: "raw_options_frame_without_stage_frame",
			opts: []AddWindowFieldsOption{
				RawOptions{"frame": "raw_frame"},
			},
			wantOptions: map[string]*pb.Value{
				"frame": {ValueType: &pb.Value_StringValue{StringValue: "raw_frame"}},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := client.Pipeline().Collection("books").
				AddWindowFields(WindowFields(CountAll().As("total")), tc.opts...)
			gotPb, err := p.toProto()
			if err != nil {
				t.Fatalf("toProto() unexpected error: %v", err)
			}
			want := &pb.Pipeline_Stage{
				Name: "add_window_fields",
				Args: []*pb.Value{
					{ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{Fields: tc.wantSpec}}},
					{ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{Fields: map[string]*pb.Value{
						"total": {ValueType: &pb.Value_FunctionValue{FunctionValue: &pb.Function{Name: "count"}}},
					}}}},
				},
				Options: tc.wantOptions,
			}
			if diff := cmp.Diff(want, gotPb.Stages[1], protocmp.Transform()); diff != "" {
				t.Errorf("toProto() stage mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestAddWindowFieldsFrameIntegerTypes(t *testing.T) {
	client := &Client{projectID: "p", databaseID: "(default)"}
	intVals := []any{int(3), int8(3), int16(3), int32(3), int64(3), uint8(3), uint16(3), uint32(3)}
	wantBound := &pb.Value{ValueType: &pb.Value_IntegerValue{IntegerValue: 3}}

	for _, v := range intVals {
		frames := []struct {
			key   string
			frame WindowFrame
		}{
			{"documents", DocumentWindowFrame{Preceding: v, Following: v}},
			{"range", RangeWindowFrame{Preceding: v, Following: v}},
		}
		for _, fc := range frames {
			gotPb, err := client.Pipeline().Collection("books").
				AddWindowFields(WindowFields(CountAll().As("c")), WithAddWindowFieldsFrame(fc.frame)).
				toProto()
			if err != nil {
				t.Errorf("%s with %T: toProto() unexpected error: %v", fc.key, v, err)
				continue
			}
			fields := gotPb.Stages[1].GetArgs()[0].GetMapValue().GetFields()[fc.key].GetMapValue().GetFields()
			for _, boundName := range []string{"preceding", "following"} {
				if diff := cmp.Diff(wantBound, fields[boundName], protocmp.Transform()); diff != "" {
					t.Errorf("%s %s with %T mismatch (-want +got):\n%s", fc.key, boundName, v, diff)
				}
			}
		}
	}
}

func TestAddWindowFieldsOver(t *testing.T) {
	client := &Client{projectID: "p", databaseID: "(default)"}
	reusedSum := Sum("price")

	tests := []struct {
		name       string
		fields     []WindowField
		opts       []AddWindowFieldsOption
		wantSpec   map[string]*pb.Value
		wantFields map[string]*pb.Value
	}{
		{
			name: "over_document_frame",
			fields: WindowFields(
				Sum("price").Over(DocumentWindowFrame{
					Preceding: 1,
					Following: WindowBoundCurrent,
				}).As("moving_sum"),
			),
			wantFields: map[string]*pb.Value{
				"moving_sum": {ValueType: &pb.Value_FunctionValue{FunctionValue: &pb.Function{
					Name: "over",
					Args: []*pb.Value{
						{ValueType: &pb.Value_FunctionValue{FunctionValue: &pb.Function{
							Name: "sum",
							Args: []*pb.Value{{ValueType: &pb.Value_FieldReferenceValue{FieldReferenceValue: "price"}}},
						}}},
						{ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{Fields: map[string]*pb.Value{
							"documents": {ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{Fields: map[string]*pb.Value{
								"preceding": {ValueType: &pb.Value_IntegerValue{IntegerValue: 1}},
								"following": {ValueType: &pb.Value_StringValue{StringValue: "current"}},
							}}}},
						}}}},
					},
				}}},
			},
		},
		{
			name: "over_range_frame_with_unit",
			fields: WindowFields(
				Average("price").Over(RangeWindowFrame{
					Preceding: 12,
					Following: WindowBoundCurrent,
					Unit:      "hour",
				}).As("moving_avg"),
			),
			wantFields: map[string]*pb.Value{
				"moving_avg": {ValueType: &pb.Value_FunctionValue{FunctionValue: &pb.Function{
					Name: "over",
					Args: []*pb.Value{
						{ValueType: &pb.Value_FunctionValue{FunctionValue: &pb.Function{
							Name: "average",
							Args: []*pb.Value{{ValueType: &pb.Value_FieldReferenceValue{FieldReferenceValue: "price"}}},
						}}},
						{ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{Fields: map[string]*pb.Value{
							"range": {ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{Fields: map[string]*pb.Value{
								"preceding": {ValueType: &pb.Value_IntegerValue{IntegerValue: 12}},
								"following": {ValueType: &pb.Value_StringValue{StringValue: "current"}},
								"unit":      {ValueType: &pb.Value_StringValue{StringValue: "hour"}},
							}}}},
						}}}},
					},
				}}},
			},
		},
		{
			name: "over_chained_field_expr_and_mixed_fields",
			fields: WindowFields(
				FieldOf("price").Sum().Over(&DocumentWindowFrame{
					Preceding: WindowBoundUnbounded,
					Following: WindowBoundUnbounded,
				}).As("total"),
				CountAll().As("running_count"),
				Rank().As("price_rank"),
			),
			opts: []AddWindowFieldsOption{
				WithAddWindowFieldsPartition("genre"),
				WithAddWindowFieldsSort(FieldOf("price").Ascending()),
			},
			wantSpec: map[string]*pb.Value{
				"partition": {ValueType: &pb.Value_ArrayValue{ArrayValue: &pb.ArrayValue{Values: []*pb.Value{
					{ValueType: &pb.Value_FieldReferenceValue{FieldReferenceValue: "genre"}},
				}}}},
				"sort": {ValueType: &pb.Value_ArrayValue{ArrayValue: &pb.ArrayValue{Values: []*pb.Value{
					{ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{Fields: map[string]*pb.Value{
						"direction":  {ValueType: &pb.Value_StringValue{StringValue: "ascending"}},
						"expression": {ValueType: &pb.Value_FieldReferenceValue{FieldReferenceValue: "price"}},
					}}}},
				}}}},
			},
			wantFields: map[string]*pb.Value{
				"total": {ValueType: &pb.Value_FunctionValue{FunctionValue: &pb.Function{
					Name: "over",
					Args: []*pb.Value{
						{ValueType: &pb.Value_FunctionValue{FunctionValue: &pb.Function{
							Name: "sum",
							Args: []*pb.Value{{ValueType: &pb.Value_FieldReferenceValue{FieldReferenceValue: "price"}}},
						}}},
						{ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{Fields: map[string]*pb.Value{
							"documents": {ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{Fields: map[string]*pb.Value{
								"preceding": {ValueType: &pb.Value_StringValue{StringValue: "unbounded"}},
								"following": {ValueType: &pb.Value_StringValue{StringValue: "unbounded"}},
							}}}},
						}}}},
					},
				}}},
				"running_count": {ValueType: &pb.Value_FunctionValue{FunctionValue: &pb.Function{Name: "count"}}},
				"price_rank":    {ValueType: &pb.Value_FunctionValue{FunctionValue: &pb.Function{Name: "rank"}}},
			},
		},
		{
			name: "over_does_not_mutate_receiver_aggregate",
			fields: WindowFields(
				reusedSum.Over(RangeWindowFrame{Preceding: 5, Following: 0}).As("framed"),
				reusedSum.As("plain"),
			),
			wantFields: map[string]*pb.Value{
				"framed": {ValueType: &pb.Value_FunctionValue{FunctionValue: &pb.Function{
					Name: "over",
					Args: []*pb.Value{
						{ValueType: &pb.Value_FunctionValue{FunctionValue: &pb.Function{
							Name: "sum",
							Args: []*pb.Value{{ValueType: &pb.Value_FieldReferenceValue{FieldReferenceValue: "price"}}},
						}}},
						{ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{Fields: map[string]*pb.Value{
							"range": {ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{Fields: map[string]*pb.Value{
								"preceding": {ValueType: &pb.Value_IntegerValue{IntegerValue: 5}},
								"following": {ValueType: &pb.Value_IntegerValue{IntegerValue: 0}},
							}}}},
						}}}},
					},
				}}},
				"plain": {ValueType: &pb.Value_FunctionValue{FunctionValue: &pb.Function{
					Name: "sum",
					Args: []*pb.Value{{ValueType: &pb.Value_FieldReferenceValue{FieldReferenceValue: "price"}}},
				}}},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotPb, err := client.Pipeline().Collection("books").
				AddWindowFields(tc.fields, tc.opts...).
				toProto()
			if err != nil {
				t.Fatalf("toProto() unexpected error: %v", err)
			}
			want := &pb.Pipeline_Stage{
				Name: "add_window_fields",
				Args: []*pb.Value{
					{ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{Fields: tc.wantSpec}}},
					{ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{Fields: tc.wantFields}}},
				},
			}
			if diff := cmp.Diff(want, gotPb.Stages[1], protocmp.Transform()); diff != "" {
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

func TestAddWindowFieldsSnapshotsFramePointer(t *testing.T) {
	client := &Client{projectID: "p", databaseID: "(default)"}

	docFrame := &DocumentWindowFrame{Preceding: 1, Following: 2}
	docOpt := WithAddWindowFieldsFrame(docFrame)
	docFrame.Preceding = 99
	docFrame.Following = 99
	docPb, err := client.Pipeline().Collection("books").
		AddWindowFields(WindowFields(CountAll().As("c")), docOpt).
		toProto()
	if err != nil {
		t.Fatalf("document frame toProto() unexpected error: %v", err)
	}
	wantDoc := &pb.Value{ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{Fields: map[string]*pb.Value{
		"preceding": {ValueType: &pb.Value_IntegerValue{IntegerValue: 1}},
		"following": {ValueType: &pb.Value_IntegerValue{IntegerValue: 2}},
	}}}}
	gotDoc := docPb.Stages[1].GetArgs()[0].GetMapValue().GetFields()["documents"]
	if diff := cmp.Diff(wantDoc, gotDoc, protocmp.Transform()); diff != "" {
		t.Errorf("document frame mismatch after caller mutation (-want +got):\n%s", diff)
	}

	rangeFrame := &RangeWindowFrame{Preceding: 3, Following: 4, Unit: "hour"}
	rangePipeline := client.Pipeline().Collection("books").
		AddWindowFields(WindowFields(CountAll().As("c")), WithAddWindowFieldsFrame(rangeFrame))
	rangeFrame.Preceding = 99
	rangeFrame.Following = 99
	rangeFrame.Unit = "year"
	rangePb, err := rangePipeline.toProto()
	if err != nil {
		t.Fatalf("range frame toProto() unexpected error: %v", err)
	}
	wantRange := &pb.Value{ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{Fields: map[string]*pb.Value{
		"preceding": {ValueType: &pb.Value_IntegerValue{IntegerValue: 3}},
		"following": {ValueType: &pb.Value_IntegerValue{IntegerValue: 4}},
		"unit":      {ValueType: &pb.Value_StringValue{StringValue: "hour"}},
	}}}}
	gotRange := rangePb.Stages[1].GetArgs()[0].GetMapValue().GetFields()["range"]
	if diff := cmp.Diff(wantRange, gotRange, protocmp.Transform()); diff != "" {
		t.Errorf("range frame mismatch after caller mutation (-want +got):\n%s", diff)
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
	var nilDocFrame *DocumentWindowFrame
	var nilRangeFrame *RangeWindowFrame
	var nilBaseAgg *baseAggregateFunction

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
			name:     "nil_frame",
			pipeline: client.Pipeline().Collection("books").AddWindowFields(WindowFields(CountAll().As("c")), WithAddWindowFieldsFrame(nil)),
			wantErr:  "window frame cannot be nil",
		},
		{
			name: "nil_frame_overrides_prior_frame",
			pipeline: client.Pipeline().Collection("books").AddWindowFields(
				WindowFields(CountAll().As("c")),
				WithAddWindowFieldsFrame(DocumentWindowFrame{Preceding: 1, Following: 1}),
				WithAddWindowFieldsFrame(nil),
			),
			wantErr: "window frame cannot be nil",
		},
		{
			name:     "typed_nil_document_frame",
			pipeline: client.Pipeline().Collection("books").AddWindowFields(WindowFields(CountAll().As("c")), WithAddWindowFieldsFrame(nilDocFrame)),
			wantErr:  "window frame cannot be nil",
		},
		{
			name:     "typed_nil_range_frame",
			pipeline: client.Pipeline().Collection("books").AddWindowFields(WindowFields(CountAll().As("c")), WithAddWindowFieldsFrame(nilRangeFrame)),
			wantErr:  "window frame cannot be nil",
		},
		{
			name:     "document_frame_missing_preceding",
			pipeline: client.Pipeline().Collection("books").AddWindowFields(WindowFields(CountAll().As("c")), WithAddWindowFieldsFrame(DocumentWindowFrame{Following: WindowBoundCurrent})),
			wantErr:  "DocumentWindowFrame Preceding bound is required",
		},
		{
			name:     "document_frame_missing_following",
			pipeline: client.Pipeline().Collection("books").AddWindowFields(WindowFields(CountAll().As("c")), WithAddWindowFieldsFrame(DocumentWindowFrame{Preceding: WindowBoundCurrent})),
			wantErr:  "DocumentWindowFrame Following bound is required",
		},
		{
			name:     "range_frame_missing_preceding",
			pipeline: client.Pipeline().Collection("books").AddWindowFields(WindowFields(CountAll().As("c")), WithAddWindowFieldsFrame(RangeWindowFrame{Following: WindowBoundCurrent})),
			wantErr:  "RangeWindowFrame Preceding bound is required",
		},
		{
			name:     "range_frame_missing_following",
			pipeline: client.Pipeline().Collection("books").AddWindowFields(WindowFields(CountAll().As("c")), WithAddWindowFieldsFrame(RangeWindowFrame{Preceding: WindowBoundCurrent})),
			wantErr:  "RangeWindowFrame Following bound is required",
		},
		{
			name:     "document_frame_raw_string_bound",
			pipeline: client.Pipeline().Collection("books").AddWindowFields(WindowFields(CountAll().As("c")), WithAddWindowFieldsFrame(DocumentWindowFrame{Preceding: "current", Following: WindowBoundCurrent})),
			wantErr:  "got string",
		},
		{
			name:     "range_frame_raw_string_bound",
			pipeline: client.Pipeline().Collection("books").AddWindowFields(WindowFields(CountAll().As("c")), WithAddWindowFieldsFrame(RangeWindowFrame{Preceding: WindowBoundUnbounded, Following: "current"})),
			wantErr:  "got string",
		},
		{
			name:     "document_frame_float64_bound",
			pipeline: client.Pipeline().Collection("books").AddWindowFields(WindowFields(CountAll().As("c")), WithAddWindowFieldsFrame(DocumentWindowFrame{Preceding: 1.5, Following: 0})),
			wantErr:  "got float64",
		},
		{
			name:     "document_frame_float32_bound",
			pipeline: client.Pipeline().Collection("books").AddWindowFields(WindowFields(CountAll().As("c")), WithAddWindowFieldsFrame(DocumentWindowFrame{Preceding: 0, Following: float32(1.5)})),
			wantErr:  "got float32",
		},
		{
			name:     "document_frame_uint_bound",
			pipeline: client.Pipeline().Collection("books").AddWindowFields(WindowFields(CountAll().As("c")), WithAddWindowFieldsFrame(DocumentWindowFrame{Preceding: uint(1), Following: 0})),
			wantErr:  "got uint",
		},
		{
			name:     "range_frame_uint64_bound",
			pipeline: client.Pipeline().Collection("books").AddWindowFields(WindowFields(CountAll().As("c")), WithAddWindowFieldsFrame(RangeWindowFrame{Preceding: uint64(1), Following: 0})),
			wantErr:  "got uint64",
		},
		{
			name:     "range_frame_bool_bound",
			pipeline: client.Pipeline().Collection("books").AddWindowFields(WindowFields(CountAll().As("c")), WithAddWindowFieldsFrame(RangeWindowFrame{Preceding: true, Following: 0})),
			wantErr:  "got bool",
		},
		{
			name:     "document_frame_typed_nil_expression_bound",
			pipeline: client.Pipeline().Collection("books").AddWindowFields(WindowFields(CountAll().As("c")), WithAddWindowFieldsFrame(DocumentWindowFrame{Preceding: nilFieldExpr, Following: 0})),
			wantErr:  "DocumentWindowFrame Preceding bound expression cannot be nil",
		},
		{
			name:     "range_frame_typed_nil_expression_bound",
			pipeline: client.Pipeline().Collection("books").AddWindowFields(WindowFields(CountAll().As("c")), WithAddWindowFieldsFrame(RangeWindowFrame{Preceding: 0, Following: nilFieldExpr})),
			wantErr:  "RangeWindowFrame Following bound expression cannot be nil",
		},
		{
			name:     "document_frame_invalid_expression_bound",
			pipeline: client.Pipeline().Collection("books").AddWindowFields(WindowFields(CountAll().As("c")), WithAddWindowFieldsFrame(DocumentWindowFrame{Preceding: FieldOf("a..b"), Following: 0})),
			wantErr:  "error converting DocumentWindowFrame Preceding bound to proto",
		},
		{
			name:     "range_frame_invalid_expression_bound",
			pipeline: client.Pipeline().Collection("books").AddWindowFields(WindowFields(CountAll().As("c")), WithAddWindowFieldsFrame(RangeWindowFrame{Preceding: 0, Following: FieldOf("a..b")})),
			wantErr:  "error converting RangeWindowFrame Following bound to proto",
		},
		{
			name:     "over_nil_frame",
			pipeline: client.Pipeline().Collection("books").AddWindowFields(WindowFields(Sum("price").Over(nil).As("s"))),
			wantErr:  `error converting window function for alias "s" to proto: firestore: window frame cannot be nil`,
		},
		{
			name:     "over_typed_nil_document_frame",
			pipeline: client.Pipeline().Collection("books").AddWindowFields(WindowFields(Sum("price").Over(nilDocFrame).As("s"))),
			wantErr:  "window frame cannot be nil",
		},
		{
			name:     "over_typed_nil_range_frame",
			pipeline: client.Pipeline().Collection("books").AddWindowFields(WindowFields(Sum("price").Over(nilRangeFrame).As("s"))),
			wantErr:  "window frame cannot be nil",
		},
		{
			name:     "over_invalid_frame",
			pipeline: client.Pipeline().Collection("books").AddWindowFields(WindowFields(Sum("price").Over(DocumentWindowFrame{Preceding: "current", Following: 0}).As("s"))),
			wantErr:  "got string",
		},
		{
			name:     "over_missing_frame_bound",
			pipeline: client.Pipeline().Collection("books").AddWindowFields(WindowFields(Sum("price").Over(RangeWindowFrame{Preceding: 1}).As("s"))),
			wantErr:  "RangeWindowFrame Following bound is required",
		},
		{
			name:     "over_propagated_aggregate_error",
			pipeline: client.Pipeline().Collection("books").AddWindowFields(WindowFields(Sum(123).Over(DocumentWindowFrame{Preceding: 1, Following: 1}).As("s"))),
			wantErr:  `error converting window function for alias "s" to proto: firestore: invalid type for parameter 'value' for sum`,
		},
		{
			name:     "over_nil_base_aggregate",
			pipeline: client.Pipeline().Collection("books").AddWindowFields(WindowFields(nilBaseAgg.Over(DocumentWindowFrame{Preceding: 1, Following: 1}).As("s"))),
			wantErr:  "aggregate function cannot be nil",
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
