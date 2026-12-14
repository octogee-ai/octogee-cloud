package fleetbroker

import (
	"errors"
	"net/http"
	"time"

	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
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
	mux.HandleFunc("POST /workspace-access", func(w http.ResponseWriter, r *http.Request) {
		if deps.WorkspaceAccess == nil {
			server.WriteError(w, 503, "workspace_access_unavailable")
			return
		}
		deps.WorkspaceAccess.ServeHTTP(w, r)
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
	upload := deps.WorkspaceBlobUpload
	if upload == nil {
		upload = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			server.WriteError(w, http.StatusServiceUnavailable, "blob_store_unavailable")
		})
	}
	mux.Handle("POST /blob/workspace/upload", middleware.NewRateLimiter(1800, time.Minute, nil, deps.Logger).Middleware("gateway", upload))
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
