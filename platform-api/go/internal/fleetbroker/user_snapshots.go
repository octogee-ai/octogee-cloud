package fleetbroker

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
	"golang.org/x/sync/errgroup"
)

var (
	githubCopyID         = regexp.MustCompile(`^[a-f0-9]{32}$`)
	errPolicyUnavailable = errors.New("runtime_model_policy_unavailable")
)

func str(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}

func asObject(v any) map[string]any { m, _ := v.(map[string]any); return m }

func ModelDials(m map[string]any) (string, map[string]any) {
	house := stringField(m, "freeTierModelRef")
	if house == "" {
		house = "platform-openai/gpt-6-luna"
	}
	primary := stringField(m, "builderAgentModelRef")
	if primary == "" {
		primary = "platform-openai/gpt-6.1-terra"
	}
	fallback := stringField(m, "builderAgentFallbackModelRef")
	if v, exists := m["builderAgentFallbackModelRef"]; fallback == "" && (!exists || v != nil) {
		fallback = "platform-openrouter/z-ai/glm-5.2"
	}
	refs := []string{}
	if fallback != "" && fallback != primary {
		refs = append(refs, fallback)
	}
	return house, map[string]any{"primary": primary, "fallbacks": refs}
}

func projectCheckout(root *platformstate.GatewayRoot, u platformstate.PlatformUserRecord) bool {
	if root == nil {
		return false
	}
	if root.GatewayClass == "shared" {
		return true
	}
	return (root.GatewayClass == "isolated" || root.GatewayClass == "operator") && str(root.OwnerUID) == u.UID && str(root.BuilderSlug) == str(u.Slug) && root.Allocation != nil && root.Allocation.Kind == "disposable-builder" && root.Allocation.ClaimedByUID == u.UID
}

func projectRestore(pr platformstate.WorkspaceProject) map[string]any {
	out := map[string]any{"projectSlug": pr.ProjectSlug, "giteaRepoName": pr.GiteaRepoName}
	if pr.ProvisioningState != nil {
		out["provisioningState"] = *pr.ProvisioningState
	}
	if pr.CheckoutEnabled != nil && !*pr.CheckoutEnabled {
		out["checkoutEnabled"] = false
	}
	if recipe, ok := pr.Recipe.(string); ok {
		out["recipe"] = recipe
	}
	if pr.GiteaRepoID != nil {
		out["giteaRepoId"] = *pr.GiteaRepoID
	}
	if src := pr.RepoSource; src["provider"] == "github" && stringField(src, "owner") != "" && stringField(src, "repo") != "" {
		source := map[string]any{"provider": "github", "owner": src["owner"], "repo": src["repo"]}
		copy := asObject(src["workingCopy"])
		ready, ok := copy["ready"].(bool)
		repoID, valid := integer(copy["repositoryId"])
		if id := stringField(copy, "id"); ok && valid && repoID > 0 && githubCopyID.MatchString(id) && len(stringField(copy, "baseBranch")) > 0 && len(stringField(copy, "baseBranch")) <= 255 && commitSHA.MatchString(stringField(copy, "baseCommit")) {
			source["workingCopy"] = copy
			if ready {
				out["giteaRepoName"] = "github_checkpoint_" + id
				if str(pr.GiteaRepoName) != "github_checkpoint_"+id {
					delete(out, "giteaRepoId")
				}
			} else {
				out["checkoutEnabled"] = false
			}
		}
		out["repoSource"] = source
	}
	return out
}

func snapshotAgents(projects []platformstate.WorkspaceProject, creds []platformstate.UserSecret, uid string) ([]map[string]any, []string) {
	secrets := map[string]platformstate.UserSecret{}
	for _, sec := range creds {
		if sec.ProjectID != nil {
			secrets[*sec.ProjectID] = sec
		}
	}
	var rows []map[string]any
	var archived []string
	add := func(id string, pr platformstate.WorkspaceProject) {
		sec := secrets[id]
		delete(secrets, id)
		agent := pr.Agent
		inactive := str(pr.Status) == "archived" || str(pr.CommercialLifecycleStatus) == "archived"
		if inactive && pr.OwnerUID == uid && agent != nil {
			archived = append(archived, id)
		}
		enabled := agent != nil && !inactive
		if !enabled && sec.PersonalToken == "" && str(sec.MattermostUserID) == "" {
			return
		}
		row := map[string]any{"projectId": id, "enabled": enabled, "mmUserId": sec.MattermostUserID, "token": nil, "status": agent["status"], "activationId": agent["activationId"]}
		if sec.PersonalToken != "" {
			row["token"] = sec.PersonalToken
		}
		if pr.RepoSource["provider"] == "github" {
			row["githubBacked"] = true
		}
		if asObject(agent["kickoff"])["status"] == "pending" || asObject(agent["handoff"])["status"] == "pending" {
			row["deliveryPending"] = true
		}
		if raw, exists := agent["identity"]; exists {
			identity := asObject(raw)
			emoji, eok := identity["emoji"].(string)
			persona, pok := identity["persona"].(string)
			if stringField(identity, "name") == "" || !eok || !pok {
				row["status"] = "error"
				row["activationId"] = nil
			} else {
				row["identity"] = map[string]any{"name": identity["name"], "emoji": emoji, "persona": persona}
			}
		}
		rows = append(rows, row)
	}
	for _, pr := range projects {
		if pr.Agent != nil {
			add(pr.ProjectSlug, pr)
		}
	}
	for _, sec := range creds {
		if id := str(sec.ProjectID); id != "" {
			if _, exists := secrets[id]; exists {
				add(id, platformstate.WorkspaceProject{})
			}
		}
	}
	return rows, archived
}

func snapshotChannels(channels []platformstate.WorkspaceChannel, projects []platformstate.WorkspaceProject) []map[string]any {
	projectIDs := make(map[string]bool, len(projects))
	for _, pr := range projects {
		projectIDs[pr.ProjectSlug] = true
	}
	out := make([]map[string]any, 0, len(channels))
	for _, c := range channels {
		if str(c.MattermostChannelID) == "" {
			continue
		}
		binding := map[string]any{"channelId": *c.MattermostChannelID, "scope": "workspace", "kind": "general"}
		if project := str(c.Scope.ProjectSlug); project != "" {
			if !projectIDs[project] {
				continue
			}
			binding["scope"] = "project"
			binding["projectId"] = project
			binding["kind"] = "default"
		}
		if c.Kind != nil {
			binding["kind"] = *c.Kind
		}
		out = append(out, binding)
	}
	return out
}

func DefaultRuntimePolicy() RuntimePolicy {
	return RuntimePolicy{ContextTemplateKey: "default", ContextFilePolicy: map[string]any{"templateKey": "default", "removedFiles": []string{}}, ResolvedPolicy: map[string]any{"modelAccess": "catalog", "spendWeekUsd": 9007199254740991, "spendWindowUsd": 9007199254740991, "toolAccess": true, "houseFallback": false}}
}

type snapshotBatch struct {
	accounts map[string]platformstate.UserAccountRecord
	policies map[string]RuntimePolicy
	defaults map[string]any
	root     *platformstate.GatewayRoot
}

func loadSnapshotBatch(ctx context.Context, deps FleetDeps, root *platformstate.GatewayRoot, users []platformstate.PlatformUserRecord) ([]map[string]any, error) {
	batch := snapshotBatch{root: root}
	uids := make([]string, len(users))
	for i, u := range users {
		uids[i] = u.UID
	}
	meta, metaCtx := errgroup.WithContext(ctx)
	meta.Go(func() error {
		var err error
		batch.accounts, err = deps.Store.GetManyUserAccounts(metaCtx, uids)
		return err
	})
	meta.Go(func() error { var err error; batch.defaults, err = deps.Store.ModelDefaults(metaCtx); return err })
	if deps.ReadRuntimePolicies != nil {
		meta.Go(func() error {
			policies, err := deps.ReadRuntimePolicies(metaCtx, uids)
			if err != nil {
				return errPolicyUnavailable
			}
			for _, uid := range uids {
				if pol, ok := policies[uid]; !ok || pol.ContextTemplateKey == "" || pol.ResolvedPolicy == nil || pol.ContextFilePolicy == nil {
					return errPolicyUnavailable
				}
			}
			batch.policies = policies
			return nil
		})
	}
	if err := meta.Wait(); err != nil {
		return nil, err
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
			out[i], err = batch.build(workerCtx, deps, u)
			return err
		})
	}
	return out, workers.Wait()
}

func (batch snapshotBatch) build(ctx context.Context, deps FleetDeps, u platformstate.PlatformUserRecord) (map[string]any, error) {
	uid, slug := u.UID, *u.Slug
	account, exists := batch.accounts[uid]
	if !exists && deps.Logger != nil {
		deps.Logger.Warn("assigned user account document missing", servicelogger.Fields{"uid": uid})
	}
	projects, err := deps.Store.ListWorkspaceProjects(ctx, slug)
	if err != nil {
		return nil, err
	}
	channels, err := deps.Store.SnapshotChannels(ctx, slug)
	if err != nil {
		return nil, err
	}
	coach, err := deps.Store.GetUserSecret(ctx, uid, platformstate.DefaultAgentMattermostSecretID)
	if err != nil {
		return nil, err
	}
	creds, err := deps.Store.ProjectAgents(ctx, uid)
	if err != nil {
		return nil, err
	}
	models, err := deps.Store.SnapshotModels(ctx, uid)
	if err != nil {
		return nil, err
	}
	agents, archived := snapshotAgents(projects, creds, uid)
	scope := "workspace-only"
	restores := []map[string]any{}
	if projectCheckout(batch.root, u) {
		scope = "workspace-and-projects"
		for _, pr := range projects {
			restores = append(restores, projectRestore(pr))
		}
	}
	pol, ok := batch.policies[uid]
	if !ok {
		pol = DefaultRuntimePolicy()
	}
	name := account.Name
	if name == "" {
		name = str(u.DisplayName)
	}
	owner := name
	if owner == "" {
		owner = slug
	}
	status := u.OpenClaw.Status
	if status != "complete" && status != "provisioning" {
		status = ""
	}
	gw := ""
	if u.Gateway != nil {
		gw = u.Gateway.GatewayID
	}
	house, builder := ModelDials(batch.defaults)
	marker := u.Fences.Migration
	preparing := marker["state"] == "preparing" && stringField(marker, "operationId") != "" && (marker["phase"] == "preparing" || marker["phase"] == "waiting")
	fenced := u.Fences.RestoreFence != nil || u.Fences.SourceTransferFence != nil || marker != nil && !preparing
	greeting := u.OpenClaw.Greeting
	out := map[string]any{
		"uid": uid, "slug": slug, "gatewayId": gw, "status": status, "agentIds": append([]string{}, u.Agents.AgentIDs...),
		"planInputs": map[string]any{}, "contextTemplateKey": pol.ContextTemplateKey, "resolvedPolicy": pol.ResolvedPolicy, "contextFilePolicy": pol.ContextFilePolicy,
		"ownerName": owner, "email": account.Email, "displayName": name, "lastName": "", "timeZone": nil, "photoURL": "", "persona": u.Persona,
		"repoUrl": u.Provisioning.GitRepoURL, "mattermostUserId": u.MattermostUserID, "customerMmUserId": u.MattermostUserID,
		"coachToken": nil, "coachMmUserId": nil, "channels": snapshotChannels(channels, projects), "projects": restores, "projectCheckoutScope": scope,
		"byotActive": models["byot"] != nil, "greetingPosted": greeting["ok"] == true && stringField(greeting, "jobId") != "",
		"freeTierModelRef": house, "builderAgentDefault": builder, "runtimeMutationFenced": fenced,
	}
	if pol.Inactive {
		out["inactive"] = true
	}
	if len(models) > 0 {
		out["systemConfig"] = models
	}
	if len(agents) > 0 {
		out["projectAgents"] = agents
	}
	if len(archived) > 0 {
		out["archivedProjectIds"] = archived
	}
	if coach != nil && coach.Kind == "coach-mattermost" {
		out["coachToken"] = coach.PersonalToken
		out["coachMmUserId"] = coach.MattermostUserID
	}
	if reset := u.Fences.RuntimeReset; reset != nil && reset["status"] != "acknowledged" {
		a, err := deps.Store.GetAssignment(ctx, gw, uid)
		if err != nil {
			return nil, err
		}
		if reset["status"] != "pending" || reset["uid"] != uid || reset["slug"] != slug || reset["targetGatewayId"] != gw || a == nil || a.Source != "repair" || a.UpdatedByOperationID == nil || *a.UpdatedByOperationID != reset["operationId"] || !sameInt(reset["generation"], int64(a.Epoch)) {
			return nil, errors.New("user runtime reset assignment fence changed")
		}
		out["runtimeReset"] = reset
	}
	return out, nil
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
	if candidatePreparing(rt) || user.Fences.RestoreFence["freshRuntimeStores"] == true && user.Fences.RestoreFence["gatewayId"] == b.GatewayID {
		authority, err = RestoreAuthority(r.Context(), deps.Store, b, uid, str(user.Slug), now().UnixMilli())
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
		confirmed, err := RestoreAuthority(r.Context(), deps.Store, b, uid, str(user.Slug), now().UnixMilli())
		if err != nil || !sameRecoveryValue(confirmed, authority) {
			server.WriteError(w, 403, "forbidden")
			return
		}
		users[0]["gatewayId"] = b.GatewayID
		users[0]["runtimeMutationFenced"] = true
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
