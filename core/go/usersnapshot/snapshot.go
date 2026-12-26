package usersnapshot

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/octogee-ai/octogee-cloud/core/go/modelcatalog"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

var (
	githubCopyID = regexp.MustCompile(`^[a-f0-9]{32}$`)
	commitSHA    = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

type RuntimePolicy struct {
	ResolvedPolicy     map[string]any `json:"resolvedPolicy"`
	ContextTemplateKey string         `json:"contextTemplateKey"`
	ContextFilePolicy  map[string]any `json:"contextFilePolicy"`
	Inactive           bool           `json:"inactive,omitempty"`
}

func stringField(m map[string]any, key string) string {
	v, _ := m[key].(string)
	return strings.TrimSpace(v)
}
func integer(v any) (int64, bool) {
	var f float64
	switch n := v.(type) {
	case json.Number:
		var err error
		f, err = n.Float64()
		if err != nil {
			return 0, false
		}
	case int:
		f = float64(n)
	case int64:
		f = float64(n)
	case float64:
		f = n
	default:
		return 0, false
	}
	return int64(f), math.Abs(f) < 1<<53 && f == math.Trunc(f)
}
func sameInt(v any, n int64) bool {
	x, ok := integer(v)
	return ok && x == n
}
func str(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}

func asObject(v any) map[string]any { m, _ := v.(map[string]any); return m }

// ModelDials resolves the picker and gateway defaults independently per field.
// An explicit null disables fallback. A retired model uses the current default.
func ModelDials(m map[string]any) (string, map[string]any) {
	ref := func(key, fallback string) string {
		v, _ := m[key].(string)
		if !modelcatalog.Valid(v) {
			return fallback
		}
		return v
	}
	house := ref("freeTierModelRef", "platform-openai/gpt-6-luna")
	primary := ref("builderAgentModelRef", "platform-openai/gpt-6.1-terra")
	fallbacks := []string{}
	if v, present := m["builderAgentFallbackModelRef"]; !present || v != nil {
		if f := ref("builderAgentFallbackModelRef", "platform-openrouter/z-ai/glm-5.2"); f != primary {
			fallbacks = append(fallbacks, f)
		}
	}
	return house, map[string]any{"primary": primary, "fallbacks": fallbacks}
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

func parseProjectAgentIdentity(identity map[string]any) (map[string]any, bool) {
	readOptional := func(key string) (string, bool, bool) {
		raw, exists := identity[key]
		if !exists || raw == nil {
			return "", false, true
		}
		s, ok := raw.(string)
		return s, true, ok
	}
	name, hasName, okName := readOptional("name")
	emoji, hasEmoji, okEmoji := readOptional("emoji")
	persona, hasPersona, okPersona := readOptional("persona")
	if !okName || !okEmoji || !okPersona {
		return nil, false
	}
	if hasName && strings.TrimSpace(name) == "" {
		return nil, false
	}
	if !hasName && !hasEmoji && !hasPersona {
		return nil, true
	}
	return map[string]any{"name": name, "emoji": emoji, "persona": persona}, true
}

func Agents(projects []platformstate.WorkspaceProject, creds []platformstate.UserSecret, uid string) ([]map[string]any, []string) {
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
		if enabled && pr.OwnerUID == uid && pr.StoreGeneration != "" {
			row["storeGeneration"] = pr.StoreGeneration
		}
		if sec.PersonalToken != "" {
			row["token"] = sec.PersonalToken
		}
		if pr.RepoSource["provider"] == "github" {
			row["githubBacked"] = true
		}
		if asObject(agent["kickoff"])["status"] == "pending" || asObject(agent["handoff"])["status"] == "pending" {
			row["deliveryPending"] = true
		}
		if raw, exists := agent["identity"]; exists && raw != nil {
			identity, ok := raw.(map[string]any)
			if !ok {
				row["status"] = "error"
				row["activationId"] = nil
			} else if parsed, valid := parseProjectAgentIdentity(identity); !valid {
				row["status"] = "error"
				row["activationId"] = nil
			} else if parsed != nil {
				row["identity"] = parsed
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

// Serves reports whether a gateway runs the agent of a row from Agents.
func Serves(row map[string]any) bool {
	return row["enabled"] == true && row["status"] != "error" && stringField(row, "token") != ""
}

// ProjectServes reports whether the project's agent belongs on its owner's
// gateway. The status of an agent without a token does not matter, because no
// gateway runs it yet.
func ProjectServes(pr platformstate.WorkspaceProject, hasToken bool) bool {
	rows, _ := Agents([]platformstate.WorkspaceProject{pr}, []platformstate.UserSecret{{ProjectID: &pr.ProjectSlug, PersonalToken: "any"}}, pr.OwnerUID)
	return slices.ContainsFunc(rows, func(row map[string]any) bool { return Serves(row) || !hasToken && row["enabled"] == true })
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

type BatchData struct {
	Projects      map[string][]platformstate.WorkspaceProject
	Channels      map[string][]platformstate.WorkspaceChannel
	Coaches       map[string]*platformstate.UserSecret
	ProjectAgents map[string][]platformstate.UserSecret
	Models        map[string]map[string]any
}

type Batch struct {
	Accounts map[string]platformstate.UserAccountRecord
	Policies map[string]RuntimePolicy
	Defaults map[string]any
	Root     *platformstate.GatewayRoot
	Data     *BatchData
}
type Reader interface {
	ListWorkspaceProjects(ctx context.Context, workspaceSlug string) ([]platformstate.WorkspaceProject, error)
	SnapshotChannels(ctx context.Context, slug string) ([]platformstate.WorkspaceChannel, error)
	ProjectAgents(ctx context.Context, uid string) ([]platformstate.UserSecret, error)
	GetUserSecret(ctx context.Context, uid, secretID string) (*platformstate.UserSecret, error)
	SnapshotModels(ctx context.Context, uid string) (map[string]any, error)
	GetAssignment(ctx context.Context, gatewayID, uid string) (*platformstate.GatewayAssignment, error)
}

type BatchReader interface {
	LoadSnapshotBatchData(ctx context.Context, uids, slugs []string) (BatchData, error)
}

func (batch Batch) Build(ctx context.Context, db Reader, u platformstate.PlatformUserRecord) (map[string]any, error) {
	if u.Slug == nil || *u.Slug == "" {
		return nil, errors.New("missing snapshot slug")
	}
	uid, slug := u.UID, *u.Slug
	if batch.Data != nil {
		return batch.assemble(
			ctx, db, u,
			batch.Data.Projects[slug],
			batch.Data.Channels[slug],
			batch.Data.Coaches[uid],
			batch.Data.ProjectAgents[uid],
			batch.Data.Models[uid],
		)
	}
	projects, err := db.ListWorkspaceProjects(ctx, slug)
	if err != nil {
		return nil, err
	}
	channels, err := db.SnapshotChannels(ctx, slug)
	if err != nil {
		return nil, err
	}
	coach, err := db.GetUserSecret(ctx, uid, platformstate.DefaultAgentMattermostSecretID)
	if err != nil {
		return nil, err
	}
	creds, err := db.ProjectAgents(ctx, uid)
	if err != nil {
		return nil, err
	}
	models, err := db.SnapshotModels(ctx, uid)
	if err != nil {
		return nil, err
	}
	return batch.assemble(ctx, db, u, projects, channels, coach, creds, models)
}

func (batch Batch) BuildMany(ctx context.Context, db Reader, users []platformstate.PlatformUserRecord) ([]map[string]any, error) {
	out := make([]map[string]any, len(users))
	if len(users) == 0 {
		return out, nil
	}
	uids := make([]string, len(users))
	slugs := make([]string, len(users))
	for i, u := range users {
		if u.Slug == nil || *u.Slug == "" {
			return nil, errors.New("missing snapshot slug")
		}
		uids[i] = u.UID
		slugs[i] = *u.Slug
	}
	data := batch.Data
	if data == nil {
		if br, ok := db.(BatchReader); ok {
			loaded, err := br.LoadSnapshotBatchData(ctx, uids, slugs)
			if err != nil {
				return nil, err
			}
			data = &loaded
		}
	}
	if data != nil {
		b := batch
		b.Data = data
		for i, u := range users {
			rec, err := b.Build(ctx, db, u)
			if err != nil {
				return nil, err
			}
			out[i] = rec
		}
		return out, nil
	}
	for i, u := range users {
		rec, err := batch.Build(ctx, db, u)
		if err != nil {
			return nil, err
		}
		out[i] = rec
	}
	return out, nil
}

func (batch Batch) assemble(
	ctx context.Context,
	db Reader,
	u platformstate.PlatformUserRecord,
	projects []platformstate.WorkspaceProject,
	channels []platformstate.WorkspaceChannel,
	coach *platformstate.UserSecret,
	creds []platformstate.UserSecret,
	models map[string]any,
) (map[string]any, error) {
	uid, slug := u.UID, *u.Slug
	account := batch.Accounts[uid]
	agents, archived := Agents(projects, creds, uid)
	scope := "workspace-only"
	restores := []map[string]any{}
	if projectCheckout(batch.Root, u) {
		scope = "workspace-and-projects"
		for _, pr := range projects {
			restores = append(restores, projectRestore(pr))
		}
	}
	pol, ok := batch.Policies[uid]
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
	house, builder := ModelDials(batch.Defaults)
	marker := u.Fences.Migration
	preparing := marker["state"] == "preparing" && stringField(marker, "operationId") != "" && (marker["phase"] == "preparing" || marker["phase"] == "waiting")
	fenced := u.Fences.RestoreFence != nil || marker != nil && !preparing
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
		a, err := db.GetAssignment(ctx, gw, uid)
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

type Postgres struct{ Store *platformstate.Store }

func (p *Postgres) ListWorkspaceProjects(ctx context.Context, workspaceSlug string) ([]platformstate.WorkspaceProject, error) {
	return p.Store.Workspaces.ListProjects(ctx, workspaceSlug)
}
func (p *Postgres) SnapshotChannels(ctx context.Context, slug string) ([]platformstate.WorkspaceChannel, error) {
	return p.Store.Workspaces.SnapshotChannels(ctx, slug)
}
func (p *Postgres) ProjectAgents(ctx context.Context, uid string) ([]platformstate.UserSecret, error) {
	return p.Store.Secrets.List(ctx, uid, "project-agent-mattermost")
}
func (p *Postgres) GetUserSecret(ctx context.Context, uid, secretID string) (*platformstate.UserSecret, error) {
	return p.Store.Secrets.Get(ctx, uid, secretID)
}
func formatModelConfig(cred *platformstate.ModelCredentialRecord, agentModels map[string]any) map[string]any {
	cfg := map[string]any{}
	if cred != nil && cred.Active {
		byot := map[string]any{"provider": cred.Provider}
		if cred.BaseURL != nil {
			byot["baseUrl"] = *cred.BaseURL
		}
		if cred.Model != nil {
			byot["model"] = *cred.Model
		}
		cfg["byot"] = byot
	}
	if len(agentModels) > 0 {
		cfg["agentModels"] = agentModels
	}
	return cfg
}

func (p *Postgres) SnapshotModels(ctx context.Context, uid string) (map[string]any, error) {
	cred, err := p.Store.Secrets.GetModelCredential(ctx, uid)
	if err != nil {
		return nil, err
	}
	models, err := p.Store.Users.SnapshotAgentModels(ctx, uid)
	if err != nil {
		return nil, err
	}
	return formatModelConfig(cred, models), nil
}

func (p *Postgres) LoadSnapshotBatchData(ctx context.Context, uids, slugs []string) (BatchData, error) {
	var (
		projects      map[string][]platformstate.WorkspaceProject
		channels      map[string][]platformstate.WorkspaceChannel
		coaches       map[string]*platformstate.UserSecret
		projectAgents map[string][]platformstate.UserSecret
		modelCreds    map[string]*platformstate.ModelCredentialRecord
		agentModels   map[string]map[string]any
		errProjects   error
		errChannels   error
		errSecrets    error
		errCreds      error
		errModels     error
	)
	if p.Store.Transactional() {
		projects, errProjects = p.Store.Workspaces.ListProjectsMany(ctx, slugs)
		if errProjects != nil {
			return BatchData{}, errProjects
		}
		channels, errChannels = p.Store.Workspaces.SnapshotChannelsMany(ctx, slugs)
		if errChannels != nil {
			return BatchData{}, errChannels
		}
		coaches, projectAgents, errSecrets = p.Store.Secrets.ListSnapshotSecretsMany(ctx, uids)
		if errSecrets != nil {
			return BatchData{}, errSecrets
		}
		modelCreds, errCreds = p.Store.Secrets.GetManyModelCredentials(ctx, uids)
		if errCreds != nil {
			return BatchData{}, errCreds
		}
		agentModels, errModels = p.Store.Users.SnapshotAgentModelsMany(ctx, uids)
		if errModels != nil {
			return BatchData{}, errModels
		}
	} else {
		var wg sync.WaitGroup
		wg.Add(5)
		go func() { defer wg.Done(); projects, errProjects = p.Store.Workspaces.ListProjectsMany(ctx, slugs) }()
		go func() { defer wg.Done(); channels, errChannels = p.Store.Workspaces.SnapshotChannelsMany(ctx, slugs) }()
		go func() {
			defer wg.Done()
			coaches, projectAgents, errSecrets = p.Store.Secrets.ListSnapshotSecretsMany(ctx, uids)
		}()
		go func() { defer wg.Done(); modelCreds, errCreds = p.Store.Secrets.GetManyModelCredentials(ctx, uids) }()
		go func() { defer wg.Done(); agentModels, errModels = p.Store.Users.SnapshotAgentModelsMany(ctx, uids) }()
		wg.Wait()
		if err := errors.Join(errProjects, errChannels, errSecrets, errCreds, errModels); err != nil {
			return BatchData{}, err
		}
	}
	models := make(map[string]map[string]any, len(uids))
	for _, uid := range uids {
		cfg := formatModelConfig(modelCreds[uid], agentModels[uid])
		if len(cfg) > 0 {
			models[uid] = cfg
		}
	}
	return BatchData{
		Projects:      projects,
		Channels:      channels,
		Coaches:       coaches,
		ProjectAgents: projectAgents,
		Models:        models,
	}, nil
}
func (p *Postgres) GetAssignment(ctx context.Context, gatewayID, uid string) (*platformstate.GatewayAssignment, error) {
	return p.Store.Gateways.GetAssignment(ctx, gatewayID, uid)
}
func (p *Postgres) ModelDefaults(ctx context.Context) (map[string]any, error) {
	m, err := p.Store.Config.GetPlatformConfig(ctx, "models")
	if err != nil || m == nil {
		return nil, err
	}
	return m.Value, nil
}

func Load(ctx context.Context, tx *platformstate.Store, uid, gatewayID string) (map[string]any, error) {
	user, err := tx.Users.Get(ctx, uid)
	if err != nil {
		return nil, err
	}
	if user == nil || user.UID != uid || gatewayID == "" {
		return nil, errors.New("invalid snapshot user or gateway")
	}
	root, err := tx.Gateways.GetRoot(ctx, gatewayID)
	if err != nil {
		return nil, err
	}
	if root == nil || root.GatewayID != gatewayID {
		return nil, errors.New("snapshot gateway not found")
	}
	accounts, err := tx.UserAccounts.GetMany(ctx, []string{uid})
	if err != nil {
		return nil, err
	}
	reader := &Postgres{Store: tx}
	defaults, err := reader.ModelDefaults(ctx)
	if err != nil {
		return nil, err
	}
	return (Batch{Root: root, Accounts: accounts, Defaults: defaults}).Build(ctx, reader, *user)
}
