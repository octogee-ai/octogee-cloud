package fleetbroker

import (
	"context"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

const maxManifestBytes = 10 << 20

var (
	blobProject      = regexp.MustCompile("^[a-z0-9][a-z0-9-]*$")
	blobMD5          = regexp.MustCompile("^[A-Za-z0-9+/]{22}==$")
	blobGeneration   = regexp.MustCompile("^[1-9][0-9]{0,19}$")
	blobPrecondition = regexp.MustCompile(`^(?:[0-9]{1,20}|"[a-f0-9]{32}(?:-[0-9]+)?")$`)
)

func validBlobRelativePath(p string) bool {
	if len(p) > 1024 || strings.ContainsAny(p, "\\\x00\r\n") {
		return false
	}
	parts := strings.Split(p, "/")
	if parts[0] == "runtime-state" {
		return false
	}
	for _, part := range parts {
		if part == "" || part[0] == '.' {
			return false
		}
	}
	return true
}
func currentBlobVersion(meta *BlobMetadata) bool {
	if meta.Storage != "s3" {
		return blobGeneration.MatchString(meta.Generation)
	}
	if len(meta.Generation) < 1 || len(meta.Generation) > 1024 {
		return false
	}
	for _, c := range meta.Generation {
		if c < '!' || c > '~' {
			return false
		}
	}
	return true
}
func preparingOwner(ctx context.Context, db FleetBrokerStore, b middleware.BoundTenant, u *platformstate.PlatformUserRecord, slug string) (bool, error) {
	if b.OwnerUID != u.UID || b.PodUID == "" || u.Gateway == nil || u.Gateway.GatewayID == b.GatewayID {
		return false, nil
	}
	root, err := db.GetGatewayRoot(ctx, b.GatewayID)
	if err != nil || !configuredOwner(root, b, u.UID, slug) || root.RuntimeRestartFence != nil {
		return false, err
	}
	rt, err := db.GetFleetRegistry(ctx, b.GatewayID)
	if err != nil || rt == nil || candidatePreparing(rt) {
		return false, err
	}
	if str(rt.Runtime) == "gce-vm" {
		if rt.VM["instanceId"] != b.PodUID || !numericID.MatchString(b.PodUID) || rt.VMInstance["ownerUid"] != u.UID || rt.VMInstance["builderSlug"] != slug || b.PodName != "octogee-gateway-"+b.GatewayID+"-vm-"+b.PodUID {
			return false, nil
		}
	} else {
		pods, _ := rt.Kubernetes["pods"].([]any)
		current := false
		for _, v := range pods {
			pod := asObject(v)
			if pod["uid"] == b.PodUID && pod["name"] == b.PodName {
				current = true
			}
		}
		if !current {
			return false, nil
		}
	}
	assignments, err := db.ListAssignments(ctx, b.GatewayID)
	if err != nil {
		return false, err
	}
	for _, a := range assignments {
		if a.UID != u.UID || a.Slug != slug {
			return false, nil
		}
	}
	ops, err := db.ListOperationsForUID(ctx, u.UID, "migrate-user", []string{"running"})
	if err != nil {
		return false, err
	}
	count := 0
	for _, op := range ops {
		if op.Status == "running" && op.Kind == "migrate-user" && op.CutoverCommittedAt == nil && op.CancellationRequestedAt == nil && op.Input["fromGatewayId"] == u.Gateway.GatewayID && op.Input["uid"] == u.UID && op.Input["toGatewayId"] == b.GatewayID {
			count++
		}
	}
	return count == 1, nil
}

func authorizeBlob(ctx context.Context, db FleetBrokerStore, b middleware.BoundTenant, slug, mode string, workspace bool, now int64) (bool, error) {
	u, err := db.FindUserBySlug(ctx, slug)
	if err != nil || u == nil || str(u.Slug) != slug || b.OwnerUID != "" && b.OwnerUID != u.UID {
		return false, err
	}
	project := mode == "materialization-manifest" || mode == "materialization" && !workspace
	allowed := u.Gateway != nil && u.Gateway.GatewayID == b.GatewayID
	if !allowed && (mode == "materialization" || mode == "materialization-manifest") && u.Fences.RestoreFence["freshRuntimeStores"] == true {
		_, err := RestoreAuthority(ctx, db, b, u.UID, slug, now)
		allowed = err == nil
	} else if !allowed && project {
		allowed, err = preparingOwner(ctx, db, b, u, slug)
		if err != nil {
			return false, err
		}
	}
	if allowed && project {
		held, err := importHeld(ctx, db, b.GatewayID, u)
		return !held, err
	}
	return allowed, nil
}

func blobRequest(body recoveryObject, mode, action, slug string, s3 bool) (BlobSignedURLInput, string) {
	mime := stringField(body, "mimeType")
	if mime == "" || len(mime) > 200 || strings.ContainsAny(mime, "\r\n") {
		mime = "application/octet-stream"
	}
	in := BlobSignedURLInput{Action: action}
	prefix := "customers/" + slug + "/"
	project := stringField(body, "projectSlug")
	sha := stringField(body, "sha256")
	size, known := integer(body["size"])
	path := stringField(body, "path")
	switch mode {
	case "manifest", "materialization-manifest":
		if action == "write" {
			cond := stringField(body, "ifGenerationMatch")
			if !blobPrecondition.MatchString(cond) {
				return in, "invalid_generation"
			}
			// Transitional rolling-upgrade compatibility: allow legacy
			// gateway-supervisor pods that omit "size" during pre-stop drain to
			// flush manifests without Content-Length signing. Whenever "size" is
			// supplied, enforce bounds and sign Content-Length.
			if _, specified := body["size"]; specified {
				if !known || size <= 0 || size > maxManifestBytes {
					return in, "invalid_size"
				}
				in.ContentLength = &size
			}
			in.ContentType = "application/json"
			in.IfGenerationMatch = cond
		} else if _, specified := body["projectSlug"]; specified || mode == "materialization-manifest" {
			if !blobProject.MatchString(project) {
				return in, "invalid_project"
			}
			prefix += "projects/" + project + "/"
		}
		in.GCSPath = prefix + ".files/manifest.json"
	case "project":
		checksum := stringField(body, "md5Hash")
		if !blobProject.MatchString(project) || !recoveryHash.MatchString(sha) || !known || size < 0 || size > 512<<20 || !blobMD5.MatchString(checksum) {
			return in, "invalid_project_asset"
		}
		in.GCSPath = prefix + "projects/" + project + "/.objects/" + sha
		in.ContentType = mime
		in.ContentMD5 = checksum
		in.ContentLength = &size
		in.IfGenerationMatch = "0"
	case "materialization":
		_, supplied := body["sha256"]
		if supplied && !recoveryHash.MatchString(sha) || !known || size < 0 || size > 512<<20 || !validBlobRelativePath(path) {
			return in, "invalid_materialization"
		}
		in.GCSPath = prefix + path
		if body["workspace"] != true {
			parts := strings.SplitN(path, "/", 3)
			if len(parts) != 3 || parts[0] != "projects" || !blobProject.MatchString(parts[1]) {
				return in, "invalid_materialization"
			}
			prefix += "projects/" + parts[1] + "/"
		}
		if supplied {
			in.GCSPath = prefix + ".objects/" + sha
		}
	case "generic":
		if !validBlobRelativePath(path) || action == "write" && s3 && strings.SplitN(path, "/", 2)[0] == "projects" {
			return in, "invalid_path"
		}
		in.GCSPath = prefix + path
		if action == "write" {
			if !known || size < 0 || size > 100<<20 {
				return in, "invalid_size"
			}
			in.ContentType = mime
			in.ContentLength = &size
		}
	}
	return in, ""
}

func handleBlobSignedURL(w http.ResponseWriter, r *http.Request, d FleetDeps, action, mode string) {
	body, b, ok := readFleetCall(w, r)
	if !ok {
		return
	}
	slug, _ := body["slug"].(string)
	if !isValidSlug(slug) {
		server.WriteError(w, 400, "invalid_slug")
		return
	}
	now := time.Now
	if d.Now != nil {
		now = d.Now
	}
	ctx := r.Context()
	permitted, err := authorizeBlob(ctx, d.Store, b, slug, mode, body["workspace"] == true, now().UnixMilli())
	if err != nil {
		server.WriteError(w, 503, "store_unavailable")
		return
	}
	if !permitted {
		server.WriteError(w, 403, "forbidden")
		return
	}
	if d.Blobs == nil {
		server.WriteError(w, 503, "blob_store_unavailable")
		return
	}
	_, s3 := d.Blobs.(*S3BlobStore)
	in, invalid := blobRequest(body, mode, action, slug, s3)
	if invalid != "" {
		server.WriteError(w, 400, invalid)
		return
	}
	var materialized recoveryObject
	if mode == "materialization" {
		meta, err := d.Blobs.Metadata(ctx, in.GCSPath)
		if err != nil {
			server.WriteError(w, 502, "blob_metadata_unavailable")
			return
		}
		size, _ := integer(body["size"])
		if meta == nil || !currentBlobVersion(meta) || meta.Size != strconv.FormatInt(size, 10) || !blobMD5.MatchString(meta.MD5Hash) {
			server.WriteError(w, 409, "blob_identity_changed")
			return
		}
		in.Generation = meta.Generation
		materialized = recoveryObject{"generation": meta.Generation, "size": size, "md5Hash": meta.MD5Hash}
	}
	signed, err := d.Blobs.SignedURL(ctx, in, now().Add(5*time.Minute))
	if err != nil || signed == nil {
		server.WriteError(w, 503, "signed_url_failed")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if materialized != nil {
		permitted, err := authorizeBlob(ctx, d.Store, b, slug, mode, body["workspace"] == true, now().UnixMilli())
		if err != nil || !permitted {
			server.WriteError(w, 403, "forbidden")
			return
		}
		materialized["download"] = signed
		server.WriteJSON(w, 200, materialized)
		return
	}
	server.WriteJSON(w, 200, signed)
}
