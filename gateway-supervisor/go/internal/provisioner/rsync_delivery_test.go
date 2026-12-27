package provisioner

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/mmsecrets"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sourcetransferstage"
)

type projectionRPC struct {
	GatewayRPCClient
	cfg            map[string]any
	mode           string
	reads, reloads int
}

func (r *projectionRPC) SecretsReload(context.Context) (SecretsReloadResult, error) {
	r.reloads++
	// OpenClaw counts disabled Mattermost account references as warnings.
	return SecretsReloadResult{OK: true, WarningCount: 2}, nil
}

func (r *projectionRPC) ConfigGet(context.Context) (ConfigGetResult, error) {
	r.reads++
	cfg := ConfigGetResult{Config: r.cfg, ConfigRevisionHash: "new", AppliedConfigHash: "new"}
	switch r.mode {
	case "reload":
		if r.reads == 1 {
			return ConfigGetResult{}, &OpenclawWireError{Code: "connect-failed"}
		}
		if r.reads == 2 {
			cfg.AppliedConfigHash = "old"
		}
	case "superseded":
		if r.reads == 1 {
			cfg.ConfigRevisionHash = "pending"
		}
	case "timeout":
		cfg.AppliedConfigHash = "old"
	}
	return cfg, nil
}

func TestBuilderProjectionVerification(t *testing.T) {
	for _, mode := range []string{"dormant", "reload", "superseded", "timeout", "bindings", "accounts", "cron", "roster", "active"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				rpc := &projectionRPC{mode: mode}
				builder := &builderAdmission{owner: strings.Repeat("a", 26)}
				builder.req.Slug = "alice"
				d := &sharedDelivery{m: &MigrationHTTPState{RPC: rpc, OpenClawDir: "/state"}, builder: builder, scope: transferScope{slug: "alice"}}
				p := &sourcetransferstage.SharedProjection{Slug: "alice", Accounts: map[string]any{}}
				for i, id := range []string{"octogee-alice-coach", "octogee-alice-proj-tide-coach"} {
					ws := []string{"/state/customers/alice", "/state/customers/alice/projects/tide"}[i]
					account := []string{"alice-coach", "alice-proj-tide"}[i]
					ref, err := mmsecrets.SecretRef(account)
					if err != nil {
						t.Fatal(err)
					}
					d.specs = append(d.specs, GatewayRetainedAgentSpec{AgentID: id, Workspace: ws})
					p.Agents = append(p.Agents, map[string]any{"id": id, "workspace": ws})
					p.Accounts[account] = map[string]any{"botToken": ref.AsMap()}
					p.Bindings = append(p.Bindings, map[string]any{"agentId": id, "match": map[string]any{"channel": "mattermost", "accountId": account}})
				}
				current := map[string]any{"agents": map[string]any{"entries": map[string]any{}}, "channels": map[string]any{"mattermost": map[string]any{}}}
				change, err := activationPatch(current, p, "", builder, func(key string) string {
					if key == "OPENCLAW_DIR" {
						return "/state"
					}
					return ""
				})
				if err != nil {
					t.Fatal(err)
				}
				raw, err := json.Marshal(change.Patch)
				if err != nil {
					t.Fatal(err)
				}
				if err = json.Unmarshal(raw, &rpc.cfg); err != nil {
					t.Fatal(err)
				}
				switch mode {
				case "bindings":
					delete(rpc.cfg, "bindings")
				case "accounts":
					asMap(mattermostAccounts(rpc.cfg)["alice-proj-tide"])["enabled"] = true
				case "cron":
					asMap(rpc.cfg["cron"])["enabled"] = true
				case "roster":
					delete(asMap(asMap(rpc.cfg["agents"])["entries"]), "octogee-alice-coach")
				case "active":
					builder.resumeSource = true
				}
				err = d.verifyProjection(t.Context(), p)
				if mode == "dormant" || mode == "reload" {
					if err != nil {
						t.Fatal(err)
					}
				} else if !errors.Is(err, errUnconfirmed) {
					t.Fatalf("expected unconfirmed, got %v", err)
				}
				if mode == "active" && rpc.reloads != 1 || mode != "active" && rpc.reloads != 0 {
					t.Fatal("unexpected reload count", rpc.reloads)
				}
			})
		})
	}
}

type sharedProjectionRPC struct {
	projectionRPC
	owners       []DegradedSecretOwner
	statusErr    error
	recoverAfter int
}

func (r *sharedProjectionRPC) DegradedSecretsStatus(context.Context) ([]DegradedSecretOwner, error) {
	if r.recoverAfter > 0 && r.reloads > r.recoverAfter {
		return nil, r.statusErr
	}
	return r.owners, r.statusErr
}

func TestSharedProjectionSecretWarnings(t *testing.T) {
	profile := func(agent string) DegradedSecretOwner {
		return DegradedSecretOwner{OwnerKind: "account", OwnerID: `["/home/node/.openclaw/agents/` + agent + `/agent/openclaw-agent.sqlite","anthropic:default"]`, State: "unavailable"}
	}
	memoryCapability := func(agent string, paths ...string) DegradedSecretOwner {
		if len(paths) == 0 {
			paths = []string{"agents.entries." + agent + ".memory.search.remote.apiKey"}
		}
		return DegradedSecretOwner{OwnerKind: "capability", OwnerID: "memory-provider:" + agent, State: "unavailable", Paths: paths}
	}
	sandboxCapability := func(agent string, paths ...string) DegradedSecretOwner {
		if len(paths) == 0 {
			paths = []string{"agents.entries." + agent + ".sandbox.ssh.identityData"}
		}
		return DegradedSecretOwner{OwnerKind: "capability", OwnerID: "agent-sandbox:" + agent, State: "unavailable", Paths: paths}
	}
	for name, tc := range map[string]struct {
		owners       []DegradedSecretOwner
		recoverAfter int
		err          error
		want         error
	}{
		"inactive surfaces only":     {},
		"a key refused twice":        {owners: []DegradedSecretOwner{profile("octogee-alice-proj-tide-coach")}, recoverAfter: 2},
		"another user's agents":      {owners: []DegradedSecretOwner{profile("octogee-bob-coach"), profile("octogee-bob-proj-tide-coach")}},
		"another user's memory":      {owners: []DegradedSecretOwner{memoryCapability("octogee-bob-coach"), memoryCapability("octogee-bob-proj-tide-coach")}},
		"another user's sandbox":     {owners: []DegradedSecretOwner{sandboxCapability("octogee-bob-proj-tide-coach")}},
		"similarly named user":       {owners: []DegradedSecretOwner{profile("octogee-alice2-coach"), memoryCapability("octogee-alice2-coach")}},
		"moving user's coach":        {owners: []DegradedSecretOwner{profile("octogee-alice-coach")}, want: errUnconfirmed},
		"moving user's project":      {owners: []DegradedSecretOwner{profile("octogee-bob-coach"), profile("octogee-alice-proj-tide-coach")}, want: errUnconfirmed},
		"moving user's memory":       {owners: []DegradedSecretOwner{memoryCapability("octogee-alice-proj-tide-coach")}, want: errUnconfirmed},
		"inherited default memory":   {owners: []DegradedSecretOwner{memoryCapability("octogee-bob-coach", "memory.search.remote.apiKey")}, want: errUnconfirmed},
		"inherited default sandbox":  {owners: []DegradedSecretOwner{sandboxCapability("octogee-bob-coach", "agents.defaults.sandbox.ssh.identityData")}, want: errUnconfirmed},
		"mixed agent and global mem": {owners: []DegradedSecretOwner{memoryCapability("octogee-bob-coach", "agents.entries.octogee-bob-coach.memory.search.remote.apiKey", "memory.search.remote.headers.Authorization")}, want: errUnconfirmed},
		"mismatched capability path": {owners: []DegradedSecretOwner{memoryCapability("octogee-bob-coach", "agents.entries.octogee-bob-coach.sandbox.ssh.identityData")}, want: errUnconfirmed},
		"empty capability paths":     {owners: []DegradedSecretOwner{{OwnerKind: "capability", OwnerID: "memory-provider:octogee-bob-coach", State: "unavailable"}}, want: errUnconfirmed},
		"cross-user capability path": {owners: []DegradedSecretOwner{memoryCapability("octogee-bob-coach", "agents.entries.octogee-alice-coach.memory.search.remote.apiKey")}, want: errUnconfirmed},
		"unrecognized memory agent":  {owners: []DegradedSecretOwner{memoryCapability("main")}, want: errUnconfirmed},
		"slot-wide capability":       {owners: []DegradedSecretOwner{{OwnerKind: "capability", OwnerID: "web-search:perplexity", State: "unavailable", Paths: []string{"tools.web.search.perplexity.apiKey"}}}, want: errUnconfirmed},
		"unrecognized agent":         {owners: []DegradedSecretOwner{profile("main")}, want: errUnconfirmed},
		"slot-wide owner":            {owners: []DegradedSecretOwner{{OwnerKind: "provider", OwnerID: "openai", State: "unavailable"}}, want: errUnconfirmed},
		"unattributable account":     {owners: []DegradedSecretOwner{{OwnerKind: "account", OwnerID: "mattermost:default", State: "unavailable"}}, want: errUnconfirmed},
		"degraded status unreadable": {err: errRefuseStage, want: errUnconfirmed},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				rpc := &sharedProjectionRPC{owners: tc.owners, statusErr: tc.err, recoverAfter: tc.recoverAfter}
				rpc.cfg = map[string]any{"agents": map[string]any{"entries": map[string]any{"octogee-alice-coach": map[string]any{"workspace": "/state/customers/alice"}}}}
				d := &sharedDelivery{
					m:     &MigrationHTTPState{RPC: rpc, OpenClawDir: "/state"},
					scope: transferScope{slug: "alice"},
					specs: []GatewayRetainedAgentSpec{{AgentID: "octogee-alice-coach", Workspace: "/state/customers/alice"}},
				}
				if err := d.verifyProjection(t.Context(), &sourcetransferstage.SharedProjection{Slug: "alice"}); !errors.Is(err, tc.want) {
					t.Fatalf("got %v, want %v", err, tc.want)
				}
			})
		})
	}
}

type deliveryOps struct{ runtimerestore.AnchorOps }

func (o deliveryOps) QueryPostgresStore(_ context.Context, a runtimerestore.PostgresAnchor, sql string) ([]map[string]any, error) {
	id := "octogee-alice-coach"
	if a.Schema == "alice_tide" {
		id = "octogee-alice-proj-tide-coach"
	}
	if a.Schema == "alice_harbor" {
		id = "octogee-alice-proj-harbor-coach"
	}
	if strings.Contains(sql, "openclaw_schema_meta") {
		return []map[string]any{{"store_id": a.StoreID, "role": "agent", "agent_id": id, "schema_version": "16", "version": float64(16)}}, nil
	}
	return []map[string]any{{"agent_id": id}}, nil
}

func TestNativeSyncDiagnosticStagesOnly(t *testing.T) {
	var logs []string
	m := MigrationHTTPState{Log: func(line string) { logs = append(logs, line) }}
	m.syncFailure("profiles", nil)
	m.syncFailure("arbitrary-workspace-name", errRefuseStage)
	m.syncFailure("profiles", &OpenclawWireError{Message: "sensitive response text"})
	if !slices.Equal(logs, []string{"[native-sync] profiles failed"}) {
		t.Fatal("unexpected diagnostic count or content")
	}
}

func TestImportPreparesRestoredRosterBeforeSubscriptions(t *testing.T) {
	root := t.TempDir()
	ids := []string{"octogee-alice-coach", "octogee-alice-proj-tide-coach"}
	rpc := &deliveryRPC{root: root}
	m := &MigrationHTTPState{RPC: rpc, Lifecycle: &LifecycleService{}}
	d := &sharedDelivery{m: m, scope: transferScope{slug: "alice"}}
	for _, id := range ids {
		d.specs = append(d.specs, GatewayRetainedAgentSpec{AgentID: id})
	}
	subscriptions := 0
	m.Lifecycle.SyncProfiles = func(_ context.Context, slug, provider string) error {
		if slug != "alice" || provider != "" || !slices.Equal(rpc.profiled, ids) {
			t.Fatal("subscription reconciliation preceded restored roster")
		}
		subscriptions++
		return nil
	}
	if d.prepareProfiles(t.Context()) == nil || subscriptions != 0 {
		t.Fatal("deferred agent profiles must prevent publication")
	}
	rpc.cfg = map[string]any{"agents": map[string]any{"entries": map[string]any{ids[0]: map[string]any{}, ids[1]: map[string]any{}}}}
	if err := d.prepareProfiles(t.Context()); err != nil || subscriptions != 1 {
		t.Fatal("confirmed roster did not reach subscription reconciliation", err)
	}
}

type deliveryRPC struct {
	channelMu    sync.Mutex
	profiled     []string
	started      int
	delayRestart bool
	stopBlocked  bool
	connecting   bool
	stops        int
	tide         bool
	GatewayRPCClient
	root                        string
	cfg                         any
	detached, restored, patches int
	ready                       bool
}

func (r *deliveryRPC) BrokerProfilesMaterialize(_ context.Context, ids []string) error {
	// The plugin refuses writes before every requested agent is rostered.
	live := fullAgentListFromCurrent(r.cfg)
	for _, id := range ids {
		if !slices.ContainsFunc(live, func(a map[string]any) bool { return a["id"] == id }) {
			return errRefuseStage
		}
	}
	r.profiled = slices.Clone(ids)
	return nil
}

func (r *deliveryRPC) ConfigGet(ctx context.Context) (ConfigGetResult, error) {
	if r.cfg == nil {
		r.cfg = map[string]any{"agents": map[string]any{"entries": map[string]any{}}}
	}
	return ConfigGetResult{Hash: "hash", Config: r.cfg, AppliedConfigHash: "r", ConfigRevisionHash: "r"}, nil
}

func (r *deliveryRPC) AgentsRestoreMany(ctx context.Context, specs []GatewayRetainedAgentSpec) ([]map[string]any, error) {
	type match struct{ dir, schema string }
	expected := map[string]match{"octogee-alice-coach": {"customers/alice", "alice_coach"}}
	if r.tide {
		expected["octogee-alice-proj-tide-coach"] = match{"customers/alice/projects/tide", "alice_tide"}
	}
	if len(specs) != len(expected) {
		return nil, errRefuseStage
	}
	entries := map[string]any{}
	var restored []map[string]any
	for _, spec := range specs {
		want, ok := expected[spec.AgentID]
		if !ok || spec.Workspace != filepath.Join(r.root, want.dir) || spec.Schema != want.schema {
			return nil, errRefuseStage
		}
		delete(expected, spec.AgentID)
		if err := os.WriteFile(filepath.Join(spec.Workspace, "IDENTITY.md"), []byte("default"), 0600); err != nil {
			return nil, err
		}
		entries[spec.AgentID] = map[string]any{"workspace": spec.Workspace}
		restored = append(restored, map[string]any{"agentId": spec.AgentID})
	}
	r.cfg = map[string]any{"agents": map[string]any{"entries": entries}}
	r.restored++
	return restored, nil
}

func (r *deliveryRPC) AgentsDetach(ctx context.Context, id string) error {
	if id != "octogee-alice-coach" {
		return errRefuseStage
	}
	r.detached++
	r.cfg = nil
	return nil
}
func (r *deliveryRPC) ConfigPatch(_ context.Context, patch any, base string, paths []string) (ConfigPatchResult, error) {
	if base != "hash" || len(paths) == 0 {
		return ConfigPatchResult{}, errRefuseStage
	}
	r.patches++
	r.cfg = patch
	return ConfigPatchResult{OK: true, Config: patch, Hash: "new"}, nil
}
func (r *deliveryRPC) SecretsReload(context.Context) (SecretsReloadResult, error) {
	return SecretsReloadResult{OK: true}, nil
}
func (r *deliveryRPC) ChannelsStatusConnectionGeneration() int64 { return 1 }

func (r *deliveryRPC) ChannelsStatus(context.Context) (any, error) {
	start := r.started
	if r.delayRestart {
		start = 0
	}
	channels := []any{map[string]any{"lastStartAt": float64(start), "accountId": "alice-coach", "running": r.ready, "connected": r.ready && !r.connecting}}
	if r.tide {
		channels = append(channels, map[string]any{"lastStartAt": float64(start), "accountId": "alice-proj-tide", "running": r.ready, "connected": r.ready && !r.connecting})
	}
	return map[string]any{"channelAccounts": map[string]any{"mattermost": channels}}, nil
}
func (r *deliveryRPC) ChannelsStart(_ context.Context, channel, account string) (bool, error) {
	if channel != "mattermost" || account != "alice-coach" && !(r.tide && account == "alice-proj-tide") {
		return false, errRefuseStage
	}
	r.channelMu.Lock()
	defer r.channelMu.Unlock()
	r.started++
	return true, nil
}

func (r *deliveryRPC) AgentsDetachMany(ctx context.Context, ids []string) error {
	if !r.tide || !slices.Equal(ids, []string{"octogee-alice-coach", "octogee-alice-proj-tide-coach"}) {
		return errRefuseStage
	}
	r.detached++
	r.cfg = nil
	return nil
}

func (r *deliveryRPC) ChannelsStop(ctx context.Context, channel, id string) error {
	if r.stopBlocked || channel != "mattermost" || !ownedAccount(id, "alice") {
		return errRefuseStage
	}
	r.channelMu.Lock()
	defer r.channelMu.Unlock()
	r.stops++
	return nil
}

func TestBuilderPatchingRebindsSignedRetryAttempt(t *testing.T) {
	root := t.TempDir()
	slot := filepath.Join(root, ".migration-publications", "alice", "publishing")
	if err := os.MkdirAll(slot, 0700); err != nil {
		t.Fatal(err)
	}
	baseTx := func(phase, attempt string) *publication {
		return &publication{
			stageReceipt: stageReceipt{
				Slug:      "alice",
				Phase:     phase,
				Expedited: true,
				Preserve:  true,
				Attempt:   attempt,
			},
			root:    root,
			dir:     slot,
			current: func(context.Context) error { return nil },
		}
	}

	// Post-commit "applied" must still reject a different attempt ID.
	applied := baseTx("applied", "attempt-1")
	m := &MigrationHTTPState{OpenClawDir: root, Lifecycle: &LifecycleService{inFlightSlugs: map[string]bool{}, inFlightUIDs: map[string]bool{}, appliedFP: map[string]string{}}}
	d := &sharedDelivery{
		m:       m,
		tx:      applied,
		scope:   transferScope{slug: "alice"},
		claim:   transferClaim{custody: sourcetransferstage.IdentityCustody{UID: "uid-1"}},
		builder: &builderAdmission{attempt: "attempt-2", preserve: true},
	}
	if err := d.publish(t.Context(), "", true); !errors.Is(err, errRefuseStage) {
		t.Fatalf("applied phase accepted different attempt: %v", err)
	}
	if applied.Attempt != "attempt-1" {
		t.Fatalf("applied attempt mutated to %q", applied.Attempt)
	}

	// Pre-commit "patching" rebinds Attempt to the new signed retry and persists it
	// before advancing to apply (which fails here on nil activation, after rebinding).
	patching := baseTx("patching", "attempt-1")
	d.tx = patching
	_ = d.publish(t.Context(), "", true)
	if patching.Attempt != "attempt-2" {
		t.Fatalf("patching phase did not rebind attempt, got %q", patching.Attempt)
	}
	var persisted stageReceipt
	if err := readReceipt(filepath.Join(slot, "intent.json"), &persisted); err != nil {
		t.Fatalf("read persisted intent: %v", err)
	}
	if persisted.Attempt != "attempt-2" || persisted.Phase != "patching" {
		t.Fatalf("persisted intent mismatch: %+v", persisted)
	}
}
