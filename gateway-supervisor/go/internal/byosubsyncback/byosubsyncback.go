package byosubsyncback

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/servicelogger"
)

const (
	OpenAICodexDefaultProfileID = "openai:octogee-chatgpt"
	ClaudeCLIDefaultProfileID   = "anthropic:claude-cli"
	GooglePlanDefaultProfileID  = "google:octogee-gemini"
	DefaultIntervalMs           = 300_000
	sharedMainAgentID           = "main"
	agentStoreFilename          = "openclaw-agent.sqlite"
	sharedStateFilename         = "openclaw.sqlite"
)

var safeAgentIDRe = regexp.MustCompile(`^[a-z0-9-]{1,64}$`)

type AuthFingerprint struct {
	SHA256 string
	Size   int
}

func FingerprintCredential(credential *string) *AuthFingerprint {
	if credential == nil {
		return nil
	}
	raw := []byte(*credential)
	sum := sha256.Sum256(raw)
	return &AuthFingerprint{
		SHA256: hex.EncodeToString(sum[:]),
		Size:   len(raw),
	}
}

func DecideSyncBack(prev, cur *AuthFingerprint) (bool, string) {
	if cur == nil {
		return false, "credential absent"
	}
	if prev == nil {
		return true, "first observation"
	}
	if prev.SHA256 != cur.SHA256 {
		return true, "content changed (token rotated)"
	}
	return false, "unchanged"
}

type SyncBackTarget struct {
	AgentID        string
	Provider       string
	ReadCredential func(ctx context.Context) (*string, error)
}

type SyncBackResult struct {
	Pushed   int
	Observed int
	Failed   int
	Prev     map[string]AuthFingerprint
}

func targetKey(t SyncBackTarget) string {
	if t.Provider != "" {
		return t.AgentID + ":" + t.Provider
	}
	return t.AgentID
}

func SyncBackSweep(
	ctx context.Context,
	targets []SyncBackTarget,
	prev map[string]AuthFingerprint,
	mode string,
	pushCredential func(ctx context.Context, agentID, payload, provider string) error,
	logFn func(string),
) (SyncBackResult, error) {
	if logFn == nil {
		logFn = func(string) {}
	}
	nextPrev := make(map[string]AuthFingerprint, len(prev))
	for k, v := range prev {
		nextPrev[k] = v
	}
	res := SyncBackResult{Prev: nextPrev}
	for _, t := range targets {
		key := targetKey(t)
		label := t.AgentID
		if t.Provider != "" {
			label = t.AgentID + " (" + t.Provider + ")"
		}
		cred, err := t.ReadCredential(ctx)
		if err != nil {
			return res, err
		}
		cur := FingerprintCredential(cred)
		var prevPtr *AuthFingerprint
		if p, ok := nextPrev[key]; ok {
			copyP := p
			prevPtr = &copyP
		}
		changed, reason := DecideSyncBack(prevPtr, cur)
		if !changed || cur == nil || cred == nil {
			continue
		}
		if mode == "observe" {
			res.Observed++
			nextPrev[key] = *cur
			logFn(fmt.Sprintf("byosub-syncback[observe]: %s %s sha=%s size=%d", label, reason, cur.SHA256[:12], cur.Size))
			continue
		}
		if pushCredential != nil {
			prov := t.Provider
			if prov == "" {
				prov = "openai"
			}
			if err := pushCredential(ctx, t.AgentID, *cred, prov); err != nil {
				res.Failed++
				logFn(fmt.Sprintf("byosub-syncback[active]: WARN push failed for %s — %v", label, err))
				continue
			}
		}
		res.Pushed++
		nextPrev[key] = *cur
		logFn(fmt.Sprintf("byosub-syncback[active]: pushed %s (%s)", label, reason))
	}
	return res, nil
}

func DeriveCodexAuthHealth(authStateText *string, profileID string, nowMs int64) string {
	if authStateText == nil || strings.TrimSpace(*authStateText) == "" {
		return "ok"
	}
	var parsed any
	if err := json.Unmarshal([]byte(*authStateText), &parsed); err != nil {
		return "ok"
	}
	rec, ok := parsed.(map[string]any)
	if !ok || rec == nil {
		return "ok"
	}
	usageStats, ok := rec["usageStats"].(map[string]any)
	if !ok || usageStats == nil {
		return "ok"
	}
	stats, ok := usageStats[profileID].(map[string]any)
	if !ok || stats == nil {
		return "ok"
	}
	if stats["disabledReason"] != "auth_permanent" {
		return "ok"
	}
	if until, ok := stats["disabledUntil"].(float64); ok && until <= float64(nowMs) {
		return "ok"
	}
	return "needs_reauth"
}

func rejectedAtFromState(authStateText *string, profileID string) (int64, bool) {
	if authStateText == nil {
		return 0, false
	}
	var parsed any
	if err := json.Unmarshal([]byte(*authStateText), &parsed); err != nil {
		return 0, false
	}
	rec, ok := parsed.(map[string]any)
	if !ok || rec == nil {
		return 0, false
	}
	usageStats, ok := rec["usageStats"].(map[string]any)
	if !ok || usageStats == nil {
		return 0, false
	}
	stats, ok := usageStats[profileID].(map[string]any)
	if !ok || stats == nil {
		return 0, false
	}
	at, ok := stats["lastFailureAt"].(float64)
	if !ok {
		return 0, false
	}
	return int64(at), true
}

type SubscriptionAuthTarget struct {
	AgentID       string
	Provider      string
	ProfileID     string
	ReadAuthState func(ctx context.Context) (*string, error)
}

type SubscriptionAuthRejection struct {
	AgentID    string
	Provider   string
	ObservedAt int64
}

func CheckSubscriptionAuthHealth(
	ctx context.Context,
	targets []SubscriptionAuthTarget,
	nowMs int64,
	signalNeedsReauth func(ctx context.Context, rejection SubscriptionAuthRejection) error,
	logFn func(string),
) (checked int, needsReauth int, signalled int) {
	if logFn == nil {
		logFn = func(string) {}
	}
	for _, target := range targets {
		label := target.AgentID + " " + target.Provider
		stateText, err := target.ReadAuthState(ctx)
		if err != nil {
			logFn(fmt.Sprintf("subscription-auth-health: WARN read failed for %s — %v", label, err))
			continue
		}
		checked++
		if DeriveCodexAuthHealth(stateText, target.ProfileID, nowMs) != "needs_reauth" {
			continue
		}
		needsReauth++
		observedAt, ok := rejectedAtFromState(stateText, target.ProfileID)
		if !ok {
			logFn(fmt.Sprintf("subscription-auth-health: WARN %s login rejected without a lastFailureAt; not signalled", label))
			continue
		}
		if err := signalNeedsReauth(ctx, SubscriptionAuthRejection{
			AgentID:    target.AgentID,
			Provider:   target.Provider,
			ObservedAt: observedAt,
		}); err != nil {
			logFn(fmt.Sprintf("subscription-auth-health: WARN signal failed for %s — %v", label, err))
			continue
		}
		signalled++
		logFn(fmt.Sprintf("subscription-auth-health: %s login rejected — signalled needs_reauth", label))
	}
	return checked, needsReauth, signalled
}

func codexStr(v any) string {
	s, ok := v.(string)
	if !ok {
		return ""
	}
	return s
}

func codexJWTClaims(token string) map[string]any {
	if token == "" {
		return nil
	}
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		return nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil
	}
	var claims map[string]any
	if err := json.Unmarshal(raw, &claims); err != nil {
		return nil
	}
	return claims
}

func codexAccessIssuedAt(access string) string {
	claims := codexJWTClaims(access)
	if claims == nil {
		return ""
	}
	iat, ok := claims["iat"].(float64)
	if !ok || iat <= 0 {
		return ""
	}
	return time.Unix(int64(iat), 0).UTC().Format("2006-01-02T15:04:05.000Z")
}

func BuildCodexAuthJSONFromStore(storeText string) *string {
	var parsed any
	if err := json.Unmarshal([]byte(storeText), &parsed); err != nil {
		return nil
	}
	root, ok := parsed.(map[string]any)
	if !ok || root == nil {
		return nil
	}
	profiles, ok := root["profiles"].(map[string]any)
	if !ok || profiles == nil {
		return nil
	}
	p, ok := profiles[OpenAICodexDefaultProfileID].(map[string]any)
	if !ok || p == nil || p["type"] != "oauth" {
		return nil
	}
	access := codexStr(p["access"])
	refresh := codexStr(p["refresh"])
	if access == "" || refresh == "" {
		return nil
	}
	tokens := map[string]any{
		"access_token":  access,
		"refresh_token": refresh,
	}
	if accountID := codexStr(p["accountId"]); accountID != "" {
		tokens["account_id"] = accountID
	}
	if idToken := codexStr(p["idToken"]); idToken != "" {
		tokens["id_token"] = idToken
	}
	payload := map[string]any{
		"auth_mode":      "chatgpt",
		"OPENAI_API_KEY": nil,
		"tokens":         tokens,
	}
	if lastRefresh := codexAccessIssuedAt(access); lastRefresh != "" {
		payload["last_refresh"] = lastRefresh
	}
	out, err := encodeCompactJSON(payload)
	if err != nil {
		return nil
	}
	return &out
}

func readPositiveInt(v any) (int64, bool) {
	f, ok := v.(float64)
	if !ok || f <= 0 {
		return 0, false
	}
	return int64(f), true
}

func parseDpopConfig(dpopRaw any) (map[string]any, bool) {
	dpop, ok := dpopRaw.(map[string]any)
	if !ok || dpop == nil {
		return nil, false
	}
	jwk, ok := dpop["jwk"].(map[string]any)
	if !ok || jwk == nil || jwk["kty"] != "EC" || jwk["crv"] != "P-256" {
		return nil, false
	}
	x := codexStr(jwk["x"])
	y := codexStr(jwk["y"])
	d := codexStr(jwk["d"])
	if x == "" || y == "" || d == "" {
		return nil, false
	}
	out := map[string]any{
		"jwk": map[string]any{
			"kty": "EC",
			"crv": "P-256",
			"x":   x,
			"y":   y,
			"d":   d,
		},
	}
	if rawNonce, exists := dpop["nonce"]; exists {
		nonce := codexStr(rawNonce)
		if nonce == "" {
			return nil, false
		}
		out["nonce"] = nonce
	}
	return out, true
}

func BuildGooglePlanCredentialJSONFromStore(storeText string) *string {
	var parsed any
	if err := json.Unmarshal([]byte(storeText), &parsed); err != nil {
		return nil
	}
	root, ok := parsed.(map[string]any)
	if !ok || root == nil {
		return nil
	}
	profiles, ok := root["profiles"].(map[string]any)
	if !ok || profiles == nil {
		return nil
	}
	p, ok := profiles[GooglePlanDefaultProfileID].(map[string]any)
	if !ok || p == nil || p["type"] != "oauth" {
		return nil
	}
	if prov, exists := p["provider"]; exists && prov != "google" {
		return nil
	}
	access := codexStr(p["access"])
	refresh := codexStr(p["refresh"])
	expires, okExp := readPositiveInt(p["expires"])
	if access == "" || refresh == "" || !okExp {
		return nil
	}
	dpop, okDpop := parseDpopConfig(p["dpop"])
	if !okDpop {
		return nil
	}
	cred := map[string]any{
		"type":     "oauth",
		"provider": "google",
		"access":   access,
		"refresh":  refresh,
		"expires":  expires,
		"dpop":     dpop,
	}
	if accountID := codexStr(p["accountId"]); accountID != "" {
		cred["accountId"] = accountID
	}
	if email := codexStr(p["email"]); email != "" {
		cred["email"] = email
	}
	if subType := codexStr(p["subscriptionType"]); subType != "" {
		cred["subscriptionType"] = subType
	}
	if refExpRaw, exists := p["refreshExpiresAt"]; exists {
		refExp, okRef := readPositiveInt(refExpRaw)
		if !okRef {
			return nil
		}
		cred["refreshExpiresAt"] = refExp
	}
	out, err := encodeCompactJSON(cred)
	if err != nil {
		return nil
	}
	return &out
}

func encodeCompactJSON(v any) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "", err
	}
	return strings.TrimSuffix(buf.String(), "\n"), nil
}

type StoreReader interface {
	SharedAuthStoreUsable(ctx context.Context, openclawDir string) (bool, error)
	ReadAuthProfileStore(ctx context.Context, agentDir string) (*string, error)
	ReadAuthProfileState(ctx context.Context, agentDir string) (*string, error)
}

const nodeStoreBridgeScript = `
import { createRequire } from 'node:module';
const req = createRequire(process.env.OCTOGEE_CORE_RESOLVE_FROM || '/octogee/scripts/package.json');
const mod = req('@octogee/core/auth-profile-store');
const op = process.argv[1];
const arg = process.argv[2];
if (op === 'sharedUsable') {
  const usable = await mod.sharedAuthStoreUsable(arg);
  process.stdout.write(JSON.stringify({ usable }));
} else if (op === 'readStore') {
  const store = await mod.readAuthProfileStore(arg);
  process.stdout.write(JSON.stringify({ data: store === null ? null : JSON.stringify(store) }));
} else if (op === 'readState') {
  const state = await mod.readAuthProfileState(arg);
  process.stdout.write(JSON.stringify({ data: state === null ? null : JSON.stringify(state) }));
} else {
  throw new Error('unsupported store bridge op: ' + op);
}
`

type NodeStoreReader struct {
	LookupEnv func(string) string
}

func (r NodeStoreReader) runBridge(ctx context.Context, op, arg string) ([]byte, error) {
	nodeBin := "/usr/local/bin/node"
	if _, err := os.Stat(nodeBin); err != nil {
		nodeBin = "node"
	}
	cmd := exec.CommandContext(ctx, nodeBin, "--input-type=module", "-e", nodeStoreBridgeScript, op, arg)
	lookup := r.LookupEnv
	if lookup == nil {
		lookup = os.Getenv
	}
	envMap := map[string]string{
		"PATH":                     lookup("PATH"),
		"OPENCLAW_DIR":             lookup("OPENCLAW_DIR"),
		"OPENCLAW_STATE_DIR":       lookup("OPENCLAW_STATE_DIR"),
		"OPENCLAW_AGENT_STORE_DSN": lookup("OPENCLAW_AGENT_STORE_DSN"),
	}
	if _, err := os.Stat("/octogee/scripts/package.json"); err == nil {
		envMap["OCTOGEE_CORE_RESOLVE_FROM"] = "/octogee/scripts/package.json"
	} else if _, err := os.Stat("package.json"); err == nil {
		envMap["OCTOGEE_CORE_RESOLVE_FROM"] = "package.json"
	}
	var envList []string
	for _, entry := range os.Environ() {
		k, _, ok := strings.Cut(entry, "=")
		if ok && envMap[k] == "" {
			envList = append(envList, entry)
		}
	}
	for k, v := range envMap {
		if v != "" {
			envList = append(envList, k+"="+v)
		}
	}
	cmd.Env = envList
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = err.Error()
		}
		return nil, errors.New(detail)
	}
	return stdout.Bytes(), nil
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func (r NodeStoreReader) SharedAuthStoreUsable(ctx context.Context, openclawDir string) (bool, error) {
	mainDir := filepath.Join(openclawDir, "agents", sharedMainAgentID, "agent")
	stateDir := filepath.Join(openclawDir, "state")
	if !fileExists(filepath.Join(mainDir, agentStoreFilename)) &&
		!fileExists(filepath.Join(stateDir, sharedStateFilename)) &&
		!fileExists(filepath.Join(openclawDir, "agents", sharedMainAgentID, sharedStateFilename)) {
		return false, nil
	}
	raw, err := r.runBridge(ctx, "sharedUsable", openclawDir)
	if err != nil {
		return false, err
	}
	var out struct {
		Usable bool `json:"usable"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return false, err
	}
	return out.Usable, nil
}

func (r NodeStoreReader) readStringField(ctx context.Context, op, agentDir string) (*string, error) {
	openclawDir := filepath.Dir(filepath.Dir(filepath.Dir(agentDir)))
	if !fileExists(filepath.Join(agentDir, agentStoreFilename)) &&
		!fileExists(filepath.Join(openclawDir, "state", sharedStateFilename)) {
		return nil, nil
	}
	raw, err := r.runBridge(ctx, op, agentDir)
	if err != nil {
		return nil, err
	}
	var out struct {
		Data *string `json:"data"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out.Data, nil
}

func (r NodeStoreReader) ReadAuthProfileStore(ctx context.Context, agentDir string) (*string, error) {
	return r.readStringField(ctx, "readStore", agentDir)
}

func (r NodeStoreReader) ReadAuthProfileState(ctx context.Context, agentDir string) (*string, error) {
	return r.readStringField(ctx, "readState", agentDir)
}

type RunnerOptions struct {
	LookupEnv func(string) string
	Store     StoreReader
	Broker    *fleetbroker.Client
	LogFn     func(string)
	PushFn    func(ctx context.Context, agentID, provider, payload string) (fleetbroker.ByosubPushResult, error)
	ReauthFn  func(ctx context.Context, gatewayID, agentID, provider string, observedAt int64) error
}

type agentAuthEntry struct {
	agentID string
	dir     string
}

func openClawDirFromLookup(lookup func(string) string) string {
	if configured := strings.TrimSpace(lookup("OPENCLAW_DIR")); configured != "" {
		return configured
	}
	if home := strings.TrimSpace(lookup("HOME")); home != "" {
		return filepath.Join(home, ".openclaw")
	}
	return identity.DefaultOpenClawDir
}

func openClawConfigPathFromLookup(lookup func(string) string) string {
	if configured := strings.TrimSpace(lookup("OPENCLAW_CONFIG_PATH")); configured != "" {
		return configured
	}
	return filepath.Join(openClawDirFromLookup(lookup), "openclaw.json")
}

func agentIDsFromConfigFile(configPath string) []string {
	raw, err := os.ReadFile(configPath)
	if err != nil {
		return nil
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil || parsed == nil {
		return nil
	}
	agents, _ := parsed["agents"].(map[string]any)
	if agents == nil {
		return nil
	}
	if entries, ok := agents["entries"].(map[string]any); ok && entries != nil {
		ids := make([]string, 0, len(entries))
		for id, entry := range entries {
			if id != "" && entry != nil && safeAgentIDRe.MatchString(id) {
				ids = append(ids, id)
			}
		}
		sort.Strings(ids)
		return ids
	}
	list, ok := agents["list"].([]any)
	if !ok {
		return nil
	}
	ids := make([]string, 0, len(list))
	for _, item := range list {
		rec, ok := item.(map[string]any)
		if !ok || rec == nil {
			continue
		}
		if id, ok := rec["id"].(string); ok && id != "" && safeAgentIDRe.MatchString(id) {
			ids = append(ids, id)
		}
	}
	return ids
}

func resolveAgentAuthDirs(ctx context.Context, opts RunnerOptions) ([]agentAuthEntry, error) {
	lookup := opts.LookupEnv
	if lookup == nil {
		lookup = os.Getenv
	}
	if lookup("GATEWAY_CLASS") == "shared" {
		return nil, nil
	}
	agentIDs := agentIDsFromConfigFile(openClawConfigPathFromLookup(lookup))
	if len(agentIDs) == 0 {
		return nil, nil
	}
	store := opts.Store
	if store == nil {
		store = NodeStoreReader{LookupEnv: lookup}
	}
	openclawDir := openClawDirFromLookup(lookup)
	usable, err := store.SharedAuthStoreUsable(ctx, openclawDir)
	if err != nil {
		return nil, err
	}
	if usable {
		sharedDir := filepath.Join(openclawDir, "agents", sharedMainAgentID, "agent")
		var out []agentAuthEntry
		for _, id := range agentIDs {
			if identity.ParseAgentID(id).Kind == identity.AgentKindCoach {
				out = append(out, agentAuthEntry{agentID: id, dir: sharedDir})
			}
		}
		return out, nil
	}
	out := make([]agentAuthEntry, 0, len(agentIDs))
	for _, id := range agentIDs {
		out = append(out, agentAuthEntry{agentID: id, dir: filepath.Join(openclawDir, "agents", id, "agent")})
	}
	return out, nil
}

func LoadTargets(ctx context.Context, opts RunnerOptions) ([]SyncBackTarget, error) {
	dirs, err := resolveAgentAuthDirs(ctx, opts)
	if err != nil {
		return nil, err
	}
	store := opts.Store
	if store == nil {
		store = NodeStoreReader{LookupEnv: opts.LookupEnv}
	}
	out := make([]SyncBackTarget, 0, len(dirs)*2)
	for _, entry := range dirs {
		agentID := entry.agentID
		dir := entry.dir
		out = append(out,
			SyncBackTarget{
				AgentID:  agentID,
				Provider: "openai",
				ReadCredential: func(c context.Context) (*string, error) {
					txt, err := store.ReadAuthProfileStore(c, dir)
					if err != nil || txt == nil {
						return nil, err
					}
					return BuildCodexAuthJSONFromStore(*txt), nil
				},
			},
			SyncBackTarget{
				AgentID:  agentID,
				Provider: "google",
				ReadCredential: func(c context.Context) (*string, error) {
					txt, err := store.ReadAuthProfileStore(c, dir)
					if err != nil || txt == nil {
						return nil, err
					}
					return BuildGooglePlanCredentialJSONFromStore(*txt), nil
				},
			},
		)
	}
	return out, nil
}

func SweepOnce(ctx context.Context, prev map[string]AuthFingerprint, opts RunnerOptions) (SyncBackResult, error) {
	targets, err := LoadTargets(ctx, opts)
	if err != nil {
		return SyncBackResult{}, err
	}
	if len(targets) == 0 {
		copied := make(map[string]AuthFingerprint, len(prev))
		for k, v := range prev {
			copied[k] = v
		}
		return SyncBackResult{Prev: copied}, nil
	}
	lookup := opts.LookupEnv
	if lookup == nil {
		lookup = os.Getenv
	}
	logFn := opts.LogFn
	if logFn == nil {
		logFn = servicelogger.New("byosub-syncback-runner").Info
	}
	pushFn := opts.PushFn
	if pushFn == nil {
		broker := opts.Broker
		if broker == nil {
			broker = fleetbroker.NewClient(strings.TrimSpace(lookup("GATEWAY_ID")), strings.TrimSpace(lookup("GATEWAY_REVISION_ID")), fleetbroker.ClientOptions{LookupEnv: lookup})
		}
		pushFn = broker.PushByosubCred
	}
	return SyncBackSweep(ctx, targets, prev, "active", func(c context.Context, agentID, payload, provider string) error {
		if provider == "" {
			provider = "openai"
		}
		r, err := pushFn(c, agentID, provider, payload)
		if err != nil {
			return err
		}
		if r.Changed {
			logFn(fmt.Sprintf("pushed %s (%s): destroyed %d superseded version(s)", agentID, provider, r.Destroyed))
		}
		return nil
	}, logFn)
}

func AuthHealthSweepOnce(ctx context.Context, nowMs int64, opts RunnerOptions) error {
	dirs, err := resolveAgentAuthDirs(ctx, opts)
	if err != nil {
		return err
	}
	if len(dirs) == 0 {
		return nil
	}
	lookup := opts.LookupEnv
	if lookup == nil {
		lookup = os.Getenv
	}
	gatewayID := strings.TrimSpace(lookup("GATEWAY_ID"))
	if gatewayID == "" {
		return errors.New("GATEWAY_ID is required to report a rejected subscription login")
	}
	store := opts.Store
	if store == nil {
		store = NodeStoreReader{LookupEnv: lookup}
	}
	logFn := opts.LogFn
	if logFn == nil {
		logFn = servicelogger.New("byosub-syncback-runner").Info
	}
	reauthFn := opts.ReauthFn
	if reauthFn == nil {
		broker := opts.Broker
		if broker == nil {
			broker = fleetbroker.NewClient(gatewayID, strings.TrimSpace(lookup("GATEWAY_REVISION_ID")), fleetbroker.ClientOptions{LookupEnv: lookup})
		}
		reauthFn = broker.SignalSubscriptionNeedsReauth
	}
	profiles := []struct {
		provider  string
		profileID string
	}{
		{provider: "openai", profileID: OpenAICodexDefaultProfileID},
		{provider: "anthropic", profileID: ClaudeCLIDefaultProfileID},
		{provider: "google", profileID: GooglePlanDefaultProfileID},
	}
	targets := make([]SubscriptionAuthTarget, 0, len(dirs)*len(profiles))
	for _, entry := range dirs {
		agentID := entry.agentID
		dir := entry.dir
		for _, p := range profiles {
			targets = append(targets, SubscriptionAuthTarget{
				AgentID:   agentID,
				Provider:  p.provider,
				ProfileID: p.profileID,
				ReadAuthState: func(c context.Context) (*string, error) {
					return store.ReadAuthProfileState(c, dir)
				},
			})
		}
	}
	CheckSubscriptionAuthHealth(ctx, targets, nowMs, func(c context.Context, rej SubscriptionAuthRejection) error {
		return reauthFn(c, gatewayID, rej.AgentID, rej.Provider, rej.ObservedAt)
	}, logFn)
	return nil
}

func resolveIntervalMs(lookup func(string) string) int {
	raw := strings.TrimSpace(lookup("BYOSUB_SYNCBACK_INTERVAL_MS"))
	if raw == "" {
		return DefaultIntervalMs
	}
	parsed, err := strconv.Atoi(raw)
	if err != nil || parsed <= 0 {
		return DefaultIntervalMs
	}
	return parsed
}

func RunLoop(ctx context.Context, opts RunnerOptions) {
	lookup := opts.LookupEnv
	if lookup == nil {
		lookup = os.Getenv
	}
	logFn := opts.LogFn
	if logFn == nil {
		logFn = servicelogger.New("byosub-syncback-runner").Info
	}
	intervalMs := resolveIntervalMs(lookup)
	logFn(fmt.Sprintf("starting (mode=active interval=%dms)", intervalMs))
	prev := map[string]AuthFingerprint{}
	tick := func() {
		r, err := SweepOnce(ctx, prev, opts)
		if err != nil {
			logFn(fmt.Sprintf("WARN: sweep tick error — %v", err))
		} else {
			prev = r.Prev
			if r.Failed > 0 {
				logFn(fmt.Sprintf("sweep: %d push(es) failed; retrying next tick", r.Failed))
			}
		}
		if err := AuthHealthSweepOnce(ctx, time.Now().UnixMilli(), opts); err != nil {
			logFn(fmt.Sprintf("WARN: auth health tick error — %v", err))
		}
	}
	tick()
	ticker := time.NewTicker(time.Duration(intervalMs) * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			tick()
		}
	}
}

func RunCommand(args []string) int {
	_ = args
	sigCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	RunLoop(sigCtx, RunnerOptions{LookupEnv: os.Getenv})
	return 0
}
