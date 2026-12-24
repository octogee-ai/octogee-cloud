package internalroutes

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

type gatewayTenantFixture struct {
	middleware.TenantEnforcementStore
	store *brokerWorkspace
}

func (s gatewayTenantFixture) ListUsersByGateway(_ context.Context, id string) ([]platformstate.PlatformUserRecord, error) {
	if id == s.store.owner.Gateway.GatewayID {
		return []platformstate.PlatformUserRecord{s.store.owner}, nil
	}
	return nil, nil
}

func (s gatewayTenantFixture) GetAssignment(ctx context.Context, gw, uid string) (*platformstate.GatewayAssignment, error) {
	return s.store.GetAssignment(ctx, gw, uid)
}

type brokerWorkspace struct {
	fleetbroker.FleetBrokerStore
	owner      platformstate.PlatformUserRecord
	workspace  platformstate.WorkspaceRecord
	assignment platformstate.GatewayAssignment
}

func (s *brokerWorkspace) Transaction(_ context.Context, _ string, fn func(fleetbroker.FleetBrokerStore) error) error {
	return fn(s)
}
func (s *brokerWorkspace) FindUserBySlug(context.Context, string) (*platformstate.PlatformUserRecord, error) {
	return &s.owner, nil
}
func (s *brokerWorkspace) GetWorkspace(context.Context, string) (*platformstate.WorkspaceRecord, error) {
	return &s.workspace, nil
}
func (s *brokerWorkspace) GetAssignment(context.Context, string, string) (*platformstate.GatewayAssignment, error) {
	return &s.assignment, nil
}
func (s *brokerWorkspace) GetAudit(context.Context, string) (map[string]any, error) { return nil, nil }

type materializedAssets struct {
	*uploadFixture
	last fleetbroker.BlobSignedURLInput
}

func (b *materializedAssets) Metadata(ctx context.Context, key string) (*fleetbroker.BlobMetadata, error) {
	meta, err := b.uploadFixture.Metadata(ctx, key)
	if err == nil {
		digest := md5.Sum(b.objects[key])
		meta.MD5Hash = base64.StdEncoding.EncodeToString(digest[:])
	}
	return meta, err
}
func (b *materializedAssets) SignedURL(ctx context.Context, in fleetbroker.BlobSignedURLInput, expires time.Time) (*fleetbroker.BlobSignedURL, error) {
	b.last = in
	out, err := b.uploadFixture.SignedURL(ctx, in, expires)
	out.GCSPath = in.GCSPath
	out.Method = "GET"
	if in.Action == "write" {
		out.Method = "PUT"
	}
	return out, err
}

func TestWorkspaceBlobBroker(t *testing.T) {
	slug := "alice"
	store := &brokerWorkspace{
		owner:      platformstate.PlatformUserRecord{UID: "u1", Slug: &slug, Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: "gw1"}, OpenClaw: platformstate.UserOpenClawState{Status: "complete"}},
		assignment: platformstate.GatewayAssignment{UID: "u1", GatewayID: "gw1", Slug: slug, State: "serving"},
		workspace:  platformstate.WorkspaceRecord{Slug: slug, OwnerUID: "u1"},
	}
	blobs := &materializedAssets{uploadFixture: &uploadFixture{objects: map[string][]byte{}, revisions: map[string]int{}, retry: true}}
	routes := fleetbroker.NewHandler(fleetbroker.FleetDeps{Store: store, Blobs: blobs, WorkspaceBlobUpload: NewWorkspaceBlobUpload(store, blobs)})
	h := server.BodyLimitMiddleware(nil, middleware.NewTenantEnforcementMiddleware(middleware.TenantEnforcementOptions{Store: gatewayTenantFixture{store: store}}, http.StripPrefix("/internal/fleet", routes)))
	bound := middleware.BoundTenant{Kind: "gateway", GatewayID: "gw1", OwnerUID: "u1"}
	call := func(route string, body *bytes.Buffer, contentType string, status int) fileObject {
		t.Helper()
		r := httptest.NewRequest("POST", "/internal/fleet/blob/"+route, body).WithContext(middleware.WithBoundTenant(t.Context(), bound))
		r.Header.Set("Content-Type", contentType)
		if route == "workspace/upload" && server.DefaultMaxBodyBytes(r) < (100<<20)+r.ContentLength {
			t.Fatal("body limit must accommodate the full file plus multipart framing")
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		var out fileObject
		if w.Code != status || json.Unmarshal(w.Body.Bytes(), &out) != nil {
			t.Fatalf("%s got %d %s, want %d", route, w.Code, w.Body, status)
		}
		return out
	}
	const name = "files/cover image.bin"
	const key = "customers/alice/" + name
	content := []byte{0, 128, 255}
	upload := func(path, extra string, status int) fileObject {
		t.Helper()
		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		form.WriteField("slug", slug)
		form.WriteField("path", path)
		if extra != "" {
			form.WriteField(extra, "other")
		}
		file, err := form.CreateFormFile("file", "workspace-blob")
		if err != nil {
			t.Fatal(err)
		}
		file.Write(content)
		form.Close()
		return call("workspace/upload", &body, form.FormDataContentType(), status)
	}
	receipt := upload(name, "", 200)
	if receipt["gcsPath"] != key || receipt["size"] != float64(len(content)) || !bytes.Equal(blobs.objects[key], content) {
		t.Fatal(receipt)
	}
	manifest, err := parseWorkspaceManifest("customers/alice", blobs.objects["customers/alice/"+manifestPath])
	if err != nil || manifest[name]["gcsPath"] != key || manifest[name]["size"] != receipt["size"] || blobs.retry {
		t.Fatal(manifest, err)
	}
	jsonCall := func(route string, input fileObject, status int) fileObject {
		t.Helper()
		input["slug"] = slug
		data, _ := json.Marshal(input)
		return call(route, bytes.NewBuffer(data), "application/json", status)
	}
	sum := md5.Sum(content)
	checksum := base64.StdEncoding.EncodeToString(sum[:])
	read := func(input fileObject, key string) {
		t.Helper()
		input["size"] = len(content)
		out := jsonCall("materialization/read-url", input, 200)
		if agentObject(out["download"])["gcsPath"] != key || out["generation"] != "1" || out["md5Hash"] != checksum || blobs.last.Generation != "1" || !bytes.Equal(blobs.objects[blobs.last.GCSPath], content) {
			t.Fatal(out, blobs.last)
		}
		input["size"] = len(content) + 1
		jsonCall("materialization/read-url", input, 409)
	}
	read(fileObject{"workspace": true, "path": name}, key)
	digest := sha256.Sum256(content)
	sha := hex.EncodeToString(digest[:])
	projectKey := "customers/alice/projects/app/.objects/" + sha
	project := jsonCall("project/upload-url", fileObject{"projectSlug": "app", "md5Hash": checksum, "sha256": sha, "size": len(content)}, 200)
	if project["gcsPath"] != projectKey || blobs.last.IfGenerationMatch != "0" || blobs.last.ContentMD5 != checksum {
		t.Fatal(project, blobs.last)
	}
	if err := blobs.Save(t.Context(), projectKey, content, blobs.last.ContentType, blobs.last.IfGenerationMatch); err != nil {
		t.Fatal(err)
	}
	read(fileObject{"path": "projects/app/" + name, "sha256": sha}, projectKey)
	store.assignment.State = "quiescing"
	upload("asset.bin", "", 200)
	for _, path := range []string{"projects/app/a", "projects", "../other", ".files/manifest.json", "runtime-state/a", "node_modules/a"} {
		upload(path, "", 400)
	}
	for _, extra := range []string{"project", "path", "unexpected"} {
		upload(name, extra, 400)
	}
	clean := *store
	for _, deny := range []func(){
		func() { store.owner.OpenClaw.Status = "pending" },
		func() { store.owner.AccountLifecycle = &platformstate.AccountLifecycle{Status: "suspended"} },
		func() { store.owner.Fences.RestoreFence = map[string]any{} },
		func() { store.workspace.OwnerUID = "u2" },
		func() { inactive := false; store.workspace.OwnerActive = &inactive },
		func() { store.assignment.GatewayID = "gw2" },
		func() { store.assignment.State = "paused" },
		func() { bound.OwnerUID = "u2" },
	} {
		deny()
		upload(name, "", 403)
		*store = clean
	}
	if blobs.revisions[key] != 1 {
		t.Fatal("rejected upload changed object")
	}
}
