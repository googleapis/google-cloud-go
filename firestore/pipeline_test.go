// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package firestore

import (
	"context"
	"io"
	"testing"

	pb "cloud.google.com/go/firestore/apiv1/firestorepb"
	"github.com/google/go-cmp/cmp"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/testing/protocmp"
)

// mockExecutePipelineClient is a mock implementation of pb.Firestore_ExecutePipelineClient.
type mockExecutePipelineClient struct {
	pb.Firestore_ExecutePipelineClient // Embed for forward compatibility
	RecvResponses                      []*pb.ExecutePipelineResponse
	RecvErrors                         []error
	RecvIdx                            int
	CloseSendErr                       error
	HeaderVal                          metadata.MD
	TrailerVal                         metadata.MD
	ContextVal                         context.Context
	SendHeaderVal                      metadata.MD
}

func (m *mockExecutePipelineClient) Recv() (*pb.ExecutePipelineResponse, error) {
	if m.ContextVal != nil && m.ContextVal.Err() != nil {
		return nil, m.ContextVal.Err()
	}
	if m.RecvIdx < len(m.RecvResponses) || m.RecvIdx < len(m.RecvErrors) {
		var resp *pb.ExecutePipelineResponse
		var err error
		if m.RecvIdx < len(m.RecvResponses) {
			resp = m.RecvResponses[m.RecvIdx]
		}
		if m.RecvIdx < len(m.RecvErrors) {
			err = m.RecvErrors[m.RecvIdx]
		}
		m.RecvIdx++
		return resp, err
	}
	return nil, io.EOF
}
func (m *mockExecutePipelineClient) CloseSend() error             { return m.CloseSendErr }
func (m *mockExecutePipelineClient) Header() (metadata.MD, error) { return m.HeaderVal, nil }
func (m *mockExecutePipelineClient) Trailer() metadata.MD         { return m.TrailerVal }
func (m *mockExecutePipelineClient) Context() context.Context     { return m.ContextVal }
func (m *mockExecutePipelineClient) SendHeader(md metadata.MD) error {
	m.SendHeaderVal = md
	return nil
}
func (m *mockExecutePipelineClient) SetHeader(md metadata.MD) error { return nil }
func (m *mockExecutePipelineClient) SetTrailer(md metadata.MD)      {}
func (m *mockExecutePipelineClient) SendMsg(i any) error            { return nil }
func (m *mockExecutePipelineClient) RecvMsg(i any) error            { return nil }

// Test helper to create a minimal Client for non-RPC tests
func newTestClient() *Client {
	return &Client{
		projectID:  "test-project",
		databaseID: "test-db",
	}
}

func TestPipeline_Search(t *testing.T) {
	client := newTestClient()
	ps := &PipelineSource{client: client}
	p := ps.Collection("items").Search(
		WithSearchQuery("waffles"),
		WithSearchSort(Descending(Score())),
		WithSearchRetrievalDepth(10),
		WithSearchLimit(5),
		WithSearchOffset(2),
		WithSearchLanguageCode("en"),
	)

	proto, err := p.toProto()
	if err != nil {
		t.Fatalf("toProto: %v", err)
	}

	stages := proto.GetStages()
	if len(stages) != 2 {
		t.Fatalf("expected 2 stages, got %d", len(stages))
	}

	if stages[0].Name != "collection" {
		t.Errorf("expected stage 0 to be collection, got %s", stages[0].Name)
	}

	searchStage := stages[1]
	if searchStage.Name != "search" {
		t.Errorf("expected stage 1 to be search, got %s", searchStage.Name)
	}

	queryExpr, err := DocumentMatches("waffles").toProto()
	if err != nil {
		t.Fatalf("failed to proto document matches: %v", err)
	}

	scoreExpr, err := Score().toProto()
	if err != nil {
		t.Fatalf("failed to proto score: %v", err)
	}

	wantSearchStage := &pb.Pipeline_Stage{
		Name: "search",
		Args: []*pb.Value{},
		Options: map[string]*pb.Value{
			"query":           queryExpr,
			"retrieval_depth": {ValueType: &pb.Value_IntegerValue{IntegerValue: 10}},
			"limit":           {ValueType: &pb.Value_IntegerValue{IntegerValue: 5}},
			"offset":          {ValueType: &pb.Value_IntegerValue{IntegerValue: 2}},
			"language_code":   {ValueType: &pb.Value_StringValue{StringValue: "en"}},
			"sort": {
				ValueType: &pb.Value_ArrayValue{
					ArrayValue: &pb.ArrayValue{
						Values: []*pb.Value{
							{
								ValueType: &pb.Value_MapValue{
									MapValue: &pb.MapValue{
										Fields: map[string]*pb.Value{
											"direction": {
												ValueType: &pb.Value_StringValue{StringValue: "descending"},
											},
											"expression": scoreExpr,
										},
									},
								},
							},
						},
					},
				},
			},
		},
	}

	if diff := cmp.Diff(wantSearchStage, searchStage, protocmp.Transform()); diff != "" {
		t.Errorf("toProto() mismatch for search stage (-want +got):\n%s", diff)
	}
}

func TestPipeline_Limit(t *testing.T) {
	client := newTestClient()
	ps := &PipelineSource{client: client}
	p := ps.Collection("users").Limit(10)

	if p.err != nil {
		t.Fatalf("Pipeline.Limit() returned error: %v", p.err)
	}
	if len(p.stages) != 2 {
		t.Fatalf("Expected 2 stages, got %d", len(p.stages))
	}

	req, err := p.toExecutePipelineRequest()
	if err != nil {
		t.Fatalf("p.toExecutePipelineRequest() failed: %v", err)
	}

	stages := req.GetStructuredPipeline().GetPipeline().GetStages()
	if len(stages) != 2 {
		t.Fatalf("Expected 2 stages in proto, got %d", len(stages))
	}

	wantLimitStage := &pb.Pipeline_Stage{
		Name: "limit",
		Args: []*pb.Value{{ValueType: &pb.Value_IntegerValue{IntegerValue: 10}}},
	}
	if diff := cmp.Diff(wantLimitStage, stages[1], protocmp.Transform()); diff != "" {
		t.Errorf("toExecutePipelineRequest() mismatch for limit stage (-want +got):\n%s", diff)
	}
}

func TestPipeline_ToExecutePipelineRequest(t *testing.T) {
	client := newTestClient()
	ps := &PipelineSource{client: client}
	p := ps.Collection("items").Limit(5)

	req, err := p.toExecutePipelineRequest()
	if err != nil {
		t.Fatalf("toExecutePipelineRequest: %v", err)
	}

	if req.GetDatabase() != "projects/test-project/databases/test-db" {
		t.Errorf("req.GetDatabase: got %s, want %s", req.GetDatabase(), "projects/test-project/databases/test-db")
	}

	pipelineProto := req.GetStructuredPipeline().GetPipeline()
	if pipelineProto == nil {
		t.Fatal("StructuredPipeline.Pipeline is nil")
	}

	stagesProto := pipelineProto.GetStages()
	if len(stagesProto) != 2 {
		t.Fatalf("stages: got %d want 2", len(stagesProto))
	}

	// Check collection stage
	wantCollStage := &pb.Pipeline_Stage{
		Name: "collection",
		Args: []*pb.Value{{ValueType: &pb.Value_ReferenceValue{ReferenceValue: "/items"}}},
	}
	if diff := cmp.Diff(wantCollStage, stagesProto[0], protocmp.Transform()); diff != "" {
		t.Errorf("Collection stage mismatch (-want +got):\n%s", diff)
	}

	// Check limit stage
	wantLimitStage := &pb.Pipeline_Stage{
		Name: "limit",
		Args: []*pb.Value{{ValueType: &pb.Value_IntegerValue{IntegerValue: 5}}},
	}
	if diff := cmp.Diff(wantLimitStage, stagesProto[1], protocmp.Transform()); diff != "" {
		t.Errorf("Limit stage mismatch (-want +got):\n%s", diff)
	}
}

func TestPipeline_Sort(t *testing.T) {
	client := newTestClient()
	ps := &PipelineSource{client: client}
	p := ps.Collection("users").Sort(Orders(Ordering{Expr: FieldOf("age"), Direction: OrderingDesc}))

	req, err := p.toExecutePipelineRequest()
	if err != nil {
		t.Fatalf("p.toExecutePipelineRequest() failed: %v", err)
	}

	stages := req.GetStructuredPipeline().GetPipeline().GetStages()
	if len(stages) != 2 {
		t.Fatalf("Expected 2 stages in proto, got %d", len(stages))
	}

	wantSortStage := &pb.Pipeline_Stage{
		Name: "sort",
		Args: []*pb.Value{
			{
				ValueType: &pb.Value_MapValue{
					MapValue: &pb.MapValue{
						Fields: map[string]*pb.Value{
							"expression": {ValueType: &pb.Value_FieldReferenceValue{FieldReferenceValue: "age"}},
							"direction":  {ValueType: &pb.Value_StringValue{StringValue: "descending"}},
						},
					},
				},
			},
		},
	}
	if diff := cmp.Diff(wantSortStage, stages[1], protocmp.Transform()); diff != "" {
		t.Errorf("toExecutePipelineRequest() mismatch for sort stage (-want +got):\n%s", diff)
	}
}

func TestPipeline_Offset(t *testing.T) {
	client := newTestClient()
	ps := &PipelineSource{client: client}
	p := ps.Collection("users").Offset(20)

	req, err := p.toExecutePipelineRequest()
	if err != nil {
		t.Fatalf("p.toExecutePipelineRequest() failed: %v", err)
	}

	stages := req.GetStructuredPipeline().GetPipeline().GetStages()
	if len(stages) != 2 {
		t.Fatalf("Expected 2 stages in proto, got %d", len(stages))
	}

	wantOffsetStage := &pb.Pipeline_Stage{
		Name: "offset",
		Args: []*pb.Value{{ValueType: &pb.Value_IntegerValue{IntegerValue: 20}}},
	}
	if diff := cmp.Diff(wantOffsetStage, stages[1], protocmp.Transform()); diff != "" {
		t.Errorf("toExecutePipelineRequest() mismatch for offset stage (-want +got):\n%s", diff)
	}
}

func TestPipeline_Select(t *testing.T) {
	client := newTestClient()
	ps := &PipelineSource{client: client}
	p := ps.Collection("users").Select(Fields("name", FieldOf("age"), Add(FieldOf("score"), 10).As("new_score")))

	req, err := p.toExecutePipelineRequest()
	if err != nil {
		t.Fatalf("p.toExecutePipelineRequest() failed: %v", err)
	}

	stages := req.GetStructuredPipeline().GetPipeline().GetStages()
	if len(stages) != 2 {
		t.Fatalf("Expected 2 stages in proto, got %d", len(stages))
	}

	wantSelectStage := &pb.Pipeline_Stage{
		Name: "select",
		Args: []*pb.Value{
			{ValueType: &pb.Value_MapValue{
				MapValue: &pb.MapValue{
					Fields: map[string]*pb.Value{
						"name": {ValueType: &pb.Value_FieldReferenceValue{FieldReferenceValue: "name"}},
						"age":  {ValueType: &pb.Value_FieldReferenceValue{FieldReferenceValue: "age"}},
						"new_score": {ValueType: &pb.Value_FunctionValue{FunctionValue: &pb.Function{
							Name: "add",
							Args: []*pb.Value{
								{ValueType: &pb.Value_FieldReferenceValue{FieldReferenceValue: "score"}},
								{ValueType: &pb.Value_IntegerValue{IntegerValue: 10}},
							},
						}}},
					},
				},
			}},
		},
	}
	if diff := cmp.Diff(wantSelectStage, stages[1], protocmp.Transform()); diff != "" {
		t.Errorf("toExecutePipelineRequest() mismatch for select stage (-want +got):\n%s", diff)
	}
}

func TestPipeline_AddFields(t *testing.T) {
	client := newTestClient()
	ps := &PipelineSource{client: client}
	p := ps.Collection("users").AddFields(Selectables(Add(FieldOf("score"), 10).As("new_score")))

	req, err := p.toExecutePipelineRequest()
	if err != nil {
		t.Fatalf("p.toExecutePipelineRequest() failed: %v", err)
	}

	stages := req.GetStructuredPipeline().GetPipeline().GetStages()
	if len(stages) != 2 {
		t.Fatalf("Expected 2 stages in proto, got %d", len(stages))
	}

	wantAddFieldsStage := &pb.Pipeline_Stage{
		Name: "add_fields",
		Args: []*pb.Value{
			{ValueType: &pb.Value_MapValue{
				MapValue: &pb.MapValue{
					Fields: map[string]*pb.Value{
						"new_score": {ValueType: &pb.Value_FunctionValue{FunctionValue: &pb.Function{
							Name: "add",
							Args: []*pb.Value{
								{ValueType: &pb.Value_FieldReferenceValue{FieldReferenceValue: "score"}},
								{ValueType: &pb.Value_IntegerValue{IntegerValue: 10}},
							},
						}}},
					},
				},
			}},
		},
	}
	if diff := cmp.Diff(wantAddFieldsStage, stages[1], protocmp.Transform()); diff != "" {
		t.Errorf("toExecutePipelineRequest() mismatch for addFields stage (-want +got):\n%s", diff)
	}
}

func TestPipeline_Where(t *testing.T) {
	client := newTestClient()
	ps := &PipelineSource{client: client}
	p := ps.Collection("users").Where(Equal(FieldOf("age"), 30))

	req, err := p.toExecutePipelineRequest()
	if err != nil {
		t.Fatalf("p.toExecutePipelineRequest() failed: %v", err)
	}

	stages := req.GetStructuredPipeline().GetPipeline().GetStages()
	if len(stages) != 2 {
		t.Fatalf("Expected 2 stages in proto, got %d", len(stages))
	}

	wantWhereStage := &pb.Pipeline_Stage{
		Name: "where",
		Args: []*pb.Value{
			{ValueType: &pb.Value_FunctionValue{FunctionValue: &pb.Function{
				Name: "equal",
				Args: []*pb.Value{
					{ValueType: &pb.Value_FieldReferenceValue{FieldReferenceValue: "age"}},
					{ValueType: &pb.Value_IntegerValue{IntegerValue: 30}},
				},
			}}},
		},
	}
	if diff := cmp.Diff(wantWhereStage, stages[1], protocmp.Transform()); diff != "" {
		t.Errorf("toExecutePipelineRequest() mismatch for where stage (-want +got):\n%s", diff)
	}
}

func TestPipeline_Aggregate(t *testing.T) {
	client := newTestClient()
	ps := &PipelineSource{client: client}
	p := ps.Collection("users").Aggregate(Accumulators(Sum("age").As("total_age")))

	req, err := p.toExecutePipelineRequest()
	if err != nil {
		t.Fatalf("p.toExecutePipelineRequest() failed: %v", err)
	}

	stages := req.GetStructuredPipeline().GetPipeline().GetStages()
	if len(stages) != 2 {
		t.Fatalf("Expected 2 stages in proto, got %d", len(stages))
	}

	wantAggregateStage := &pb.Pipeline_Stage{
		Name: "aggregate",
		Args: []*pb.Value{
			{ValueType: &pb.Value_MapValue{
				MapValue: &pb.MapValue{
					Fields: map[string]*pb.Value{
						"total_age": {ValueType: &pb.Value_FunctionValue{FunctionValue: &pb.Function{
							Name: "sum",
							Args: []*pb.Value{
								{ValueType: &pb.Value_FieldReferenceValue{FieldReferenceValue: "age"}},
							},
						}}},
					},
				},
			}},
			{ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{}}},
		},
	}
	if diff := cmp.Diff(wantAggregateStage, stages[1], protocmp.Transform()); diff != "" {
		t.Errorf("toExecutePipelineRequest() mismatch for aggregate stage (-want +got):\n%s", diff)
	}
}

func TestPipeline_AggregateWith(t *testing.T) {
	client := newTestClient()
	ps := &PipelineSource{client: client}
	p := ps.Collection("books").Aggregate(Accumulators(Average("rating").As("avg_rating")), WithAggregateGroups("genre"))

	req, err := p.toExecutePipelineRequest()
	if err != nil {
		t.Fatalf("p.toExecutePipelineRequest() failed: %v", err)
	}

	stages := req.GetStructuredPipeline().GetPipeline().GetStages()
	if len(stages) != 2 {
		t.Fatalf("Expected 2 stages in proto, got %d", len(stages))
	}

	wantAggregateStage := &pb.Pipeline_Stage{
		Name: "aggregate",
		Args: []*pb.Value{
			{ValueType: &pb.Value_MapValue{
				MapValue: &pb.MapValue{
					Fields: map[string]*pb.Value{
						"avg_rating": {ValueType: &pb.Value_FunctionValue{FunctionValue: &pb.Function{
							Name: "average",
							Args: []*pb.Value{
								{ValueType: &pb.Value_FieldReferenceValue{FieldReferenceValue: "rating"}},
							},
						}}},
					},
				},
			}},
			{ValueType: &pb.Value_MapValue{
				MapValue: &pb.MapValue{
					Fields: map[string]*pb.Value{
						"genre": {ValueType: &pb.Value_FieldReferenceValue{FieldReferenceValue: "genre"}},
					},
				},
			}},
		},
	}
	if diff := cmp.Diff(wantAggregateStage, stages[1], protocmp.Transform()); diff != "" {
		t.Errorf("toExecutePipelineRequest() mismatch for aggregate stage (-want +got):\n%s", diff)
	}
}

func TestPipeline_CreateFromQuery(t *testing.T) {
	client := newTestClient()
	ps := &PipelineSource{client: client}
	coll := client.Collection("users")

	// CreateFromQuery should now accept CollectionRef
	p := ps.CreateFromQuery(coll)

	if p.err != nil {
		t.Fatalf("CreateFromQuery returned error: %v", p.err)
	}

	req, err := p.toExecutePipelineRequest()
	if err != nil {
		t.Fatalf("p.toExecutePipelineRequest() failed: %v", err)
	}

	stages := req.GetStructuredPipeline().GetPipeline().GetStages()
	// Should have 2 stages: collection and sort by __name__
	if len(stages) != 2 {
		t.Fatalf("Expected 2 stages in proto, got %d: %v", len(stages), stages)
	}

	wantCollStage := &pb.Pipeline_Stage{
		Name: "collection",
		Args: []*pb.Value{{ValueType: &pb.Value_ReferenceValue{ReferenceValue: "/users"}}},
	}
	if diff := cmp.Diff(wantCollStage, stages[0], protocmp.Transform()); diff != "" {
		t.Errorf("toExecutePipelineRequest() mismatch for collection stage (-want +got):\n%s", diff)
	}

	wantSortStage := &pb.Pipeline_Stage{
		Name: "sort",
		Args: []*pb.Value{{ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{Fields: map[string]*pb.Value{
			"direction":  {ValueType: &pb.Value_StringValue{StringValue: "ascending"}},
			"expression": {ValueType: &pb.Value_FieldReferenceValue{FieldReferenceValue: "__name__"}},
		}}}}},
	}
	if diff := cmp.Diff(wantSortStage, stages[1], protocmp.Transform()); diff != "" {
		t.Errorf("toExecutePipelineRequest() mismatch for sort stage (-want +got):\n%s", diff)
	}
}

func TestPipeline_Update(t *testing.T) {
	client := newTestClient()
	ps := &PipelineSource{client: client}
	p := ps.Collection("users").Update(WithUpdateTransformations(ConstantOf("Active").As("status")))

	req, err := p.toExecutePipelineRequest()
	if err != nil {
		t.Fatalf("p.toExecutePipelineRequest() failed: %v", err)
	}

	stages := req.GetStructuredPipeline().GetPipeline().GetStages()
	if len(stages) != 2 {
		t.Fatalf("Expected 2 stages in proto, got %d", len(stages))
	}

	wantUpdateStage := &pb.Pipeline_Stage{
		Name: "update",
		Args: []*pb.Value{
			{ValueType: &pb.Value_MapValue{
				MapValue: &pb.MapValue{
					Fields: map[string]*pb.Value{
						"status": {ValueType: &pb.Value_StringValue{StringValue: "Active"}},
					},
				},
			}},
		},
	}
	if diff := cmp.Diff(wantUpdateStage, stages[1], protocmp.Transform()); diff != "" {
		t.Errorf("toExecutePipelineRequest() mismatch for update stage (-want +got):\n%s", diff)
	}
}

func TestPipeline_Update_Empty(t *testing.T) {
	client := newTestClient()
	ps := &PipelineSource{client: client}
	p := ps.Collection("users").Update()

	req, err := p.toExecutePipelineRequest()
	if err != nil {
		t.Fatalf("p.toExecutePipelineRequest() failed: %v", err)
	}

	stages := req.GetStructuredPipeline().GetPipeline().GetStages()
	if len(stages) != 2 {
		t.Fatalf("Expected 2 stages in proto, got %d", len(stages))
	}

	wantUpdateStage := &pb.Pipeline_Stage{
		Name: "update",
		Args: []*pb.Value{
			{ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{}}},
		},
	}
	if diff := cmp.Diff(wantUpdateStage, stages[1], protocmp.Transform()); diff != "" {
		t.Errorf("toExecutePipelineRequest() mismatch for update stage (empty args) (-want +got):\n%s", diff)
	}
}

func TestPipeline_Delete(t *testing.T) {
	client := newTestClient()
	ps := &PipelineSource{client: client}
	p := ps.Collection("users").Delete()

	req, err := p.toExecutePipelineRequest()
	if err != nil {
		t.Fatalf("p.toExecutePipelineRequest() failed: %v", err)
	}

	stages := req.GetStructuredPipeline().GetPipeline().GetStages()
	if len(stages) != 2 {
		t.Fatalf("Expected 2 stages in proto, got %d", len(stages))
	}

	wantDeleteStage := &pb.Pipeline_Stage{
		Name: "delete",
		Args: []*pb.Value{},
	}
	if diff := cmp.Diff(wantDeleteStage, stages[1], protocmp.Transform()); diff != "" {
		t.Errorf("toExecutePipelineRequest() mismatch for delete stage (-want +got):\n%s", diff)
	}
}

func TestPipeline_Update_RawOptions(t *testing.T) {
	client := newTestClient()
	ps := &PipelineSource{client: client}
	p := ps.Collection("users").Update(RawOptions{"foo": "bar"})

	req, err := p.toExecutePipelineRequest()
	if err != nil {
		t.Fatalf("p.toExecutePipelineRequest() failed: %v", err)
	}

	stages := req.GetStructuredPipeline().GetPipeline().GetStages()
	if len(stages) != 2 {
		t.Fatalf("Expected 2 stages in proto, got %d", len(stages))
	}

	wantUpdateStage := &pb.Pipeline_Stage{
		Name: "update",
		Args: []*pb.Value{
			{ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{}}},
		},
		Options: map[string]*pb.Value{
			"foo": {ValueType: &pb.Value_StringValue{StringValue: "bar"}},
		},
	}
	if diff := cmp.Diff(wantUpdateStage, stages[1], protocmp.Transform()); diff != "" {
		t.Errorf("toExecutePipelineRequest() mismatch for update stage with RawOptions (-want +got):\n%s", diff)
	}
}

func TestPipeline_Delete_RawOptions(t *testing.T) {
	client := newTestClient()
	ps := &PipelineSource{client: client}
	p := ps.Collection("users").Delete(RawOptions{"foo": "bar"})

	req, err := p.toExecutePipelineRequest()
	if err != nil {
		t.Fatalf("p.toExecutePipelineRequest() failed: %v", err)
	}

	stages := req.GetStructuredPipeline().GetPipeline().GetStages()
	if len(stages) != 2 {
		t.Fatalf("Expected 2 stages in proto, got %d", len(stages))
	}

	wantDeleteStage := &pb.Pipeline_Stage{
		Name: "delete",
		Args: []*pb.Value{},
		Options: map[string]*pb.Value{
			"foo": {ValueType: &pb.Value_StringValue{StringValue: "bar"}},
		},
	}
	if diff := cmp.Diff(wantDeleteStage, stages[1], protocmp.Transform()); diff != "" {
		t.Errorf("toExecutePipelineRequest() mismatch for delete stage with RawOptions (-want +got):\n%s", diff)
	}
}

func TestPipeline_Insert_Empty(t *testing.T) {
	client := newTestClient()
	ps := &PipelineSource{client: client}
	p := ps.Collection("users").Insert()

	req, err := p.toExecutePipelineRequest()
	if err != nil {
		t.Fatalf("p.toExecutePipelineRequest() failed: %v", err)
	}

	stages := req.GetStructuredPipeline().GetPipeline().GetStages()
	if len(stages) != 2 {
		t.Fatalf("Expected 2 stages in proto, got %d", len(stages))
	}

	wantInsertStage := &pb.Pipeline_Stage{
		Name: "insert",
		Args: []*pb.Value{},
	}
	if diff := cmp.Diff(wantInsertStage, stages[1], protocmp.Transform()); diff != "" {
		t.Errorf("toExecutePipelineRequest() mismatch for insert stage (-want +got):\n%s", diff)
	}
}

func TestPipeline_Insert_WithOptions(t *testing.T) {
	client := newTestClient()
	ps := &PipelineSource{client: client}
	p := ps.Collection("users").Insert(
		WithInsertCollection("users/123/archive"),
		WithInsertDocumentIDExpression(ConstantOf("doc-1")),
	)

	req, err := p.toExecutePipelineRequest()
	if err != nil {
		t.Fatalf("p.toExecutePipelineRequest() failed: %v", err)
	}

	stages := req.GetStructuredPipeline().GetPipeline().GetStages()
	if len(stages) != 2 {
		t.Fatalf("Expected 2 stages in proto, got %d", len(stages))
	}

	wantInsertStage := &pb.Pipeline_Stage{
		Name: "insert",
		Args: []*pb.Value{},
		Options: map[string]*pb.Value{
			"collection":  {ValueType: &pb.Value_ReferenceValue{ReferenceValue: "/users/123/archive"}},
			"document_id": {ValueType: &pb.Value_StringValue{StringValue: "doc-1"}},
		},
	}
	if diff := cmp.Diff(wantInsertStage, stages[1], protocmp.Transform()); diff != "" {
		t.Errorf("toExecutePipelineRequest() mismatch for insert stage with options (-want +got):\n%s", diff)
	}
}

func TestPipeline_Insert_RawOptions(t *testing.T) {
	client := newTestClient()
	ps := &PipelineSource{client: client}
	p := ps.Collection("users").Insert(
		WithInsertCollection("archive"),
		RawOptions{"foo": "bar"},
	)

	req, err := p.toExecutePipelineRequest()
	if err != nil {
		t.Fatalf("p.toExecutePipelineRequest() failed: %v", err)
	}

	stages := req.GetStructuredPipeline().GetPipeline().GetStages()
	if len(stages) != 2 {
		t.Fatalf("Expected 2 stages in proto, got %d", len(stages))
	}

	wantInsertStage := &pb.Pipeline_Stage{
		Name: "insert",
		Args: []*pb.Value{},
		Options: map[string]*pb.Value{
			"collection": {ValueType: &pb.Value_ReferenceValue{ReferenceValue: "/archive"}},
			"foo":        {ValueType: &pb.Value_StringValue{StringValue: "bar"}},
		},
	}
	if diff := cmp.Diff(wantInsertStage, stages[1], protocmp.Transform()); diff != "" {
		t.Errorf("toExecutePipelineRequest() mismatch for insert stage with RawOptions (-want +got):\n%s", diff)
	}
}

func TestPipeline_Upsert_Empty(t *testing.T) {
	client := newTestClient()
	ps := &PipelineSource{client: client}
	p := ps.Collection("users").Upsert()

	req, err := p.toExecutePipelineRequest()
	if err != nil {
		t.Fatalf("p.toExecutePipelineRequest() failed: %v", err)
	}

	stages := req.GetStructuredPipeline().GetPipeline().GetStages()
	if len(stages) != 2 {
		t.Fatalf("Expected 2 stages in proto, got %d", len(stages))
	}

	wantUpsertStage := &pb.Pipeline_Stage{
		Name: "upsert",
		Args: []*pb.Value{
			{ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{}}},
		},
	}
	if diff := cmp.Diff(wantUpsertStage, stages[1], protocmp.Transform()); diff != "" {
		t.Errorf("toExecutePipelineRequest() mismatch for upsert stage (empty args) (-want +got):\n%s", diff)
	}
}

func TestPipeline_Upsert_WithOptions(t *testing.T) {
	client := newTestClient()
	ps := &PipelineSource{client: client}
	p := ps.Collection("users").Upsert(
		WithUpsertCollection("archive"),
		WithUpsertDocumentIDExpression(FieldOf("custom_id")),
		WithUpsertAdditionalFields(ConstantOf("Active").As("status")),
	)

	req, err := p.toExecutePipelineRequest()
	if err != nil {
		t.Fatalf("p.toExecutePipelineRequest() failed: %v", err)
	}

	stages := req.GetStructuredPipeline().GetPipeline().GetStages()
	if len(stages) != 2 {
		t.Fatalf("Expected 2 stages in proto, got %d", len(stages))
	}

	wantUpsertStage := &pb.Pipeline_Stage{
		Name: "upsert",
		Args: []*pb.Value{
			{ValueType: &pb.Value_MapValue{
				MapValue: &pb.MapValue{
					Fields: map[string]*pb.Value{
						"status": {ValueType: &pb.Value_StringValue{StringValue: "Active"}},
					},
				},
			}},
		},
		Options: map[string]*pb.Value{
			"collection":  {ValueType: &pb.Value_ReferenceValue{ReferenceValue: "/archive"}},
			"document_id": {ValueType: &pb.Value_FieldReferenceValue{FieldReferenceValue: "custom_id"}},
		},
	}
	if diff := cmp.Diff(wantUpsertStage, stages[1], protocmp.Transform()); diff != "" {
		t.Errorf("toExecutePipelineRequest() mismatch for upsert stage with options (-want +got):\n%s", diff)
	}
}

func TestPipeline_Upsert_RawOptions(t *testing.T) {
	client := newTestClient()
	ps := &PipelineSource{client: client}
	p := ps.Collection("users").Upsert(RawOptions{"foo": "bar"})

	req, err := p.toExecutePipelineRequest()
	if err != nil {
		t.Fatalf("p.toExecutePipelineRequest() failed: %v", err)
	}

	stages := req.GetStructuredPipeline().GetPipeline().GetStages()
	if len(stages) != 2 {
		t.Fatalf("Expected 2 stages in proto, got %d", len(stages))
	}

	wantUpsertStage := &pb.Pipeline_Stage{
		Name: "upsert",
		Args: []*pb.Value{
			{ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{}}},
		},
		Options: map[string]*pb.Value{
			"foo": {ValueType: &pb.Value_StringValue{StringValue: "bar"}},
		},
	}
	if diff := cmp.Diff(wantUpsertStage, stages[1], protocmp.Transform()); diff != "" {
		t.Errorf("toExecutePipelineRequest() mismatch for upsert stage with RawOptions (-want +got):\n%s", diff)
	}
}

// TestPipelineOptions_UniqueKeys verifies that strongly-typed options within the
// same stage scope write to strictly unique keys, preventing accidental overrides.
func TestPipelineOptions_UniqueKeys(t *testing.T) {
	// 1. Collection & CollectionGroup Options
	t.Run("CollectionSourceOptions", func(t *testing.T) {
		options := []CollectionSourceOption{
			WithForceIndex("idx1"),
			WithIgnoreIndexFields("field1", "field2"),
		}

		keys := make(map[string]bool)
		for _, opt := range options {
			m := make(map[string]any)
			opt.applyStage(m)

			for k := range m {
				if keys[k] {
					t.Errorf("Duplicate key found in CollectionSourceOptions: %q", k)
				}
				keys[k] = true
			}
		}
	})

	// 2. FindNearest Options
	t.Run("FindNearestOptions", func(t *testing.T) {
		options := []FindNearestOption{
			WithFindNearestLimit(10),
			WithFindNearestDistanceField("dist"),
		}

		keys := make(map[string]bool)
		for _, opt := range options {
			m := make(map[string]any)
			opt.applyStage(m)

			for k := range m {
				if keys[k] {
					t.Errorf("Duplicate key found in FindNearestOptions: %q", k)
				}
				keys[k] = true
			}
		}
	})

	// 3. Unnest Options
	t.Run("UnnestOptions", func(t *testing.T) {
		options := []UnnestOption{
			WithUnnestIndexField("idx"),
		}

		keys := make(map[string]bool)
		for _, opt := range options {
			m := make(map[string]any)
			opt.applyStage(m)

			for k := range m {
				if keys[k] {
					t.Errorf("Duplicate key found in UnnestOptions: %q", k)
				}
				keys[k] = true
			}
		}
	})

	// 4. Aggregate Options
	t.Run("AggregateOptions", func(t *testing.T) {
		options := []AggregateOption{
			WithAggregateGroups("group1", "group2"),
		}

		keys := make(map[string]bool)
		for _, opt := range options {
			m := make(map[string]any)
			// Aggregate has applyStage and applyAggregate; both write to the same map.
			opt.applyStage(m)
			opt.applyAggregate(m)

			for k := range m {
				if keys[k] {
					t.Errorf("Duplicate key found in AggregateOptions: %q", k)
				}
				keys[k] = true
			}
		}
	})

	// 5. Insert Options
	t.Run("InsertOptions", func(t *testing.T) {
		options := []InsertOption{
			WithInsertCollection("col"),
			WithInsertDocumentIDExpression(ConstantOf("id")),
		}

		keys := make(map[string]bool)
		for _, opt := range options {
			m := make(map[string]any)
			opt.applyStage(m)

			for k := range m {
				if keys[k] {
					t.Errorf("Duplicate key found in InsertOptions: %q", k)
				}
				keys[k] = true
			}
		}
	})

	// 6. Upsert Options
	t.Run("UpsertOptions", func(t *testing.T) {
		options := []UpsertOption{
			WithUpsertCollection("col"),
			WithUpsertDocumentIDExpression(ConstantOf("id")),
			WithUpsertAdditionalFields(ConstantOf("v").As("k")),
		}

		keys := make(map[string]bool)
		for _, opt := range options {
			m := make(map[string]any)
			opt.applyStage(m)

			for k := range m {
				if keys[k] {
					t.Errorf("Duplicate key found in UpsertOptions: %q", k)
				}
				keys[k] = true
			}
		}
	})

	// 7. AddWindowFields Options
	t.Run("AddWindowFieldsOptions", func(t *testing.T) {
		options := []AddWindowFieldsOption{
			WithAddWindowFieldsPartition("genre"),
			WithAddWindowFieldsSort(FieldOf("price").Ascending()),
			WithAddWindowFieldsFrame(DocumentWindowFrame{Preceding: 1, Following: 1}),
		}

		keys := make(map[string]bool)
		for _, opt := range options {
			m := make(map[string]any)
			opt.applyStage(m)

			for k := range m {
				if keys[k] {
					t.Errorf("Duplicate key found in AddWindowFieldsOptions: %q", k)
				}
				keys[k] = true
			}
		}
	})
}

func TestPipeline_ExecuteOptions(t *testing.T) {
	c := &Client{
		projectID:  "test-project",
		databaseID: "(default)",
	}

	t.Run("WithAtomic_True", func(t *testing.T) {
		p := c.Pipeline().Collection("books")
		WithAtomic(true).apply(p.executeSettings)

		req, err := p.toExecutePipelineRequest()
		if err != nil {
			t.Fatalf("p.toExecutePipelineRequest() failed: %v", err)
		}
		if req.GetNewTransaction() == nil || req.GetNewTransaction().GetReadWrite() == nil {
			t.Errorf("expected NewTransaction with ReadWrite mode, got %v", req.GetConsistencySelector())
		}
		if !req.GetAutoCommitTransaction() {
			t.Errorf("expected AutoCommitTransaction = true, got false")
		}
		if _, exists := req.GetStructuredPipeline().GetOptions()["atomic"]; exists {
			t.Errorf("expected StructuredPipeline.Options not to contain \"atomic\"")
		}

		snap := c.Pipeline().Collection("books").Execute(context.Background(), WithAtomic(true))
		streamIter := snap.iter.iter.(*streamPipelineResultIterator)
		md, _ := metadata.FromOutgoingContext(streamIter.ctx)
		if got := md.Get(isTransactionHeader); len(got) != 1 || got[0] != "true" {
			t.Errorf("WithAtomic(true) header: got %v, want [true]", got)
		}
	})

	t.Run("WithAtomic_False", func(t *testing.T) {
		p := c.Pipeline().Collection("books")
		WithAtomic(false).apply(p.executeSettings)

		req, err := p.toExecutePipelineRequest()
		if err != nil {
			t.Fatalf("p.toExecutePipelineRequest() failed: %v", err)
		}
		if req.GetConsistencySelector() != nil {
			t.Errorf("expected nil ConsistencySelector, got %v", req.GetConsistencySelector())
		}
		if req.GetAutoCommitTransaction() {
			t.Errorf("expected AutoCommitTransaction = false, got true")
		}

		snap := c.Pipeline().Collection("books").Execute(context.Background(), WithAtomic(false))
		streamIter := snap.iter.iter.(*streamPipelineResultIterator)
		md, _ := metadata.FromOutgoingContext(streamIter.ctx)
		if got := md.Get(isTransactionHeader); len(got) != 1 || got[0] != "false" {
			t.Errorf("WithAtomic(false) header: got %v, want [false]", got)
		}
	})

	t.Run("Transaction_RoutingHeader", func(t *testing.T) {
		p := c.Pipeline().Collection("books")
		p.tx = &Transaction{id: []byte("tx-1")}
		snap := p.Execute(context.Background())
		streamIter := snap.iter.iter.(*streamPipelineResultIterator)
		md, _ := metadata.FromOutgoingContext(streamIter.ctx)
		if got := md.Get(isTransactionHeader); len(got) != 1 || got[0] != "true" {
			t.Errorf("transactional pipeline header: got %v, want [true]", got)
		}
	})

	t.Run("WithIndexMode_And_WithExplainMode", func(t *testing.T) {
		p := c.Pipeline().Collection("books")
		WithIndexMode("recommended").apply(p.executeSettings)
		WithExplainMode(ExplainModeAnalyze).apply(p.executeSettings)

		req, err := p.toExecutePipelineRequest()
		if err != nil {
			t.Fatalf("p.toExecutePipelineRequest() failed: %v", err)
		}
		opts := req.GetStructuredPipeline().GetOptions()
		if got := opts["index_mode"].GetStringValue(); got != "recommended" {
			t.Errorf("got index_mode = %q, want %q", got, "recommended")
		}
		explainFields := opts["explain_options"].GetMapValue().GetFields()
		if got := explainFields["mode"].GetStringValue(); got != string(ExplainModeAnalyze) {
			t.Errorf("got explain_options.mode = %q, want %q", got, ExplainModeAnalyze)
		}
	})
}
