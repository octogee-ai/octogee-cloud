package provisioner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
	"golang.org/x/sys/unix"
)

type delayedStoreQuery struct {
	runtimerestore.NodeAnchorOps
	onPrimary func()
}

func (ops delayedStoreQuery) QueryPostgresStore(_ context.Context, a runtimerestore.PostgresAnchor, query string) ([]map[string]any, error) {
	if strings.Contains(query, "openclaw_schema_meta") {
		return []map[string]any{{"store_id": a.StoreID}}, nil
	}
	if ops.onPrimary != nil {
		ops.onPrimary()
	}
	return []map[string]any{{"agent_id": "octogee-alice-proj-" + a.Schema + "-coach"}}, nil
}

func TestProjectStoreActivation(t *testing.T) {
	ctx := t.Context()
	must := func(t *testing.T, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	must(t, err)
	token := "fixture"
	snap := &BrokerUserSnapshot{Slug: "alice", UID: "u1", ProjectAgents: []BrokerProjectAgent{{ProjectID: "app1", Enabled: true, Token: &token, StoreGeneration: "generation"}}}
	a := fleetbroker.AgentAnchor{AgentID: "octogee-alice-proj-app1-coach", Schema: "app1", StoreID: "11111111-1111-4111-8111-111111111111"}
	path := runtimerestore.AgentStorePath(root, a.AgentID)
	must(t, os.MkdirAll(filepath.Dir(path), 0700))
	write := func(t *testing.T, path, id string) {
		t.Helper()
		must(t, (runtimerestore.NodeAnchorOps{}).WriteAnchorTempFile(ctx, path, runtimerestore.PostgresAnchor{Schema: a.Schema, StoreID: id}))
	}
	l := &LifecycleService{Isolated: true, LookupEnv: func(k string) string {
		if k == "OPENCLAW_STATE_DIR" {
			return root
		}
		return ""
	}}
	registered := fleetbroker.AgentAnchorsResponse{Anchors: []fleetbroker.AgentAnchor{a}}
	for _, mode := range []string{"rename", "overwrite", "receipt", "same-anchor-rename"} {
		t.Run(mode, func(t *testing.T) {
			write(t, path, a.StoreID)
			defer os.Remove(path)
			state := registered
			target := filepath.Join(root, "previous-"+mode)
			if mode == "receipt" {
				st, err := os.Stat(path)
				must(t, err)
				must(t, unix.Setxattr(path, birthAttr, birthTag(st, "generation", a.Schema+"/"+a.StoreID), 0))
				state.Anchors = []fleetbroker.AgentAnchor{}
			} else if mode == "same-anchor-rename" {
				write(t, target, a.StoreID)
			} else {
				write(t, target, "22222222-2222-4222-8222-222222222222")
			}
			l.mountAnchorOps = delayedStoreQuery{}
			if _, err := l.projectRoster(ctx, snap, state, false); err != nil {
				t.Fatalf("healthy project refused: %v", err)
			}
			changed := false
			l.mountAnchorOps = delayedStoreQuery{onPrimary: func() {
				switch mode {
				case "receipt":
					must(t, unix.Removexattr(path, birthAttr))
				case "overwrite":
					b, err := os.ReadFile(target)
					must(t, err)
					must(t, os.WriteFile(path, b, 0600))
				default:
					must(t, os.Rename(target, path))
				}
				changed = true
			}}
			if _, err := l.projectRoster(ctx, snap, state, false); !changed || err == nil {
				t.Fatalf("activation ignored %s during verification", mode)
			}
		})
	}
	t.Run("removed-legacy", func(t *testing.T) {
		legacy := *snap
		legacy.ProjectAgents = append([]BrokerProjectAgent(nil), snap.ProjectAgents...)
		legacy.ProjectAgents[0].StoreGeneration = ""
		must(t, checkProjectGenerations(&legacy, registered))
		gone := registered
		gone.RemovedProjectAgentIDs = []string{a.AgentID}
		if checkProjectGenerations(&legacy, gone) == nil {
			t.Fatal("removed project credentials accepted without generation map")
		}
	})
	t.Run("changed-before-proof", func(t *testing.T) {
		write(t, path, a.StoreID)
		defer os.Remove(path)
		st, err := os.Stat(path)
		must(t, err)
		must(t, unix.Setxattr(path, birthAttr, birthTag(st, "generation", a.Schema+"/"+a.StoreID), 0))
		l.mountAnchorOps = delayedStoreQuery{}
		prev := filepath.Join(root, "retired")
		write(t, prev, "22222222-2222-4222-8222-222222222222")
		b, err := os.ReadFile(prev)
		must(t, err)
		must(t, os.WriteFile(path, b, 0600))
		proofs, err := l.projectStoreBirths(ctx, root, snap, []fleetbroker.AgentAnchor{a}, nil)
		if err == nil || len(proofs) != 0 {
			t.Fatal("sealed file changed before registration")
		}
	})
	t.Run("earlier-store", func(t *testing.T) {
		write(t, path, a.StoreID)
		defer os.Remove(path)
		b := fleetbroker.AgentAnchor{AgentID: "octogee-alice-proj-app2-coach", Schema: "app2", StoreID: "22222222-2222-4222-8222-222222222222"}
		other := runtimerestore.AgentStorePath(root, b.AgentID)
		must(t, os.MkdirAll(filepath.Dir(other), 0700))
		must(t, (runtimerestore.NodeAnchorOps{}).WriteAnchorTempFile(ctx, other, runtimerestore.PostgresAnchor{Schema: b.Schema, StoreID: b.StoreID}))
		defer os.Remove(other)
		pair := *snap
		pair.ProjectAgents = []BrokerProjectAgent{snap.ProjectAgents[0], {ProjectID: "app2", Enabled: true, Token: &token, StoreGeneration: "other"}}
		state := fleetbroker.AgentAnchorsResponse{Anchors: []fleetbroker.AgentAnchor{a, b}}
		l.mountAnchorOps = delayedStoreQuery{}
		_, err := l.projectRoster(ctx, &pair, state, false)
		must(t, err)
		next := filepath.Join(root, "substitution")
		write(t, next, a.StoreID)
		calls := 0
		l.mountAnchorOps = delayedStoreQuery{onPrimary: func() {
			calls++
			if calls == 2 {
				must(t, os.Rename(next, path))
			}
		}}
		if _, err := l.projectRoster(ctx, &pair, state, false); calls != 2 || err == nil {
			t.Fatal("first store replaced while checking second")
		}
	})
	t.Run("corrupt", func(t *testing.T) {
		write(t, path, a.StoreID)
		bad := fleetbroker.AgentAnchor{AgentID: "octogee-alice-proj-app2-coach", Schema: "app2", StoreID: "22222222-2222-4222-8222-222222222222"}
		other := runtimerestore.AgentStorePath(root, bad.AgentID)
		must(t, os.MkdirAll(filepath.Dir(other), 0700))
		must(t, os.WriteFile(other, []byte("invalid SQLite store"), 0600))
		snap.ProjectAgents = append(snap.ProjectAgents, BrokerProjectAgent{ProjectID: "app2", Enabled: true, Token: &token, StoreGeneration: "second"})
		registered.Anchors = append(registered.Anchors, bad)
		l.mountAnchorOps = delayedStoreQuery{}
		for _, isolated := range []bool{true, false} {
			l.Isolated = isolated
			projected, err := l.projectRoster(ctx, snap, registered, true)
			if err != nil || !projected.ProjectAgents[0].Active() || projected.ProjectAgents[1].Active() || !snap.ProjectAgents[1].Active() {
				t.Fatalf("corrupt store affected healthy roster: %v", err)
			}
			if _, err := l.projectRoster(ctx, snap, registered, false); err == nil {
				t.Fatal("corrupt store accepted at activation")
			}
			if _, err := l.projectRoster(ctx, projected, registered, false); err != nil {
				t.Fatal(err)
			}
		}
		if data, err := os.ReadFile(other); err != nil || string(data) != "invalid SQLite store" {
			t.Fatal("corrupt evidence changed")
		}
	})
}
