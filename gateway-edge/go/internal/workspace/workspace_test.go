package workspace

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/auth"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/vmroutes"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func jsonResp(status int, body any) *http.Response {
	raw, _ := json.Marshal(body)
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(bytes.NewReader(raw)),
	}
}

func initTestRepo(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"init", "-b", "main"},
		{"config", "user.name", "Tester"},
		{"config", "user.email", "tester@octogee.com"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, string(out))
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"add", "README.md"},
		{"commit", "-m", "initial"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, string(out))
		}
	}
}

func TestWorkspaceGitRoutesAndBinaryDiversion(t *testing.T) {
	root := t.TempDir()
	userDir := filepath.Join(root, "alice")
	initTestRepo(t, userDir)
	if err := os.WriteFile(filepath.Join(userDir, "notes.txt"), []byte("updated\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	h := NewWorkspaceGitHandler(GitHandlerDeps{
		LocalGatewayID: func() string { return "gw-1" },
		UsersRoot:      func() string { return root },
		Authorize: func(_ context.Context, req GitAuthRequest) (GitAuthOutcome, error) {
			return GitAuthOutcome{
				Kind: "authorized",
				Authorization: &GitAuthorization{
					GatewayID:    req.GatewayID,
					UID:          "u-1",
					Slug:         req.Slug,
					ProjectSlug:  req.ProjectSlug,
					CommitAuthor: CommitAuthor{Name: "Alice", Email: "alice@octogee.com"},
					Repository:   CheckoutRepository{Kind: "workspace"},
				},
			}, nil
		},
	}, func(*http.Request) string { return "gw-1" })

	req := httptest.NewRequest(http.MethodGet, "/git/status?slug=alice", nil)
	req.Header.Set("Authorization", "Bearer tok")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status got %d: %s", rec.Code, rec.Body.String())
	}
	var stBody struct {
		Entries []StatusEntry `json:"entries"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &stBody); err != nil || len(stBody.Entries) != 1 || stBody.Entries[0].Path != "notes.txt" {
		t.Fatalf("unexpected status entries: %+v", stBody)
	}

	commitReq := httptest.NewRequest(http.MethodPost, "/git/commit", strings.NewReader(`{"slug":"alice","message":"save notes"}`))
	commitReq.Header.Set("Authorization", "Bearer tok")
	commitRec := httptest.NewRecorder()
	h.ServeHTTP(commitRec, commitReq)
	if commitRec.Code != http.StatusOK {
		t.Fatalf("commit got %d: %s", commitRec.Code, commitRec.Body.String())
	}
	var cBody CommitResult
	if err := json.Unmarshal(commitRec.Body.Bytes(), &cBody); err != nil || cBody.Empty || len(cBody.SHA) != 40 {
		t.Fatalf("unexpected commit result: %+v", cBody)
	}

	logReq := httptest.NewRequest(http.MethodGet, "/git/log?slug=alice&limit=5", nil)
	logReq.Header.Set("Authorization", "Bearer tok")
	logRec := httptest.NewRecorder()
	h.ServeHTTP(logRec, logReq)
	if logRec.Code != http.StatusOK {
		t.Fatalf("log got %d", logRec.Code)
	}
	var logBody struct {
		Entries []LogEntry `json:"entries"`
	}
	if err := json.Unmarshal(logRec.Body.Bytes(), &logBody); err != nil || len(logBody.Entries) != 2 || logBody.Entries[0].Subject != "save notes" {
		t.Fatalf("unexpected log entries: %+v", logBody)
	}

	projDir := filepath.Join(root, "alice", "projects", "demo")
	initTestRepo(t, projDir)
	binPayload := []byte{0x89, 'P', 'N', 'G', 0x00, 0x01, 0x02, 0x03}
	if err := os.WriteFile(filepath.Join(projDir, "logo.png"), binPayload, 0o644); err != nil {
		t.Fatal(err)
	}

	tokDir := t.TempDir()
	sidecarTok := filepath.Join(tokDir, "sidecar")
	credTok := filepath.Join(tokDir, "cred")
	apiTok := filepath.Join(tokDir, "api")
	_ = os.WriteFile(sidecarTok, []byte("sidecar-tok"), 0o600)
	_ = os.WriteFile(credTok, []byte("cred-tok"), 0o600)
	_ = os.WriteFile(apiTok, []byte("api-tok"), 0o600)

	sum256 := sha256.Sum256(binPayload)
	shaHex := hex.EncodeToString(sum256[:])
	sumMD5 := md5.Sum(binPayload)
	md5B64 := base64.StdEncoding.EncodeToString(sumMD5[:])
	gcsPath := "customers/alice/projects/demo/.objects/" + shaHex

	uploadedToGCS := false
	mockHTTP := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/internal/fleet/blob/project/upload-url":
			return jsonResp(200, SignedBlobURL{
				URL:     "https://storage.googleapis.com/upload/test-object",
				Method:  http.MethodPut,
				GCSPath: gcsPath,
				RequiredHeaders: map[string]string{
					"x-goog-if-generation-match": "0",
					"content-md5":                md5B64,
					"content-length":             "8",
				},
			}), nil
		case r.Method == http.MethodPut && r.URL.Host == "storage.googleapis.com":
			uploadedToGCS = true
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(""))}, nil
		case r.Method == http.MethodPost && r.URL.Path == "/internal/fleet/blob/materialization/read-url":
			return jsonResp(200, BlobMaterialization{
				Download: SignedBlobURL{
					URL:     "https://storage.googleapis.com/download/test-object",
					Method:  http.MethodGet,
					GCSPath: gcsPath,
				},
				Generation: "12345",
				Size:       8,
				MD5Hash:    md5B64,
			}), nil
		default:
			return jsonResp(404, map[string]string{"error": "unexpected"}), nil
		}
	})}
	getenv := func(k string) string {
		switch k {
		case "GATEWAY_ID":
			return "gw-1"
		case "OCTOGEE_SIDECAR_BROKER_TOKEN_PATH":
			return sidecarTok
		case "OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH":
			return credTok
		case "OCTOGEE_API_SA_TOKEN_PATH":
			return apiTok
		default:
			return ""
		}
	}
	blobClient := &HTTPBrokerBlobClient{BaseURL: "http://octogee-api", Client: mockHTTP, Getenv: getenv}
	proj := "demo"
	divRes := DivertWorktreeBinaries(context.Background(), DefaultGitRunner, func(ctx context.Context, target BlobTarget, relPath string, contents []byte, mimeType string, immutable bool) (StoredBlob, error) {
		if immutable {
			return blobClient.UploadProjectBlob(ctx, target, contents, mimeType)
		}
		return blobClient.UploadWorkspaceBlob(ctx, target, relPath, contents, mimeType)
	}, projDir, BlobTarget{Slug: "alice", ProjectSlug: &proj, GCSPrefix: "customers/alice/projects/demo"}, true, nil)
	if len(divRes.Failures) != 0 || len(divRes.Diverted) != 1 || !uploadedToGCS {
		t.Fatalf("diversion failed: %+v uploaded=%v", divRes, uploadedToGCS)
	}
	manifest, ok, err := ReadProjectAssetManifest(projDir, "customers/alice/projects/demo")
	if err != nil || !ok || manifest["logo.png"].SHA256 != shaHex {
		t.Fatalf("manifest mismatch: ok=%v err=%v manifest=%+v", ok, err, manifest)
	}
}

func TestWorkspaceRolesAndAgentProfile(t *testing.T) {
	roleHandler := NewWorkspaceRolesHandler(WorkspaceRolesDeps{
		AuthMW: func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				next.ServeHTTP(w, r.WithContext(auth.WithAuthenticatedUser(r.Context(), "u-1", nil)))
			})
		},
		Getenv: func(k string) string {
			switch k {
			case "GATEWAY_CLASS":
				return "isolated"
			case "OPENCLAW_CONTROL_IDENTITY":
				return "per-user"
			default:
				return ""
			}
		},
		ResolveIdentity: func(_ context.Context, gwID, _ string, targetUID *string) (vmroutes.WorkspaceNativeIdentity, error) {
			return vmroutes.WorkspaceNativeIdentity{UID: "u-1", GatewayID: gwID, WorkspaceSlug: "alice", TargetUID: targetUID}, nil
		},
		OpenClient: func(_ context.Context, uid, _ string) (NativeRoleClient, error) {
			return &fakeRoleClient{uid: uid}, nil
		},
	}, func(*http.Request) string { return "gw-1" })

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer tok")
	rec := httptest.NewRecorder()
	roleHandler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"canManageRoles":true`) {
		t.Fatalf("roles list failed: %d %s", rec.Code, rec.Body.String())
	}

	profHandler := NewWorkspaceAgentProfileHandler(AgentProfileDeps{
		LocalGatewayID: func() string { return "gw-1" },
		AuthorizeOwner: func(_ context.Context, gwID, _ string) (AutomationOwnerOutcome, error) {
			return AutomationOwnerOutcome{Kind: "authorized", Slug: "alice", GatewayID: gwID, CoachChannelID: "abcdefghijklmnopqrstuvwxyz"}, nil
		},
		CallRPC: func(_ context.Context, method string, params map[string]any) (json.RawMessage, error) {
			switch method {
			case "agent.identity.get":
				return json.RawMessage(`{"name":"Octo"}`), nil
			case "agents.files.get":
				return json.RawMessage(`{"file":{"content":"<!-- octogee:onboarding-personality -->\n## Personality and directions from your human\n\n<!-- source-sha256: ` + strings.Repeat("a", 64) + ` -->\n\nCalm and crisp.\n<!-- /octogee:onboarding-personality -->","hash":"h1"}}`), nil
			default:
				return json.RawMessage(`{}`), nil
			}
		},
	}, func(*http.Request) string { return "gw-1" })

	pReq := httptest.NewRequest(http.MethodGet, "/api/g/gw-1/workspace/agent-profile", nil)
	pReq.Header.Set("Authorization", "Bearer tok")
	pRec := httptest.NewRecorder()
	profHandler.ServeHTTP(pRec, pReq)
	if pRec.Code != http.StatusOK || !strings.Contains(pRec.Body.String(), "Calm and crisp.") {
		t.Fatalf("agent profile failed: %d %s", pRec.Code, pRec.Body.String())
	}
}

type fakeRoleClient struct {
	uid string
}

func (f *fakeRoleClient) HasAdminScope() bool { return true }
func (f *fakeRoleClient) Close()              {}
func (f *fakeRoleClient) Call(_ context.Context, method string, _ map[string]any) (json.RawMessage, error) {
	switch method {
	case "config.get":
		return json.RawMessage(`{"config":{"gateway":{"roles":{"default":"member","definitions":{"admin":{},"member":{}}}}}}`), nil
	case "users.whoami":
		return json.RawMessage(`{"profile":{"id":"p1","role":"member"}}`), nil
	case "users.setRole":
		return json.RawMessage(`{"profile":{"id":"p1","role":"admin"}}`), nil
	default:
		return json.RawMessage(`{}`), nil
	}
}
