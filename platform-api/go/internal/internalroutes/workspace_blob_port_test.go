package internalroutes

import (
	"bytes"
	"context"
	"errors"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

type failingSaves struct {
	*uploadFixture
	saves int
}

func (f *failingSaves) Save(context.Context, string, []byte, string, string) error {
	f.saves++
	return errors.New("storage refused")
}

type workspaceBlobField struct{ name, value string }

func workspaceBlobHarness(blobs fleetbroker.BlobStore) (*brokerWorkspace, func(t *testing.T, fields []workspaceBlobField, files [][]byte) *httptest.ResponseRecorder) {
	slug := "alice"
	store := &brokerWorkspace{
		owner:      platformstate.PlatformUserRecord{UID: "u1", Slug: &slug, Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: "gw1"}, OpenClaw: platformstate.UserOpenClawState{Status: "complete"}},
		assignment: platformstate.GatewayAssignment{UID: "u1", GatewayID: "gw1", Slug: slug, State: "serving"},
		workspace:  platformstate.WorkspaceRecord{Slug: slug, OwnerUID: "u1"},
	}
	routes := fleetbroker.NewHandler(fleetbroker.FleetDeps{Store: store, Blobs: blobs, WorkspaceBlobUpload: NewWorkspaceBlobUpload(store, blobs)})
	h := server.BodyLimitMiddleware(nil, middleware.NewTenantEnforcementMiddleware(middleware.TenantEnforcementOptions{Store: gatewayTenantFixture{store: store}}, http.StripPrefix("/internal/fleet", routes)))
	return store, func(t *testing.T, fields []workspaceBlobField, files [][]byte) *httptest.ResponseRecorder {
		t.Helper()
		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		for _, f := range fields {
			form.WriteField(f.name, f.value)
		}
		for i, content := range files {
			part, err := form.CreateFormFile([]string{"file", "file2"}[i], "blob")
			if err != nil {
				t.Fatal(err)
			}
			part.Write(content)
		}
		form.Close()
		r := httptest.NewRequest("POST", "/internal/fleet/blob/workspace/upload", &body)
		r = r.WithContext(middleware.WithBoundTenant(r.Context(), middleware.BoundTenant{Kind: "gateway", GatewayID: "gw1", OwnerUID: "u1"}))
		r.Header.Set("Content-Type", form.FormDataContentType())
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
}

func newUploadBlobs() *uploadFixture {
	return &uploadFixture{objects: map[string][]byte{}, revisions: map[string]int{}}
}

func TestGatewayWorkspaceBlobRefusesEveryIdentityOverrideBeforeStorage(t *testing.T) {
	content := []byte{0, 1, 2, 3, 4, 5, 6, 7}
	base := []workspaceBlobField{{"slug", "alice"}, {"path", "notes/file.bin"}}
	for _, tc := range []struct {
		name   string
		fields []workspaceBlobField
		files  int
	}{
		{"a storage prefix override", append(base, workspaceBlobField{"gcsPrefix", "foreign"}), 1},
		{"a storage limit override", append(base, workspaceBlobField{"maxStorageBytes", "foreign"}), 1},
		{"an owner override", append(base, workspaceBlobField{"ownerUid", "foreign"}), 1},
		{"a gateway override", append(base, workspaceBlobField{"gatewayId", "foreign"}), 1},
		{"a second slug", append(base, workspaceBlobField{"slug", "foreign"}), 1},
		{"a second file", base, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			blobs := newUploadBlobs()
			_, upload := workspaceBlobHarness(blobs)
			files := [][]byte{content, content}[:tc.files]
			if w := upload(t, tc.fields, files); w.Code != 400 || len(blobs.objects) != 0 {
				t.Fatalf("got %d %s, stored %v", w.Code, w.Body, blobs.objects)
			}
		})
	}
}

func TestGatewayWorkspaceBlobRefusesReservedPathsBeforeStorage(t *testing.T) {
	for _, path := range []string{
		".git/config",
		"notes/.private.bin",
		"runtime-state/allocations/shared-alice-g1/checkpoint.tar.gz",
		"notes/runtime-state/checkpoint.bin",
		"notes/__proto__/file.bin",
		"notes/constructor/file.bin",
		"notes/prototype/file.bin",
	} {
		t.Run(path, func(t *testing.T) {
			blobs := newUploadBlobs()
			_, upload := workspaceBlobHarness(blobs)
			if w := upload(t, []workspaceBlobField{{"slug", "alice"}, {"path", path}}, [][]byte{{1}}); w.Code != 400 || len(blobs.objects) != 0 {
				t.Fatalf("got %d %s, stored %v", w.Code, w.Body, blobs.objects)
			}
		})
	}
}

func TestGatewayWorkspaceBlobRefusesAForeignOrMalformedCustodyBeforeStorage(t *testing.T) {
	for _, tc := range []struct {
		name   string
		slug   string
		change func(*brokerWorkspace)
		status int
	}{
		{"a foreign parsed slug", "foreign", func(*brokerWorkspace) {}, 403},
		{"an assignment still preparing", "alice", func(s *brokerWorkspace) { s.assignment.State = "preparing" }, 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			blobs := newUploadBlobs()
			store, upload := workspaceBlobHarness(blobs)
			tc.change(store)
			if w := upload(t, []workspaceBlobField{{"slug", tc.slug}, {"path", "notes/file.bin"}}, [][]byte{{1}}); w.Code != tc.status || len(blobs.objects) != 0 {
				t.Fatalf("got %d %s, stored %v", w.Code, w.Body, blobs.objects)
			}
		})
	}
}

func TestGatewayWorkspaceBlobReportsAStorageFailureWithoutAReceipt(t *testing.T) {
	blobs := &failingSaves{uploadFixture: newUploadBlobs()}
	_, upload := workspaceBlobHarness(blobs)
	w := upload(t, []workspaceBlobField{{"slug", "alice"}, {"path", "notes/file.bin"}}, [][]byte{{1, 2, 3}})
	if w.Code != 503 || !bytes.Contains(w.Body.Bytes(), []byte(`"workspace_blob_save_failed"`)) || bytes.Contains(w.Body.Bytes(), []byte("gcsPath")) || blobs.saves != 1 {
		t.Fatalf("got %d %s after %d saves", w.Code, w.Body, blobs.saves)
	}
}

func TestGatewayWorkspaceBlobKeepsTheUploadSizeCutoff(t *testing.T) {
	const limit = 100 << 20
	for _, tc := range []struct {
		size   int
		status int
	}{{limit - 1, 200}, {limit + 1, 413}} {
		blobs := newUploadBlobs()
		_, upload := workspaceBlobHarness(blobs)
		w := upload(t, []workspaceBlobField{{"slug", "alice"}, {"path", "notes/file.bin"}}, [][]byte{make([]byte, tc.size)})
		stored := len(blobs.objects["customers/alice/notes/file.bin"])
		if w.Code != tc.status || tc.status == 200 && stored != tc.size || tc.status != 200 && stored != 0 {
			t.Fatalf("size %d: got %d %s, stored %d bytes", tc.size, w.Code, w.Body, stored)
		}
	}
}
