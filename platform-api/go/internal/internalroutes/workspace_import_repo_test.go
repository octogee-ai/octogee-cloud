package internalroutes

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/projects"
)

type importRepoStore struct {
	projects.ProjectsStore
	textWrites []string
}

func (s *importRepoStore) GetUser(context.Context, string) (*platformstate.PlatformUserRecord, error) {
	slug := "alice"
	return &platformstate.PlatformUserRecord{UID: "u1", Slug: &slug}, nil
}

func (s *importRepoStore) WriteGiteaFile(_ context.Context, _, _, relPath, _, _ string) error {
	s.textWrites = append(s.textWrites, relPath)
	return nil
}

func importRepoGithub(files map[string][]byte) *projects.GithubClient {
	shas := map[string]string{}
	var tree []string
	i := 0
	for name := range files {
		sha := strings.Repeat(string(rune('a'+i)), 40)
		shas[sha] = name
		tree = append(tree, `{"path":"`+name+`","type":"blob","sha":"`+sha+`","size":`+strconv.Itoa(len(files[name]))+`}`)
		i++
	}
	return projects.NewGithubClient(&http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		body := `{}`
		status := http.StatusNotFound
		if r.URL.Path == "/repos/octo/demo/git/trees/HEAD" {
			status, body = http.StatusOK, `{"tree":[`+strings.Join(tree, ",")+`]}`
		} else if name, ok := shas[strings.TrimPrefix(r.URL.Path, "/repos/octo/demo/git/blobs/")]; ok {
			status, body = http.StatusOK, `{"content":"`+base64.StdEncoding.EncodeToString(files[name])+`"}`
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})})
}

type countingBlobs struct {
	*uploadFixture
	saves []string
}

func (c *countingBlobs) Save(ctx context.Context, key string, data []byte, contentType, revision string) error {
	c.saves = append(c.saves, key)
	return c.uploadFixture.Save(ctx, key, data, contentType, revision)
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRepositoryImportRecordsBinariesInTheWorkspaceManifest(t *testing.T) {
	fixture := &uploadFixture{objects: map[string][]byte{}, revisions: map[string]int{}}
	blobs := &countingBlobs{uploadFixture: fixture}
	store := &importRepoStore{}
	logo := []byte{0x00, 0x01, 0x02, 0xff, 0xfe}
	var photo bytes.Buffer
	if err := png.Encode(&photo, image.NewRGBA(image.Rect(0, 0, 400, 300))); err != nil {
		t.Fatal(err)
	}
	handler := projects.NewGithubWorkspaceRoutesHandler(projects.ProjectsDeps{
		Store: store,
		Github: importRepoGithub(map[string][]byte{
			"README.md":            []byte("hello"),
			"assets/logo.bin":      logo,
			"assets/img/photo.png": photo.Bytes(),
			".github/banner.bin":   logo,
		}),
		SaveWorkspaceBlob: NewWorkspaceBlobWriter(blobs),
		VerifyToken: func(_ context.Context, tok string) (middleware.AuthUser, error) {
			if tok != "tok" {
				return middleware.AuthUser{}, errors.New("unauthorized")
			}
			return middleware.AuthUser{UID: "u1", WorkspaceSlug: "alice"}, nil
		},
	})

	req := httptest.NewRequest(http.MethodPost, "/import-repo", strings.NewReader(`{"repoUrl":"https://github.com/octo/demo"}`))
	req.Header.Set("Authorization", "Bearer tok")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	var out struct {
		FileCount int                 `json:"fileCount"`
		Skipped   []map[string]string `json:"skipped"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &out) != nil || out.FileCount != 3 {
		t.Fatalf("import = %d %s", rec.Code, rec.Body.String())
	}
	if len(out.Skipped) != 1 || out.Skipped[0]["path"] != ".github/banner.bin" || out.Skipped[0]["reason"] != "save_failed" {
		t.Fatalf("a binary the workspace cannot list is reported as skipped: %v", out.Skipped)
	}

	manifest, _, err := (&workspaceTarget{prefix: "customers/alice", blobs: fixture}).readBlobManifest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{
		"builds/demo/src/assets/logo.bin":      logo,
		"builds/demo/src/assets/img/photo.png": photo.Bytes(),
	} {
		if !bytes.Equal(fixture.objects["customers/alice/"+name], data) {
			t.Fatalf("imported bytes for %s differ", name)
		}
		entry, ok := manifest[name]
		if !ok {
			t.Fatalf("workspace manifest has no entry for imported binary %s: %v", name, manifest)
		}
		if entry["type"] != "blob" || entry["gcsPath"] != "customers/alice/"+name || entry["size"] != float64(len(data)) {
			t.Fatalf("manifest entry for %s = %v", name, entry)
		}
		if _, thumb := entry["hasThumbnail"]; thumb {
			t.Fatalf("import records no thumbnail: %v", entry)
		}
	}
	if manifest["builds/demo/src/assets/img/photo.png"]["mimeType"] != "image/png" {
		t.Fatalf("content type follows the extension: %v", manifest)
	}
	if len(manifest) != 2 {
		t.Fatalf("only imported binaries enter the blob manifest: %v", manifest)
	}
	if len(blobs.saves) != 4 {
		t.Fatalf("each imported binary costs one blob write and one manifest write: %v", blobs.saves)
	}
	if len(store.textWrites) != 1 || store.textWrites[0] != "builds/demo/src/README.md" {
		t.Fatalf("text writes = %v", store.textWrites)
	}
}

func TestRepositoryImportWithoutABlobWriterReportsBinariesAsSkipped(t *testing.T) {
	store := &importRepoStore{}
	handler := projects.NewGithubWorkspaceRoutesHandler(projects.ProjectsDeps{
		Store:  store,
		Github: importRepoGithub(map[string][]byte{"README.md": []byte("hello"), "assets/logo.bin": {0x00, 0xff}}),
		VerifyToken: func(context.Context, string) (middleware.AuthUser, error) {
			return middleware.AuthUser{UID: "u1", WorkspaceSlug: "alice"}, nil
		},
	})
	req := httptest.NewRequest(http.MethodPost, "/import-repo", strings.NewReader(`{"repoUrl":"https://github.com/octo/demo"}`))
	req.Header.Set("Authorization", "Bearer tok")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	var out struct {
		FileCount int                 `json:"fileCount"`
		Skipped   []map[string]string `json:"skipped"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &out) != nil || out.FileCount != 1 {
		t.Fatalf("import = %d %s", rec.Code, rec.Body.String())
	}
	if len(out.Skipped) != 1 || out.Skipped[0]["path"] != "assets/logo.bin" || out.Skipped[0]["reason"] != "save_failed" {
		t.Fatalf("skipped = %v", out.Skipped)
	}
}
