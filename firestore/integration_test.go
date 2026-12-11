// Copyright 2017 Google LLC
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
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"maps"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	pb "cloud.google.com/go/firestore/apiv1/firestorepb"
	"cloud.google.com/go/internal/pretty"
	"cloud.google.com/go/internal/testutil"
	"cloud.google.com/go/internal/uid"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	htransport "google.golang.org/api/transport/http"
	rpcstatus "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/genproto/googleapis/type/latlng"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
)

type firestoreEdition int

const (
	editionStandard   firestoreEdition = iota // 0
	editionEnterprise                         // 1
)

func (s firestoreEdition) String() string {
	switch s {
	case editionStandard:
		return "Standard"
	case editionEnterprise:
		return "Enterprise"
	default:
		return fmt.Sprintf("UnknownEdition(%d)", s)
	}
}

const (
	envProjID              = "GCLOUD_TESTS_GOLANG_FIRESTORE_PROJECT_ID"
	envPrivateKey          = "GCLOUD_TESTS_GOLANG_FIRESTORE_KEY"
	envEnterpriseDatabases = "GCLOUD_TESTS_GOLANG_FIRESTORE_ENTERPRISE_DATABASES"
	envEndpoint            = "GCLOUD_TESTS_GOLANG_FIRESTORE_ENDPOINT"
	envLargeDocTests       = "GCLOUD_TESTS_GOLANG_FIRESTORE_LARGE_DOCS"
	envEmulator            = "FIRESTORE_EMULATOR_HOST"
	indexBuilding          = "index is currently building"
	databaseIDKey          = "databaseID"
	firestoreEditionKey    = "edition"
	indexedCollection      = "indexed_collection"
)

func TestMain(m *testing.M) {
	flag.Parse()
	testParams = make(map[string]interface{})

	if addr := os.Getenv(envEmulator); addr != "" {
		useEmulator = true
	}

	testProjectID := os.Getenv(envProjID)
	var defaultColl *CollectionRef
	if testProjectID != "" {
		// 1. Initialize Default Client
		c, err := createClient(testProjectID, DefaultDatabaseID)
		if err != nil {
			log.Fatalf("failed to create default client: %v", err)
		}
		defaultClient = c

		// 2. Initialize Enterprise Clients
		if dbStr := os.Getenv(envEnterpriseDatabases); dbStr != "" {
			for dbID := range strings.SplitSeq(dbStr, ",") {
				dbID = strings.TrimSpace(dbID)
				if dbID == "" {
					continue
				}
				c, err := createClient(testProjectID, dbID)
				if err != nil {
					log.Fatalf("failed to create enterprise client for %s: %v", dbID, err)
				}
				enterpriseClients[dbID] = c
			}
		}

		// Setup initial globals for Default Client
		defaultColl = defaultClient.Collection(collectionIDs.New())
		updateGlobals(defaultClient, defaultColl, editionStandard)
	} else {
		log.Println("Integration tests skipped. See CONTRIBUTING.md for details")
	}

	status := m.Run()

	if defaultClient != nil {
		// Clean up Default DB collection and close clients
		if defaultColl != nil {
			deleteCollection(context.Background(), defaultColl)
		}
		defaultClient.Close()
		for _, c := range enterpriseClients {
			c.Close()
		}
	}

	os.Exit(status)
}

func skipIfEdition(t *testing.T, featureName string, edition firestoreEdition) {
	if getCurrentEdition() == edition {
		t.Skip("Skipping. Feature \"" + featureName + "\" not supported in " + edition.String() + " Edition.")
	}
}

var (
	defaultClient     *Client
	enterpriseClients = make(map[string]*Client)

	iClient       *Client
	iColl         *CollectionRef
	collectionIDs = uid.NewSpace("go-integration-test", nil)
	wantDBPath    string
	testParams    map[string]interface{}
	useEmulator   bool
)

func integrationAuthOption(ctx context.Context) (option.ClientOption, error) {
	ts := testutil.TokenSourceEnv(ctx, envPrivateKey,
		"https://www.googleapis.com/auth/cloud-platform",
		"https://www.googleapis.com/auth/datastore")
	if ts == nil {
		return nil, fmt.Errorf("token source nil: the project key must be set; see CONTRIBUTING.md for details")
	}
	return option.WithTokenSource(ts), nil
}

func integrationGRPCEndpointOption() (option.ClientOption, bool) {
	ep := strings.TrimSpace(os.Getenv(envEndpoint))
	if ep == "" {
		return nil, false
	}
	ep = strings.TrimPrefix(ep, "https://")
	ep = strings.TrimPrefix(ep, "http://")
	ep = strings.TrimSuffix(ep, "/")
	if !strings.Contains(ep, ":") {
		ep += ":443"
	}
	return option.WithEndpoint(ep), true
}

func integrationRESTEndpointOption() (option.ClientOption, bool) {
	ep := strings.TrimSpace(os.Getenv(envEndpoint))
	if ep == "" {
		return nil, false
	}
	ep = strings.TrimSuffix(ep, "/")
	if !strings.HasPrefix(ep, "https://") && !strings.HasPrefix(ep, "http://") {
		ep = "https://" + strings.TrimSuffix(ep, ":443")
	}
	return option.WithEndpoint(ep), true
}

func newIntegrationGRPCClient(ctx context.Context, projectID, databaseID string, opts ...option.ClientOption) (*Client, error) {
	var allOpts []option.ClientOption
	if epOpt, ok := integrationGRPCEndpointOption(); ok {
		allOpts = append(allOpts, epOpt)
	}
	allOpts = append(allOpts, opts...)
	return NewClientWithDatabase(ctx, projectID, databaseID, allOpts...)
}

func newIntegrationRESTClient(ctx context.Context, projectID, databaseID string, opts ...option.ClientOption) (*Client, error) {
	var allOpts []option.ClientOption
	if epOpt, ok := integrationRESTEndpointOption(); ok {
		allOpts = append(allOpts, epOpt)
	}
	allOpts = append(allOpts, opts...)
	c, err := NewRESTClient(ctx, projectID, allOpts...)
	if err != nil {
		return nil, err
	}
	c.databaseID = databaseID
	return c, nil
}

func createClient(projectID, databaseID string) (*Client, error) {
	ctx := context.Background()
	authOpt, err := integrationAuthOption(ctx)
	if err != nil {
		return nil, err
	}

	ti := &testutil.HeadersEnforcer{
		Checkers: []*testutil.HeaderChecker{
			testutil.XGoogClientHeaderChecker,

			{
				Key: "google-cloud-resource-prefix",
				ValuesValidator: func(values ...string) error {
					if len(values) == 0 {
						return errors.New("expected non-blank header")
					}
					if values[0] != wantDBPath {
						return fmt.Errorf("resource prefix mismatch; got %q want %q", values[0], wantDBPath)
					}
					return nil
				},
			},
		},
	}
	copts := append(ti.CallOptions(), authOpt)
	c, err := newIntegrationGRPCClient(ctx, projectID, databaseID, copts...)
	if err != nil {
		return nil, err
	}
	return c, nil
}

func updateGlobals(client *Client, coll *CollectionRef, edition firestoreEdition) {
	iClient = client
	iColl = coll
	refDoc := iColl.NewDoc()
	integrationTestMap["ref"] = refDoc
	wantIntegrationTestMap["ref"] = refDoc
	integrationTestStruct.Ref = refDoc

	testProjectID := os.Getenv(envProjID)
	wantDBPath = "projects/" + testProjectID + "/databases/" + client.databaseID

	testParams[databaseIDKey] = client.databaseID
	testParams[firestoreEditionKey] = edition
}

// deleteCollection recursively deletes the documents in the specified collection
func deleteCollection(ctx context.Context, coll *CollectionRef) error {
	bulkwriter := iClient.BulkWriter(ctx)
	defer func() {
		bulkwriter.End()
		bulkwriter.Flush()
	}()

	// Get  documents
	iter := coll.DocumentRefs(ctx)

	// Iterate through the documents, adding
	// a delete operation for each one to the BulkWriter.
	for {
		docRef, err := iter.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			log.Printf("Failed to get next document: %+v\n", err)
			return err
		}
		err = deleteDocument(ctx, docRef, bulkwriter)
		if err != nil {
			log.Printf("Failed to delete document: %+v\n", err)
			return err
		}
	}

	return nil
}

func deleteDocuments(docRefs []*DocumentRef) {
	if testing.Short() {
		return
	}
	ctx := context.Background()
	bulkwriter := iClient.BulkWriter(ctx)
	for _, docRef := range docRefs {
		if err := deleteDocument(ctx, docRef, bulkwriter); err != nil {
			log.Printf("Failed to delete document: %s with error %+v", docRef.ID, err)
		}
	}
	bulkwriter.End()
	bulkwriter.Flush()
}

func deleteDocumentSnapshots(docSnaps []*DocumentSnapshot) {
	var docRefs []*DocumentRef
	for _, docSnap := range docSnaps {
		docRefs = append(docRefs, docSnap.Ref)
	}
	deleteDocuments(docRefs)
}

func deleteDocument(ctx context.Context, docRef *DocumentRef, bulkwriter *BulkWriter) error {
	// Delete subcollections before deleting document
	subCollIter := docRef.Collections(ctx)
	for {
		subColl, err := subCollIter.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			log.Printf("Error getting next subcollection of %s: %+v", docRef.ID, err)
			return err
		}
		err = deleteCollection(ctx, subColl)
		if err != nil {
			log.Printf("Error deleting subcollection %v: %+v\n", subColl.ID, err)
			return err
		}
	}

	// Delete document
	_, err := bulkwriter.Delete(docRef)
	if err != nil {
		log.Printf("Failed to delete document: %+v, err: %+v\n", docRef, err)
		return err
	}
	return nil
}

func cleanupIntegrationTest() {
	if iClient != nil {
		ctx := context.Background()
		deleteCollection(ctx, iColl)
		iClient.Close()
	}
}

// integrationClient should be called by integration tests to get a valid client. It will never
// return nil. If integrationClient returns, an integration test can proceed without
// further checks.
func integrationClient(t *testing.T) *Client {
	if testing.Short() {
		t.Skip("Integration tests skipped in short mode")
	}
	if iClient == nil {
		t.SkipNow() // log message printed in initIntegrationTest
	}
	return iClient
}

func integrationColl(t *testing.T) *CollectionRef {
	_ = integrationClient(t)
	return iColl
}

type integrationTestStructType struct {
	Int         int
	Str         string
	Bool        bool
	Float       float32
	Null        interface{}
	Bytes       []byte
	Time        time.Time
	Geo, NilGeo *latlng.LatLng
	Ref         *DocumentRef
}

var (
	integrationTime = time.Date(2017, 3, 20, 1, 2, 3, 456789, time.UTC)
	// Firestore times are accurate only to microseconds.
	wantIntegrationTime = time.Date(2017, 3, 20, 1, 2, 3, 456000, time.UTC)

	integrationGeo = &latlng.LatLng{Latitude: 30, Longitude: 70}

	// Use this when writing a doc.
	integrationTestMap = map[string]interface{}{
		"int":           1,
		"int8":          int8(2),
		"int16":         int16(3),
		"int32":         int32(4),
		"int64":         int64(5),
		"uint8":         uint8(6),
		"uint16":        uint16(7),
		"uint32":        uint32(8),
		"str":           "two",
		"bool":          true,
		"float":         3.14,
		"null":          nil,
		"bytes":         []byte("bytes"),
		"*":             map[string]interface{}{"`": 4},
		"time":          integrationTime,
		"geo":           integrationGeo,
		"ref":           nil, // populated by initIntegrationTest
		"embeddedField": Vector64{1.0, 2.0, 3.0},
	}

	// The returned data is slightly different.
	wantIntegrationTestMap = map[string]interface{}{
		"int":           int64(1),
		"int8":          int64(2),
		"int16":         int64(3),
		"int32":         int64(4),
		"int64":         int64(5),
		"uint8":         int64(6),
		"uint16":        int64(7),
		"uint32":        int64(8),
		"str":           "two",
		"bool":          true,
		"float":         3.14,
		"null":          nil,
		"bytes":         []byte("bytes"),
		"*":             map[string]interface{}{"`": int64(4)},
		"time":          wantIntegrationTime,
		"geo":           integrationGeo,
		"ref":           nil, // populated by initIntegrationTest
		"embeddedField": Vector64{1.0, 2.0, 3.0},
	}

	integrationTestStruct = integrationTestStructType{
		Int:    1,
		Str:    "two",
		Bool:   true,
		Float:  3.14,
		Null:   nil,
		Bytes:  []byte("bytes"),
		Time:   integrationTime,
		Geo:    integrationGeo,
		NilGeo: nil,
		Ref:    nil, // populated by initIntegrationTest
	}
)

func testIntegrationCreate(t *testing.T) {
	ctx := context.Background()
	doc := integrationColl(t).NewDoc()
	emptyDoc := integrationColl(t).NewDoc()
	t.Cleanup(func() {
		deleteDocuments([]*DocumentRef{doc, emptyDoc})
	})
	start := time.Now()
	h := testHelper{t}
	wr := h.mustCreate(doc, integrationTestMap)
	end := time.Now()
	checkTimeBetween(t, wr.UpdateTime, start, end)
	_, err := doc.Create(ctx, integrationTestMap)
	codeEq(t, "Create on a present doc", codes.AlreadyExists, err)
	// OK to create an empty document.
	_, err = emptyDoc.Create(ctx, map[string]interface{}{})
	codeEq(t, "Create empty doc", codes.OK, err)
}

func testIntegrationGet(t *testing.T) {
	ctx := context.Background()
	doc := integrationColl(t).NewDoc()
	emptyDoc := integrationColl(t).NewDoc()
	t.Cleanup(func() {
		deleteDocuments([]*DocumentRef{doc, emptyDoc})
	})
	h := testHelper{t}
	h.mustCreate(doc, integrationTestMap)
	ds := h.mustGet(doc)
	if ds.CreateTime != ds.UpdateTime {
		t.Errorf("create time %s != update time %s", ds.CreateTime, ds.UpdateTime)
	}
	got := ds.Data()
	if want := wantIntegrationTestMap; !testEqual(got, want) {
		t.Errorf("got\n%v\nwant\n%v", pretty.Value(got), pretty.Value(want))
	}

	docRefFromResourceName := integrationClient(t).DocFromFullPath(ds.Ref.Path)
	ds = h.mustGet(docRefFromResourceName)
	got = ds.Data()
	if want := wantIntegrationTestMap; !testEqual(got, want) {
		t.Errorf("got\n%v\nwant\n%v", pretty.Value(got), pretty.Value(want))
	}

	empty := map[string]interface{}{}
	h.mustCreate(emptyDoc, empty)
	ds = h.mustGet(emptyDoc)
	if ds.CreateTime != ds.UpdateTime {
		t.Errorf("create time %s != update time %s", ds.CreateTime, ds.UpdateTime)
	}
	if got, want := ds.Data(), empty; !testEqual(got, want) {
		t.Errorf("got\n%v\nwant\n%v", pretty.Value(got), pretty.Value(want))
	}

	ds, err := integrationColl(t).NewDoc().Get(ctx)
	codeEq(t, "Get on a missing doc", codes.NotFound, err)
	if ds == nil || ds.Exists() {
		t.Error("got nil or existing doc snapshot, want !ds.Exists")
	}
	if ds.ReadTime.IsZero() {
		t.Error("got zero read time")
	}
}

func testIntegrationGetAll(t *testing.T) {
	type getAll struct{ N int }

	h := testHelper{t}
	coll := integrationColl(t)
	ctx := context.Background()
	var docRefs []*DocumentRef
	t.Cleanup(func() {
		deleteDocuments(docRefs)
	})
	for i := range 5 {
		doc := coll.NewDoc()
		docRefs = append(docRefs, doc)
		if i != 3 {
			h.mustCreate(doc, getAll{N: i})
		}
	}
	docSnapshots, err := iClient.GetAll(ctx, docRefs)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := len(docSnapshots), len(docRefs); got != want {
		t.Fatalf("got %d snapshots, want %d", got, want)
	}
	for i, ds := range docSnapshots {
		if i == 3 {
			if ds == nil || ds.Exists() {
				t.Fatal("got nil or existing doc snapshot, want !ds.Exists")
			}
			err := ds.DataTo(nil)
			codeEq(t, "DataTo on a missing doc", codes.NotFound, err)
		} else {
			var got getAll
			if err := ds.DataTo(&got); err != nil {
				t.Fatal(err)
			}
			want := getAll{N: i}
			if got != want {
				t.Errorf("%d: got %+v, want %+v", i, got, want)
			}
		}
		if ds.ReadTime.IsZero() {
			t.Errorf("%d: got zero read time", i)
		}
	}
}

type runWithOptionsTestcase struct {
	desc                string
	wantExplainMetrics  *ExplainMetrics
	wantSnapshots       bool
	supportedInEditions []firestoreEdition
	opts                []RunOption
}

func getRunWithOptionsTestcases(t *testing.T) ([]runWithOptionsTestcase, []*DocumentRef) {
	type getAll struct{ N int }

	count := 5
	h := testHelper{t}
	coll := integrationColl(t)
	var wantDocRefs []*DocumentRef
	for i := range count {
		doc := coll.Doc("getRunWithOptionsTestcases" + fmt.Sprint(i))
		wantDocRefs = append(wantDocRefs, doc)
		h.mustCreate(doc, getAll{N: i})
	}

	wantPlanSummary := &PlanSummary{
		IndexesUsed: []*map[string]interface{}{
			{
				"properties":  "(N ASC, __name__ ASC)",
				"query_scope": "Collection",
			},
		},
	}
	return []runWithOptionsTestcase{
		{
			desc:                "No ExplainOptions",
			wantSnapshots:       true,
			supportedInEditions: []firestoreEdition{editionEnterprise, editionStandard},
		},

		{
			desc: "ExplainOptions.Analyze is false",
			opts: []RunOption{ExplainOptions{}},
			wantExplainMetrics: &ExplainMetrics{
				PlanSummary: wantPlanSummary,
			},
			supportedInEditions: []firestoreEdition{editionStandard},
		},
		{
			desc: "ExplainOptions.Analyze is true",
			opts: []RunOption{ExplainOptions{Analyze: true}},
			wantExplainMetrics: &ExplainMetrics{
				ExecutionStats: &ExecutionStats{
					ReadOperations:  int64(count),
					ResultsReturned: int64(count),
					DebugStats: &map[string]interface{}{
						"documents_scanned":     fmt.Sprint(count),
						"index_entries_scanned": fmt.Sprint(count),
					},
				},
				PlanSummary: wantPlanSummary,
			},
			wantSnapshots:       true,
			supportedInEditions: []firestoreEdition{editionStandard},
		},
	}, wantDocRefs
}

func contains[T comparable](s []T, e T) bool {
	return slices.Contains(s, e)
}

func testIntegrationGetAllWithRunOptions(t *testing.T) {
	if useEmulator {
		t.Skip("Skipping. Query profiling not supported in emulator.")
	}
	coll := integrationColl(t)
	ctx := context.Background()
	testcases, wantDocRefs := getRunWithOptionsTestcases(t)
	snapshotRefIDs := []string{}
	for _, wantRef := range wantDocRefs {
		snapshotRefIDs = append(snapshotRefIDs, wantRef.ID)
	}
	t.Cleanup(func() { deleteDocuments(wantDocRefs) })

	for _, testcase := range testcases {

		t.Run(testcase.desc, func(t *testing.T) {
			if !contains(testcase.supportedInEditions, getCurrentEdition()) {
				t.Skip("Skipping. Explain options are not supported in RunQuery API for " + getCurrentEdition().String() + " edition.")
			}
			docIter := coll.WithRunOptions(testcase.opts...).OrderBy("N", Asc).Documents(ctx)
			gotDocSnaps, gotErr := docIter.GetAll()
			if gotErr != nil {
				t.Fatalf("err: got: %+v, want: nil", gotErr)
			}

			gotExpM, gotExpMErr := docIter.ExplainMetrics()
			if gotExpMErr != nil {
				t.Fatalf("ExplainMetrics() err: got: %+v, want: nil", gotExpMErr)
			}

			gotIDs := []string{}
			for _, gotSnapshot := range gotDocSnaps {
				gotIDs = append(gotIDs, gotSnapshot.Ref.ID)
			}

			if testcase.wantSnapshots && !testutil.Equal(gotIDs, snapshotRefIDs) {
				t.Errorf("snapshots ID: got: %+v, want: %+v", gotIDs, snapshotRefIDs)
			}
			if !testcase.wantSnapshots && len(gotIDs) != 0 {
				t.Errorf("snapshots ID: got: %+v, want: %+v", gotIDs, nil)
			}

			if err := cmpExplainMetrics(gotExpM, testcase.wantExplainMetrics); err != nil {
				t.Error(err)
			}

			if gotExpM != nil && gotExpM.PlanSummary != nil && len(gotExpM.PlanSummary.IndexesUsed) != 0 {
				indexesUsed := *gotExpM.PlanSummary.IndexesUsed[0]
				fmt.Printf("type=%T\n", indexesUsed["properties"])
			}
		})
	}
}

func testIntegrationQueryWithRunOptions(t *testing.T) {
	if useEmulator {
		t.Skip("Skipping. Query profiling not supported in emulator.")
	}
	coll := integrationColl(t)
	ctx := context.Background()
	testcases, wantDocRefs := getRunWithOptionsTestcases(t)
	t.Cleanup(func() { deleteDocuments(wantDocRefs) })
	snapshotRefIDs := []string{}
	for _, wantRef := range wantDocRefs {
		snapshotRefIDs = append(snapshotRefIDs, wantRef.ID)
	}

	for _, testcase := range testcases {
		t.Run(testcase.desc, func(t *testing.T) {
			if !contains(testcase.supportedInEditions, getCurrentEdition()) {
				t.Skip("Skipping. Explain options are not supported in RunQuery API for " + getCurrentEdition().String() + " edition.")
			}
			gotIDs := []string{}
			gotDocIter := coll.WithRunOptions(testcase.opts...).OrderBy("N", Asc).Documents(ctx)
			for {
				gotDocSnap, err := gotDocIter.Next()
				if err == iterator.Done {
					break
				}
				if err != nil {
					t.Fatalf("%v: Failed to get next document: %+v\n", testcase.desc, err)
				}
				gotIDs = append(gotIDs, gotDocSnap.Ref.ID)
			}

			if (testcase.wantSnapshots && !testutil.Equal(gotIDs, snapshotRefIDs)) || (!testcase.wantSnapshots && len(gotIDs) != 0) {
				t.Errorf("%v: snapshots ID: got: %+v, want: %+v", testcase.desc, gotIDs, snapshotRefIDs)
			}

			gotExp, gotExpErr := gotDocIter.ExplainMetrics()
			if gotExpErr != nil {
				t.Fatalf("%v: Failed to get explain metrics: %+v\n", testcase.desc, gotExpErr)
			}
			if err := cmpExplainMetrics(gotExp, testcase.wantExplainMetrics); err != nil {
				t.Errorf("%v: %+v", testcase.desc, err)
			}

		})

	}
}
func testIntegrationAdd(t *testing.T) {
	start := time.Now()
	docRef, wr, err := integrationColl(t).Add(context.Background(), integrationTestMap)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		deleteDocuments([]*DocumentRef{docRef})
	})
	end := time.Now()
	checkTimeBetween(t, wr.UpdateTime, start, end)
}

func testIntegrationSet(t *testing.T) {
	coll := integrationColl(t)
	h := testHelper{t}
	ctx := context.Background()

	// Set Should be able to create a new doc.
	doc := coll.NewDoc()
	doc2 := coll.NewDoc()
	t.Cleanup(func() {
		deleteDocuments([]*DocumentRef{doc, doc2})
	})
	wr1 := h.mustSet(doc, integrationTestMap)
	// Calling Set on the doc completely replaces the contents.
	// The update time should increase.
	newData := map[string]interface{}{
		"str": "change",
		"x":   "1",
	}
	wr2 := h.mustSet(doc, newData)
	if !wr1.UpdateTime.Before(wr2.UpdateTime) {
		t.Errorf("update time did not increase: old=%s, new=%s", wr1.UpdateTime, wr2.UpdateTime)
	}
	ds := h.mustGet(doc)
	if got := ds.Data(); !testEqual(got, newData) {
		t.Errorf("got %v, want %v", got, newData)
	}

	newData = map[string]interface{}{
		"str": "1",
		"x":   "2",
		"y":   "3",
	}
	// SetOptions:
	// Only fields mentioned in the Merge option will be changed.
	// In this case, "str" will not be changed to "1".
	wr3, err := doc.Set(ctx, newData, Merge([]string{"x"}, []string{"y"}))
	if err != nil {
		t.Fatal(err)
	}
	ds = h.mustGet(doc)
	want := map[string]interface{}{
		"str": "change",
		"x":   "2",
		"y":   "3",
	}
	if got := ds.Data(); !testEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if !wr2.UpdateTime.Before(wr3.UpdateTime) {
		t.Errorf("update time did not increase: old=%s, new=%s", wr2.UpdateTime, wr3.UpdateTime)
	}

	// Another way to change only x and y is to pass a map with only
	// those keys, and use MergeAll.
	wr4, err := doc.Set(ctx, map[string]interface{}{"x": "4", "y": "5"}, MergeAll)
	if err != nil {
		t.Fatal(err)
	}
	ds = h.mustGet(doc)
	want = map[string]interface{}{
		"str": "change",
		"x":   "4",
		"y":   "5",
	}
	if got := ds.Data(); !testEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if !wr3.UpdateTime.Before(wr4.UpdateTime) {
		t.Errorf("update time did not increase: old=%s, new=%s", wr3.UpdateTime, wr4.UpdateTime)
	}

	// use firestore.Delete to delete a field.
	// TODO(deklerk): We should be able to use mustSet, but then we get a test error. We should investigate this.
	_, err = doc.Set(ctx, map[string]interface{}{"str": Delete}, MergeAll)
	if err != nil {
		t.Fatal(err)
	}
	ds = h.mustGet(doc)
	want = map[string]interface{}{
		"x": "4",
		"y": "5",
	}
	if got := ds.Data(); !testEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}

	// Writing an empty doc with MergeAll should create the doc.
	want = map[string]interface{}{}
	h.mustSet(doc2, want, MergeAll)
	ds = h.mustGet(doc2)
	if got := ds.Data(); !testEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func testIntegrationDelete(t *testing.T) {
	ctx := context.Background()
	doc := integrationColl(t).NewDoc()
	h := testHelper{t}
	h.mustCreate(doc, integrationTestMap)
	h.mustDelete(doc)
	// Confirm that doc doesn't exist.
	if _, err := doc.Get(ctx); status.Code(err) != codes.NotFound {
		t.Fatalf("got error <%v>, want NotFound", err)
	}

	er := func(_ *WriteResult, err error) error { return err }

	codeEq(t, "Delete on a missing doc", codes.OK,
		er(doc.Delete(ctx)))
	// TODO(jba): confirm that the server should return InvalidArgument instead of
	// FailedPrecondition.
	wr := h.mustCreate(doc, integrationTestMap)
	codeEq(t, "Delete with wrong LastUpdateTime", codes.FailedPrecondition,
		er(doc.Delete(ctx, LastUpdateTime(wr.UpdateTime.Add(-time.Millisecond)))))
	codeEq(t, "Delete with right LastUpdateTime", codes.OK,
		er(doc.Delete(ctx, LastUpdateTime(wr.UpdateTime))))
}

func testIntegrationUpdate(t *testing.T) {
	ctx := context.Background()
	doc := integrationColl(t).NewDoc()
	t.Cleanup(func() {
		deleteDocuments([]*DocumentRef{doc})
	})
	h := testHelper{t}

	h.mustCreate(doc, integrationTestMap)
	fpus := []Update{
		{Path: "bool", Value: false},
		{Path: "time", Value: 17},
		{FieldPath: []string{"*", "`"}, Value: 18},
		{Path: "null", Value: Delete},
		{Path: "noSuchField", Value: Delete}, // deleting a non-existent field is a no-op
	}
	wr := h.mustUpdate(doc, fpus)
	ds := h.mustGet(doc)
	got := ds.Data()
	want := copyMap(wantIntegrationTestMap)
	want["bool"] = false
	want["time"] = int64(17)
	want["*"] = map[string]interface{}{"`": int64(18)}
	delete(want, "null")
	if !testEqual(got, want) {
		t.Errorf("got\n%#v\nwant\n%#v", got, want)
	}

	er := func(_ *WriteResult, err error) error { return err }

	codeEq(t, "Update on missing doc", codes.NotFound,
		er(integrationColl(t).NewDoc().Update(ctx, fpus)))
	codeEq(t, "Update with wrong LastUpdateTime", codes.FailedPrecondition,
		er(doc.Update(ctx, fpus, LastUpdateTime(wr.UpdateTime.Add(-time.Millisecond)))))
	codeEq(t, "Update with right LastUpdateTime", codes.OK,
		er(doc.Update(ctx, fpus, LastUpdateTime(wr.UpdateTime))))

	// Verify that map value deletion is respected
	fpus = []Update{
		{FieldPath: []string{"*", "`"}, Value: Delete},
	}
	_ = h.mustUpdate(doc, fpus)
	ds = h.mustGet(doc)
	got = ds.Data()
	want = copyMap(want)
	want["*"] = map[string]interface{}{}
	if !testEqual(got, want) {
		t.Errorf("got\n%#v\nwant\n%#v", got, want)
	}
}

func testIntegrationCollections(t *testing.T) {
	ctx := context.Background()
	h := testHelper{t}

	doc := integrationColl(t).NewDoc()
	t.Cleanup(func() {
		deleteDocuments([]*DocumentRef{doc})
	})
	got, err := doc.Collections(ctx).GetAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Errorf("got %d collections, want 0", len(got))
	}
	var want []*CollectionRef
	for range 3 {
		id := collectionIDs.New()
		cr := doc.Collection(id)
		want = append(want, cr)
		h.mustCreate(cr.NewDoc(), integrationTestMap)
	}
	got, err = doc.Collections(ctx).GetAll()
	if err != nil {
		t.Fatal(err)
	}
	if !testEqual(got, want) {
		t.Errorf("got\n%#v\nwant\n%#v", got, want)
	}
}

func testIntegrationServerTimestamp(t *testing.T) {
	type S struct {
		A int
		B time.Time
		C time.Time `firestore:"C.C,serverTimestamp"`
		D map[string]interface{}
		E time.Time `firestore:",omitempty,serverTimestamp"`
	}
	data := S{
		A: 1,
		B: aTime,
		// C is unset, so will get the server timestamp.
		D: map[string]interface{}{"x": ServerTimestamp},
		// E is unset, so will get the server timestamp.
	}
	h := testHelper{t}
	doc := integrationColl(t).NewDoc()
	t.Cleanup(func() {
		deleteDocuments([]*DocumentRef{doc})
	})
	// Bound times of the RPC, with some slack for clock skew.
	start := time.Now()
	h.mustCreate(doc, data)
	end := time.Now()
	ds := h.mustGet(doc)
	var got S
	if err := ds.DataTo(&got); err != nil {
		t.Fatal(err)
	}
	if !testEqual(got.B, aTime) {
		t.Errorf("B: got %s, want %s", got.B, aTime)
	}
	checkTimeBetween(t, got.C, start, end)
	if g, w := got.D["x"], got.C; !testEqual(g, w) {
		t.Errorf(`D["x"] = %s, want equal to C (%s)`, g, w)
	}
	if g, w := got.E, got.C; !testEqual(g, w) {
		t.Errorf(`E = %s, want equal to C (%s)`, g, w)
	}
}

func testIntegrationMergeServerTimestamp(t *testing.T) {
	doc := integrationColl(t).NewDoc()
	t.Cleanup(func() {
		deleteDocuments([]*DocumentRef{doc})
	})
	h := testHelper{t}

	// Create a doc with an ordinary field "a" and a ServerTimestamp field "b".
	h.mustSet(doc, map[string]interface{}{"a": 1, "b": ServerTimestamp})
	docSnap := h.mustGet(doc)
	data1 := docSnap.Data()
	// Merge with a document with a different value of "a". However,
	// specify only "b" in the list of merge fields.
	h.mustSet(doc, map[string]interface{}{"a": 2, "b": ServerTimestamp}, Merge([]string{"b"}))
	// The result should leave "a" unchanged, while "b" is updated.
	docSnap = h.mustGet(doc)
	data2 := docSnap.Data()
	if got, want := data2["a"], data1["a"]; got != want {
		t.Errorf("got %v, want %v", got, want)
	}
	t1 := data1["b"].(time.Time)
	t2 := data2["b"].(time.Time)
	if !t1.Before(t2) {
		t.Errorf("got t1=%s, t2=%s; want t1 before t2", t1, t2)
	}
}

func testIntegrationMergeNestedServerTimestamp(t *testing.T) {
	doc := integrationColl(t).NewDoc()
	t.Cleanup(func() {
		deleteDocuments([]*DocumentRef{doc})
	})
	h := testHelper{t}

	// Create a doc with an ordinary field "a" a ServerTimestamp field "b",
	// and a second ServerTimestamp field "c.d".
	h.mustSet(doc, map[string]interface{}{
		"a": 1,
		"b": ServerTimestamp,
		"c": map[string]interface{}{"d": ServerTimestamp},
	})
	data1 := h.mustGet(doc).Data()
	// Merge with a document with a different value of "a". However,
	// specify only "c.d" in the list of merge fields.
	h.mustSet(doc, map[string]interface{}{
		"a": 2,
		"b": ServerTimestamp,
		"c": map[string]interface{}{"d": ServerTimestamp},
	}, Merge([]string{"c", "d"}))
	// The result should leave "a" and "b" unchanged, while "c.d" is updated.
	data2 := h.mustGet(doc).Data()
	if got, want := data2["a"], data1["a"]; got != want {
		t.Errorf("a: got %v, want %v", got, want)
	}
	want := data1["b"].(time.Time)
	got := data2["b"].(time.Time)
	if !got.Equal(want) {
		t.Errorf("b: got %s, want %s", got, want)
	}
	t1 := data1["c"].(map[string]interface{})["d"].(time.Time)
	t2 := data2["c"].(map[string]interface{})["d"].(time.Time)
	if !t1.Before(t2) {
		t.Errorf("got t1=%s, t2=%s; want t1 before t2", t1, t2)
	}
}

type omitZeroStruct struct {
	I int            `firestore:"i,omitzero"`
	S string         `firestore:"s,omitzero"`
	B bool           `firestore:"b,omitzero"`
	F float64        `firestore:"f,omitzero"`
	P *int           `firestore:"p,omitzero"`
	L []string       `firestore:"l,omitzero"`
	M map[string]int `firestore:"m,omitzero"`
	Z isZeroerStruct `firestore:"z,omitzero"`
	A int            // no omitzero tag
}

type isZeroerStruct struct {
	X int
}

func (z isZeroerStruct) IsZero() bool {
	return z.X == 0
}

func testIntegrationOmitZero(t *testing.T) {
	h := testHelper{t}
	coll := integrationColl(t)
	doc1 := coll.NewDoc()
	doc2 := coll.NewDoc()
	doc3 := coll.NewDoc()
	t.Cleanup(func() {
		deleteDocuments([]*DocumentRef{doc1, doc2, doc3})
	})

	// Mixed zero and non-zero values.
	p1 := 2
	data1 := omitZeroStruct{
		I: 1,
		S: "", // zero
		B: true,
		F: 0.0, // zero
		P: &p1,
		L: nil, // zero
		M: map[string]int{"a": 1},
		Z: isZeroerStruct{X: 0}, // zero
		A: 0,                    // zero, but no omitzero tag
	}
	h.mustCreate(doc1, data1)
	ds1 := h.mustGet(doc1)
	got1 := ds1.Data()
	want1 := map[string]interface{}{
		"i": int64(1),
		"b": true,
		"p": int64(2),
		"m": map[string]interface{}{"a": int64(1)},
		"A": int64(0),
	}
	if !testEqual(got1, want1) {
		t.Errorf("mixed: got\n%#v\nwant\n%#v", got1, want1)
	}

	// All non-zero.
	p2 := 3
	data2 := omitZeroStruct{
		I: 1,
		S: "x",
		B: true,
		F: 3.14,
		P: &p2,
		L: []string{"a"},
		M: map[string]int{"b": 2},
		Z: isZeroerStruct{X: 1},
		A: 5,
	}
	h.mustCreate(doc2, data2)
	ds2 := h.mustGet(doc2)
	got2 := ds2.Data()
	want2 := map[string]interface{}{
		"i": int64(1),
		"s": "x",
		"b": true,
		"f": 3.14,
		"p": int64(3),
		"l": []interface{}{"a"},
		"m": map[string]interface{}{"b": int64(2)},
		"z": map[string]interface{}{"X": int64(1)},
		"A": int64(5),
	}
	if !testEqual(got2, want2) {
		t.Errorf("non-zero: got\n%#v\nwant\n%#v", got2, want2)
	}

	// All zero, except for empty slice and map which are not zero for omitzero.
	data3 := omitZeroStruct{
		I: 0,
		S: "",
		B: false,
		F: 0.0,
		P: nil,
		L: []string{},       // not zero
		M: map[string]int{}, // not zero
		Z: isZeroerStruct{X: 0},
		A: 0,
	}
	h.mustCreate(doc3, data3)
	ds3 := h.mustGet(doc3)
	got3 := ds3.Data()
	want3 := map[string]interface{}{
		"A": int64(0),
		"l": []interface{}{},
		"m": map[string]interface{}{},
	}
	if !testEqual(got3, want3) {
		t.Errorf("zero: got\n%#v\nwant\n%#v", got3, want3)
	}
}

func testIntegrationWriteBatch(t *testing.T) {
	ctx := context.Background()
	b := integrationClient(t).Batch()
	h := testHelper{t}
	doc1 := iColl.NewDoc()
	doc2 := iColl.NewDoc()
	t.Cleanup(func() {
		deleteDocuments([]*DocumentRef{doc1, doc2})
	})
	b.Create(doc1, integrationTestMap)
	b.Set(doc2, integrationTestMap)
	b.Update(doc1, []Update{{Path: "bool", Value: false}})
	b.Update(doc1, []Update{{Path: "str", Value: Delete}})

	wrs, err := b.Commit(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := len(wrs), 4; got != want {
		t.Fatalf("got %d WriteResults, want %d", got, want)
	}
	got1 := h.mustGet(doc1).Data()
	want := copyMap(wantIntegrationTestMap)
	want["bool"] = false
	delete(want, "str")
	if !testEqual(got1, want) {
		t.Errorf("got\n%#v\nwant\n%#v", got1, want)
	}
	got2 := h.mustGet(doc2).Data()
	if !testEqual(got2, wantIntegrationTestMap) {
		t.Errorf("got\n%#v\nwant\n%#v", got2, wantIntegrationTestMap)
	}
	// TODO(jba): test two updates to the same document when it is supported.
	// TODO(jba): test verify when it is supported.
}

func testIntegrationQueryDocumentsWhereEntity(t *testing.T) {
	ctx := context.Background()
	coll := integrationColl(t).NewDoc().Collection(indexedCollection)

	h := testHelper{t}
	nowTime := time.Now()
	todayTime := nowTime.Unix()
	yesterdayTime := nowTime.AddDate(0, 0, -1).Unix()
	docs := []map[string]interface{}{
		// To support running this test in parallel with the others, use a field name
		// that we don't use anywhere else.
		{"height": 1, "weight": 99, "updatedAt": yesterdayTime},
		{"height": 2, "weight": 98, "updatedAt": yesterdayTime},
		{"height": 3, "weight": 97, "updatedAt": yesterdayTime},
		{"height": 4, "weight": 96, "updatedAt": todayTime},
		{"height": 5, "weight": 95, "updatedAt": todayTime},
		{"height": 6, "weight": 94, "updatedAt": todayTime},
		{"height": 7, "weight": 93, "updatedAt": todayTime},
		{"height": 8, "weight": 93, "updatedAt": todayTime},
	}
	var wants []map[string]interface{}
	var createdDocRefs []*DocumentRef
	t.Cleanup(func() {
		deleteDocuments(createdDocRefs)
	})
	for _, doc := range docs {
		newDoc := coll.NewDoc()
		createdDocRefs = append(createdDocRefs, newDoc)
		wants = append(wants, map[string]interface{}{
			"height":    int64(doc["height"].(int)),
			"weight":    int64(doc["weight"].(int)),
			"updatedAt": doc["updatedAt"].(int64),
		})
		h.mustCreate(newDoc, doc)
	}

	q := coll.Select("height", "weight", "updatedAt")
	for i, test := range []struct {
		desc    string
		q       Query
		want    []map[string]interface{}
		orderBy bool // Some query types do not allow ordering.
	}{
		{
			desc: "height == 5",
			q: q.WhereEntity(PropertyFilter{
				Path:     "height",
				Operator: "==",
				Value:    5,
			}),
			want:    wants[4:5],
			orderBy: false,
		},
		{
			desc: "height > 1",
			q: q.WhereEntity(PropertyFilter{
				Path:     "height",
				Operator: ">",
				Value:    1,
			}),
			want:    wants[1:],
			orderBy: true,
		},

		{desc: "((weight > 97 AND updatedAt == yesterdayTime) OR (weight < 94)) AND height == 8",
			q: q.WhereEntity(
				AndFilter{
					Filters: []EntityFilter{
						OrFilter{
							Filters: []EntityFilter{
								AndFilter{
									[]EntityFilter{
										PropertyFilter{Path: "height", Operator: "<", Value: 3},
										PropertyFilter{Path: "updatedAt", Operator: "==", Value: yesterdayTime},
									},
								},
								PropertyFilter{Path: "height", Operator: ">", Value: 6},
							},
						},
						PropertyFilter{Path: "weight", Operator: "==", Value: 93},
					},
				},
			),
			want:    wants[6:],
			orderBy: true,
		},
		{
			desc: "height > 5 OR height < 8",
			q: q.WhereEntity(
				AndFilter{
					Filters: []EntityFilter{
						PropertyFilter{
							Path:     "height",
							Operator: ">",
							Value:    5,
						},
						PropertyFilter{
							Path:     "height",
							Operator: "<",
							Value:    8,
						},
					},
				},
			),
			want:    wants[5:7],
			orderBy: true,
		},
		{
			desc: "height <= 2 OR height > 7",
			q: q.WhereEntity(
				OrFilter{
					Filters: []EntityFilter{
						PropertyFilter{
							Path:     "height",
							Operator: "<=",
							Value:    2,
						},
						PropertyFilter{
							Path:     "height",
							Operator: ">",
							Value:    7,
						},
					},
				},
			),
			want: []map[string]interface{}{
				{"height": int64(1), "weight": int64(99), "updatedAt": int64(yesterdayTime)},
				{"height": int64(2), "weight": int64(98), "updatedAt": int64(yesterdayTime)},
				{"height": int64(8), "weight": int64(93), "updatedAt": int64(todayTime)},
			},
			orderBy: true,
		},
	} {
		if test.orderBy {
			test.q = test.q.OrderBy("height", Asc)
		}

		var gotDocs []*DocumentSnapshot
		var err error
		testutil.Retry(t, 5, 5*time.Second, func(r *testutil.R) {
			gotDocs, err = test.q.Documents(ctx).GetAll()
			if err != nil {
				r.Errorf("%s", err.Error())
			}
		})
		if err != nil {
			t.Errorf("#%d: %+v: %v", i, test.q, err)
			continue
		}
		if len(gotDocs) != len(test.want) {
			t.Errorf("#%d: (%q) %+v: got %d wants, want %d", i, test.desc, test.q, len(gotDocs), len(test.want))
			continue
		}
		for j, g := range gotDocs {
			if got, want := g.Data(), test.want[j]; !testEqual(got, want) {
				t.Errorf("#%d: %+v, #%d: got\n%+v\nwant\n%+v", i, test.q, j, got, want)
			}
		}
	}
}

func reverseSlice(s []map[string]interface{}) []map[string]interface{} {
	reversed := make([]map[string]interface{}, len(s))
	for i, j := 0, len(s)-1; i <= j; i, j = i+1, j-1 {
		reversed[i] = s[j]
		reversed[j] = s[i]
	}
	return reversed
}

func testIntegrationQueryDocuments(t *testing.T) {
	ctx := context.Background()
	coll := integrationColl(t)
	h := testHelper{t}
	var wants []map[string]interface{}
	var createdDocRefs []*DocumentRef
	t.Cleanup(func() {
		deleteDocuments(createdDocRefs)
	})
	for i := range 8 {
		doc := coll.NewDoc()
		createdDocRefs = append(createdDocRefs, doc)

		// To support running this test in parallel with the others, use a field name
		// that we don't use anywhere else.
		h.mustCreate(doc, map[string]interface{}{"q": i, "x": 1})
		wants = append(wants, map[string]interface{}{"q": int64(i)})
	}
	q := coll.Select("q")
	for i, test := range []struct {
		desc       string
		q          Query
		want       []map[string]interface{}
		orderBy    bool // Some query types do not allow ordering.
		orderByDir Direction
	}{
		{"Without filters", q, wants, true, 0},
		{"> filter", q.Where("q", ">", 1), wants[2:], true, Asc},
		{"< filter", q.Where("q", "<", 1), wants[:1], true, Asc},
		{"== filter", q.Where("q", "==", 1), wants[1:2], false, 0},
		{"!= filter", q.Where("q", "!=", 0), wants[1:], true, Asc},
		{">= filter", q.Where("q", ">=", 1), wants[1:], true, Asc},
		{"<= filter", q.Where("q", "<=", 1), wants[:2], true, Asc},
		{"in filter", q.Where("q", "in", []int{0}), wants[:1], false, 0},
		{"not-in filter", q.Where("q", "not-in", []int{0, 1}), wants[2:], true, Asc},
		{"WherePath", q.WherePath([]string{"q"}, ">", 1), wants[2:], true, Asc},
		{"Offset with Limit", q.Offset(1).Limit(1), wants[1:2], true, Asc},
		{"StartAt", q.StartAt(1), wants[1:], true, Asc},
		{"StartAfter", q.StartAfter(1), wants[2:], true, Asc},
		{"EndAt", q.EndAt(1), wants[:2], true, Asc},
		{"EndBefore", q.EndBefore(1), wants[:1], true, Asc},
		{"Open range with DESC order", q.StartAfter(6).EndBefore(2), reverseSlice(wants[3:6]), true, Desc},
		{"LimitToLast", q.LimitToLast(2), wants[len(wants)-2:], true, Asc},
		{"StartAfter with LimitToLast", q.StartAfter(2).LimitToLast(2), wants[len(wants)-2:], true, Asc},
		{"StartAt with LimitToLast", q.StartAt(2).LimitToLast(2), wants[len(wants)-2:], true, Asc},
		{"EndBefore with LimitToLast", q.EndBefore(7).LimitToLast(2), wants[5:7], true, Asc},
		{"EndAt with LimitToLast", q.EndAt(7).LimitToLast(2), wants[6:8], true, Asc},
		{"LimitToLast greater than no. of results", q.StartAt(1).EndBefore(2).LimitToLast(3), wants[1:2], true, Asc},
		{"Closed range with LimitToLast ASC order", q.StartAt(2).EndAt(6).LimitToLast(2), wants[5:7], true, Asc},
		{"Left closed right open range with LimitToLast ASC order", q.StartAt(2).EndBefore(6).LimitToLast(2), wants[4:6], true, Asc},
		{"Left open right closed with LimitToLast ASC order", q.StartAfter(2).EndAt(6).LimitToLast(2), wants[5:7], true, Asc},
		{"Open range with LimitToLast ASC order", q.StartAfter(2).EndBefore(6).LimitToLast(2), wants[4:6], true, Asc},
		{"Closed range with LimitToLast DESC order", q.StartAt(6).EndAt(2).LimitToLast(2), reverseSlice(wants[2:4]), true, Desc},
		{"Left closed right open range with LimitToLast DESC order", q.StartAt(6).EndBefore(2).LimitToLast(2), reverseSlice(wants[3:5]), true, Desc},
		{"Left open right closed with LimitToLast DESC order", q.StartAfter(6).EndAt(2).LimitToLast(2), reverseSlice(wants[2:4]), true, Desc},
		{"Open range with LimitToLast DESC order", q.StartAfter(6).EndBefore(2).LimitToLast(2), reverseSlice(wants[3:5]), true, Desc},
	} {
		if test.orderBy {
			test.q = test.q.OrderBy("q", test.orderByDir)
		}
		gotDocs, err := test.q.Documents(ctx).GetAll()
		if err != nil {
			t.Errorf("#%d %v: %+v: %v", i, test.desc, test.q, err)
			continue
		}
		if len(gotDocs) != len(test.want) {
			t.Errorf("#%d %v: %+v: got %d docs, want %d", i, test.desc, test.q, len(gotDocs), len(test.want))
			continue
		}

		docsEqual := true
		docsNotEqualErr := ""
		for j, g := range gotDocs {
			if got, want := g.Data(), test.want[j]; !testEqual(got, want) {
				docsNotEqualErr += fmt.Sprintf("\n\t#%d: got %+v want %+v", j, got, want)
				docsEqual = false
			}
		}
		if !docsEqual {
			t.Errorf("#%d %v: %+v %v", i, test.desc, test.q, docsNotEqualErr)
		}
	}
	_, err := coll.Select("q").Where("x", "==", 1).OrderBy("q", Asc).Documents(ctx).GetAll()
	if getCurrentEdition() == editionStandard {
		codeEq(t, "Where and OrderBy on different fields without an index", codes.FailedPrecondition, err)
	}

	// Using the collection itself as the query should return the full documents.
	allDocs, err := coll.Documents(ctx).GetAll()
	if err != nil {
		t.Fatal(err)
	}
	seen := map[int64]bool{} // "q" values we see.
	for _, d := range allDocs {
		data := d.Data()
		q, ok := data["q"]
		if !ok {
			// A document from another test.
			continue
		}
		if seen[q.(int64)] {
			t.Errorf("%v: duplicate doc", data)
		}
		seen[q.(int64)] = true
		if data["x"] != int64(1) {
			t.Errorf("%v: wrong or missing 'x'", data)
		}
		if len(data) != 2 {
			t.Errorf("%v: want two keys", data)
		}
	}
	if got, want := len(seen), len(wants); got != want {
		t.Errorf("got %d docs with 'q', want %d", len(seen), len(wants))
	}
}

func testIntegrationQueryDocumentsLimitToLastFail(t *testing.T) {
	ctx := context.Background()
	coll := integrationColl(t)
	q := coll.Select("q").OrderBy("q", Asc).LimitToLast(1)
	got, err := q.Documents(ctx).Next()
	if err == nil {
		t.Errorf("got %v doc, want error", got)
	}
}

// Test unary filters.
func testIntegrationQueryUnary(t *testing.T) {
	ctx := context.Background()
	coll := integrationColl(t).NewDoc().Collection(indexedCollection)

	h := testHelper{t}
	docRefs := []*DocumentRef{coll.NewDoc(), coll.NewDoc(), coll.NewDoc()}
	t.Cleanup(func() { deleteDocuments(docRefs) })
	h.mustCreate(docRefs[0], map[string]any{"x": 2, "q": "a", "testNull": true, "testNaN": true})
	h.mustCreate(docRefs[1], map[string]any{"x": 2, "q": nil, "testNull": true, "testNaN": false})
	h.mustCreate(docRefs[2], map[string]any{"x": 2, "q": math.NaN(), "testNull": false, "testNaN": true})
	wantNull := map[string]any{"q": nil}
	wantNaN := map[string]any{"q": math.NaN()}
	wantA := map[string]any{"q": "a"}

	base := coll.Select("q").Where("x", "==", 2)
	baseNull := base.Where("testNull", "==", true)
	baseNaN := base.Where("testNaN", "==", true)
	for _, test := range []struct {
		desc string
		q    Query
		want map[string]any
	}{
		{desc: "IS NULL", q: baseNull.Where("q", "==", nil), want: wantNull},
		{desc: "IS NOT NULL", q: baseNull.Where("q", "!=", nil), want: wantA},
		{desc: "IS NaN", q: baseNaN.Where("q", "==", math.NaN()), want: wantNaN},
		{desc: "IS NOT NaN", q: baseNaN.Where("q", "!=", math.NaN()), want: wantA},
	} {
		t.Run(test.desc, func(t *testing.T) {
			testutil.Retry(t, 5, 5*time.Second, func(r *testutil.R) {
				got, err := test.q.Documents(ctx).GetAll()
				if err != nil {
					r.Errorf("%s", err.Error())
					return
				}
				if len(got) != 1 {
					t.Errorf("got %d responses, want 1", len(got))
					return
				}
				if g, w := got[0].Data(), test.want; !testEqual(g, w) {
					t.Errorf("%v: got %v, want %v", test.q, g, w)
				}
			})
		})
	}
}

// Test the special DocumentID field in queries.
func testIntegrationQueryName(t *testing.T) {
	ctx := context.Background()
	h := testHelper{t}

	checkIDs := func(q Query, wantIDs []string) {
		gots, err := q.Documents(ctx).GetAll()
		if err != nil {
			t.Fatal(err)
		}
		if len(gots) != len(wantIDs) {
			t.Fatalf("got %d, want %d", len(gots), len(wantIDs))
		}
		for i, g := range gots {
			if got, want := g.Ref.ID, wantIDs[i]; got != want {
				t.Errorf("#%d: got %s, want %s", i, got, want)
			}
		}
	}

	coll := integrationColl(t)
	var wantIDs []string
	var docRefs []*DocumentRef
	t.Cleanup(func() {
		deleteDocuments(docRefs)
	})
	for range 3 {
		doc := coll.NewDoc()
		docRefs = append(docRefs, doc)
		h.mustCreate(doc, map[string]interface{}{"nm": 1})
		wantIDs = append(wantIDs, doc.ID)
	}
	sort.Strings(wantIDs)
	q := coll.Where("nm", "==", 1).OrderBy(DocumentID, Asc)
	checkIDs(q, wantIDs)

	// Empty Select.
	q = coll.Select().Where("nm", "==", 1).OrderBy(DocumentID, Asc)
	checkIDs(q, wantIDs)

	// Test cursors with __name__.
	checkIDs(q.StartAt(wantIDs[1]), wantIDs[1:])
	checkIDs(q.EndAt(wantIDs[1]), wantIDs[:2])
}

func testIntegrationQueryNested(t *testing.T) {
	ctx := context.Background()
	h := testHelper{t}
	coll1 := integrationColl(t)
	doc1 := coll1.NewDoc()
	coll2 := doc1.Collection(collectionIDs.New())
	doc2 := coll2.NewDoc()
	t.Cleanup(func() {
		deleteDocuments([]*DocumentRef{doc1, doc2})
	})
	wantData := map[string]interface{}{"x": int64(1)}
	h.mustCreate(doc2, wantData)
	q := coll2.Select("x")
	got, err := q.Documents(ctx).GetAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d docs, want 1", len(got))
	}
	if gotData := got[0].Data(); !testEqual(gotData, wantData) {
		t.Errorf("got\n%+v\nwant\n%+v", gotData, wantData)
	}
}

func testIntegrationRunTransaction(t *testing.T) {
	ctx := context.Background()
	h := testHelper{t}

	type Player struct {
		Name  string
		Score int
		Star  bool `firestore:"*"`
	}

	pat := Player{Name: "Pat", Score: 3, Star: false}
	client := integrationClient(t)
	patDoc := iColl.Doc("pat")
	t.Cleanup(func() {
		deleteDocuments([]*DocumentRef{patDoc})
	})
	var anError error
	incPat := func(_ context.Context, tx *Transaction) error {
		doc, err := tx.Get(patDoc)
		if err != nil {
			return err
		}
		score, err := doc.DataAt("Score")
		if err != nil {
			return err
		}
		// Since the Star field is called "*", we must use DataAtPath to get it.
		star, err := doc.DataAtPath([]string{"*"})
		if err != nil {
			return err
		}
		err = tx.Update(patDoc, []Update{{Path: "Score", Value: int(score.(int64) + 7)}})
		if err != nil {
			return err
		}
		// Since the Star field is called "*", we must use Update to change it.
		err = tx.Update(patDoc,
			[]Update{{FieldPath: []string{"*"}, Value: !star.(bool)}})
		if err != nil {
			return err
		}
		return anError
	}

	h.mustCreate(patDoc, pat)
	err := client.RunTransaction(ctx, incPat)
	if err != nil {
		t.Fatal(err)
	}
	ds := h.mustGet(patDoc)
	var got Player
	if err := ds.DataTo(&got); err != nil {
		t.Fatal(err)
	}
	want := Player{Name: "Pat", Score: 10, Star: true}
	if got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}

	// Function returns error, so transaction is rolled back and no writes happen.
	anError = errors.New("bad")
	err = client.RunTransaction(ctx, incPat)
	if err != anError {
		t.Fatalf("got %v, want %v", err, anError)
	}
	if err := ds.DataTo(&got); err != nil {
		t.Fatal(err)
	}
	// want is same as before.
	if got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func testIntegrationRunTransactionWithRunOptions(t *testing.T) {
	if useEmulator {
		t.Skip("Skipping. Query profiling not supported in emulator.")
	}
	ctx := context.Background()
	client := integrationClient(t)
	testcases, wantDocRefs := getRunWithOptionsTestcases(t)
	t.Cleanup(func() { deleteDocuments(wantDocRefs) })
	numDocs := len(wantDocRefs)
	for _, testcase := range testcases {

		t.Run(testcase.desc, func(t *testing.T) {
			if !contains(testcase.supportedInEditions, getCurrentEdition()) {
				t.Skip("Skipping. Explain options are not supported in RunQuery API for " + getCurrentEdition().String() + " edition.")
			}
			err := client.RunTransaction(ctx, func(_ context.Context, tx *Transaction) error {
				docIter := tx.Documents(iColl.WithRunOptions(testcase.opts...).OrderBy("N", Asc))
				docsRead := 0
				for {
					_, err := docIter.Next()
					if err == iterator.Done {
						break
					}
					if err != nil {
						return fmt.Errorf("Next got %+v, want %+v", err, nil)
					}

					docsRead++

					// There are documents available in the iterator,
					// error should be received
					_, gotExpErr := docIter.ExplainMetrics()
					if docsRead < numDocs && (gotExpErr == nil || !strings.Contains(errMetricsBeforeEnd.Error(), gotExpErr.Error())) {
						fmt.Printf("Error thrown from here %v %v\n", gotExpErr == nil, strings.Contains(errMetricsBeforeEnd.Error(), gotExpErr.Error()))
						return fmt.Errorf("ExplainMetrics got %+v, want %+v", gotExpErr, errMetricsBeforeEnd)
					}
				}

				gotExp, gotExpErr := docIter.ExplainMetrics()
				if gotExpErr != nil {
					return fmt.Errorf("ExplainMetrics got %+v, want %+v", gotExpErr, nil)
				}
				if err := cmpExplainMetrics(gotExp, testcase.wantExplainMetrics); err != nil {
					return fmt.Errorf("ExplainMetrics %+v", err)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}

}

func testIntegrationTransactionGetAll(t *testing.T) {
	ctx := context.Background()
	h := testHelper{t}
	type Player struct {
		Name  string
		Score int
	}
	lee := Player{Name: "Lee", Score: 3}
	sam := Player{Name: "Sam", Score: 1}
	client := integrationClient(t)
	leeDoc := iColl.Doc("lee")
	samDoc := iColl.Doc("sam")
	t.Cleanup(func() {
		deleteDocuments([]*DocumentRef{leeDoc, samDoc})
	})
	h.mustCreate(leeDoc, lee)
	h.mustCreate(samDoc, sam)

	err := client.RunTransaction(ctx, func(_ context.Context, tx *Transaction) error {
		docs, err := tx.GetAll([]*DocumentRef{samDoc, leeDoc})
		if err != nil {
			return err
		}
		for i, want := range []Player{sam, lee} {
			var got Player
			if err := docs[i].DataTo(&got); err != nil {
				return err
			}
			if !testutil.Equal(got, want) {
				return fmt.Errorf("got %+v, want %+v", got, want)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func testIntegrationWatchDocument(t *testing.T) {
	skipIfEdition(t, "Listen queries", editionEnterprise)
	coll := integrationColl(t)
	ctx := context.Background()
	h := testHelper{t}
	doc := coll.NewDoc()
	t.Cleanup(func() {
		deleteDocuments([]*DocumentRef{doc})
	})
	it := doc.Snapshots(ctx)
	defer it.Stop()

	next := func() *DocumentSnapshot {
		snap, err := it.Next()
		if err != nil {
			t.Fatal(err)
		}
		return snap
	}

	snap := next()
	if snap.Exists() {
		t.Fatal("snapshot exists; it should not")
	}
	want := map[string]interface{}{"a": int64(1), "b": "two"}
	h.mustCreate(doc, want)
	snap = next()
	if got := snap.Data(); !testutil.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	h.mustUpdate(doc, []Update{{Path: "a", Value: int64(2)}})
	want["a"] = int64(2)
	snap = next()
	if got := snap.Data(); !testutil.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	h.mustDelete(doc)
	snap = next()
	if snap.Exists() {
		t.Fatal("snapshot exists; it should not")
	}

	h.mustCreate(doc, want)
	snap = next()
	if got := snap.Data(); !testutil.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func testIntegrationArrayUnionCreate(t *testing.T) {
	path := "somePath"
	data := map[string]interface{}{
		path: ArrayUnion("a", "b"),
	}

	doc := integrationColl(t).NewDoc()
	t.Cleanup(func() {
		deleteDocuments([]*DocumentRef{doc})
	})
	h := testHelper{t}
	h.mustCreate(doc, data)
	ds := h.mustGet(doc)
	var gotMap map[string][]string
	if err := ds.DataTo(&gotMap); err != nil {
		t.Fatal(err)
	}
	if _, ok := gotMap[path]; !ok {
		t.Fatalf("expected a %v key in data, got %v", path, gotMap)
	}

	want := []string{"a", "b"}
	for i, v := range gotMap[path] {
		if v != want[i] {
			t.Fatalf("got\n%#v\nwant\n%#v", gotMap[path], want)
		}
	}
}

func testIntegrationArrayUnionUpdate(t *testing.T) {
	doc := integrationColl(t).NewDoc()
	t.Cleanup(func() {
		deleteDocuments([]*DocumentRef{doc})
	})
	h := testHelper{t}
	path := "somePath"

	h.mustCreate(doc, map[string]interface{}{
		path: []string{"a", "b"},
	})
	fpus := []Update{
		{
			Path:  path,
			Value: ArrayUnion("this should be added"),
		},
	}
	h.mustUpdate(doc, fpus)
	ds := h.mustGet(doc)
	var gotMap map[string][]string
	if err := ds.DataTo(&gotMap); err != nil {
		t.Fatal(err)
	}
	if _, ok := gotMap[path]; !ok {
		t.Fatalf("expected a %v key in data, got %v", path, gotMap)
	}

	want := []string{"a", "b", "this should be added"}
	for i, v := range gotMap[path] {
		if v != want[i] {
			t.Fatalf("got\n%#v\nwant\n%#v", gotMap[path], want)
		}
	}
}

func testIntegrationArrayUnionSet(t *testing.T) {
	coll := integrationColl(t)
	h := testHelper{t}
	path := "somePath"

	doc := coll.NewDoc()
	t.Cleanup(func() {
		deleteDocuments([]*DocumentRef{doc})
	})
	newData := map[string]interface{}{
		path: ArrayUnion("a", "b"),
	}
	h.mustSet(doc, newData)
	ds := h.mustGet(doc)
	var gotMap map[string][]string
	if err := ds.DataTo(&gotMap); err != nil {
		t.Fatal(err)
	}
	if _, ok := gotMap[path]; !ok {
		t.Fatalf("expected a %v key in data, got %v", path, gotMap)
	}

	want := []string{"a", "b"}
	for i, v := range gotMap[path] {
		if v != want[i] {
			t.Fatalf("got\n%#v\nwant\n%#v", gotMap[path], want)
		}
	}
}

func testIntegrationArrayRemoveCreate(t *testing.T) {
	doc := integrationColl(t).NewDoc()
	t.Cleanup(func() {
		deleteDocuments([]*DocumentRef{doc})
	})
	h := testHelper{t}
	path := "somePath"

	h.mustCreate(doc, map[string]interface{}{
		path: ArrayRemove("a", "b"),
	})

	ds := h.mustGet(doc)
	var gotMap map[string][]string
	if err := ds.DataTo(&gotMap); err != nil {
		t.Fatal(err)
	}
	if _, ok := gotMap[path]; !ok {
		t.Fatalf("expected a %v key in data, got %v", path, gotMap)
	}

	// A create with arrayRemove results in an empty array.
	want := []string(nil)
	if !testEqual(gotMap[path], want) {
		t.Fatalf("got\n%#v\nwant\n%#v", gotMap[path], want)
	}
}

func testIntegrationArrayRemoveUpdate(t *testing.T) {
	doc := integrationColl(t).NewDoc()
	t.Cleanup(func() {
		deleteDocuments([]*DocumentRef{doc})
	})
	h := testHelper{t}
	path := "somePath"

	h.mustCreate(doc, map[string]interface{}{
		path: []string{"a", "this should be removed", "c"},
	})
	fpus := []Update{
		{
			Path:  path,
			Value: ArrayRemove("this should be removed"),
		},
	}
	h.mustUpdate(doc, fpus)
	ds := h.mustGet(doc)
	var gotMap map[string][]string
	if err := ds.DataTo(&gotMap); err != nil {
		t.Fatal(err)
	}
	if _, ok := gotMap[path]; !ok {
		t.Fatalf("expected a %v key in data, got %v", path, gotMap)
	}

	want := []string{"a", "c"}
	for i, v := range gotMap[path] {
		if v != want[i] {
			t.Fatalf("got\n%#v\nwant\n%#v", gotMap[path], want)
		}
	}
}

func testIntegrationArrayRemoveSet(t *testing.T) {
	coll := integrationColl(t)
	h := testHelper{t}
	path := "somePath"

	doc := coll.NewDoc()
	t.Cleanup(func() {
		deleteDocuments([]*DocumentRef{doc})
	})
	newData := map[string]interface{}{
		path: ArrayRemove("a", "b"),
	}
	h.mustSet(doc, newData)
	ds := h.mustGet(doc)
	var gotMap map[string][]string
	if err := ds.DataTo(&gotMap); err != nil {
		t.Fatal(err)
	}
	if _, ok := gotMap[path]; !ok {
		t.Fatalf("expected a %v key in data, got %v", path, gotMap)
	}

	want := []string(nil)
	if !testEqual(gotMap[path], want) {
		t.Fatalf("got\n%#v\nwant\n%#v", gotMap[path], want)
	}
}

func makeFieldTransform(transform string, value interface{}) interface{} {
	switch transform {
	case "inc":
		return FieldTransformIncrement(value)
	case "max":
		return FieldTransformMaximum(value)
	case "min":
		return FieldTransformMinimum(value)
	}
	panic(fmt.Sprintf("Invalid transform %v", transform))
}

func testIntegrationFieldTransformsCreate(t *testing.T) {
	for _, transform := range []string{"inc", "max", "min"} {
		t.Run(transform, func(t *testing.T) {
			doc := integrationColl(t).NewDoc()
			t.Cleanup(func() {
				deleteDocuments([]*DocumentRef{doc})
			})
			h := testHelper{t}
			path := "somePath"
			want := 7

			h.mustCreate(doc, map[string]interface{}{
				path: makeFieldTransform(transform, want),
			})

			ds := h.mustGet(doc)
			var gotMap map[string]int
			if err := ds.DataTo(&gotMap); err != nil {
				t.Fatal(err)
			}
			if _, ok := gotMap[path]; !ok {
				t.Fatalf("expected a %v key in data, got %v", path, gotMap)
			}

			if gotMap[path] != want {
				t.Fatalf("want %d, got %d", want, gotMap[path])
			}
		})
	}
}

// Also checks that all appropriate types are supported.
func testIntegrationFieldTransformsUpdate(t *testing.T) {
	type MyInt = int // Test a custom type.
	for _, tc := range []struct {
		// All three should be same type.
		start interface{}
		val   interface{}
		inc   interface{}
		max   interface{}
		min   interface{}

		wantErr bool
	}{
		{start: int(7), val: int(4), inc: int(11), max: int(7), min: int(4)},
		{start: int8(2), val: int8(4), inc: int8(6), max: int8(4), min: int8(2)},
		{start: int16(7), val: int16(4), inc: int16(11), max: int16(7), min: int16(4)},
		{start: int32(7), val: int32(4), inc: int32(11), max: int32(7), min: int32(4)},
		{start: int64(7), val: int64(4), inc: int64(11), max: int64(7), min: int64(4)},
		{start: uint8(7), val: uint8(4), inc: uint8(11), max: uint8(7), min: uint8(4)},
		{start: uint16(7), val: uint16(4), inc: uint16(11), max: int16(7), min: int16(4)},
		{start: uint32(7), val: uint32(4), inc: uint32(11), max: int32(7), min: int32(4)},
		{start: float32(7.7), val: float32(4.1), inc: float32(11.8), max: float32(7.7), min: float32(4.1)},
		{start: float64(2.2), val: float64(4.1), inc: float64(6.3), max: float64(4.1), min: float64(2.2)},
		{start: MyInt(7), val: MyInt(4), inc: MyInt(11), max: MyInt(7), min: MyInt(4)},
		{start: 7, val: "strings are not allowed", wantErr: true},
		{start: 7, val: uint(3), wantErr: true},
		{start: 7, val: uint64(3), wantErr: true},
	} {
		for _, transform := range []string{"inc", "max", "min"} {
			t.Run(transform, func(t *testing.T) {
				typeStr := reflect.TypeOf(tc.val).String()
				t.Run(typeStr, func(t *testing.T) {
					doc := integrationColl(t).NewDoc()
					t.Cleanup(func() {
						deleteDocuments([]*DocumentRef{doc})
					})
					h := testHelper{t}
					path := "somePath"

					h.mustCreate(doc, map[string]interface{}{
						path: tc.start,
					})
					fpus := []Update{
						{
							Path:  path,
							Value: makeFieldTransform(transform, tc.val),
						},
					}
					_, err := doc.Update(context.Background(), fpus)
					if err != nil {
						if tc.wantErr {
							return
						}
						h.t.Fatalf("%s: updating: %v", loc(), err)
					}
					ds := h.mustGet(doc)
					var gotMap map[string]interface{}
					if err := ds.DataTo(&gotMap); err != nil {
						t.Fatal(err)
					}

					var want interface{}
					switch transform {
					case "inc":
						want = tc.inc
					case "max":
						want = tc.max
					case "min":
						want = tc.min
					default:
						t.Fatalf("unsupported transform type %s", transform)
					}

					switch want.(type) {
					case int, int8, int16, int32, int64:
						if _, ok := gotMap[path]; !ok {
							t.Fatalf("expected a %v key in data, got %v", path, gotMap)
						}
						if got, want := reflect.ValueOf(gotMap[path]).Int(), reflect.ValueOf(want).Int(); got != want {
							t.Fatalf("want %v, got %v", want, got)
						}
					case uint8, uint16, uint32:
						if _, ok := gotMap[path]; !ok {
							t.Fatalf("expected a %v key in data, got %v", path, gotMap)
						}
						if got, want := uint64(reflect.ValueOf(gotMap[path]).Int()), reflect.ValueOf(want).Uint(); got != want {
							t.Fatalf("want %v, got %v", want, got)
						}
					case float32, float64:
						if _, ok := gotMap[path]; !ok {
							t.Fatalf("expected a %v key in data, got %v", path, gotMap)
						}
						const precision = 1e-6 // Floats are never precisely comparable.
						if got, want := reflect.ValueOf(gotMap[path]).Float(), reflect.ValueOf(want).Float(); math.Abs(got-want) > precision {
							t.Fatalf("want %v, got %v", want, got)
						}
					default:
						// Either some unsupported type was added without specifying
						// wantErr, or a supported type needs to be added to this
						// switch statement.
						t.Fatalf("unsupported type %T", want)
					}
				})
			})
		}
	}
}

func testIntegrationFieldTransformsSet(t *testing.T) {
	for _, transform := range []string{"inc", "max", "min"} {
		t.Run(transform, func(t *testing.T) {
			coll := integrationColl(t)
			h := testHelper{t}
			path := "somePath"
			want := 9

			doc := coll.NewDoc()
			t.Cleanup(func() {
				deleteDocuments([]*DocumentRef{doc})
			})
			newData := map[string]interface{}{
				path: makeFieldTransform(transform, want),
			}
			h.mustSet(doc, newData)
			ds := h.mustGet(doc)
			var gotMap map[string]int
			if err := ds.DataTo(&gotMap); err != nil {
				t.Fatal(err)
			}
			if _, ok := gotMap[path]; !ok {
				t.Fatalf("expected a %v key in data, got %v", path, gotMap)
			}

			if gotMap[path] != want {
				t.Fatalf("want %d, got %d", want, gotMap[path])
			}
		})
	}
}

type imap map[string]interface{}

func testIntegrationSerializeDeserializeWatchQuery(t *testing.T) {
	skipIfEdition(t, "PartitionQuery", editionEnterprise)
	h := testHelper{t}
	collID := collectionIDs.New()
	ctx := context.Background()
	client := integrationClient(t)

	partitionedQueries, err := client.CollectionGroup(collID).GetPartitionedQueries(ctx, 10)
	h.failIfNotNil(err)

	qProtoBytes, err := partitionedQueries[0].Serialize()
	h.failIfNotNil(err)

	q, err := client.CollectionGroup(collID).Deserialize(qProtoBytes)
	h.failIfNotNil(err)

	qSnapIt := q.Snapshots(ctx)
	defer qSnapIt.Stop()

	// Check if at least one snapshot exists
	_, err = qSnapIt.Next()
	if err == iterator.Done {
		t.Fatalf("Expected snapshot, found none")
	}

	// Add new document to query results
	createdDocRefs := h.mustCreateMulti(collID, []testDocument{
		{data: map[string]interface{}{"some-key": "should-be-found"}},
	})
	wds := h.mustGet(createdDocRefs[0])

	// Check if new snapshot is available
	qSnap, err := qSnapIt.Next()
	if err == iterator.Done {
		t.Fatalf("Expected snapshot, found none")
	}

	// Check the changes in snapshot
	if len(qSnap.Changes) != 1 {
		t.Fatalf("Expected one change, found none")
	}

	wantChange := DocumentChange{Kind: DocumentAdded, Doc: wds, OldIndex: -1, NewIndex: 0}
	gotChange := qSnap.Changes[0]
	copts := append([]cmp.Option{cmpopts.IgnoreFields(DocumentSnapshot{}, "ReadTime")}, cmpOpts...)
	if diff := testutil.Diff(gotChange, wantChange, copts...); diff != "" {
		t.Errorf("got: %v, want: %v, diff: %v", gotChange, wantChange, diff)
	}
}

func testIntegrationWatchQuery(t *testing.T) {
	skipIfEdition(t, "Listen queries", editionEnterprise)
	ctx := context.Background()
	coll := integrationColl(t)
	h := testHelper{t}

	q := coll.Where("e", ">", 1).OrderBy("e", Asc)
	it := q.Snapshots(ctx)
	defer it.Stop()

	next := func() ([]*DocumentSnapshot, []DocumentChange) {
		qsnap, err := it.Next()
		if err != nil {
			t.Fatal(err)
		}
		if qsnap.ReadTime.IsZero() {
			t.Fatal("zero time")
		}
		ds, err := qsnap.Documents.GetAll()
		if err != nil {
			t.Fatal(err)
		}
		if qsnap.Size != len(ds) {
			t.Fatalf("Size=%d but we have %d docs", qsnap.Size, len(ds))
		}
		return ds, qsnap.Changes
	}

	copts := append([]cmp.Option{cmpopts.IgnoreFields(DocumentSnapshot{}, "ReadTime")}, cmpOpts...)
	check := func(msg string, wantd []*DocumentSnapshot, wantc []DocumentChange) {
		gotd, gotc := next()
		if diff := testutil.Diff(gotd, wantd, copts...); diff != "" {
			t.Errorf("%s: %s", msg, diff)
		}
		if diff := testutil.Diff(gotc, wantc, copts...); diff != "" {
			t.Errorf("%s: %s", msg, diff)
		}
	}

	check("initial", nil, nil)
	doc1 := coll.NewDoc()
	h.mustCreate(doc1, imap{"e": int64(2), "b": "two"})
	wds := h.mustGet(doc1)
	check("one",
		[]*DocumentSnapshot{wds},
		[]DocumentChange{{Kind: DocumentAdded, Doc: wds, OldIndex: -1, NewIndex: 0}})

	// Add a doc that does not match. We won't see a snapshot  for this.
	doc2 := coll.NewDoc()
	h.mustCreate(doc2, imap{"e": int64(1)})

	// Update the first doc. We should see the change. We won't see doc2.
	oldWDS := wds
	h.mustUpdate(doc1, []Update{{Path: "e", Value: int64(3)}})
	wds = h.mustGet(doc1)
	check("update",
		[]*DocumentSnapshot{wds},
		[]DocumentChange{{Kind: DocumentModified, Doc: wds, OldDoc: oldWDS, OldIndex: 0, NewIndex: 0}})

	// Now update doc so that it is not in the query. We should see a snapshot with no docs.
	oldWDS = wds
	h.mustUpdate(doc1, []Update{{Path: "e", Value: int64(0)}})
	check("update2", nil, []DocumentChange{{Kind: DocumentRemoved, Doc: oldWDS, OldDoc: oldWDS, OldIndex: 0, NewIndex: -1}})

	// Add two docs out of order. We should see them in order.
	doc3 := coll.NewDoc()
	doc4 := coll.NewDoc()
	want3 := imap{"e": int64(5)}
	want4 := imap{"e": int64(4)}
	h.mustCreate(doc3, want3)
	h.mustCreate(doc4, want4)
	wds4 := h.mustGet(doc4)
	wds3 := h.mustGet(doc3)
	check("two#1",
		[]*DocumentSnapshot{wds3},
		[]DocumentChange{{Kind: DocumentAdded, Doc: wds3, OldIndex: -1, NewIndex: 0}})
	check("two#2",
		[]*DocumentSnapshot{wds4, wds3},
		[]DocumentChange{{Kind: DocumentAdded, Doc: wds4, OldIndex: -1, NewIndex: 0}})
	// Delete a doc.
	h.mustDelete(doc4)
	check("after del", []*DocumentSnapshot{wds3}, []DocumentChange{{Kind: DocumentRemoved, Doc: wds4, OldDoc: wds4, OldIndex: 0, NewIndex: -1}})

	t.Cleanup(func() {
		deleteDocuments([]*DocumentRef{doc1, doc2, doc3})
	})
}

func testIntegrationWatchQueryCancel(t *testing.T) {
	skipIfEdition(t, "Listen queries", editionEnterprise)
	ctx := context.Background()
	coll := integrationColl(t)

	q := coll.Where("e", ">", 1).OrderBy("e", Asc)
	ctx, cancel := context.WithCancel(ctx)
	it := q.Snapshots(ctx)
	defer it.Stop()

	// First call opens the stream.
	_, err := it.Next()
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	_, err = it.Next()
	codeEq(t, "after cancel", codes.Canceled, err)
}

func testIntegrationMissingDocs(t *testing.T) {
	skipIfEdition(t, "show_missing", editionEnterprise)
	ctx := context.Background()
	h := testHelper{t}
	client := integrationClient(t)
	coll := client.Collection(collectionIDs.New())
	dr1 := coll.NewDoc()
	dr2 := coll.NewDoc()
	dr3 := dr2.Collection("sub").NewDoc()
	h.mustCreate(dr1, integrationTestMap)
	defer h.mustDelete(dr1)
	h.mustCreate(dr3, integrationTestMap)
	defer h.mustDelete(dr3)

	// dr1 is a document in coll. dr2 was never created, but there are documents in
	// its sub-collections. It is "missing".
	// The Collection.DocumentRefs method includes missing document refs.
	want := []string{dr1.Path, dr2.Path}
	drs, err := coll.DocumentRefs(ctx).GetAll()
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, dr := range drs {
		got = append(got, dr.Path)
	}
	sort.Strings(want)
	sort.Strings(got)
	if !testutil.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}

	t.Cleanup(func() {
		deleteDocuments([]*DocumentRef{dr2})
	})
}

func testIntegrationCollectionGroupQueries(t *testing.T) {
	shouldBeFoundID := collectionIDs.New()
	shouldNotBeFoundID := collectionIDs.New()

	ctx := context.Background()
	h := testHelper{t}
	client := integrationClient(t)
	cr1 := client.Collection(shouldBeFoundID)
	dr1 := cr1.Doc("should-be-found-1")
	h.mustCreate(dr1, map[string]string{"some-key": "should-be-found"})
	t.Cleanup(func() { deleteDocuments([]*DocumentRef{dr1}) })

	dr1.Collection(shouldBeFoundID)
	dr2 := cr1.Doc("should-be-found-2")
	h.mustCreate(dr2, map[string]string{"some-key": "should-be-found"})
	t.Cleanup(func() { deleteDocuments([]*DocumentRef{dr2}) })

	cr3 := client.Collection(shouldNotBeFoundID)
	dr3 := cr3.Doc("should-not-be-found")
	h.mustCreate(dr3, map[string]string{"some-key": "should-NOT-be-found"})
	t.Cleanup(func() { deleteDocuments([]*DocumentRef{dr3}) })

	cg := client.CollectionGroup(shouldBeFoundID)
	snaps, err := cg.Documents(ctx).GetAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(snaps) != 2 {
		t.Fatalf("expected 2 snapshots but got %d", len(snaps))
	}
	if snaps[0].Ref.ID != "should-be-found-1" {
		t.Fatalf("expected ID 'should-be-found-1', got %s", snaps[0].Ref.ID)
	}
	if snaps[1].Ref.ID != "should-be-found-2" {
		t.Fatalf("expected ID 'should-be-found-2', got %s", snaps[1].Ref.ID)
	}
}

func codeEq(t *testing.T, msg string, code codes.Code, err error) {
	if status.Code(err) != code {
		t.Fatalf("%s:\ngot <%v>\nwant code %s", msg, err, code)
	}
}

func loc() string {
	_, file, line, ok := runtime.Caller(2)
	if !ok {
		return "???"
	}
	return fmt.Sprintf("%s:%d", filepath.Base(file), line)
}

func copyMap(m map[string]interface{}) map[string]interface{} {
	c := map[string]interface{}{}
	maps.Copy(c, m)
	return c
}

func checkTimeBetween(t *testing.T, got, low, high time.Time) {
	// Allow slack for clock skew.
	const slack = 4 * time.Second
	low = low.Add(-slack)
	high = high.Add(slack)
	if got.Before(low) || got.After(high) {
		t.Fatalf("got %s, not in [%s, %s]", got, low, high)
	}
}

type testHelper struct {
	t *testing.T
}

func (h testHelper) failIfNotNil(err error) {
	if err != nil {
		h.t.Fatal(err)
	}
}

type testDocument struct {
	id   string
	data map[string]interface{}
}

func (h testHelper) mustCreateMulti(collectionPath string, docsData []testDocument) []*DocumentRef {
	client := integrationClient(h.t)
	collRef := client.Collection(collectionPath)
	docsCreated := []*DocumentRef{}
	for _, data := range docsData {
		var docRef *DocumentRef
		if len(data.id) == 0 {
			docRef = collRef.NewDoc()
		} else {
			docRef = collRef.Doc(data.id)
		}
		h.mustCreate(docRef, data.data)
		docsCreated = append(docsCreated, docRef)
	}

	h.t.Cleanup(func() {
		deleteDocuments(docsCreated)
	})

	return docsCreated
}

func (h testHelper) mustCreate(doc *DocumentRef, data interface{}) *WriteResult {
	wr, err := doc.Create(context.Background(), data)
	if err != nil {
		h.t.Fatalf("%s: creating: %v", loc(), err)
	}
	return wr
}

func (h testHelper) mustUpdate(doc *DocumentRef, updates []Update) *WriteResult {
	wr, err := doc.Update(context.Background(), updates)
	if err != nil {
		h.t.Fatalf("%s: updating: %v", loc(), err)
	}
	return wr
}

func (h testHelper) mustGet(doc *DocumentRef) *DocumentSnapshot {
	d, err := doc.Get(context.Background())
	if err != nil {
		h.t.Fatalf("%s: getting: %v", loc(), err)
	}
	return d
}

func (h testHelper) mustDelete(doc *DocumentRef) *WriteResult {
	wr, err := doc.Delete(context.Background())
	if err != nil {
		h.t.Fatalf("%s: updating: %v", loc(), err)
	}
	return wr
}

func (h testHelper) mustSet(doc *DocumentRef, data interface{}, opts ...SetOption) *WriteResult {
	wr, err := doc.Set(context.Background(), data, opts...)
	if err != nil {
		h.t.Fatalf("%s: updating: %v", loc(), err)
	}
	return wr
}

func TestDetectProjectID(t *testing.T) {
	if testing.Short() {
		t.Skip("Integration tests skipped in short mode")
	}
	ctx := context.Background()

	creds := testutil.Credentials(ctx)
	if creds == nil {
		t.Skip("Integration tests skipped. See CONTRIBUTING.md for details")
	}

	// Use creds with project ID.
	if c, err := NewClient(ctx, DetectProjectID, option.WithCredentials(creds)); err != nil {
		t.Errorf("NewClient: %v", err)
	} else {
		c.Close()
	}

	ts := testutil.ErroringTokenSource{}
	// Try to use creds without project ID.
	t.Setenv("GOOGLE_CLOUD_PROJECT", "")
	_, err := NewClient(ctx, DetectProjectID, option.WithTokenSource(ts))
	if err == nil || err.Error() != "unable to detect projectID, please refer to docs for DetectProjectID" {
		t.Errorf("expected an error while using TokenSource that does not have a project ID")
	}
}

func testIntegrationColGroupRefPartitions(t *testing.T) {
	skipIfEdition(t, "PartitionQuery", editionEnterprise)
	h := testHelper{t}
	client := integrationClient(t)
	coll := client.Collection(collectionIDs.New())
	ctx := context.Background()

	// Create a doc in the test collection so a collectionID is live for testing
	doc := coll.NewDoc()
	h.mustCreate(doc, integrationTestMap)
	defer doc.Delete(ctx)

	// Verify partitions are within an expected range. Paritioning isn't exact
	// so a fuzzy count needs to be used.
	for idx, tc := range []struct {
		collectionID              string
		minExpectedPartitionCount int
		maxExpectedPartitionCount int
	}{
		// Verify no failures if a collection doesn't exist
		{collectionID: "does-not-exist", minExpectedPartitionCount: 1, maxExpectedPartitionCount: 1},
		// Verify a collectionID with a small number of results returns a partition
		{collectionID: coll.collectionID, minExpectedPartitionCount: 1, maxExpectedPartitionCount: 2},
	} {
		colGroup := iClient.CollectionGroup(tc.collectionID)
		partitions, err := colGroup.GetPartitionedQueries(ctx, 10)
		if err != nil {
			t.Fatalf("getPartitions: received unexpected error: %v", err)
		}
		got, minWant, maxWant := len(partitions), tc.minExpectedPartitionCount, tc.maxExpectedPartitionCount
		if got < minWant || got > maxWant {
			t.Errorf(
				"Unexpected Partition Count:index:%d, got %d, want min:%d max:%d",
				idx, got, minWant, maxWant,
			)
			for _, v := range partitions {
				t.Errorf(
					"Partition: startDoc:%v, endDoc:%v, startVals:%v, endVals:%v",
					v.startDoc, v.endDoc, v.startVals, v.endVals,
				)
			}
		}
	}

	t.Cleanup(func() {
		deleteDocuments([]*DocumentRef{doc})
	})

}

func testIntegrationColGroupRefPartitionsLarge(t *testing.T) {
	skipIfEdition(t, "PartitionQuery", editionEnterprise)
	// Create collection with enough documents to have multiple partitions.
	client := integrationClient(t)
	coll := client.Collection(collectionIDs.New())
	collectionID := coll.collectionID

	ctx := context.Background()

	documentCount := 2*128 + 127 // Minimum partition size is 128.

	// Create documents in a collection sufficient to trigger multiple partitions.
	batch := iClient.Batch()
	deleteBatch := iClient.Batch()
	for i := range documentCount {
		doc := coll.Doc(fmt.Sprintf("doc%d", i))
		batch.Create(doc, integrationTestMap)
		deleteBatch.Delete(doc)
	}
	batch.Commit(ctx)
	defer deleteBatch.Commit(ctx)

	// Verify that we retrieve 383 documents for the colGroup (128*2 + 127)
	colGroup := iClient.CollectionGroup(collectionID)
	docs, err := colGroup.Documents(ctx).GetAll()
	if err != nil {
		t.Fatalf("GetAll(): received unexpected error: %v", err)
	}
	if got, want := len(docs), documentCount; got != want {
		t.Errorf("Unexpected number of documents in collection group: got %d, want %d", got, want)
	}

	// Get partitions, allow up to 10 to come back, expect less will be returned.
	partitions, err := colGroup.GetPartitionedQueries(ctx, 10)
	if err != nil {
		t.Fatalf("GetPartitionedQueries: received unexpected error: %v", err)
	}
	if len(partitions) < 2 {
		t.Errorf("Unexpected Partition Count. Expected 2 or more: got %d, want 2+", len(partitions))
	}

	// Verify that we retrieve 383 documents across all partitions. (128*2 + 127)
	totalCount := 0
	for _, query := range partitions {
		allDocs, err := query.Documents(ctx).GetAll()
		if err != nil {
			t.Fatalf("GetAll(): received unexpected error: %v", err)
		}
		totalCount += len(allDocs)

		// Verify that serialization round-trips. Check that the same results are
		// returned even if we use the proto converted query
		queryBytes, err := query.Serialize()
		if err != nil {
			t.Fatalf("Serialize error: %v", err)
		}
		q, err := iClient.CollectionGroup("DNE").Deserialize(queryBytes)
		if err != nil {
			t.Fatalf("Deserialize error: %v", err)
		}

		protoReturnedDocs, err := q.Documents(ctx).GetAll()
		if err != nil {
			t.Fatalf("GetAll error: %v", err)
		}
		if len(allDocs) != len(protoReturnedDocs) {
			t.Fatalf("Expected document count to be the same on both query runs: %v", err)
		}

		t.Cleanup(func() {
			deleteDocumentSnapshots(allDocs)
		})
	}

	if got, want := totalCount, documentCount; got != want {
		t.Errorf("Unexpected number of documents across partitions: got %d, want %d", got, want)
	}
}

func testIntegrationNewClientWithDatabase(t *testing.T) {
	if testing.Short() {
		t.Skip("Integration tests skipped in short mode")
	}
	if iClient == nil {
		t.Skip("Integration test skipped: did not create client")
	}
	for _, tc := range []struct {
		desc    string
		dbName  string
		wantErr bool
		opt     []option.ClientOption
	}{
		{
			desc:    "Success",
			dbName:  testParams[databaseIDKey].(string),
			wantErr: false,
		},
		{
			desc:    "Error from NewClient bubbled to NewClientWithDatabase",
			dbName:  testParams[databaseIDKey].(string),
			wantErr: true,
			opt:     []option.ClientOption{option.WithCredentialsFile("non existent filepath")},
		},
	} {
		ctx := context.Background()
		c, err := NewClientWithDatabase(ctx, iClient.projectID, tc.dbName, tc.opt...)
		if err != nil && !tc.wantErr {
			t.Errorf("NewClientWithDatabase: %s got %v want nil", tc.desc, err)
		} else if err == nil && tc.wantErr {
			t.Errorf("NewClientWithDatabase: %s got %v wanted error", tc.desc, err)
		} else if err == nil && c.databaseID != tc.dbName {
			t.Errorf("NewClientWithDatabase: %s got %v want %v", tc.desc, c.databaseID, tc.dbName)
		}
		if c != nil {
			c.Close()
		}
	}
}

// testIntegrationBulkWriterSet tests setting values and serverTimeStamp in single write.
func testIntegrationBulkWriterSet(t *testing.T) {
	doc := iColl.NewDoc()
	t.Cleanup(func() {
		deleteDocuments([]*DocumentRef{doc})
	})
	c := integrationClient(t)
	ctx := context.Background()
	bw := c.BulkWriter(ctx)

	f := copyMap(integrationTestMap)
	f["serverTimeStamp"] = ServerTimestamp
	_, err := bw.Set(doc, f)
	if err != nil {
		t.Errorf("bulkwriter: error performing a set write: %v\n", err)
	}
	bw.End()
}

func testIntegrationBulkWriterCreate(t *testing.T) {
	c := integrationClient(t)
	ctx := context.Background()

	type BWDoc struct {
		A int
	}

	docRef := iColl.Doc(fmt.Sprintf("bw_create_1_%d", time.Now().Unix()))
	var docRefs []*DocumentRef
	docRefs = append(docRefs, docRef)
	t.Cleanup(func() {
		deleteDocuments(docRefs)
	})

	_, err := docRef.Create(ctx, BWDoc{A: 6})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	doc := BWDoc{A: 5}
	testcases := []struct {
		desc           string
		ref            *DocumentRef
		wantStatusCode codes.Code
	}{
		{
			desc:           "Successful",
			ref:            iColl.Doc(fmt.Sprintf("bw_create_2_%d", time.Now().Unix())),
			wantStatusCode: codes.OK,
		},
		{
			desc:           "Already exists error",
			ref:            docRef,
			wantStatusCode: codes.AlreadyExists,
		},
	}

	// Add successfully created testcases ref to cleanup list
	for _, tc := range testcases {
		if tc.wantStatusCode == codes.OK {
			docRefs = append(docRefs, tc.ref)
		}
	}
	for _, testcase := range testcases {
		bw := c.BulkWriter(ctx)

		bwJob, err := bw.Create(testcase.ref, doc)
		if err != nil {
			t.Errorf("%v Create %v", testcase.desc, err)
			continue
		}
		bw.Flush()

		_, gotErr := bwJob.Results()
		if status.Code(gotErr) != testcase.wantStatusCode {
			t.Errorf("%q: Mismatch in error got: %v, want: %q", testcase.desc, status.Code(gotErr), testcase.wantStatusCode)
		}
	}
}

func testIntegrationBulkWriter(t *testing.T) {
	doc := iColl.NewDoc()
	docRefs := []*DocumentRef{doc}
	t.Cleanup(func() {
		deleteDocuments(docRefs)
	})
	c := integrationClient(t)
	ctx := context.Background()
	bw := c.BulkWriter(ctx)

	f := integrationTestMap
	j, err := bw.Create(doc, f)

	if err != nil {
		t.Errorf("bulkwriter: error creating write to database: %v\n", err)
	}

	bw.Flush()              // This blocks
	res, err := j.Results() // so does this

	if err != nil {
		t.Errorf("bulkwriter: error getting write results: %v\n", err)
	}

	if res == nil {
		t.Error("bulkwriter: write attempt returned nil results")
	}

	numNewWrites := 21 // 20 is the threshold at which the bundler should start sending requests
	var jobs []*BulkWriterJob

	// Test a slew of writes sent at the BulkWriter
	for range numNewWrites {
		d := iColl.NewDoc()
		docRefs = append(docRefs, d)
		jb, err := bw.Create(d, f)

		if err != nil {
			t.Errorf("bulkwriter: error creating write to database: %v\n", err)
		}

		jobs = append(jobs, jb)
	}

	bw.End() // This calls Flush() in the background.

	for _, j := range jobs {
		res, err = j.Results()
		if err != nil {
			t.Errorf("bulkwriter: error getting write results: %v\n", err)
		}

		if res == nil {
			t.Error("bulkwriter: write attempt returned nil results")
		}
	}
}

func aggResultsEquals(r *testutil.R, m1, m2 AggregationResult) bool {
	if len(m1) != len(m2) {
		r.Errorf("aggResultsEquals: length mismatch, len(m1)=%d, len(m2)=%d", len(m1), len(m2))
		return false
	}
	for k, v1 := range m1 {
		v2, ok := m2[k]
		if !ok {
			r.Errorf("aggResultsEquals: key %q not found in m2", k)
			return false
		}
		pbVal1, ok1 := v1.(*pb.Value)
		pbVal2, ok2 := v2.(*pb.Value)
		if !ok1 || !ok2 {
			r.Errorf("aggResultsEquals: type assertion to *pb.Value failed for key %q (ok1=%t, ok2=%t)", k, ok1, ok2)
			return false
		}
		if diff := testutil.Diff(pbVal1, pbVal2, cmpopts.IgnoreUnexported(pb.Value{})); diff != "" {
			r.Errorf("aggResultsEquals: failed for key %q\nv1=%v\nv2=%v\ndiff: got=-, want=+\n%v", k, pbVal1, pbVal2, diff)
			return false
		}
	}
	return true
}

func testIntegrationAggregationQueries(t *testing.T) {
	ctx := context.Background()
	coll := integrationColl(t).NewDoc().Collection(indexedCollection)
	client := integrationClient(t)

	h := testHelper{t}
	docs := []map[string]interface{}{
		{"weight": 1.5, "volume": 99, "model": "A"},
		{"weight": 2.6, "volume": 98, "model": "A"},
		{"weight": 3.7, "volume": 97, "model": "B"},
		{"weight": 4.8, "volume": 96, "model": "B"},
		{"weight": 5.9, "volume": 95, "model": "C"},
		{"weight": 6.0, "volume": 94, "model": "B"},
		{"weight": 7.1, "volume": 93, "model": "C"},
		{"weight": 8.2, "volume": 93, "model": "A"},
	}
	docRefs := []*DocumentRef{}
	t.Cleanup(func() {
		deleteDocuments(docRefs)
	})
	for _, doc := range docs {
		newDoc := coll.NewDoc()
		docRefs = append(docRefs, newDoc)
		h.mustCreate(newDoc, doc)
	}

	query := coll.Where("weight", ">=", 1)

	limitQuery := coll.Where("weight", ">=", 1).OrderBy("weight", Asc).Limit(4)
	limitToLastQuery := coll.Where("weight", ">=", 2.6).OrderBy("weight", Asc).LimitToLast(4)

	startAtQuery := coll.Where("weight", ">=", 2.6).OrderBy("weight", Asc).StartAt(3.7)
	startAfterQuery := coll.Where("weight", ">=", 2.6).OrderBy("weight", Asc).StartAfter(3.7)

	endAtQuery := coll.Where("weight", ">=", 2.6).OrderBy("weight", Asc).EndAt(7.1)
	endBeforeQuery := coll.Where("weight", ">=", 2.6).OrderBy("weight", Asc).EndBefore(7.1)

	emptyResultsQuery := coll.Where("weight", "<", 1)
	emptyResultsQueryPtr := &emptyResultsQuery

	testcases := []struct {
		desc             string
		aggregationQuery *AggregationQuery
		wantErr          map[firestoreEdition]bool
		runInTransaction bool
		wantResult       map[firestoreEdition]AggregationResult
	}{
		{
			desc:             "Multiple aggregations",
			aggregationQuery: query.NewAggregationQuery().WithCount("count1").WithAvg("weight", "weight_avg1").WithAvg("volume", "height_avg1").WithSum("weight", "weight_sum1").WithSum("volume", "height_sum1"),
			wantResult: map[firestoreEdition]AggregationResult{
				editionStandard: map[string]interface{}{
					"count1":      &pb.Value{ValueType: &pb.Value_IntegerValue{IntegerValue: int64(8)}},
					"weight_sum1": &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: float64(39.8)}},
					"height_sum1": &pb.Value{ValueType: &pb.Value_IntegerValue{IntegerValue: int64(765)}},
					"weight_avg1": &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: float64(4.975)}},
					"height_avg1": &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: float64(95.625)}},
				},
				editionEnterprise: map[string]interface{}{
					"count1":      &pb.Value{ValueType: &pb.Value_IntegerValue{IntegerValue: int64(8)}},
					"weight_sum1": &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: float64(39.8)}},
					"height_sum1": &pb.Value{ValueType: &pb.Value_IntegerValue{IntegerValue: int64(765)}},
					"weight_avg1": &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: float64(4.975)}},
					"height_avg1": &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: float64(95.625)}},
				},
			},
		},
		{
			desc:             "Aggregations in transaction",
			aggregationQuery: query.NewAggregationQuery().WithCount("count1").WithAvg("weight", "weight_avg1").WithAvg("volume", "height_avg1").WithSum("weight", "weight_sum1").WithSum("volume", "height_sum1"),
			runInTransaction: true,
			wantResult: map[firestoreEdition]AggregationResult{
				editionStandard: map[string]interface{}{
					"count1":      &pb.Value{ValueType: &pb.Value_IntegerValue{IntegerValue: int64(8)}},
					"weight_sum1": &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: float64(39.8)}},
					"height_sum1": &pb.Value{ValueType: &pb.Value_IntegerValue{IntegerValue: int64(765)}},
					"weight_avg1": &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: float64(4.975)}},
					"height_avg1": &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: float64(95.625)}},
				},
				editionEnterprise: map[string]interface{}{
					"count1":      &pb.Value{ValueType: &pb.Value_IntegerValue{IntegerValue: int64(8)}},
					"weight_sum1": &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: float64(39.8)}},
					"height_sum1": &pb.Value{ValueType: &pb.Value_IntegerValue{IntegerValue: int64(765)}},
					"weight_avg1": &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: float64(4.975)}},
					"height_avg1": &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: float64(95.625)}},
				},
			},
		},
		{
			desc:             "WithSum aggregation without alias",
			aggregationQuery: query.NewAggregationQuery().WithSum("weight", ""),
			wantResult: map[firestoreEdition]AggregationResult{
				editionStandard: map[string]interface{}{
					"field_1": &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: float64(39.8)}},
				},
				editionEnterprise: map[string]interface{}{
					"field_1": &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: float64(39.8)}},
				},
			},
		},
		{
			desc:             "WithSumPath aggregation without alias",
			aggregationQuery: query.NewAggregationQuery().WithSumPath([]string{"weight"}, ""),
			wantResult: map[firestoreEdition]AggregationResult{
				editionStandard: map[string]interface{}{
					"field_1": &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: float64(39.8)}},
				},
				editionEnterprise: map[string]interface{}{
					"field_1": &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: float64(39.8)}},
				},
			},
		},
		{
			desc:             "WithAvg aggregation without alias",
			aggregationQuery: query.NewAggregationQuery().WithAvg("weight", ""),
			wantResult: map[firestoreEdition]AggregationResult{
				editionStandard: map[string]interface{}{
					"field_1": &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: float64(4.975)}},
				},
				editionEnterprise: map[string]interface{}{
					"field_1": &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: float64(4.975)}},
				},
			},
		},
		{
			desc:             "WithAvgPath aggregation without alias",
			aggregationQuery: query.NewAggregationQuery().WithAvgPath([]string{"weight"}, ""),
			wantResult: map[firestoreEdition]AggregationResult{
				editionStandard: map[string]interface{}{
					"field_1": &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: float64(4.975)}},
				},
				editionEnterprise: map[string]interface{}{
					"field_1": &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: float64(4.975)}},
				},
			},
		},
		{
			desc:             "Aggregations with limit",
			aggregationQuery: (&limitQuery).NewAggregationQuery().WithCount("count1").WithAvgPath([]string{"weight"}, "weight_avg1").WithSumPath([]string{"weight"}, "weight_sum1"),
			wantResult: map[firestoreEdition]AggregationResult{
				editionStandard: map[string]interface{}{
					"count1":      &pb.Value{ValueType: &pb.Value_IntegerValue{IntegerValue: int64(4)}},
					"weight_sum1": &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: float64(12.6)}},
					"weight_avg1": &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: float64(3.15)}},
				},
				editionEnterprise: map[string]interface{}{
					"count1":      &pb.Value{ValueType: &pb.Value_IntegerValue{IntegerValue: int64(4)}},
					"weight_sum1": &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: float64(12.6)}},
					"weight_avg1": &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: float64(3.15)}},
				},
			},
		},
		{
			desc:             "Aggregations with StartAt",
			aggregationQuery: (&startAtQuery).NewAggregationQuery().WithCount("count1").WithAvgPath([]string{"weight"}, "weight_avg1").WithSumPath([]string{"weight"}, "weight_sum1"),
			wantResult: map[firestoreEdition]AggregationResult{
				editionStandard: map[string]interface{}{
					"count1":      &pb.Value{ValueType: &pb.Value_IntegerValue{IntegerValue: int64(6)}},
					"weight_sum1": &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: float64(35.7)}},
					"weight_avg1": &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: float64(5.95)}},
				},
				editionEnterprise: map[string]interface{}{
					"count1":      &pb.Value{ValueType: &pb.Value_IntegerValue{IntegerValue: int64(6)}},
					"weight_sum1": &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: float64(35.7)}},
					"weight_avg1": &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: float64(5.95)}},
				},
			},
		},
		{
			desc:             "Aggregations with StartAfter",
			aggregationQuery: (&startAfterQuery).NewAggregationQuery().WithCount("count1").WithAvgPath([]string{"weight"}, "weight_avg1").WithSumPath([]string{"weight"}, "weight_sum1"),
			wantResult: map[firestoreEdition]AggregationResult{
				editionStandard: map[string]interface{}{
					"count1":      &pb.Value{ValueType: &pb.Value_IntegerValue{IntegerValue: int64(5)}},
					"weight_sum1": &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: float64(32)}},
					"weight_avg1": &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: float64(6.4)}},
				},
				editionEnterprise: map[string]interface{}{
					"count1":      &pb.Value{ValueType: &pb.Value_IntegerValue{IntegerValue: int64(5)}},
					"weight_sum1": &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: float64(32)}},
					"weight_avg1": &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: float64(6.4)}},
				},
			},
		},
		{
			desc:             "Aggregations with EndAt",
			aggregationQuery: (&endAtQuery).NewAggregationQuery().WithCount("count1").WithAvgPath([]string{"weight"}, "weight_avg1").WithSumPath([]string{"weight"}, "weight_sum1"),
			wantResult: map[firestoreEdition]AggregationResult{
				editionStandard: map[string]interface{}{
					"count1":      &pb.Value{ValueType: &pb.Value_IntegerValue{IntegerValue: int64(6)}},
					"weight_sum1": &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: float64(30.1)}},
					"weight_avg1": &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: float64(5.016666666666667)}},
				},
				editionEnterprise: map[string]interface{}{
					"count1":      &pb.Value{ValueType: &pb.Value_IntegerValue{IntegerValue: int64(6)}},
					"weight_sum1": &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: float64(30.1)}},
					"weight_avg1": &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: float64(5.016666666666667)}},
				},
			},
		},
		{
			desc:             "Aggregations with EndBefore",
			aggregationQuery: (&endBeforeQuery).NewAggregationQuery().WithCount("count1").WithAvgPath([]string{"weight"}, "weight_avg1").WithSumPath([]string{"weight"}, "weight_sum1"),
			wantResult: map[firestoreEdition]AggregationResult{
				editionStandard: map[string]interface{}{
					"count1":      &pb.Value{ValueType: &pb.Value_IntegerValue{IntegerValue: int64(5)}},
					"weight_sum1": &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: float64(23)}},
					"weight_avg1": &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: float64(4.6)}},
				},
				editionEnterprise: map[string]interface{}{
					"count1":      &pb.Value{ValueType: &pb.Value_IntegerValue{IntegerValue: int64(5)}},
					"weight_sum1": &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: float64(23)}},
					"weight_avg1": &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: float64(4.6)}},
				},
			},
		},
		{
			desc:             "Aggregations with LimitToLast",
			aggregationQuery: (&limitToLastQuery).NewAggregationQuery().WithCount("count1").WithAvgPath([]string{"weight"}, "weight_avg1").WithSumPath([]string{"weight"}, "weight_sum1"),
			wantResult: map[firestoreEdition]AggregationResult{
				editionStandard: map[string]interface{}{
					"count1":      &pb.Value{ValueType: &pb.Value_IntegerValue{IntegerValue: int64(4)}},
					"weight_sum1": &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: float64(27.2)}},
					"weight_avg1": &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: float64(6.8)}},
				},
				editionEnterprise: map[string]interface{}{
					"count1":      &pb.Value{ValueType: &pb.Value_IntegerValue{IntegerValue: int64(4)}},
					"weight_sum1": &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: float64(27.2)}},
					"weight_avg1": &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: float64(6.8)}},
				},
			},
		},
		{
			desc:             "Aggregations on empty results",
			aggregationQuery: emptyResultsQueryPtr.NewAggregationQuery().WithCount("count1").WithAvg("weight", "weight_avg1").WithSum("weight", "weight_sum1"),
			wantResult: map[firestoreEdition]AggregationResult{
				editionStandard: map[string]interface{}{
					"count1":      &pb.Value{ValueType: &pb.Value_IntegerValue{IntegerValue: int64(0)}},
					"weight_sum1": &pb.Value{ValueType: &pb.Value_IntegerValue{IntegerValue: int64(0)}},
					"weight_avg1": &pb.Value{ValueType: &pb.Value_NullValue{NullValue: structpb.NullValue_NULL_VALUE}},
				},
				editionEnterprise: map[string]interface{}{
					"count1":      &pb.Value{ValueType: &pb.Value_IntegerValue{IntegerValue: int64(0)}},
					"weight_sum1": &pb.Value{ValueType: &pb.Value_NullValue{NullValue: structpb.NullValue_NULL_VALUE}},
					"weight_avg1": &pb.Value{ValueType: &pb.Value_NullValue{NullValue: structpb.NullValue_NULL_VALUE}},
				},
			},
		},
		{
			desc:             "Aggregation on non-numeric field",
			aggregationQuery: query.NewAggregationQuery().WithAvg("model", "model_avg1").WithSum("model", "model_sum1"),
			wantResult: map[firestoreEdition]AggregationResult{
				editionStandard: map[string]interface{}{
					"model_sum1": &pb.Value{ValueType: &pb.Value_IntegerValue{IntegerValue: int64(0)}},
					"model_avg1": &pb.Value{ValueType: &pb.Value_NullValue{NullValue: structpb.NullValue_NULL_VALUE}},
				},
				editionEnterprise: map[string]interface{}{
					"model_sum1": &pb.Value{ValueType: &pb.Value_NullValue{NullValue: structpb.NullValue_NULL_VALUE}},
					"model_avg1": &pb.Value{ValueType: &pb.Value_NullValue{NullValue: structpb.NullValue_NULL_VALUE}},
				},
			},
		},
		{
			desc:             "Aggregation on non existent key",
			aggregationQuery: query.NewAggregationQuery().WithAvg("randKey", "key_avg1").WithSum("randKey", "key_sum1"),
			wantErr: map[firestoreEdition]bool{
				editionStandard: true,
			},
			wantResult: map[firestoreEdition]AggregationResult{
				editionEnterprise: map[string]interface{}{
					"key_avg1": &pb.Value{ValueType: &pb.Value_NullValue{NullValue: structpb.NullValue_NULL_VALUE}},
					"key_sum1": &pb.Value{ValueType: &pb.Value_NullValue{NullValue: structpb.NullValue_NULL_VALUE}},
				},
			},
		},
	}
	for _, tc := range testcases {
		t.Run(tc.desc, func(t *testing.T) {
			testutil.Retry(t, 5, 5*time.Second, func(r *testutil.R) {
				ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
				defer cancel()
				var gotResult AggregationResult
				var err error
				if tc.runInTransaction {
					client.RunTransaction(ctx, func(ctx context.Context, tx *Transaction) error {
						gotResult, err = tc.aggregationQuery.Transaction(tx).Get(ctx)
						return err
					})
				} else {
					gotResult, err = tc.aggregationQuery.Get(ctx)
				}

				// Retry only if index building is in progress
				s, ok := status.FromError(err)
				if err != nil && ok && s != nil && s.Code() != codes.FailedPrecondition &&
					strings.Contains(s.Message(), indexBuilding) {
					r.Errorf("Get: %v", err)
					return
				}

				currentEdition := getCurrentEdition()
				wantErr := false
				if tc.wantErr != nil {
					wantErr = tc.wantErr[currentEdition]
				}
				wantResult := tc.wantResult[currentEdition]

				if useEmulator {
					// Emulator behaves differently for "Aggregation on non existent key"
					if tc.desc == "Aggregation on non existent key" {
						wantErr = false
						wantResult = AggregationResult{
							"key_avg1": &pb.Value{ValueType: &pb.Value_NullValue{NullValue: structpb.NullValue_NULL_VALUE}},
							"key_sum1": &pb.Value{ValueType: &pb.Value_IntegerValue{IntegerValue: int64(0)}},
						}
					}
				}

				// Compare expected and actual results
				if err != nil && !wantErr {
					r.Errorf("got: %v, want: nil", err)
					return
				}
				if err == nil && wantErr {
					r.Errorf("got: %v, wanted error", err)
					return
				}
				if !aggResultsEquals(r, gotResult, wantResult) {
					r.Errorf("got: %v, want: %v", gotResult, wantResult)
					return
				}

				if !wantErr {
					// Verify Data()
					gotNative := gotResult.Data()
					wantNative := wantResult.Data()
					if diff := testutil.Diff(gotNative, wantNative); diff != "" {
						r.Errorf("Data() mismatch (-got, +want):\n%s", diff)
					}

					// Verify DataTo()
					var gotDataTo map[string]interface{}
					if err := gotResult.DataTo(&gotDataTo); err != nil {
						r.Errorf("DataTo() failed: %v", err)
					}
					if diff := testutil.Diff(gotDataTo, wantNative); diff != "" {
						r.Errorf("DataTo() map mismatch (-got, +want):\n%s", diff)
					}
				}
			})
		})
	}
}

func getCurrentEdition() firestoreEdition {
	return testParams[firestoreEditionKey].(firestoreEdition)
}

func testIntegrationAggregationQueriesWithRunOptions(t *testing.T) {
	if useEmulator {
		t.Skip("Skipping. Query profiling not supported in emulator.")
	}
	ctx := context.Background()
	coll := integrationColl(t).NewDoc().Collection(indexedCollection)

	h := testHelper{t}
	docs := []map[string]interface{}{
		{"weight": 0.5, "height": 99, "model": "A"},
		{"weight": 0.5, "height": 98, "model": "A"},
		{"weight": 0.5, "height": 97, "model": "B"},
	}
	var docRefs []*DocumentRef
	t.Cleanup(func() {
		deleteDocuments(docRefs)
	})
	for _, doc := range docs {
		newDoc := coll.NewDoc()
		docRefs = append(docRefs, newDoc)
		h.mustCreate(newDoc, doc)
	}

	aggResult := map[string]interface{}{
		"count1":      &pb.Value{ValueType: &pb.Value_IntegerValue{IntegerValue: int64(3)}},
		"weight_sum1": &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: float64(1.5)}},
		"weight_avg1": &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: float64(0.5)}},
	}
	wantPlanSummary := &PlanSummary{
		IndexesUsed: []*map[string]interface{}{
			{
				"properties":  "(weight ASC, __name__ ASC)",
				"query_scope": "Collection",
			},
		},
	}

	testcases := []struct {
		desc                string
		wantRes             *AggregationResponse
		wantErrMsg          string
		query               Query
		supportedInEditions []firestoreEdition
	}{
		{
			desc:  "no options",
			query: coll.Where("weight", "<=", 1),
			wantRes: &AggregationResponse{
				Result: aggResult,
			},
			supportedInEditions: []firestoreEdition{editionEnterprise, editionStandard},
		},
		{
			desc:  "ExplainOptions.Analyze is false",
			query: coll.Where("weight", "<=", 1).WithRunOptions(ExplainOptions{Analyze: false}),
			wantRes: &AggregationResponse{
				ExplainMetrics: &ExplainMetrics{
					PlanSummary: wantPlanSummary,
				},
			},
			supportedInEditions: []firestoreEdition{editionStandard},
		},
		{
			desc:  "ExplainOptions.Analyze is true",
			query: coll.Where("weight", "<=", 1).WithRunOptions(ExplainOptions{Analyze: true}),
			wantRes: &AggregationResponse{
				Result: aggResult,
				ExplainMetrics: &ExplainMetrics{
					ExecutionStats: &ExecutionStats{
						ReadOperations:  int64(1),
						ResultsReturned: int64(1),
						DebugStats: &map[string]interface{}{
							"documents_scanned":     fmt.Sprint(0),
							"index_entries_scanned": fmt.Sprint(3),
						},
					},
					PlanSummary: wantPlanSummary,
				},
			},
			supportedInEditions: []firestoreEdition{editionStandard},
		},
	}

	for _, testcase := range testcases {
		t.Run(testcase.desc, func(t *testing.T) {
			if !contains(testcase.supportedInEditions, getCurrentEdition()) {
				t.Skip("Skipping. Explain options are not supported in RunAggregationQuery API for " + getCurrentEdition().String() + " edition.")
			}
			testutil.Retry(t, 10, time.Second, func(r *testutil.R) {
				aq := testcase.query.NewAggregationQuery().WithCount("count1").
					WithAvg("weight", "weight_avg1").
					WithSum("weight", "weight_sum1")
				gotRes, gotErr := aq.GetResponse(ctx)

				gotErrMsg := ""
				if gotErr != nil {
					gotErrMsg = gotErr.Error()
				}

				gotFailed := gotErr != nil
				wantFailed := len(testcase.wantErrMsg) != 0
				if gotFailed != wantFailed || !strings.Contains(gotErrMsg, testcase.wantErrMsg) {
					r.Errorf("%s: Mismatch in error got: %v, want: %v", testcase.desc, gotErr, testcase.wantErrMsg)
					return
				}
				if !gotFailed && !aggResultsEquals(r, gotRes.Result, testcase.wantRes.Result) {
					r.Errorf("%q: Mismatch in aggregation result got: %v, want: %v", testcase.desc, gotRes.Result, testcase.wantRes.Result)
					return
				}

				if err := cmpExplainMetrics(gotRes.ExplainMetrics, testcase.wantRes.ExplainMetrics); err != nil {
					r.Errorf("%q: Mismatch in ExplainMetrics %+v", testcase.desc, err)
				}
			})
		})
	}
}

func cmpExplainMetrics(got *ExplainMetrics, want *ExplainMetrics) error {
	if (got != nil && want == nil) || (got == nil && want != nil) {
		return fmt.Errorf("ExplainMetrics: got: %+v, want: %+v", got, want)
	}
	if got == nil {
		return nil
	}
	if !testutil.Equal(got.PlanSummary, want.PlanSummary) {
		return fmt.Errorf("PlanSummary diff (-want +got): %+v", testutil.Diff(got.PlanSummary, want.PlanSummary))
	}
	if err := cmpExecutionStats(got.ExecutionStats, want.ExecutionStats); err != nil {
		return err
	}
	return nil
}

func cmpExecutionStats(got *ExecutionStats, want *ExecutionStats) error {
	if (got != nil && want == nil) || (got == nil && want != nil) {
		return fmt.Errorf("ExecutionStats: got: %+v, want: %+v", got, want)
	}
	if got == nil {
		return nil
	}

	// Compare all fields except DebugStats
	if !testutil.Equal(want, got, cmpopts.IgnoreFields(ExecutionStats{}, "DebugStats", "ExecutionDuration")) {
		return fmt.Errorf("ExecutionStats: mismatch (-want +got):\n%s", testutil.Diff(want, got, cmpopts.IgnoreFields(ExecutionStats{}, "DebugStats", "ExecutionDuration")))
	}

	// Compare DebugStats
	gotDebugStats := *got.DebugStats
	for wantK, wantV := range *want.DebugStats {
		// ExecutionStats.Debugstats has some keys whose values cannot be predicted. So, those values have not been included in want
		// Here, compare only those values included in want
		gotV, ok := gotDebugStats[wantK]
		if !ok || !testutil.Equal(gotV, wantV) {
			return fmt.Errorf("ExecutionStats.DebugStats: wantKey: %v  gotValue: %+v, wantValue: %+v", wantK, gotV, wantV)
		}
	}

	return nil
}

func testIntegrationCountAggregationQuery(t *testing.T) {
	str := uid.NewSpace("firestore-count", &uid.Options{})
	datum := str.New()

	docs := []*DocumentRef{
		iColl.NewDoc(),
		iColl.NewDoc(),
	}
	t.Cleanup(func() {
		deleteDocuments(docs)
	})
	c := integrationClient(t)
	ctx := context.Background()
	bw := c.BulkWriter(ctx)
	jobs := make([]*BulkWriterJob, 0)

	// Populate the collection
	f := map[string]interface{}{
		"str": datum,
	}
	for _, d := range docs {
		j, err := bw.Create(d, f)
		jobs = append(jobs, j)
		if err != nil {
			t.Fatal(err)
		}
	}
	bw.End()

	for _, j := range jobs {
		_, err := j.Results()
		if err != nil {
			t.Fatal(err)
		}
	}

	alias := "twos"
	q := iColl.Where("str", "==", datum)
	aq := q.NewAggregationQuery()
	ar, err := aq.WithCount(alias).Get(ctx)
	if err != nil {
		t.Fatal(err)
	}

	count, ok := ar[alias]
	if !ok {
		t.Errorf("key %s not in response %v", alias, ar)
	}
	cv := count.(*pb.Value)
	if cv.GetIntegerValue() != 2 {
		t.Errorf("COUNT aggregation query mismatch;\ngot: %d, want: %d", cv.GetIntegerValue(), 2)
	}
}

func testIntegrationClientReadTime(t *testing.T) {
	docs := []*DocumentRef{
		iColl.NewDoc(),
		iColl.NewDoc(),
	}
	t.Cleanup(func() {
		deleteDocuments(docs)
	})

	c := integrationClient(t)
	ctx := context.Background()
	bw := c.BulkWriter(ctx)
	jobs := make([]*BulkWriterJob, 0)

	// Populate the collection
	f := integrationTestMap
	for _, d := range docs {
		j, err := bw.Create(d, f)
		jobs = append(jobs, j)
		if err != nil {
			t.Fatal(err)
		}
	}
	bw.End()

	for _, j := range jobs {
		_, err := j.Results()
		if err != nil {
			t.Fatal(err)
		}
	}

	tm := time.Now().Add(-time.Minute)
	oldReadSettings := *c.readSettings
	c.WithReadOptions(ReadTime(tm))
	t.Cleanup(func() {
		c.readSettings = &oldReadSettings
	})

	ds, err := c.GetAll(ctx, docs)
	if err != nil {
		t.Fatal(err)
	}

	wantReadTime := tm.Truncate(time.Microsecond)
	for _, d := range ds {
		gotTrunc := d.ReadTime.Truncate(time.Microsecond)
		if !wantReadTime.Equal(gotTrunc) {
			t.Errorf("wanted read time: %v; got: %v",
				wantReadTime, gotTrunc)
		}
	}
}

func testIntegrationFindNearest(t *testing.T) {
	collRef := integrationColl(t).NewDoc().Collection(indexedCollection)
	queryField := "EmbeddedField64"
	resultField := "vector_distance"

	type coffeeBean struct {
		ID              int
		EmbeddedField64 Vector64
		EmbeddedField32 Vector32
		Float32s        []float32 // When querying, saving and retrieving, this should be retrieved as []float32 and not Vector32
	}

	beans := []coffeeBean{
		{ // Euclidean Distance from {1, 2, 3} = 0
			ID:              0,
			EmbeddedField64: []float64{1, 2, 3},
			EmbeddedField32: []float32{1, 2, 3},
			Float32s:        []float32{1, 2, 3},
		},
		{ // Euclidean Distance from {1, 2, 3} = 5.19
			ID:              1,
			EmbeddedField64: []float64{4, 5, 6},
			EmbeddedField32: []float32{4, 5, 6},
			Float32s:        []float32{4, 5, 6},
		},
		{ // Euclidean Distance from {1, 2, 3} = 10.39
			ID:              2,
			EmbeddedField64: []float64{7, 8, 9},
			EmbeddedField32: []float32{7, 8, 9},
			Float32s:        []float32{7, 8, 9},
		},
		{ // Euclidean Distance from {1, 2, 3} = 15.58
			ID:              3,
			EmbeddedField64: []float64{10, 11, 12},
			EmbeddedField32: []float32{10, 11, 12},
			Float32s:        []float32{10, 11, 12},
		},
		{
			// Euclidean Distance from {1, 2, 3} = 370.42
			ID:              4,
			EmbeddedField64: []float64{100, 200, 300}, // too far from query vector. not within findNearest limit
			EmbeddedField32: []float32{100, 200, 300},
			Float32s:        []float32{100, 200, 300},
		},
		{
			ID:              5,
			EmbeddedField64: []float64{1, 2}, // Not enough dimensions as compared to query vector.
			EmbeddedField32: []float32{1, 2},
			Float32s:        []float32{1, 2},
		},
	}
	h := testHelper{t}
	ctx := context.Background()
	var docRefs []*DocumentRef
	t.Cleanup(func() {
		deleteDocuments(docRefs)
	})

	// create documents with vector field
	for i := range beans {
		doc := collRef.NewDoc()
		docRefs = append(docRefs, doc)
		h.mustCreate(doc, beans[i])
	}

	for _, tc := range []struct {
		desc         string
		vq           VectorQuery
		wantBeans    []coffeeBean
		wantResField string
	}{
		{
			desc:      "FindNearest without threshold without resultField",
			vq:        collRef.FindNearest(queryField, []float64{1, 2, 3}, 2, DistanceMeasureEuclidean, nil),
			wantBeans: beans[:2],
		},
		{
			desc: "FindNearest threshold and resultField",
			vq: collRef.FindNearest(queryField, []float64{1, 2, 3}, 3, DistanceMeasureEuclidean, &FindNearestOptions{
				DistanceThreshold:   new(20.0),
				DistanceResultField: resultField,
			}),
			wantBeans:    beans[:3],
			wantResField: resultField,
		},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			testutil.Retry(t, 5, 5*time.Second, func(r *testutil.R) {
				// Get all documents
				iter := tc.vq.Documents(ctx)
				gotDocs, err := iter.GetAll()
				if err != nil {
					r.Errorf("GetAll: %+v", err)
					return
				}

				// Compare expected and actual results length
				if len(gotDocs) != len(tc.wantBeans) {
					r.Errorf("Expected %v results, got %d", len(tc.wantBeans), len(gotDocs))
					return
				}

				// Compare results
				for i, doc := range gotDocs {
					var gotBean coffeeBean

					// Compare expected and actual result field
					if len(tc.wantResField) != 0 {
						_, ok := doc.Data()[tc.wantResField]
						if !ok {
							r.Errorf("Expected %v field to exist in %v", tc.wantResField, doc.Data())
						}
					}

					// Compare expected and actual document ID
					err := doc.DataTo(&gotBean)
					if err != nil {
						r.Errorf("#%v: DataTo: %+v", doc.Ref.ID, err)
						return
					}
					if tc.wantBeans[i].ID != gotBean.ID {
						r.Errorf("#%v: want: %v, got: %v", i, beans[i].ID, gotBean.ID)
					}
				}
			})
		})
	}
}

func testIntegrationBSONTypes(t *testing.T) {
	skipIfEdition(t, "BSON types", editionStandard)
	ctx := context.Background()
	coll := integrationColl(t)
	doc := coll.NewDoc()
	t.Cleanup(func() {
		deleteDocuments([]*DocumentRef{doc})
	})

	oid := BSONObjectID("0123456789abcdef01234567")

	data := map[string]interface{}{
		"oid":        oid,
		"regex":      BSONRegex{Pattern: "foo", Options: "im"},
		"timestamp":  BSONTimestamp{Seconds: 123, Increment: 456},
		"decimal128": BSONDecimal128("123.45"),
		"minkey":     BSONMinKey{},
		"maxkey":     BSONMaxKey{},
		"binary":     BSONBinary{Subtype: 0x02, Data: []byte{1, 2, 3}},
		"bson_int":   BSONInt32(42),
	}

	_, err := doc.Create(ctx, data)
	if err != nil {
		t.Fatalf("failed to create doc with BSON types: %v", err)
	}

	// If write succeeded, we try to read back and verify.
	ds, err := doc.Get(ctx)
	if err != nil {
		t.Fatalf("failed to get doc: %v", err)
	}

	got := ds.Data()
	if !testEqual(got, data) {
		t.Errorf("got vs want diff:\n%s", testDiff(got, data))
	}

	// Also test decoding into a struct.
	type bsonStruct struct {
		Oid        BSONObjectID   `firestore:"oid"`
		Regex      BSONRegex      `firestore:"regex"`
		Timestamp  BSONTimestamp  `firestore:"timestamp"`
		Decimal128 BSONDecimal128 `firestore:"decimal128"`
		MinKey     BSONMinKey     `firestore:"minkey"`
		MaxKey     BSONMaxKey     `firestore:"maxkey"`
		Binary     BSONBinary     `firestore:"binary"`
		BsonInt    BSONInt32      `firestore:"bson_int"`
	}

	var gotStruct bsonStruct
	if err := ds.DataTo(&gotStruct); err != nil {
		t.Fatalf("DataTo failed: %v", err)
	}

	wantStruct := bsonStruct{
		Oid:        oid,
		Regex:      BSONRegex{Pattern: "foo", Options: "im"},
		Timestamp:  BSONTimestamp{Seconds: 123, Increment: 456},
		Decimal128: BSONDecimal128("123.45"),
		MinKey:     BSONMinKey{},
		MaxKey:     BSONMaxKey{},
		Binary:     BSONBinary{Subtype: 0x02, Data: []byte{1, 2, 3}},
		BsonInt:    BSONInt32(42),
	}

	if !testEqual(gotStruct, wantStruct) {
		t.Errorf("got struct vs want struct diff:\n%s", testDiff(gotStruct, wantStruct))
	}
}

func testIntegrationTransactionReadTime(t *testing.T) {
	ctx := context.Background()
	c := integrationClient(t)

	coll := c.Collection(collectionIDs.New())

	doc1 := coll.NewDoc()
	doc2 := coll.NewDoc()
	doc3 := coll.NewDoc()
	docRefs := []*DocumentRef{doc1, doc2, doc3}

	// 1. Record time t0
	t0 := time.Now().Truncate(time.Microsecond)

	// Wait to ensure t0 is strictly before creation.
	time.Sleep(2 * time.Second)

	// 2. Create 3 documents
	for _, doc := range docRefs {
		_, err := doc.Set(ctx, map[string]interface{}{"foo": "bar"})
		if err != nil {
			t.Fatalf("Set failed: %v", err)
		}
	}
	t.Cleanup(func() {
		deleteDocuments(docRefs)
	})

	// 3. Create a transaction T1 with read time t0 (using new option)
	err := c.RunTransaction(ctx, func(ctx2 context.Context, tx *Transaction) error {
		// 4. Assert that there are no documents retrieved
		snaps, err := tx.GetAll(docRefs)
		if err != nil {
			return err
		}
		for _, snap := range snaps {
			if snap.Exists() {
				t.Errorf("Expected document to NOT exist at read time t0, but it does: %s", snap.Ref.Path)
			}
		}
		return nil
	}, ReadOnly, TransactionReadTime(t0))

	if err != nil {
		t.Fatalf("Transaction T1 failed: %v", err)
	}

	// 5. Create a second transaction T2 with current read time (default)
	err = c.RunTransaction(ctx, func(ctx2 context.Context, tx *Transaction) error {
		// 6. Assert that 3 documents are retrieved
		snaps, err := tx.GetAll(docRefs)
		if err != nil {
			return err
		}
		for _, snap := range snaps {
			if !snap.Exists() {
				t.Errorf("Expected document to exist, but it does not: %s", snap.Ref.Path)
			}
		}
		return nil
	}, ReadOnly)

	if err != nil {
		t.Fatalf("Transaction T2 failed: %v", err)
	}
}

func testIntegrationTransactionWithReadOptionsError(t *testing.T) {
	ctx := context.Background()
	c := integrationClient(t)

	err := c.RunTransaction(ctx, func(ctx2 context.Context, tx *Transaction) error {
		tx.WithReadOptions(ReadTime(time.Now()))
		return nil
	}, ReadOnly)
	if err != errInvalidReadTime {
		t.Fatalf("got err %v, want %v", err, errInvalidReadTime)
	}
}

func testIntegrationBSONQueries(t *testing.T) {
	skipIfEdition(t, "BSON types", editionStandard)
	ctx := context.Background()
	client := integrationClient(t)
	h := testHelper{t}

	t.Run("canFilterAndOrderObjectId", func(t *testing.T) {
		coll := client.Collection(collectionIDs.New())
		oid1 := BSONObjectID("507f191e810c19729de860ea")
		oid2 := BSONObjectID("507f191e810c19729de860eb")
		oid3 := BSONObjectID("507f191e810c19729de860ec")

		h.mustCreate(coll.Doc("doc1"), map[string]interface{}{"key": oid1})
		h.mustCreate(coll.Doc("doc2"), map[string]interface{}{"key": oid2})
		h.mustCreate(coll.Doc("doc3"), map[string]interface{}{"key": oid3})
		t.Cleanup(func() {
			deleteDocuments([]*DocumentRef{coll.Doc("doc1"), coll.Doc("doc2"), coll.Doc("doc3")})
		})

		qOid1 := coll.Where("key", ">", oid1).OrderBy("key", Desc)
		assertBSONQueryOrder(ctx, t, qOid1, []string{"doc3", "doc2"})

		qOid2 := coll.Where("key", "in", []interface{}{oid1, oid2}).OrderBy("key", Desc)
		assertBSONQueryOrder(ctx, t, qOid2, []string{"doc2", "doc1"})
	})

	t.Run("canFilterAndOrderInt32", func(t *testing.T) {
		coll := client.Collection(collectionIDs.New())
		i1 := BSONInt32(-1)
		i2 := BSONInt32(1)
		i3 := BSONInt32(2)

		h.mustCreate(coll.Doc("doc1"), map[string]interface{}{"key": i1})
		h.mustCreate(coll.Doc("doc2"), map[string]interface{}{"key": i2})
		h.mustCreate(coll.Doc("doc3"), map[string]interface{}{"key": i3})
		t.Cleanup(func() {
			deleteDocuments([]*DocumentRef{coll.Doc("doc1"), coll.Doc("doc2"), coll.Doc("doc3")})
		})

		qInt1 := coll.Where("key", ">=", i2).OrderBy("key", Desc)
		assertBSONQueryOrder(ctx, t, qInt1, []string{"doc3", "doc2"})

		qInt2 := coll.Where("key", "not-in", []interface{}{i2}).OrderBy("key", Desc)
		assertBSONQueryOrder(ctx, t, qInt2, []string{"doc3", "doc1"})
	})

	t.Run("canFilterAndOrderDecimal128", func(t *testing.T) {
		coll := client.Collection(collectionIDs.New())
		d1 := BSONDecimal128("-1.2e3")
		d2 := BSONDecimal128("0")
		d3 := BSONDecimal128("1.2e-3")

		h.mustCreate(coll.Doc("doc1"), map[string]interface{}{"key": d1})
		h.mustCreate(coll.Doc("doc2"), map[string]interface{}{"key": d2})
		h.mustCreate(coll.Doc("doc3"), map[string]interface{}{"key": d3})
		t.Cleanup(func() {
			deleteDocuments([]*DocumentRef{coll.Doc("doc1"), coll.Doc("doc2"), coll.Doc("doc3")})
		})

		qDec1 := coll.Where("key", ">=", BSONDecimal128("-1.1")).OrderBy("key", Desc)
		assertBSONQueryOrder(ctx, t, qDec1, []string{"doc3", "doc2"})

		qDec2 := coll.Where("key", "not-in", []interface{}{BSONDecimal128("1.2e-3")}).OrderBy("key", Desc)
		assertBSONQueryOrder(ctx, t, qDec2, []string{"doc2", "doc1"})
	})

	t.Run("canFilterAndOrderBsonTimestamp", func(t *testing.T) {
		coll := client.Collection(collectionIDs.New())
		bt1 := BSONTimestamp{Seconds: 1, Increment: 1}
		bt2 := BSONTimestamp{Seconds: 1, Increment: 2}
		bt3 := BSONTimestamp{Seconds: 2, Increment: 1}

		h.mustCreate(coll.Doc("doc1"), map[string]interface{}{"key": bt1})
		h.mustCreate(coll.Doc("doc2"), map[string]interface{}{"key": bt2})
		h.mustCreate(coll.Doc("doc3"), map[string]interface{}{"key": bt3})
		t.Cleanup(func() {
			deleteDocuments([]*DocumentRef{coll.Doc("doc1"), coll.Doc("doc2"), coll.Doc("doc3")})
		})

		qBt1 := coll.Where("key", ">", bt1).OrderBy("key", Desc)
		assertBSONQueryOrder(ctx, t, qBt1, []string{"doc3", "doc2"})

		qBt2 := coll.Where("key", "!=", bt1).OrderBy("key", Desc)
		assertBSONQueryOrder(ctx, t, qBt2, []string{"doc3", "doc2"})
	})

	t.Run("canFilterAndOrderBsonBinaryData", func(t *testing.T) {
		coll := client.Collection(collectionIDs.New())
		bb1 := BSONBinary{Subtype: 1, Data: []byte{1, 2, 3}}
		bb2 := BSONBinary{Subtype: 1, Data: []byte{1, 2, 4}}
		bb3 := BSONBinary{Subtype: 2, Data: []byte{1, 2, 3}}

		h.mustCreate(coll.Doc("doc1"), map[string]interface{}{"key": bb1})
		h.mustCreate(coll.Doc("doc2"), map[string]interface{}{"key": bb2})
		h.mustCreate(coll.Doc("doc3"), map[string]interface{}{"key": bb3})
		t.Cleanup(func() {
			deleteDocuments([]*DocumentRef{coll.Doc("doc1"), coll.Doc("doc2"), coll.Doc("doc3")})
		})

		qBb1 := coll.Where("key", ">", bb1).OrderBy("key", Desc)
		assertBSONQueryOrder(ctx, t, qBb1, []string{"doc3", "doc2"})

		qBb2 := coll.Where("key", ">=", bb1).Where("key", "<", bb3).OrderBy("key", Desc)
		assertBSONQueryOrder(ctx, t, qBb2, []string{"doc2", "doc1"})
	})

	t.Run("canFilterAndOrderRegexValues", func(t *testing.T) {
		coll := client.Collection(collectionIDs.New())
		br1 := BSONRegex{Pattern: "^bar", Options: "i"}
		br2 := BSONRegex{Pattern: "^bar", Options: "x"}
		br3 := BSONRegex{Pattern: "^baz", Options: "i"}

		h.mustCreate(coll.Doc("doc1"), map[string]interface{}{"key": br1})
		h.mustCreate(coll.Doc("doc2"), map[string]interface{}{"key": br2})
		h.mustCreate(coll.Doc("doc3"), map[string]interface{}{"key": br3})
		t.Cleanup(func() {
			deleteDocuments([]*DocumentRef{coll.Doc("doc1"), coll.Doc("doc2"), coll.Doc("doc3")})
		})

		qBr1 := coll.WhereEntity(OrFilter{
			Filters: []EntityFilter{
				PropertyFilter{Path: "key", Operator: ">", Value: BSONRegex{Pattern: "^bar", Options: "x"}},
				PropertyFilter{Path: "key", Operator: "!=", Value: BSONRegex{Pattern: "^bar", Options: "x"}},
			},
		}).OrderBy("key", Desc)
		assertBSONQueryOrder(ctx, t, qBr1, []string{"doc3", "doc1"})
	})

	t.Run("canFilterAndOrderMinKeys", func(t *testing.T) {
		coll := client.Collection(collectionIDs.New())
		h.mustCreate(coll.Doc("doc1"), map[string]interface{}{"key": BSONMinKey{}})
		h.mustCreate(coll.Doc("doc2"), map[string]interface{}{"key": BSONMinKey{}})
		h.mustCreate(coll.Doc("doc3"), map[string]interface{}{"key": BSONMaxKey{}})
		t.Cleanup(func() {
			deleteDocuments([]*DocumentRef{coll.Doc("doc1"), coll.Doc("doc2"), coll.Doc("doc3")})
		})

		qMin1 := coll.Where("key", "==", BSONMinKey{}).OrderBy("key", Desc)
		// MinKeys are equal, would sort by documentId as secondary order
		assertBSONQueryOrder(ctx, t, qMin1, []string{"doc2", "doc1"})
	})

	t.Run("canFilterAndOrderMaxKeys", func(t *testing.T) {
		coll := client.Collection(collectionIDs.New())
		h.mustCreate(coll.Doc("doc1"), map[string]interface{}{"key": BSONMinKey{}})
		h.mustCreate(coll.Doc("doc2"), map[string]interface{}{"key": BSONMaxKey{}})
		h.mustCreate(coll.Doc("doc3"), map[string]interface{}{"key": BSONMaxKey{}})
		t.Cleanup(func() {
			deleteDocuments([]*DocumentRef{coll.Doc("doc1"), coll.Doc("doc2"), coll.Doc("doc3")})
		})

		qMax1 := coll.Where("key", "==", BSONMaxKey{}).OrderBy("key", Desc)
		// MaxKeys are equal, would sort by documentId as secondary order
		assertBSONQueryOrder(ctx, t, qMax1, []string{"doc3", "doc2"})
	})
}

func testIntegrationBSONCrossTypeOrder(t *testing.T) {
	skipIfEdition(t, "BSON types", editionStandard)
	ctx := context.Background()
	client := integrationClient(t)
	coll := client.Collection(collectionIDs.New())
	h := testHelper{t}

	data := map[string]interface{}{
		"t": nil,
		"u": BSONMinKey{},
		"c": true,
		"d": math.NaN(),
		"e": BSONInt32(1),
		"f": 2.0,
		"g": BSONDecimal128("2.01e-5"),
		"h": 3,
		"i": time.Unix(100, 123456000).UTC(),
		"j": BSONTimestamp{Seconds: 1, Increment: 2},
		"k": "string",
		"l": []byte{0, 1, 3},
		"m": BSONBinary{Subtype: 1, Data: []byte{1, 2, 3}},
		"n": coll.Doc("doc_ref_target"),
		"o": BSONObjectID("507f191e810c19729de860ea"),
		"p": &latlng.LatLng{Latitude: 0, Longitude: 0},
		"q": BSONRegex{Pattern: "^foo", Options: "i"},
		"r": []interface{}{1, 2},
		"s": Vector64{1.0, 2.0},
		"a": map[string]interface{}{"a": 1},
		"b": BSONMaxKey{},
	}

	var docRefs []*DocumentRef
	for id, val := range data {
		docRef := coll.Doc(id)
		docRefs = append(docRefs, docRef)
		h.mustCreate(docRef, map[string]interface{}{"key": val})
	}
	t.Cleanup(func() {
		deleteDocuments(docRefs)
	})

	expectedResult := []string{
		"b", "a", "s", "r", "q", "p", "o", "n", "m", "l", "k", "j", "i", "h", "f", "e", "g", "d", "c", "u", "t",
	}

	q := coll.OrderBy("key", Desc)
	assertBSONQueryOrder(ctx, t, q, expectedResult)
}

func testIntegrationBSONValidationRejection(t *testing.T) {
	skipIfEdition(t, "BSON types", editionStandard)
	ctx := context.Background()
	client := integrationClient(t)
	coll := client.Collection(collectionIDs.New())

	t.Run("invalidRegexGetsRejected", func(t *testing.T) {
		doc := coll.NewDoc()
		// "a" is an invalid option. Valid are "i", "m", "s", "u", "x"
		_, err := doc.Create(ctx, map[string]interface{}{
			"key": BSONRegex{Pattern: "foo", Options: "a"},
		})
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if !strings.Contains(err.Error(), "Invalid regex option") {
			t.Errorf("unexpected error message: %v", err)
		}
	})

	t.Run("invalidBsonObjectIdGetsRejected", func(t *testing.T) {
		doc := coll.NewDoc()
		// Object ID must be 24 hex characters
		_, err := doc.Create(ctx, map[string]interface{}{
			"key": BSONObjectID("foobar"),
		})
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if !strings.Contains(err.Error(), "Object ID hex string has incorrect length") {
			t.Errorf("unexpected error message: %v", err)
		}
	})
}

// assertBSONQueryOrder verifies server-side query ordering for BSON query tests.
// Watch streams (Query.Snapshots) are not checked here because BSON is only
// supported on Enterprise databases, which do not support Listen queries.
func assertBSONQueryOrder(ctx context.Context, t *testing.T, q Query, wantDocIDs []string) {
	t.Helper()
	iter := q.Documents(ctx)
	defer iter.Stop()
	docs, err := iter.GetAll()
	if err != nil {
		t.Fatalf("Query.Documents failed: %v", err)
	}
	gotDocIDs := docIDs(docs)
	if !testEqual(gotDocIDs, wantDocIDs) {
		t.Errorf("Server query got %v, want %v", gotDocIDs, wantDocIDs)
	}
}

func docIDs(docs []*DocumentSnapshot) []string {
	var ids []string
	for _, doc := range docs {
		ids = append(ids, doc.Ref.ID)
	}
	return ids
}

func testIntegrationVerifyGRPCLimits(t *testing.T) {
	skipIfEdition(t, "16MB Documents", editionStandard)
	t.Skip("Temporarily skipped. Not yet in production.")
	ctx := context.Background()
	c := integrationClient(t)

	// Create a large 5MB random payload (non-compressible) to verify transport limits
	size := 5 * 1024 * 1024
	largeData := make([]byte, size)
	rand.Read(largeData)

	docRef := c.Collection("large_docs").NewDoc()
	t.Cleanup(func() {
		deleteDocuments([]*DocumentRef{docRef})
	})

	// 1. Verify Send Limit
	_, err := docRef.Set(ctx, map[string]interface{}{"payload": largeData})
	if err != nil {
		t.Fatalf("Failed to write large document (Send failed): %v", err)
	}

	// 2. Verify Receive Limit
	snap, err := docRef.Get(ctx)
	if err != nil {
		t.Fatalf("Failed to read large document (Recv failed): %v", err)
	}

	if !snap.Exists() {
		t.Fatal("Document does not exist after write")
	}

	gotData := snap.Data()["payload"].([]byte)
	if len(gotData) != size {
		t.Errorf("Got data size %d, want %d", len(gotData), size)
	}
}

type recordedIntegrationBatchWrite struct {
	wireBytes  int
	writeCount int
	docNames   []string
	injected   bool
}

type restBatchWriteRequestMeta struct {
	Writes []struct {
		Update *struct {
			Name string `json:"name"`
		} `json:"update"`
		Delete    string `json:"delete"`
		Transform *struct {
			Document string `json:"document"`
		} `json:"transform"`
	} `json:"writes"`
}

func extractIntegrationWriteDocNames(writes []*pb.Write) []string {
	names := make([]string, len(writes))
	for i, w := range writes {
		switch op := w.GetOperation().(type) {
		case *pb.Write_Update:
			names[i] = op.Update.GetName()
		case *pb.Write_Delete:
			names[i] = op.Delete
		case *pb.Write_Transform:
			names[i] = op.Transform.GetDocument()
		}
	}
	return names
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func deleteFlatDocuments(t *testing.T, c *Client, docRefs []*DocumentRef) {
	t.Helper()
	if testing.Short() || len(docRefs) == 0 {
		return
	}
	ctx := context.Background()
	bw := c.BulkWriter(ctx)
	jobs := make([]*BulkWriterJob, 0, len(docRefs))
	for _, docRef := range docRefs {
		jb, err := bw.Delete(docRef)
		if err != nil {
			t.Errorf("cleanup BulkWriter.Delete(%s) enqueue error: %v", docRef.ID, err)
			continue
		}
		jobs = append(jobs, jb)
	}
	bw.End()
	for _, jb := range jobs {
		if _, err := jb.Results(); err != nil {
			t.Errorf("cleanup BulkWriter.Delete result error: %v", err)
		}
	}
}

func runAndVerifyBulkWriterPayloads(t *testing.T, writeClient, readClient *Client, collID string, docCount, payloadSize int) ([]*DocumentRef, []string) {
	t.Helper()
	ctx := context.Background()
	writeColl := writeClient.Collection(collID)
	readColl := readClient.Collection(collID)

	cleanupClient := iClient
	writeRefs := make([]*DocumentRef, docCount)
	cleanupRefs := make([]*DocumentRef, docCount)
	docPaths := make([]string, docCount)
	payloads := make([][]byte, docCount)
	for i := range docCount {
		d := writeColl.NewDoc()
		writeRefs[i] = d
		cleanupRefs[i] = iColl.Doc(d.ID)
		docPaths[i] = d.Path
		payloads[i] = bytes.Repeat([]byte{byte((i % 250) + 1)}, payloadSize)
	}
	t.Cleanup(func() {
		deleteFlatDocuments(t, cleanupClient, cleanupRefs)
	})

	bw := writeClient.BulkWriter(ctx)
	jobs := make([]*BulkWriterJob, docCount)
	for i, d := range writeRefs {
		jb, err := bw.Set(d, map[string]any{
			"idx":     int64(i),
			"payload": payloads[i],
		})
		if err != nil {
			t.Fatalf("BulkWriter.Set(%d) failed: %v", i, err)
		}
		jobs[i] = jb
	}
	bw.End()

	for i, jb := range jobs {
		res, err := jb.Results()
		if err != nil {
			t.Fatalf("BulkWriterJob[%d].Results() error: %v", i, err)
		}
		if res == nil {
			t.Fatalf("BulkWriterJob[%d].Results() returned nil WriteResult", i)
		}
	}

	for i, d := range writeRefs {
		snap, err := readColl.Doc(d.ID).Get(ctx)
		if err != nil {
			t.Fatalf("Get(%d, %s) failed: %v", i, d.ID, err)
		}
		if !snap.Exists() {
			t.Fatalf("document %d (%s) does not exist after BulkWriter.End()", i, d.ID)
		}
		data := snap.Data()
		gotIdx, ok := data["idx"].(int64)
		if !ok || gotIdx != int64(i) {
			t.Fatalf("doc %d idx = %v (%T), want %d", i, data["idx"], data["idx"], i)
		}
		gotPayload, ok := data["payload"].([]byte)
		if !ok {
			t.Fatalf("doc %d payload type = %T, want []byte", i, data["payload"])
		}
		if len(gotPayload) != payloadSize {
			t.Fatalf("doc %d payload length = %d, want %d", i, len(gotPayload), payloadSize)
		}
		if !bytes.Equal(gotPayload, payloads[i]) {
			t.Fatalf("doc %d payload content mismatch", i)
		}
	}

	return writeRefs, docPaths
}

// testIntegrationBulkWriterByteBudgetSplit verifies that BulkWriter splits
// standard-sized documents whose combined size exceeds the 10 MiB BatchWrite
// request payload limit across multiple BatchWrite RPCs.
func testIntegrationBulkWriterByteBudgetSplit(t *testing.T) {
	c := integrationClient(t)
	ctx := context.Background()

	const (
		docCount    = 20
		payloadSize = 600 * 1024 // 600 KiB each (~12 MiB combined > 10 MiB limit)
	)

	if useEmulator {
		runAndVerifyBulkWriterPayloads(t, c, c, iColl.ID, docCount, payloadSize)
		return
	}

	authOpt, err := integrationAuthOption(ctx)
	if err != nil {
		t.Fatalf("integrationAuthOption failed: %v", err)
	}

	var (
		mu       sync.Mutex
		recorded []recordedIntegrationBatchWrite
	)
	interceptor := func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		if strings.HasSuffix(method, "/BatchWrite") {
			if bwReq, ok := req.(*pb.BatchWriteRequest); ok {
				mu.Lock()
				recorded = append(recorded, recordedIntegrationBatchWrite{
					wireBytes:  proto.Size(bwReq),
					writeCount: len(bwReq.GetWrites()),
					docNames:   extractIntegrationWriteDocNames(bwReq.GetWrites()),
				})
				mu.Unlock()
			}
		}
		return invoker(ctx, method, req, reply, cc, opts...)
	}

	obsClient, err := newIntegrationGRPCClient(ctx, c.projectID, c.databaseID, authOpt,
		option.WithGRPCDialOption(grpc.WithChainUnaryInterceptor(interceptor)))
	if err != nil {
		t.Fatalf("NewClientWithDatabase failed: %v", err)
	}
	defer obsClient.Close()

	_, docPaths := runAndVerifyBulkWriterPayloads(t, obsClient, c, iColl.ID, docCount, payloadSize)

	mu.Lock()
	defer mu.Unlock()
	if len(recorded) < 2 {
		t.Fatalf("expected >= 2 BatchWrite RPCs for 20 x 600 KiB writes, got %d (%+v)", len(recorded), recorded)
	}
	totalWrites := 0
	seenDocs := make(map[string]int, docCount)
	for i, rec := range recorded {
		totalWrites += rec.writeCount
		if rec.wireBytes > maxBatchPayloadBytes {
			t.Errorf("BatchWrite RPC %d wireBytes = %d (%d writes), exceeds %d", i, rec.wireBytes, rec.writeCount, maxBatchPayloadBytes)
		}
		for _, name := range rec.docNames {
			seenDocs[name]++
		}
	}
	if totalWrites < docCount {
		t.Errorf("total writes across BatchWrite RPCs = %d, want >= %d", totalWrites, docCount)
	}
	for _, p := range docPaths {
		if seenDocs[p] < 1 {
			t.Errorf("doc %s was not observed in any BatchWrite RPC", p)
		}
	}
}

func testIntegrationBulkWriterLargeDocuments(t *testing.T) {
	c := integrationClient(t)
	skipIfEdition(t, "Large Documents", editionStandard)
	if useEmulator {
		t.Skip("Large document BulkWriter tests require live Firestore Enterprise")
	}
	if os.Getenv(envEndpoint) == "" && os.Getenv(envLargeDocTests) == "" {
		t.Skip("Skipping >1 MiB Enterprise document tests on default endpoint; set " + envEndpoint + " or " + envLargeDocTests + "=1 to enable")
	}

	const (
		docCount        = 3
		size15Point9MiB = 159 * 1024 * 1024 / 10 // 15.9 MiB
		size6MiB        = 6 * 1024 * 1024
	)

	t.Run("gRPC_3x15.9MiB", func(t *testing.T) {
		runAndVerifyBulkWriterPayloads(t, c, c, iColl.ID, docCount, size15Point9MiB)
	})

	t.Run("gRPC_3x6MiB", func(t *testing.T) {
		runAndVerifyBulkWriterPayloads(t, c, c, iColl.ID, docCount, size6MiB)
	})

	t.Run("gRPC_ForcedRetry_3x15.9MiB", func(t *testing.T) {
		ctx := context.Background()
		authOpt, err := integrationAuthOption(ctx)
		if err != nil {
			t.Fatalf("integrationAuthOption failed: %v", err)
		}

		var (
			mu         sync.Mutex
			failedOnce = make(map[string]bool)
			recorded   []recordedIntegrationBatchWrite
		)
		interceptor := func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
			if !strings.HasSuffix(method, "/BatchWrite") {
				return invoker(ctx, method, req, reply, cc, opts...)
			}
			bwReq, ok := req.(*pb.BatchWriteRequest)
			if !ok {
				return invoker(ctx, method, req, reply, cc, opts...)
			}
			writes := bwReq.GetWrites()
			docNames := extractIntegrationWriteDocNames(writes)
			wireBytes := proto.Size(bwReq)

			mu.Lock()
			shouldInject := false
			for _, name := range docNames {
				if !failedOnce[name] {
					shouldInject = true
					break
				}
			}
			if shouldInject {
				for _, name := range docNames {
					failedOnce[name] = true
				}
			}
			recorded = append(recorded, recordedIntegrationBatchWrite{
				wireBytes:  wireBytes,
				writeCount: len(writes),
				docNames:   docNames,
				injected:   shouldInject,
			})
			mu.Unlock()

			if shouldInject {
				bwResp, ok := reply.(*pb.BatchWriteResponse)
				if !ok {
					return fmt.Errorf("unexpected BatchWrite reply type %T", reply)
				}
				writeResults := make([]*pb.WriteResult, len(writes))
				statuses := make([]*rpcstatus.Status, len(writes))
				for i := range writes {
					writeResults[i] = &pb.WriteResult{}
					statuses[i] = &rpcstatus.Status{
						Code:    int32(codes.Aborted),
						Message: "injected transient abort for integration retry test",
					}
				}
				bwResp.WriteResults = writeResults
				bwResp.Status = statuses
				return nil
			}

			return invoker(ctx, method, req, reply, cc, opts...)
		}

		retryClient, err := newIntegrationGRPCClient(ctx, c.projectID, c.databaseID, authOpt,
			option.WithGRPCDialOption(grpc.WithChainUnaryInterceptor(interceptor)))
		if err != nil {
			t.Fatalf("NewClientWithDatabase failed: %v", err)
		}
		defer retryClient.Close()

		_, docPaths := runAndVerifyBulkWriterPayloads(t, retryClient, c, iColl.ID, docCount, size15Point9MiB)

		mu.Lock()
		defer mu.Unlock()
		injectedDocs := make(map[string]int)
		forwardedDocs := make(map[string]int)
		for i, rec := range recorded {
			if rec.writeCount > 1 && rec.wireBytes > maxBatchPayloadBytes {
				t.Errorf("gRPC BatchWrite[%d] violated 10 MiB multi-write limit: %d bytes across %d writes (injected=%t)",
					i, rec.wireBytes, rec.writeCount, rec.injected)
			}
			if rec.writeCount != 1 {
				t.Errorf("gRPC BatchWrite[%d] for 15.9 MiB doc had writeCount=%d, want 1 (wireBytes=%d, injected=%t)",
					i, rec.writeCount, rec.wireBytes, rec.injected)
			}
			for _, name := range rec.docNames {
				if rec.injected {
					injectedDocs[name]++
				} else {
					forwardedDocs[name]++
				}
			}
		}
		for _, p := range docPaths {
			if injectedDocs[p] != 1 {
				t.Errorf("doc %s injected attempts = %d, want 1", p, injectedDocs[p])
			}
			if forwardedDocs[p] < 1 {
				t.Errorf("doc %s live forwarded retry attempts = %d, want >= 1", p, forwardedDocs[p])
			}
		}
	})

	t.Run("REST_3x6MiB_Binary", func(t *testing.T) {
		ctx := context.Background()
		authOpt, err := integrationAuthOption(ctx)
		if err != nil {
			t.Fatalf("integrationAuthOption failed: %v", err)
		}
		restClient, err := newIntegrationRESTClient(ctx, c.projectID, c.databaseID, authOpt)
		if err != nil {
			t.Fatalf("newIntegrationRESTClient failed: %v", err)
		}
		defer restClient.Close()
		if !restClient.isREST {
			t.Fatal("newIntegrationRESTClient did not set isREST=true")
		}

		runAndVerifyBulkWriterPayloads(t, restClient, restClient, iColl.ID, docCount, size6MiB)
	})

	t.Run("REST_ForcedRetry_3x6MiB_Binary", func(t *testing.T) {
		ctx := context.Background()
		authOpt, err := integrationAuthOption(ctx)
		if err != nil {
			t.Fatalf("integrationAuthOption failed: %v", err)
		}
		authTransport, err := htransport.NewTransport(ctx, http.DefaultTransport, authOpt)
		if err != nil {
			t.Fatalf("htransport.NewTransport failed: %v", err)
		}

		var (
			mu         sync.Mutex
			failedOnce = make(map[string]bool)
			recorded   []recordedIntegrationBatchWrite
		)
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if !strings.Contains(req.URL.Path, ":batchWrite") {
				return authTransport.RoundTrip(req)
			}
			bodyBytes, err := io.ReadAll(req.Body)
			_ = req.Body.Close()
			if err != nil {
				return nil, err
			}
			var meta restBatchWriteRequestMeta
			if err := json.Unmarshal(bodyBytes, &meta); err != nil {
				return nil, fmt.Errorf("failed to parse REST batchWrite request: %w", err)
			}
			docNames := make([]string, len(meta.Writes))
			for i, wr := range meta.Writes {
				switch {
				case wr.Update != nil:
					docNames[i] = wr.Update.Name
				case wr.Delete != "":
					docNames[i] = wr.Delete
				case wr.Transform != nil:
					docNames[i] = wr.Transform.Document
				}
			}

			mu.Lock()
			shouldInject := false
			for _, name := range docNames {
				if !failedOnce[name] {
					shouldInject = true
					break
				}
			}
			if shouldInject {
				for _, name := range docNames {
					failedOnce[name] = true
				}
			}
			recorded = append(recorded, recordedIntegrationBatchWrite{
				wireBytes:  len(bodyBytes),
				writeCount: len(docNames),
				docNames:   docNames,
				injected:   shouldInject,
			})
			mu.Unlock()

			if shouldInject {
				writeResults := make([]*pb.WriteResult, len(docNames))
				statuses := make([]*rpcstatus.Status, len(docNames))
				for i := range docNames {
					writeResults[i] = &pb.WriteResult{}
					statuses[i] = &rpcstatus.Status{
						Code:    int32(codes.Aborted),
						Message: "injected transient REST abort for integration retry test",
					}
				}
				out, err := (protojson.MarshalOptions{UseEnumNumbers: true}).Marshal(&pb.BatchWriteResponse{
					WriteResults: writeResults,
					Status:       statuses,
				})
				if err != nil {
					return nil, err
				}
				return &http.Response{
					StatusCode:    http.StatusOK,
					Status:        "200 OK",
					Header:        http.Header{"Content-Type": []string{"application/json"}},
					Body:          io.NopCloser(bytes.NewReader(out)),
					ContentLength: int64(len(out)),
					Request:       req,
				}, nil
			}

			fwdReq := req.Clone(req.Context())
			fwdReq.Body = io.NopCloser(bytes.NewReader(bodyBytes))
			fwdReq.ContentLength = int64(len(bodyBytes))
			fwdReq.GetBody = func() (io.ReadCloser, error) {
				return io.NopCloser(bytes.NewReader(bodyBytes)), nil
			}
			return authTransport.RoundTrip(fwdReq)
		})

		restClient, err := newIntegrationRESTClient(ctx, c.projectID, c.databaseID,
			option.WithHTTPClient(&http.Client{Transport: rt}))
		if err != nil {
			t.Fatalf("newIntegrationRESTClient failed: %v", err)
		}
		defer restClient.Close()
		if !restClient.isREST {
			t.Fatal("newIntegrationRESTClient did not set isREST=true")
		}

		_, docPaths := runAndVerifyBulkWriterPayloads(t, restClient, restClient, iColl.ID, docCount, size6MiB)

		mu.Lock()
		defer mu.Unlock()
		injectedDocs := make(map[string]int)
		forwardedDocs := make(map[string]int)
		for i, rec := range recorded {
			if rec.wireBytes > maxBatchPayloadBytes {
				t.Errorf("REST BatchWrite[%d] body size = %d bytes (%d writes, injected=%t), exceeds %d",
					i, rec.wireBytes, rec.writeCount, rec.injected, maxBatchPayloadBytes)
			}
			if rec.writeCount != 1 {
				t.Errorf("REST BatchWrite[%d] for 6 MiB binary doc (~8 MiB Base64 JSON) had writeCount=%d, want 1 (wireBytes=%d, injected=%t)",
					i, rec.writeCount, rec.wireBytes, rec.injected)
			}
			for _, name := range rec.docNames {
				if rec.injected {
					injectedDocs[name]++
				} else {
					forwardedDocs[name]++
				}
			}
		}
		for _, p := range docPaths {
			if injectedDocs[p] != 1 {
				t.Errorf("doc %s injected REST attempts = %d, want 1", p, injectedDocs[p])
			}
			if forwardedDocs[p] < 1 {
				t.Errorf("doc %s live forwarded REST retry attempts = %d, want >= 1", p, forwardedDocs[p])
			}
		}
	})
}

func TestIntegration_DefaultDB(t *testing.T) {
	if defaultClient == nil {
		t.Skip("Default client not initialized")
	}

	t.Run("Create", testIntegrationCreate)
	t.Run("Get", testIntegrationGet)
	t.Run("GetAll", testIntegrationGetAll)
	t.Run("GetAll_WithRunOptions", testIntegrationGetAllWithRunOptions)
	t.Run("Query_WithRunOptions", testIntegrationQueryWithRunOptions)
	t.Run("Add", testIntegrationAdd)
	t.Run("Set", testIntegrationSet)
	t.Run("Delete", testIntegrationDelete)
	t.Run("Update", testIntegrationUpdate)
	t.Run("Collections", testIntegrationCollections)
	t.Run("ServerTimestamp", testIntegrationServerTimestamp)
	t.Run("MergeServerTimestamp", testIntegrationMergeServerTimestamp)
	t.Run("MergeNestedServerTimestamp", testIntegrationMergeNestedServerTimestamp)
	t.Run("OmitZero", testIntegrationOmitZero)
	t.Run("WriteBatch", testIntegrationWriteBatch)
	t.Run("QueryDocuments_WhereEntity", testIntegrationQueryDocumentsWhereEntity)
	t.Run("QueryDocuments", testIntegrationQueryDocuments)
	t.Run("QueryDocuments_LimitToLast_Fail", testIntegrationQueryDocumentsLimitToLastFail)
	t.Run("QueryUnary", testIntegrationQueryUnary)
	t.Run("QueryName", testIntegrationQueryName)
	t.Run("QueryNested", testIntegrationQueryNested)
	t.Run("RunTransaction", testIntegrationRunTransaction)
	t.Run("RunTransaction_WithRunOptions", testIntegrationRunTransactionWithRunOptions)
	t.Run("TransactionGetAll", testIntegrationTransactionGetAll)
	t.Run("WatchDocument", testIntegrationWatchDocument)
	t.Run("ArrayUnion_Create", testIntegrationArrayUnionCreate)
	t.Run("ArrayUnion_Update", testIntegrationArrayUnionUpdate)
	t.Run("ArrayUnion_Set", testIntegrationArrayUnionSet)
	t.Run("ArrayRemove_Create", testIntegrationArrayRemoveCreate)
	t.Run("ArrayRemove_Update", testIntegrationArrayRemoveUpdate)
	t.Run("ArrayRemove_Set", testIntegrationArrayRemoveSet)
	t.Run("FieldTransforms_Create", testIntegrationFieldTransformsCreate)
	t.Run("FieldTransforms_Update", testIntegrationFieldTransformsUpdate)
	t.Run("FieldTransforms_Set", testIntegrationFieldTransformsSet)
	t.Run("Serialize_Deserialize_WatchQuery", testIntegrationSerializeDeserializeWatchQuery)
	t.Run("WatchQuery", testIntegrationWatchQuery)
	t.Run("WatchQueryCancel", testIntegrationWatchQueryCancel)
	t.Run("MissingDocs", testIntegrationMissingDocs)
	t.Run("CollectionGroupQueries", testIntegrationCollectionGroupQueries)
	t.Run("ColGroupRefPartitions", testIntegrationColGroupRefPartitions)
	t.Run("ColGroupRefPartitionsLarge", testIntegrationColGroupRefPartitionsLarge)
	t.Run("NewClientWithDatabase", testIntegrationNewClientWithDatabase)
	t.Run("BulkWriter_Set", testIntegrationBulkWriterSet)
	t.Run("BulkWriter_Create", testIntegrationBulkWriterCreate)
	t.Run("BulkWriter", testIntegrationBulkWriter)
	t.Run("BulkWriter_ByteBudgetSplit", testIntegrationBulkWriterByteBudgetSplit)
	t.Run("AggregationQueries", testIntegrationAggregationQueries)
	t.Run("AggregationQueries_WithRunOptions", testIntegrationAggregationQueriesWithRunOptions)
	t.Run("CountAggregationQuery", testIntegrationCountAggregationQuery)
	t.Run("ClientReadTime", testIntegrationClientReadTime)
	t.Run("FindNearest", testIntegrationFindNearest)
	t.Run("TransactionReadTime", testIntegrationTransactionReadTime)
	t.Run("TransactionWithReadOptionsError", testIntegrationTransactionWithReadOptionsError)
}

func TestIntegration_EnterpriseDB(t *testing.T) {
	if len(enterpriseClients) == 0 {
		t.Skip("Enterprise clients not initialized")
	}
	for dbID, client := range enterpriseClients {
		t.Run(dbID, func(t *testing.T) {
			oldClient := iClient
			oldColl := iColl
			oldEdition := getCurrentEdition()

			newColl := client.Collection(collectionIDs.New())
			updateGlobals(client, newColl, editionEnterprise)

			t.Cleanup(func() {
				deleteCollection(context.Background(), newColl)
				updateGlobals(oldClient, oldColl, oldEdition)
			})

			t.Run("Create", testIntegrationCreate)
			t.Run("Get", testIntegrationGet)
			t.Run("NewClientWithDatabase", testIntegrationNewClientWithDatabase)
			t.Run("VerifyGRPCLimits", testIntegrationVerifyGRPCLimits)
			t.Run("BulkWriterLargeDocuments", testIntegrationBulkWriterLargeDocuments)

			t.Run("PipelineExecute", testIntegrationPipelineExecute)
			t.Run("PipelineStages", testIntegrationPipelineStages)
			t.Run("PipelineFunctions", testIntegrationPipelineFunctions)
			t.Run("Query_Pipeline", testIntegrationQueryPipeline)
			t.Run("AggregationQuery_Pipeline", testIntegrationAggregationQueryPipeline)
			t.Run("PipelineSubqueriesAndVariables", testIntegrationPipelineSubqueriesAndVariables)
			t.Run("PipelineSearch", testIntegrationPipelineSearch)
			t.Run("BSONTypes", testIntegrationBSONTypes)
			t.Run("BSONQueries", testIntegrationBSONQueries)
			t.Run("BSONCrossTypeOrder", testIntegrationBSONCrossTypeOrder)
			t.Run("BSONValidationRejection", testIntegrationBSONValidationRejection)
		})
	}
}
