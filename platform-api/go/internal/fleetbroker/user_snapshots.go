package fleetbroker

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
	"github.com/octogee-ai/octogee-cloud/core/go/usersnapshot"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
	"golang.org/x/sync/errgroup"
)

var (
	errPolicyUnavailable = errors.New("runtime_model_policy_unavailable")
)

// RuntimePolicyError carries diagnostics only. Never include response content,
// request URLs, owner identifiers or the underlying transport error.
type RuntimePolicyError struct {
	Phase  string
	Status int
}

func (e *RuntimePolicyError) Error() string { return "product runtime policy unavailable" }

func policyUnavailable(logger *servicelogger.Logger, err error) error {
	if logger != nil {
		fields := servicelogger.Fields{"phase": "lookup"}
		if d, ok := errors.AsType[*RuntimePolicyError](err); ok {
			switch d.Phase {
			case "configuration", "projection", "transport", "timeout", "callback", "read", "decode", "validate":
				fields["phase"] = d.Phase
			}
			if d.Status >= 100 && d.Status <= 599 {
				fields["status"] = d.Status
			}
		}
		logger.Warn("Hosted gateway runtime model policy unavailable", fields)
	}
	return errPolicyUnavailable
}

func str(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}

func asObject(v any) map[string]any { m, _ := v.(map[string]any); return m }

func ModelDials(m map[string]any) (string, map[string]any) { return usersnapshot.ModelDials(m) }
func DefaultRuntimePolicy() RuntimePolicy                  { return usersnapshot.DefaultRuntimePolicy() }
func snapshotAgents(projects []platformstate.WorkspaceProject, creds []platformstate.UserSecret, uid string) ([]map[string]any, []string) {
	return usersnapshot.Agents(projects, creds, uid)
}
func loadSnapshotBatch(ctx context.Context, deps FleetDeps, root *platformstate.GatewayRoot, users []platformstate.PlatformUserRecord) ([]map[string]any, error) {
	batch := usersnapshot.Batch{Root: root}
	uids := make([]string, len(users))
	slugs := make([]string, 0, len(users))
	for i, u := range users {
		uids[i] = u.UID
		if u.Slug != nil && *u.Slug != "" {
			slugs = append(slugs, *u.Slug)
		}
	}
	meta, metaCtx := errgroup.WithContext(ctx)
	meta.Go(func() error {
		var err error
		batch.Accounts, err = deps.Store.GetManyUserAccounts(metaCtx, uids)
		return err
	})
	meta.Go(func() error { var err error; batch.Defaults, err = deps.Store.ModelDefaults(metaCtx); return err })
	if br, ok := deps.Store.(usersnapshot.BatchReader); ok && len(users) > 0 && len(slugs) == len(users) {
		meta.Go(func() error {
			loaded, err := br.LoadSnapshotBatchData(metaCtx, uids, slugs)
			if err != nil {
				return err
			}
			batch.Data = &loaded
			return nil
		})
	}
	if deps.ReadRuntimePolicies != nil {
		meta.Go(func() error {
			policies, err := deps.ReadRuntimePolicies(metaCtx, uids)
			if err != nil {
				return policyUnavailable(deps.Logger, err)
			}
			for _, uid := range uids {
				if pol, ok := policies[uid]; !ok || pol.ContextTemplateKey == "" || pol.ResolvedPolicy == nil || pol.ContextFilePolicy == nil {
					return policyUnavailable(deps.Logger, &RuntimePolicyError{Phase: "validate", Status: http.StatusOK})
				}
			}
			batch.Policies = policies
			return nil
		})
	}
	if err := meta.Wait(); err != nil {
		return nil, err
	}
	if deps.Logger != nil {
		for _, u := range users {
			if _, exists := batch.Accounts[u.UID]; !exists {
				deps.Logger.Warn("assigned user account document missing", servicelogger.Fields{"uid": u.UID})
			}
		}
	}
	if batch.Data != nil {
		return batch.BuildMany(ctx, deps.Store, users)
	}
	out := make([]map[string]any, len(users))
	workers, workerCtx := errgroup.WithContext(ctx)
	workers.SetLimit(8)
	for i, u := range users {
		workers.Go(func() error {
			if err := workerCtx.Err(); err != nil {
				return err
			}
			var err error
			out[i], err = batch.Build(workerCtx, deps.Store, u)
			return err
		})
	}
	return out, workers.Wait()
}

func snapshotFailure(w http.ResponseWriter, err error) {
	if errors.Is(err, errPolicyUnavailable) {
		server.WriteError(w, 503, errPolicyUnavailable.Error())
		return
	}
	server.WriteError(w, 503, "store_unavailable")
}

func readFleetCall(w http.ResponseWriter, r *http.Request) (map[string]any, middleware.BoundTenant, bool) {
	body, err := server.ReadJSONMap(r)
	if err != nil {
		server.WriteError(w, 400, "invalid_request")
		return nil, middleware.BoundTenant{}, false
	}
	b, ok := boundGatewayFromReq(w, r, body)
	return body, b, ok
}

func revisionGate(w http.ResponseWriter, r *http.Request, deps FleetDeps, b middleware.BoundTenant, body map[string]any, roster bool) (*platformstate.GatewayRoot, bool) {
	revision, _ := body["revisionId"].(string)
	root, err := deps.Store.GetGatewayRoot(r.Context(), b.GatewayID)
	if err != nil {
		snapshotFailure(w, err)
		return nil, false
	}
	invalid := root != nil && (root.GatewayID != b.GatewayID || !slices.Contains([]string{"running", "paused", "draining", "retired"}, root.DesiredStatus))
	if invalid || revision != "" && revision != b.GatewayID || roster && (root == nil || revision == "" || !gatewayPod(b)) {
		server.WriteJSON(w, 400, map[string]any{"error": "invalid_revision", "gatewayId": b.GatewayID, "revisionId": revision})
		return nil, false
	}
	return root, true
}

func handleAssignedUsers(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
	body, b, ok := readFleetCall(w, r)
	if !ok {
		return
	}
	root, ok := revisionGate(w, r, deps, b, body, false)
	if !ok {
		return
	}
	users, err := deps.Store.ListUsersByGateway(r.Context(), b.GatewayID)
	if err != nil {
		snapshotFailure(w, err)
		return
	}
	users = slices.DeleteFunc(users, func(u platformstate.PlatformUserRecord) bool {
		return !isValidSlug(str(u.Slug)) || body["completeOnly"] == true && u.OpenClaw.Status != "complete"
	})
	out, err := loadSnapshotBatch(r.Context(), deps, root, users)
	if err != nil {
		snapshotFailure(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	server.WriteJSON(w, 200, map[string]any{"users": out})
}

func configuredOwner(root *platformstate.GatewayRoot, b middleware.BoundTenant, uid, slug string) bool {
	return root != nil && root.GatewayID == b.GatewayID && root.GatewayClass != "shared" && root.DesiredStatus == "running" && root.RetireAfter == nil && root.RetirementClaim == nil && str(root.OwnerUID) == uid && str(root.BuilderSlug) == slug && gatewayPod(b) && (b.OwnerUID == "" || b.OwnerUID == uid)
}

func candidatePreparing(rt *platformstate.FleetRegistryRecord) bool {
	return rt != nil && asObject(rt.VMHome["durableRebuildCandidate"])["phase"] == "preparing"
}

func handleUserSnapshot(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
	body, b, ok := readFleetCall(w, r)
	if !ok {
		return
	}
	if handleConfigPreflight(w, r, deps, b, body) {
		return
	}
	uid := stringField(body, "uid")
	if uid == "" {
		server.WriteError(w, 400, "uid_required")
		return
	}
	user, err := deps.Store.GetUser(r.Context(), uid)
	if err != nil {
		snapshotFailure(w, err)
		return
	}
	root, err := deps.Store.GetGatewayRoot(r.Context(), b.GatewayID)
	if err != nil {
		snapshotFailure(w, err)
		return
	}
	rt, err := deps.Store.GetFleetRegistry(r.Context(), b.GatewayID)
	if err != nil {
		snapshotFailure(w, err)
		return
	}
	if user == nil {
		server.WriteError(w, 403, "forbidden")
		return
	}
	var authority recoveryObject
	now := time.Now
	if deps.Now != nil {
		now = deps.Now
	}
	readAuthority := RestoreAuthority
	fence := user.Fences.RestoreFence
	diskless := fence["gatewayId"] == b.GatewayID && strings.HasPrefix(stringField(fence, "operationId"), "builder-return-") && fence["freshRuntimeStores"] == nil && fence["workspaceCommits"] != nil
	if diskless {
		readAuthority = disklessSnapshotAuthority
	}
	if diskless || candidatePreparing(rt) || user.Fences.RestoreFence["freshRuntimeStores"] == true && user.Fences.RestoreFence["gatewayId"] == b.GatewayID {
		authority, err = readAuthority(r.Context(), deps.Store, b, uid, str(user.Slug), now().UnixMilli())
		if err != nil || authority == nil {
			server.WriteError(w, 403, "forbidden")
			return
		}
	} else if (user.Gateway == nil || user.Gateway.GatewayID != b.GatewayID) && !configuredOwner(root, b, uid, str(user.Slug)) {
		server.WriteError(w, 403, "forbidden")
		return
	}
	if !isValidSlug(str(user.Slug)) {
		server.WriteError(w, 404, "not_found")
		return
	}
	held, err := importHeld(r.Context(), deps.Store, b.GatewayID, user)
	if err != nil {
		snapshotFailure(w, err)
		return
	}
	if held {
		server.WriteError(w, 403, "forbidden")
		return
	}
	users, err := loadSnapshotBatch(r.Context(), deps, root, []platformstate.PlatformUserRecord{*user})
	if err != nil {
		snapshotFailure(w, err)
		return
	}
	if authority != nil {
		confirmed, err := readAuthority(r.Context(), deps.Store, b, uid, str(user.Slug), now().UnixMilli())
		if err != nil || !sameRecoveryValue(confirmed, authority) {
			server.WriteError(w, 403, "forbidden")
			return
		}
		users[0]["gatewayId"] = b.GatewayID
		users[0]["runtimeMutationFenced"] = true
		if diskless {
			users[0]["restoreWorkspaceCommits"] = confirmed["workspaceCommits"]
			delete(confirmed, "workspaceCommits")
		}
		users[0]["restoreAuthority"] = confirmed
	}
	if deps.ProvisioningService != nil {
		holder := b.GatewayID
		if b.PodName != "" {
			holder = hosts.GatewayKeyOwnerID(b.GatewayID, b.PodName)
		}
		users[0]["gitKeyHolder"] = holder
		users[0]["provisionedBy"] = "service"
	}
	w.Header().Set("Cache-Control", "no-store")
	server.WriteJSON(w, 200, map[string]any{"user": users[0]})
}

func handleConfiguredBuilderBootstrap(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
	body, b, ok := readFleetCall(w, r)
	if !ok {
		return
	}
	slug := stringField(body, "slug")
	rev := stringField(body, "revisionId")
	root, err := deps.Store.GetGatewayRoot(r.Context(), b.GatewayID)
	if err != nil {
		snapshotFailure(w, err)
		return
	}
	if root == nil || root.OwnerUID == nil || !isValidSlug(slug) || rev != "" && rev != b.GatewayID || !configuredOwner(root, b, *root.OwnerUID, slug) {
		server.WriteError(w, 403, "forbidden")
		return
	}
	rt, err := deps.Store.GetFleetRegistry(r.Context(), b.GatewayID)
	if err != nil {
		snapshotFailure(w, err)
		return
	}
	const unavailable = "configured_builder_bootstrap_unavailable"
	if candidatePreparing(rt) {
		server.WriteError(w, 404, unavailable)
		return
	}
	uid := *root.OwnerUID
	u, err := deps.Store.GetUser(r.Context(), uid)
	if err != nil {
		snapshotFailure(w, err)
		return
	}
	id := "octogee-" + slug + "-coach"
	if u == nil || str(u.Slug) != slug || !slices.Contains(u.Agents.AgentIDs, id) {
		server.WriteError(w, 404, unavailable)
		return
	}
	coach, err := deps.Store.GetUserSecret(r.Context(), uid, platformstate.DefaultAgentMattermostSecretID)
	if err != nil {
		snapshotFailure(w, err)
		return
	}
	if coach == nil || coach.Kind != "coach-mattermost" || coach.PersonalToken == "" {
		server.WriteError(w, 404, unavailable)
		return
	}
	projects, err := deps.Store.ListWorkspaceProjects(r.Context(), slug)
	if err != nil {
		snapshotFailure(w, err)
		return
	}
	creds, err := deps.Store.ProjectAgents(r.Context(), uid)
	if err != nil {
		snapshotFailure(w, err)
		return
	}
	agents, _ := snapshotAgents(projects, creds, uid)
	rows := []map[string]any{}
	for _, agent := range agents {
		p := stringField(agent, "projectId")
		if agent["enabled"] == true && validProjectRe.MatchString(p) && stringField(agent, "token") != "" {
			account := slug + "-proj-" + p
			rows = append(rows, map[string]any{"projectId": p, "agentId": "octogee-" + account + "-coach", "accountId": account, "token": agent["token"]})
		}
	}
	slices.SortFunc(rows, func(a, b map[string]any) int {
		return strings.Compare(stringField(a, "projectId"), stringField(b, "projectId"))
	})
	account, err := deps.Store.GetUserAccount(r.Context(), uid)
	if err != nil {
		snapshotFailure(w, err)
		return
	}
	name := slug
	if account != nil && account.Name != "" {
		name = account.Name
	}
	desk := map[string]any{"builderName": name, "agentName": "", "timeZone": nil, "look": map[string]any{"style": "octo", "color": "#e74e3c"}}
	w.Header().Set("Cache-Control", "no-store")
	server.WriteJSON(w, 200, map[string]any{"bootstrap": map[string]any{"uid": uid, "slug": slug, "agentId": id, "accountId": slug + "-coach", "coachToken": coach.PersonalToken, "projectCredentials": rows, "desk": desk}})
}
