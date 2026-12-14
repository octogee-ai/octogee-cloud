package provisioner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/mmsecrets"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/prebootconfig"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
)

const (
	PlatformMattermostBaseURL    = "http://mattermost.octogee.svc.cluster.local:8065"
	SafeDefaultAgentID           = "octogee-unmatched-route"
	PlatformModelPolicyAllowPath = "agents.defaults.modelPolicy"
)

var (
	retryAfterRe            = regexp.MustCompile(`(?i)\brate limit exceeded\b.*?\bretry after (\d+)s\b`)
	persistedFailedRe       = regexp.MustCompile(`config\.patch persisted but was not applied to the active Gateway \(failed\)`)
	persistedSupersededRe   = regexp.MustCompile(`config\.patch persisted but was not applied to the active Gateway \(superseded\)`)
	destructiveArrayGuardRe = regexp.MustCompile(`(?i)would remove entries from array path`)
	agentRosterDropGuardRe  = regexp.MustCompile(`(?i)would drop agent roster entries without an explicit deletion`)
	redactedPlaceholderRe   = regexp.MustCompile(`(?i)redacted id placeholder with no matching original value`)
	blockedObjectKeys       = map[string]bool{
		"__proto__":   true,
		"prototype":   true,
		"constructor": true,
	}
	productivityToolNames = []string{
		"exec", "process", "bash", "read", "write", "edit", "apply_patch", "glob", "grep",
		"memory_search", "memory_get", "cron", "gateway", "sessions_spawn", "sessions_send",
		"sessions_list", "sessions_history", "session_status", "agents_list", "subagents", "nodes", "tts",
	}
	projectAgentAllowedTools = []string{
		"read", "write", "edit", "apply_patch", "web_search", "web_fetch",
		"memory_search", "memory_get", "image", "message",
	}
	projectAgentDeniedTools = []string{
		"exec", "process", "bash", "browser", "canvas", "cron", "gateway",
		"sessions_spawn", "sessions_send", "sessions_list", "sessions_history",
		"session_status", "agents_list", "subagents", "nodes", "tts",
	}
	userWorkflowTools = []string{
		"read", "write", "edit", "apply_patch", "web_search", "web_fetch",
		"memory_search", "memory_get", "image", "message",
	}
)

type ConfigCache struct {
	mu      sync.Mutex
	Current any
	Hash    string
}

func (c *ConfigCache) read() (any, string) {
	if c == nil {
		return nil, ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.Current, c.Hash
}

func (c *ConfigCache) Invalidate() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.Current = nil
	c.Hash = ""
}

func (c *ConfigCache) Seed(cfg any, hash string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.Current = cfg
	c.Hash = hash
}

type ApplyConfigPatchArgs struct {
	BuildPatch           func(current any) (any, error)
	BuildReplacePaths    func(current any) []string
	LogPrefix            string
	SkipIfAlreadyApplied bool
	BeforeRetry          func(context.Context) (bool, error)
}

type ApplyConfigPatchOptions struct {
	RPC            GatewayRPCClient
	Cache          *ConfigCache
	Log            func(string)
	InitialBackoff time.Duration
	MaxBackoff     time.Duration
	MaxRetries     int
	TotalDeadline  time.Duration
}

type AppliedConfigPatchReceipt struct {
	Mode       string
	Attempts   int
	Noop       bool
	Superseded bool
}

func IsPermanentConfigPatchFailure(err error) bool {
	var wire *OpenclawWireError
	if !errors.As(err, &wire) {
		return false
	}
	if wire.Code == "auth-failed" {
		low := strings.ToLower(wire.Message)
		return low != "gateway starting; retry shortly" && low != "user profile catalog is not ready"
	}
	if wire.Code == "invalid-patch" || wire.Code == "invalid-response" {
		return true
	}
	if wire.Code == "rpc-error" {
		return redactedPlaceholderRe.MatchString(wire.Message) ||
			destructiveArrayGuardRe.MatchString(wire.Message) ||
			agentRosterDropGuardRe.MatchString(wire.Message)
	}
	return false
}

func parseRetryAfterDelay(msg string) (time.Duration, bool) {
	m := retryAfterRe.FindStringSubmatch(msg)
	if len(m) < 2 {
		return 0, false
	}
	secs, err := strconv.Atoi(m[1])
	if err != nil || secs < 0 {
		return 0, false
	}
	return time.Duration(secs) * time.Second, true
}

func mergePatchValueAlreadyApplied(current, patch any) bool {
	switch pv := patch.(type) {
	case []any:
		cv, ok := current.([]any)
		if !ok || len(cv) != len(pv) {
			return false
		}
		for i := range pv {
			if !mergePatchValueAlreadyApplied(cv[i], pv[i]) {
				return false
			}
		}
		return true
	case map[string]any:
		cm, ok := current.(map[string]any)
		if !ok || cm == nil {
			return false
		}
		for k, val := range pv {
			curVal, present := cm[k]
			if val == nil {
				if present {
					return false
				}
				continue
			}
			if !present || !mergePatchValueAlreadyApplied(curVal, val) {
				return false
			}
		}
		return true
	default:
		return reflect.DeepEqual(current, patch)
	}
}

func normalizePatchAny(v any) (any, error) {
	if v == nil {
		return nil, nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var out any
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func ApplyConfigPatch(ctx context.Context, args ApplyConfigPatchArgs, opts ApplyConfigPatchOptions) (AppliedConfigPatchReceipt, error) {
	logFn := opts.Log
	if logFn == nil {
		logFn = func(string) {}
	}
	initialBackoff := opts.InitialBackoff
	if initialBackoff <= 0 {
		initialBackoff = 250 * time.Millisecond
	}
	maxBackoff := opts.MaxBackoff
	if maxBackoff <= 0 {
		maxBackoff = 5 * time.Second
	}
	maxRetries := opts.MaxRetries
	if maxRetries <= 0 {
		maxRetries = 10
	}
	totalDeadline := opts.TotalDeadline
	if totalDeadline <= 0 {
		totalDeadline = 120 * time.Second
	}
	deadline := time.Now().Add(totalDeadline)
	backoff := initialBackoff

	for attempt := 1; ; attempt++ {
		if ctx.Err() != nil {
			return AppliedConfigPatchReceipt{}, ctx.Err()
		}
		current, hash := opts.Cache.read()
		if current == nil || hash == "" {
			res, err := opts.RPC.ConfigGet(ctx)
			if err != nil {
				if attempt >= maxRetries || IsPermanentConfigPatchFailure(err) || time.Now().After(deadline) {
					return AppliedConfigPatchReceipt{}, err
				}
				opts.Cache.Invalidate()
				if err := sleepCtx(ctx, minDuration(backoff, time.Until(deadline))); err != nil {
					return AppliedConfigPatchReceipt{}, err
				}
				backoff = minDuration(backoff*2, maxBackoff)
				continue
			}
			current = res.Config
			hash = res.Hash
			opts.Cache.Seed(current, hash)
		}

		rawPatch, err := args.BuildPatch(current)
		if err != nil {
			return AppliedConfigPatchReceipt{}, err
		}
		patchNorm, err := normalizePatchAny(rawPatch)
		if err != nil {
			return AppliedConfigPatchReceipt{}, err
		}

		if args.SkipIfAlreadyApplied && mergePatchValueAlreadyApplied(current, patchNorm) {
			return settleConfigNoop(ctx, opts.RPC, opts.Cache, hash, attempt)
		}

		var replacePaths []string
		if args.BuildReplacePaths != nil {
			replacePaths = args.BuildReplacePaths(current)
		}
		patchRes, err := opts.RPC.ConfigPatch(ctx, patchNorm, hash, replacePaths)
		if err != nil {
			var wire *OpenclawWireError
			if errors.As(err, &wire) && wire.Code == "rpc-error" && persistedSupersededRe.MatchString(wire.Message) {
				opts.Cache.Invalidate()
				return AppliedConfigPatchReceipt{Mode: "rpc", Attempts: attempt, Superseded: true}, nil
			}
			if persistedFailedRe.MatchString(err.Error()) {
				opts.Cache.Invalidate()
			}
			if IsPermanentConfigPatchFailure(err) {
				return AppliedConfigPatchReceipt{}, err
			}
			if errors.As(err, &wire) && wire.Code == "hash-mismatch" {
				opts.Cache.Invalidate()
				if attempt >= maxRetries || time.Now().After(deadline) {
					return AppliedConfigPatchReceipt{}, err
				}
				if attempt > 1 {
					if err := sleepCtx(ctx, minDuration(backoff, time.Until(deadline))); err != nil {
						return AppliedConfigPatchReceipt{}, err
					}
					backoff = minDuration(backoff*2, maxBackoff)
				}
				continue
			}
			if attempt >= maxRetries || time.Now().After(deadline) {
				return AppliedConfigPatchReceipt{}, err
			}
			delayDur := backoff
			if hint, ok := parseRetryAfterDelay(err.Error()); ok {
				delayDur = hint
			} else {
				backoff = minDuration(backoff*2, maxBackoff)
			}
			if rem := time.Until(deadline); rem <= 0 {
				return AppliedConfigPatchReceipt{}, err
			} else if delayDur > rem {
				delayDur = rem
			}
			if err := sleepCtx(ctx, delayDur); err != nil {
				return AppliedConfigPatchReceipt{}, err
			}
			if args.BeforeRetry != nil {
				cont, brErr := args.BeforeRetry(ctx)
				if brErr != nil {
					return AppliedConfigPatchReceipt{}, brErr
				}
				if !cont {
					return AppliedConfigPatchReceipt{}, err
				}
			}
			continue
		}

		if patchRes.Noop {
			return settleConfigNoop(ctx, opts.RPC, opts.Cache, hash, attempt)
		}
		opts.Cache.Invalidate()
		logFn(fmt.Sprintf("%sconfig.patch OK attempt=%d", args.LogPrefix, attempt))
		return AppliedConfigPatchReceipt{Mode: "rpc", Attempts: attempt}, nil
	}
}

func settleConfigNoop(ctx context.Context, rpc GatewayRPCClient, cache *ConfigCache, hash string, attempts int) (AppliedConfigPatchReceipt, error) {
	current, err := rpc.ConfigGet(ctx)
	if err != nil {
		return AppliedConfigPatchReceipt{}, err
	}
	if current.Hash != hash {
		return AppliedConfigPatchReceipt{}, &OpenclawWireError{Code: "hash-mismatch", Message: "config changed before verifying live revision"}
	}
	if current.ConfigRevisionHash == "" {
		return AppliedConfigPatchReceipt{}, &OpenclawWireError{Code: "invalid-response", Message: "config.get omitted configRevisionHash"}
	}
	if current.AppliedConfigHash == current.ConfigRevisionHash {
		return AppliedConfigPatchReceipt{Mode: "rpc", Attempts: attempts, Noop: true}, nil
	}
	if _, err := rpc.ConfigApply(ctx, current.Config, current.Hash); err != nil {
		return AppliedConfigPatchReceipt{}, err
	}
	cache.Invalidate()
	applied, err := rpc.ConfigGet(ctx)
	if err != nil {
		return AppliedConfigPatchReceipt{}, err
	}
	if applied.ConfigRevisionHash != current.ConfigRevisionHash {
		return AppliedConfigPatchReceipt{}, &OpenclawWireError{Code: "hash-mismatch", Message: "config changed while reapplying revision"}
	}
	if applied.AppliedConfigHash != current.ConfigRevisionHash {
		return AppliedConfigPatchReceipt{}, &OpenclawWireError{Code: "invalid-response", Message: "config.apply did not establish applied revision"}
	}
	return AppliedConfigPatchReceipt{Mode: "rpc", Attempts: attempts}, nil
}

func minDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func BuildRemoveUserAccountsPatch(current any, slugs []string) map[string]any {
	currentMM := asMap(asMap(asMap(current)["channels"])["mattermost"])
	currentAccounts := asMap(currentMM["accounts"])
	accounts := make(map[string]any)
	for _, slug := range slugs {
		accounts[slug+"-coach"] = nil
		for acctID := range currentAccounts {
			if strings.HasPrefix(acctID, slug+"-proj-") {
				accounts[acctID] = nil
			}
		}
	}
	return map[string]any{
		"channels": map[string]any{
			"mattermost": map[string]any{
				"accounts": accounts,
			},
		},
	}
}

func StaleProjectAgentAccountNulls(current any, slug string, keepAccountIDs []string) map[string]any {
	currentAccounts := asMap(asMap(asMap(asMap(current)["channels"])["mattermost"])["accounts"])
	keep := make(map[string]bool, len(keepAccountIDs))
	for _, id := range keepAccountIDs {
		keep[id] = true
	}
	out := make(map[string]any)
	for key := range currentAccounts {
		if strings.HasPrefix(key, slug+"-proj-") && !keep[key] {
			out[key] = nil
		}
	}
	return out
}

func collectArrayPathsUnder(value any, prefix string) []string {
	switch v := value.(type) {
	case []any:
		return []string{prefix}
	case map[string]any:
		var paths []string
		for k, child := range v {
			if blockedObjectKeys[k] {
				continue
			}
			paths = append(paths, collectArrayPathsUnder(child, prefix+"."+k)...)
		}
		return paths
	default:
		return nil
	}
}

func UserMattermostAccountArrayPaths(current any, slug string) []string {
	accounts := asMap(asMap(asMap(asMap(current)["channels"])["mattermost"])["accounts"])
	var paths []string
	for acctID, acct := range accounts {
		if acctID == slug+"-coach" || strings.HasPrefix(acctID, slug+"-proj-") {
			paths = append(paths, collectArrayPathsUnder(acct, "channels.mattermost.accounts."+acctID)...)
		}
	}
	return paths
}

func UserConfigReplacePaths(current any, slug string) []string {
	paths := []string{"bindings"}
	paths = append(paths, UserMattermostAccountArrayPaths(current, slug)...)
	return paths
}

func UserConfigAgentRosterReplacePaths(current any, slug string, additionalAgentIDs []string) []string {
	seen := make(map[string]bool)
	var out []string
	add := func(p string) {
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	agents := asMap(asMap(current)["agents"])
	entries := asMap(agents["entries"])
	if entries != nil {
		for aid, entry := range entries {
			if sysconfig.AgentIDBelongsToSlug(aid, slug) {
				for _, p := range collectArrayPathsUnder(entry, "agents.entries."+aid) {
					add(p)
				}
			}
		}
		for _, p := range UserConfigReplacePaths(current, slug) {
			add(p)
		}
		for _, aid := range additionalAgentIDs {
			for _, p := range collectArrayPathsUnder(entries[aid], "agents.entries."+aid) {
				add(p)
			}
		}
		return out
	}
	add("agents.list")
	add("agents.list[].model.fallbacks")
	add("agents.list[].tools.alsoAllow")
	for _, p := range UserConfigReplacePaths(current, slug) {
		add(p)
	}
	if list, ok := agents["list"].([]any); ok {
		for _, aid := range additionalAgentIDs {
			for _, item := range list {
				if im := asMap(item); im != nil && im["id"] == aid {
					for _, p := range collectArrayPathsUnder(im, "agents.list[]") {
						add(p)
					}
				}
			}
		}
	}
	return out
}

// Agent tools are merged by key. Explicitly remove any settings from the
// previous tool policy that are incompatible with the incoming one.
func reconcileKeyedAgentTools(old, next map[string]any) {
	if next == nil || old == nil {
		return
	}
	if next["alsoAllow"] != nil && next["allow"] == nil {
		if _, ok := old["allow"]; ok {
			next["allow"] = nil
		}
	}
	if next["allow"] != nil && next["alsoAllow"] == nil {
		if _, ok := old["alsoAllow"]; ok {
			next["alsoAllow"] = nil
		}
		_, hasProfile := next["profile"]
		if _, ok := old["profile"]; ok && !hasProfile {
			next["profile"] = nil
		}
	}
}

func UserAgentRosterPatch(current any, slug string, agentEntries []map[string]any) map[string]any {
	entries := asMap(asMap(asMap(current)["agents"])["entries"])
	if entries != nil {
		outEntries := make(map[string]any)
		for _, entry := range agentEntries {
			id, _ := entry["id"].(string)
			if id == "" {
				continue
			}
			copied := cloneMapStringAny(entry)
			delete(copied, "id")
			if search := asMap(copied["memorySearch"]); search != nil {
				memory := asMap(copied["memory"])
				if memory == nil {
					memory = map[string]any{}
				}
				memory["search"] = search
				copied["memory"] = memory
			}
			delete(copied, "memorySearch")
			reconcileKeyedAgentTools(asMap(asMap(entries[id])["tools"]), asMap(copied["tools"]))
			if sysconfig.AgentIDBelongsToSlug(id, slug) || !sysconfig.JSONEqual(entries[id], copied) {
				outEntries[id] = copied
			}
		}
		return map[string]any{"entries": outEntries}
	}
	list := make([]any, 0, len(agentEntries))
	for _, e := range agentEntries {
		list = append(list, e)
	}
	return map[string]any{"list": list}
}

func cloneMapStringAny(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = sysconfig.CloneValue(v)
	}
	return out
}

func isUserMattermostAccountBinding(binding map[string]any, slug string) bool {
	match := asMap(binding["match"])
	if match == nil || match["channel"] != "mattermost" {
		return false
	}
	acct, _ := match["accountId"].(string)
	return acct == slug+"-coach" || strings.HasPrefix(acct, slug+"-proj-")
}

func MergeUserBindings(currentRaw any, slugs []string, nextUserBindings []map[string]any) []map[string]any {
	currentSlice, _ := currentRaw.([]any)
	retainedAgents := make(map[string]bool)
	for _, b := range nextUserBindings {
		if aid, _ := b["agentId"].(string); aid != "" {
			retainedAgents[aid] = true
		}
	}
	slugSet := make(map[string]bool, len(slugs))
	for _, s := range slugs {
		slugSet[s] = true
	}
	var currentMaps []map[string]any
	var kept []map[string]any
	for _, item := range currentSlice {
		bm := asMap(item)
		if bm == nil {
			continue
		}
		currentMaps = append(currentMaps, bm)
		aid, _ := bm["agentId"].(string)
		match := asMap(bm["match"])
		ch, _ := match["channel"].(string)
		if aid != "" && retainedAgents[aid] && ch != "" && ch != "mattermost" {
			kept = append(kept, bm)
			continue
		}
		drop := false
		for s := range slugSet {
			if (aid != "" && sysconfig.AgentIDBelongsToSlug(aid, s)) || isUserMattermostAccountBinding(bm, s) {
				drop = true
				break
			}
		}
		if !drop {
			kept = append(kept, bm)
		}
	}
	rebuilt := append(kept, nextUserBindings...)
	if len(rebuilt) == len(currentMaps) {
		counts := make(map[string]int, len(currentMaps))
		for _, item := range currentMaps {
			counts[stableJSONString(item)]++
		}
		matchAll := true
		for _, item := range rebuilt {
			key := stableJSONString(item)
			if counts[key] <= 0 {
				matchAll = false
				break
			}
			counts[key]--
		}
		if matchAll {
			return currentMaps
		}
	}
	return rebuilt
}

func OrderIsolatedGatewayRoster(agents []map[string]any, userDefaultAgentID, anchorAgentID string) []map[string]any {
	var defaults, rest, anchor []map[string]any
	for _, a := range agents {
		id, _ := a["id"].(string)
		switch id {
		case userDefaultAgentID:
			defaults = append(defaults, a)
		case anchorAgentID:
			anchor = append(anchor, a)
		default:
			rest = append(rest, a)
		}
	}
	out := make([]map[string]any, 0, len(agents))
	out = append(out, defaults...)
	out = append(out, rest...)
	out = append(out, anchor...)
	return out
}

func fullAgentListFromCurrent(current any) []map[string]any {
	agents := asMap(asMap(current)["agents"])
	if entries := asMap(agents["entries"]); entries != nil {
		keys := make([]string, 0, len(entries))
		for id := range entries {
			keys = append(keys, id)
		}
		sort.Strings(keys)
		out := make([]map[string]any, 0, len(keys))
		for _, id := range keys {
			if m := asMap(entries[id]); m != nil {
				c := cloneMapStringAny(m)
				c["id"] = id
				out = append(out, c)
			}
		}
		return out
	}
	rawList, _ := agents["list"].([]any)
	out := make([]map[string]any, 0, len(rawList))
	for _, item := range rawList {
		if m := asMap(item); m != nil {
			out = append(out, cloneMapStringAny(m))
		}
	}
	return out
}

func PreserveMountedAgentModels(current any, agentEntries []map[string]any) []map[string]any {
	byID := make(map[string]map[string]any)
	for _, a := range fullAgentListFromCurrent(current) {
		if id, _ := a["id"].(string); id != "" {
			byID[id] = a
		}
	}
	out := make([]map[string]any, 0, len(agentEntries))
	for _, entry := range agentEntries {
		copied := cloneMapStringAny(entry)
		id, _ := copied["id"].(string)
		if existing, ok := byID[id]; ok {
			if model, hasModel := existing["model"]; hasModel {
				copied["model"] = sysconfig.CloneValue(model)
			}
		}
		out = append(out, copied)
	}
	return out
}

func ReplaceUserAgentsInFullAgentList(current any, slug string, userEntries []map[string]any) []map[string]any {
	existing := fullAgentListFromCurrent(current)
	var next []map[string]any
	inserted := false
	for _, agent := range existing {
		id, _ := agent["id"].(string)
		if id != "" && sysconfig.AgentIDBelongsToSlug(id, slug) {
			if !inserted {
				next = append(next, userEntries...)
				inserted = true
			}
			continue
		}
		next = append(next, agent)
	}
	if !inserted {
		next = append(next, userEntries...)
	}
	return next
}

var mattermostIDRe = regexp.MustCompile(`^[a-z0-9]{26}$`)

func workspaceDefaultAgentTools() map[string]any {
	return map[string]any{
		"profile":       "coding",
		"alsoAllow":     append([]string(nil), userWorkflowTools...),
		"deny":          sysconfig.UserCodeDeniedTools(),
		"fs":            map[string]any{"workspaceOnly": true},
		"toolsBySender": map[string]any{},
	}
}

func BuildUserAgentEntry(
	slug, customerDir, agentDir, name, emoji, modelRef string,
	isDefault bool,
	isolated bool,
	memorySearch map[string]any,
) map[string]any {
	agentID := "octogee-" + slug + "-coach"
	entry := map[string]any{
		"id":        agentID,
		"name":      fmt.Sprintf("%s (%s)", name, slug),
		"workspace": customerDir,
		"agentDir":  agentDir,
		"model":     modelRef,
		"identity": map[string]any{
			"name":  name,
			"emoji": emoji,
		},
	}
	if !isolated {
		entry["tools"] = workspaceDefaultAgentTools()
	}
	if isDefault {
		entry["default"] = true
	}
	if memorySearch != nil {
		entry["memory"] = map[string]any{"search": memorySearch}
	}
	return entry
}

func BuildProjectAgentEntries(
	slug, customerDir, agentsDir string,
	projectAgents []BrokerProjectAgent,
	defaultModel string,
	isolated bool,
	lookup func(string) string,
) []map[string]any {
	hostCode := "customer-restricted"
	if isolated {
		hostCode = "builder-full"
	}
	var out []map[string]any
	for _, p := range projectAgents {
		if !p.Enabled || (p.MMUserID == nil || *p.MMUserID == "") || (p.Token == nil || *p.Token == "") {
			continue
		}
		agentID := fmt.Sprintf("octogee-%s-proj-%s-coach", slug, p.ProjectID)
		name := strings.ToUpper(p.ProjectID[:1]) + p.ProjectID[1:]
		emoji := "🤖"
		if p.Identity != nil {
			if p.Identity.Name != "" {
				name = p.Identity.Name
			}
			if p.Identity.Emoji != "" {
				emoji = p.Identity.Emoji
			}
		}
		workspace := filepath.Join(customerDir, "projects", p.ProjectID)
		if p.GithubBacked {
			workspace = filepath.Join(customerDir, ".octogee", "project-agents", p.ProjectID)
		}
		entry := map[string]any{
			"id":        agentID,
			"name":      fmt.Sprintf("%s (%s/%s)", name, slug, p.ProjectID),
			"workspace": workspace,
			"agentDir":  filepath.Join(agentsDir, agentID, "agent"),
			"model":     defaultModel,
			"identity": map[string]any{
				"name":  name,
				"emoji": emoji,
			},
		}
		if hostCode == "builder-full" && strings.EqualFold(lookup("OPENAI_EMBEDDINGS_ENABLED"), "true") {
			entry["memory"] = map[string]any{"search": prebootconfig.PlatformOpenAIEmbeddingMemorySearch(agentID, lookup)}
		}
		if hostCode != "builder-full" {
			tools := workspaceDefaultAgentTools()
			tools["profile"] = "minimal"
			tools["alsoAllow"] = append([]string(nil), projectAgentAllowedTools...)
			tools["deny"] = append([]string(nil), projectAgentDeniedTools...)
			tools["exec"] = map[string]any{"mode": "deny", "host": "node"}
			tools["fs"] = map[string]any{"workspaceOnly": true}
			tools["toolsBySender"] = map[string]any{"*": map[string]any{"deny": append([]string(nil), productivityToolNames...)}}
			entry["tools"] = tools
		}
		out = append(out, entry)
	}
	return out
}

func BuildMattermostAccountsMap(slug string, ownerMMUserID *string, coachToken string, projectAgents []BrokerProjectAgent) (map[string]any, error) {
	if ownerMMUserID == nil || !mattermostIDRe.MatchString(*ownerMMUserID) {
		return nil, fmt.Errorf("missing valid Mattermost owner user ID for %s", slug)
	}
	if coachToken == "" {
		return nil, fmt.Errorf("agent PAT unavailable for %s", slug)
	}
	accounts := make(map[string]any)
	coachID := slug + "-coach"
	coachRef, err := mmsecrets.SecretRef(coachID)
	if err != nil {
		return nil, err
	}
	accounts[coachID] = map[string]any{
		"baseUrl":            PlatformMattermostBaseURL,
		"botToken":           coachRef,
		"dmPolicy":           "disabled",
		"allowFrom":          []string{*ownerMMUserID},
		"groupAllowFrom":     []string{*ownerMMUserID},
		"groupPolicy":        "open",
		"threadSessionScope": "channel",
		"groups":             nil,
		"commands":           map[string]any{"native": false},
	}
	for _, p := range projectAgents {
		if !p.Enabled || p.Token == nil || *p.Token == "" {
			continue
		}
		projAcctID := fmt.Sprintf("%s-proj-%s", slug, p.ProjectID)
		projRef, err := mmsecrets.SecretRef(projAcctID)
		if err != nil {
			continue
		}
		accounts[projAcctID] = map[string]any{
			"baseUrl":            PlatformMattermostBaseURL,
			"botToken":           projRef,
			"allowFrom":          []string{*ownerMMUserID},
			"groupAllowFrom":     []string{*ownerMMUserID},
			"dmPolicy":           "disabled",
			"groupPolicy":        "open",
			"threadSessionScope": "channel",
			"commands":           map[string]any{"native": false},
		}
	}
	return accounts, nil
}

func BuildUserBindings(slug string, channels []ChannelBinding, projectAgents []BrokerProjectAgent) []map[string]any {
	defaultAgentID := "octogee-" + slug + "-coach"
	coachAcctID := slug + "-coach"
	activeProjects := make(map[string]bool)
	var activeList []string
	for _, p := range projectAgents {
		if p.Enabled && p.MMUserID != nil && *p.MMUserID != "" && p.Token != nil && *p.Token != "" {
			activeProjects[p.ProjectID] = true
			activeList = append(activeList, p.ProjectID)
		}
	}
	sort.Strings(activeList)

	bindings := []map[string]any{
		{
			"agentId": defaultAgentID,
			"match": map[string]any{
				"channel":   "mattermost",
				"accountId": coachAcctID,
			},
		},
	}
	for _, pid := range activeList {
		bindings = append(bindings, map[string]any{
			"agentId": fmt.Sprintf("octogee-%s-proj-%s-coach", slug, pid),
			"match": map[string]any{
				"channel":   "mattermost",
				"accountId": fmt.Sprintf("%s-proj-%s", slug, pid),
			},
		})
	}
	for _, ch := range channels {
		if ch.Kind == "admin" {
			continue
		}
		if ch.Scope == "project" && (ch.ProjectID == "" || !activeProjects[ch.ProjectID]) {
			continue
		}
		isProj := ch.Scope == "project" && activeProjects[ch.ProjectID]
		agentID := defaultAgentID
		acctID := coachAcctID
		if isProj {
			agentID = fmt.Sprintf("octogee-%s-proj-%s-coach", slug, ch.ProjectID)
			acctID = fmt.Sprintf("%s-proj-%s", slug, ch.ProjectID)
		}
		bindings = append(bindings, map[string]any{
			"agentId": agentID,
			"match": map[string]any{
				"channel":   "mattermost",
				"accountId": acctID,
				"peer": map[string]any{
					"kind": "group",
					"id":   ch.ChannelID,
				},
			},
		})
	}
	return bindings
}

func UserDefaultAgentWiredInOpenClawConfig(configPath, slug string) bool {
	raw, err := os.ReadFile(configPath)
	if err != nil {
		return false
	}
	var cfg map[string]any
	if json.Unmarshal(raw, &cfg) != nil || cfg == nil {
		return false
	}
	coachID := "octogee-" + slug + "-coach"
	acctID := slug + "-coach"
	hasAgent := false
	for _, id := range sysconfig.AgentIDsFromConfigMap(cfg) {
		if id == coachID {
			hasAgent = true
			break
		}
	}
	if !hasAgent {
		return false
	}
	accounts := asMap(asMap(asMap(cfg["channels"])["mattermost"])["accounts"])
	if asMap(accounts[acctID]) == nil {
		return false
	}
	bindings, _ := cfg["bindings"].([]any)
	for _, item := range bindings {
		bm := asMap(item)
		match := asMap(bm["match"])
		if bm["agentId"] == coachID && match["channel"] == "mattermost" && match["accountId"] == acctID {
			return true
		}
	}
	return false
}
