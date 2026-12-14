package internalroutes

import (
	"context"
	"net/http"
	"regexp"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

const AgentImportReapBatch = 100

var (
	importIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,160}$`)
	commitRe   = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

type AgentImportReaperStore interface {
	ListExpiredAgentImports(ctx context.Context, nowMs int64, limit int) ([]platformstate.AgentImportRecord, error)
	DeleteAgentImport(ctx context.Context, uid, importID string) error
}

type AgentImportReaperDeps struct {
	Store            AgentImportReaperStore
	Blobs            fleetbroker.BlobStore
	DeleteExportBlob func(ctx context.Context, prefix string) error
	BearerToken      string
	Logger           *servicelogger.Logger
	Now              func() time.Time
}

func ownsUserBlobs(rec platformstate.AgentImportRecord) bool {
	return rec.Kind != "export" && (rec.ImportCommit == nil || rec.Status == "rolled_back")
}

func validReapRecord(rec platformstate.AgentImportRecord) bool {
	if rec.UID == "" || !importIDRe.MatchString(rec.ImportID) || rec.Slug == nil {
		return false
	}
	slug := *rec.Slug
	if len(slug) < 2 || len(slug) > 24 || !validUsernameRe.MatchString(slug) {
		return false
	}
	if rec.ImportCommit != nil && !commitRe.MatchString(*rec.ImportCommit) {
		return false
	}
	return true
}

func NewAgentImportReaperHandler(deps AgentImportReaperDeps) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /", func(w http.ResponseWriter, r *http.Request) {
		presented := middleware.ExtractBearerToken(r)
		if deps.BearerToken == "" || !middleware.ConstantTimeBearerEquals(presented, deps.BearerToken) {
			server.WriteError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		nowMs := time.Now().UnixMilli()
		if deps.Now != nil {
			nowMs = deps.Now().UnixMilli()
		}
		expired, err := deps.Store.ListExpiredAgentImports(r.Context(), nowMs, AgentImportReapBatch)
		if err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "reaper_store_failed")
			return
		}
		for _, rec := range expired {
			if !validReapRecord(rec) {
				server.WriteError(w, http.StatusInternalServerError, "invalid_expired_record")
				return
			}
			prefix := "agent-imports/" + rec.UID + "/" + rec.ImportID + "/"
			if rec.Kind == "export" && deps.DeleteExportBlob != nil {
				if err := deps.DeleteExportBlob(r.Context(), prefix); err != nil {
					server.WriteError(w, http.StatusServiceUnavailable, "export_blob_delete_failed")
					return
				}
			} else if deps.Blobs != nil {
				if err := deps.Blobs.DeletePrefix(r.Context(), prefix); err != nil {
					server.WriteError(w, http.StatusServiceUnavailable, "blob_delete_failed")
					return
				}
			}
			if deps.Blobs == nil && (rec.Kind != "export" || deps.DeleteExportBlob == nil) {
				server.WriteError(w, 503, "blob_store_unavailable")
				return
			}
			if ownsUserBlobs(rec) {
				if err := deps.Blobs.DeletePrefix(r.Context(), "customers/"+*rec.Slug+"/agent-imports/"+rec.ImportID+"/"); err != nil {
					server.WriteError(w, http.StatusServiceUnavailable, "user_blob_delete_failed")
					return
				}
			}
			if err := deps.Store.DeleteAgentImport(r.Context(), rec.UID, rec.ImportID); err != nil {
				server.WriteError(w, http.StatusServiceUnavailable, "record_delete_failed")
				return
			}
		}
		if deps.Logger != nil {
			deps.Logger.InfoContext(r.Context(), "reaped expired agent imports", servicelogger.Fields{"cleaned": len(expired)})
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"cleaned": len(expired),
			"more":    len(expired) == AgentImportReapBatch,
		})
	})
	return mux
}
