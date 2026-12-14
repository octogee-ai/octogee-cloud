package brokers

import (
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/publicroutes"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

const authoredExport = "authored-agent-export"

func allowTransferFeature(w http.ResponseWriter, r *http.Request, d AgentImportDeps, o *AgentImportOwnerContext, export bool) bool {
	flag, tag := publicroutes.FlagAgentImport, "agent-import"
	if export {
		flag, tag = publicroutes.FlagAgentExport, "agent-export"
	}
	if d.Features != nil {
		decision := d.Features.Evaluate(r.Context(), flag, publicroutes.FeatureSubject{UID: o.UID, WorkspaceSlug: o.Slug, IsAdmin: o.IsAdmin}, tag)
		switch decision.State {
		case "enabled":
			return true
		case "unavailable":
			server.WriteError(w, 503, "feature_evaluation_unavailable")
			return false
		}
	}
	server.WriteError(w, 404, "feature_unavailable")
	return false
}

func validAgentText(v map[string]any, replace bool) bool {
	if replace && len(v) != 3 {
		return false
	}
	for k, x := range v {
		if k != "name" && k != "persona" && k != "emoji" {
			return false
		}
		if _, ok := x.(string); !ok && (!replace || x != nil) {
			return false
		}
	}
	return true
}

func validImportID(id string) bool {
	return importIDRe.MatchString(id) && !strings.HasPrefix(id, "export-")
}
func importOwned(v map[string]any, o *AgentImportOwnerContext) bool {
	return v["kind"] != authoredExport && v["uid"] == o.UID && v["slug"] == o.Slug
}

func transferRecord(o *AgentImportOwnerContext, id string, body map[string]any, now time.Time) (platformstate.AgentImportRecord, bool) {
	var rec platformstate.AgentImportRecord
	created, err := time.Parse(time.RFC3339Nano, stringValue(body["createdAt"]))
	updated, e := time.Parse(time.RFC3339Nano, stringValue(body["updatedAt"]))
	if err != nil || e != nil || stringValue(body["status"]) == "" || body["id"] != id || body["uid"] != o.UID || body["slug"] != o.Slug {
		return rec, false
	}
	payload := maps.Clone(body)
	delete(payload, "cleanupAt")
	rec = platformstate.AgentImportRecord{UID: o.UID, Slug: &o.Slug, ImportID: id, Kind: "import", Record: payload, Status: stringValue(body["status"]), CreatedAt: created.UnixMilli(), UpdatedAt: updated.UnixMilli()}
	expiry := now.Add(24 * time.Hour).UnixMilli()
	if payload["kind"] == authoredExport {
		rec.Kind = "export"
		expiry = created.Add(25 * time.Hour).UnixMilli()
	} else if payload["importCommit"] != nil {
		commit, ok := payload["importCommit"].(string)
		if !ok {
			return rec, false
		}
		rec.ImportCommit = &commit
		if rec.Status != "rolled_back" {
			expiry = now.Add(8 * 24 * time.Hour).UnixMilli()
		}
	}
	rec.CleanupAt = &expiry
	return rec, true
}

func mountImportRecords(mux *http.ServeMux, d AgentImportDeps) {
	mux.HandleFunc("GET /records/{importId}", func(w http.ResponseWriter, r *http.Request) {
		o, ok := resolveImportOwner(w, r, d)
		if !ok {
			return
		}
		id := r.PathValue("importId")
		latest := id == "latest"
		if latest {
			ptr, err := d.Store.GetAgentImportPointer(r.Context(), o.UID, "latest")
			if err != nil {
				server.WriteError(w, 503, "record_lookup_failed")
				return
			}
			if ptr == nil || ptr.Slug == nil || *ptr.Slug != o.Slug {
				server.WriteJSON(w, 200, nil)
				return
			}
			id = ptr.ImportID
		}
		if !validImportID(id) {
			server.WriteError(w, 404, "not_found")
			return
		}
		rec, err := d.Store.GetAgentImport(r.Context(), o.UID, id)
		if err != nil {
			server.WriteError(w, 503, "record_lookup_failed")
			return
		}
		if rec == nil || !importOwned(rec.Record, o) || rec.Record["id"] != id {
			if latest {
				server.WriteJSON(w, 200, nil)
			} else {
				server.WriteError(w, 404, "not_found")
			}
			return
		}
		server.WriteJSON(w, 200, rec.Record)
	})
	mux.HandleFunc("PUT /records/{importId}", func(w http.ResponseWriter, r *http.Request) {
		o, ok := resolveImportOwner(w, r, d)
		if !ok {
			return
		}
		id := r.PathValue("importId")
		if !validImportID(id) {
			server.WriteError(w, 404, "not_found")
			return
		}
		body, err := server.ReadJSONMap(r)
		now := d.Now()
		rec, valid := transferRecord(o, id, body, now)
		if err != nil || !valid || !importOwned(body, o) {
			server.WriteError(w, 400, "invalid_import_record")
			return
		}
		if d.DB == nil {
			server.WriteError(w, 503, "record_put_failed")
			return
		}
		ctx := r.Context()
		err = d.DB.Transaction(ctx, platformstate.TransactionOptions{Label: "agent-import.record"}, func(tx *platformstate.Store) error {
			if e := tx.Jobs.PutAgentImport(ctx, rec); e != nil {
				return e
			}
			switch rec.Status {
			case "workspace", "identity", "config", "verifying", "complete", "failed", "rolling_back", "rollback_failed", "rolled_back":
				ms := now.UnixMilli()
				return tx.Jobs.PutAgentImportPointer(ctx, o.UID, "latest", platformstate.AgentImportPointer{ImportID: id, Slug: &o.Slug, UpdatedAt: &ms})
			}
			return nil
		})
		if err != nil {
			server.WriteError(w, 503, "record_put_failed")
			return
		}
		w.WriteHeader(204)
	})
	mux.HandleFunc("POST /records/{importId}/abandon", func(w http.ResponseWriter, r *http.Request) {
		o, ok := resolveImportOwner(w, r, d)
		if !ok {
			return
		}
		id := r.PathValue("importId")
		if !validImportID(id) {
			server.WriteError(w, 404, "not_found")
			return
		}
		body, e := server.ReadJSONMap(r)
		at := stringValue(body["updatedAt"])
		if _, err := time.Parse(time.RFC3339Nano, at); e != nil || err != nil || len(at) > 100 || !importOwned(body, o) || body["id"] != id || body["status"] != "abandoned" {
			server.WriteError(w, 400, "invalid_import_record")
			return
		}
		if d.DB == nil {
			server.WriteError(w, 503, "record_put_failed")
			return
		}
		ctx := r.Context()
		var out map[string]any
		missing, conflict := errors.New("not_found"), errors.New("invalid_import_state")
		err := d.DB.Transaction(ctx, platformstate.TransactionOptions{Label: "agent-import.abandon"}, func(tx *platformstate.Store) error {
			stored, err := tx.Jobs.GetAgentImport(ctx, o.UID, id)
			if err != nil {
				return err
			}
			if stored == nil || !importOwned(stored.Record, o) || stored.Record["id"] != id {
				return missing
			}
			if stored.ImportCommit != nil || stored.Record["importCommit"] != nil || !slices.Contains([]string{"previewed", "workspace", "failed", "abandoned"}, stored.Status) {
				return conflict
			}
			ptr, err := tx.Jobs.GetAgentImportPointer(ctx, o.UID, "latest")
			if err != nil {
				return err
			}
			next := maps.Clone(stored.Record)
			delete(next, "error")
			next["status"], next["updatedAt"] = "abandoned", at
			rec, valid := transferRecord(o, id, next, d.Now())
			if !valid {
				return conflict
			}
			if err = tx.Jobs.PutAgentImport(ctx, rec); err != nil {
				return err
			}
			out = rec.Record
			if ptr != nil && ptr.ImportID == id && ptr.Slug != nil && *ptr.Slug == o.Slug {
				return tx.Jobs.DeleteAgentImportPointer(ctx, o.UID, "latest")
			}
			return nil
		})
		switch {
		case errors.Is(err, missing):
			server.WriteError(w, 404, missing.Error())
		case errors.Is(err, conflict):
			server.WriteError(w, 409, conflict.Error())
		case err != nil:
			server.WriteError(w, 503, "record_put_failed")
		default:
			server.WriteJSON(w, 200, out)
		}
	})
}
