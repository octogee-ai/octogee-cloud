package internalroutes

import (
	"context"
	"encoding/base64"
	"errors"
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

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRepositoryImportRecordsBinariesInTheWorkspaceManifest(t *testing.T) {
	blobs := &uploadFixture{objects: map[string][]byte{}, revisions: map[string]int{}}
	store := &importRepoStore{}
	logo := []byte{0x00, 0x01, 0x02, 0xff, 0xfe}
	handler := projects.NewGithubWorkspaceRoutesHandler(projects.ProjectsDeps{
		Store:             store,
		Github:            importRepoGithub(map[string][]byte{"README.md": []byte("hello"), "assets/logo.bin": logo}),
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
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"fileCount":2`) {
		t.Fatalf("import = %d %s", rec.Code, rec.Body.String())
	}

	const binaryPath = "builds/demo/src/assets/logo.bin"
	if got := string(blobs.objects["customers/alice/"+binaryPath]); got != string(logo) {
		t.Fatalf("imported binary bytes = %q", got)
	}
	manifest, _, err := (&workspaceTarget{prefix: "customers/alice", blobs: blobs}).readBlobManifest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	entry, ok := manifest[binaryPath]
	if !ok {
		t.Fatalf("workspace manifest has no entry for the imported binary: %v", manifest)
	}
	if entry["type"] != "blob" || entry["gcsPath"] != "customers/alice/"+binaryPath || entry["size"] != float64(len(logo)) {
		t.Fatalf("manifest entry = %v", entry)
	}
	if _, ok := manifest["builds/demo/src/README.md"]; ok {
		t.Fatalf("text files belong to git, not the blob manifest: %v", manifest)
	}
	if len(store.textWrites) != 1 || store.textWrites[0] != "builds/demo/src/README.md" {
		t.Fatalf("text writes = %v", store.textWrites)
	}
}
