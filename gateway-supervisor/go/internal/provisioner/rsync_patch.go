package provisioner

import (
	"context"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/prebootconfig"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sourcetransferstage"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
)

type sharedConfigChange struct {
	Patch                 map[string]any
	Routing               []string
	RestartExisting       []string
	SecretContractChanged bool
	SecretsChanged        bool
}

type migrationBinding struct {
	account, agent, kind, id string
	direct                   bool
}

func sharedBindingKey(b map[string]any) (migrationBinding, bool) {
	match := asMap(b["match"])
	key := migrationBinding{}
	key.account, _ = match["accountId"].(string)
	key.agent, _ = b["agentId"].(string)
	if key.account == "" || key.agent == "" || match["channel"] != "mattermost" {
		return key, false
	}
	raw, ok := match["peer"]
	key.direct = !ok
	if ok {
		key.kind, _ = asMap(raw)["kind"].(string)
		key.id, _ = asMap(raw)["id"].(string)
	}
	return key, true
}

func accountRoutingChanges(existing []any, desired []map[string]any) []string {
	old := map[migrationBinding]bool{}
	next := map[migrationBinding]bool{}
	accounts := map[string]bool{}
	changed := map[string]bool{}
	for _, raw := range existing {
		if key, ok := sharedBindingKey(asMap(raw)); ok {
			old[key] = true
		}
	}
	for _, b := range desired {
		key, ok := sharedBindingKey(b)
		if !ok {
			continue
		}
		next[key] = true
		if key.direct {
			accounts[key.account] = true
			if !old[key] {
				changed[key.account] = true
			}
		}
	}
	for key := range old {
		if accounts[key.account] && !next[key] {
			changed[key.account] = true
		}
	}
	return slices.Sorted(maps.Keys(changed))
}

func rebindEmbedding(agent map[string]any) {
	search := asMap(agent["memorySearch"])
	if search == nil {
		search = asMap(asMap(agent["memory"])["search"])
	}
	key := asMap(asMap(search["remote"])["apiKey"])
	ref, _ := key["id"].(string)
	if strings.HasPrefix(ref, "platform-openai-embedding-") || strings.HasPrefix(ref, prebootconfig.PlatformOpenAIEmbeddingSecretID("")) ||
		ref == "__OPENCLAW_REDACTED__" && key["source"] == "exec" && key["provider"] == "gcp-secret-manager" {
		id, _ := agent["id"].(string)
		if id != "" {
			key["id"] = prebootconfig.PlatformOpenAIEmbeddingSecretID(id)
		}
	}
}

// Shared preboot disables groups and can discard both lists when the
// platform-owned DM list is absent. Materialize has already checked account
// and binding ownership against the active roster. Repair only that copy,
// never the retained migration witness or an explicitly supplied list.
func (d *sharedDelivery) restoreSharedOwnerLists(p *sourcetransferstage.SharedProjection) {
	owner := d.claim.roster.MattermostUserID
	if d.builder != nil || p.Slug != d.scope.slug || !mattermostIDRe.MatchString(owner) ||
		d.claim.custody.Epoch == nil && !d.claim.roster.SharedToShared {
		return
	}
	for id, raw := range p.Accounts {
		if !ownedAccount(id, p.Slug) {
			continue
		}
		account := asMap(raw)
		direct, hasDirect := account["allowFrom"]
		group, hasGroup := account["groupAllowFrom"]
		if hasDirect && hasGroup || account["dmPolicy"] != "disabled" {
			continue
		}
		if account["groupPolicy"] != "disabled" && !(account["groupPolicy"] == "open" && hasGroup) {
			continue
		}
		if hasDirect && !reflect.DeepEqual(direct, []any{owner}) || hasGroup && !reflect.DeepEqual(group, []any{owner}) {
			continue
		}
		if !hasDirect {
			account["allowFrom"] = []any{owner}
		}
		if !hasGroup {
			account["groupAllowFrom"] = []any{owner}
		}
	}
}

// Recompute on every hash retry so a concurrent model selection, unrelated
// account, or non-Mattermost binding cannot be reverted by a stale patch.
func sharedPatchForTarget(current any, p *sourcetransferstage.SharedProjection, mmURL string, lookup func(string) string) (*sharedConfigChange, error) {
	return activationPatch(current, p, mmURL, nil, lookup)
}

func activationPatch(current any, p *sourcetransferstage.SharedProjection, mmURL string, b *builderAdmission, lookup func(string) string) (*sharedConfigChange, error) {
	cfg := asMap(current)
	existing := asMap(cfg["agents"])
	keyed := asMap(existing["entries"]) != nil
	old := map[string]map[string]any{}
	for _, agent := range fullAgentListFromCurrent(current) {
		id, _ := agent["id"].(string)
		old[id] = agent
	}
	entries := PreserveMountedAgentModels(current, p.Agents)
	for i, agent := range entries {
		id, _ := agent["id"].(string)
		if !sysconfig.AgentIDBelongsToConfigOwner(id, p.Slug) {
			return nil, errRefuseStage
		}
		if b == nil {
			agent = sysconfig.ReconcileSharedGatewayAgentEntry(id, agent)
			if prebootconfig.PlatformOpenAIEmbeddingsEnabled(lookup) {
				agent["memory"] = map[string]any{"search": prebootconfig.PlatformOpenAIEmbeddingMemorySearch(id, lookup)}
			}
		}
		delete(agent, "default")
		if old[id]["default"] == true {
			agent["default"] = true
		}
		if p.Private[id] {
			if prior, ok := old[id]["sandbox"]; ok && b != nil {
				agent["sandbox"] = sysconfig.CloneValue(prior)
			}
			defaults := asMap(existing["defaults"])
			mode := asMap(agent["sandbox"])["mode"]
			if mode == nil {
				mode = asMap(defaults["sandbox"])["mode"]
			}
			if b != nil && b.githubCheckoutReady[id] != "" && (mode == nil || mode == "off") {
				agent["cwd"] = b.githubCheckoutReady[id]
			} else if cwd, _ := defaults["cwd"].(string); cwd != "" {
				agent["cwd"] = agent["workspace"]
			} else if keyed {
				agent["cwd"] = nil
			} else {
				delete(agent, "cwd")
			}
		}
		if memory, ok := agent["memory"]; ok && !keyed {
			fields := asMap(memory)
			if len(fields) != 1 || asMap(fields["search"]) == nil {
				return nil, errRefuseStage
			}
			agent["memorySearch"] = fields["search"]
			delete(agent, "memory")
		}
		if b != nil {
			agent = sysconfig.ReconcileIsolatedGatewayAgentEntry(id, agent)
		}
		entries[i] = agent
	}
	if b != nil {
		if !mattermostIDRe.MatchString(b.owner) {
			return nil, errRefuseStage
		}
		entries = append(entries, prebootconfig.BuildSafeDefaultAgent(lookup))
	}
	if !keyed {
		other := ReplaceUserAgentsInFullAgentList(current, p.Slug, nil)
		if b != nil {
			other = slices.DeleteFunc(other, func(agent map[string]any) bool { return agent["id"] == SafeDefaultAgentID })
		}
		entries = append(other, entries...)
	}
	if b != nil {
		entries = OrderIsolatedGatewayRoster(entries, "octogee-"+p.Slug+"-coach", SafeDefaultAgentID)
	}
	for _, agent := range entries {
		rebindEmbedding(agent)
	}
	roster := UserAgentRosterPatch(current, p.Slug, entries)
	roster["ownership"] = "explicit"
	if b != nil {
		roster["defaults"] = map[string]any{"authInheritance": map[string]any{"agentId": SafeDefaultAgentID}, "systemAgent": map[string]any{"agentId": "octogee-" + p.Slug + "-coach"}}
	}
	raw, _ := cfg["bindings"].([]any)
	prev := asMap(asMap(asMap(cfg["channels"])["mattermost"])["accounts"])
	change := &sharedConfigChange{SecretsChanged: p.SecretsChanged, Routing: accountRoutingChanges(raw, p.Bindings)}
	for _, account := range change.Routing {
		if asMap(prev[account]) != nil {
			change.RestartExisting = append(change.RestartExisting, account)
		}
	}
	accounts := StaleProjectAgentAccountNulls(current, p.Slug, slices.Collect(maps.Keys(p.Accounts)))
	change.SecretContractChanged = len(accounts) > 0
	for id, v := range p.Accounts {
		prior := asMap(prev[id])
		account := cloneMapStringAny(asMap(v))
		if asMap(account["botToken"]) == nil {
			return nil, errRefuseStage
		}
		account["baseUrl"] = "${MM_URL}"
		if b != nil {
			if local, ok := prior["baseUrl"]; ok {
				account["baseUrl"] = local
			} else if carried, ok := asMap(v)["baseUrl"]; ok {
				account["baseUrl"] = carried
			}
			if !b.resumeSource {
				account["enabled"] = false
			}
		} else {
			if mmURL != "" && prior["baseUrl"] == mmURL {
				account["baseUrl"] = mmURL
			}
			reconciled, ok := sysconfig.ReconcileSharedGatewayMattermostAccount(account)
			if !ok {
				return nil, fmt.Errorf("%w: %s", errSharedAccountAllowlist, id)
			}
			account = reconciled
		}
		accounts[id] = account
		if !reflect.DeepEqual(prior["botToken"], account["botToken"]) {
			change.SecretContractChanged = true
		}
	}
	change.Patch = map[string]any{"agents": roster, "bindings": MergeUserBindings(raw, []string{p.Slug}, p.Bindings), "channels": map[string]any{"mattermost": map[string]any{"accounts": accounts}}}
	if b != nil {
		if _, set := asMap(cfg["commands"])["ownerAllowFrom"]; !set {
			change.Patch["commands"] = map[string]any{"ownerAllowFrom": []any{"mattermost:" + b.owner}}
		}
		if b.resumeSource {
			return change, nil
		}
		change.Patch["cron"] = map[string]any{"enabled": false}
		channels := asMap(change.Patch["channels"])
		for id, raw := range asMap(cfg["channels"]) {
			ch := asMap(raw)
			if id != "mattermost" {
				channels[id] = map[string]any{"enabled": false}
				continue
			}
			mm := asMap(channels[id])
			mm["enabled"] = ch["botToken"] == nil
			for key := range asMap(ch["accounts"]) {
				if _, seen := accounts[key]; !seen {
					accounts[key] = map[string]any{"enabled": false}
				}
			}
		}
	}
	return change, nil
}

func (m *MigrationHTTPState) prepareSharedPatch(ctx context.Context, a *sourcetransferstage.SharedActivation, current any) (*sharedConfigChange, error) {
	if m.Lifecycle == nil || m.Lifecycle.Isolated || m.LookupEnv == nil || a == nil {
		return nil, errRefuseStage
	}
	p, err := a.Materialize(ctx, m.OpenClawDir, m.GatewayID)
	if err != nil {
		return nil, err
	}
	change, err := sharedPatchForTarget(current, p, m.LookupEnv("MM_URL"), m.LookupEnv)
	if err != nil {
		return nil, err
	}
	if err := a.Current(ctx); err != nil {
		return nil, err
	}
	return change, nil
}
