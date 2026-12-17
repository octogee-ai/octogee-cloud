package prebootconfig

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/byosubsyncback"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
)

const (
	secretResolverProvider     = "gcp-secret-manager"
	anthropicDefaultProfileID  = "anthropic:default"
	openRouterBrokerProviderID = OpenRouterPlatformProviderID
	openRouterBrokerProfileID  = openRouterBrokerProviderID + ":default"
	openRouterPlatformMarker   = ".platform-openrouter-managed"
	openAIBrokerProviderID     = OpenAIPlatformProviderID
	openAIBrokerProfileID      = openAIBrokerProviderID + ":default"
	openAIPlatformMarker       = ".platform-openai-managed"
	vertexBrokerProviderID     = VertexPlatformProviderID
	vertexBrokerProfileID      = vertexBrokerProviderID + ":default"
	vertexPlatformMarker       = ".platform-vertex-managed"
	metaBrokerProviderID       = MetaPlatformProviderID
	metaBrokerProfileID        = metaBrokerProviderID + ":default"
	metaPlatformMarker         = ".platform-meta-managed"
	openAICompletionsAPI       = "openai-completions"
	openAIResponsesAPI         = "openai-responses"
	anthropicMessagesAPI       = "anthropic-messages"
)

var (
	configMutationConflictRe = regexp.MustCompile(`(?i)ConfigMutationConflictError|config changed since last load`)
	cliConflictRetryDelays   = []time.Duration{1 * time.Second, 2 * time.Second, 4 * time.Second}
)

type BrokerCatalogModelInput struct {
	Model              string
	API                string
	ModelBaseURL       string
	ContextTokens      int
	Input              []string
	HasMaxOutputTokens bool
	MaxOutputTokens    int
	HasReasoning       bool
	Reasoning          bool
}

type BrokerCatalogInput struct {
	BaseURL string
	Models  []BrokerCatalogModelInput
}

type BrokerCatalogOptions struct {
	OpenRouter *BrokerCatalogInput
	OpenAI     *BrokerCatalogInput
	Vertex     *BrokerCatalogInput
	Meta       *BrokerCatalogInput
}

type PlatformBrokerProfileSurfaces struct {
	OpenRouter bool
	OpenAI     bool
	Vertex     bool
	Meta       bool
}

type AuthProfileKeyRef struct {
	Source   string `json:"source"`
	Provider string `json:"provider"`
	ID       string `json:"id"`
}

type AuthProfileAPIKeyTarget struct {
	Type                string            `json:"type"`
	Path                string            `json:"path"`
	Ref                 AuthProfileKeyRef `json:"ref"`
	AgentID             string            `json:"agentId"`
	AuthProfileProvider string            `json:"authProfileProvider"`
}

type OpenClawSecretsPlan struct {
	Version         int                       `json:"version"`
	ProtocolVersion int                       `json:"protocolVersion"`
	GeneratedAt     string                    `json:"generatedAt"`
	GeneratedBy     string                    `json:"generatedBy"`
	Targets         []AuthProfileAPIKeyTarget `json:"targets"`
}

type OpenClawSecretsApplyError struct {
	Message string
	Status  *int
}

func (e *OpenClawSecretsApplyError) Error() string {
	return e.Message
}

type BrokerProfileSweepOptions struct {
	AgentsDir     string
	OpenRouter    *BrokerCatalogInput
	OpenAI        *BrokerCatalogInput
	Vertex        *BrokerCatalogInput
	Meta          *BrokerCatalogInput
	LogFn         func(string)
	ReadAuthStore func(ctx context.Context, agentDir string) (map[string]any, error)
	SecretsApply  func(ctx context.Context, plan OpenClawSecretsPlan) error
	Sleep         func(context.Context, time.Duration) error
}

type BrokerProfileSweepResult struct {
	Materialized   int
	Deferred       []string
	DeferralReason string
}

func AgentModelTokenSecretID(agentID, provider string) string {
	if provider == "" || provider == "anthropic" {
		return "agent-model-token-" + agentID
	}
	return "agent-model-token-" + provider + "-" + agentID
}

func catalogModelFromEntry(entry ModelCatalogEntry) BrokerCatalogModelInput {
	return BrokerCatalogModelInput{
		Model:              entry.ID,
		ContextTokens:      entry.ContextTokens,
		Input:              entry.Input,
		HasMaxOutputTokens: entry.HasMaxOutputTokens,
		MaxOutputTokens:    entry.MaxOutputTokens,
		HasReasoning:       entry.HasReasoning,
		Reasoning:          entry.Reasoning,
	}
}

func OpenRouterCatalogInputForBaseURL(baseURL string) BrokerCatalogInput {
	entries := ModelCatalogForProvider("openrouter")
	models := make([]BrokerCatalogModelInput, len(entries))
	for i, e := range entries {
		models[i] = catalogModelFromEntry(e)
	}
	return BrokerCatalogInput{BaseURL: baseURL, Models: models}
}

func OpenAICatalogInputForBaseURL(baseURL string) BrokerCatalogInput {
	entries := ModelCatalogForProvider("openai")
	models := make([]BrokerCatalogModelInput, len(entries))
	for i, e := range entries {
		models[i] = catalogModelFromEntry(e)
	}
	return BrokerCatalogInput{BaseURL: baseURL, Models: models}
}

func MetaCatalogInputForBaseURL(baseURL string) BrokerCatalogInput {
	entries := ModelCatalogForProvider("meta")
	models := make([]BrokerCatalogModelInput, len(entries))
	for i, e := range entries {
		models[i] = catalogModelFromEntry(e)
	}
	return BrokerCatalogInput{BaseURL: baseURL, Models: models}
}

func VertexCatalogInputForBaseURL(baseURL string) BrokerCatalogInput {
	openAIBase := strings.TrimRight(baseURL, "/") + "/v1"
	entries := ModelCatalogForProvider("vertex")
	models := make([]BrokerCatalogModelInput, len(entries))
	for i, e := range entries {
		m := catalogModelFromEntry(e)
		m.Model = strings.TrimPrefix(e.ID, "vertex/")
		if e.API == openAICompletionsAPI {
			m.API = openAICompletionsAPI
			m.ModelBaseURL = openAIBase
		}
		models[i] = m
	}
	return BrokerCatalogInput{BaseURL: baseURL, Models: models}
}

func PlatformBrokerCatalogOpts(lookup func(string) string) BrokerCatalogOptions {
	var opts BrokerCatalogOptions
	if u := strings.TrimSpace(lookup("OPENROUTER_BASE_URL")); u != "" {
		v := OpenRouterCatalogInputForBaseURL(u)
		opts.OpenRouter = &v
	}
	if u := strings.TrimSpace(lookup("PLATFORM_OPENAI_BASE_URL")); u != "" {
		v := OpenAICatalogInputForBaseURL(u)
		opts.OpenAI = &v
	}
	if u := strings.TrimSpace(lookup("PLATFORM_META_BASE_URL")); u != "" {
		v := MetaCatalogInputForBaseURL(u)
		opts.Meta = &v
	}
	if u := strings.TrimSpace(lookup("PLATFORM_VERTEX_BASE_URL")); u != "" {
		v := VertexCatalogInputForBaseURL(u)
		opts.Vertex = &v
	}
	return opts
}

func brokerModelConfigMap(m BrokerCatalogModelInput) map[string]any {
	out := map[string]any{
		"id":   m.Model,
		"name": m.Model,
	}
	if m.API != "" {
		out["api"] = m.API
	}
	if m.ModelBaseURL != "" {
		out["baseUrl"] = m.ModelBaseURL
	}
	if m.ContextTokens > 0 {
		out["contextTokens"] = m.ContextTokens
		out["contextWindow"] = m.ContextTokens
	}
	if m.Input != nil {
		arr := make([]any, len(m.Input))
		for i, v := range m.Input {
			arr[i] = v
		}
		out["input"] = arr
	}
	if m.HasMaxOutputTokens {
		out["maxTokens"] = m.MaxOutputTokens
	}
	if m.HasReasoning {
		out["reasoning"] = m.Reasoning
	}
	return out
}

func readJSONObjectFile(pathname string) map[string]any {
	raw, err := os.ReadFile(pathname)
	if err != nil {
		return map[string]any{}
	}
	var parsed any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return map[string]any{}
	}
	if m, ok := parsed.(map[string]any); ok && m != nil {
		return m
	}
	return map[string]any{}
}

func writeJSONObjectFile(pathname string, value any) error {
	if err := os.MkdirAll(filepath.Dir(pathname), 0o700); err != nil {
		return err
	}
	encoded, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	encoded = append(encoded, '\n')
	return os.WriteFile(pathname, encoded, 0o600)
}

type platformBrokerCatalogSpec struct {
	input      BrokerCatalogInput
	providerID string
	marker     string
	api        string
}

func brokerProviderConfigMap(input BrokerCatalogInput, api string) map[string]any {
	modelsList := make([]any, len(input.Models))
	for i, m := range input.Models {
		modelsList[i] = brokerModelConfigMap(m)
	}
	return map[string]any{
		"api":     api,
		"baseUrl": input.BaseURL,
		"models":  modelsList,
	}
}

func upsertPlatformBrokerCatalogs(agentDir string, specs []platformBrokerCatalogSpec) ([]bool, error) {
	wrote := make([]bool, len(specs))
	if len(specs) == 0 {
		return wrote, nil
	}
	modelsPath := filepath.Join(agentDir, "models.json")
	current := readJSONObjectFile(modelsPath)
	currentProviders, _ := current["providers"].(map[string]any)
	nextProviders := make(map[string]any, len(currentProviders)+len(specs))
	for k, v := range currentProviders {
		nextProviders[k] = v
	}

	anyChanged := false
	for i, spec := range specs {
		desired := brokerProviderConfigMap(spec.input, spec.api)
		nextProviders[spec.providerID] = desired
		markerPath := filepath.Join(agentDir, spec.marker)
		_, markerErr := os.Stat(markerPath)
		var existing any
		if currentProviders != nil {
			existing = currentProviders[spec.providerID]
		}
		if !sysconfig.JSONEqual(existing, desired) || markerErr != nil {
			wrote[i] = true
			anyChanged = true
		}
	}

	if !anyChanged {
		return wrote, nil
	}

	next := make(map[string]any, len(current)+1)
	for k, v := range current {
		next[k] = v
	}
	next["providers"] = nextProviders

	_, modelsStatErr := os.Stat(modelsPath)
	if !sysconfig.JSONEqual(current, next) || modelsStatErr != nil {
		if err := writeJSONObjectFile(modelsPath, next); err != nil {
			return nil, err
		}
	}

	stamp := []byte(time.Now().UTC().Format("2006-01-02T15:04:05.000Z") + "\n")
	if err := os.MkdirAll(agentDir, 0o700); err != nil {
		return nil, err
	}
	for i, spec := range specs {
		if !wrote[i] {
			continue
		}
		markerPath := filepath.Join(agentDir, spec.marker)
		if err := os.WriteFile(markerPath, stamp, 0o600); err != nil {
			return nil, err
		}
	}
	return wrote, nil
}

func upsertPlatformBrokerCatalog(agentDir string, input BrokerCatalogInput, providerID, marker, api string) (bool, error) {
	wrote, err := upsertPlatformBrokerCatalogs(agentDir, []platformBrokerCatalogSpec{{
		input:      input,
		providerID: providerID,
		marker:     marker,
		api:        api,
	}})
	if err != nil {
		return false, err
	}
	return wrote[0], nil
}

func UpsertOpenRouterBrokerCatalog(agentDir string, input BrokerCatalogInput) (bool, error) {
	return upsertPlatformBrokerCatalog(agentDir, input, openRouterBrokerProviderID, openRouterPlatformMarker, openAICompletionsAPI)
}

func UpsertOpenAIBrokerCatalog(agentDir string, input BrokerCatalogInput) (bool, error) {
	return upsertPlatformBrokerCatalog(agentDir, input, openAIBrokerProviderID, openAIPlatformMarker, openAIResponsesAPI)
}

func UpsertMetaBrokerCatalog(agentDir string, input BrokerCatalogInput) (bool, error) {
	return upsertPlatformBrokerCatalog(agentDir, input, metaBrokerProviderID, metaPlatformMarker, openAIResponsesAPI)
}

func UpsertVertexBrokerCatalog(agentDir string, input BrokerCatalogInput) (bool, error) {
	return upsertPlatformBrokerCatalog(agentDir, input, vertexBrokerProviderID, vertexPlatformMarker, anthropicMessagesAPI)
}

type desiredPlatformBrokerProfile struct {
	profileID string
	provider  string
	secretID  string
}

func desiredPlatformBrokerProfiles(agentID string, surfaces PlatformBrokerProfileSurfaces) []desiredPlatformBrokerProfile {
	profiles := []desiredPlatformBrokerProfile{
		{
			profileID: anthropicDefaultProfileID,
			provider:  "anthropic",
			secretID:  AgentModelTokenSecretID(agentID, "anthropic"),
		},
	}
	if surfaces.OpenRouter {
		profiles = append(profiles, desiredPlatformBrokerProfile{
			profileID: openRouterBrokerProfileID,
			provider:  openRouterBrokerProviderID,
			secretID:  AgentModelTokenSecretID(agentID, "openrouter"),
		})
	}
	if surfaces.OpenAI {
		profiles = append(profiles, desiredPlatformBrokerProfile{
			profileID: openAIBrokerProfileID,
			provider:  openAIBrokerProviderID,
			secretID:  AgentModelTokenSecretID(agentID, "openai"),
		})
	}
	if surfaces.Meta {
		profiles = append(profiles, desiredPlatformBrokerProfile{
			profileID: metaBrokerProfileID,
			provider:  metaBrokerProviderID,
			secretID:  AgentModelTokenSecretID(agentID, "meta"),
		})
	}
	if surfaces.Vertex {
		profiles = append(profiles, desiredPlatformBrokerProfile{
			profileID: vertexBrokerProfileID,
			provider:  vertexBrokerProviderID,
			secretID:  AgentModelTokenSecretID(agentID, "vertex"),
		})
	}
	return profiles
}

func profileRefMatches(stored any, desire desiredPlatformBrokerProfile) bool {
	rec, ok := stored.(map[string]any)
	if !ok || rec == nil {
		return false
	}
	if rec["type"] != "api_key" || rec["provider"] != desire.provider {
		return false
	}
	keyRef, ok := rec["keyRef"].(map[string]any)
	return ok && keyRef != nil && keyRef["id"] == desire.secretID
}

func defaultReadAuthStore(ctx context.Context, agentDir string) (map[string]any, error) {
	raw, err := byosubsyncback.NodeStoreReader{}.ReadAuthProfileStore(ctx, agentDir)
	if err != nil {
		return nil, err
	}
	if raw == nil || *raw == "" {
		return map[string]any{}, nil
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(*raw), &parsed); err != nil || parsed == nil {
		return map[string]any{}, nil
	}
	return parsed, nil
}

func MissingPlatformBrokerProfileTargets(
	ctx context.Context,
	agentDir string,
	agentID string,
	surfaces PlatformBrokerProfileSurfaces,
	readStore func(ctx context.Context, agentDir string) (map[string]any, error),
) ([]AuthProfileAPIKeyTarget, error) {
	if readStore == nil {
		readStore = defaultReadAuthStore
	}
	store, err := readStore(ctx, agentDir)
	if err != nil {
		return nil, err
	}
	profiles, _ := store["profiles"].(map[string]any)
	desires := desiredPlatformBrokerProfiles(agentID, surfaces)
	var missing []AuthProfileAPIKeyTarget
	for _, d := range desires {
		var stored any
		if profiles != nil {
			stored = profiles[d.profileID]
		}
		if profileRefMatches(stored, d) {
			continue
		}
		missing = append(missing, AuthProfileAPIKeyTarget{
			Type: "auth-profiles.api_key.key",
			Path: "profiles." + d.profileID + ".key",
			Ref: AuthProfileKeyRef{
				Source:   "exec",
				Provider: secretResolverProvider,
				ID:       d.secretID,
			},
			AgentID:             agentID,
			AuthProfileProvider: d.provider,
		})
	}
	return missing, nil
}

func BuildOpenClawSecretsPlan(targets []AuthProfileAPIKeyTarget, now func() time.Time) OpenClawSecretsPlan {
	if now == nil {
		now = time.Now
	}
	copied := make([]AuthProfileAPIKeyTarget, len(targets))
	copy(copied, targets)
	return OpenClawSecretsPlan{
		Version:         1,
		ProtocolVersion: 1,
		GeneratedAt:     now().UTC().Format("2006-01-02T15:04:05.000Z"),
		GeneratedBy:     "manual",
		Targets:         copied,
	}
}

func parseSecretsCLIResult(stdout string) (map[string]any, error) {
	var parsed map[string]any
	if err := json.Unmarshal([]byte(stdout), &parsed); err != nil || parsed == nil {
		return nil, &OpenClawSecretsApplyError{Message: "openclaw secrets apply returned invalid JSON"}
	}
	return parsed, nil
}

func applySecretsPlanWithCLIOnce(ctx context.Context, plan OpenClawSecretsPlan) error {
	dir, err := os.MkdirTemp("", "octogee-secrets-plan-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	filename := filepath.Join(dir, "plan.json")
	encoded, err := json.Marshal(plan)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filename, encoded, 0o600); err != nil {
		return err
	}
	runCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(runCtx, "openclaw", "secrets", "apply", "--from", filename, "--allow-exec", "--json")
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		var statusPtr *int
		detail := fmt.Sprintf("command failed (%v)", err)
		if errors.As(err, &exitErr) {
			code := exitErr.ExitCode()
			statusPtr = &code
			if len(out) > 0 {
				if res, parseErr := parseSecretsCLIResult(string(out)); parseErr == nil {
					if errObj, ok := res["error"].(map[string]any); ok {
						if msg, ok := errObj["message"].(string); ok && msg != "" {
							detail = msg
						}
					}
				}
			} else {
				detail = fmt.Sprintf("command failed (%d)", code)
			}
		}
		return &OpenClawSecretsApplyError{
			Message: "openclaw secrets apply refused: " + detail,
			Status:  statusPtr,
		}
	}
	res, err := parseSecretsCLIResult(string(out))
	if err != nil {
		return err
	}
	if res["mode"] != "write" {
		return &OpenClawSecretsApplyError{Message: "openclaw secrets apply did not acknowledge a write"}
	}
	if _, ok := res["changed"].(bool); !ok {
		return &OpenClawSecretsApplyError{Message: "openclaw secrets apply did not acknowledge a write"}
	}
	return nil
}

func defaultSleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func ApplyOpenClawSecretsPlan(
	ctx context.Context,
	plan OpenClawSecretsPlan,
	applyFn func(context.Context, OpenClawSecretsPlan) error,
	logFn func(string),
	sleepFn func(context.Context, time.Duration) error,
) error {
	if len(plan.Targets) == 0 {
		return nil
	}
	if applyFn != nil {
		return applyFn(ctx, plan)
	}
	if sleepFn == nil {
		sleepFn = defaultSleep
	}
	for attempt := 0; ; attempt++ {
		err := applySecretsPlanWithCLIOnce(ctx, plan)
		if err == nil {
			if attempt > 0 && logFn != nil {
				suffix := "ies"
				if attempt == 1 {
					suffix = "y"
				}
				logFn(fmt.Sprintf("[secrets-apply] succeeded after %d config mutation conflict retr%s", attempt, suffix))
			}
			return nil
		}
		var applyErr *OpenClawSecretsApplyError
		if !errors.As(err, &applyErr) || !configMutationConflictRe.MatchString(applyErr.Message) || attempt >= len(cliConflictRetryDelays) {
			return err
		}
		delay := cliConflictRetryDelays[attempt]
		if logFn != nil {
			logFn(fmt.Sprintf("[secrets-apply] config mutation conflict on attempt %d/%d; retrying in %dms", attempt+1, len(cliConflictRetryDelays)+1, delay.Milliseconds()))
		}
		if sErr := sleepFn(ctx, delay); sErr != nil {
			return sErr
		}
	}
}

type agentMaterializeOutcome struct {
	agentID         string
	catalogWrote    bool
	openAIWrote     bool
	vertexWrote     bool
	metaWrote       bool
	missingProfiles []AuthProfileAPIKeyTarget
}

func isBrokerResolvableAgentID(agentID string) bool {
	return identity.ParseAgentID(agentID).Kind != identity.AgentKindUnknown
}

func catalogState(configured *BrokerCatalogInput, wrote bool) string {
	if configured == nil {
		return "unconfigured"
	}
	if wrote {
		return "written"
	}
	return "ok"
}

func MaterializeBrokerProfilesForAgents(ctx context.Context, agentIDs []string, opts BrokerProfileSweepOptions) BrokerProfileSweepResult {
	agentsDir := opts.AgentsDir
	if agentsDir == "" {
		openclawDir := strings.TrimSpace(os.Getenv("OPENCLAW_DIR"))
		if openclawDir == "" {
			openclawDir = "/home/node/.openclaw"
		}
		agentsDir = filepath.Join(openclawDir, "agents")
	}
	surfaces := PlatformBrokerProfileSurfaces{
		OpenRouter: opts.OpenRouter != nil,
		OpenAI:     opts.OpenAI != nil,
		Vertex:     opts.Vertex != nil,
		Meta:       opts.Meta != nil,
	}

	seen := make(map[string]bool, len(agentIDs))
	var prepared []agentMaterializeOutcome
	var deferred []string
	var deferralReason string

	for _, agentID := range agentIDs {
		if seen[agentID] {
			continue
		}
		seen[agentID] = true
		if !isBrokerResolvableAgentID(agentID) {
			if agentID != "octogee-unmatched-route" && opts.LogFn != nil {
				opts.LogFn(fmt.Sprintf("[agent-model-token] skipping %s — not a canonical workspace or project agent id", agentID))
			}
			continue
		}
		agentHome := filepath.Join(agentsDir, agentID, "agent")
		var out agentMaterializeOutcome
		out.agentID = agentID
		var catalogSpecs []platformBrokerCatalogSpec
		openRouterIdx, openAIIdx, vertexIdx, metaIdx := -1, -1, -1, -1
		if opts.OpenRouter != nil {
			openRouterIdx = len(catalogSpecs)
			catalogSpecs = append(catalogSpecs, platformBrokerCatalogSpec{
				input:      *opts.OpenRouter,
				providerID: openRouterBrokerProviderID,
				marker:     openRouterPlatformMarker,
				api:        openAICompletionsAPI,
			})
		}
		if opts.OpenAI != nil {
			openAIIdx = len(catalogSpecs)
			catalogSpecs = append(catalogSpecs, platformBrokerCatalogSpec{
				input:      *opts.OpenAI,
				providerID: openAIBrokerProviderID,
				marker:     openAIPlatformMarker,
				api:        openAIResponsesAPI,
			})
		}
		if opts.Vertex != nil {
			vertexIdx = len(catalogSpecs)
			catalogSpecs = append(catalogSpecs, platformBrokerCatalogSpec{
				input:      *opts.Vertex,
				providerID: vertexBrokerProviderID,
				marker:     vertexPlatformMarker,
				api:        anthropicMessagesAPI,
			})
		}
		if opts.Meta != nil {
			metaIdx = len(catalogSpecs)
			catalogSpecs = append(catalogSpecs, platformBrokerCatalogSpec{
				input:      *opts.Meta,
				providerID: metaBrokerProviderID,
				marker:     metaPlatformMarker,
				api:        openAIResponsesAPI,
			})
		}
		var err error
		if len(catalogSpecs) > 0 {
			var wrote []bool
			wrote, err = upsertPlatformBrokerCatalogs(agentHome, catalogSpecs)
			if err == nil {
				if openRouterIdx >= 0 {
					out.catalogWrote = wrote[openRouterIdx]
				}
				if openAIIdx >= 0 {
					out.openAIWrote = wrote[openAIIdx]
				}
				if vertexIdx >= 0 {
					out.vertexWrote = wrote[vertexIdx]
				}
				if metaIdx >= 0 {
					out.metaWrote = wrote[metaIdx]
				}
			}
		}
		if err == nil {
			out.missingProfiles, err = MissingPlatformBrokerProfileTargets(ctx, agentHome, agentID, surfaces, opts.ReadAuthStore)
		}
		if err != nil {
			if opts.LogFn != nil {
				opts.LogFn(fmt.Sprintf("⚠ [agent-model-token] model-ready materialize failed for %s: %s", agentID, err.Error()))
			}
			deferred = append(deferred, agentID)
			if deferralReason == "" {
				deferralReason = err.Error()
			}
			continue
		}
		prepared = append(prepared, out)
	}

	appliedAgentIDs := make(map[string]bool)
	var pending []agentMaterializeOutcome
	var allTargets []AuthProfileAPIKeyTarget
	for _, a := range prepared {
		if len(a.missingProfiles) > 0 {
			pending = append(pending, a)
			allTargets = append(allTargets, a.missingProfiles...)
		}
	}
	if len(pending) > 0 {
		err := ApplyOpenClawSecretsPlan(ctx, BuildOpenClawSecretsPlan(allTargets, nil), opts.SecretsApply, opts.LogFn, opts.Sleep)
		if err == nil {
			for _, a := range pending {
				appliedAgentIDs[a.agentID] = true
			}
		} else {
			var applyErr *OpenClawSecretsApplyError
			if errors.As(err, &applyErr) && len(pending) > 1 {
				for _, a := range pending {
					singleErr := ApplyOpenClawSecretsPlan(ctx, BuildOpenClawSecretsPlan(a.missingProfiles, nil), opts.SecretsApply, opts.LogFn, opts.Sleep)
					if singleErr == nil {
						appliedAgentIDs[a.agentID] = true
					} else {
						if opts.LogFn != nil {
							opts.LogFn(fmt.Sprintf("⚠ [agent-model-token] broker profile deferred for %s — openclaw refused its secrets apply: %s", a.agentID, singleErr.Error()))
						}
						deferred = append(deferred, a.agentID)
						if deferralReason == "" {
							deferralReason = singleErr.Error()
						}
					}
				}
			} else {
				if !errors.As(err, &applyErr) && opts.LogFn != nil {
					opts.LogFn(fmt.Sprintf("⚠ [agent-model-token] model-ready secrets apply failed: %s", err.Error()))
				}
				for _, a := range pending {
					deferred = append(deferred, a.agentID)
				}
				if deferralReason == "" {
					deferralReason = err.Error()
				}
			}
		}
	}

	materialized := 0
	for _, a := range prepared {
		profilesApplied := appliedAgentIDs[a.agentID]
		profileWrote := profilesApplied && len(a.missingProfiles) > 0
		if !profileWrote && !a.catalogWrote && !a.openAIWrote && !a.vertexWrote && !a.metaWrote {
			continue
		}
		materialized++
		if opts.LogFn != nil {
			profileState := "ok"
			if len(a.missingProfiles) > 0 {
				if profilesApplied {
					profileState = "applied"
				} else {
					profileState = "deferred"
				}
			}
			opts.LogFn(fmt.Sprintf(
				"[agent-model-token] model-ready: %s (profiles %s, openrouter %s, openai %s, vertex %s, meta %s)",
				a.agentID,
				profileState,
				catalogState(opts.OpenRouter, a.catalogWrote),
				catalogState(opts.OpenAI, a.openAIWrote),
				catalogState(opts.Vertex, a.vertexWrote),
				catalogState(opts.Meta, a.metaWrote),
			))
		}
	}

	return BrokerProfileSweepResult{
		Materialized:   materialized,
		Deferred:       deferred,
		DeferralReason: deferralReason,
	}
}
