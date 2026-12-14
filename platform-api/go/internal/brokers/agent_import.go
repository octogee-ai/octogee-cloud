package brokers

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

var (
	importIDRe    = regexp.MustCompile(`^[A-Za-z0-9_-]{1,160}$`)
	exportIDRe    = regexp.MustCompile(`^export-[a-z0-9-]{1,80}$`)
	githubOwnerRe = regexp.MustCompile(`^[A-Za-z0-9-]{1,39}$`)
	githubRepoRe  = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)
)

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
	if !hasUser || authUser.UID == "" || strings.Contains(authUser.UID, "/") {
		server.WriteError(w, http.StatusUnauthorized, "Unauthenticated")
		return nil, false
	}
	if bound.OwnerUID != "" && bound.OwnerUID != authUser.UID {
		server.WriteError(w, http.StatusForbidden, "forbidden")
		return nil, false
	}
	user, err := deps.Store.GetUser(r.Context(), authUser.UID)
	if err != nil || user == nil || user.Slug == nil || user.Gateway == nil || user.Gateway.GatewayID != bound.GatewayID {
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
	isAdmin := user.Role != nil && *user.Role == "admin"
	return &AgentImportOwnerContext{
		UID:       authUser.UID,
		Slug:      *user.Slug,
		GatewayID: bound.GatewayID,
		IsAdmin:   isAdmin,
	}, true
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
		if intent != "source_listing" && intent != "preview" && intent != "apply" && intent != "recovery" {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"slug":            owner.Slug,
			"gatewayId":       owner.GatewayID,
			"workspacePolicy": map[string]any{"preserveConvergedContextFiles": false},
		})
	})

	mux.HandleFunc("GET /github/sources", func(w http.ResponseWriter, r *http.Request) {
		owner, ok := resolveImportOwner(w, r, deps)
		if !ok {
			return
		}
		tok, err := deps.ReadGithubToken(r.Context(), owner.UID)
		if err != nil || tok == "" {
			server.WriteError(w, http.StatusUnprocessableEntity, "github_not_connected")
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
		tok, err := deps.ReadGithubToken(r.Context(), owner.UID)
		if err != nil || tok == "" {
			server.WriteError(w, http.StatusUnprocessableEntity, "github_not_connected")
			return
		}
		sz, err := deps.ReadGithubSize(r.Context(), ghOwner, ghRepo, tok)
		if err != nil {
			server.WriteError(w, http.StatusBadGateway, "github_size_failed")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{"sizeKiB": sz})
	})

	mux.HandleFunc("GET /records/latest", func(w http.ResponseWriter, r *http.Request) {
		owner, ok := resolveImportOwner(w, r, deps)
		if !ok {
			return
		}
		ptr, err := deps.Store.GetAgentImportPointer(r.Context(), owner.UID, "latest")
		if err != nil || ptr == nil || ptr.Slug == nil || *ptr.Slug != owner.Slug {
			server.WriteJSON(w, http.StatusOK, nil)
			return
		}
		rec, err := deps.Store.GetAgentImport(r.Context(), owner.UID, ptr.ImportID)
		if err != nil || rec == nil {
			server.WriteJSON(w, http.StatusOK, nil)
			return
		}
		server.WriteJSON(w, http.StatusOK, rec.Record)
	})

	mux.HandleFunc("PUT /records/{importId}", func(w http.ResponseWriter, r *http.Request) {
		owner, ok := resolveImportOwner(w, r, deps)
		if !ok {
			return
		}
		id := r.PathValue("importId")
		if !importIDRe.MatchString(id) || strings.HasPrefix(id, "export-") {
			server.WriteError(w, http.StatusNotFound, "not_found")
			return
		}
		body, err := server.ReadJSONMap(r)
		if err != nil || stringValue(body["id"]) != id || stringValue(body["uid"]) != owner.UID || stringValue(body["slug"]) != owner.Slug {
			server.WriteError(w, http.StatusBadRequest, "invalid_import_record")
			return
		}
		nowMs := nowFn().UnixMilli()
		cleanup := nowMs + 8*24*3600*1000
		slug := owner.Slug
		rec := platformstate.AgentImportRecord{
			UID:       owner.UID,
			ImportID:  id,
			Kind:      "import",
			Slug:      &slug,
			Status:    stringValue(body["status"]),
			CleanupAt: &cleanup,
			CreatedAt: nowMs,
			UpdatedAt: nowMs,
			Record:    body,
		}
		if err := deps.Store.PutAgentImport(r.Context(), rec); err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "record_put_failed")
			return
		}
		_ = deps.Store.PutAgentImportPointer(r.Context(), owner.UID, "latest", platformstate.AgentImportPointer{
			ImportID:  id,
			Slug:      &slug,
			UpdatedAt: &nowMs,
		})
		w.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("GET /records/{importId}", func(w http.ResponseWriter, r *http.Request) {
		owner, ok := resolveImportOwner(w, r, deps)
		if !ok {
			return
		}
		id := r.PathValue("importId")
		rec, err := deps.Store.GetAgentImport(r.Context(), owner.UID, id)
		if err != nil || rec == nil {
			server.WriteError(w, http.StatusNotFound, "not_found")
			return
		}
		server.WriteJSON(w, http.StatusOK, rec.Record)
	})

	mux.HandleFunc("PUT /plans/{importId}", func(w http.ResponseWriter, r *http.Request) {
		owner, ok := resolveImportOwner(w, r, deps)
		if !ok {
			return
		}
		id := r.PathValue("importId")
		body, err := server.ReadJSONMap(r)
		if err != nil || stringValue(body["approvalHash"]) == "" || deps.Blobs == nil {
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
		_ = json.Unmarshal(obj.Bytes, &plan)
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
		if deps.Blobs != nil {
			_ = deps.Blobs.DeletePrefix(r.Context(), "agent-imports/"+owner.UID+"/"+id+"/")
		}
		w.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("PUT /blobs/{importId}", func(w http.ResponseWriter, r *http.Request) {
		owner, ok := resolveImportOwner(w, r, deps)
		if !ok {
			return
		}
		id := r.PathValue("importId")
		filePath := r.URL.Query().Get("path")
		mime := r.Header.Get("x-agent-import-mime")
		if filePath == "" || strings.Contains(filePath, "..") || mime == "" || len(mime) > 200 {
			server.WriteError(w, http.StatusBadRequest, "invalid_import_blob")
			return
		}
		raw, err := io.ReadAll(io.LimitReader(r.Body, maxBlob+1))
		if err != nil || int64(len(raw)) > maxBlob || len(raw) == 0 {
			server.WriteError(w, http.StatusBadRequest, "invalid_import_blob")
			return
		}
		objectPath := "customers/" + owner.Slug + "/agent-imports/" + id + "/" + filePath
		if err := deps.Blobs.Save(r.Context(), objectPath, raw, mime, ""); err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "blob_save_failed")
			return
		}
		server.WriteJSON(w, http.StatusCreated, map[string]any{
			"type":       "blob",
			"gcsPath":    objectPath,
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
		if deps.Blobs != nil {
			_ = deps.Blobs.DeletePrefix(r.Context(), "customers/"+owner.Slug+"/agent-imports/"+id+"/")
		}
		w.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("GET /identity", func(w http.ResponseWriter, r *http.Request) {
		owner, ok := resolveImportOwner(w, r, deps)
		if !ok {
			return
		}
		if deps.ReadIdentity == nil {
			server.WriteJSON(w, http.StatusOK, map[string]any{})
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
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_identity")
			return
		}
		if deps.SyncIdentity != nil {
			if err := deps.SyncIdentity(r.Context(), owner.UID, body); err != nil {
				server.WriteError(w, http.StatusServiceUnavailable, "identity_sync_failed")
				return
			}
		}
		w.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("PUT /identity", func(w http.ResponseWriter, r *http.Request) {
		owner, ok := resolveImportOwner(w, r, deps)
		if !ok {
			return
		}
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_identity")
			return
		}
		if deps.ReplaceIdentity != nil {
			if err := deps.ReplaceIdentity(r.Context(), owner.UID, body); err != nil {
				server.WriteError(w, http.StatusServiceUnavailable, "identity_replace_failed")
				return
			}
		}
		w.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("PUT /exports/snapshots/{id}", func(w http.ResponseWriter, r *http.Request) {
		owner, ok := resolveImportOwner(w, r, deps)
		if !ok {
			return
		}
		key := r.PathValue("id")
		if !exportIDRe.MatchString(key) {
			server.WriteError(w, http.StatusConflict, "export_not_available")
			return
		}
		raw, err := io.ReadAll(r.Body)
		if err != nil || len(raw) == 0 || deps.Blobs == nil {
			server.WriteError(w, http.StatusConflict, "export_not_available")
			return
		}
		obj := "agent-imports/" + owner.UID + "/" + key + "/export.json"
		if err := deps.Blobs.Save(r.Context(), obj, raw, "application/json", "0"); err != nil {
			server.WriteError(w, http.StatusConflict, "export_not_available")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("GET /exports/snapshots/{id}", func(w http.ResponseWriter, r *http.Request) {
		owner, ok := resolveImportOwner(w, r, deps)
		if !ok {
			return
		}
		key := r.PathValue("id")
		if !exportIDRe.MatchString(key) || deps.Blobs == nil {
			server.WriteError(w, http.StatusConflict, "export_not_available")
			return
		}
		obj, err := deps.Blobs.Download(r.Context(), "agent-imports/"+owner.UID+"/"+key+"/export.json")
		if err != nil || obj == nil {
			server.WriteError(w, http.StatusNotFound, "not_found")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(obj.Bytes)
	})

	return mux
}
