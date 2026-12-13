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
