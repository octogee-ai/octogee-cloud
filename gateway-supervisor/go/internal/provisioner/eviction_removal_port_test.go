package provisioner

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"testing"
)

type removalPatch struct {
	patch   map[string]any
	base    string
	replace []string
}

type removalRPC struct {
	GatewayRPCClient
	mu        sync.Mutex
	config    map[string]any
	hash      string
	detached  []string
	patches   []removalPatch
	patchErrs []error
	onPatch   func(*removalRPC)
}

func (r *removalRPC) ConfigGet(context.Context) (ConfigGetResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	raw, _ := json.Marshal(r.config)
	var config map[string]any
	_ = json.Unmarshal(raw, &config)
	return ConfigGetResult{Config: config, Hash: r.hash, ConfigRevisionHash: "rev", AppliedConfigHash: "rev"}, nil
}

func (r *removalRPC) AgentsDetach(_ context.Context, id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.detached = append(r.detached, id)
	return nil
}

func (r *removalRPC) AgentsDetachMany(_ context.Context, ids []string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.detached = append(r.detached, ids...)
	return nil
}

func (r *removalRPC) ConfigPatch(_ context.Context, patch any, base string, replace []string) (ConfigPatchResult, error) {
	r.mu.Lock()
	r.patches = append(r.patches, removalPatch{asMap(patch), base, replace})
	var err error
	if len(r.patchErrs) > 0 {
		err, r.patchErrs = r.patchErrs[0], r.patchErrs[1:]
	}
	hook := r.onPatch
	r.mu.Unlock()
	if hook != nil {
		hook(r)
	}
	return ConfigPatchResult{OK: err == nil}, err
}

func newRemovalLifecycle(t *testing.T, rpc *removalRPC) *LifecycleService {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/internal/fleet/uid-for-slug" {
			t.Error("unexpected call", r.URL.Path)
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	root := t.TempDir()
	token := filepath.Join(root, "token")
	if err := os.WriteFile(token, []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := func(key string) string {
		return map[string]string{"OCTOGEE_API_URL": srv.URL, "FLEET_BROKER_URL": srv.URL, "OCTOGEE_API_SA_TOKEN_PATH": token, "OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH": token}[key]
	}
	l := NewLifecycleService("shared-a", "shared", root, false, "", NewProvisionerBroker("shared-a", "rev", env, srv.Client()), rpc, NewRuntimeTracker(), env, func(string) {})
	for _, rel := range []string{"customers/alice/notes.md", "git-metadata/alice/index", "customers/bob/notes.md"} {
		path := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("kept"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := WriteMountedMarker(l.CustomersDir, "alice"); err != nil {
		t.Fatal(err)
	}
	l.Runtime.MarkMounted("alice")
	return l
}

func removalConfig(roster any) map[string]any {
	return map[string]any{
		"agents": roster,
		"bindings": []any{
			map[string]any{"agentId": "octogee-ops-eggman"},
			map[string]any{"agentId": "octogee-ops-eggman", "match": map[string]any{"channel": "mattermost", "accountId": "alice-coach"}},
			map[string]any{"agentId": "octogee-alice-coach", "match": map[string]any{"channel": "mattermost", "accountId": "alice-coach"}},
			map[string]any{"agentId": "octogee-alice-proj-old-coach"},
			map[string]any{"agentId": "octogee-bob-coach", "match": map[string]any{"channel": "mattermost", "accountId": "bob-coach"}},
		},
		"channels": map[string]any{"mattermost": map[string]any{"accounts": map[string]any{"alice-coach": map[string]any{}, "alice-proj-old": map[string]any{}, "ops-coach": map[string]any{}, "bob-coach": map[string]any{}, "alicesmith-coach": map[string]any{}}}},
	}
}

func keyedRemovalRoster() any {
	return map[string]any{"entries": map[string]any{"octogee-ops-eggman": map[string]any{}, "octogee-alice-coach": map[string]any{}, "octogee-alice-proj-old-coach": map[string]any{}, "octogee-bob-coach": map[string]any{}}}
}

func TestEvictionDetachesTheUsersAgentsAndRemovesOnlyItsAccountsAndBindings(t *testing.T) {
	for _, tc := range []struct {
		name   string
		roster any
	}{
		{"keyed roster", keyedRemovalRoster()},
		{"list roster", map[string]any{"list": []any{map[string]any{"id": "octogee-ops-eggman"}, map[string]any{"id": "octogee-alice-coach"}, map[string]any{"id": "octogee-alice-proj-old-coach"}, map[string]any{"id": "octogee-bob-coach"}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rpc := &removalRPC{config: removalConfig(tc.roster), hash: "h1"}
			l := newRemovalLifecycle(t, rpc)
			if err := l.evictSlug(t.Context(), "alice", func() error { return nil }); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(slices.Sorted(slices.Values(rpc.detached)), []string{"octogee-alice-coach", "octogee-alice-proj-old-coach"}) {
				t.Fatalf("detached %v", rpc.detached)
			}
			if len(rpc.patches) != 1 {
				t.Fatalf("patches %v", rpc.patches)
			}
			p := rpc.patches[0]
			if _, ok := p.patch["agents"]; ok {
				t.Fatalf("removal patch rewrites the roster: %v", p.patch)
			}
			accounts := asMap(asMap(asMap(p.patch["channels"])["mattermost"])["accounts"])
			if !reflect.DeepEqual(accounts, map[string]any{"alice-coach": nil, "alice-proj-old": nil}) {
				t.Fatalf("accounts %v", accounts)
			}
			var kept []string
			for _, b := range p.patch["bindings"].([]any) {
				kept = append(kept, asMap(b)["agentId"].(string))
			}
			if !slices.Equal(kept, []string{"octogee-ops-eggman", "octogee-bob-coach"}) {
				t.Fatalf("bindings %v", p.patch["bindings"])
			}
			if p.base != "h1" || !slices.Contains(p.replace, "bindings") {
				t.Fatalf("base %q replace %v", p.base, p.replace)
			}
			if _, err := os.Stat(filepath.Join(l.OpenClawDir, "customers", "alice")); !os.IsNotExist(err) {
				t.Fatal("departed user's files remain")
			}
			if _, err := os.Stat(filepath.Join(l.OpenClawDir, "customers", "bob", "notes.md")); err != nil {
				t.Fatal("another user's files were removed")
			}
		})
	}
}

func TestEvictionRebuildsItsRemovalFromAFreshConfigAfterLosingTheRevision(t *testing.T) {
	rpc := &removalRPC{config: removalConfig(keyedRemovalRoster()), hash: "h1", patchErrs: []error{&OpenclawWireError{Code: "hash-mismatch", Message: "config changed"}}}
	rpc.onPatch = func(r *removalRPC) {
		r.mu.Lock()
		defer r.mu.Unlock()
		if len(r.patches) == 1 {
			asMap(asMap(r.config["channels"])["mattermost"])["accounts"].(map[string]any)["alice-proj-new"] = map[string]any{}
			r.hash = "h2"
		}
	}
	l := newRemovalLifecycle(t, rpc)
	if err := l.evictSlug(t.Context(), "alice", func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if len(rpc.patches) != 2 || rpc.patches[1].base != "h2" {
		t.Fatalf("patches %v", rpc.patches)
	}
	accounts := asMap(asMap(asMap(rpc.patches[1].patch["channels"])["mattermost"])["accounts"])
	if !reflect.DeepEqual(accounts, map[string]any{"alice-coach": nil, "alice-proj-old": nil, "alice-proj-new": nil}) {
		t.Fatalf("retry did not rebuild from the fresh config: %v", accounts)
	}
}

func TestEvictionWhoseRemovalIsRejectedKeepsTheUsersFilesAndMount(t *testing.T) {
	rpc := &removalRPC{config: removalConfig(keyedRemovalRoster()), hash: "h1", patchErrs: []error{&OpenclawWireError{Code: "invalid-patch", Message: "config patch rejected"}}}
	l := newRemovalLifecycle(t, rpc)
	if err := l.evictSlug(t.Context(), "alice", func() error { return nil }); err == nil {
		t.Fatal("a rejected removal patch reported success")
	}
	if len(rpc.patches) != 1 {
		t.Fatalf("a permanent refusal was retried: %v", rpc.patches)
	}
	for _, rel := range []string{"customers/alice/notes.md", "git-metadata/alice/index"} {
		if _, err := os.Stat(filepath.Join(l.OpenClawDir, rel)); err != nil {
			t.Fatalf("%s removed after a rejected removal", rel)
		}
	}
	if !HasMountedMarker(l.CustomersDir, "alice") || !slices.Contains(l.Runtime.MountedUsers(), "alice") {
		t.Fatal("mount forgotten after a rejected removal")
	}
}
