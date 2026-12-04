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

package storage

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/internal/testutil"
	"github.com/google/go-cmp/cmp"
	"google.golang.org/grpc/codes"
)

const (
	enterpriseTestEnvVar              = "GOOGLE_CLOUD_GO_TEST_ENTERPRISE"
	standardEnterpriseClass           = "STANDARD_ENTERPRISE"
	lrStandardEnterpriseClass         = "LR_STANDARD_ENTERPRISE"
	standardFlexbackupEnterpriseClass = "STANDARD_FLEXBACKUP_ENTERPRISE"
	enterpriseRegionalLocation        = "us-central1"
	enterpriseMultiRegionLocation     = "us"
	enterpriseTestPayload             = "enterprise storage class end-to-end verification payload"
)

// TestIntegration_EnterpriseStorageClass_BucketAndObject verifies bucket
// creation, inherited object uploads, metadata inspection, and object reads
// across all Enterprise storage classes over HTTP (XML and JSON reads) and
// gRPC transports.
func TestIntegration_EnterpriseStorageClass_BucketAndObject(t *testing.T) {
	skipUnlessEnterpriseEnabled(t)
	tests := []struct {
		name         string
		location     string
		storageClass string
	}{
		{
			name:         "standard_enterprise",
			location:     enterpriseRegionalLocation,
			storageClass: standardEnterpriseClass,
		},
		{
			name:         "lr_standard_enterprise",
			location:     enterpriseRegionalLocation,
			storageClass: lrStandardEnterpriseClass,
		},
		{
			name:         "standard_flexbackup_enterprise",
			location:     enterpriseMultiRegionLocation,
			storageClass: standardFlexbackupEnterpriseClass,
		},
	}

	ctx := skipZonalBucket(t.Context(), "enterprise storage classes are not zonal")
	multiTransportTest(ctx, t, func(t *testing.T, _ context.Context, _ string, prefix string, client *Client) {
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				subCtx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
				defer cancel()

				bkt := createEnterpriseBucket(subCtx, t, client, prefix, &BucketAttrs{
					Location:     tc.location,
					StorageClass: tc.storageClass,
				})

				bktAttrs, err := bkt.Attrs(subCtx)
				if err != nil {
					t.Fatalf("Bucket(%q).Attrs() error = %v", bkt.BucketName(), err)
				}
				if bktAttrs.StorageClass != tc.storageClass {
					t.Errorf("Bucket(%q).Attrs().StorageClass = %q, want %q", bkt.BucketName(), bktAttrs.StorageClass, tc.storageClass)
				}
				if !strings.EqualFold(bktAttrs.Location, tc.location) {
					t.Errorf("Bucket(%q).Attrs().Location = %q, want %q (case-insensitive)", bkt.BucketName(), bktAttrs.Location, tc.location)
				}

				obj := bkt.Object("inherited-" + uidSpaceObjects.New())
				w := obj.If(Conditions{DoesNotExist: true}).NewWriter(subCtx)
				w.ContentType = "text/plain"
				if err := writeContents(w, []byte(enterpriseTestPayload)); err != nil {
					t.Fatalf("Writer.Close(%q) error = %v", obj.ObjectName(), err)
				}
				if got := w.Attrs().StorageClass; got != tc.storageClass {
					t.Errorf("Writer.Attrs(%q).StorageClass = %q, want %q", obj.ObjectName(), got, tc.storageClass)
				}

				objAttrs, err := obj.Generation(w.Attrs().Generation).Attrs(subCtx)
				if err != nil {
					t.Fatalf("Object(%q).Attrs() error = %v", obj.ObjectName(), err)
				}
				if objAttrs.StorageClass != tc.storageClass {
					t.Errorf("Object(%q).Attrs().StorageClass = %q, want %q", obj.ObjectName(), objAttrs.StorageClass, tc.storageClass)
				}

				gotBytes, err := readObject(subCtx, obj.Generation(w.Attrs().Generation))
				if err != nil {
					t.Fatalf("readObject(%q) error = %v", obj.ObjectName(), err)
				}
				if !bytes.Equal(gotBytes, []byte(enterpriseTestPayload)) {
					t.Errorf("readObject(%q) = %q, want %q", obj.ObjectName(), string(gotBytes), enterpriseTestPayload)
				}
			})
		}
	})
}

// TestIntegration_EnterpriseStorageClass_Operations verifies bucket default
// storage class updates, per-object overrides, in-place storage class rewrites,
// compose, and soft-delete restore on Enterprise storage classes.
func TestIntegration_EnterpriseStorageClass_Operations(t *testing.T) {
	skipUnlessEnterpriseEnabled(t)
	ctx := skipExtraReadAPIs(t.Context(), "does not test extra read APIs")
	multiTransportTest(ctx, t, func(t *testing.T, ctx context.Context, _ string, prefix string, client *Client) {
		bkt := createEnterpriseBucket(ctx, t, client, prefix, &BucketAttrs{
			Location:     enterpriseRegionalLocation,
			StorageClass: standardEnterpriseClass,
			SoftDeletePolicy: &SoftDeletePolicy{
				RetentionDuration: 7 * 24 * time.Hour,
			},
		})

		// Update bucket default storage class:
		// STANDARD_ENTERPRISE -> LR_STANDARD_ENTERPRISE -> STANDARD_ENTERPRISE.
		initialAttrs, err := bkt.Attrs(ctx)
		if err != nil {
			t.Fatalf("Bucket(%q).Attrs() error = %v", bkt.BucketName(), err)
		}
		updatedLR, err := bkt.If(BucketConditions{MetagenerationMatch: initialAttrs.MetaGeneration}).Update(ctx, BucketAttrsToUpdate{
			StorageClass: lrStandardEnterpriseClass,
		})
		if err != nil {
			t.Fatalf("Bucket(%q).Update(%q) error = %v", bkt.BucketName(), lrStandardEnterpriseClass, err)
		}
		if updatedLR.StorageClass != lrStandardEnterpriseClass {
			t.Errorf("Bucket(%q).Update(%q).StorageClass = %q, want %q", bkt.BucketName(), lrStandardEnterpriseClass, updatedLR.StorageClass, lrStandardEnterpriseClass)
		}

		restoredSE, err := bkt.If(BucketConditions{MetagenerationMatch: updatedLR.MetaGeneration}).Update(ctx, BucketAttrsToUpdate{
			StorageClass: standardEnterpriseClass,
		})
		if err != nil {
			t.Fatalf("Bucket(%q).Update(%q) error = %v", bkt.BucketName(), standardEnterpriseClass, err)
		}
		if restoredSE.StorageClass != standardEnterpriseClass {
			t.Errorf("Bucket(%q).Update(%q).StorageClass = %q, want %q", bkt.BucketName(), standardEnterpriseClass, restoredSE.StorageClass, standardEnterpriseClass)
		}

		// Upload an object inheriting bucket default STANDARD_ENTERPRISE.
		inheritedObj := bkt.Object("inherited-" + uidSpaceObjects.New())
		wInherited := inheritedObj.If(Conditions{DoesNotExist: true}).NewWriter(ctx)
		wInherited.ContentType = "text/plain"
		if err := writeContents(wInherited, []byte(enterpriseTestPayload)); err != nil {
			t.Fatalf("Writer.Close(%q) error = %v", inheritedObj.ObjectName(), err)
		}
		if got := wInherited.Attrs().StorageClass; got != standardEnterpriseClass {
			t.Errorf("Writer.Attrs(%q).StorageClass = %q, want %q", inheritedObj.ObjectName(), got, standardEnterpriseClass)
		}

		// Upload an object with explicit per-object STANDARD_ENTERPRISE storage class
		// so compose can combine two same-class STANDARD_ENTERPRISE sources.
		explicitSEObj := bkt.Object("explicit-se-" + uidSpaceObjects.New())
		wExplicitSE := explicitSEObj.If(Conditions{DoesNotExist: true}).NewWriter(ctx)
		wExplicitSE.ContentType = "text/plain"
		wExplicitSE.StorageClass = standardEnterpriseClass
		if err := writeContents(wExplicitSE, []byte(enterpriseTestPayload)); err != nil {
			t.Fatalf("Writer.Close(%q) error = %v", explicitSEObj.ObjectName(), err)
		}
		if got := wExplicitSE.Attrs().StorageClass; got != standardEnterpriseClass {
			t.Errorf("Writer.Attrs(%q).StorageClass = %q, want %q", explicitSEObj.ObjectName(), got, standardEnterpriseClass)
		}

		// Upload an object with explicit per-object LR_STANDARD_ENTERPRISE override.
		explicitLRObj := bkt.Object("explicit-lr-" + uidSpaceObjects.New())
		wExplicitLR := explicitLRObj.If(Conditions{DoesNotExist: true}).NewWriter(ctx)
		wExplicitLR.ContentType = "text/plain"
		wExplicitLR.StorageClass = lrStandardEnterpriseClass
		if err := writeContents(wExplicitLR, []byte(enterpriseTestPayload)); err != nil {
			t.Fatalf("Writer.Close(%q) error = %v", explicitLRObj.ObjectName(), err)
		}
		if got := wExplicitLR.Attrs().StorageClass; got != lrStandardEnterpriseClass {
			t.Errorf("Writer.Attrs(%q).StorageClass = %q, want %q", explicitLRObj.ObjectName(), got, lrStandardEnterpriseClass)
		}

		// In-place rewrite storage class transitions:
		// STANDARD_ENTERPRISE -> LR_STANDARD_ENTERPRISE -> STANDARD -> STANDARD_ENTERPRISE.
		curGen := wInherited.Attrs().Generation
		for _, targetClass := range []string{lrStandardEnterpriseClass, "STANDARD", standardEnterpriseClass} {
			copier := inheritedObj.If(Conditions{GenerationMatch: curGen}).CopierFrom(inheritedObj)
			copier.StorageClass = targetClass
			rewritten, err := copier.Run(ctx)
			if err != nil {
				t.Fatalf("Copier.Run(%q -> %q) error = %v", inheritedObj.ObjectName(), targetClass, err)
			}
			if rewritten.StorageClass != targetClass {
				t.Errorf("Copier.Run(%q -> %q).StorageClass = %q, want %q", inheritedObj.ObjectName(), targetClass, rewritten.StorageClass, targetClass)
			}
			curGen = rewritten.Generation
		}

		// Compose two STANDARD_ENTERPRISE objects into a STANDARD_ENTERPRISE destination.
		composedObj := bkt.Object("composed-" + uidSpaceObjects.New())
		composer := composedObj.If(Conditions{DoesNotExist: true}).ComposerFrom(
			inheritedObj.Generation(curGen),
			explicitSEObj.Generation(wExplicitSE.Attrs().Generation),
		)
		composer.ContentType = "text/plain"
		composer.StorageClass = standardEnterpriseClass
		composedAttrs, err := composer.Run(ctx)
		if err != nil {
			t.Fatalf("Composer.Run(%q) error = %v", composedObj.ObjectName(), err)
		}
		if composedAttrs.StorageClass != standardEnterpriseClass {
			t.Errorf("Composer.Run(%q).StorageClass = %q, want %q", composedObj.ObjectName(), composedAttrs.StorageClass, standardEnterpriseClass)
		}
		wantComposedSize := int64(len(enterpriseTestPayload) * 2)
		if composedAttrs.Size != wantComposedSize {
			t.Errorf("Composer.Run(%q).Size = %d, want %d", composedObj.ObjectName(), composedAttrs.Size, wantComposedSize)
		}

		// Soft-delete and restore an object, verifying Enterprise storage class is preserved.
		explicitLRGen := wExplicitLR.Attrs().Generation
		if err := explicitLRObj.Generation(explicitLRGen).Delete(ctx); err != nil {
			t.Fatalf("Object(%q).Delete() error = %v", explicitLRObj.ObjectName(), err)
		}
		restoredObjAttrs, err := explicitLRObj.Generation(explicitLRGen).Restore(ctx, &RestoreOptions{})
		if err != nil {
			t.Fatalf("Object(%q).Restore() error = %v", explicitLRObj.ObjectName(), err)
		}
		if restoredObjAttrs.StorageClass != lrStandardEnterpriseClass {
			t.Errorf("Object(%q).Restore().StorageClass = %q, want %q", explicitLRObj.ObjectName(), restoredObjAttrs.StorageClass, lrStandardEnterpriseClass)
		}
		gotBytes, err := readObject(ctx, explicitLRObj.Generation(restoredObjAttrs.Generation))
		if err != nil {
			t.Fatalf("readObject(%q) after restore error = %v", explicitLRObj.ObjectName(), err)
		}
		if !bytes.Equal(gotBytes, []byte(enterpriseTestPayload)) {
			t.Errorf("readObject(%q) after restore = %q, want %q", explicitLRObj.ObjectName(), string(gotBytes), enterpriseTestPayload)
		}
	})
}

// TestIntegration_EnterpriseStorageClass_HNS verifies Enterprise storage class
// behavior on a Hierarchical Namespace (HNS) bucket, including object Move and
// gRPC MultiRangeDownloader (BidiReadObject) reads.
func TestIntegration_EnterpriseStorageClass_HNS(t *testing.T) {
	skipUnlessEnterpriseEnabled(t)
	ctx := skipExtraReadAPIs(t.Context(), "does not test extra read APIs")
	multiTransportTest(ctx, t, func(t *testing.T, ctx context.Context, _ string, prefix string, client *Client) {
		bkt := createEnterpriseBucket(ctx, t, client, prefix, &BucketAttrs{
			Location:                 enterpriseRegionalLocation,
			StorageClass:             standardEnterpriseClass,
			UniformBucketLevelAccess: UniformBucketLevelAccess{Enabled: true},
			HierarchicalNamespace:    &HierarchicalNamespace{Enabled: true},
			SoftDeletePolicy:         &SoftDeletePolicy{RetentionDuration: 0},
		})

		bktAttrs, err := bkt.Attrs(ctx)
		if err != nil {
			t.Fatalf("Bucket(%q).Attrs() error = %v", bkt.BucketName(), err)
		}
		if bktAttrs.StorageClass != standardEnterpriseClass {
			t.Errorf("Bucket(%q).Attrs().StorageClass = %q, want %q", bkt.BucketName(), bktAttrs.StorageClass, standardEnterpriseClass)
		}
		if bktAttrs.HierarchicalNamespace == nil || !bktAttrs.HierarchicalNamespace.Enabled {
			t.Errorf("Bucket(%q).Attrs().HierarchicalNamespace = %+v, want enabled", bkt.BucketName(), bktAttrs.HierarchicalNamespace)
		}

		srcObj := bkt.Object("hns/src-" + uidSpaceObjects.New())
		w := srcObj.If(Conditions{DoesNotExist: true}).NewWriter(ctx)
		w.ContentType = "text/plain"
		if err := writeContents(w, []byte(enterpriseTestPayload)); err != nil {
			t.Fatalf("Writer.Close(%q) error = %v", srcObj.ObjectName(), err)
		}
		if got := w.Attrs().StorageClass; got != standardEnterpriseClass {
			t.Errorf("Writer.Attrs(%q).StorageClass = %q, want %q", srcObj.ObjectName(), got, standardEnterpriseClass)
		}

		dstName := "hns/dst-" + uidSpaceObjects.New()
		movedAttrs, err := srcObj.If(Conditions{GenerationMatch: w.Attrs().Generation}).Move(ctx, MoveObjectDestination{
			Object:     dstName,
			Conditions: &Conditions{DoesNotExist: true},
		})
		if err != nil {
			t.Fatalf("Object(%q).Move(%q) error = %v", srcObj.ObjectName(), dstName, err)
		}
		if movedAttrs.StorageClass != standardEnterpriseClass {
			t.Errorf("Object(%q).Move(%q).StorageClass = %q, want %q", srcObj.ObjectName(), dstName, movedAttrs.StorageClass, standardEnterpriseClass)
		}

		dstObj := bkt.Object(dstName).Generation(movedAttrs.Generation)
		gotBytes, err := readObject(ctx, dstObj)
		if err != nil {
			t.Fatalf("readObject(%q) error = %v", dstName, err)
		}
		if !bytes.Equal(gotBytes, []byte(enterpriseTestPayload)) {
			t.Errorf("readObject(%q) = %q, want %q", dstName, string(gotBytes), enterpriseTestPayload)
		}

		if client.rpcSystem == rpcSystemGRPC {
			bidiClient := testConfigGRPC(ctx, t, WithGRPCBidiReads())
			t.Cleanup(func() {
				bidiClient.Close()
			})

			bidiObj := bidiClient.Bucket(bkt.BucketName()).Object(dstName).Generation(movedAttrs.Generation)
			mrd, err := bidiObj.NewMultiRangeDownloader(ctx)
			if err != nil {
				t.Fatalf("Object(%q).NewMultiRangeDownloader() error = %v", dstName, err)
			}
			var buf bytes.Buffer
			var rangeErr error
			mrd.Add(&buf, 0, int64(len(enterpriseTestPayload)), func(_, _ int64, err error) {
				rangeErr = err
			})
			mrd.Wait()
			if err := mrd.Close(); err != nil {
				t.Fatalf("MultiRangeDownloader.Close(%q) error = %v", dstName, err)
			}
			if rangeErr != nil {
				t.Fatalf("MultiRangeDownloader.Add(%q) callback error = %v", dstName, rangeErr)
			}
			if !bytes.Equal(buf.Bytes(), []byte(enterpriseTestPayload)) {
				t.Errorf("MultiRangeDownloader(%q) = %q, want %q", dstName, buf.String(), enterpriseTestPayload)
			}
		}
	})
}

// TestIntegration_EnterpriseStorageClass_Lifecycle verifies Object Lifecycle
// Management rules targeting STANDARD_ENTERPRISE and LR_STANDARD_ENTERPRISE.
func TestIntegration_EnterpriseStorageClass_Lifecycle(t *testing.T) {
	skipUnlessEnterpriseEnabled(t)
	ctx := skipExtraReadAPIs(t.Context(), "does not test extra read APIs")
	multiTransportTest(ctx, t, func(t *testing.T, ctx context.Context, _ string, prefix string, client *Client) {
		wantLifecycle := Lifecycle{
			Rules: []LifecycleRule{
				{
					Action: LifecycleAction{
						Type:         SetStorageClassAction,
						StorageClass: standardEnterpriseClass,
					},
					Condition: LifecycleCondition{
						AgeInDays:             10,
						MatchesStorageClasses: []string{"STANDARD"},
					},
				},
				{
					Action: LifecycleAction{
						Type:         SetStorageClassAction,
						StorageClass: lrStandardEnterpriseClass,
					},
					Condition: LifecycleCondition{
						AgeInDays:             20,
						MatchesStorageClasses: []string{"STANDARD", standardEnterpriseClass},
					},
				},
				{
					Action: LifecycleAction{Type: DeleteAction},
					Condition: LifecycleCondition{
						AgeInDays:             30,
						MatchesStorageClasses: []string{standardEnterpriseClass, lrStandardEnterpriseClass},
					},
				},
			},
		}

		bkt := createEnterpriseBucket(ctx, t, client, prefix, &BucketAttrs{
			Location:     enterpriseRegionalLocation,
			StorageClass: standardEnterpriseClass,
			Lifecycle:    wantLifecycle,
		})

		gotAttrs, err := bkt.Attrs(ctx)
		if err != nil {
			t.Fatalf("Bucket(%q).Attrs() error = %v", bkt.BucketName(), err)
		}
		if diff := cmp.Diff(wantLifecycle, gotAttrs.Lifecycle); diff != "" {
			t.Errorf("Bucket(%q).Attrs().Lifecycle diff (-want +got):\n%s", bkt.BucketName(), diff)
		}
	})
}

// TestIntegration_EnterpriseStorageClass_AutoclassRejected verifies that
// creating an Autoclass-enabled bucket with an Enterprise default storage class
// is rejected by the backend.
func TestIntegration_EnterpriseStorageClass_AutoclassRejected(t *testing.T) {
	skipUnlessEnterpriseEnabled(t)
	ctx := skipExtraReadAPIs(t.Context(), "does not test extra read APIs")
	multiTransportTest(ctx, t, func(t *testing.T, ctx context.Context, _ string, prefix string, client *Client) {
		bktName := prefix + uidSpace.New()
		bkt := client.Bucket(bktName)
		err := bkt.Create(ctx, testutil.ProjID(), &BucketAttrs{
			Location:     enterpriseRegionalLocation,
			StorageClass: standardEnterpriseClass,
			Autoclass:    &Autoclass{Enabled: true},
		})
		if err == nil {
			t.Cleanup(func() {
				cleanupCtx, cancel := context.WithTimeout(context.Background(), time.Minute)
				defer cancel()
				if killErr := killBucket(cleanupCtx, client, bktName); killErr != nil {
					t.Logf("cleanup bucket %q: %v", bktName, killErr)
				}
			})
			t.Fatalf("Bucket(%q).Create(Autoclass+STANDARD_ENTERPRISE) = nil, want InvalidArgument/400", bktName)
		}
		if !errorIsStatusCode(err, http.StatusBadRequest, codes.InvalidArgument) {
			t.Errorf("Bucket(%q).Create(Autoclass+STANDARD_ENTERPRISE) error = %v, want HTTP 400 or gRPC InvalidArgument", bktName, err)
		}
	})
}

func skipUnlessEnterpriseEnabled(t *testing.T) {
	t.Helper()
	if testing.Short() {
		t.Skip("Integration tests skipped in short mode")
	}
	enabled, err := strconv.ParseBool(strings.TrimSpace(os.Getenv(enterpriseTestEnvVar)))
	if err != nil || !enabled {
		t.Skipf("Skipping Enterprise storage class integration tests; set %s=true on an allowlisted project to enable.", enterpriseTestEnvVar)
	}
}

func createEnterpriseBucket(ctx context.Context, t *testing.T, client *Client, prefix string, attrs *BucketAttrs) *BucketHandle {
	t.Helper()
	bktName := prefix + uidSpace.New()
	bkt := client.Bucket(bktName)
	if err := bkt.Retryer(WithMaxAttempts(10)).Create(ctx, testutil.ProjID(), attrs); err != nil {
		t.Fatalf("Bucket(%q).Create(%+v) error = %v", bktName, attrs, err)
	}
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := killBucket(cleanupCtx, client, bktName); err != nil {
			t.Logf("cleanup bucket %q: %v", bktName, err)
		}
	})
	return bkt
}
