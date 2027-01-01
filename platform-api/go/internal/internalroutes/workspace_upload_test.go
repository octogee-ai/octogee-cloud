package internalroutes

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
)

type uploadFixture struct {
	fleetbroker.BlobStore
	objects   map[string][]byte
	revisions map[string]int
	retry     bool
}

func (f *uploadFixture) Download(_ context.Context, key string) (*fleetbroker.BlobObject, error) {
	if _, ok := f.objects[key]; !ok {
		return nil, nil
	}
	return &fleetbroker.BlobObject{Bytes: f.objects[key], Revision: strconv.Itoa(f.revisions[key])}, nil
}
func (f *uploadFixture) Metadata(_ context.Context, key string) (*fleetbroker.BlobMetadata, error) {
	if _, ok := f.objects[key]; !ok {
		return nil, fleetbroker.ErrBlobNotFound
	}
	return &fleetbroker.BlobMetadata{Size: strconv.Itoa(len(f.objects[key])), Generation: strconv.Itoa(f.revisions[key])}, nil
}
func (f *uploadFixture) Delete(_ context.Context, key, revision string) error {
	if revision != "" && revision != strconv.Itoa(f.revisions[key]) {
		return fleetbroker.ErrBlobPreconditionFailed
	}
	delete(f.objects, key)
	delete(f.revisions, key)
	return nil
}
func (f *uploadFixture) Save(_ context.Context, key string, data []byte, contentType, revision string) error {
	if revision != "" && revision != strconv.Itoa(f.revisions[key]) {
		return fleetbroker.ErrBlobPreconditionFailed
	}
	if strings.HasSuffix(key, manifestPath) && f.retry {
		f.retry = false
		f.objects[key] = []byte("{}")
		f.revisions[key]++
		return fleetbroker.ErrBlobPreconditionFailed
	}
	f.objects[key] = data
	f.revisions[key]++
	return nil
}
func (f *uploadFixture) SignedURL(_ context.Context, in fleetbroker.BlobSignedURLInput, _ time.Time) (*fleetbroker.BlobSignedURL, error) {
	return &fleetbroker.BlobSignedURL{URL: "https://assets.example/" + in.GCSPath}, nil
}
func TestWorkspaceUpload(t *testing.T) {
	var gitManifest string
	_, d := projectFixture(t, func(r *http.Request) (*http.Response, error) {
		p := strings.TrimPrefix(r.URL.Path, "/api/v1/repos/team/custom/contents/")
		switch r.Method + " " + p {
		case "GET .files/manifest.json":
			if gitManifest == "" {
				return projectResponse(404, ""), nil
			}
			return projectResponse(200, `{"sha":"abcd","encoding":"base64","content":"`+gitManifest+`"}`), nil
		case "POST .files/manifest.json", "PUT .files/manifest.json":
			var body fileObject
			if json.NewDecoder(r.Body).Decode(&body) != nil || gitManifest != "" && body["sha"] != "abcd" {
				t.Error("expected existing revision")
			}
			gitManifest = bodyString(body, "content")
			return projectResponse(200, `{"content":{"sha":"bdf"}}`), nil
		default:
			t.Error(r.Method, p)
			return projectResponse(404, ""), nil
		}
	})
	blobs := &uploadFixture{objects: map[string][]byte{}, revisions: map[string]int{}, retry: true}
	h := NewPublicWorkspaceHandler(d, blobs)
	upload := func(name string, project bool, data []byte, code int) {
		t.Helper()
		var body bytes.Buffer
		m := multipart.NewWriter(&body)
		if project {
			m.WriteField("slug", "team")
			m.WriteField("project", "app")
		} else {
			m.WriteField("slug", "alice")
		}
		m.WriteField("path", name)
		part, err := m.CreateFormFile("file", name)
		if err != nil {
			t.Fatal(err)
		}
		part.Write(data)
		m.Close()
		req := httptest.NewRequest("POST", "/upload-blob", &body)
		req = req.WithContext(middleware.WithAuthUser(req.Context(), middleware.AuthUser{UID: "u1"}))
		req.Header.Set("Content-Type", m.FormDataContentType())
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != code || code == 200 && !strings.Contains(rec.Body.String(), "manifestUpdated") {
			t.Fatal(rec.Code, rec.Body.String())
		}
	}
	upload("projects/other/report.pdf", false, []byte("x"), 400)
	upload("report.pdf", false, []byte("x"), 200)
	if blobs.retry || blobs.revisions["customers/alice/"+manifestPath] != 2 {
		t.Error("manifest CAS retry skipped")
	}
	fileCall(t, h, "u1", "GET", "/file?slug=alice&path=report.pdf", "", 200, "assets.example/customers/alice/report.pdf")
	fileCall(t, h, "u1", "POST", "/delete-blob?slug=alice", `{"path":"report.pdf"}`, 200, "deleted")
	upload("report.pdf", true, []byte("asset"), 200)
	fileCall(t, h, "u1", "GET", "/file?slug=team&project=app&path=report.pdf", "", 200, "/.objects/")
	fileCall(t, h, "u1", "POST", "/delete-blob?slug=team&project=app", `{"path":"report.pdf"}`, 200, "deleted")
	raw, _ := base64.StdEncoding.DecodeString(gitManifest)
	if strings.TrimSpace(string(raw)) != "{}" {
		t.Error("project manifest entry persisted")
	}
	for _, tc := range []struct {
		name string
		code int
		want string
	}{{"../other.pdf", 400, "Invalid archive"}, {"dir/other.pdf", 200, "docs/dir/other.pdf"}} {
		var data bytes.Buffer
		archive := zip.NewWriter(&data)
		f, err := archive.Create(tc.name)
		if err != nil {
			t.Fatal(err)
		}
		io.WriteString(f, "pdf")
		archive.Close()
		upload("docs.zip", false, data.Bytes(), 200)
		fileCall(t, h, "u1", "POST", "/extract-zip?slug=alice", `{"zipPath":"docs.zip"}`, tc.code, tc.want)
	}
	if blobs.objects["customers/alice/docs.zip"] != nil || string(blobs.objects["customers/alice/docs/dir/other.pdf"]) != "pdf" {
		t.Fatal("archive finalization mismatch")
	}
}

// Every scope takes the same path and differs in its limit and answer, so one scope shows both sides of the limit.
func TestMultipartWorkspaceRefusesFilePartsAtTheLimit(t *testing.T) {
	for _, tc := range []struct {
		name    string
		scope   uploadScope
		limit   int
		offsets []int
		body    string
	}{
		{"public asset", publicAssetUpload, 100 << 20, []int{0}, `{"error":"Upload too large"}`},
		{"gateway asset", gatewayAssetUpload, 100 << 20, []int{0}, `{"error":"invalid_workspace_blob"}`},
		{"issue attachment", issueAttachmentUpload, maxAttachmentBytes, []int{-1, 0, 1}, `{"error":"Attachment too large","maxBytes":26214400}`},
	} {
		for _, offset := range tc.offsets {
			var body bytes.Buffer
			form := multipart.NewWriter(&body)
			form.WriteField("slug", "alice")
			form.WriteField("path", "files/blob.bin")
			file, err := form.CreateFormFile("file", "blob.bin")
			if err != nil {
				t.Fatal(err)
			}
			file.Write(make([]byte, tc.limit+offset))
			form.Close()
			r := httptest.NewRequest("POST", "/upload-blob", &body)
			r.Header.Set("Content-Type", form.FormDataContentType())
			w := httptest.NewRecorder()
			parsed, ok := multipartWorkspace(w, r, tc.scope)
			if offset < 0 {
				if !ok || len(parsed["upload"].(workspaceUpload).data) != tc.limit-1 {
					t.Fatalf("%s %d bytes: status = %d body = %s, want accepted", tc.name, tc.limit+offset, w.Code, w.Body)
				}
				continue
			}
			if ok || w.Code != http.StatusRequestEntityTooLarge || strings.TrimSpace(w.Body.String()) != tc.body {
				t.Fatalf("%s %d bytes: accepted = %v status = %d body = %s, want 413 %s", tc.name, tc.limit+offset, ok, w.Code, w.Body, tc.body)
			}
		}
	}
}
