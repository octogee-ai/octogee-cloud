package migration

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestExpectedSharedOpenShellWorkspace(t *testing.T) {
	const agentID = "octogee-alice-coach"
	sum := sha256.Sum256([]byte(agentID))
	want := "ocw-" + hex.EncodeToString(sum[:])[:15]

	got, err := ExpectedSharedOpenShellWorkspace(agentID)
	if err != nil {
		t.Fatalf("ExpectedSharedOpenShellWorkspace: %v", err)
	}
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if err := ValidateOpenShellWorkspaceName(got); err != nil {
		t.Fatalf("expected valid workspace name %q: %v", got, err)
	}

	for _, bad := range []string{"", " ", " octogee-alice", "octogee alice", "octogee\nalice", "octogee\x00alice"} {
		if _, err := ExpectedSharedOpenShellWorkspace(bad); err == nil {
			t.Errorf("expected error for invalid agentID %q", bad)
		}
	}
}

func TestDeriveUserOpenShellAgentIDs(t *testing.T) {
	got := DeriveUserOpenShellAgentIDs("alice", []string{"zeta", "alpha", "zeta", "  "})
	want := []string{
		"octogee-alice-coach",
		"octogee-alice-proj-alpha-coach",
		"octogee-alice-proj-zeta-coach",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if empty := DeriveUserOpenShellAgentIDs("", []string{"proj"}); len(empty) != 0 {
		t.Fatalf("expected empty slice for empty slug, got %v", empty)
	}
}

func TestCliOpenShellWorkspaceCleaner(t *testing.T) {
	ws, err := ExpectedSharedOpenShellWorkspace("octogee-alice-coach")
	if err != nil {
		t.Fatal(err)
	}

	t.Run("rejects invalid workspace and endpoints", func(t *testing.T) {
		c := &CliOpenShellWorkspaceCleaner{
			GatewayEndpoint: "https://worker.example:8080", ClientTLSDir: "/var/run/secrets/openshell-cleanup-tls",
			Run: func(ctx context.Context, bin string, args, env []string) ([]byte, []byte, error) {
				t.Fatal("command should not have executed")
				return nil, nil, nil
			},
		}
		if err := c.PurgeWorkspace(context.Background(), "default"); err == nil {
			t.Fatal("expected invalid workspace rejection")
		}
		for _, badEp := range []string{
			"",
			"http://worker.example:8080",
			"https://worker.example",
			"https://user:pass@worker.example:8080",
			"https://worker.example:8080/path",
			"https://worker.example:8080?x=1",
			"https://worker.example:8080#frag",
			"https://worker.example:8080\n",
		} {
			bad := &CliOpenShellWorkspaceCleaner{GatewayEndpoint: badEp, Run: c.Run}
			if err := bad.PurgeWorkspace(context.Background(), ws); err == nil {
				t.Errorf("expected endpoint %q to be rejected", badEp)
			}
		}
	})

	t.Run("fails closed when openshell CLI binary is missing", func(t *testing.T) {
		execErrs := []error{
			&exec.Error{Name: "openshell", Err: exec.ErrNotFound},
			fmt.Errorf("spawn failed: %w", exec.ErrNotFound),
			&os.PathError{Op: "fork/exec", Path: "/usr/local/bin/openshell", Err: os.ErrNotExist},
			errors.New(`exec: "openshell": executable file not found in $PATH`),
		}
		for _, runErr := range execErrs {
			c := &CliOpenShellWorkspaceCleaner{
				GatewayEndpoint: "https://worker.example:8080", ClientTLSDir: "/var/run/secrets/openshell-cleanup-tls",
				Run: func(ctx context.Context, bin string, args, env []string) ([]byte, []byte, error) {
					return nil, nil, runErr
				},
			}
			if err := c.PurgeWorkspace(context.Background(), ws); err == nil {
				t.Errorf("PurgeWorkspace should fail closed for %v", runErr)
			}
			if absent, err := c.VerifyWorkspaceAbsent(context.Background(), ws); err == nil || absent {
				t.Errorf("VerifyWorkspaceAbsent should fail closed for %v, got (%v, %v)", runErr, absent, err)
			}
		}
	})

}

// Use the wrapped JSON and command forms returned by the 0.1.12 worker CLI.
const (
	fixtureWorkspace  = "ocw-4fcdf8041ee18da"
	fixtureWorkspaces = `{"workspaces":[{"name":"default"},{"name":"` + fixtureWorkspace + `","id":"455fdb5e-08a5-4b5e-9bd3-9b69af6d99e4","labels":{"owner":"` + fixtureWorkspace + `","gateway":"shared-os6593"}}],"next_page_token":""}`
	fixtureMembers    = `{"members":[{"subject":"shared-os6593","role":"user"}]}`
	fixtureSandboxes  = `{"sandboxes":[{"name":"oc-25kkfhek1cah1eyt","workspace":"` + fixtureWorkspace + `","id":"01d3a20f-439d-4438-a52f-da58fcead349","phase":"Ready"}]}`
	sandboxPrefix     = "--workspace " + fixtureWorkspace + " sandbox "
	revoke            = "workspace member remove --workspace " + fixtureWorkspace + " --subject shared-os6593"
	stop              = sandboxPrefix + "stop oc-25kkfhek1cah1eyt"
	deleteSandbox     = sandboxPrefix + "delete oc-25kkfhek1cah1eyt"
	deleteWorkspace   = "workspace delete " + fixtureWorkspace
)

type cleanupCLI struct {
	workspaces, members, sandboxes string
	mutations                      []string
	onMutation                     func(string) error
	listErr                        error
}

func (f *cleanupCLI) cleaner(t *testing.T) *CliOpenShellWorkspaceCleaner {
	return &CliOpenShellWorkspaceCleaner{Gateway: "openshell", GatewayID: "shared-os6593", GatewayEndpoint: "https://worker.example:17670", ClientTLSDir: "/var/run/secrets/openshell-cleanup-tls", Run: func(ctx context.Context, bin string, args, env []string) ([]byte, []byte, error) {
		const base = "--gateway openshell --gateway-endpoint https://worker.example:17670 "
		cmd, ok := strings.CutPrefix(strings.Join(args, " "), base)
		if !ok || bin != "openshell" || !slices.Contains(env, "XDG_CONFIG_HOME=/var/run/secrets/openshell-cleanup-tls") {
			t.Fatalf("unexpected CLI invocation %q %q %q", bin, args, env)
		}
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		switch cmd {
		case "workspace list -o json":
			return []byte(f.workspaces), []byte("workspace " + fixtureWorkspace + " not found"), f.listErr
		case "workspace member list --workspace " + fixtureWorkspace + " -o json":
			return []byte(f.members), nil, nil
		case sandboxPrefix + "list -o json":
			return []byte(f.sandboxes), nil, nil
		default:
			f.mutations = append(f.mutations, cmd)
			if f.onMutation == nil {
				t.Fatalf("unexpected mutation %s", cmd)
			}
			return nil, nil, f.onMutation(cmd)
		}
	}}
}

func TestOpenShellPurgeWithRetry(t *testing.T) {
	f := cleanupCLI{workspaces: fixtureWorkspaces, members: fixtureMembers, sandboxes: fixtureSandboxes}
	c := f.cleaner(t)
	lostReply := errors.New("connection closed after stopping")
	f.onMutation = func(cmd string) error {
		switch cmd {
		case revoke:
			f.members = `{"members":[]}`
		case stop:
			f.sandboxes = strings.Replace(f.sandboxes, "Ready", "Stopped", 1)
			return lostReply
		case deleteSandbox:
			f.sandboxes = `{"sandboxes":[]}`
		case deleteWorkspace:
			f.workspaces = `{"workspaces":[{"name":"default"}]}`
		default:
			t.Fatalf("unknown mutation %s", cmd)
		}
		return nil
	}
	if absent, err := c.VerifyWorkspaceAbsent(t.Context(), fixtureWorkspace); err != nil || absent {
		t.Fatalf("expected present, got %v, %v", absent, err)
	}
	if err := c.PurgeWorkspace(t.Context(), fixtureWorkspace); !errors.Is(err, lostReply) {
		t.Fatalf("expected interrupted stop, got %v", err)
	}
	for range 2 {
		if err := c.PurgeWorkspace(t.Context(), fixtureWorkspace); err != nil {
			t.Fatal(err)
		}
		if absent, err := c.VerifyWorkspaceAbsent(t.Context(), fixtureWorkspace); err != nil || !absent {
			t.Fatalf("expected absent, got %v, %v", absent, err)
		}
	}
	if !slices.Equal(f.mutations, []string{revoke, stop, deleteSandbox, deleteWorkspace}) {
		t.Fatalf("unexpected mutations %v", f.mutations)
	}
}

func TestOpenShellPurgeTransitionalAndFailurePhases(t *testing.T) {
	t.Run("waits through startup phases before stopping and deleting", func(t *testing.T) {
		phases := []string{"Pending", "Provisioning", "Creating", "Starting", "Ready"}
		step := 0
		f := cleanupCLI{
			workspaces: fixtureWorkspaces,
			members:    `{"members":[]}`,
			sandboxes:  strings.Replace(fixtureSandboxes, "Ready", phases[0], 1),
		}
		f.onMutation = func(cmd string) error {
			switch cmd {
			case stop:
				f.sandboxes = strings.Replace(f.sandboxes, "Ready", "Stopped", 1)
			case deleteSandbox:
				f.sandboxes = `{"sandboxes":[]}`
			case deleteWorkspace:
				f.workspaces = `{"workspaces":[{"name":"default"}]}`
			default:
				t.Fatalf("unexpected mutation %s", cmd)
			}
			return nil
		}
		c := f.cleaner(t)
		c.sleep = func(context.Context, time.Duration) error { return nil }
		origRun := c.Run
		c.Run = func(ctx context.Context, bin string, args, env []string) ([]byte, []byte, error) {
			out, stderr, err := origRun(ctx, bin, args, env)
			if strings.HasSuffix(strings.Join(args, " "), "sandbox list -o json") && step < len(phases)-1 {
				step++
				f.sandboxes = strings.Replace(fixtureSandboxes, "Ready", phases[step], 1)
			}
			return out, stderr, err
		}
		if err := c.PurgeWorkspace(t.Context(), fixtureWorkspace); err != nil {
			t.Fatalf("expected purge to handle transitional startup phases, got %v", err)
		}
		if !slices.Equal(f.mutations, []string{stop, deleteSandbox, deleteWorkspace}) {
			t.Fatalf("unexpected mutations %v", f.mutations)
		}
	})

	for _, phase := range []string{"Failed", "Error"} {
		t.Run("deletes "+phase+" sandbox directly", func(t *testing.T) {
			f := cleanupCLI{
				workspaces: fixtureWorkspaces,
				members:    `{"members":[]}`,
				sandboxes:  strings.Replace(fixtureSandboxes, "Ready", phase, 1),
			}
			f.onMutation = func(cmd string) error {
				switch cmd {
				case deleteSandbox:
					f.sandboxes = `{"sandboxes":[]}`
				case deleteWorkspace:
					f.workspaces = `{"workspaces":[{"name":"default"}]}`
				default:
					t.Fatalf("unexpected mutation %s", cmd)
				}
				return nil
			}
			if err := f.cleaner(t).PurgeWorkspace(t.Context(), fixtureWorkspace); err != nil {
				t.Fatalf("expected purge to delete %s sandbox, got %v", phase, err)
			}
			if !slices.Equal(f.mutations, []string{deleteSandbox, deleteWorkspace}) {
				t.Fatalf("unexpected mutations %v", f.mutations)
			}
		})
	}
}

func TestOpenShellPurgePollsTerminatingWorkspace(t *testing.T) {
	f := cleanupCLI{
		workspaces: fixtureWorkspaces,
		members:    `{"members":[]}`,
		sandboxes:  `{"sandboxes":[]}`,
	}
	remainingPolls := 0
	f.onMutation = func(cmd string) error {
		if cmd != deleteWorkspace {
			t.Fatalf("unexpected mutation %s", cmd)
		}
		remainingPolls = 2
		return nil
	}
	c := f.cleaner(t)
	var slept []time.Duration
	c.sleep = func(_ context.Context, d time.Duration) error {
		slept = append(slept, d)
		return nil
	}
	origRun := c.Run
	c.Run = func(ctx context.Context, bin string, args, env []string) ([]byte, []byte, error) {
		if strings.HasSuffix(strings.Join(args, " "), "workspace list -o json") && remainingPolls > 0 {
			remainingPolls--
			if remainingPolls == 0 {
				f.workspaces = `{"workspaces":[{"name":"default"}]}`
			}
		}
		return origRun(ctx, bin, args, env)
	}
	if err := c.PurgeWorkspace(t.Context(), fixtureWorkspace); err != nil {
		t.Fatalf("expected purge to wait for terminating workspace, got %v", err)
	}
	if !slices.Equal(f.mutations, []string{deleteWorkspace}) {
		t.Fatalf("expected single workspace delete mutation, got %v", f.mutations)
	}
	if len(slept) != 1 || slept[0] != 100*time.Millisecond {
		t.Fatalf("expected bounded backoff sleep of 100ms, got %v", slept)
	}
}

func TestOpenShellPurgeAllowsRotatedSharedGatewayWhenUnpinned(t *testing.T) {
	f := cleanupCLI{
		workspaces: strings.Replace(fixtureWorkspaces, "shared-os6593", "shared-prev01", 1),
		members:    strings.Replace(fixtureMembers, "shared-os6593", "shared-prev01", 1),
		sandboxes:  `{"sandboxes":[]}`,
	}
	f.onMutation = func(cmd string) error {
		switch cmd {
		case "workspace member remove --workspace " + fixtureWorkspace + " --subject shared-prev01":
			f.members = `{"members":[]}`
		case deleteWorkspace:
			f.workspaces = `{"workspaces":[{"name":"default"}]}`
		default:
			t.Fatalf("unexpected mutation %s", cmd)
		}
		return nil
	}
	c := f.cleaner(t)
	c.GatewayID = ""
	if err := c.PurgeWorkspace(t.Context(), fixtureWorkspace); err != nil {
		t.Fatalf("expected unpinned cleaner to purge previous shared gateway workspace, got %v", err)
	}

	// Owner label mismatch must still fail closed even when GatewayID is empty.
	bad := cleanupCLI{
		workspaces: strings.Replace(fixtureWorkspaces, `"owner":"`+fixtureWorkspace, `"owner":"ocw-000000000000000`, 1),
		members:    fixtureMembers,
		sandboxes:  `{"sandboxes":[]}`,
	}
	badCleaner := bad.cleaner(t)
	badCleaner.GatewayID = ""
	if err := badCleaner.PurgeWorkspace(t.Context(), fixtureWorkspace); err == nil {
		t.Fatal("expected owner mismatch to fail closed when GatewayID is empty")
	}
}

func TestOpenShellIncompleteInventory(t *testing.T) {
	for _, out := range []string{"", "null", "Warning: session expired", "{}", `{"workspaces":null}`, `{"workspaces":[{}]}`, `{"workspaces":[null]}`, `{"workspaces":[{"name":" default "}]}`, `{"workspaces":[],"next_page_token":"page2"}`, `{"workspaces":[],"nextPageToken":"page2"}`, `{"workspaces":[],"next_page_token":true}`, `{"workspaces":[]}`} {
		f := cleanupCLI{workspaces: out}
		if out == `{"workspaces":[]}` {
			f.listErr = errors.New("authorization failure")
		}
		c := f.cleaner(t)
		if absent, err := c.VerifyWorkspaceAbsent(t.Context(), fixtureWorkspace); err == nil || absent {
			t.Errorf("accepted inventory %q as absent", out)
		}
		if err := c.PurgeWorkspace(t.Context(), fixtureWorkspace); err == nil {
			t.Errorf("accepted inventory %q on purge", out)
		}
	}
}

func TestOpenShellPurgeRejectsUnsafeScope(t *testing.T) {
	for name, alter := range map[string]func(*cleanupCLI){
		"wrong owner": func(f *cleanupCLI) { f.workspaces = strings.Replace(f.workspaces, `"owner":"ocw`, `"owner":"other`, 1) },
		"different shared gateway": func(f *cleanupCLI) {
			f.workspaces = strings.Replace(f.workspaces, "shared-os6593", "shared-other", 1)
			f.members = strings.Replace(f.members, "shared-os6593", "shared-other", 1)
		},
		"wrong gateway":     func(f *cleanupCLI) { f.workspaces = strings.Replace(f.workspaces, "shared-os6593", "builder", 1) },
		"foreign member":    func(f *cleanupCLI) { f.members = strings.Replace(f.members, "shared-os6593", "shared-foreign", 1) },
		"privileged member": func(f *cleanupCLI) { f.members = strings.Replace(f.members, "user", "admin", 1) },
		"partial members":   func(f *cleanupCLI) { f.members = `{"members":[],"next_page_token":"more"}` },
		"partial sandboxes": func(f *cleanupCLI) { f.sandboxes = `{"sandboxes":[],"next_page_token":"more"}` },
		"foreign sandbox":   func(f *cleanupCLI) { f.sandboxes = strings.Replace(f.sandboxes, fixtureWorkspace, "default", 1) },
		"invalid sandbox":   func(f *cleanupCLI) { f.sandboxes = strings.Replace(f.sandboxes, "oc-", "--", 1) },
		"unknown phase":     func(f *cleanupCLI) { f.sandboxes = strings.Replace(f.sandboxes, "Ready", "Unknown", 1) },
	} {
		t.Run(name, func(t *testing.T) {
			f := cleanupCLI{workspaces: fixtureWorkspaces, members: fixtureMembers, sandboxes: fixtureSandboxes}
			alter(&f)
			if err := f.cleaner(t).PurgeWorkspace(t.Context(), fixtureWorkspace); err == nil {
				t.Fatal("unsafe inventory was accepted")
			}
		})
	}
}

func TestOpenShellPurgeRequiresPostconditions(t *testing.T) {
	for _, scenario := range []string{"member remains", "workspace replaced", "sandbox replaced", "workspace remains", "sandbox remains", "stop pending"} {
		t.Run(scenario, func(t *testing.T) {
			f := cleanupCLI{workspaces: fixtureWorkspaces, members: fixtureMembers, sandboxes: fixtureSandboxes}
			want := revoke
			switch scenario {
			case "workspace remains":
				f.members = `{"members":[]}`
				f.sandboxes = `{"sandboxes":[]}`
				want = deleteWorkspace
			case "sandbox remains":
				f.members = `{"members":[]}`
				f.sandboxes = strings.Replace(f.sandboxes, "Ready", "Stopped", 1)
				want = deleteSandbox
			case "stop pending":
				f.members = `{"members":[]}`
				want = stop
			}
			f.onMutation = func(cmd string) error {
				if len(f.mutations) != 1 || cmd != want {
					t.Fatalf("unexpected mutation %s", cmd)
				}
				switch scenario {
				case "workspace replaced":
					f.members = `{"members":[]}`
					f.workspaces = strings.Replace(f.workspaces, "455fdb5e", "12345678", 1)
				case "sandbox replaced":
					f.members = `{"members":[]}`
					f.sandboxes = strings.Replace(f.sandboxes, "01d3a20f", "12345678", 1)
				}
				return nil
			}
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
				defer cancel()
				if err := f.cleaner(t).PurgeWorkspace(ctx, fixtureWorkspace); err == nil || len(f.mutations) != 1 {
					t.Fatalf("unexpected purge result %v, %v", err, f.mutations)
				}
			})
		})
	}
}
