package fleetbroker

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

func registerProvisioningRoutes(mux *http.ServeMux, deps FleetDeps) {
	for _, path := range []string{"/set-provisioning-status", "/set-repo-url", "/set-agent-ids", "/set-toolchain-status", "/mounted", "/runtime-reset-ack", "/project-agent-readiness", "/provisioned", "/provisioning-readiness", "/provision-mattermost", "/set-mattermost-fields", "/git-key", "/git-key/release", "/reconcile-error", "/clear-reconcile-error"} {
		mux.HandleFunc("POST "+path, func(w http.ResponseWriter, r *http.Request) {
			body, b, ok := readFleetCall(w, r)
			if !ok {
				return
			}
			if path == "/git-key/release" || path == "/reconcile-error" || path == "/clear-reconcile-error" {
				handleProvisioningSlug(w, r.Context(), deps, path, b.GatewayID, body)
				return
			}
			u, status, code := requireOwnedGatewayUser(r.Context(), deps, b, stringField(body, "uid"))
			if u == nil {
				server.WriteError(w, status, code)
				return
			}
			handleProvisioningUser(w, r.Context(), deps, path, u, body)
		})
	}
}

func requireOwnedGatewayUser(ctx context.Context, deps FleetDeps, bound middleware.BoundTenant, uid string) (*platformstate.PlatformUserRecord, int, string) {
	if !isSafeDocID(uid) {
		return nil, 400, "uid_required"
	}
	u, err := deps.Store.GetUser(ctx, uid)
	if err != nil {
		return nil, 503, "store_unavailable"
	}
	if u == nil || u.Gateway == nil || u.Gateway.GatewayID != bound.GatewayID {
		return nil, 403, "forbidden"
	}
	return u, 200, ""
}

func writeProvisioningResult(w http.ResponseWriter, err error) {
	if errors.Is(err, platformstate.ErrProjectOwnerMoving) {
		server.WriteError(w, 409, "owner_moving")
		return
	}
	if errors.Is(err, errResetChanged) {
		server.WriteError(w, 409, "runtime_reset_fence_changed")
		return
	}
	if errors.Is(err, errStaleReadiness) {
		server.WriteError(w, 409, "stale_project_agent_readiness")
		return
	}
	if err != nil {
		server.WriteError(w, 502, "broker_error")
		return
	}
	w.WriteHeader(204)
}

func handleProvisioningSlug(w http.ResponseWriter, ctx context.Context, deps FleetDeps, path, gw string, body map[string]any) {
	slug, _ := body["slug"].(string)
	if !isValidSlug(slug) {
		server.WriteError(w, 400, "invalid_slug")
		return
	}
	if path == "/git-key/release" {
		if deps.ProvisioningService == nil {
			server.WriteError(w, 409, "provisioning_service_not_configured")
			return
		}
		w.WriteHeader(204)
		return
	}
	u, err := deps.Store.FindUserBySlug(ctx, slug)
	if err != nil {
		writeProvisioningResult(w, err)
		return
	}
	if u == nil || u.Gateway == nil || u.Gateway.GatewayID != gw {
		server.WriteError(w, 403, "forbidden")
		return
	}
	if path == "/clear-reconcile-error" {
		err = deps.Store.PatchGatewayRoot(ctx, gw, map[string]any{"lastError": nil}, &platformstate.GatewayRootFence{LastErrorSlug: &slug})
		if _, ok := errors.AsType[*platformstate.FenceMismatchError](err); ok {
			err = nil
		}
		if _, ok := errors.AsType[*platformstate.MissingRecordError](err); ok {
			err = nil
		}
		writeProvisioningResult(w, err)
		return
	}
	msg, _ := body["message"].(string)
	if msg == "" {
		server.WriteError(w, 400, "invalid_message")
		return
	}
	if chars := []rune(msg); len(chars) > 2000 {
		msg = string(chars[:2000])
	}
	root, err := deps.Store.GetGatewayRoot(ctx, gw)
	if err != nil {
		writeProvisioningResult(w, err)
		return
	}
	now := time.Now
	if deps.Now != nil {
		now = deps.Now
	}
	if root != nil && root.LastError != nil && str(root.LastError.Slug) == slug && root.LastError.Message == msg && now().UnixMilli()-root.LastError.At < 60000 {
		w.WriteHeader(204)
		return
	}
	writeProvisioningResult(w, deps.Store.PatchGatewayRoot(ctx, gw, map[string]any{"lastError": map[string]any{"slug": slug, "message": msg, "at": platformstate.ServerNowMarker}}, nil))
}

func handleProvisioningUser(w http.ResponseWriter, ctx context.Context, deps FleetDeps, path string, u *platformstate.PlatformUserRecord, body map[string]any) {
	store, uid := deps.Store, u.UID
	patch := map[string]any{}
	status, _ := body["status"].(string)
	switch path {
	case "/mounted":
		mounted, ok := body["mounted"].(bool)
		if !ok {
			server.WriteError(w, 400, "invalid_mounted")
			return
		}
		patch["openclaw"] = map[string]any{"mounted": mounted}
	case "/set-provisioning-status":
		if status != "provisioning" && status != "complete" {
			server.WriteError(w, 400, "invalid_status")
			return
		}
		patch["openclaw"] = map[string]any{"status": status}
		if status == "provisioning" {
			status = "in_progress"
		}
		patch["provisioning"] = map[string]any{"status": status}
	case "/set-repo-url":
		url, _ := body["repoUrl"].(string)
		if url == "" || len(url) > 2048 {
			server.WriteError(w, 400, "invalid_repo_url")
			return
		}
		patch["provisioning"] = map[string]any{"gitRepoUrl": url, "gitCreatedAt": platformstate.ServerNowMarker}
	case "/set-agent-ids":
		ids, ok := stringList(body["agentIds"])
		if !ok {
			server.WriteError(w, 400, "invalid_agent_ids")
			return
		}
		if len(ids) == 0 {
			w.WriteHeader(204)
			return
		}
		writeProvisioningResult(w, store.AddAgents(ctx, uid, ids))
		return
	case "/set-toolchain-status":
		switch status {
		case "pending", "downloading", "verifying", "ready", "failed":
		default:
			server.WriteError(w, 400, "invalid_status")
			return
		}
		tool := map[string]any{}
		maps.Copy(tool, u.OpenClaw.Toolchain)
		tool["status"], tool["updatedAt"] = status, platformstate.ServerNowMarker
		patch["openclaw"] = map[string]any{"toolchain": tool}
	case "/runtime-reset-ack":
		generation, ok := integer(body["generation"])
		op := stringField(body, "operationId")
		if !ok || generation < 0 || op == "" {
			server.WriteError(w, 400, "invalid_runtime_reset_ack")
			return
		}
		writeProvisioningResult(w, ackRuntimeReset(ctx, store, u, op, generation))
		return
	case "/project-agent-readiness":
		reports := parseAgentReports(body["projects"])
		if len(reports) == 0 {
			server.WriteError(w, 400, "invalid_project_agent_readiness")
			return
		}
		err := acceptAgentReports(ctx, store, u, reports)
		if err == nil && deps.OnProjectReady != nil {
			for _, report := range reports {
				if err = deps.OnProjectReady(ctx, uid, str(u.Slug), report.project); err != nil {
					break
				}
			}
		}
		writeProvisioningResult(w, err)
		return
	case "/provisioned":
		first, ok := body["first"].(bool)
		if !ok {
			server.WriteError(w, 400, "invalid_first")
			return
		}
		var err error
		if deps.OnUserProvisioned != nil {
			err = deps.OnUserProvisioned(ctx, u, first)
		}
		writeProvisioningResult(w, err)
		return
	default:
		if path == "/set-mattermost-fields" && asObject(body["mmUpdate"]) == nil {
			server.WriteError(w, 400, "invalid_mm_update")
			return
		}
		if deps.ProvisioningService == nil {
			server.WriteError(w, 409, "provisioning_service_not_configured")
			return
		}
		if path == "/git-key" {
			w.WriteHeader(204)
			return
		}
		deps.ProvisioningService.respond(ctx, w, path, store, u)
		return
	}
	writeProvisioningResult(w, store.PatchUser(ctx, uid, patch, &platformstate.UserFence{Revision: u.Revision, HasGatewayID: true, GatewayID: &u.Gateway.GatewayID}))
}

func stringList(v any) ([]string, bool) {
	vals, ok := v.([]any)
	if !ok {
		return nil, false
	}
	ids := make([]string, len(vals))
	for i, raw := range vals {
		id, ok := raw.(string)
		if !ok || id == "" {
			return nil, false
		}
		ids[i] = id
	}
	return ids, true
}

var errResetChanged = errors.New("runtime reset changed")

func ackRuntimeReset(ctx context.Context, store FleetBrokerStore, u *platformstate.PlatformUserRecord, op string, generation int64) error {
	gw, uid := u.Gateway.GatewayID, u.UID
	return store.Transaction(ctx, "fleet-broker.runtime-reset-ack", func(tx FleetBrokerStore) error {
		user, err := tx.GetUser(ctx, uid)
		if err != nil {
			return err
		}
		if user == nil || user.Gateway == nil || user.Gateway.GatewayID != gw {
			return errResetChanged
		}
		m := user.Fences.RuntimeReset
		if m == nil || m["status"] == "acknowledged" {
			return nil
		}
		a, err := tx.GetAssignment(ctx, gw, uid)
		if err != nil {
			return err
		}
		if a == nil || a.GatewayID != gw || a.Source != "repair" || str(a.UpdatedByOperationID) != op || int64(a.Epoch) != generation ||
			m["status"] != "pending" || m["uid"] != uid || m["slug"] != str(user.Slug) || m["targetGatewayId"] != gw || m["operationId"] != op || !sameInt(m["generation"], generation) {
			return errResetChanged
		}
		next := maps.Clone(m)
		next["status"], next["acknowledgedAt"] = "acknowledged", platformstate.ServerNowMarker
		return tx.SetRuntimeReset(ctx, uid, next, m)
	})
}

var errStaleReadiness = errors.New("stale project activation")
var tokenHashRE = regexp.MustCompile("^[a-f0-9]{64}$")

type agentReport struct {
	project, activation, hash string
	channels                  []string
}

func parseAgentReports(raw any) []agentReport {
	rows, _ := raw.([]any)
	if len(rows) < 1 || len(rows) > 100 {
		return nil
	}
	seen := map[string]bool{}
	out := make([]agentReport, 0, len(rows))
	for _, row := range rows {
		r := asObject(row)
		id, _ := r["projectId"].(string)
		act, _ := r["activationId"].(string)
		hash, _ := r["tokenHash"].(string)
		ids, ok := stringList(r["channelIds"])
		if !validProjectRe.MatchString(id) || seen[id] || act == "" || len(act) > 128 || !tokenHashRE.MatchString(hash) || !ok || len(ids) < 1 || len(ids) > 100 || slices.ContainsFunc(ids, func(s string) bool { return len(s) > 128 }) {
			return nil
		}
		seen[id] = true
		slices.Sort(ids)
		out = append(out, agentReport{id, act, hash, slices.Compact(ids)})
	}
	return out
}
func acceptAgentReports(ctx context.Context, store FleetBrokerStore, u *platformstate.PlatformUserRecord, reports []agentReport) error {
	uid, slug := u.UID, str(u.Slug)
	return store.Transaction(ctx, "project-agent-readiness", func(tx FleetBrokerStore) error {
		user, err := tx.GetUser(ctx, uid)
		if err != nil {
			return err
		}
		if user == nil || user.Gateway == nil || user.Gateway.GatewayID != u.Gateway.GatewayID || str(user.Slug) != slug {
			return errStaleReadiness
		}
		channels, err := tx.SnapshotChannels(ctx, slug)
		if err != nil {
			return err
		}
		byProject := map[string][]string{}
		for _, c := range channels {
			if id := str(c.Scope.ProjectSlug); id != "" && str(c.Kind) != "admin" && c.MattermostChannelID != nil {
				byProject[id] = append(byProject[id], *c.MattermostChannelID)
			}
		}
		var updates []*platformstate.WorkspaceProject
		for _, r := range reports {
			ids := byProject[r.project]
			slices.Sort(ids)
			if !slices.Equal(slices.Compact(ids), r.channels) {
				return errStaleReadiness
			}
			pr, err := tx.GetWorkspaceProject(ctx, slug, r.project)
			if err != nil {
				return err
			}
			if pr == nil || pr.OwnerUID != uid || str(pr.CommercialLifecycleStatus) == "archived" || pr.Agent["activationId"] != r.activation || pr.Agent["status"] != "provisioning" && pr.Agent["status"] != "ready" {
				return errStaleReadiness
			}
			secret, err := tx.GetUserSecret(ctx, uid, platformstate.ProjectAgentSecretPrefix+r.project)
			if err != nil {
				return err
			}
			if secret == nil || secret.Kind != "project-agent-mattermost" || secret.PersonalToken == "" || fmt.Sprintf("%x", sha256.Sum256([]byte(secret.PersonalToken))) != r.hash {
				return errStaleReadiness
			}
			if pr.Agent["status"] != "ready" {
				updates = append(updates, pr)
			}
		}
		for _, pr := range updates {
			agent := maps.Clone(pr.Agent)
			agent["status"], agent["lastError"], agent["updatedAt"] = "ready", nil, platformstate.ServerNowMarker
			if err := tx.PatchWorkspaceProject(ctx, slug, pr.ProjectSlug, map[string]any{"agent": agent}, pr.Revision); err != nil {
				return err
			}
		}
		return nil
	})
}
