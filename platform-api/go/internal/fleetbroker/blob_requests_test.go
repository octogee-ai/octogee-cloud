package fleetbroker

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

type signedFixture struct {
	BlobStore
	previous BlobSignedURLInput
	after    func()
}

func (f *signedFixture) Metadata(context.Context, string) (*BlobMetadata, error) {
	return &BlobMetadata{Size: "3", Generation: "654", MD5Hash: "kAFQmDzST7DWlj99KOF/cg=="}, nil
}
func (f *signedFixture) SignedURL(ctx context.Context, in BlobSignedURLInput, exp time.Time) (*BlobSignedURL, error) {
	f.previous = in
	if f.after != nil {
		f.after()
	}
	return f.BlobStore.SignedURL(ctx, in, exp)
}
func TestGatewayBlobRequests(t *testing.T) {
	store, b := snapshotFixture()
	store.slugs = map[string]*platformstate.PlatformUserRecord{"alice": store.users["u1"]}
	blobs := &signedFixture{BlobStore: newMemBlobStore()}
	deps := FleetDeps{Store: store, Blobs: blobs}
	hash := strings.Repeat("a", 64)
	for _, tc := range []struct {
		path   string
		input  recoveryObject
		status int
		key    string
	}{
		{"manifest/read-url", recoveryObject{}, 200, ".files/manifest.json"},
		{"manifest/write-url", recoveryObject{"ifGenerationMatch": "0"}, 200, ".files/manifest.json"},
		{"manifest/write-url", recoveryObject{"ifGenerationMatch": "bad"}, 400, ""},
		{"materialization/manifest/read-url", recoveryObject{"projectSlug": "demo"}, 200, "projects/demo/.files/manifest.json"},
		{"materialization/read-url", recoveryObject{"path": "projects/demo/a b", "size": 3, "sha256": hash}, 200, "projects/demo/.objects/" + hash},
		{"materialization/read-url", recoveryObject{"path": "notes/x", "workspace": true, "size": 3, "sha256": hash}, 200, ".objects/" + hash},
		{"materialization/read-url", recoveryObject{"path": "projects/demo/a", "size": 4}, 409, ""},
		{"materialization/read-url", recoveryObject{"path": "notes/x", "size": 3}, 400, ""},
		{"project/upload-url", recoveryObject{"projectSlug": "demo", "size": 3, "sha256": hash, "md5Hash": "kAFQmDzST7DWlj99KOF/cg=="}, 200, "projects/demo/.objects/" + hash},
		{"upload-url", recoveryObject{"path": "notes/x", "size": 3}, 200, "notes/x"},
		{"upload-url", recoveryObject{"path": "notes/x", "size": 100<<20 + 1}, 400, ""},
		{"download-url", recoveryObject{"path": "notes/x"}, 200, "notes/x"},
		{"download-url", recoveryObject{"path": "notes/../x"}, 400, ""},
		{"download-url", recoveryObject{"path": "runtime-state/x"}, 400, ""},
		{"download-url", recoveryObject{"path": ".objects/x"}, 400, ""},
		{"download-url", recoveryObject{"gcsPath": "customers/bob/workspace/file"}, 400, ""},
	} {
		tc.input["slug"] = "alice"
		payload, _ := json.Marshal(tc.input)
		response := postFleet(t, deps, b, "/blob/"+tc.path, string(payload), tc.status)
		if tc.status != 200 {
			continue
		}
		if tc.path == "materialization/read-url" {
			if !sameInt(response["size"], 3) || response["generation"] != "654" || blobs.previous.Generation != "654" || response["md5Hash"] != "kAFQmDzST7DWlj99KOF/cg==" {
				t.Fatal(response)
			}
			response = asObject(response["download"])
		}
		if tc.path == "project/upload-url" && (blobs.previous.ContentLength == nil || *blobs.previous.ContentLength != 3 || blobs.previous.ContentMD5 == "" || blobs.previous.IfGenerationMatch != "0") {
			t.Fatal(blobs.previous)
		}
		if response["gcsPath"] != "customers/alice/"+tc.key {
			t.Fatal(response)
		}
	}
	postFleet(t, deps, b, "/blob/download-url", `{"slug":"bob","path":"notes/x"}`, 403)
}
func TestRestoreBlobBoundToCurrentAttempt(t *testing.T) {
	f, b, d, _ := freshFixture(t, false)
	f.slugs = map[string]*platformstate.PlatformUserRecord{"alice": f.users["u1"]}
	blobs := &signedFixture{BlobStore: newMemBlobStore()}
	d.Blobs = blobs
	const body = `{"slug":"alice","workspace":true,"path":"notes/x","size":3}`
	postFleet(t, d, b, "/blob/upload-url", body, 403)
	postFleet(t, d, b, "/blob/materialization/read-url", body, 200)
	blobs.after = func() { f.operation.RestoreAttempt["attemptId"] = "other" }
	postFleet(t, d, b, "/blob/materialization/read-url", body, 403)
}
