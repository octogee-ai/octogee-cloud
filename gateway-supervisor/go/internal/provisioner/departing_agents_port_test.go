package provisioner

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
)

type departingRPC struct {
	GatewayRPCClient
	config        ConfigGetResult
	detached      []string
	detachBatches [][]string
	deleted       []string
	fail          map[string]error
}

func (r *departingRPC) ConfigGet(context.Context) (ConfigGetResult, error) { return r.config, nil }

func (r *departingRPC) AgentsDetach(_ context.Context, id string) error {
	r.detached = append(r.detached, id)
	return r.fail[id]
}

func (r *departingRPC) AgentsDetachMany(_ context.Context, ids []string) error {
	r.detachBatches = append(r.detachBatches, slices.Clone(ids))
	for _, id := range ids {
		if err := r.fail[id]; err != nil {
			return err
		}
	}
	r.detached = append(r.detached, ids...)
	return nil
}

func (r *departingRPC) AgentsDelete(_ context.Context, id string, _ bool) error {
	r.deleted = append(r.deleted, id)
	return nil
}

func rosterConfig(revision, applied string) ConfigGetResult {
	return ConfigGetResult{
		ConfigRevisionHash: revision, AppliedConfigHash: applied,
		Config: map[string]any{"agents": map[string]any{"entries": map[string]any{
			"octogee-alice-coach": map[string]any{}, "octogee-alice-proj-web-coach": map[string]any{},
			"octogee-alice-smith-coach": map[string]any{}, "octogee-bob-coach": map[string]any{}, "main": map[string]any{},
		}}},
	}
}

func TestDepartingAgentsAreDetachedNeverDeletedAndOnlyTheUsersOwn(t *testing.T) {
	notFound := &OpenclawWireError{Code: "rpc-error", Message: `agent "octogee-alice-coach" not found`}
	for _, tc := range []struct {
		name         string
		config       ConfigGetResult
		fail         map[string]error
		wantErr      bool
		wantDetached []string
	}{
		{"detaches each of the user's agents", rosterConfig("r1", "r1"), nil, false, []string{"octogee-alice-coach", "octogee-alice-proj-web-coach"}},
		{"an agent already gone lets a retried eviction finish", rosterConfig("r1", "r1"), map[string]error{"octogee-alice-coach": notFound}, false, []string{"octogee-alice-coach", "octogee-alice-proj-web-coach"}},
		{"any other refusal fails the eviction", rosterConfig("r1", "r1"), map[string]error{"octogee-alice-coach": &OpenclawWireError{Code: "rpc-error", Message: "agent drain timed out", ServerCode: "UNAVAILABLE"}}, true, nil},
		{"a config not yet applied detaches nothing", rosterConfig("r2", "r1"), nil, true, []string{}},
		{"a config with no revision detaches nothing", rosterConfig("", ""), nil, true, []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rpc := &departingRPC{config: tc.config, fail: tc.fail}
			l := &LifecycleService{RPC: rpc, Log: func(string) {}}
			err := l.detachDepartingAgents(context.Background(), "alice")
			if (err != nil) != tc.wantErr {
				t.Fatalf("err=%v", err)
			}
			if len(rpc.deleted) != 0 {
				t.Fatalf("deleted %v", rpc.deleted)
			}
			slices.Sort(rpc.detached)
			for _, id := range rpc.detached {
				if id != "octogee-alice-coach" && id != "octogee-alice-proj-web-coach" {
					t.Fatalf("detached another user's agent %s", id)
				}
			}
			if tc.wantDetached != nil && len(rpc.detached)+len(tc.wantDetached) > 0 && !slices.Equal(rpc.detached, tc.wantDetached) {
				t.Fatalf("detached %v, want %v", rpc.detached, tc.wantDetached)
			}
		})
	}
}

func TestDetachDepartingAgentsSeedsCacheWhenAlreadyDetached(t *testing.T) {
	cfg := rosterConfig("r1", "r1")
	cfg.Hash = "h1"
	rpc := &departingRPC{config: cfg}
	cache := &ConfigCache{}
	l := &LifecycleService{RPC: rpc, ConfigCache: cache, Log: func(string) {}}
	if err := l.detachDepartingAgents(context.Background(), "charlie"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(rpc.detached) != 0 {
		t.Fatalf("expected no detach calls, got %v", rpc.detached)
	}
	gotCfg, gotHash := cache.read()
	if gotHash != "h1" || gotCfg == nil {
		t.Fatalf("expected cache seeded with h1, got hash=%q cfgNil=%v", gotHash, gotCfg == nil)
	}
}

type channelRPC struct {
	GatewayRPCClient
	mu      sync.Mutex
	config  ConfigGetResult
	stopped []string
	started []string
	stopErr error
}

func (r *channelRPC) ConfigGet(context.Context) (ConfigGetResult, error) { return r.config, nil }

func (r *channelRPC) ChannelsStop(_ context.Context, channel, account string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stopped = append(r.stopped, channel+":"+account)
	return r.stopErr
}

func (r *channelRPC) ChannelsStart(_ context.Context, channel, account string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.started = append(r.started, channel+":"+account)
	return true, nil
}

func TestMigratingUserChannelsStopAndResumeOnlyThatUsersAccounts(t *testing.T) {
	accounts := map[string]any{"alice-coach": map[string]any{}, "alice-proj-web": map[string]any{}, "alice-smith-coach": map[string]any{}, "bob-coach": map[string]any{}}
	config := func(revision, applied string) ConfigGetResult {
		return ConfigGetResult{ConfigRevisionHash: revision, AppliedConfigHash: applied, Config: map[string]any{"channels": map[string]any{"mattermost": map[string]any{"accounts": accounts}}}}
	}
	want := []string{"mattermost:alice-coach", "mattermost:alice-proj-web"}

	rpc := &channelRPC{config: config("r1", "r1")}
	m := &MigrationHTTPState{RPC: rpc}
	if err := m.setUserChannels(context.Background(), "alice", false, nil); err != nil {
		t.Fatal(err)
	}
	if err := m.setUserChannels(context.Background(), "alice", true, nil); err != nil {
		t.Fatal(err)
	}
	slices.Sort(rpc.stopped)
	slices.Sort(rpc.started)
	if !slices.Equal(rpc.stopped, want) || !slices.Equal(rpc.started, want) {
		t.Fatalf("stopped %v started %v, want %v", rpc.stopped, rpc.started, want)
	}

	failing := &channelRPC{config: config("r1", "r1"), stopErr: &OpenclawWireError{Code: "rpc-error", Message: "account busy"}}
	if err := (&MigrationHTTPState{RPC: failing}).setUserChannels(context.Background(), "alice", false, nil); err == nil {
		t.Fatal("a channel that could not stop did not fail the migration")
	}

	pending := &channelRPC{config: config("r2", "r1")}
	if err := (&MigrationHTTPState{RPC: pending}).setUserChannels(context.Background(), "alice", true, map[string]any{"channels": map[string]any{}}); !errors.Is(err, errUnconfirmed) || len(pending.started) != 0 {
		t.Fatalf("resumed on an unapplied config: err=%v started=%v", err, pending.started)
	}
}
