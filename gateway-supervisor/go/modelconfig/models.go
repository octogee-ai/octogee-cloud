package modelconfig

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/prebootconfig"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfiglease"
)

const defaultHouse = "platform-openai/gpt-6-luna"

var modelRef = regexp.MustCompile(`(?i)^[a-z0-9][a-z0-9._:-]*(/[a-z0-9][a-z0-9._:-]*){1,2}$`)
var catalog = func() map[string]bool {
	set := map[string]bool{}
	for _, ref := range prebootconfig.PlatformModelRefs() {
		set[ref] = true
	}
	return set
}()

type Input struct {
	Slug           string
	Isolated       bool
	Policy         any
	System         map[string]any
	BuilderDefault map[string]any
	House          string
	Active         bool
}

func asObject(v any) map[string]any { m, _ := v.(map[string]any); return m }
func text(v any) string             { s, _ := v.(string); return s }
func equal(x, y any) bool           { a, _ := json.Marshal(x); b, _ := json.Marshal(y); return bytes.Equal(a, b) }
func validRef(ref string) bool      { return len(ref) <= 128 && modelRef.MatchString(ref) }
func selection(ref string, fallbacks ...string) map[string]any {
	return map[string]any{"primary": ref, "fallbacks": append([]string{}, fallbacks...)}
}

func parseSelection(raw any, catalogOnly bool) map[string]any {
	m := asObject(raw)
	refs := []string{text(m["primary"])}
	if v, ok := m["fallbacks"]; ok {
		switch values := v.(type) {
		case []string:
			refs = append(refs, values...)
		case []any:
			for _, x := range values {
				refs = append(refs, text(x))
			}
		default:
			return nil
		}
	}
	if len(refs) > 4 {
		return nil
	}
	filtered := []string{}
	for _, ref := range refs {
		if !validRef(ref) {
			return nil
		}
		if (!catalogOnly || catalog[ref]) && !slices.Contains(filtered, ref) {
			filtered = append(filtered, ref)
		}
	}
	if len(filtered) == 0 {
		return nil
	}
	return selection(filtered[0], filtered[1:]...)
}

func (in Input) credential() (string, string) {
	if !in.Isolated {
		return "", ""
	}
	active := in.Active
	c := asObject(in.System["modelCredential"])
	if c != nil {
		active = c["active"] == true
	} else {
		c = asObject(in.System["byot"])
	}
	if !active {
		return "", ""
	}
	provider := text(c["provider"])
	ref := text(c["model"])
	switch provider {
	case "openai":
		if ref == "" {
			ref = "openai/gpt-5"
		}
	case "openai-codex":
		if ref == "" {
			ref = "openai/gpt-5.6-luna"
		}
	case "claude-cli":
		if ref == "" {
			ref = "claude-cli/claude-opus-5"
		}
	case "google-plan":
		if ref == "" {
			ref = "google/gemini-4-hydrogen"
		}
	case "openai-compatible", "openrouter", "minimax", "grok":
		if ref != "" {
			ref = "custom-" + in.Slug + "/" + ref
		}
	default:
		return "anthropic", ""
	}
	if !validRef(ref) {
		return "", ""
	}
	return provider, ref
}

// SubscriptionProvider returns the broker provider of an isolated OAuth selection.
func (in Input) SubscriptionProvider() string {
	provider, _ := in.credential()
	switch provider {
	case "openai-codex":
		return "openai"
	case "google-plan":
		return "google"
	case "claude-cli":
		return "anthropic"
	}
	return ""
}

func (in Input) forAgent(id string) (map[string]any, bool) {
	provider, byotModel := in.credential()
	house := in.House
	if !catalog[house] {
		house = defaultHouse
	}
	if provider == "" && asObject(in.Policy)["modelAccess"] == "house_only" {
		return selection(house), true
	}
	if picked := parseSelection(asObject(in.System["agentModels"])[id], !in.Isolated); picked != nil {
		return picked, false
	}
	if id == "octogee-"+in.Slug+"-coach" && byotModel != "" {
		return selection(byotModel, house), false
	}
	if def := parseSelection(in.BuilderDefault, true); def != nil {
		return def, false
	}
	return selection(prebootconfig.DefaultUserAgentModelRef), false
}

// SafeModelRef returns the catalog model a shared mount pins an owned agent's
// unusable model selection to.
func (in Input) SafeModelRef() string {
	if asObject(in.Policy)["modelAccess"] == "house_only" {
		if catalog[in.House] {
			return in.House
		}
		return defaultHouse
	}
	if primary := text(asObject(asObject(in.System["agentModels"])["octogee-"+in.Slug+"-coach"])["primary"]); catalog[primary] {
		return primary
	}
	if catalogSelection(in.BuilderDefault) {
		return text(in.BuilderDefault["primary"])
	}
	return defaultHouse
}

func catalogSelection(raw any) bool {
	m := asObject(raw)
	if !catalog[text(m["primary"])] {
		return false
	}
	switch fallbacks := m["fallbacks"].(type) {
	case []string:
		return !slices.ContainsFunc(fallbacks, func(ref string) bool { return !catalog[ref] })
	case []any:
		return !slices.ContainsFunc(fallbacks, func(ref any) bool { return !catalog[text(ref)] })
	}
	return false
}

func (in Input) owns(id string) bool {
	parsed := identity.ParseAgentID(id)
	return parsed.Kind != identity.AgentKindUnknown && parsed.Username == in.Slug
}

func (in Input) apply(id string, entry map[string]any, keyed bool) bool {
	if !in.owns(id) || entry == nil {
		return false
	}
	model, trim := in.forAgent(id)
	changed := !equal(entry["model"], model)
	if changed {
		entry["model"] = model
	}
	if id != "octogee-"+in.Slug+"-coach" {
		return changed
	}
	current := asObject(entry["tools"])
	tools := maps.Clone(current)
	if trim {
		if tools == nil {
			tools = map[string]any{}
		}
		if _, has := tools["allow"]; has && keyed {
			tools["allow"] = nil
		} else {
			delete(tools, "allow")
		}
		tools["profile"] = "minimal"
		tools["alsoAllow"] = houseTools
	} else if tools["profile"] == "minimal" && (equal(tools["alsoAllow"], houseTools) || equal(tools["alsoAllow"], legacyHouseTools)) {
		if keyed {
			tools["profile"] = nil
			tools["alsoAllow"] = nil
		} else {
			delete(tools, "profile")
			delete(tools, "alsoAllow")
		}
	}
	if equal(current, tools) {
		return changed
	}
	if len(tools) == 0 {
		delete(entry, "tools")
	} else {
		entry["tools"] = tools
	}
	return true
}

func (in Input) Mount(entries []map[string]any) {
	for _, entry := range entries {
		in.apply(text(entry["id"]), entry, false)
	}
}

func (in Input) Patch(current any) (map[string]any, []string, error) {
	if !identity.IsValidUsername(in.Slug) {
		return nil, nil, errors.New("invalid model owner")
	}
	agents := asObject(asObject(current)["agents"])
	ids := map[string]bool{}
	patch := map[string]any{}
	paths := []string{}
	declared := map[string]any{}
	existing := asObject(asObject(agents["defaults"])["models"])
	visit := func(id string, entry map[string]any, keyed bool) bool {
		if !in.owns(id) || entry == nil {
			return false
		}
		ids[id] = true
		changed := in.apply(id, entry, keyed)
		model := asObject(entry["model"])
		refs, _ := model["fallbacks"].([]string)
		for _, ref := range append([]string{text(model["primary"])}, refs...) {
			if _, known := existing[ref]; known {
				continue
			}
			if catalog[ref] && strings.HasPrefix(ref, "platform-") {
				declared[ref] = prebootconfig.CanonicalUserModelDefinition(ref)
			}
		}
		return changed
	}
	if keyed := asObject(agents["entries"]); keyed != nil {
		entries := map[string]any{}
		for id, raw := range keyed {
			entry := maps.Clone(asObject(raw))
			if visit(id, entry, true) {
				update := map[string]any{"model": entry["model"]}
				prefix := "agents.entries." + id
				paths = append(paths, prefix+".model.fallbacks")
				if !equal(entry["tools"], asObject(raw)["tools"]) {
					update["tools"] = entry["tools"]
					paths = append(paths, prefix+".tools.alsoAllow")
					if asObject(raw)["tools"] != nil && asObject(asObject(raw)["tools"])["allow"] != nil {
						paths = append(paths, prefix+".tools.allow")
					}
				}
				entries[id] = update
			}
		}
		if len(entries) > 0 {
			patch["entries"] = entries
		}
	} else if list, ok := agents["list"].([]any); ok {
		full := slices.Clone(list)
		for i, raw := range list {
			entry := maps.Clone(asObject(raw))
			if visit(text(entry["id"]), entry, false) {
				full[i] = entry
				patch["list"] = full
			}
		}
		if patch["list"] != nil {
			paths = []string{"agents.list", "agents.list[].model.fallbacks", "agents.list[].tools.alsoAllow"}
		}
	}
	if !ids["octogee-"+in.Slug+"-coach"] {
		return nil, nil, errors.New("model owner is not mounted")
	}
	if len(declared) > 0 {
		patch["defaults"] = map[string]any{"models": declared}
	}
	if len(patch) == 0 {
		return nil, nil, nil
	}
	slices.Sort(paths)
	return map[string]any{"agents": patch}, paths, nil
}

func Apply(ctx context.Context, dir string, in Input, call func(context.Context, string, map[string]any) (json.RawMessage, error)) error {
	var lease *sysconfiglease.SyncLease
	for _, delay := range []time.Duration{0, 250 * time.Millisecond, 750 * time.Millisecond} {
		if delay > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(delay):
			}
		}
		l, err := sysconfiglease.AcquireSyncLease(sysconfiglease.SyncLeaseOptions{OpenClawDir: dir})
		if err != nil {
			return err
		}
		if l != nil {
			lease = l
			break
		}
	}
	if lease == nil {
		return errors.New("system config writer lock is busy")
	}
	defer lease.Release()
	for attempt := 0; attempt < 3; attempt++ {
		raw, err := call(ctx, "config.get", map[string]any{})
		if err != nil {
			return err
		}
		var snapshot struct {
			Config map[string]any `json:"config"`
			Hash   string         `json:"hash"`
		}
		if json.Unmarshal(raw, &snapshot) != nil || snapshot.Hash == "" || snapshot.Config == nil {
			return errors.New("invalid config response")
		}
		patch, paths, err := in.Patch(snapshot.Config)
		if err != nil || patch == nil {
			return err
		}
		data, err := json.Marshal(patch)
		if err != nil {
			return err
		}
		params := map[string]any{"raw": string(data), "baseHash": snapshot.Hash}
		if len(paths) > 0 {
			params["replacePaths"] = paths
		}
		receipt, err := call(ctx, "config.patch", params)
		if err != nil {
			low := strings.ToLower(err.Error())
			if strings.Contains(low, "base hash") || strings.Contains(low, "config changed since last load") {
				continue
			}
			return err
		}
		var result struct {
			OK bool `json:"ok"`
		}
		if json.Unmarshal(receipt, &result) != nil || !result.OK {
			return fmt.Errorf("config patch rejected")
		}
		return nil
	}
	return errors.New("model sync config changed during all attempts")
}

var houseTools = []string{
	"read",
	"write",
	"edit",
	"web_search",
	"web_fetch",
	"brave_search",
	"tavily_search",
	"tavily_extract",
	"memory_search",
	"memory_get",
	"octogee_chat_search",
	"octogee_chat_history",
	"octogee_chat_set_identity",
	"octogee_connection_request",
	"octogee_ask_ops",
	"octogee_google_calendar_events",
	"octogee_google_calendar_create",
	"octogee_google_calendar_create_approved",
	"octogee_google_calendar_update",
	"octogee_google_calendar_update_approved",
	"octogee_google_calendar_delete",
	"octogee_google_calendar_delete_approved",
	"octogee_google_gmail_search",
	"octogee_google_gmail_get",
	"octogee_google_gmail_triage",
	"octogee_google_gmail_triage_approved",
	"octogee_google_gmail_draft_create",
	"octogee_google_gmail_draft_create_approved",
	"octogee_google_gmail_draft_send",
	"octogee_google_gmail_draft_send_approved",
	"octogee_google_drive_read",
	"octogee_google_docs_read",
	"octogee_google_docs_write",
	"octogee_google_contacts_read",
	"octogee_google_tasks_lists",
	"octogee_google_tasks_list",
	"octogee_google_tasks_add",
	"octogee_google_tasks_add_approved",
	"octogee_google_tasks_update",
	"octogee_google_tasks_update_approved",
	"octogee_google_sheets_read",
	"octogee_google_sheets_write",
	"octogee_obsidian_read",
	"octogee_obsidian_write",
	"octogee_owner_automations",
	"octogee_project_create",
	"octogee_project_list",
	"workspace_commit",
	"octogee_project_commit",
	"octogee_project_capability",
	"octogee_project_build",
	"octogee_project_test",
	"octogee_project_preview",
	"octogee_project_run_status",
	"octogee_project_publish",
	"octogee_project_rollback",
	"octogee_project_services",
	"octogee_project_server_logs",
	"octogee_project_attach_services",
	"octogee_project_deploy_rules",
	"octogee_project_enable_database",
	"octogee_project_deploy_database",
	"octogee_project_restore_database",
	"octogee_project_set_recipe",
	"octogee_board_list",
	"octogee_board_card_read",
	"octogee_board_card_create",
	"octogee_board_card_update",
	"octogee_board_card_move",
	"octogee_board_card_comment",
}
var legacyHouseTools = slices.Insert(slices.Clone(houseTools), 3, "apply_patch")
