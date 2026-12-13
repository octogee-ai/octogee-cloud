package fleetbroker

import (
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

var (
	blobCustomerPrefixRe = regexp.MustCompile(`^customers/([a-z0-9][a-z0-9-]{0,37})/(workspace|projects)/(.+)$`)
	materializationRe    = regexp.MustCompile(`^customers/([a-z0-9][a-z0-9-]{0,37})/projects/([a-z0-9]{1,16})/([^/]+)$`)
	safeBlobKeyRe        = regexp.MustCompile(`^[A-Za-z0-9._/-]{1,512}$`)
)

func registerSnapshotAndBlobRoutes(mux *http.ServeMux, deps FleetDeps) {
	mux.HandleFunc("POST /assigned-users", func(w http.ResponseWriter, r *http.Request) {
		handleAssignedUsers(w, r, deps)
	})
	mux.HandleFunc("POST /assignment-roster", func(w http.ResponseWriter, r *http.Request) {
		handleAssignmentRoster(w, r, deps)
	})
	mux.HandleFunc("POST /assignment-watch", func(w http.ResponseWriter, r *http.Request) {
		handleAssignmentWatch(w, r, deps)
	})
	mux.HandleFunc("POST /user-snapshot", func(w http.ResponseWriter, r *http.Request) {
		handleUserSnapshot(w, r, deps)
	})
	mux.HandleFunc("POST /configured-builder-bootstrap", func(w http.ResponseWriter, r *http.Request) {
		handleConfiguredBuilderBootstrap(w, r, deps)
	})
	mux.HandleFunc("POST /builder-identity", func(w http.ResponseWriter, r *http.Request) {
		handleBuilderIdentity(w, r, deps)
	})
	mux.HandleFunc("POST /uid-for-slug", func(w http.ResponseWriter, r *http.Request) {
		handleUIDForSlug(w, r, deps)
	})
	mux.HandleFunc("POST /migration/target-import-permit", func(w http.ResponseWriter, r *http.Request) {
		handleMigrationTargetImportPermit(w, r, deps)
	})
	mux.HandleFunc("POST /reconcile-project-coach-membership", func(w http.ResponseWriter, r *http.Request) {
		handleReconcileProjectCoachMembership(w, r, deps)
	})
	mux.HandleFunc("POST /npm-registry-credentials", func(w http.ResponseWriter, r *http.Request) {
		handleNpmRegistryCredentials(w, r, deps)
	})
	mux.HandleFunc("POST /npm-cache-authorize", func(w http.ResponseWriter, r *http.Request) {
		handleNpmCacheAuthorize(w, r, deps)
	})
	mux.HandleFunc("POST /blob/download-url", func(w http.ResponseWriter, r *http.Request) {
		handleBlobSignedURL(w, r, deps, "read", "generic")
	})
	mux.HandleFunc("POST /blob/upload-url", func(w http.ResponseWriter, r *http.Request) {
		handleBlobSignedURL(w, r, deps, "write", "generic")
	})
	mux.HandleFunc("POST /blob/manifest/read-url", func(w http.ResponseWriter, r *http.Request) {
		handleBlobSignedURL(w, r, deps, "read", "manifest")
	})
	mux.HandleFunc("POST /blob/manifest/write-url", func(w http.ResponseWriter, r *http.Request) {
		handleBlobSignedURL(w, r, deps, "write", "manifest")
	})
	mux.HandleFunc("POST /blob/project/upload-url", func(w http.ResponseWriter, r *http.Request) {
		handleBlobSignedURL(w, r, deps, "write", "project")
	})
	mux.HandleFunc("POST /blob/materialization/manifest/read-url", func(w http.ResponseWriter, r *http.Request) {
		handleBlobSignedURL(w, r, deps, "read", "materialization-manifest")
	})
	mux.HandleFunc("POST /blob/materialization/read-url", func(w http.ResponseWriter, r *http.Request) {
		handleBlobSignedURL(w, r, deps, "read", "materialization")
	})
	mux.HandleFunc("POST /blob/workspace/upload", func(w http.ResponseWriter, r *http.Request) {
		handleWorkspaceBlobUpload(w, r, deps)
	})
}

func buildUserSnapshot(ctx context.Context, deps FleetDeps, u platformstate.PlatformUserRecord, root *platformstate.GatewayRoot) map[string]any {
	slug := ""
	if u.Slug != nil {
		slug = *u.Slug
	}
	var projects []map[string]any
	if slug != "" {
		projs, err := deps.Store.ListWorkspaceProjects(ctx, slug)
		if err == nil {
			for _, pr := range projs {
				if pr.ArchivedAt != nil {
					continue
				}
				entry := map[string]any{
					"projectSlug": pr.ProjectSlug,
					"name":        pr.Name,
					"giteaRepo":   hosts.ProjectRepoName(pr.ProjectSlug),
				}
				if pr.Agent != nil {
					entry["agent"] = pr.Agent
				}
				if pr.RepoSource != nil {
					entry["repoSource"] = pr.RepoSource
				}
				projects = append(projects, entry)
			}
		}
	}
	if projects == nil {
		projects = []map[string]any{}
	}
	return map[string]any{
		"uid":              u.UID,
		"slug":             u.Slug,
		"mattermostUserId": u.MattermostUserID,
		"admitted":         u.Admitted,
		"persona":          u.Persona,
		"provisioning":     u.Provisioning,
		"gateway":          u.Gateway,
		"openclaw":         u.OpenClaw,
		"agents":           u.Agents,
		"accountLifecycle": u.AccountLifecycle,
		"projects":         projects,
		"gatewayClass":     root.GatewayClass,
	}
}

func handleAssignedUsers(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
	body, err := server.ReadJSONMap(r)
	if err != nil {
		server.WriteError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	bound, ok := boundGatewayFromReq(w, r, body)
	if !ok {
		return
	}
	root, err := deps.Store.GetGatewayRoot(r.Context(), bound.GatewayID)
	if err != nil {
		server.WriteError(w, http.StatusServiceUnavailable, "store_unavailable")
		return
	}
	if root == nil {
		server.WriteError(w, http.StatusNotFound, "gateway_not_found")
		return
	}
	users, err := deps.Store.ListUsersByGateway(r.Context(), bound.GatewayID)
	if err != nil {
		server.WriteError(w, http.StatusServiceUnavailable, "store_unavailable")
		return
	}
	out := make([]map[string]any, 0, len(users))
	for _, u := range users {
		out = append(out, buildUserSnapshot(r.Context(), deps, u, root))
	}
	w.Header().Set("Cache-Control", "no-store")
	server.WriteJSON(w, http.StatusOK, map[string]any{
		"gatewayId": bound.GatewayID,
		"users":     out,
	})
}

func handleAssignmentRoster(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
	body, err := server.ReadJSONMap(r)
	if err != nil {
		server.WriteError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	bound, ok := boundGatewayFromReq(w, r, body)
	if !ok {
		return
	}
	assignments, err := deps.Store.ListAssignments(r.Context(), bound.GatewayID)
	if err != nil {
		server.WriteError(w, http.StatusServiceUnavailable, "store_unavailable")
		return
	}
	entries := make([]map[string]any, 0, len(assignments))
	for _, a := range assignments {
		entries = append(entries, map[string]any{
			"uid":       a.UID,
			"slug":      a.Slug,
			"state":     a.State,
			"epoch":     a.Epoch,
			"updatedAt": a.UpdatedAt,
		})
	}
	w.Header().Set("Cache-Control", "no-store")
	server.WriteJSON(w, http.StatusOK, map[string]any{
		"gatewayId":   bound.GatewayID,
		"assignments": entries,
	})
}

func handleAssignmentWatch(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
	body, _ := server.ReadJSONMap(r)
	bound, ok := boundGatewayFromReq(w, r, body)
	if !ok {
		return
	}
	sub, err := deps.Store.WatchAssignments(r.Context(), bound.GatewayID)
	if err != nil {
		server.WriteError(w, http.StatusServiceUnavailable, "watch_unavailable")
		return
	}
	defer sub.Close()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher, canFlush := w.(http.Flusher)
	if canFlush {
		flusher.Flush()
	}

	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	expiry := time.NewTimer(5 * time.Minute)
	defer expiry.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-expiry.C:
			return
		case <-heartbeat.C:
			_, _ = io.WriteString(w, ": keepalive\n\n")
			if canFlush {
				flusher.Flush()
			}
		case _, open := <-sub.Events:
			if !open {
				return
			}
			_, _ = io.WriteString(w, "data: changed\n\n")
			if canFlush {
				flusher.Flush()
			}
		case _, open := <-sub.Errors:
			if !open {
				return
			}
			return
		}
	}
}

func handleUserSnapshot(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
	body, err := server.ReadJSONMap(r)
	if err != nil {
		server.WriteError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	bound, ok := boundGatewayFromReq(w, r, body)
	if !ok {
		return
	}
	uid := stringField(body, "uid")
	slug := stringField(body, "slug")
	var user *platformstate.PlatformUserRecord
	if uid != "" {
		user, err = deps.Store.GetUser(r.Context(), uid)
	} else if slug != "" {
		user, err = deps.Store.FindUserBySlug(r.Context(), slug)
	} else {
		server.WriteError(w, http.StatusBadRequest, "uid or slug required")
		return
	}
	if err != nil {
		server.WriteError(w, http.StatusServiceUnavailable, "store_unavailable")
		return
	}
	if user == nil || user.Gateway == nil || user.Gateway.GatewayID != bound.GatewayID {
		server.WriteError(w, http.StatusNotFound, "not_found")
		return
	}
	root, err := deps.Store.GetGatewayRoot(r.Context(), bound.GatewayID)
	if err != nil || root == nil {
		server.WriteError(w, http.StatusNotFound, "gateway_not_found")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	server.WriteJSON(w, http.StatusOK, buildUserSnapshot(r.Context(), deps, *user, root))
}

func handleConfiguredBuilderBootstrap(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
	body, err := server.ReadJSONMap(r)
	if err != nil {
		server.WriteError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	bound, ok := boundGatewayFromReq(w, r, body)
	if !ok {
		return
	}
	root, err := deps.Store.GetGatewayRoot(r.Context(), bound.GatewayID)
	if err != nil {
		server.WriteError(w, http.StatusServiceUnavailable, "store_unavailable")
		return
	}
	if root == nil || root.GatewayClass != "isolated" || root.OwnerUID == nil || root.BuilderSlug == nil {
		server.WriteError(w, http.StatusForbidden, "forbidden")
		return
	}
	if bound.OwnerUID != "" && bound.OwnerUID != *root.OwnerUID {
		server.WriteError(w, http.StatusForbidden, "forbidden")
		return
	}
	user, err := deps.Store.GetUser(r.Context(), *root.OwnerUID)
	if err != nil || user == nil {
		server.WriteError(w, http.StatusNotFound, "not_found")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	server.WriteJSON(w, http.StatusOK, buildUserSnapshot(r.Context(), deps, *user, root))
}

func handleBuilderIdentity(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
	body, err := server.ReadJSONMap(r)
	if err != nil {
		server.WriteError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	bound, ok := boundGatewayFromReq(w, r, body)
	if !ok {
		return
	}
	uid := stringField(body, "uid")
	if uid == "" {
		uid = bound.OwnerUID
	}
	if !isSafeDocID(uid) {
		server.WriteError(w, http.StatusBadRequest, "valid uid required")
		return
	}
	user, err := deps.Store.GetUser(r.Context(), uid)
	if err != nil {
		server.WriteError(w, http.StatusServiceUnavailable, "store_unavailable")
		return
	}
	if user == nil || user.Gateway == nil || user.Gateway.GatewayID != bound.GatewayID {
		server.WriteError(w, http.StatusForbidden, "forbidden")
		return
	}
	acc, _ := deps.Store.GetUserAccount(r.Context(), uid)
	resp := map[string]any{
		"uid":         user.UID,
		"slug":        user.Slug,
		"displayName": user.DisplayName,
		"persona":     user.Persona,
	}
	if acc != nil {
		resp["name"] = acc.Name
		resp["email"] = acc.Email
	}
	w.Header().Set("Cache-Control", "no-store")
	server.WriteJSON(w, http.StatusOK, resp)
}

func handleUIDForSlug(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
	body, err := server.ReadJSONMap(r)
	if err != nil {
		server.WriteError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	bound, ok := boundGatewayFromReq(w, r, body)
	if !ok {
		return
	}
	slug := stringField(body, "slug")
	if !isValidSlug(slug) {
		server.WriteError(w, http.StatusBadRequest, "valid slug required")
		return
	}
	user, err := deps.Store.FindUserBySlug(r.Context(), slug)
	if err != nil {
		server.WriteError(w, http.StatusServiceUnavailable, "store_unavailable")
		return
	}
	if user == nil || user.Gateway == nil || user.Gateway.GatewayID != bound.GatewayID {
		server.WriteError(w, http.StatusNotFound, "not_found")
		return
	}
	server.WriteJSON(w, http.StatusOK, map[string]any{
		"uid":       user.UID,
		"slug":      slug,
		"gatewayId": bound.GatewayID,
	})
}

func handleMigrationTargetImportPermit(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
	body, err := server.ReadJSONMap(r)
	if err != nil {
		server.WriteError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	bound, ok := boundGatewayFromReq(w, r, body)
	if !ok {
		return
	}
	uid := stringField(body, "uid")
	opID := stringField(body, "operationId")
	if !isSafeDocID(uid) || opID == "" {
		server.WriteError(w, http.StatusBadRequest, "uid and operationId required")
		return
	}
	op, err := deps.Store.GetOperation(r.Context(), opID)
	if err != nil {
		server.WriteError(w, http.StatusServiceUnavailable, "store_unavailable")
		return
	}
	if op == nil || op.Kind != "migrate-user" || op.Status != "running" {
		server.WriteError(w, http.StatusForbidden, "forbidden")
		return
	}
	opUID, _ := op.Input["uid"].(string)
	toGW, _ := op.Input["toGatewayId"].(string)
	if opUID != uid || toGW != bound.GatewayID || op.CancellationRequestedAt != nil {
		server.WriteError(w, http.StatusForbidden, "forbidden")
		return
	}
	server.WriteJSON(w, http.StatusOK, map[string]any{
		"permitted":   true,
		"uid":         uid,
		"operationId": opID,
		"gatewayId":   bound.GatewayID,
	})
}

func handleReconcileProjectCoachMembership(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
	body, err := server.ReadJSONMap(r)
	if err != nil {
		server.WriteError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	bound, ok := boundGatewayFromReq(w, r, body)
	if !ok {
		return
	}
	slug := stringField(body, "slug")
	projectSlug := stringField(body, "projectSlug")
	if !isValidSlug(slug) || !validProjectRe.MatchString(projectSlug) {
		server.WriteError(w, http.StatusBadRequest, "valid slug and projectSlug required")
		return
	}
	user, err := deps.Store.FindUserBySlug(r.Context(), slug)
	if err != nil || user == nil || user.Gateway == nil || user.Gateway.GatewayID != bound.GatewayID {
		server.WriteError(w, http.StatusForbidden, "forbidden")
		return
	}
	proj, err := deps.Store.GetWorkspaceProject(r.Context(), slug, projectSlug)
	if err != nil || proj == nil || proj.OwnerUID != user.UID {
		server.WriteError(w, http.StatusNotFound, "not_found")
		return
	}
	if deps.ChatHost != nil && user.MattermostUserID != nil {
		ch, _ := deps.Store.GetWorkspaceChannel(r.Context(), platformstate.WorkspaceChannelScope{
			WorkspaceSlug: slug,
			ProjectSlug:   &projectSlug,
		}, "project-main")
		if ch != nil && ch.MattermostChannelID != nil {
			if err := deps.ChatHost.AddChannelMember(r.Context(), *ch.MattermostChannelID, *user.MattermostUserID); err != nil {
				server.WriteError(w, http.StatusBadGateway, "mattermost_reconcile_failed")
				return
			}
		}
	}
	server.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func handleNpmRegistryCredentials(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
	body, err := server.ReadJSONMap(r)
	if err != nil {
		server.WriteError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	bound, ok := boundGatewayFromReq(w, r, body)
	if !ok {
		return
	}
	uid := stringField(body, "uid")
	if uid == "" {
		uid = bound.OwnerUID
	}
	if !isSafeDocID(uid) || bound.PodUID == "" {
		server.WriteError(w, http.StatusForbidden, "forbidden")
		return
	}
	user, err := deps.Store.GetUser(r.Context(), uid)
	if err != nil || user == nil || user.Gateway == nil || user.Gateway.GatewayID != bound.GatewayID {
		server.WriteError(w, http.StatusForbidden, "forbidden")
		return
	}
	registryURL, err := NpmCacheProxyRegistryURL(deps.Namespace)
	if err != nil {
		server.WriteError(w, http.StatusInternalServerError, "invalid_registry_config")
		return
	}
	nowMs := time.Now().UnixMilli()
	if deps.Now != nil {
		nowMs = deps.Now().UnixMilli()
	}
	creds, err := deps.NpmCapabilities.Issue(NpmCacheCapabilitySubject{
		GatewayID: bound.GatewayID,
		UID:       uid,
		PodUID:    bound.PodUID,
	}, registryURL, nowMs)
	if err != nil {
		if errors.Is(err, ErrRateLimitedCap) {
			server.WriteError(w, http.StatusTooManyRequests, "rate_limited")
			return
		}
		server.WriteError(w, http.StatusServiceUnavailable, "npm_cache_unavailable")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	server.WriteJSON(w, http.StatusOK, creds)
}

func handleNpmCacheAuthorize(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
	bound, ok := middleware.BoundTenantFromContext(r.Context())
	if !ok || bound.Kind != "platform" || bound.Actor != "npm-cache-proxy" {
		server.WriteError(w, http.StatusForbidden, "forbidden")
		return
	}
	body, err := server.ReadJSONMap(r)
	if err != nil {
		server.WriteError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	token := stringField(body, "token")
	nowMs := time.Now().UnixMilli()
	if deps.Now != nil {
		nowMs = deps.Now().UnixMilli()
	}
	auth, err := deps.NpmCapabilities.Authorize(token, nowMs)
	if err != nil {
		server.WriteError(w, http.StatusInternalServerError, "authorize_failed")
		return
	}
	if auth == nil {
		server.WriteError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	server.WriteJSON(w, http.StatusOK, auth)
}

func validateBlobPathForGateway(ctx context.Context, deps FleetDeps, gatewayID, path, mode string) (int, string) {
	if path == "" || !safeBlobKeyRe.MatchString(path) || strings.Contains(path, "..") {
		return http.StatusBadRequest, "invalid_blob_path"
	}
	if mode == "materialization" || mode == "materialization-manifest" {
		m := materializationRe.FindStringSubmatch(path)
		if m == nil {
			return http.StatusBadRequest, "invalid_materialization_path"
		}
		slug := m[1]
		user, err := deps.Store.FindUserBySlug(ctx, slug)
		if err != nil || user == nil || user.Gateway == nil || user.Gateway.GatewayID != gatewayID {
			return http.StatusForbidden, "forbidden"
		}
		return http.StatusOK, ""
	}
	m := blobCustomerPrefixRe.FindStringSubmatch(path)
	if m == nil {
		return http.StatusBadRequest, "invalid_customer_blob_path"
	}
	slug := m[1]
	user, err := deps.Store.FindUserBySlug(ctx, slug)
	if err != nil || user == nil || user.Gateway == nil || user.Gateway.GatewayID != gatewayID {
		return http.StatusForbidden, "forbidden"
	}
	return http.StatusOK, ""
}

func handleBlobSignedURL(w http.ResponseWriter, r *http.Request, deps FleetDeps, action, mode string) {
	body, err := server.ReadJSONMap(r)
	if err != nil {
		server.WriteError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	bound, ok := boundGatewayFromReq(w, r, body)
	if !ok {
		return
	}
	gcsPath := stringField(body, "gcsPath")
	if gcsPath == "" {
		gcsPath = stringField(body, "path")
	}
	if code, errCode := validateBlobPathForGateway(r.Context(), deps, bound.GatewayID, gcsPath, mode); code != http.StatusOK {
		server.WriteError(w, code, errCode)
		return
	}
	if deps.Blobs == nil {
		server.WriteError(w, http.StatusServiceUnavailable, "blob_store_unavailable")
		return
	}
	var contentLen *int64
	if rawLen, ok := body["contentLength"]; ok {
		switch v := rawLen.(type) {
		case json.Number:
			if n, err := v.Int64(); err == nil && n >= 0 {
				contentLen = &n
			}
		case float64:
			if v >= 0 {
				n := int64(v)
				contentLen = &n
			}
		}
	}
	now := time.Now()
	if deps.Now != nil {
		now = deps.Now()
	}
	signed, err := deps.Blobs.SignedURL(r.Context(), BlobSignedURLInput{
		Action:            action,
		GCSPath:           gcsPath,
		ContentType:       stringField(body, "contentType"),
		ContentMD5:        stringField(body, "contentMd5"),
		ContentLength:     contentLen,
		IfGenerationMatch: stringField(body, "ifGenerationMatch"),
		Generation:        stringField(body, "generation"),
	}, now.Add(5*time.Minute))
	if err != nil {
		server.WriteError(w, http.StatusServiceUnavailable, "signed_url_failed")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	server.WriteJSON(w, http.StatusOK, signed)
}

func handleWorkspaceBlobUpload(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
	bound, ok := middleware.BoundTenantFromContext(r.Context())
	if !ok || bound.Kind != "gateway" {
		server.WriteError(w, http.StatusForbidden, "forbidden")
		return
	}
	slug := strings.TrimSpace(r.URL.Query().Get("slug"))
	relPath := strings.TrimSpace(r.URL.Query().Get("path"))
	contentType := strings.TrimSpace(r.Header.Get("Content-Type"))
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	if !isValidSlug(slug) || relPath == "" || strings.Contains(relPath, "..") || strings.HasPrefix(relPath, "/") {
		server.WriteError(w, http.StatusBadRequest, "invalid_upload_target")
		return
	}
	user, err := deps.Store.FindUserBySlug(r.Context(), slug)
	if err != nil || user == nil || user.Gateway == nil || user.Gateway.GatewayID != bound.GatewayID {
		server.WriteError(w, http.StatusForbidden, "forbidden")
		return
	}
	if deps.Blobs == nil {
		server.WriteError(w, http.StatusServiceUnavailable, "blob_store_unavailable")
		return
	}
	raw, err := io.ReadAll(r.Body)
	if err != nil || len(raw) == 0 {
		server.WriteError(w, http.StatusBadRequest, "invalid_upload_body")
		return
	}
	gcsPath := fmt.Sprintf("customers/%s/workspace/%s", slug, relPath)
	if err := deps.Blobs.Save(r.Context(), gcsPath, raw, contentType, ""); err != nil {
		server.WriteError(w, http.StatusServiceUnavailable, "blob_upload_failed")
		return
	}
	sum := md5.Sum(raw)
	server.WriteJSON(w, http.StatusCreated, map[string]any{
		"gcsPath":     gcsPath,
		"size":        len(raw),
		"contentType": contentType,
		"md5Hash":     base64.StdEncoding.EncodeToString(sum[:]),
	})
}
