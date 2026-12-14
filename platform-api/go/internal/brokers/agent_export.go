package brokers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

var errExportUnavailable = errors.New("export_not_available")
var exportCommit = regexp.MustCompile("^[a-f0-9]{40}$")
var exportProject = regexp.MustCompile("^[a-z0-9]{1,16}$")

func exportProjectReady(p *platformstate.WorkspaceProject, o *AgentImportOwnerContext) bool {
	return p != nil && p.OwnerUID == o.UID && p.WorkspaceSlug == o.Slug && p.ArchivedAt == nil && (p.Archived == nil || !*p.Archived) && (p.CommercialLifecycleStatus == nil || *p.CommercialLifecycleStatus != "archived") && (p.CheckoutEnabled == nil || *p.CheckoutEnabled) && (p.ProvisioningState == nil || *p.ProvisioningState == "active") && (p.PendingDeletion == nil || !*p.PendingDeletion)
}

// Resolve every source authority in the same serializable snapshot as its journal write.
func authorizeExport(ctx context.Context, tx *platformstate.Store, o *AgentImportOwnerContext, id string) (map[string]any, error) {
	var project any
	prefix := "octogee-" + o.Slug
	if id != prefix+"-coach" {
		pid := strings.TrimSuffix(strings.TrimPrefix(id, prefix+"-proj-"), "-coach")
		if !exportProject.MatchString(pid) || id != prefix+"-proj-"+pid+"-coach" {
			return nil, errExportUnavailable
		}
		p, err := tx.Workspaces.GetProject(ctx, o.Slug, pid)
		if err != nil {
			return nil, err
		}
		if !exportProjectReady(p, o) {
			return nil, errExportUnavailable
		}
		project = pid
	}
	u, err := tx.Users.Get(ctx, o.UID)
	if err != nil {
		return nil, err
	}
	if !userAllowsInteractive(u) || u.Gateway == nil || u.Gateway.GatewayID != o.GatewayID || u.Slug == nil || *u.Slug != o.Slug || u.OpenClaw.Status != "complete" || u.Fences.RestoreFence != nil || u.Fences.SourceTransferFence != nil || u.Fences.Migration != nil || u.Fences.ComputerRecovery != nil {
		return nil, errExportUnavailable
	}
	ws, err := tx.Workspaces.Get(ctx, o.Slug)
	if err != nil {
		return nil, err
	}
	if ws == nil || ws.OwnerUID != o.UID || ws.OwnerActive != nil && !*ws.OwnerActive {
		return nil, errExportUnavailable
	}
	a, err := tx.Gateways.GetAssignment(ctx, o.GatewayID, o.UID)
	if err != nil {
		return nil, err
	}
	if a == nil || a.State != "serving" || a.Slug != o.Slug || a.GatewayID != o.GatewayID || a.Epoch < 0 || a.Epoch >= 1<<53 {
		return nil, errExportUnavailable
	}
	root, err := tx.Gateways.GetRoot(ctx, o.GatewayID)
	if err != nil {
		return nil, err
	}
	live, err := tx.FleetRegistry.Get(ctx, o.GatewayID)
	if err != nil {
		return nil, err
	}
	if root == nil || root.DesiredStatus != "running" || root.RetirementClaim != nil || root.RuntimeRestartFence != nil || live == nil || live.Lifecycle != "serving" {
		return nil, errExportUnavailable
	}
	return map[string]any{"uid": o.UID, "slug": o.Slug, "gatewayId": o.GatewayID, "epoch": a.Epoch, "agentId": id, "project": project}, nil
}

func exportOwned(o *AgentImportOwnerContext, id string, rec *platformstate.AgentImportRecord) bool {
	return rec != nil && rec.Kind == "export" && rec.Record["kind"] == authoredExport && rec.Record["uid"] == o.UID && rec.Record["slug"] == o.Slug && rec.Record["id"] == id
}

// The edge canonicalizes JSON objects by sorted key and leaves array order intact.
func approvalHash(body map[string]any) string {
	subset := map[string]any{}
	for _, k := range []string{"kind", "id", "uid", "slug", "gatewayId", "source", "destination", "changes", "sourceDigest", "assetIdentity", "createdAt"} {
		v, ok := body[k]
		if !ok {
			return ""
		}
		subset[k] = v
	}
	raw, err := json.Marshal(subset)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func storeExport(ctx context.Context, tx *platformstate.Store, o *AgentImportOwnerContext, rec platformstate.AgentImportRecord) error {
	key, v := rec.ImportID, rec.Record
	old, err := tx.Jobs.GetAgentImport(ctx, o.UID, key)
	if err != nil {
		return err
	}
	if old != nil && (!exportOwned(o, key, old) || old.Record["approvalHash"] != v["approvalHash"] || old.Status == "complete" && rec.Status != "complete" || old.Record["expectedCommit"] != nil && old.Record["expectedCommit"] != v["expectedCommit"]) {
		return errExportUnavailable
	}
	commit := stringValue(v["expectedCommit"])
	switch rec.Status {
	case "complete":
		if old == nil || old.Status != "publishing" && old.Status != "complete" || !exportCommit.MatchString(commit) || old.Record["expectedCommit"] != commit {
			return errExportUnavailable
		}
		dest, _ := old.Record["destination"].(map[string]any)
		owner, repo := stringValue(dest["owner"]), stringValue(dest["repo"])
		if !githubOwnerRe.MatchString(owner) || !githubRepoRe.MatchString(repo) || repo == "." || repo == ".." {
			return errExportUnavailable
		}
		rec.Record = maps.Clone(old.Record)
		rec.Record["updatedAt"], rec.Record["status"] = v["updatedAt"], "complete"
		rec.Record["commitUrl"] = "https://github.com/" + owner + "/" + repo + "/commit/" + commit
	case "previewed", "publishing":
		if rec.Status == "publishing" && (old == nil || !exportCommit.MatchString(commit)) || rec.Status == "previewed" && v["expectedCommit"] != nil {
			return errExportUnavailable
		}
		src, _ := v["source"].(map[string]any)
		current, err := authorizeExport(ctx, tx, o, stringValue(src["agentId"]))
		if err != nil {
			return err
		}
		a, _ := json.Marshal(src)
		b, _ := json.Marshal(current)
		if string(a) != string(b) || v["gatewayId"] != o.GatewayID {
			return errExportUnavailable
		}
	default:
		return errExportUnavailable
	}
	if err = tx.Jobs.PutAgentImport(ctx, rec); err != nil {
		return err
	}
	return tx.Jobs.PutAgentImportPointer(ctx, o.UID, "export-latest", platformstate.AgentImportPointer{ImportID: key})
}

const exportTransferLimit = 5 * time.Minute

func exportError(w http.ResponseWriter, err error) {
	if errors.Is(err, errExportUnavailable) {
		server.WriteError(w, 409, errExportUnavailable.Error())
		return
	}
	server.WriteError(w, 503, "export_store_unavailable")
}

func mountExports(mux *http.ServeMux, d AgentImportDeps) {
	type handler func(http.ResponseWriter, *http.Request, *AgentImportOwnerContext)
	mount := func(route string, fn handler) {
		mux.HandleFunc(route, func(w http.ResponseWriter, r *http.Request) {
			o, ok := resolveImportOwner(w, r, d)
			if !ok {
				return
			}
			if d.DB == nil {
				server.WriteError(w, 503, "export_store_unavailable")
				return
			}
			fn(w, r, o)
		})
	}
	mount("POST /exports/authorize", func(w http.ResponseWriter, r *http.Request, o *AgentImportOwnerContext) {
		body, err := server.ReadJSONMap(r)
		if err != nil {
			exportError(w, errExportUnavailable)
			return
		}
		var out map[string]any
		err = d.DB.Transaction(r.Context(), platformstate.TransactionOptions{Label: "agent-export.authorize", ReadOnly: true}, func(tx *platformstate.Store) error {
			var err error
			out, err = authorizeExport(r.Context(), tx, o, stringValue(body["agentId"]))
			return err
		})
		if err != nil {
			exportError(w, err)
			return
		}
		server.WriteJSON(w, 200, out)
	})
	mount("GET /exports/agents", func(w http.ResponseWriter, r *http.Request, o *AgentImportOwnerContext) {
		ctx := r.Context()
		agent := "octogee-" + o.Slug + "-coach"
		var projects []platformstate.WorkspaceProject
		err := d.DB.Transaction(ctx, platformstate.TransactionOptions{Label: "agent-export.agents", ReadOnly: true}, func(tx *platformstate.Store) error {
			if _, err := authorizeExport(ctx, tx, o, agent); err != nil {
				return err
			}
			var err error
			projects, err = tx.Workspaces.ListProjects(ctx, o.Slug)
			return err
		})
		if err != nil {
			exportError(w, err)
			return
		}
		label := "Private coach"
		if d.ReadIdentity != nil {
			ident, err := d.ReadIdentity(ctx, o.UID)
			if err != nil {
				exportError(w, err)
				return
			}
			if s := stringValue(ident["name"]); s != "" {
				label = s
			}
		}
		agents := []map[string]string{{"id": agent, "label": label}}
		for _, p := range projects {
			if exportProjectReady(&p, o) {
				agents = append(agents, map[string]string{"id": "octogee-" + o.Slug + "-proj-" + p.ProjectSlug + "-coach", "label": p.ProjectSlug})
			}
		}
		server.WriteJSON(w, 200, map[string]any{"agents": agents})
	})
	mount("PUT /exports/records/{id}", func(w http.ResponseWriter, r *http.Request, o *AgentImportOwnerContext) {
		id := r.PathValue("id")
		b, err := server.ReadJSONMap(r)
		rec, ok := transferRecord(o, id, b, d.Now())
		if err != nil || !ok || !exportIDRe.MatchString(id) || !exportOwned(o, id, &rec) || stringValue(b["approvalHash"]) == "" || b["approvalHash"] != approvalHash(b) {
			exportError(w, errExportUnavailable)
			return
		}
		err = d.DB.Transaction(r.Context(), platformstate.TransactionOptions{Label: "agent-export.record"}, func(tx *platformstate.Store) error { return storeExport(r.Context(), tx, o, rec) })
		if err != nil {
			exportError(w, err)
			return
		}
		w.WriteHeader(204)
	})
	mount("GET /exports/records/{id}", func(w http.ResponseWriter, r *http.Request, o *AgentImportOwnerContext) {
		id := r.PathValue("id")
		if id == "latest" {
			ptr, err := d.DB.Jobs.GetAgentImportPointer(r.Context(), o.UID, "export-latest")
			if err != nil {
				exportError(w, err)
				return
			}
			if ptr == nil {
				server.WriteJSON(w, 200, nil)
				return
			}
			id = ptr.ImportID
		}
		if !exportIDRe.MatchString(id) {
			exportError(w, errExportUnavailable)
			return
		}
		rec, err := d.DB.Jobs.GetAgentImport(r.Context(), o.UID, id)
		if err != nil {
			exportError(w, err)
			return
		}
		if !exportOwned(o, id, rec) {
			server.WriteJSON(w, 200, nil)
			return
		}
		server.WriteJSON(w, 200, rec.Record)
	})
	snapshot := func(w http.ResponseWriter, r *http.Request, o *AgentImportOwnerContext) {
		id := r.PathValue("id")
		if !exportIDRe.MatchString(id) || d.Blobs == nil {
			exportError(w, errExportUnavailable)
			return
		}
		rec, err := d.DB.Jobs.GetAgentImport(r.Context(), o.UID, id)
		if err != nil {
			exportError(w, err)
			return
		}
		if !exportOwned(o, id, rec) {
			exportError(w, errExportUnavailable)
			return
		}
		blobs, ok := d.Blobs.(fleetbroker.BlobStreamStore)
		if !ok {
			server.WriteError(w, 503, "export_store_unavailable")
			return
		}
		path := "agent-imports/" + o.UID + "/" + id + "/export.json"
		deadline := time.Now().Add(exportTransferLimit)
		ctl := http.NewResponseController(w)
		if ctl.SetReadDeadline(deadline) != nil || ctl.SetWriteDeadline(deadline) != nil {
			server.WriteError(w, 503, "export_store_unavailable")
			return
		}
		ctx, cancel := context.WithDeadline(r.Context(), deadline)
		defer cancel()
		if r.Method == "PUT" {
			size := r.ContentLength
			if rec.Status != "previewed" || !strings.HasPrefix(r.Header.Get("Content-Type"), "application/octet-stream") || size <= 0 || size > server.HugeExportBodyBytes {
				exportError(w, errExportUnavailable)
				return
			}
			if blobs.SaveStream(ctx, path, http.MaxBytesReader(w, r.Body, size), size, "application/json", "0") != nil {
				exportError(w, errExportUnavailable)
				return
			}
			w.WriteHeader(204)
			return
		}
		body, size, err := blobs.OpenStream(ctx, path)
		if err != nil {
			server.WriteError(w, 404, "not_found")
			return
		}
		defer body.Close()
		w.Header().Set("Content-Type", "application/json")
		if size >= 0 {
			w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
		}
		if _, err := io.Copy(w, body); err != nil {
			panic(http.ErrAbortHandler)
		}
	}
	mount("GET /exports/snapshots/{id}", snapshot)
	mount("PUT /exports/snapshots/{id}", snapshot)
}
