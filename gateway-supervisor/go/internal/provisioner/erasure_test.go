package provisioner

import (
	"context"
	"encoding/json"

	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
)

type eraseRPC struct {
	GatewayRPCClient
	live          map[string]any
	root          string
	detached      []string
	detachBatches [][]string
	retain        bool
}

func (r *eraseRPC) ConfigGet(context.Context) (ConfigGetResult, error) {
	return ConfigGetResult{Hash: "hash", Config: map[string]any{"agents": map[string]any{"entries": r.live}}, ConfigRevisionHash: "x", AppliedConfigHash: "x"}, nil
}
func (r *eraseRPC) ConfigPatch(context.Context, any, string, []string) (ConfigPatchResult, error) {
	return ConfigPatchResult{OK: true, Hash: "new"}, nil
}
func (r *eraseRPC) AgentsDetach(_ context.Context, id string) error {
	r.detached = append(r.detached, id)
	if !r.retain {
		delete(r.live, id)
	}
	b, _ := json.Marshal(map[string]any{"agents": map[string]any{"entries": r.live}})
	return os.WriteFile(filepath.Join(r.root, "openclaw.json"), b, 0600)
}
func (r *eraseRPC) AgentsDetachMany(_ context.Context, ids []string) error {
	r.detachBatches = append(r.detachBatches, slices.Clone(ids))
	for _, id := range ids {
		r.detached = append(r.detached, id)
		if !r.retain {
			delete(r.live, id)
		}
	}
	b, _ := json.Marshal(map[string]any{"agents": map[string]any{"entries": r.live}})
	return os.WriteFile(filepath.Join(r.root, "openclaw.json"), b, 0600)
}
func TestSharedErasure(t *testing.T) {
	const coach = "octogee-alice-coach"
	const project = "octogee-alice-proj-harbor-coach"
	const neighbor = "octogee-bob-coach"
	for _, mode := range []string{"durable", "busy", "regular", "retained", "wrong-pod", "isolated", "foreign", "duplicate", "missing", "bad-flag", "symlink", "partial", "remounted", "sidecar", "changed-coverage", "changed-config", "wrong-gateway", "configured project"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			file := func(path string) {
				t.Helper()
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte("fixture"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			for _, agent := range []string{coach, project, neighbor} {
				file(runtimerestore.AgentStorePath(root, agent))
			}
			file(filepath.Join(root, "customers", "alice", "file"))
			rpc := &eraseRPC{live: map[string]any{coach: true, neighbor: true}, root: root, retain: mode == "retained"}
			runtime := NewRuntimeTracker()
			runtime.SetMountedUsers([]string{"alice", "bob"})
			env := func(key string) string { return map[string]string{"OPENCLAW_STATE_DIR": root, "POD_UID": "pod"}[key] }
			l := NewLifecycleService("shared-a", "shared", root, false, "", nil, rpc, runtime, env, nil)
			pub, key := testEd25519Pair(t)
			send := signedTransferCall(t, key)
			m := &MigrationHTTPState{PublicKey: pub, GatewayID: "shared-a", OpenClawDir: root, Lifecycle: l, Runtime: runtime, RPC: rpc, LookupEnv: env}
			coverage := map[string]any{"podUid": "pod", "agentIds": []any{project, coach}, "durableSource": true}
			call := func(want int, mounted bool) {
				t.Helper()
				got := send(m, "unmount", map[string]any{"migrationId": "mig-1", "slug": "alice", "agentStoreErasure": coverage}, want)
				if want == 200 {
					if got["unmounted"] != mounted || got["migrationId"] != "mig-1" || got["slug"] != "alice" {
						t.Fatal(got)
					}
					a, _ := json.Marshal(got["agentStoreErasure"])
					b, _ := json.Marshal(coverage)
					if !slices.Equal(a, b) {
						t.Fatal("coverage changed")
					}
				}
			}
			want := 400
			switch mode {
			case "configured project":
				rpc.live[project] = true
				want = 200
			case "busy":
				m.setReceiving("alice", &rsyncImportSession{})
				want = 409
			case "wrong-pod":
				coverage["podUid"] = "stale"
			case "isolated":
				l.Isolated = true
			case "wrong-gateway":
				m.GatewayID = "gw-other"
			case "foreign":
				coverage["agentIds"] = []any{neighbor}
			case "duplicate":
				coverage["agentIds"] = []any{coach, coach}
			case "missing":
				delete(coverage, "agentIds")
			case "bad-flag":
				coverage["durableSource"] = false
			case "regular":
				delete(coverage, "durableSource")
				want = 200
			case "retained":
				want = 500
			case "partial":
				coverage["agentIds"] = []any{coach}
				want = 500
			case "symlink":
				if err := os.Symlink(t.TempDir(), filepath.Join(root, ".shared-durable-unmounts")); err != nil {
					t.Fatal(err)
				}
				want = 500
			default:
				want = 200
			}
			call(want, true)
			receipts, _ := os.ReadDir(filepath.Join(root, ".shared-durable-unmounts"))
			if _, err := os.Stat(runtimerestore.AgentStorePath(root, neighbor)); err != nil || rpc.live[neighbor] == nil {
				t.Fatal("unrelated agent changed")
			}
			if want != 200 {
				if len(receipts) != 0 || mode != "retained" && len(rpc.detached) > 0 {
					t.Fatal("invalid proof")
				}
				return
			}
			if len(rpc.detached) != 2 || len(rpc.detachBatches) != 1 || slices.Contains(runtime.MountedUsers(), "alice") {
				t.Fatal(rpc.detached, rpc.detachBatches, runtime.MountedUsers())
			}
			if _, err := os.Stat(runtimerestore.AgentStorePath(root, project)); !os.IsNotExist(err) {
				t.Fatal("archive anchor retained")
			}
			if mode == "regular" {
				if len(receipts) != 0 {
					t.Fatal("ordinary erasure created durable receipt")
				}
				return
			}
			if len(receipts) != 1 || receipts[0].Name() != "268b25e06b14ec3d2a6083c5e34c50eef503eaf8bc7f379bdae5da97e5a8e516" {
				t.Fatal(receipts)
			}
			coverage["agentIds"] = []any{coach, project}
			want = 500
			switch mode {
			case "remounted":
				runtime.MarkMounted("alice")
			case "sidecar":
				file(runtimerestore.AgentStorePath(root, coach) + "-wal")
			case "changed-coverage":
				coverage["agentIds"] = []any{coach}
			case "changed-config":
				if err := os.WriteFile(l.OpenClawConfig, []byte(`{"agents":{"entries":{"octogee-alice-coach":{}}}}`), 0600); err != nil {
					t.Fatal(err)
				}
			default:
				want = 200
			}
			call(want, false)
			if len(rpc.detached) != 2 {
				t.Fatal("replay repeated destructive work")
			}
		})
	}
}

func TestSharedErasureRequiresClosedWriters(t *testing.T) {
	root := t.TempDir()
	proc := t.TempDir()
	e := sharedUnmount{Agents: []string{"octogee-alice-coach"}}
	for _, dir := range []string{"1/fd", "1/fdinfo"} {
		if err := os.MkdirAll(filepath.Join(proc, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	db := runtimerestore.AgentStorePath(root, e.Agents[0])
	for n, target := range map[string]string{"1": db, "2": db + "-wal", "3": runtimerestore.AgentStorePath(root, "octogee-alice-coach-other")} {
		if err := os.Symlink(target, filepath.Join(proc, "1", "fd", n)); err != nil {
			t.Fatal(err)
		}
	}
	for _, flags := range []string{"0100002", "0100000", "broken"} {
		if err := os.WriteFile(filepath.Join(proc, "1", "fdinfo", "1"), []byte("flags:\t"+flags+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if (e.checkWriters(proc, root) == nil) != (flags == "0100000") {
			t.Fatalf("incorrect file ownership: %s", flags)
		}
	}
}
