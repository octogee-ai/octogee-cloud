package internalroutes

import (
	"context"
	"net/http"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

// Multipart slug fields aren't visible to the JSON tenant middleware. Resolve
// and verify the assignment after reading the upload, before writing any bytes.
func checkpointWorkspaceOwner(ctx context.Context, store fleetbroker.FleetBrokerStore, b middleware.BoundTenant, slug string) (bool, error) {
	allowed := false
	err := store.Transaction(ctx, "fleet-broker.workspace-blob-owner", func(tx fleetbroker.FleetBrokerStore) error {
		allowed = false
		u, err := tx.FindUserBySlug(ctx, slug)
		if err != nil || !assignedOwner(u, b.GatewayID, slug) || u.UID == "" || b.OwnerUID != "" && b.OwnerUID != u.UID || u.OpenClaw.Status != "complete" || u.Fences.RestoreFence != nil {
			return err
		}
		ws, err := tx.GetWorkspace(ctx, slug)
		if err != nil || ws == nil || ws.OwnerUID != u.UID || ws.OwnerActive != nil && !*ws.OwnerActive {
			return err
		}
		a, err := tx.GetAssignment(ctx, b.GatewayID, u.UID)
		// A quiescing source must finish the final checkpoint before handoff.
		allowed = a != nil && a.UID == u.UID && a.Slug == slug && a.GatewayID == b.GatewayID && (a.State == "serving" || a.State == "quiescing")
		return err
	})
	return allowed, err
}

func NewWorkspaceBlobUpload(store fleetbroker.FleetBrokerStore, blobs fleetbroker.BlobStore) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		bound, ok := middleware.BoundTenantFromContext(ctx)
		if !ok || bound.Kind != "gateway" || bound.GatewayID == "" {
			server.WriteError(w, 403, "forbidden")
			return
		}
		body, ok := multipartWorkspace(w, r, gatewayAssetUpload)
		if !ok {
			return
		}
		slug, name := bodyString(body, "slug"), bodyString(body, "path")
		target := workspaceTarget{prefix: "customers/" + slug, blobs: blobs}
		if !platformstate.ValidUsername(slug) || !target.validAssetName(name) {
			server.WriteError(w, 400, "invalid_workspace_blob")
			return
		}
		allowed, err := checkpointWorkspaceOwner(ctx, store, bound, slug)
		if err != nil {
			server.WriteError(w, 503, "store_unavailable")
			return
		}
		if !allowed {
			server.WriteError(w, 403, "forbidden")
			return
		}
		if blobs == nil {
			server.WriteError(w, 503, "blob_store_unavailable")
			return
		}
		upload := body["upload"].(workspaceUpload)
		thumbnail, err := target.uploadAsset(ctx, name, upload)
		if err != nil {
			server.WriteError(w, 503, "workspace_blob_save_failed")
			return
		}
		receipt := fileObject{"gcsPath": target.prefix + "/" + name, "size": len(upload.data)}
		if thumbnail != "" {
			receipt["thumbnailUrl"] = thumbnail
		}
		server.WriteJSON(w, 200, receipt)
	})
}
