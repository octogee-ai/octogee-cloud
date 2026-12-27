package fleetbroker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
)

type recordingMetadataBlobs struct {
	BlobStore
	meta     *BlobMetadata
	metaErr  error
	metaRead []string
	signed   []BlobSignedURLInput
}

func (b *recordingMetadataBlobs) Metadata(_ context.Context, key string) (*BlobMetadata, error) {
	b.metaRead = append(b.metaRead, key)
	return b.meta, b.metaErr
}

func (b *recordingMetadataBlobs) SignedURL(ctx context.Context, in BlobSignedURLInput, exp time.Time) (*BlobSignedURL, error) {
	b.signed = append(b.signed, in)
	return b.BlobStore.SignedURL(ctx, in, exp)
}

func blobMaterializationFixture() (*recordingMetadataBlobs, func(t *testing.T, path string, body map[string]any, status int)) {
	store, b := snapshotFixture()
	store.slugs = map[string]*platformstate.PlatformUserRecord{"alice": store.users["u1"]}
	blobs := &recordingMetadataBlobs{BlobStore: newMemBlobStore(), meta: &BlobMetadata{Size: "3", Generation: "17", MD5Hash: "kAFQmDzST7DWlj99KOF/cg=="}}
	return blobs, func(t *testing.T, path string, body map[string]any, status int) {
		t.Helper()
		if _, set := body["slug"]; !set {
			body["slug"] = "alice"
		}
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, "/blob/"+path, strings.NewReader(string(raw)))
		req.Header.Set("Content-Type", "application/json")
		res := httptest.NewRecorder()
		NewHandler(FleetDeps{Store: store, Blobs: blobs}).ServeHTTP(res, req.WithContext(middleware.WithBoundTenant(req.Context(), b)))
		if res.Code != status {
			t.Fatalf("%s %s = %d %s, want %d", path, raw, res.Code, res.Body.String(), status)
		}
	}
}

func TestProjectBlobUploadsRefuseInvalidRequestsBeforeSigning(t *testing.T) {
	hash := strings.Repeat("a", 64)
	for name, change := range map[string]map[string]any{
		"another user's slug":  {"slug": "other"},
		"project traversal":    {"projectSlug": "../other"},
		"digest traversal":     {"sha256": "../other"},
		"malformed checksum":   {"md5Hash": "invalid"},
		"negative size":        {"size": -1},
		"fractional size":      {"size": 0.5},
		"size above the limit": {"size": 536870913},
	} {
		t.Run(name, func(t *testing.T) {
			blobs, post := blobMaterializationFixture()
			body := map[string]any{"projectSlug": "app", "sha256": hash, "size": 3, "md5Hash": "kAFQmDzST7DWlj99KOF/cg==", "mimeType": "application/octet-stream"}
			for k, v := range change {
				body[k] = v
			}
			code := 400
			if name == "another user's slug" {
				code = 403
			}
			post(t, "project/upload-url", body, code)
			if len(blobs.signed) != 0 {
				t.Fatalf("signed %+v", blobs.signed)
			}
		})
	}
}

func TestBlobMaterializationReadsPinOnlyAVerifiedObjectOfTheAssignedOwner(t *testing.T) {
	for name, body := range map[string]map[string]any{
		"another user's slug":        {"slug": "other", "path": "projects/app/a", "size": 3},
		"path traversal":             {"path": "../other/a", "size": 3},
		"runtime state":              {"path": "runtime-state/a", "size": 3},
		"negative size":              {"path": "projects/app/a", "size": -1},
		"size above the limit":       {"path": "projects/app/a", "size": 536870913},
		"digest traversal":           {"path": "projects/app/a", "sha256": "../other", "size": 3},
		"project manifest traversal": {"projectSlug": "../other"},
	} {
		t.Run("refuses "+name+" without reading storage", func(t *testing.T) {
			blobs, post := blobMaterializationFixture()
			path, code := "materialization/read-url", 400
			if _, manifest := body["projectSlug"]; manifest {
				path = "materialization/manifest/read-url"
			}
			if body["slug"] == "other" {
				code = 403
			}
			post(t, path, body, code)
			if len(blobs.metaRead)+len(blobs.signed) != 0 {
				t.Fatalf("read %v signed %+v", blobs.metaRead, blobs.signed)
			}
		})
	}
	for name, meta := range map[string]*BlobMetadata{
		"a changed size":       {Size: "4", Generation: "17", MD5Hash: "kAFQmDzST7DWlj99KOF/cg=="},
		"a missing checksum":   {Size: "3", Generation: "17"},
		"a missing generation": {Size: "3", MD5Hash: "kAFQmDzST7DWlj99KOF/cg=="},
		"an unparseable size":  {Size: "three", Generation: "17", MD5Hash: "kAFQmDzST7DWlj99KOF/cg=="},
	} {
		t.Run("refuses "+name+" before signing", func(t *testing.T) {
			blobs, post := blobMaterializationFixture()
			blobs.meta = meta
			post(t, "materialization/read-url", map[string]any{"path": "projects/app/a", "size": 3}, 409)
			if len(blobs.signed) != 0 {
				t.Fatalf("signed %+v", blobs.signed)
			}
		})
	}
	t.Run("does not sign after a metadata read failure", func(t *testing.T) {
		blobs, post := blobMaterializationFixture()
		blobs.meta, blobs.metaErr = nil, errors.New("metadata unavailable")
		post(t, "materialization/read-url", map[string]any{"path": "projects/app/a", "size": 3}, 502)
		if len(blobs.signed) != 0 {
			t.Fatalf("signed %+v", blobs.signed)
		}
	})
	t.Run("ignores a client-supplied storage path", func(t *testing.T) {
		blobs, post := blobMaterializationFixture()
		post(t, "materialization/read-url", map[string]any{"path": "projects/app/images/a.png", "size": 3, "gcsPath": "customers/other/private"}, 200)
		if len(blobs.signed) != 1 || blobs.signed[0].GCSPath != "customers/alice/projects/app/images/a.png" || blobs.signed[0].Generation != "17" {
			t.Fatalf("signed %+v", blobs.signed)
		}
	})
}

type heldTargetStore struct {
	*mockFleetStore
	ops []platformstate.OperationRecord
}

func (s *heldTargetStore) ListOperationsForUID(context.Context, string, string, []string) ([]platformstate.OperationRecord, error) {
	return s.ops, nil
}

func heldTargetFixture(scenario string) (*heldTargetStore, middleware.BoundTenant) {
	slug, owner, cloud := "alice", "u1", "gce-vm"
	user := &platformstate.PlatformUserRecord{UID: owner, Slug: &slug, Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: "shared-source"}}
	root := &platformstate.GatewayRoot{GatewayID: "b-owner", GatewayClass: "isolated", DesiredStatus: "running", OwnerUID: &owner, BuilderSlug: &slug, LatestRelease: 1, DesiredRelease: 1}
	runtime := &platformstate.FleetRegistryRecord{GatewayID: "b-owner", Runtime: &cloud, VM: map[string]any{"instanceId": "4242"}, VMInstance: map[string]any{"ownerUid": owner, "builderSlug": slug}}
	op := platformstate.OperationRecord{ID: "move-0", Kind: "migrate-user", Status: "running", Input: recoveryObject{"uid": owner, "fromGatewayId": "shared-source", "toGatewayId": "b-owner"}}
	ops := []platformstate.OperationRecord{op}
	switch scenario {
	case "missing-operation":
		ops = nil
	case "duplicate-operation":
		ops = append(ops, op)
	case "unrelated-target":
		ops[0].Input = recoveryObject{"uid": owner, "fromGatewayId": "shared-source", "toGatewayId": "other"}
	case "ended-operation":
		ops[0].Status = "failed"
	case "cancelled":
		at := int64(1)
		ops[0].CancellationRequestedAt = &at
	case "cutover":
		at := int64(1)
		ops[0].CutoverCommittedAt = &at
	case "changed-instance":
		runtime.VM["instanceId"] = "4243"
	case "changed-source":
		user.Gateway.GatewayID = "other-source"
	case "retired":
		root.DesiredStatus = "retired"
	}
	store := &mockFleetStore{
		users: map[string]*platformstate.PlatformUserRecord{owner: user}, slugs: map[string]*platformstate.PlatformUserRecord{slug: user},
		roots: map[string]*platformstate.GatewayRoot{"b-owner": root}, fleet: map[string]*platformstate.FleetRegistryRecord{"b-owner": runtime},
	}
	return &heldTargetStore{mockFleetStore: store, ops: ops}, middleware.BoundTenant{Kind: "gateway", GatewayID: "b-owner", OwnerUID: owner, PodUID: "4242", PodName: "octogee-gateway-b-owner-vm-4242", SAName: "octogee-gw-b-owner"}
}

func TestHeldTargetReadsOnlyTheSourceOwnersProjectsDuringItsOneRunningMove(t *testing.T) {
	heldRead := []struct {
		path string
		body map[string]any
	}{
		{"materialization/manifest/read-url", map[string]any{"projectSlug": "app"}},
		{"materialization/read-url", map[string]any{"path": "projects/app/a.png", "size": 3}},
	}
	call := func(t *testing.T, store *heldTargetStore, b middleware.BoundTenant, blobs *recordingMetadataBlobs, path string, body map[string]any, status int) {
		t.Helper()
		body["slug"] = "alice"
		raw, _ := json.Marshal(body)
		postFleet(t, FleetDeps{Store: store, Blobs: blobs}, b, "/blob/"+path, string(raw), status)
	}
	newBlobs := func() *recordingMetadataBlobs {
		return &recordingMetadataBlobs{BlobStore: newMemBlobStore(), meta: &BlobMetadata{Size: "3", Generation: "17", MD5Hash: "kAFQmDzST7DWlj99KOF/cg=="}}
	}
	t.Run("hydrates project manifests and blobs while the owner stays on the source", func(t *testing.T) {
		store, b := heldTargetFixture("valid")
		blobs := newBlobs()
		for _, r := range heldRead {
			call(t, store, b, blobs, r.path, r.body, 200)
		}
		if len(blobs.metaRead) != 1 || len(blobs.signed) != 2 || store.users["u1"].Gateway.GatewayID != "shared-source" {
			t.Fatalf("read %v signed %+v gateway %s", blobs.metaRead, blobs.signed, store.users["u1"].Gateway.GatewayID)
		}
	})
	for _, scenario := range []string{"missing-operation", "duplicate-operation", "unrelated-target", "ended-operation", "cancelled", "cutover", "changed-instance", "changed-source", "retired"} {
		t.Run("refuses a "+scenario+" before reading or signing", func(t *testing.T) {
			store, b := heldTargetFixture(scenario)
			blobs := newBlobs()
			for _, r := range heldRead {
				call(t, store, b, blobs, r.path, r.body, 403)
			}
			if len(blobs.metaRead)+len(blobs.signed) != 0 {
				t.Fatalf("read %v signed %+v", blobs.metaRead, blobs.signed)
			}
		})
	}
	hash := strings.Repeat("a", 64)
	for _, tc := range []struct {
		name, path string
		body       map[string]any
		status     int
	}{
		{"workspace-root blob verification", "materialization/read-url", map[string]any{"path": "images/a.png", "workspace": true, "size": 3}, 403},
		{"a non-project blob", "materialization/read-url", map[string]any{"path": "runtime-state/a", "size": 3}, 400},
		{"project traversal", "materialization/manifest/read-url", map[string]any{"projectSlug": "../other"}, 400},
		{"a project blob upload", "project/upload-url", map[string]any{"projectSlug": "app", "sha256": hash, "size": 3, "md5Hash": "kAFQmDzST7DWlj99KOF/cg=="}, 403},
		{"a workspace upload", "upload-url", map[string]any{"path": "projects/app/a.png", "size": 3}, 403},
		{"a manifest write", "manifest/write-url", map[string]any{"ifGenerationMatch": "0"}, 403},
		{"a workspace manifest read", "manifest/read-url", map[string]any{}, 403},
	} {
		t.Run("does not extend held authority to "+tc.name, func(t *testing.T) {
			store, b := heldTargetFixture("valid")
			blobs := newBlobs()
			call(t, store, b, blobs, tc.path, tc.body, tc.status)
			if len(blobs.metaRead)+len(blobs.signed) != 0 {
				t.Fatalf("read %v signed %+v", blobs.metaRead, blobs.signed)
			}
		})
	}
}
