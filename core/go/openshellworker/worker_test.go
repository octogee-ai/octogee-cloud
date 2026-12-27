package openshellworker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

var cfg = Config{
	Realm: "test-us", Gateway: "openshell", Endpoint: "https://os.internal:17670",
	Binary: filepath.Join(os.TempDir(), "fixture-openshell"), ClientTLSDir: filepath.Join(os.TempDir(), "fixture-keys"),
	AdminSubject: "test-cleaner", AdminRole: "platform-admin", IdentityProvider: "mtls",
	SentinelName: "pool-sentinel", SentinelID: "proof-01",
}
var target = Target{Realm: "test-us", Workspace: "ocw-123456789abcdef", PlacementID: "placement-1", Subject: "shared-123abc", Generation: 2}

// Emulate only the pinned workspace CLI. Each mutation can lose its reply after
// commit so a fresh reconcile must discover the server state without guessing.
type provider struct {
	client                                  *Client
	principal, sentinelMembers, sandboxList string
	inventory                               []workspace
	members                                 []member
	mutations                               []string
	lose, ignore                            string
}

func fixture(t testing.TB) *provider {
	t.Helper()
	c, err := New(cfg)
	requireOK(t, err)
	p := &provider{client: c, principal: `{"subject":"test-cleaner","identity_provider":"mtls","roles":["platform-admin"]}`,
		inventory: []workspace{{Name: cfg.SentinelName, ID: cfg.SentinelID, Status: "Active"}}, members: []member{},
		sentinelMembers: `{"members":[],"next_page_token":""}`, sandboxList: `{"sandboxes":[],"next_page_token":""}`}
	c.run = p.call
	return p
}

func page(field string, v any) ([]byte, error) {
	return json.Marshal(map[string]any{field: v, "next_page_token": ""})
}

func (p *provider) call(_ context.Context, args ...string) ([]byte, error) {
	cmd := strings.Join(args, " ")
	w := target.Workspace
	switch cmd {
	case "whoami -o json":
		return []byte(p.principal), nil
	case "workspace list -o json":
		return page("workspaces", p.inventory)
	case "workspace member list --workspace " + cfg.SentinelName + " -o json":
		return []byte(p.sentinelMembers), nil
	case "workspace member list --workspace " + w + " -o json":
		return page("members", p.members)
	case "--workspace " + w + " sandbox list -o json":
		return []byte(p.sandboxList), nil
	}
	if len(args) == 5 && args[0] == "workspace" && args[1] == "get" && args[3] == "-o" && args[4] == "json" {
		for _, entry := range p.inventory {
			if entry.Name == args[2] {
				return json.Marshal(entry)
			}
		}
		return nil, errors.New("workspace not found")
	}
	var created workspace
	var op string
	switch {
	case strings.HasPrefix(cmd, "workspace create --name "+w+" --label "):
		op = "create"
		if !slices.Equal(args[len(args)-2:], []string{"-o", "json"}) {
			return nil, fmt.Errorf("missing response format")
		}
		args = args[:len(args)-2]
		labels := map[string]string{}
		for i := 4; i < len(args); i += 2 {
			if args[i] != "--label" || i+1 >= len(args) {
				return nil, fmt.Errorf("bad label")
			}
			k, v, _ := strings.Cut(args[i+1], "=")
			labels[k] = v
		}
		created = workspace{Name: w, ID: "provider-id", Status: "Active", Labels: labels}
		if p.ignore != op {
			p.inventory = append(p.inventory, created)
		}
	case cmd == "workspace member add --workspace "+w+" --subject "+MemberSubject(target)+" --role user":
		op = "add"
		if p.ignore != op {
			p.members = append(p.members, member{Subject: MemberSubject(target), Role: "user"})
		}
	case cmd == "workspace member remove --workspace "+w+" --subject "+MemberSubject(target):
		op = "remove"
		if p.ignore != op {
			p.members = slices.DeleteFunc(p.members, func(m member) bool { return m.Subject == MemberSubject(target) })
		}
	case cmd == "workspace delete "+w:
		op = "delete"
		if p.ignore != op {
			p.inventory = slices.DeleteFunc(p.inventory, func(item workspace) bool { return item.Name == w })
			p.members = []member{}
		}
	default:
		p.mutations = append(p.mutations, "unexpected:"+cmd)
		return nil, fmt.Errorf("unexpected CLI invocation %s", cmd)
	}
	p.mutations = append(p.mutations, op)
	if p.lose == op {
		p.lose = ""
		return nil, errors.New("sensitive")
	}
	if op == "create" {
		return json.Marshal(created)
	}
	return nil, nil
}

func TestReplay(t *testing.T) {
	for _, op := range []string{"", "create", "add", "remove", "delete"} {
		t.Run(op, func(t *testing.T) {
			ctx := t.Context()
			p := fixture(t)
			p.lose = op
			a := target
			if op == "create" || op == "add" {
				if _, err := p.client.Ensure(ctx, a); err == nil || strings.Contains(err.Error(), "sensitive") {
					t.Fatal(err)
				}
			}
			for range 2 {
				id, err := p.client.Ensure(ctx, a)
				if err != nil || id != "provider-id" {
					t.Fatal(id, err)
				}
				a.WorkspaceID = id
			}
			other := a
			other.PlacementID = "other-placement"
			if len(p.members) != 1 || p.members[0].Subject == a.Subject || p.members[0].Subject == MemberSubject(other) {
				t.Fatal("expected placement-specific grant")
			}
			if op == "remove" || op == "delete" {
				if err := p.client.Remove(ctx, a); err == nil || strings.Contains(err.Error(), "sensitive") {
					t.Fatal(err)
				}
			}
			for range 2 {
				requireOK(t, p.client.Remove(ctx, a))
			}
			if !slices.Equal(p.mutations, []string{"create", "add", "remove", "delete"}) {
				t.Fatal(p.mutations)
			}
		})
	}
}

func TestRejectsAmbiguousAbsence(t *testing.T) {
	for name, change := range map[string]func(*provider){
		"role":        func(p *provider) { p.principal = strings.Replace(p.principal, "platform-admin", "user", 1) },
		"subject":     func(p *provider) { p.principal = strings.Replace(p.principal, "test-cleaner", "other", 1) },
		"issuer":      func(p *provider) { p.principal = strings.Replace(p.principal, "mtls", "other", 1) },
		"empty":       func(p *provider) { p.inventory = []workspace{} },
		"wrong realm": func(p *provider) { p.inventory[0].ID = "other" },
		"filtered": func(p *provider) {
			p.sentinelMembers = `{"members":[{"subject":"test-cleaner","role":"user"}],"next_page_token":""}`
		},
		"missing token": func(p *provider) { p.sentinelMembers = `{"members":[]}` },
		"partial":       func(p *provider) { p.sentinelMembers = `{"members":[],"next_page_token":"next"}` },
		"null":          func(p *provider) { p.sentinelMembers = `{"members":null,"next_page_token":""}` },
		"duplicate list": func(p *provider) {
			p.sentinelMembers = `{"members":[{"subject":"admin"}],"members":[],"next_page_token":""}`
		},
		"duplicate next token":   func(p *provider) { p.sentinelMembers = `{"members":[],"next_page_token":"more","next_page_token":""}` },
		"duplicate escaped list": func(p *provider) { p.sentinelMembers = `{"members":[{}],"m\u0065mbers":[],"next_page_token":""}` },
		"ambiguous principal": func(p *provider) {
			p.principal = strings.Replace(p.principal, `"subject":`, `"Subject":"other","subject":`, 1)
		},
		"ambiguous": func(p *provider) { p.inventory = append(p.inventory, p.inventory[0]) },
	} {
		t.Run(name, func(t *testing.T) {
			p := fixture(t)
			change(p)
			if p.client.Remove(t.Context(), target) == nil {
				t.Fatal("accepted absence")
			}
			if _, err := p.client.Ensure(t.Context(), target); err == nil || len(p.mutations) != 0 {
				t.Fatal(err, p.mutations)
			}
		})
	}
}

func TestCanceledCreatePinsCompletedResponse(t *testing.T) {
	p := fixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	p.client.run = func(ctx context.Context, args ...string) ([]byte, error) {
		data, err := p.call(ctx, args...)
		if args[0] == "workspace" && args[1] == "create" {
			cancel()
		}
		return commandResult(ctx, args, data, err)
	}
	a := target
	a.ObserveWorkspace = func(id string) { a.WorkspaceID = id }
	id, err := p.client.Ensure(ctx, a)
	if !errors.Is(err, context.Canceled) || id != "provider-id" || a.WorkspaceID != id || len(p.mutations) != 1 {
		t.Fatal(id, err, a.WorkspaceID, p.mutations)
	}
	p.inventory[1].ID = "replacement"
	if _, err := p.client.Ensure(t.Context(), a); !errors.Is(err, errIdentity) || len(p.mutations) != 1 {
		t.Fatal("adopted replacement", err, p.mutations)
	}
}

func TestRefusesWrongIdentity(t *testing.T) {
	for name, change := range map[string]func(*provider, *Target){
		"realm":           func(_ *provider, a *Target) { a.Realm = "elsewhere" },
		"generation":      func(_ *provider, a *Target) { a.Generation++ },
		"placement":       func(_ *provider, a *Target) { a.PlacementID = "different" },
		"workspace ID":    func(_ *provider, a *Target) { a.WorkspaceID = "different" },
		"wrong subject":   func(_ *provider, a *Target) { a.Subject = "shared-other" },
		"other member":    func(p *provider, _ *Target) { p.members[0].Subject = "other" },
		"unexpected role": func(p *provider, _ *Target) { p.members[0].Role = "admin" },
		"wrong owner":     func(p *provider, _ *Target) { p.inventory[1].Labels["owner"] = "other" },
	} {
		t.Run(name, func(t *testing.T) {
			p := fixture(t)
			a := target
			id, err := p.client.Ensure(t.Context(), a)
			requireOK(t, err)
			a.WorkspaceID = id
			change(p, &a)
			if err := p.client.Remove(t.Context(), a); err == nil || len(p.mutations) != 2 {
				t.Fatal(err, p.mutations)
			}
		})
	}
}

func TestUnconfirmedMutation(t *testing.T) {
	ops := []string{"create", "add", "remove", "delete"}
	for i, op := range ops {
		t.Run(op, func(t *testing.T) {
			p := fixture(t)
			p.ignore = op
			a := target
			if op == "create" {
				p.client.run = func(ctx context.Context, args ...string) ([]byte, error) {
					raw, err := p.call(ctx, args...)
					if args[0] == "workspace" && args[1] == "create" {
						var w workspace
						if err != nil || json.Unmarshal(raw, &w) != nil || !matches(&w, a) || len(p.inventory) != 1 {
							t.Fatal("expected a successful create reply without a persisted workspace")
						}
					}
					return raw, err
				}
			}
			id, err := p.client.Ensure(t.Context(), a)
			if op == "remove" || op == "delete" {
				requireOK(t, err)
				a.WorkspaceID = id
				err = p.client.Remove(t.Context(), a)
			}
			if err == nil {
				t.Fatalf("accepted lost %s", op)
			}
			if want := ops[:i+1]; !slices.Equal(p.mutations, want) {
				t.Fatalf("expected mutations %v, got %v", want, p.mutations)
			}
		})
	}
}

func TestCreateWithDuplicateAttributionCannotGrant(t *testing.T) {
	p := fixture(t)
	p.client.run = func(ctx context.Context, args ...string) ([]byte, error) {
		raw, err := p.call(ctx, args...)
		if len(args) > 1 && args[0] == "workspace" && args[1] == "create" && err == nil {
			duplicate := p.inventory[1]
			duplicate.Name, duplicate.ID = "other", "other-id"
			p.inventory = append(p.inventory, duplicate)
		}
		return raw, err
	}
	if id, err := p.client.Ensure(t.Context(), target); id == "" || !errors.Is(err, errIdentity) || !slices.Equal(p.mutations, []string{"create"}) {
		t.Fatal(id, err, p.mutations)
	}
}

func TestPinAfterLostGrant(t *testing.T) {
	p := fixture(t)
	p.lose = "add"
	a := target
	id, err := p.client.Ensure(t.Context(), a)
	if err == nil || id == "" || id != p.inventory[1].ID {
		t.Fatal(id, err)
	}
	a.WorkspaceID = id
	p.inventory[1].ID = "replacement"
	if _, err = p.client.Ensure(t.Context(), a); !errors.Is(err, errIdentity) || !errors.Is(p.client.Remove(t.Context(), a), errIdentity) || len(p.mutations) != 2 {
		t.Fatal(err, p.mutations)
	}
}

func TestUnconfirmedCreateWithConflictingName(t *testing.T) {
	for _, kind := range []string{"renamed", "changed-owner", "extra-label", "inactive"} {
		t.Run(kind, func(t *testing.T) {
			p := fixture(t)
			p.lose = "create"
			ctx := t.Context()
			if id, err := p.client.Ensure(ctx, target); id != "" || !errors.Is(err, errPending) || len(p.inventory) != 2 {
				t.Fatal("expected committed create with lost reply", id, err)
			}
			renamed := &p.inventory[1]
			renamed.Name = "ocw-abcdef123456789"
			switch kind {
			case "changed-owner":
				renamed.Labels["owner"] = "other"
			case "extra-label":
				renamed.Labels["foreign"] = "other"
			case "inactive":
				renamed.Status = "Deleting"
			}
			if err := p.client.Remove(ctx, target); !errors.Is(err, errIdentity) {
				t.Error("reported absence of renamed placement", err)
			}
			if id, err := p.client.Ensure(ctx, target); id != "" || !errors.Is(err, errIdentity) {
				t.Error("recreated renamed placement", id, err)
			}
			if !slices.Equal(p.mutations, []string{"create"}) || len(p.inventory) != 2 || len(p.members) != 0 {
				t.Fatal("modified ambiguous inventory", p.mutations)
			}
		})
	}
}

func TestPinnedWorkspaceWithDuplicateAttribution(t *testing.T) {
	p := fixture(t)
	ctx := t.Context()
	id, err := p.client.Ensure(ctx, target)
	requireOK(t, err)
	pinned := target
	pinned.WorkspaceID = id
	duplicate := p.inventory[1]
	duplicate.Name, duplicate.ID = "other", "other-id"
	p.inventory = append(p.inventory, duplicate)
	if err := p.client.Check(ctx, pinned); !errors.Is(err, errIdentity) {
		t.Fatal("renewed ambiguous placement", err)
	}
	if id, err := p.client.Ensure(ctx, pinned); id != "" || !errors.Is(err, errIdentity) {
		t.Fatal("accepted ambiguous placement", id, err)
	}
	if err := p.client.Remove(ctx, pinned); !errors.Is(err, errIdentity) || !slices.Equal(p.mutations, []string{"create", "add"}) {
		t.Fatal("modified ambiguous placement", err, p.mutations)
	}
}

func TestCreateCannotReuseObservedID(t *testing.T) {
	for _, reused := range []string{cfg.SentinelID, "other-id"} {
		t.Run(reused, func(t *testing.T) {
			p := fixture(t)
			p.inventory = append(p.inventory, workspace{Name: "other", ID: "other-id", Status: "Active"})
			p.client.run = func(ctx context.Context, args ...string) ([]byte, error) {
				raw, err := p.call(ctx, args...)
				if args[0] == "workspace" && args[1] == "create" && err == nil {
					// The provider repeats the conflicting ID on subsequent get, too.
					created := &p.inventory[len(p.inventory)-1]
					created.ID = reused
					return json.Marshal(created)
				}
				return raw, err
			}
			if id, err := p.client.Ensure(t.Context(), target); id != "" || err == nil ||
				len(p.members) != 0 || !slices.Equal(p.mutations, []string{"create"}) {
				t.Fatalf("accepted duplicate ID: %q %v %v", id, err, p.mutations)
			}
		})
	}
}

func TestPlacementAcrossInventoryOrder(t *testing.T) {
	p := fixture(t)
	a := target
	id, err := p.client.Ensure(t.Context(), a)
	requireOK(t, err)
	a.WorkspaceID = id
	// Other placements on the same gateway and epoch remain independent.
	p.inventory = append(p.inventory, workspace{Name: "other", ID: "other-id", Status: "Active",
		Labels: map[string]string{"owner": "other", "gateway": a.Subject, "placement": "another", "epoch": "2"}})
	requireOK(t, p.client.Check(t.Context(), a))
	requireOK(t, p.client.Remove(t.Context(), a))
	if len(p.inventory) != 2 || p.inventory[1].ID != "other-id" {
		t.Fatal("unrelated workspace removed")
	}
}

func TestRemoveRevokesOnlyConfirmedPlacementWithForeignMember(t *testing.T) {
	p := fixture(t)
	a := target
	id, err := p.client.Ensure(t.Context(), a)
	requireOK(t, err)
	a.WorkspaceID = id
	foreign := member{Subject: "unrelated", Role: "user"}
	p.members = append([]member{foreign}, p.members...)
	if _, err := p.client.Ensure(t.Context(), a); !errors.Is(err, errIdentity) {
		t.Fatalf("accepted foreign membership: %v", err)
	}
	for range 2 {
		if err := p.client.Remove(t.Context(), a); !errors.Is(err, errIdentity) {
			t.Fatalf("expected foreign membership to block deletion: %v", err)
		}
		if !slices.Equal(p.members, []member{foreign}) || len(p.inventory) != 2 ||
			!slices.Equal(p.mutations, []string{"create", "add", "remove"}) {
			t.Fatalf("expected only placement revocation: members=%v mutations=%v", p.members, p.mutations)
		}
	}
}

func TestRemoveRechecksPinBeforeRevokingWithForeignMember(t *testing.T) {
	p := fixture(t)
	a := target
	id, err := p.client.Ensure(t.Context(), a)
	requireOK(t, err)
	a.WorkspaceID = id
	p.members = append(p.members, member{Subject: "foreign", Role: "user"})
	p.client.run = func(ctx context.Context, args ...string) ([]byte, error) {
		if args[0] == "workspace" && args[1] == "get" {
			p.inventory[1].ID = "replacement"
		}
		return p.call(ctx, args...)
	}
	if err := p.client.Remove(t.Context(), a); !errors.Is(err, errIdentity) || len(p.mutations) != 2 {
		t.Fatal(err, p.mutations)
	}
}

func TestRemoveRefusesAmbiguousPlacementSubject(t *testing.T) {
	for _, role := range []string{"user", "admin"} {
		t.Run(role, func(t *testing.T) {
			p := fixture(t)
			a := target
			id, err := p.client.Ensure(t.Context(), a)
			requireOK(t, err)
			a.WorkspaceID = id
			p.members = append(p.members, member{Subject: MemberSubject(a), Role: role})
			if err := p.client.Remove(t.Context(), a); !errors.Is(err, errIdentity) || len(p.mutations) != 2 {
				t.Fatal(err, p.mutations)
			}
		})
	}
}

func TestCleanupNeedsDurableIdentity(t *testing.T) {
	p := fixture(t)
	ctx := t.Context()
	id, err := p.client.Ensure(ctx, target)
	requireOK(t, err)
	if !errors.Is(p.client.Remove(ctx, target), errIdentity) || len(p.mutations) != 2 {
		t.Fatal("unpinned cleanup", p.mutations)
	}
	a := target
	a.ObserveWorkspace = func(uid string) { a.WorkspaceID = uid }
	p.lose = "remove"
	if p.client.Remove(ctx, a) == nil || a.WorkspaceID != id || len(p.members) != 0 {
		t.Fatal("lost revoke", a.WorkspaceID, p.members)
	}
	p.inventory[1].ID = "replacement"
	if !errors.Is(p.client.Remove(ctx, a), errIdentity) || len(p.mutations) != 3 {
		t.Fatal("adopted replacement", p.mutations)
	}
}

func TestWorkloadBlocksDeletion(t *testing.T) {
	p := fixture(t)
	if _, err := p.client.Ensure(t.Context(), target); err != nil {
		t.Fatal(err)
	}
	p.sandboxList = `{"sandboxes":[{"phase":"Stopped"}],"next_page_token":""}`
	a := target
	a.WorkspaceID = p.inventory[1].ID
	if err := p.client.Remove(t.Context(), a); err == nil || len(p.members) > 0 || len(p.inventory) != 2 {
		t.Fatal(err, p.mutations)
	}
}

func BenchmarkReconcile(b *testing.B) {
	for _, n := range []int{1, 96} {
		b.Run(fmt.Sprintf("%d-resident", n), func(b *testing.B) {
			p := fixture(b)
			for i := 1; i < n; i++ {
				p.inventory = append(p.inventory, workspace{Name: fmt.Sprintf("ws-%d", i), ID: fmt.Sprintf("id-%d", i), Status: "Active"})
			}
			b.ReportAllocs()
			for b.Loop() {
				p.mutations = p.mutations[:0]
				id, err := p.client.Ensure(b.Context(), target)
				if err != nil {
					b.Fatal(err)
				}
				a := target
				a.WorkspaceID = id
				if err := p.client.Remove(b.Context(), a); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestRejectsUnsafeRoute(t *testing.T) {
	for _, endpoint := range []string{"https://user@host:1234", "http://host:80", "https://host", "https://host:0", "https://host:65536", "https://host:443/path", "https://host:443?query"} {
		route := cfg
		route.Endpoint = endpoint
		if _, err := New(route); err == nil {
			t.Errorf("accepted invalid endpoint %s", endpoint)
		}
	}
	for _, s := range []string{"", target.Workspace, "default", "--sentinel"} {
		route := cfg
		route.SentinelName = s
		if _, err := New(route); err == nil {
			t.Errorf("accepted invalid sentinel %s", s)
		}
	}
}

func TestBoundedInventory(t *testing.T) {
	for _, n := range []int{99, 100} {
		t.Run(fmt.Sprintf("%d-resident", n), func(t *testing.T) {
			p := fixture(t)
			for i := 1; i < n; i++ {
				p.inventory = append(p.inventory, workspace{Name: fmt.Sprintf("ws-%d", i), ID: fmt.Sprintf("id-%d", i), Status: "Active"})
			}
			id, err := p.client.Ensure(t.Context(), target)
			if n == 99 {
				if err != nil || id != "provider-id" || len(p.inventory) != 100 || !slices.Equal(p.mutations, []string{"create", "add"}) {
					t.Fatal("failed to admit final available workspace", id, err, p.mutations)
				}
			} else if err == nil || len(p.mutations) != 0 {
				t.Fatal("admitted beyond inventory bound")
			}
			a := target
			a.WorkspaceID = id
			requireOK(t, p.client.Remove(t.Context(), a))
		})
	}
}

func TestBoundedOutput(t *testing.T) {
	var out output
	if _, err := out.Write(make([]byte, 1<<20)); err != nil {
		t.Fatal(err)
	}
	if _, err := out.Write([]byte{1}); err == nil {
		t.Fatal("accepted oversize response")
	}
}

func TestConfirmedWorkspaceNotRecreated(t *testing.T) {
	p := fixture(t)
	a := target
	a.WorkspaceID = "old-id"
	if _, err := p.client.Ensure(t.Context(), a); err == nil || len(p.mutations) != 0 {
		t.Fatal("recreated missing confirmed workspace")
	}
}

func TestRefusesPartialInventory(t *testing.T) {
	p := fixture(t)
	original := p.client.run
	p.client.run = func(ctx context.Context, args ...string) ([]byte, error) {
		if strings.Join(args, " ") == "workspace list -o json" {
			return []byte(`{"workspaces":[{"name":"pool-sentinel","id":"proof-01","status":"Active"}],"next_page_token":"more"}`), nil
		}
		return original(ctx, args...)
	}
	if p.client.Remove(t.Context(), target) == nil {
		t.Fatal("trusted truncated inventory")
	}
}

func TestReplacementDuringCleanup(t *testing.T) {
	p := fixture(t)
	if _, err := p.client.Ensure(t.Context(), target); err != nil {
		t.Fatal(err)
	}
	original := p.client.run
	p.client.run = func(ctx context.Context, args ...string) ([]byte, error) {
		if args[0] == "--workspace" {
			p.inventory[1].ID = "new-id"
		}
		return original(ctx, args...)
	}
	a := target
	a.WorkspaceID = p.inventory[1].ID
	if p.client.Remove(t.Context(), a) == nil || len(p.inventory) != 2 {
		t.Fatal("deleted replacement")
	}
}

func TestContextErrorsAtEveryRead(t *testing.T) {
	// Exercise repeated reads too, including confirmation after each mutation.
	inventory := []string{"whoami", "workspace list", "workspace member list --workspace " + cfg.SentinelName}
	members := "workspace member list --workspace " + target.Workspace
	get := "workspace get " + target.Workspace
	sandboxes := "--workspace " + target.Workspace + " sandbox list"
	for op, reads := range map[string][]string{
		"Check":  slices.Concat(inventory, []string{members, sandboxes, get}),
		"Ensure": slices.Concat(inventory, inventory, []string{sandboxes, members, get, members, get}),
		"Remove": slices.Concat(inventory, []string{members, get, members, sandboxes, get}, inventory),
	} {
		for i, stage := range reads {
			for _, want := range []error{context.Canceled, context.DeadlineExceeded} {
				t.Run(fmt.Sprintf("%s/%d-%s/%v", op, i, stage, want), func(t *testing.T) {
					p := fixture(t)
					a := target
					if op != "Ensure" {
						id, err := p.client.Ensure(t.Context(), a)
						requireOK(t, err)
						a.WorkspaceID = id
					}
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					index := 0
					p.client.run = func(ctx context.Context, args ...string) ([]byte, error) {
						if index > i {
							t.Fatal("continued after interrupted read")
						}
						if args[1] != "create" && args[len(args)-1] == "json" {
							if got := strings.Join(args[:len(args)-2], " "); got != reads[index] {
								t.Fatalf("expected read %s, got %s", reads[index], got)
							}
							index++
							if index > i {
								if want == context.Canceled {
									cancel()
									return nil, errCLI
								}
								return nil, fmt.Errorf("private diagnostics: %w", want)
							}
						}
						return p.call(ctx, args...)
					}
					var err error
					switch op {
					case "Check":
						err = p.client.Check(ctx, a)
					case "Ensure":
						_, err = p.client.Ensure(ctx, a)
					case "Remove":
						err = p.client.Remove(ctx, a)
					}
					if err != want {
						t.Fatalf("expected sanitized %v, got %v", want, err)
					}
				})
			}
		}
	}
}

func TestCheckFinalWorkspaceRead(t *testing.T) {
	for _, want := range []error{context.Canceled, context.DeadlineExceeded, errCLI, errIdentity} {
		t.Run(want.Error(), func(t *testing.T) {
			p := fixture(t)
			a := target
			id, err := p.client.Ensure(t.Context(), a)
			requireOK(t, err)
			a.WorkspaceID = id
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			p.client.run = func(ctx context.Context, args ...string) ([]byte, error) {
				if args[0] == "workspace" && args[1] == "get" {
					switch want {
					case context.Canceled:
						cancel()
						return nil, errCLI
					case context.DeadlineExceeded:
						return nil, context.DeadlineExceeded
					case errCLI:
						return nil, errors.New("private CLI diagnostics")
					case errIdentity:
						p.inventory[1].ID = "replaced"
					}
				}
				return p.call(ctx, args...)
			}
			if err := p.client.Check(ctx, a); err != want || len(p.mutations) != 2 {
				t.Fatalf("wanted %v, got %v, mutations=%v", want, err, p.mutations)
			}
		})
	}
}

func TestCheckRequiresCurrentProofWithoutRepair(t *testing.T) {
	for name, change := range map[string]func(*provider, *Target){
		"expired admin authority": func(p *provider, _ *Target) { p.principal = strings.Replace(p.principal, "platform-admin", "user", 1) },
		"wrong inventory marker":  func(p *provider, _ *Target) { p.inventory[0].ID = "different" },
		"missing placement":       func(p *provider, _ *Target) { p.inventory = p.inventory[:1] },
		"missing pin":             func(_ *provider, a *Target) { a.WorkspaceID = "" },
		"replaced workspace":      func(p *provider, _ *Target) { p.inventory[1].ID = "other-id" },
		"wrong generation":        func(p *provider, _ *Target) { p.inventory[1].Labels["epoch"] = "99" },
		"revoked grant":           func(p *provider, _ *Target) { p.members = []member{} },
		"wrong role":              func(p *provider, _ *Target) { p.members[0].Role = "admin" },
		"foreign subject":         func(p *provider, _ *Target) { p.members[0].Subject = "foreign" },
		"extra member":            func(p *provider, _ *Target) { p.members = append(p.members, member{Subject: "unknown", Role: "user"}) },
		"retained workspace": func(p *provider, _ *Target) {
			p.sandboxList = `{"sandboxes":[{"phase":"Stopped"}],"next_page_token":""}`
		},
		"replacement during read": func(p *provider, _ *Target) {
			original := p.client.run
			p.client.run = func(ctx context.Context, args ...string) ([]byte, error) {
				if args[0] == "--workspace" {
					p.inventory[1].ID = "replaced"
				}
				return original(ctx, args...)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := fixture(t)
			a := target
			id, err := p.client.Ensure(t.Context(), a)
			requireOK(t, err)
			a.WorkspaceID = id
			if err = p.client.Check(t.Context(), a); err != nil {
				t.Fatal(err)
			}
			change(p, &a)
			if err = p.client.Check(t.Context(), a); err == nil || len(p.mutations) != 2 {
				t.Fatalf("check incorrectly succeeded or mutated state %v %v", err, p.mutations)
			}
		})
	}
}

func TestNoAdoptionGrantOrRemovalWithAmbiguousLabels(t *testing.T) {
	for _, cause := range []string{"extra label", "duplicate owner"} {
		t.Run(cause, func(t *testing.T) {
			p := fixture(t)
			a := target
			id, err := p.client.Ensure(t.Context(), a)
			requireOK(t, err)
			if cause == "extra label" {
				p.inventory[1].Labels["foreign"] = "other"
			} else {
				original := p.client.run
				p.client.run = func(ctx context.Context, args ...string) ([]byte, error) {
					raw, err := original(ctx, args...)
					if args[0] == "workspace" && args[1] == "list" {
						raw = []byte(strings.Replace(string(raw), `"owner":`, `"owner":"other","owner":`, 1))
					}
					return raw, err
				}
			}
			if _, err := p.client.Ensure(t.Context(), a); err == nil {
				t.Fatal("adopted ambiguous workspace")
			}
			a.WorkspaceID = id
			if p.client.Check(t.Context(), a) == nil || p.client.Remove(t.Context(), a) == nil || len(p.mutations) != 2 {
				t.Fatal("accepted or modified ambiguous workspace", p.mutations)
			}
		})
	}
}

func TestPinBeforeReadiness(t *testing.T) {
	for _, stage := range []string{"sentinel", "inactive", "create"} {
		for _, remove := range []bool{false, true} {
			p := fixture(t)
			a := target
			if stage == "create" {
				p.client.run = func(ctx context.Context, args ...string) ([]byte, error) {
					data, err := p.call(ctx, args...)
					if len(args) > 1 && args[1] == "create" {
						return []byte(strings.Replace(string(data), "Active", "Creating", 1)), err
					}
					return data, err
				}
			} else {
				p.lose = "create"
				if _, err := p.client.Ensure(t.Context(), a); err == nil {
					t.Fatal("expected lost reply")
				}
				if stage == "inactive" {
					p.inventory[1].Status = "Creating"
				} else {
					p.sentinelMembers = ""
				}
			}
			a.ObserveWorkspace = func(id string) { a.WorkspaceID = id }
			attempt := func() error {
				if remove {
					return p.client.Remove(t.Context(), a)
				}
				_, err := p.client.Ensure(t.Context(), a)
				return err
			}
			if stage == "create" && remove {
				continue
			}
			if err := attempt(); err == nil || a.WorkspaceID == "" || a.WorkspaceID != p.inventory[1].ID || len(p.mutations) != 1 {
				t.Fatal(remove, err, a.WorkspaceID, p.mutations)
			}
			p.sentinelMembers = `{"members":[],"next_page_token":""}`
			p.inventory[1].ID, p.inventory[1].Status = "replacement", "Active"
			if !errors.Is(attempt(), errIdentity) || len(p.mutations) != 1 {
				t.Fatal("replacement accepted", remove, p.mutations)
			}
		}
	}
}

func requireOK(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
