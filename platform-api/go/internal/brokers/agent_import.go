package brokers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/publicroutes"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

var (
	importIDRe    = regexp.MustCompile(`^[A-Za-z0-9_-]{1,160}$`)
	exportIDRe    = regexp.MustCompile(`^export-[a-z0-9-]{1,80}$`)
	githubOwnerRe = regexp.MustCompile(`^[A-Za-z0-9-]{1,39}$`)
	githubRepoRe  = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)
)

// Same grammar as workspace manifests used by the edge and restore supervisor.
func importManifestPath(name string) bool {
	if name == "" || len(name) > 1024 || strings.ContainsAny(name, "\\\x00") {
		return false
	}
	for _, part := range strings.Split(name, "/") {
		if strings.HasPrefix(part, ".") {
			return false
		}
		switch part {
		case "", "runtime-state", "__proto__", "constructor", "prototype":
			return false
		}
	}
	return true
}

type AgentImportStore interface {
	GetUser(ctx context.Context, uid string) (*platformstate.PlatformUserRecord, error)
	GetWorkspace(ctx context.Context, slug string) (*platformstate.WorkspaceRecord, error)
	GetAgentImport(ctx context.Context, uid, importID string) (*platformstate.AgentImportRecord, error)
	PutAgentImport(ctx context.Context, rec platformstate.AgentImportRecord) error
	GetAgentImportPointer(ctx context.Context, uid, pointer string) (*platformstate.AgentImportPointer, error)
	PutAgentImportPointer(ctx context.Context, uid, pointer string, val platformstate.AgentImportPointer) error
}

type AgentImportOwnerContext struct {
	UID       string
	Slug      string
	GatewayID string
	IsAdmin   bool
}

type AgentImportDeps struct {
	DB              *platformstate.Store
	Features        *publicroutes.FeaturePolicy
	ModelAccess     func(context.Context, string) (string, error)
	Store           AgentImportStore
	Blobs           fleetbroker.BlobStore
	ReadGithubToken func(ctx context.Context, uid string) (string, error)
	ListGithubRepos func(ctx context.Context, token string) (any, error)
	ReadGithubSize  func(ctx context.Context, owner, repo, token string) (int64, error)
	ReadIdentity    func(ctx context.Context, uid string) (map[string]any, error)
	SyncIdentity    func(ctx context.Context, uid string, identity map[string]any) error
	ReplaceIdentity func(ctx context.Context, uid string, identity map[string]any) error
	MaxArchiveBytes int64
	MaxBlobBytes    int64
	Now             func() time.Time
}

func resolveImportOwner(w http.ResponseWriter, r *http.Request, deps AgentImportDeps) (*AgentImportOwnerContext, bool) {
	bound, ok := middleware.BoundTenantFromContext(r.Context())
	if !ok || bound.Kind != "gateway" {
		server.WriteError(w, http.StatusForbidden, "forbidden")
		return nil, false
	}
	authUser, hasUser := middleware.AuthUserFromContext(r.Context())
	if !hasUser || authUser.UID == "" || len(authUser.UID) > 256 || strings.Contains(authUser.UID, "/") {
		server.WriteError(w, http.StatusUnauthorized, "Unauthenticated")
		return nil, false
	}
	if bound.OwnerUID != "" && bound.OwnerUID != authUser.UID {
		server.WriteError(w, http.StatusForbidden, "forbidden")
		return nil, false
	}
	user, err := deps.Store.GetUser(r.Context(), authUser.UID)
	if err != nil || user == nil || user.Slug == nil || !platformstate.ValidUsername(*user.Slug) || user.Gateway == nil || user.Gateway.GatewayID != bound.GatewayID {
		server.WriteError(w, http.StatusNotFound, "not_found")
		return nil, false
	}
	if user.OpenClaw.Status != "complete" {
		server.WriteError(w, http.StatusConflict, "openclaw_not_ready")
		return nil, false
	}
	ws, err := deps.Store.GetWorkspace(r.Context(), *user.Slug)
	if err != nil || ws == nil || ws.OwnerUID != authUser.UID {
		server.WriteError(w, http.StatusForbidden, "forbidden")
		return nil, false
	}
	if strings.HasPrefix(r.URL.Path, "/exports/") {
		if !userAllowsInteractive(user) || ws.OwnerActive != nil && !*ws.OwnerActive {
			server.WriteError(w, 403, "forbidden")
			return nil, false
		}
	}
	isAdmin := user.Role != nil && *user.Role == "admin"
	owner := &AgentImportOwnerContext{
		UID:       authUser.UID,
		Slug:      *user.Slug,
		GatewayID: bound.GatewayID,
		IsAdmin:   isAdmin,
	}
	if strings.HasPrefix(r.URL.Path, "/exports/") && !allowTransferFeature(w, r, deps, owner, true) {
		return nil, false
	}
	return owner, true
}

func NewAgentImportBrokerHandler(deps AgentImportDeps) http.Handler {
	mux := http.NewServeMux()
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	maxArchive := deps.MaxArchiveBytes
	if maxArchive <= 0 {
		maxArchive = 32 * 1024 * 1024
	}
	maxBlob := deps.MaxBlobBytes
	if maxBlob <= 0 {
		maxBlob = 100 * 1024 * 1024
	}

	mux.HandleFunc("POST /authorize", func(w http.ResponseWriter, r *http.Request) {
		owner, ok := resolveImportOwner(w, r, deps)
		if !ok {
			return
		}
		body, err := server.ReadJSONMap(r)
		if err != nil || len(body) != 2 || stringValue(body["gatewayId"]) != owner.GatewayID {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		intent := stringValue(body["intent"])
		switch intent {
		case "source_listing", "preview", "apply":
			if deps.Features != nil && !allowTransferFeature(w, r, deps, owner, false) {
				return
			}
		case "status", "rollback", "abandon":
		// Recovery must stay available when new transfers are disabled.
		default:
			server.WriteError(w, 403, "forbidden")
			return
		}
		preserve := false
		if deps.ModelAccess != nil {
			access, e := deps.ModelAccess(r.Context(), owner.UID)
			if e != nil {
				server.WriteError(w, 503, "model_access_unavailable")
				return
			}
			preserve = access == "house_only"
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"slug":            owner.Slug,
			"gatewayId":       owner.GatewayID,
			"workspacePolicy": map[string]any{"preserveConvergedContextFiles": preserve},
		})
	})

	mux.HandleFunc("GET /github/sources", func(w http.ResponseWriter, r *http.Request) {
		owner, ok := resolveImportOwner(w, r, deps)
		if !ok {
			return
		}
		if deps.ReadGithubToken == nil {
			server.WriteError(w, 503, "github_unavailable")
			return
		}
		tok, err := deps.ReadGithubToken(r.Context(), owner.UID)
		if err != nil || tok == "" {
			server.WriteError(w, http.StatusUnprocessableEntity, "github_not_connected")
			return
		}
		if deps.ListGithubRepos == nil {
			server.WriteError(w, 503, "github_unavailable")
			return
		}
		repos, err := deps.ListGithubRepos(r.Context(), tok)
		if err != nil {
			server.WriteError(w, http.StatusBadGateway, "github_list_failed")
			return
		}
		server.WriteJSON(w, http.StatusOK, repos)
	})

	mux.HandleFunc("GET /github/token", func(w http.ResponseWriter, r *http.Request) {
		owner, ok := resolveImportOwner(w, r, deps)
		if !ok {
			return
		}
		if deps.ReadGithubToken == nil {
			server.WriteError(w, 503, "github_unavailable")
			return
		}
		tok, err := deps.ReadGithubToken(r.Context(), owner.UID)
		if err != nil || tok == "" {
			server.WriteError(w, http.StatusUnprocessableEntity, "github_not_connected")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{"token": tok})
	})

	mux.HandleFunc("GET /github/repos/{owner}/{repo}/size", func(w http.ResponseWriter, r *http.Request) {
		owner, ok := resolveImportOwner(w, r, deps)
		if !ok {
			return
		}
		ghOwner := r.PathValue("owner")
		ghRepo := r.PathValue("repo")
		if !githubOwnerRe.MatchString(ghOwner) || !githubRepoRe.MatchString(ghRepo) {
			server.WriteError(w, http.StatusBadRequest, "invalid_github_source")
			return
		}
		if deps.ReadGithubToken == nil {
			server.WriteError(w, 503, "github_unavailable")
			return
		}
		tok, err := deps.ReadGithubToken(r.Context(), owner.UID)
		if err != nil || tok == "" {
			server.WriteError(w, http.StatusUnprocessableEntity, "github_not_connected")
			return
		}
		if deps.ReadGithubSize == nil {
			server.WriteError(w, 503, "github_unavailable")
			return
		}
		sz, err := deps.ReadGithubSize(r.Context(), ghOwner, ghRepo, tok)
		if err != nil {
			server.WriteError(w, http.StatusBadGateway, "github_size_failed")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{"sizeKiB": sz})
	})

	deps.Now = nowFn
	mountImportRecords(mux, deps)
	mountExports(mux, deps)

	mux.HandleFunc("PUT /plans/{importId}", func(w http.ResponseWriter, r *http.Request) {
		owner, ok := resolveImportOwner(w, r, deps)
		if !ok {
			return
		}
		id := r.PathValue("importId")
		if !validImportID(id) {
			server.WriteError(w, 404, "not_found")
			return
		}
		body, err := server.ReadJSONMap(r)
		if err != nil || !importOwned(body, owner) || stringValue(body["approvalHash"]) == "" || deps.Blobs == nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_import_plan")
			return
		}
		raw, _ := json.Marshal(body)
		if err := deps.Blobs.Save(r.Context(), "agent-imports/"+owner.UID+"/"+id+"/plan.json", raw, "application/json", ""); err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "plan_save_failed")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("GET /plans/{importId}", func(w http.ResponseWriter, r *http.Request) {
		owner, ok := resolveImportOwner(w, r, deps)
		if !ok {
			return
		}
		id := r.PathValue("importId")
		if !validImportID(id) {
			server.WriteError(w, 404, "not_found")
			return
		}
		if deps.Blobs == nil {
			server.WriteError(w, http.StatusServiceUnavailable, "blob_store_unavailable")
			return
		}
		obj, err := deps.Blobs.Download(r.Context(), "agent-imports/"+owner.UID+"/"+id+"/plan.json")
		if err != nil || obj == nil {
			server.WriteError(w, http.StatusNotFound, "not_found")
			return
		}
		var plan map[string]any
		if json.Unmarshal(obj.Bytes, &plan) != nil || !importOwned(plan, owner) || stringValue(plan["approvalHash"]) == "" {
			server.WriteError(w, 404, "not_found")
			return
		}
		server.WriteJSON(w, http.StatusOK, plan)
	})

	mux.HandleFunc("PUT /archives/{importId}", func(w http.ResponseWriter, r *http.Request) {
		owner, ok := resolveImportOwner(w, r, deps)
		if !ok {
			return
		}
		if !strings.Contains(strings.ToLower(r.Header.Get("Content-Type")), "application/zip") {
			server.WriteError(w, http.StatusUnsupportedMediaType, "invalid_archive")
			return
		}
		raw, err := io.ReadAll(io.LimitReader(r.Body, maxArchive+1))
		if err != nil || int64(len(raw)) > maxArchive {
			server.WriteError(w, http.StatusRequestEntityTooLarge, "archive_too_large")
			return
		}
		if len(raw) == 0 {
			server.WriteError(w, http.StatusBadRequest, "invalid_archive")
			return
		}
		id := r.PathValue("importId")
		if !validImportID(id) {
			server.WriteError(w, 404, "not_found")
			return
		}
		if deps.Blobs == nil {
			server.WriteError(w, 503, "blob_store_unavailable")
			return
		}
		if err := deps.Blobs.Save(r.Context(), "agent-imports/"+owner.UID+"/"+id+"/source.zip", raw, "application/zip", ""); err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "archive_save_failed")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("GET /archives/{importId}", func(w http.ResponseWriter, r *http.Request) {
		owner, ok := resolveImportOwner(w, r, deps)
		if !ok {
			return
		}
		id := r.PathValue("importId")
		if !validImportID(id) {
			server.WriteError(w, 404, "not_found")
			return
		}
		if deps.Blobs == nil {
			server.WriteError(w, 503, "blob_store_unavailable")
			return
		}
		obj, err := deps.Blobs.Download(r.Context(), "agent-imports/"+owner.UID+"/"+id+"/source.zip")
		if err != nil || obj == nil {
			server.WriteError(w, http.StatusNotFound, "not_found")
			return
		}
		w.Header().Set("Content-Type", "application/zip")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(obj.Bytes)
	})

	mux.HandleFunc("DELETE /staging/{importId}", func(w http.ResponseWriter, r *http.Request) {
		owner, ok := resolveImportOwner(w, r, deps)
		if !ok {
			return
		}
		id := r.PathValue("importId")
		if !validImportID(id) {
			server.WriteError(w, 404, "not_found")
			return
		}
		if deps.Blobs == nil || deps.Blobs.DeletePrefix(r.Context(), "agent-imports/"+owner.UID+"/"+id+"/") != nil {
			server.WriteError(w, 503, "blob_delete_failed")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("PUT /blobs/{importId}", func(w http.ResponseWriter, r *http.Request) {
		owner, ok := resolveImportOwner(w, r, deps)
		if !ok {
			return
		}
		id := r.PathValue("importId")
		if !validImportID(id) {
			server.WriteError(w, 404, "not_found")
			return
		}
		filePath := r.URL.Query().Get("path")
		mime := r.Header.Get("x-agent-import-mime")
		if !importManifestPath(filePath) || mime == "" || len(mime) > 200 {
			server.WriteError(w, http.StatusBadRequest, "invalid_import_blob")
			return
		}
		raw, err := io.ReadAll(io.LimitReader(r.Body, maxBlob+1))
		if err != nil || int64(len(raw)) > maxBlob || len(raw) == 0 {
			server.WriteError(w, http.StatusBadRequest, "invalid_import_blob")
			return
		}
		// The import-specific staging tree can be reaped independently of workspace data.
		sum := sha256.Sum256(raw)
		digest := hex.EncodeToString(sum[:])
		objectPath := "customers/" + owner.Slug + "/.objects/" + digest
		if deps.Blobs == nil {
			server.WriteError(w, 503, "blob_store_unavailable")
			return
		}
		err = deps.Blobs.Save(r.Context(), objectPath, raw, mime, "0")
		if errors.Is(err, fleetbroker.ErrBlobPreconditionFailed) {
			existing, readErr := deps.Blobs.Download(r.Context(), objectPath)
			if readErr == nil && existing != nil && bytes.Equal(existing.Bytes, raw) {
				err = nil
			}
		}
		if err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "blob_save_failed")
			return
		}
		server.WriteJSON(w, http.StatusCreated, map[string]any{
			"type":       "blob",
			"gcsPath":    objectPath,
			"sha256":     digest,
			"size":       len(raw),
			"mimeType":   mime,
			"uploadedAt": nowFn().UTC().Format(time.RFC3339),
		})
	})

	mux.HandleFunc("DELETE /blobs/{importId}", func(w http.ResponseWriter, r *http.Request) {
		owner, ok := resolveImportOwner(w, r, deps)
		if !ok {
			return
		}
		id := r.PathValue("importId")
		if !validImportID(id) {
			server.WriteError(w, 404, "not_found")
			return
		}
		if deps.Blobs == nil || deps.Blobs.DeletePrefix(r.Context(), "customers/"+owner.Slug+"/agent-imports/"+id+"/") != nil {
			server.WriteError(w, 503, "blob_delete_failed")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("GET /identity", func(w http.ResponseWriter, r *http.Request) {
		owner, ok := resolveImportOwner(w, r, deps)
		if !ok {
			return
		}
		if deps.ReadIdentity == nil {
			server.WriteError(w, 503, "identity_unavailable")
			return
		}
		id, err := deps.ReadIdentity(r.Context(), owner.UID)
		if err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "identity_read_failed")
			return
		}
		server.WriteJSON(w, http.StatusOK, id)
	})

	mux.HandleFunc("PATCH /identity", func(w http.ResponseWriter, r *http.Request) {
		owner, ok := resolveImportOwner(w, r, deps)
		if !ok {
			return
		}
		body, err := server.ReadJSONMap(r)
		if err != nil || !validAgentText(body, false) {
			server.WriteError(w, 400, "invalid_identity")
			return
		}
		if deps.SyncIdentity == nil || deps.SyncIdentity(r.Context(), owner.UID, body) != nil {
			server.WriteError(w, 503, "identity_unavailable")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("PUT /identity", func(w http.ResponseWriter, r *http.Request) {
		owner, ok := resolveImportOwner(w, r, deps)
		if !ok {
			return
		}
		body, err := server.ReadJSONMap(r)
		if err != nil || !validAgentText(body, true) {
			server.WriteError(w, 400, "invalid_identity")
			return
		}
		if deps.ReplaceIdentity == nil || deps.ReplaceIdentity(r.Context(), owner.UID, body) != nil {
			server.WriteError(w, 503, "identity_unavailable")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	return middleware.NewRateLimiter(360, time.Minute, nil, nil).Middleware("user", mux)
}
