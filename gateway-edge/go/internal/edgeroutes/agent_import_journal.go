package edgeroutes

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/workspace"
)

// The edge creates a runtime per request. Serialize by user across those
// runtimes, so an abandon cannot race an apply or its recovery checkpoints.
var activeTransfers sync.Map

func beginImportMutation(uid string) (func(), error) {
	if _, busy := activeTransfers.LoadOrStore(uid, struct{}{}); busy {
		return nil, transferError("workspace_busy", "another agent import is running")
	}
	return func() { activeTransfers.Delete(uid) }, nil
}

type importJournal struct {
	rt            *defaultAgentImportRuntime
	id, uid, slug string
	record        importObject
}

func (rt *defaultAgentImportRuntime) journal(ctx context.Context, id, uid string) (*importJournal, error) {
	if strings.HasPrefix(id, "export-") || uid == "" {
		return nil, transferError("invalid_import_id", "invalid agent import id")
	}
	raw, err := rt.Get(ctx, id, uid)
	if err != nil {
		return nil, err
	}
	rec, _ := toMap(raw)
	slug, _ := rec["slug"].(string)
	if rec["uid"] != uid || rec["id"] != id || !isValidUsername(slug) || rt.authorizedSlug != "" && rt.authorizedSlug != slug {
		return nil, transferError("forbidden", "agent import ownership changed")
	}
	return &importJournal{rt: rt, id: id, uid: uid, slug: slug, record: rec}, nil
}

func importNow() string { return time.Now().UTC().Format(time.RFC3339Nano) }

func (j *importJournal) save(ctx context.Context, status string, fields importObject) error {
	next := maps.Clone(j.record)
	delete(next, "error")
	maps.Copy(next, fields)
	next["updatedAt"] = importNow()
	next["status"] = status
	if err := j.rt.store.jsonPut(ctx, "/records/"+j.id, next); err != nil {
		return err
	}
	j.record = next
	return nil
}

// A broker timeout can follow a committed write. Re-read durable state before
// checkpointing failure and never regress a completed operation.
func (j *importJournal) fail(ctx context.Context, cause error, rollback bool) error {
	recovery, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	latest, err := j.rt.journal(recovery, j.id, j.uid)
	if err != nil {
		return errors.Join(cause, err)
	}
	status, code := "failed", "agent_import_failed"
	if rollback {
		status, code = "rollback_failed", "agent_import_rollback_failed"
	}
	switch latest.record["status"] {
	case "complete":
		if !rollback {
			return cause
		}
	case "rolling_back", "rollback_failed":
		if !rollback {
			return cause
		}
	case "rolled_back", "abandoned":
		return cause
	}
	var e *AgentImportError
	if errors.As(cause, &e) {
		code = e.Code
	}
	// Persist only the error class. Git, HTTP and RPC errors can include private workspace details.
	return errors.Join(cause, latest.save(recovery, status, importObject{"error": importObject{"code": code, "message": "agent import stopped at a recovery checkpoint"}}))
}

func (j *importJournal) deleteBlobs(ctx context.Context) error {
	_, err := j.rt.store.jsonRequest(ctx, http.MethodDelete, "/blobs/"+j.id, nil, nil)
	return err
}

func (j *importJournal) storeBlob(ctx context.Context, path string, data []byte, mime string) (importObject, error) {
	if !workspace.IsManifestPath(path) {
		return nil, transferError("invalid_platform_manifest", "binary path cannot be restored")
	}
	raw, err := j.rt.store.jsonRequest(ctx, http.MethodPut, "/blobs/"+j.id+"?path="+url.QueryEscape(path), map[string]string{"content-type": "application/octet-stream", "x-agent-import-mime": mime}, data)
	if err != nil {
		return nil, err
	}
	entry, _ := toMap(raw)
	_, sizeOK := jsonInt(entry["size"], int64(len(data)), int64(len(data)))
	digest := strings.TrimPrefix(sha256Prefixed(data), "sha256:")
	_, timeOK := nonBlankExactString(entry["uploadedAt"])
	if entry["type"] != "blob" || entry["sha256"] != digest || entry["gcsPath"] != "customers/"+j.slug+"/.objects/"+digest || !timeOK || !sizeOK || entry["mimeType"] != mime {
		return nil, errors.New("invalid agent import blob receipt")
	}
	return entry, nil
}

func (j *importJournal) updateIdentity(ctx context.Context, method string, identity importObject) error {
	b, err := json.Marshal(identity)
	if err != nil {
		return err
	}
	_, err = j.rt.store.jsonRequest(ctx, method, "/identity", map[string]string{"content-type": "application/json"}, b)
	return err
}

func validIdentitySnapshot(value any) bool {
	identity, _ := toMap(value)
	if len(identity) != 3 {
		return false
	}
	for _, field := range []string{"name", "emoji", "persona"} {
		v, exists := identity[field]
		if _, ok := v.(string); !exists || (!ok && v != nil) {
			return false
		}
	}
	return true
}

func (j *importJournal) addWarning(warning string) []any {
	warnings, _ := j.record["warnings"].([]any)
	if slices.Contains(warnings, any(warning)) {
		return warnings
	}
	return append(slices.Clone(warnings), warning)
}

func (rt *defaultAgentImportRuntime) Apply(ctx context.Context, id, uid, hash string, policy importObject) (any, error) {
	done, err := beginImportMutation(uid)
	if err != nil {
		return nil, err
	}
	defer done()
	j, err := rt.journal(ctx, id, uid)
	if err != nil {
		return nil, err
	}
	switch j.record["status"] {
	case "complete":
		if !validImportCommit(j.record["importCommit"]) {
			return nil, transferError("invalid_import_state", "completed import has no workspace receipt")
		}
		return j.record, nil
	case "previewed", "workspace", "identity", "config", "verifying", "failed":
	default:
		return nil, transferError("invalid_import_state", "cannot apply import in its current state")
	}
	if hash == "" || j.record["approvalHash"] != hash {
		return nil, transferError("approval_mismatch", "approval hash does not match the preview")
	}
	raw, err := rt.store.jsonRequest(ctx, http.MethodGet, "/plans/"+id, nil, nil)
	if err != nil {
		return nil, err
	}
	plan, _ := toMap(raw)
	if err := checkImportApproval(j.record, plan, uid, hash, policy); err != nil {
		return nil, err
	}
	cfg, _ := toMap(plan["config"])
	required, _ := toMap(cfg["workspaceRuntimePatch"])
	_, prefsOK := toMap(cfg["runtimePatch"])
	_, identityOK := toMap(cfg["identity"])
	preserve, policyOK := policy["preserveConvergedContextFiles"].(bool)
	if plan["slug"] != j.slug || !validImportCommit(plan["destinationHead"]) || plan["destinationHead"] != j.record["destinationHead"] || !identityOK || !prefsOK || !policyOK || required["skipBootstrap"] != !preserve {
		return nil, transferError("import_plan_missing", "approved import plan is incomplete, preview again")
	}
	if err := j.applyWorkspace(ctx, plan, policy); err != nil {
		return nil, j.fail(ctx, err, false)
	}
	if err := j.applySettings(ctx, cfg, rt.configWriter(j.slug)); err != nil {
		return nil, j.fail(ctx, err, false)
	}
	if err := j.save(ctx, "complete", importObject{"completedAt": importNow()}); err != nil {
		return nil, j.fail(ctx, err, false)
	}
	if _, err := rt.store.jsonRequest(ctx, http.MethodDelete, "/staging/"+id, nil, nil); err != nil {
		if err := j.save(ctx, "complete", importObject{"warnings": j.addWarning("staging_cleanup_pending")}); err != nil {
			return nil, err
		}
	}
	return j.record, nil
}

func validImportCommit(value any) bool {
	sha, _ := value.(string)
	return gitSHARe.MatchString(sha)
}

func (j *importJournal) applyWorkspace(ctx context.Context, plan, policy importObject) error {
	if j.record["importCommit"] != nil {
		if !validImportCommit(j.record["importCommit"]) {
			return transferError("invalid_import_state", "invalid workspace receipt")
		}
		return nil
	}
	source, err := j.rt.prepareImportSource(ctx, plan, j.id)
	if err != nil {
		return err
	}
	defer source.cleanup()
	target, _, clean, err := readWorkspaceStateForImport(ctx, j.slug, j.rt.getenv)
	if err != nil {
		return err
	}
	if !clean {
		return transferError("destination_changed", "Octogee workspace changed after preview")
	}
	if err := j.save(ctx, "workspace", nil); err != nil {
		return err
	}
	commit, _, err := applyImportRepository(ctx, importRepositoryOptions{Remote: j.rt.remote,
		SourceDir: source.repoDir, SourceHead: source.head, TargetDir: target, DestinationHead: plan["destinationHead"].(string),
		ImportID: j.id, Slug: j.slug, WorkspacePolicy: policy, StoreBlob: j.storeBlob, CleanupBlobs: j.deleteBlobs,
	})
	if err != nil {
		return err
	}
	if !validImportCommit(commit) {
		return transferError("invalid_import_state", "missing workspace receipt")
	}
	return j.save(ctx, "workspace", importObject{"importCommit": commit})
}

func (j *importJournal) applySettings(ctx context.Context, cfg importObject, w importConfigWriter) error {
	if j.record["previousIdentity"] == nil {
		previous, err := j.rt.store.jsonRequest(ctx, http.MethodGet, "/identity", nil, nil)
		if err != nil {
			return err
		}
		if !validIdentitySnapshot(previous) {
			return errors.New("invalid agent identity snapshot")
		}
		if err := j.save(ctx, "identity", importObject{"previousIdentity": previous}); err != nil {
			return err
		}
	}
	if !validIdentitySnapshot(j.record["previousIdentity"]) {
		return errors.New("missing agent identity checkpoint")
	}
	identity, _ := toMap(cfg["identity"])
	if err := j.updateIdentity(ctx, http.MethodPatch, identity); err != nil {
		return err
	}
	if err := j.save(ctx, "config", nil); err != nil {
		return err
	}
	checkpoint := func(reverse importObject) error {
		// On retry the first observed values still own rollback.
		previous, _ := toMap(j.record["previousRuntime"])
		original := maps.Clone(reverse)
		maps.Copy(original, previous)
		return j.save(ctx, "config", importObject{"previousRuntime": original})
	}
	required, _ := toMap(cfg["workspaceRuntimePatch"])
	if _, err := w.patch(ctx, required, importWorkspacePolicy, checkpoint); err != nil {
		return err
	}
	preferences, _ := toMap(cfg["runtimePatch"])
	outcome, err := w.patch(ctx, preferences, importPreference, checkpoint)
	if err != nil {
		return err
	}
	patch := importObject{"configOutcome": outcome}
	if outcome == "unchanged" {
		patch["configOutcome"] = cfg["effectiveOutcome"]
	}
	if outcome == "safe_baseline" {
		patch["warnings"] = j.addWarning("config_delta_rejected")
	}
	return j.save(ctx, "verifying", patch)
}

func (rt *defaultAgentImportRuntime) Rollback(ctx context.Context, id, uid string) (any, error) {
	done, err := beginImportMutation(uid)
	if err != nil {
		return nil, err
	}
	defer done()
	j, err := rt.journal(ctx, id, uid)
	if err != nil {
		return nil, err
	}
	switch j.record["status"] {
	case "rolled_back":
		if !validImportCommit(j.record["rollbackCommit"]) {
			return nil, transferError("invalid_import_state", "rollback has no workspace receipt")
		}
		return j.record, nil
	case "workspace", "identity", "config", "verifying", "complete", "failed", "rolling_back", "rollback_failed":
	default:
		return nil, transferError("rollback_window_closed", "import has no workspace change to restore")
	}
	anchor := j.record["completedAt"]
	if anchor == nil {
		anchor = j.record["createdAt"]
	}
	timestamp, _ := anchor.(string)
	start, err := time.Parse(time.RFC3339Nano, timestamp)
	if err != nil || time.Since(start) > 7*24*time.Hour || !validImportCommit(j.record["importCommit"]) || !validImportCommit(j.record["destinationHead"]) {
		return nil, transferError("rollback_window_closed", "rollback requires an applied workspace within seven days")
	}
	if err := j.restore(ctx, rt.configWriter(j.slug)); err != nil {
		return nil, j.fail(ctx, err, true)
	}
	return j.record, nil
}

func (j *importJournal) restore(ctx context.Context, w importConfigWriter) error {
	if j.record["rollbackCommit"] == nil {
		target, _, _, err := readWorkspaceStateForImport(ctx, j.slug, j.rt.getenv)
		if err != nil {
			return err
		}
		commit, err := rollbackImportRepository(ctx, importRepositoryOptions{Remote: j.rt.remote, TargetDir: target, ImportCommit: j.record["importCommit"].(string), DestinationHead: j.record["destinationHead"].(string), ImportID: j.id, Slug: j.slug})
		if err != nil {
			return err
		}
		if !validImportCommit(commit) {
			return transferError("invalid_import_state", "missing rollback receipt")
		}
		if err := j.save(ctx, "rolling_back", importObject{"rollbackCommit": commit}); err != nil {
			return err
		}
	}
	if !validImportCommit(j.record["rollbackCommit"]) {
		return transferError("invalid_import_state", "invalid rollback receipt")
	}
	if previous := j.record["previousIdentity"]; previous != nil {
		if !validIdentitySnapshot(previous) {
			return errors.New("invalid identity checkpoint")
		}
		if err := j.updateIdentity(ctx, http.MethodPut, previous.(importObject)); err != nil {
			return err
		}
	}
	if previous := j.record["previousRuntime"]; previous != nil {
		patch, ok := toMap(previous)
		if !ok {
			return errors.New("invalid runtime checkpoint")
		}
		if _, err := w.patch(ctx, patch, restoreImport, nil); err != nil {
			return err
		}
	}
	if err := j.deleteBlobs(ctx); err != nil {
		return err
	}
	return j.save(ctx, "rolled_back", nil)
}
