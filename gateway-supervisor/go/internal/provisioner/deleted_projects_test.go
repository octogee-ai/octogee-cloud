package provisioner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

type rosterRPC struct {
	*removalRPC
	reads   int
	batches []int
	busy    error
}

func (r *rosterRPC) ConfigGet(ctx context.Context) (ConfigGetResult, error) {
	r.reads++
	return r.removalRPC.ConfigGet(ctx)
}

func (r *rosterRPC) AgentsDetach(ctx context.Context, id string) error {
	return r.AgentsDetachMany(ctx, []string{id})
}

func (r *rosterRPC) AgentsDetachMany(ctx context.Context, ids []string) error {
	if r.busy != nil {
		return r.busy
	}
	r.batches = append(r.batches, len(ids))
	for _, id := range ids {
		delete(asMap(asMap(r.config["agents"])["entries"]), id)
	}
	return r.removalRPC.AgentsDetachMany(ctx, ids)
}

func TestReconcileDetachesTheAgentsOfDeletedProjects(t *testing.T) {
	type user struct {
		fenced, moved              bool
		agents, projects, archived []string
		state                      string
	}
	check := func(t *testing.T, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	agent := func(slug, project string) string { return "octogee-" + slug + "-proj-" + project + "-coach" }
	setup := func(t *testing.T, users map[string]*user, loaded []string) (*LifecycleService, *rosterRPC) {
		snapshot := func(slug string) map[string]any {
			u := users[slug]
			gateway := "shared-a"
			if u.moved {
				gateway = "shared-b"
			}
			projects := []map[string]any{}
			for _, id := range u.projects {
				projects = append(projects, map[string]any{"projectId": id, "enabled": true})
			}
			return map[string]any{"uid": "u-" + slug, "slug": slug, "gatewayId": gateway, "status": "complete", "persona": nil, "planInputs": map[string]any{}, "contextTemplateKey": "fixture",
				"agentIds": u.agents, "projectAgents": projects, "archivedProjectIds": u.archived, "runtimeMutationFenced": u.fenced}
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/internal/fleet/assigned-users":
				rows := []map[string]any{}
				for slug, u := range users {
					if !u.moved {
						rows = append(rows, snapshot(slug))
					}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"users": rows})
			case "/internal/fleet/assignment-roster":
				rows := []map[string]any{}
				for slug, u := range users {
					if !u.moved {
						rows = append(rows, map[string]any{"uid": "u-" + slug, "epoch": 1, "state": u.state})
					}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"assignments": rows})
			case "/internal/fleet/user-snapshot":
				var in struct{ UID string }
				_ = json.NewDecoder(r.Body).Decode(&in)
				_ = json.NewEncoder(w).Encode(map[string]any{"user": snapshot(in.UID[len("u-"):])})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(srv.Close)
		root := t.TempDir()
		token := filepath.Join(root, "token")
		check(t, os.WriteFile(token, []byte("fixture"), 0o600))
		env := func(key string) string {
			return map[string]string{"GITEA_URL": "https://gitea.example.invalid", "OCTOGEE_API_URL": srv.URL, "FLEET_BROKER_URL": srv.URL, "OCTOGEE_API_SA_TOKEN_PATH": token, "OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH": token}[key]
		}
		entries := map[string]any{}
		for _, id := range loaded {
			entries[id] = map[string]any{}
		}
		rpc := &rosterRPC{removalRPC: &removalRPC{hash: "h1", config: map[string]any{"agents": map[string]any{"entries": entries}}}}
		l := NewLifecycleService("shared-a", "shared", root, false, "", NewProvisionerBroker("shared-a", "rev", env, srv.Client()), rpc, NewRuntimeTracker(), env, func(string) {})
		raw, err := json.Marshal(rpc.config)
		check(t, err)
		check(t, os.WriteFile(l.OpenClawConfig, raw, 0o600))
		for slug := range users {
			mountFixtureWorkspace(t, l, slug)
		}
		return l, rpc
	}
	detached := func(rpc *rosterRPC) []string { return slices.Sorted(slices.Values(rpc.detached)) }

	t.Run("at start-up and after a later deletion", func(t *testing.T) {
		alice := &user{state: "serving", agents: []string{"octogee-alice-coach", agent("alice", "one"), agent("alice", "two"), agent("alice", "joining")}, projects: []string{"one", "two"}, archived: []string{"shelved"}}
		bob := &user{state: "serving", agents: []string{"octogee-bob-coach"}}
		loaded := []string{"octogee-ops-eggman", "octogee-bob-coach", agent("bob", "old"), agent("alice", "shelved")}
		loaded = append(loaded, alice.agents...)
		want := []string{agent("bob", "old")}
		for i := range 12 {
			want = append(want, agent("alice", fmt.Sprintf("old%d", i)))
		}
		slices.Sort(want)
		l, rpc := setup(t, map[string]*user{"alice": alice, "bob": bob}, append(loaded, want[:len(want)-1]...))
		asMap(asMap(rpc.config["agents"])["entries"])[want[len(want)-1]] = map[string]any{}

		check(t, l.ReconcileOnce(t.Context()))
		if got := detached(rpc); !slices.Equal(got, want) {
			t.Fatalf("detached %v, want %v", got, want)
		}
		if slices.Max(rpc.batches) > 8 || len(rpc.batches) != 3 {
			t.Fatalf("config changes %v", rpc.batches)
		}

		reads := rpc.reads
		alice.agents = append(alice.agents, agent("alice", "new"))
		asMap(asMap(rpc.config["agents"])["entries"])[agent("alice", "new")] = map[string]any{}
		check(t, l.ReconcileOnce(t.Context()))
		if rpc.reads != reads {
			t.Fatal("read the config although no project was deleted")
		}

		alice.agents = slices.DeleteFunc(alice.agents, func(id string) bool { return id == agent("alice", "new") })
		rpc.detached, rpc.busy = nil, errors.New("agent still has active work")
		check(t, l.ReconcileOnce(t.Context()))
		rpc.busy = nil
		check(t, l.ReconcileOnce(t.Context()))
		if got := detached(rpc); !slices.Equal(got, []string{agent("alice", "new")}) {
			t.Fatalf("detached %v after the later deletion", got)
		}
	})

	t.Run("not while the user is moving or another config change runs", func(t *testing.T) {
		alice := &user{state: "quiescing", fenced: true, agents: []string{"octogee-alice-coach"}}
		l, rpc := setup(t, map[string]*user{"alice": alice}, []string{"octogee-alice-coach", agent("alice", "old")})
		check(t, l.ReconcileOnce(t.Context()))
		alice.state, alice.fenced = "serving", false
		if !l.configLock.tryLock() {
			t.Fatal("config lock is held")
		}
		check(t, l.ReconcileOnce(t.Context()))
		if len(rpc.detached) != 0 {
			t.Fatalf("detached %v too early", rpc.detached)
		}
		l.configLock.unlock()
		check(t, l.ReconcileOnce(t.Context()))
		if got := detached(rpc); !slices.Equal(got, []string{agent("alice", "old")}) {
			t.Fatalf("detached %v", got)
		}
	})

	t.Run("not when the user or project came back since the reconcile started", func(t *testing.T) {
		alice := &user{state: "serving", agents: []string{"octogee-alice-coach"}}
		for name, change := range map[string]func(){
			"moved":    func() { alice.moved = true },
			"enrolled": func() { alice.agents = append(alice.agents, agent("alice", "old")) },
		} {
			*alice = user{state: "serving", agents: []string{"octogee-alice-coach"}}
			l, rpc := setup(t, map[string]*user{"alice": alice}, []string{"octogee-alice-coach", agent("alice", "old")})
			_, err := l.ReadDesiredUsers(t.Context())
			check(t, err)
			change()
			l.detachDeletedProjects(t.Context())
			if len(rpc.detached) != 0 {
				t.Fatalf("%s: detached %v", name, rpc.detached)
			}
		}
	})
}
