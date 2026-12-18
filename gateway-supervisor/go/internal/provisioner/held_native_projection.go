package provisioner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/prebootconfig"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/modelconfig"
)

func PrepareHeldNativeProjectionFromSnapshot(
	ctx context.Context,
	snapshot map[string]any,
	lookup func(string) string,
) (func(any) (map[string]any, []string, error), error) {
	if lookup == nil {
		lookup = os.Getenv
	}
	rawSnap, err := json.Marshal(snapshot)
	if err != nil {
		return nil, err
	}
	var snap BrokerUserSnapshot
	if err := json.Unmarshal(rawSnap, &snap); err != nil {
		return nil, err
	}
	if snap.RuntimeMutationFenced == nil || !*snap.RuntimeMutationFenced {
		return nil, errors.New("Held Native source has no fenced owner projection")
	}
	if snap.UID == "" || snap.Slug == "" || snap.GatewayID == "" ||
		snap.Status != "complete" || snap.RuntimeReset != nil ||
		snap.RestoreAuthority != nil || snap.CoachToken == "" {
		return nil, errors.New("Native configuration has no complete matching owner projection")
	}
	mmAccounts, err := BuildMattermostAccountsMap(snap.Slug, snap.CustomerMMUserID, snap.CoachToken, snap.ProjectAgents)
	if err != nil || mmAccounts[snap.Slug+"-coach"] == nil {
		return nil, errors.New("Held Native source broker projection is missing the owner Mattermost account")
	}

	openclawDir := sysconfig.OpenClawDir(lookup)
	customersDir := filepath.Join(openclawDir, "customers")
	agentsDir := filepath.Join(openclawDir, "agents")
	agentID := "octogee-" + snap.Slug + "-coach"
	coachName := "Octo"
	coachEmoji := "🐙"
	if snap.CoachIdentity != nil {
		if n, _ := snap.CoachIdentity["name"].(string); n != "" {
			coachName = n
		}
		if e, _ := snap.CoachIdentity["emoji"].(string); e != "" {
			coachEmoji = e
		}
	}
	var memSearch map[string]any
	if prebootconfig.PlatformOpenAIEmbeddingsEnabled(lookup) {
		memSearch = prebootconfig.PlatformOpenAIEmbeddingMemorySearch(agentID, lookup)
	}
	modelRef := prebootconfig.DefaultUserAgentModelRef
	selection := modelconfig.Input{
		Slug:           snap.Slug,
		Isolated:       true,
		Policy:         snap.ResolvedPolicy,
		BuilderDefault: snap.BuilderAgentDefault,
		House:          snap.FreeTierModelRef,
		System:         snap.SystemConfig,
		Active:         snap.BYOTActive,
	}
	coachEntry := BuildUserAgentEntry(
		snap.Slug,
		filepath.Join(customersDir, snap.Slug),
		filepath.Join(agentsDir, agentID, "agent"),
		coachName,
		coachEmoji,
		modelRef,
		true,
		true,
		memSearch,
	)
	projEntries := BuildProjectAgentEntries(
		snap.Slug,
		filepath.Join(customersDir, snap.Slug),
		agentsDir,
		snap.ProjectAgents,
		modelRef,
		true,
		lookup,
	)
	ownerEntries := append([]map[string]any{coachEntry}, projEntries...)
	selection.Mount(ownerEntries)
	defaultModels := platformModelsFromEntry(ownerEntries[0], snap.BYOTActive)

	l := &LifecycleService{
		OpenClawDir:  openclawDir,
		CustomersDir: customersDir,
		AgentsDir:    agentsDir,
		Isolated:     true,
		BuilderSlug:  snap.Slug,
		LookupEnv:    lookup,
	}
	githubAgents := map[string]string{}
	for _, pa := range snap.ProjectAgents {
		if !pa.GithubBacked || !pa.Active() {
			continue
		}
		checkout := ""
		if l.githubCheckoutReady(ctx, &snap, pa.ProjectID) {
			checkout = filepath.Join(customersDir, snap.Slug, "projects", pa.ProjectID)
		}
		githubAgents[fmt.Sprintf("octogee-%s-proj-%s-coach", snap.Slug, pa.ProjectID)] = checkout
	}
	bindings := BuildUserBindings(snap.Slug, snap.Channels, snap.ProjectAgents)

	return func(current any) (map[string]any, []string, error) {
		preserved := PreserveMountedAgentModels(current, ownerEntries)
		placeGithubProjectAgents(current, preserved, githubAgents)
		selection.Mount(preserved)
		nextAgents := ReplaceUserAgentsInFullAgentList(current, snap.Slug, preserved)
		rosterAny := make([]any, 0, len(nextAgents))
		for _, a := range nextAgents {
			rosterAny = append(rosterAny, a)
		}
		rostered := prebootconfig.GatewayAgentRoster(rosterAny, snap.Slug, lookup)
		rosteredMaps := make([]map[string]any, 0, len(rostered))
		for _, r := range rostered {
			if m, ok := r.(map[string]any); ok {
				rosteredMaps = append(rosteredMaps, m)
			}
		}
		safe := prebootconfig.BuildSafeDefaultAgent(lookup)
		rosteredMaps = OrderIsolatedGatewayRoster(append(rosteredMaps, safe), agentID, SafeDefaultAgentID)
		agentsPatch := UserAgentRosterPatch(current, snap.Slug, rosteredMaps)
		agentsPatch["ownership"] = "explicit"
		defaultsPatch := map[string]any{
			"authInheritance": map[string]any{"agentId": SafeDefaultAgentID},
		}
		if len(defaultModels) > 0 {
			defaultsPatch["models"] = defaultModels
		}
		agentsPatch["defaults"] = defaultsPatch

		accountsPatch := make(map[string]any, len(mmAccounts))
		keepIDs := make([]string, 0, len(mmAccounts))
		for k, v := range mmAccounts {
			account := maps.Clone(asMap(v))
			if k == snap.Slug+"-coach" {
				account = mountedCoachAccount(current, snap.Slug, *snap.CustomerMMUserID, snap.Channels, account)
			}
			account["baseUrl"] = mountedAccountBaseURL(current, k, account, false, lookup("MM_URL"))
			accountsPatch[k] = account
			keepIDs = append(keepIDs, k)
		}
		for k, v := range StaleProjectAgentAccountNulls(current, snap.Slug, keepIDs) {
			accountsPatch[k] = v
		}
		mergedBindings := MergeUserBindings(asMap(current)["bindings"], []string{snap.Slug}, bindings)
		patch := map[string]any{
			"agents":   agentsPatch,
			"bindings": mergedBindings,
			"channels": map[string]any{
				"mattermost": map[string]any{
					"accounts": accountsPatch,
				},
			},
		}
		if _, set := asMap(asMap(current)["commands"])["ownerAllowFrom"]; !set {
			patch["commands"] = map[string]any{
				"ownerAllowFrom": []any{"mattermost:" + *snap.CustomerMMUserID},
			}
		}
		replacePaths := UserConfigAgentRosterReplacePaths(current, snap.Slug, []string{SafeDefaultAgentID})
		return patch, replacePaths, nil
	}, nil
}

func platformModelsFromEntry(entry map[string]any, byotActive bool) map[string]any {
	if byotActive {
		return nil
	}
	model := asMap(entry["model"])
	if model == nil {
		return nil
	}
	out := map[string]any{}
	if p, ok := model["primary"].(string); ok && platformCatalogModelRefs[p] {
		out[p] = map[string]any{}
	}
	var fb []any
	switch v := model["fallbacks"].(type) {
	case []string:
		for _, s := range v {
			fb = append(fb, s)
		}
	case []any:
		fb = v
	}
	for _, raw := range fb {
		if s, ok := raw.(string); ok && platformCatalogModelRefs[s] {
			out[s] = map[string]any{}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
