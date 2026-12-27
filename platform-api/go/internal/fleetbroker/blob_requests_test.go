package fleetbroker

import (
	"context"
	"encoding/json"
	"net/url"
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
		{"manifest/write-url", recoveryObject{"ifGenerationMatch": "0", "size": 2}, 200, ".files/manifest.json"},
		{"manifest/write-url", recoveryObject{"ifGenerationMatch": "0", "size": 10 << 20}, 200, ".files/manifest.json"},
		{"manifest/write-url", recoveryObject{"ifGenerationMatch": "0"}, 200, ".files/manifest.json"},
		{"manifest/write-url", recoveryObject{"ifGenerationMatch": "0", "size": nil}, 400, ""},
		{"manifest/write-url", recoveryObject{"ifGenerationMatch": "0", "size": "2"}, 400, ""},
		{"manifest/write-url", recoveryObject{"ifGenerationMatch": "0", "size": 0}, 400, ""},
		{"manifest/write-url", recoveryObject{"ifGenerationMatch": "0", "size": -1}, 400, ""},
		{"manifest/write-url", recoveryObject{"ifGenerationMatch": "0", "size": 10<<20 + 1}, 400, ""},
		{"manifest/write-url", recoveryObject{"ifGenerationMatch": "bad", "size": 2}, 400, ""},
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
		if tc.path == "manifest/write-url" {
			if _, hasSize := tc.input["size"]; hasSize {
				wantSize, _ := integer(tc.input["size"])
				if blobs.previous.ContentLength == nil || *blobs.previous.ContentLength != wantSize {
					t.Fatalf("manifest/write-url did not bind ContentLength=%d: %+v", wantSize, blobs.previous)
				}
			} else if blobs.previous.ContentLength != nil {
				t.Fatalf("legacy manifest/write-url omitting size should not set ContentLength: %+v", blobs.previous)
			}
		}
		if tc.path == "upload-url" && (blobs.previous.ContentLength == nil || *blobs.previous.ContentLength != 3) {
			t.Fatalf("generic upload-url did not bind ContentLength: %+v", blobs.previous)
		}
		if response["gcsPath"] != "customers/alice/"+tc.key {
			t.Fatal(response)
		}
	}
	postFleet(t, deps, b, "/blob/download-url", `{"slug":"bob","path":"notes/x"}`, 403)
}

func TestGenericBlobUploadURLSignsContentLengthAndRejectsNegativeLength(t *testing.T) {
	store, b := snapshotFixture()
	store.slugs = map[string]*platformstate.PlatformUserRecord{"alice": store.users["u1"]}
	fixedNow := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	gcs, err := NewGCSBlobStore(GCSClientOptions{
		Bucket:         "octogee-blobs",
		ServiceAccount: "signer@example.iam.gserviceaccount.com",
		SignBlob:       func(context.Context, string) ([]byte, error) { return []byte("sig"), nil },
		Now:            func() time.Time { return fixedNow },
	})
	if err != nil {
		t.Fatal(err)
	}
	deps := FleetDeps{Store: store, Blobs: gcs, Now: func() time.Time { return fixedNow }}
	res := postFleet(t, deps, b, "/blob/upload-url", `{"slug":"alice","path":"notes/x","size":128,"mimeType":"text/plain"}`, 200)
	rawURL, _ := res["url"].(string)
	parsed, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("parse signed URL: %v", err)
	}
	signedHeaders := strings.Split(parsed.Query().Get("X-Goog-SignedHeaders"), ";")
	hasContentLength := false
	for _, h := range signedHeaders {
		if h == "content-length" {
			hasContentLength = true
			break
		}
	}
	if !hasContentLength {
		t.Fatalf("expected X-Goog-SignedHeaders to include content-length, got %q", parsed.Query().Get("X-Goog-SignedHeaders"))
	}
	reqHeaders := asObject(res["requiredHeaders"])
	if reqHeaders["content-length"] != "128" {
		t.Fatalf("expected requiredHeaders[content-length]=128, got %v", reqHeaders)
	}

	neg := int64(-1)
	if _, err := gcs.SignedURL(t.Context(), BlobSignedURLInput{
		Action:        "write",
		GCSPath:       "customers/alice/notes/x",
		ContentLength: &neg,
	}, fixedNow.Add(5*time.Minute)); err == nil {
		t.Fatal("expected GCSBlobStore.SignedURL to reject negative ContentLength")
	}
}

func TestManifestWriteURLSignsContentLengthForGCSAndS3(t *testing.T) {
	store, b := snapshotFixture()
	store.slugs = map[string]*platformstate.PlatformUserRecord{"alice": store.users["u1"]}
	fixedNow := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

	gcs, err := NewGCSBlobStore(GCSClientOptions{
		Bucket:         "octogee-blobs",
		ServiceAccount: "signer@example.iam.gserviceaccount.com",
		SignBlob:       func(context.Context, string) ([]byte, error) { return []byte("sig"), nil },
		Now:            func() time.Time { return fixedNow },
	})
	if err != nil {
		t.Fatal(err)
	}
	gcsDeps := FleetDeps{Store: store, Blobs: gcs, Now: func() time.Time { return fixedNow }}
	gcsRes := postFleet(t, gcsDeps, b, "/blob/manifest/write-url", `{"slug":"alice","ifGenerationMatch":"0","size":256}`, 200)
	gcsURL, err := url.Parse(stringField(gcsRes, "url"))
	if err != nil {
		t.Fatalf("parse GCS signed URL: %v", err)
	}
	if !strings.Contains(";"+gcsURL.Query().Get("X-Goog-SignedHeaders")+";", ";content-length;") {
		t.Fatalf("expected GCS X-Goog-SignedHeaders to include content-length, got %q", gcsURL.Query().Get("X-Goog-SignedHeaders"))
	}
	if got := asObject(gcsRes["requiredHeaders"])["content-length"]; got != "256" {
		t.Fatalf("expected GCS requiredHeaders[content-length]=256, got %v", gcsRes["requiredHeaders"])
	}

	s3Store, err := NewS3BlobStore(S3BlobStoreOptions{
		Endpoint:        "https://s3.example.test",
		Bucket:          "octogee-projects",
		WorkspaceBucket: "octogee-workspaces",
		Region:          "us-east-1",
		AccessKeyID:     "akid",
		SecretAccessKey: "secret",
		Now:             func() time.Time { return fixedNow },
	})
	if err != nil {
		t.Fatal(err)
	}
	s3Deps := FleetDeps{Store: store, Blobs: s3Store, Now: func() time.Time { return fixedNow }}
	s3Res := postFleet(t, s3Deps, b, "/blob/manifest/write-url", `{"slug":"alice","ifGenerationMatch":"0","size":256}`, 200)
	s3URL, err := url.Parse(stringField(s3Res, "url"))
	if err != nil {
		t.Fatalf("parse S3 signed URL: %v", err)
	}
	if !strings.Contains(";"+s3URL.Query().Get("X-Amz-SignedHeaders")+";", ";content-length;") {
		t.Fatalf("expected S3 X-Amz-SignedHeaders to include content-length, got %q", s3URL.Query().Get("X-Amz-SignedHeaders"))
	}
	if got := asObject(s3Res["requiredHeaders"])["content-length"]; got != "256" {
		t.Fatalf("expected S3 requiredHeaders[content-length]=256, got %v", s3Res["requiredHeaders"])
	}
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
