package provisioner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/openclawboot"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
)

type configPreflight struct {
	m                                          *MigrationHTTPState
	slug, uid, kind, revision, build, pod, dir string
	input                                      map[string]any
	authority                                  func(context.Context, string, map[string]any) (fleetbroker.ConfigPreflightAuthority, error)
	installed                                  func(string) (string, error)
	validate                                   func(context.Context, string, map[string]any, map[string]any, []string, bool, func(string) string) ([]sysconfig.ConfigProjectionOmission, error)
}

var configCommit = regexp.MustCompile("^[a-f0-9]{40,64}$")
var preflightSHA = regexp.MustCompile("^[a-f0-9]{40}$")
var candidateInstance = regexp.MustCompile("^[0-9]+$")
var errPreflight = errors.New("durable configuration preflight unavailable")
var errPreflightTransient = errors.New("durable configuration preflight transiently unavailable")
var errReentry = errors.New("shared runtime already released")

func isTransientPreflightError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, errPreflightTransient) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	var httpErr *fleetbroker.HTTPError
	if errors.As(err, &httpErr) {
		switch httpErr.Status {
		case http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return true
		}
	}
	return false
}

func preflightObject(v any) map[string]any { out, _ := v.(map[string]any); return out }
func (m *MigrationHTTPState) HandleConfigPreflight(w http.ResponseWriter, r *http.Request, id string) {
	env, ok := m.verifyMigration(w, r, id, func(migration, gateway string) string {
		return GatewayScopedJobID("durable-rebuild-preflight/"+migration, gateway)
	}, 0)
	if !ok {
		return
	}
	request, err := m.configPreflight(env)
	if err != nil {
		writeJSON(w, 400, map[string]any{"error": "invalid_durable_config_preflight"})
		return
	}
	result, err := request.run(r.Context())
	if err != nil {
		status, reason := http.StatusConflict, "durable_config_preflight_unavailable"
		if errors.Is(err, errReentry) {
			reason = "shared_runtime_reentry_unavailable"
		} else if isTransientPreflightError(err) {
			status, reason = http.StatusServiceUnavailable, "durable_config_preflight_transient"
		}
		fmt.Fprintf(os.Stderr, "[gateway-supervisor] config preflight unavailable gateway=%s slug=%s migration=%s kind=%s status=%d reason=%s err=%v\n",
			m.GatewayID, request.slug, env.MigrationID, request.kind, status, reason, err)
		writeJSON(w, status, map[string]any{"error": reason})
		return
	}
	writeJSON(w, 200, result)
}
func (m *MigrationHTTPState) configPreflight(env *SignedMigrationEnvelope) (configPreflight, error) {
	body := env.Parsed
	p := configPreflight{m: m, slug: env.Slug, installed: openclawboot.ReadInstalledOpenClawBuild, validate: sysconfig.PreflightDurableConfig}
	p.uid, _ = body["uid"].(string)
	p.revision, _ = body["expectedSystemConfigCommit"].(string)
	p.build, _ = body["targetOpenClawSourceSha"].(string)
	if !identity.IsValidUsername(p.slug) || body["gatewayId"] != m.GatewayID || p.uid == "" || len(p.uid) > 128 || strings.Contains(p.uid, "/") || m.LookupEnv == nil {
		return p, errPreflight
	}
	p.pod = m.LookupEnv("POD_UID")
	p.dir = m.LookupEnv("OPENCLAW_STATE_DIR")
	if p.dir == "" {
		p.dir = m.OpenClawDir
	}
	if !filepath.IsAbs(p.dir) || !filepath.IsAbs(m.OpenClawDir) {
		return p, errPreflight
	}
	for key, kind := range map[string]string{
		"isolatedCandidate": "isolatedConfigPreflight",
		"plannedShared":     "plannedSharedConfigPreflight",
		"disklessShared":    "disklessConfigPreflight",
		"sharedEligibility": "sharedEligibility",
		"sharedSource":      "sharedSource",
	} {
		val, present := body[key]
		if !present {
			continue
		}
		if p.kind != "" || preflightObject(val) == nil {
			return p, errPreflight
		}
		p.kind = kind
		p.input = maps.Clone(preflightObject(val))
	}
	if p.kind == "sharedSource" {
		_, hasTarget := body["targetOpenClawSourceSha"]
		_, hasConfig := body["expectedSystemConfigCommit"]
		p.build, _ = p.input["sourceOpenClawSourceSha"].(string)
		if hasTarget || hasConfig || !preflightSHA.MatchString(p.build) {
			return p, errPreflight
		}
		return p, nil
	}
	if p.kind == "" || !preflightSHA.MatchString(p.build) {
		return p, errPreflight
	}
	if p.kind == "sharedEligibility" || p.kind == "plannedSharedConfigPreflight" {
		if p.pod == "" || p.input["targetPodUid"] != p.pod {
			return p, errPreflight
		}
		if p.kind == "sharedEligibility" {
			return p, nil
		}
		delete(p.input, "targetPodUid")
	}
	release := preflightObject(p.input["targetRelease"])
	if !configCommit.MatchString(p.revision) || release["openclawSourceSha"] != p.build {
		return p, errPreflight
	}
	if p.kind == "isolatedConfigPreflight" {
		instance, _ := p.input["targetInstanceId"].(string)
		if !candidateInstance.MatchString(instance) || p.pod != "octogee-gateway-"+m.GatewayID+"-vm-"+instance {
			return p, errPreflight
		}
	} else {
		p.input["migrationId"] = env.MigrationID
	}
	p.input["uid"], p.input["slug"], p.input["expectedSystemConfigCommit"] = p.uid, p.slug, p.revision
	p.authority = fleetbroker.NewClient(m.GatewayID, m.LookupEnv("GATEWAY_REVISION_ID"), fleetbroker.ClientOptions{LookupEnv: m.LookupEnv}).ConfigPreflight
	return p, nil
}

func (p configPreflight) check() error {
	m := p.m
	if m.Lifecycle == nil || m.Runtime == nil || !m.hasQuietTargetImportState(p.slug) || m.LookupEnv("POD_UID") != p.pod {
		return errPreflight
	}
	if p.kind == "isolatedConfigPreflight" {
		if !m.Lifecycle.IsConfiguredUser(p.slug) || m.ProcessGate == nil {
			return errPreflight
		}
		state, err := m.ProcessGate.Read()
		if err != nil || state == nil || state.PodUID != p.pod || state.Phase != "held" || state.Mode != "held" || state.Role != "normal" || state.MigrationID != "" || len(m.Runtime.MountedUsers()) > 0 {
			return errPreflight
		}
	} else if m.Lifecycle.Isolated {
		return errPreflight
	}
	if p.kind == "plannedSharedConfigPreflight" || p.kind == "sharedEligibility" {
		key, _ := json.Marshal([]string{p.pod, p.slug})
		marker := filepath.Join(p.dir, ".released-shared-runtime", fmt.Sprintf("%x", sha256.Sum256(key)))
		if err := runtimerestore.AssertUserStorePath(p.dir, marker); err != nil {
			return err
		}
		if _, err := os.Lstat(marker); !errors.Is(err, os.ErrNotExist) {
			if err == nil {
				return errReentry
			}
			return err
		}
		dir := filepath.Join(p.dir, "agents")
		if err := runtimerestore.AssertUserStorePath(p.dir, dir); err != nil {
			return err
		}
		entries, err := os.ReadDir(dir)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		for _, entry := range entries {
			if sysconfig.AgentIDBelongsToSlug(entry.Name(), p.slug) {
				if err := p.checkStore(entry.Name()); err != nil {
					return err
				}
			}
		}
	}
	build, err := p.installed(openclawboot.PlatformOpenClawBinary)
	if err != nil || build != p.build {
		return errPreflight
	}
	return nil
}
func (p configPreflight) checkStore(id string) error {
	path := runtimerestore.AgentStorePath(p.dir, id)
	if err := runtimerestore.AssertUserStorePath(p.dir, path); err != nil {
		return err
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if _, err := os.Lstat(path + suffix); !errors.Is(err, os.ErrNotExist) {
			return errPreflight
		}
	}
	return nil
}

func heldConfig(b map[string]any) bool { return heldConfigFor(b, "") }
func heldConfigFor(b map[string]any, slug string) bool {
	ids := runtimerestore.AgentIDsFromConfig(b)
	for _, id := range ids {
		if id != sysconfig.SafeDefaultAgentID && (slug == "" || !sysconfig.AgentIDBelongsToSlug(id, slug)) {
			return false
		}
	}
	if preflightObject(b["cron"])["enabled"] != false || !slices.Contains(ids, sysconfig.SafeDefaultAgentID) {
		return false
	}
	channels := preflightObject(b["channels"])
	if channels == nil && b["channels"] != nil {
		return false
	}
	for _, raw := range channels {
		channel := preflightObject(raw)
		accounts := preflightObject(channel["accounts"])
		if channel["enabled"] != false || accounts == nil && channel["accounts"] != nil {
			return false
		}
		for _, row := range accounts {
			if preflightObject(row)["enabled"] != false {
				return false
			}
		}
	}
	return true
}
func (p configPreflight) baseline(raw []byte, ids []string) (map[string]any, error) {
	var b map[string]any
	if json.Unmarshal(raw, &b) != nil || preflightObject(b["agents"]) == nil {
		return nil, errPreflight
	}
	isolated := p.kind == "isolatedConfigPreflight"
	if isolated && !heldConfig(b) {
		return nil, errPreflight
	}
	for _, id := range runtimerestore.AgentIDsFromConfig(b) {
		if sysconfig.AgentIDBelongsToSlug(id, p.slug) {
			return nil, errPreflight
		}
	}
	roster := preflightObject(b["agents"])
	entries := preflightObject(roster["entries"])
	list, ok := roster["list"].([]any)
	if (entries == nil) == (!ok) {
		return nil, errPreflight
	}
	var coach, accounts map[string]any
	if isolated {
		owner := strings.Repeat("a", 26)
		mm, err := BuildMattermostAccountsMap(p.slug, &owner, "preflight", nil)
		if err != nil {
			return nil, err
		}
		coach = preflightObject(mm[p.slug+"-coach"])
		if coach == nil {
			return nil, errPreflight
		}
		delete(coach, "groups")
		coach["enabled"], coach["baseUrl"], coach["botToken"] = false, "http://127.0.0.1:1", "octogee-private-native-validation-placeholder"
		channels := preflightObject(b["channels"])
		if channels == nil {
			channels = map[string]any{}
			b["channels"] = channels
		}
		mattermost := preflightObject(channels["mattermost"])
		if mattermost == nil {
			mattermost = map[string]any{}
			channels["mattermost"] = mattermost
		}
		accounts = preflightObject(mattermost["accounts"])
		if accounts == nil {
			accounts = map[string]any{}
		}
		mattermost["enabled"], mattermost["accounts"] = false, accounts
	}
	seen := map[string]bool{}
	for _, id := range ids {
		agent := identity.ParseAgentID(id)
		if agent.Kind == identity.AgentKindUnknown || agent.Username != p.slug || seen[id] {
			return nil, errPreflight
		}
		seen[id] = true
		if err := p.checkStore(id); err != nil {
			return nil, err
		}
		workspace := filepath.Join(p.m.OpenClawDir, "customers", p.slug)
		account := p.slug + "-coach"
		if agent.Kind == identity.AgentKindProject {
			workspace = filepath.Join(workspace, "projects", agent.Project)
			account = p.slug + "-proj-" + agent.Project
		}
		if isolated {
			accounts[account] = coach
		}
		row := map[string]any{"workspace": workspace, "agentDir": filepath.Join(p.m.OpenClawDir, "agents", id, "agent")}
		if entries != nil {
			entries[id] = row
		} else {
			row["id"] = id
			list = append(list, row)
		}
	}
	if entries == nil {
		roster["list"] = list
	}
	return b, nil
}
func (p configPreflight) run(ctx context.Context) (map[string]any, error) {
	if p.kind == "sharedSource" {
		return p.attestSharedSource()
	}
	if err := p.m.rlockConfig(ctx, p.kind == "sharedEligibility"); err != nil {
		return nil, err
	}
	defer p.m.runlockConfig()
	if err := p.check(); err != nil {
		return nil, err
	}
	path := filepath.Join(p.m.OpenClawDir, "openclaw.json")
	if p.kind == "sharedEligibility" {
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		if _, err = p.baseline(raw, nil); err != nil {
			return nil, err
		}
		return map[string]any{"targetPodUid": p.pod, "targetOpenClawSourceSha": p.build, "eligible": true}, nil
	}
	a, err := p.authority(ctx, p.kind, p.input)
	if err != nil {
		if isTransientPreflightError(err) {
			return nil, fmt.Errorf("%w: %w", errPreflightTransient, err)
		}
		return nil, errPreflight
	}
	if a.ConfigRevision != p.revision || a.Desired == nil || !slices.Contains(a.AgentIDs, "octogee-"+p.slug+"-coach") {
		return nil, errPreflight
	}
	isolated := p.kind == "isolatedConfigPreflight"
	for i := 0; i < 2; i++ {
		before, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		base, err := p.baseline(before, a.AgentIDs)
		if err != nil {
			return nil, err
		}
		omissions, err := p.validate(ctx, p.m.OpenClawDir, a.Desired, base, a.AgentIDs, isolated, p.m.LookupEnv)
		if err != nil {
			return nil, err
		}
		if err = p.check(); err != nil {
			return nil, err
		}
		refreshed, err := p.authority(ctx, p.kind, p.input)
		if err != nil {
			if isTransientPreflightError(err) {
				return nil, fmt.Errorf("%w: %w", errPreflightTransient, err)
			}
			return nil, errPreflight
		}
		if !reflect.DeepEqual(refreshed, a) {
			return nil, errPreflight
		}
		for _, id := range a.AgentIDs {
			if err := p.checkStore(id); err != nil {
				return nil, err
			}
		}
		current, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		if bytes.Equal(before, current) {
			return map[string]any{"configRevision": p.revision, "skippedSettings": omissions}, nil
		}
		if isolated {
			return nil, errPreflight
		}
	}
	return nil, errPreflightTransient
}
