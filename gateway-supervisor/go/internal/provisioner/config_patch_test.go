package provisioner

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
)

func toolList(t *testing.T, tools map[string]any, key string) []string {
	t.Helper()
	switch v := tools[key].(type) {
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			s, ok := item.(string)
			if !ok {
				t.Fatalf("%s holds a non-string entry: %v", key, v)
			}
			out = append(out, s)
		}
		return out
	}
	t.Fatalf("%s is not a tool list: %v", key, tools[key])
	return nil
}

func TestSharedMountAgentsCarryThePlatformToolPolicy(t *testing.T) {
	member, token := "pppppppppppppppppppppppppp", "tok-alpha"
	coach := BuildUserAgentEntry("alice", "/oc/customers/alice", "/oc/agents/octogee-alice-coach/agent", "Octo", "🐙", "model", false, false, nil)
	projects := BuildProjectAgentEntries("alice", "/oc/customers/alice", "/oc/agents",
		[]BrokerProjectAgent{{ProjectID: "alpha", Enabled: true, MMUserID: &member, Token: &token}}, "model", false, func(string) string { return "" })
	if len(projects) != 1 {
		t.Fatalf("project entries = %v", projects)
	}

	coachTools := asMap(coach["tools"])
	if got := toolList(t, coachTools, "alsoAllow"); !slices.Equal(got, sysconfig.UserWorkflowTools()) {
		t.Errorf("coach alsoAllow = %v, want the platform workflow tools %v", got, sysconfig.UserWorkflowTools())
	}
	if got := toolList(t, coachTools, "deny"); !slices.Equal(got, sysconfig.UserCodeDeniedTools()) {
		t.Errorf("coach deny = %v, want %v", got, sysconfig.UserCodeDeniedTools())
	}

	projectTools := asMap(projects[0]["tools"])
	if got := toolList(t, projectTools, "alsoAllow"); !slices.Equal(got, sysconfig.ProjectAgentAllowedTools()) {
		t.Errorf("project agent alsoAllow = %v, want %v", got, sysconfig.ProjectAgentAllowedTools())
	}
	if got := toolList(t, projectTools, "deny"); !slices.Equal(got, sysconfig.ProjectAgentDeniedTools()) {
		t.Errorf("project agent deny = %v, want %v", got, sysconfig.ProjectAgentDeniedTools())
	}
	senders := asMap(asMap(projectTools["toolsBySender"])["*"])
	if got := toolList(t, senders, "deny"); !slices.Equal(got, sysconfig.ProductivityToolNames()) {
		t.Errorf("project agent toolsBySender deny = %v, want %v", got, sysconfig.ProductivityToolNames())
	}
}

type savedConfigRPC struct {
	GatewayRPCClient
	config                  any
	hash, revision, applied string
	patchIsNoop             bool
	onGet, onPatch, onApply func(call int) error
	gets                    int
	patches, applies        []string
	patched                 []any
}

func (r *savedConfigRPC) ConfigGet(context.Context) (ConfigGetResult, error) {
	r.gets++
	if r.onGet != nil {
		if err := r.onGet(r.gets); err != nil {
			return ConfigGetResult{}, err
		}
	}
	return ConfigGetResult{Config: r.config, Hash: r.hash, ConfigRevisionHash: r.revision, AppliedConfigHash: r.applied}, nil
}

func (r *savedConfigRPC) ConfigPatch(_ context.Context, patch any, hash string, _ []string) (ConfigPatchResult, error) {
	r.patches, r.patched = append(r.patches, hash), append(r.patched, patch)
	if r.onPatch != nil {
		if err := r.onPatch(len(r.patches)); err != nil {
			return ConfigPatchResult{}, err
		}
	}
	return ConfigPatchResult{OK: true, Noop: r.patchIsNoop}, nil
}

func (r *savedConfigRPC) ConfigApply(_ context.Context, _ any, hash string) (ConfigPatchResult, error) {
	r.applies = append(r.applies, hash)
	if r.onApply != nil {
		return ConfigPatchResult{OK: true}, r.onApply(len(r.applies))
	}
	r.applied = r.revision
	return ConfigPatchResult{OK: true}, nil
}

func (r *savedConfigRPC) save(version string) {
	r.config, r.hash, r.revision = map[string]any{"seen": version}, "hash-"+version, "revision-"+version
}

func TestConfigPatchRetriesUntilTheGatewayProvesTheChange(t *testing.T) {
	wire := func(code, message string) error { return &OpenclawWireError{Code: code, Message: message} }
	offline := wire("connect-failed", "gateway restarting")
	conflict := wire("hash-mismatch", "config changed since last load")
	failFirst := func(n int, err error) func(int) error {
		return func(call int) error {
			if call <= n {
				return err
			}
			return nil
		}
	}
	for _, tc := range []struct {
		name             string
		setup            func(r *savedConfigRPC)
		local            bool
		want             AppliedConfigPatchReceipt
		wantErr          string
		patches, applies []string
		lastSeen         string
		took             time.Duration
	}{
		{name: "applied at once", want: AppliedConfigPatchReceipt{Attempts: 1}, patches: []string{"hash-a"}, lastSeen: "a"},
		{name: "connection fails twice while patching", setup: func(r *savedConfigRPC) { r.onPatch = failFirst(2, offline) },
			want: AppliedConfigPatchReceipt{Attempts: 3}, patches: []string{"hash-a", "hash-a", "hash-a"}, lastSeen: "a", took: 3 * time.Second},
		{name: "connection fails while reading", setup: func(r *savedConfigRPC) { r.onGet = failFirst(1, offline) },
			want: AppliedConfigPatchReceipt{Attempts: 2}, patches: []string{"hash-a"}, lastSeen: "a", took: time.Second},
		{name: "gateway names the delay", setup: func(r *savedConfigRPC) {
			r.onPatch = failFirst(1, wire("rpc-error", "rate limit exceeded; retry after 7s"))
		}, want: AppliedConfigPatchReceipt{Attempts: 2}, patches: []string{"hash-a", "hash-a"}, lastSeen: "a", took: 7 * time.Second},
		{name: "another writer wins the race", setup: func(r *savedConfigRPC) {
			r.onPatch = func(call int) error {
				if call == 1 {
					r.save("b")
					return conflict
				}
				return nil
			}
		}, want: AppliedConfigPatchReceipt{Attempts: 2}, patches: []string{"hash-a", "hash-b"}, lastSeen: "b"},
		{name: "refused for good", setup: func(r *savedConfigRPC) {
			r.onPatch = failFirst(9, wire("rpc-error", "would drop agent roster entries without an explicit deletion"))
		}, wantErr: "roster entries", patches: []string{"hash-a"}, lastSeen: "a"},
		{name: "never reachable again", setup: func(r *savedConfigRPC) { r.onPatch = failFirst(99, offline) },
			wantErr: "gateway restarting", patches: []string{"hash-a", "hash-a", "hash-a", "hash-a", "hash-a"}, lastSeen: "a", took: 10 * time.Second},

		{name: "unchanged and live", setup: func(r *savedConfigRPC) { r.patchIsNoop, r.applied = true, "revision-a" },
			want: AppliedConfigPatchReceipt{Attempts: 1, Noop: true}, patches: []string{"hash-a"}, lastSeen: "a"},
		{name: "saved earlier but not live", setup: func(r *savedConfigRPC) { r.patchIsNoop = true },
			want: AppliedConfigPatchReceipt{Attempts: 1}, patches: []string{"hash-a"}, applies: []string{"hash-a"}, lastSeen: "a"},
		{name: "already in the saved config but not live", local: true,
			want: AppliedConfigPatchReceipt{Attempts: 1}, applies: []string{"hash-a"}, lastSeen: "a"},
		{name: "apply answers without going live", setup: func(r *savedConfigRPC) {
			r.patchIsNoop, r.onApply = true, func(int) error { return nil }
		}, wantErr: "applied revision", patches: []string{"hash-a"}, applies: []string{"hash-a"}, lastSeen: "a"},
		{name: "gateway reports no revision", setup: func(r *savedConfigRPC) { r.patchIsNoop, r.revision = true, "" },
			wantErr: "configRevisionHash", patches: []string{"hash-a"}, lastSeen: "a"},
		{name: "another writer saves before the check", setup: func(r *savedConfigRPC) {
			r.patchIsNoop = true
			r.onGet = func(call int) error {
				if call == 2 {
					r.save("b")
				}
				return nil
			}
		}, want: AppliedConfigPatchReceipt{Attempts: 2}, patches: []string{"hash-a", "hash-b"}, applies: []string{"hash-b"}, lastSeen: "b"},
		{name: "another writer saves before the apply", setup: func(r *savedConfigRPC) {
			r.patchIsNoop = true
			r.onApply = func(call int) error {
				if call == 1 {
					r.save("b")
					return conflict
				}
				r.applied = r.revision
				return nil
			}
		}, want: AppliedConfigPatchReceipt{Attempts: 2}, patches: []string{"hash-a", "hash-b"}, applies: []string{"hash-a", "hash-b"}, lastSeen: "b"},
		{name: "another writer saves during the apply", setup: func(r *savedConfigRPC) {
			r.patchIsNoop = true
			r.onApply = func(call int) error {
				if call == 1 {
					r.save("b")
				}
				r.applied = r.revision
				return nil
			}
		}, want: AppliedConfigPatchReceipt{Attempts: 2, Noop: true}, patches: []string{"hash-a", "hash-b"}, applies: []string{"hash-a"}, lastSeen: "b"},
		{name: "connection fails during the check", setup: func(r *savedConfigRPC) {
			r.patchIsNoop, r.applied = true, "revision-a"
			r.onGet = func(call int) error {
				if call == 2 {
					return offline
				}
				return nil
			}
		}, want: AppliedConfigPatchReceipt{Attempts: 2, Noop: true}, patches: []string{"hash-a", "hash-a"}, lastSeen: "a", took: time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				rpc := &savedConfigRPC{}
				rpc.save("a")
				if tc.setup != nil {
					tc.setup(rpc)
				}
				var seen any
				started := time.Now()
				got, err := ApplyConfigPatch(t.Context(), ApplyConfigPatchArgs{SkipIfAlreadyApplied: tc.local, BuildPatch: func(current any) (any, error) {
					seen = asMap(current)["seen"]
					if tc.local {
						return map[string]any{"seen": seen}, nil
					}
					return map[string]any{"mounted": seen}, nil
				}}, ApplyConfigPatchOptions{RPC: rpc, Cache: &ConfigCache{}, InitialBackoff: time.Second, MaxBackoff: 4 * time.Second, TotalDeadline: 10 * time.Second})
				if tc.wantErr == "" {
					tc.want.Mode = "rpc"
				}
				if got != tc.want || (err == nil) != (tc.wantErr == "") || err != nil && !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("got %+v, %v", got, err)
				}
				if !slices.Equal(rpc.patches, tc.patches) || !slices.Equal(rpc.applies, tc.applies) {
					t.Fatalf("patched %v, applied %v", rpc.patches, rpc.applies)
				}
				if n := len(rpc.patched); n > 0 && !reflect.DeepEqual(rpc.patched[n-1], map[string]any{"mounted": seen}) || seen != tc.lastSeen {
					t.Fatalf("last patch %v was built from %v", rpc.patched, seen)
				}
				if took := time.Since(started); took != tc.took {
					t.Fatalf("took %s", took)
				}
			})
		})
	}
}

func TestConfigPatchStopsWaitingWhenItsCallerLeaves(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
		defer cancel()
		rpc := &savedConfigRPC{onPatch: func(int) error { return &OpenclawWireError{Code: "connect-failed", Message: "gateway restarting"} }}
		rpc.save("a")
		started := time.Now()
		_, err := ApplyConfigPatch(ctx, ApplyConfigPatchArgs{BuildPatch: func(any) (any, error) { return map[string]any{}, nil }},
			ApplyConfigPatchOptions{RPC: rpc, InitialBackoff: time.Second, TotalDeadline: time.Minute})
		if !errors.Is(err, context.DeadlineExceeded) || len(rpc.patches) != 2 || time.Since(started) != 1500*time.Millisecond {
			t.Fatalf("%d patches in %s: %v", len(rpc.patches), time.Since(started), err)
		}
	})
}

func TestUserBindingChangesStayWithinTheUser(t *testing.T) {
	bind := func(agent, channel, account string) map[string]any {
		return map[string]any{"agentId": agent, "match": map[string]any{"channel": channel, "accountId": account}}
	}
	alice, aliceWeb := bind("octogee-alice-coach", "mattermost", "alice-coach"), bind("octogee-alice-proj-web-coach", "mattermost", "alice-proj-web")
	aliceTelegram, aliceWebTelegram := bind("octogee-alice-coach", "telegram", "default"), bind("octogee-alice-proj-web-coach", "telegram", "default")
	borrowed := bind("octogee-bob-coach", "mattermost", "alice-proj-old")
	sibling, siblingWeb := bind("octogee-alice-b-coach", "mattermost", "alice-b-coach"), bind("octogee-alice-b-proj-web-coach", "mattermost", "alice-b-proj-web")
	siblingTelegram, bob := bind("octogee-alice-b-coach", "telegram", "default"), bind("octogee-bob-coach", "mattermost", "bob-coach")
	type list = []map[string]any
	for _, tc := range []struct {
		name                string
		current, next, want list
	}{
		{"evicted", list{alice, sibling, aliceWeb, siblingWeb, aliceTelegram, siblingTelegram, borrowed, bob}, nil, list{sibling, siblingWeb, siblingTelegram, bob}},
		{"unchanged keeps its order", list{alice, aliceTelegram, sibling}, list{alice}, list{alice, aliceTelegram, sibling}},
		{"gains a project", list{alice, aliceTelegram, sibling}, list{alice, aliceWeb}, list{aliceTelegram, sibling, alice, aliceWeb}},
		{"loses a project", list{alice, aliceWeb, aliceWebTelegram, siblingWeb}, list{alice}, list{siblingWeb, alice}},
		{"first mount", list{sibling}, list{alice}, list{sibling, alice}},
	} {
		var current []any
		for _, binding := range tc.current {
			current = append(current, binding)
		}
		if got := MergeUserBindings(current, []string{"alice"}, tc.next); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: %v", tc.name, got)
		}
	}

	accounts := map[string]any{}
	for _, id := range []string{"alice-coach", "alice-proj-web", "alice-proj-old", "alice-b-coach", "alice-b-proj-web", "bob-coach"} {
		accounts[id] = map[string]any{"enabled": true}
	}
	config := map[string]any{"channels": map[string]any{"mattermost": map[string]any{"accounts": accounts}}}
	if got := StaleProjectAgentAccountNulls(config, "alice", []string{"alice-proj-web"}); !reflect.DeepEqual(got, map[string]any{"alice-proj-old": nil}) {
		t.Errorf("stale project accounts %v", got)
	}
	want := map[string]any{"channels": map[string]any{"mattermost": map[string]any{"accounts": map[string]any{"alice-coach": nil, "alice-proj-web": nil, "alice-proj-old": nil}}}}
	if got := BuildRemoveUserAccountsPatch(config, []string{"alice"}); !reflect.DeepEqual(got, want) {
		t.Errorf("removed accounts %v", got)
	}
}
