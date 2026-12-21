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
	"strings"
	"testing"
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

func TestShouldPurgeOpenShellWorkspaceOnMove(t *testing.T) {
	cases := []struct {
		src, dst string
		want     bool
	}{
		{"", "https://w1.example:8080", false},
		{"https://w1.example:8080", "https://w1.example:8080", false},
		{" https://w1.example:8080 ", "https://w1.example:8080", false},
		{"https://w1.example:8080", "https://w2.example:8080", true},
		{"https://w1.example:8080", "", true},
	}
	for _, tc := range cases {
		if got := ShouldPurgeOpenShellWorkspaceOnMove(tc.src, tc.dst); got != tc.want {
			t.Errorf("ShouldPurgeOpenShellWorkspaceOnMove(%q, %q) = %v, want %v", tc.src, tc.dst, got, tc.want)
		}
	}
}

func TestCliOpenShellWorkspaceCleaner(t *testing.T) {
	ws, err := ExpectedSharedOpenShellWorkspace("octogee-alice-coach")
	if err != nil {
		t.Fatal(err)
	}

	t.Run("rejects invalid workspace and endpoints", func(t *testing.T) {
		c := &CliOpenShellWorkspaceCleaner{
			GatewayEndpoint: "https://worker.example:8080",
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

	t.Run("drains sandboxes before deleting workspace", func(t *testing.T) {
		var calls []string
		c := &CliOpenShellWorkspaceCleaner{
			Gateway:         "openshell",
			GatewayEndpoint: "https://worker.example:8080",
			Run: func(ctx context.Context, bin string, args, env []string) ([]byte, []byte, error) {
				calls = append(calls, bin+" "+strings.Join(args, " "))
				joined := strings.Join(args, " ")
				if strings.Contains(joined, "sandbox list") {
					return []byte(`[{"name":"sbx-1"},{"id":"sbx-2"}]`), nil, nil
				}
				return nil, nil, nil
			},
		}
		if err := c.PurgeWorkspace(context.Background(), ws); err != nil {
			t.Fatalf("PurgeWorkspace: %v", err)
		}
		wantCalls := []string{
			"openshell --gateway openshell --gateway-endpoint https://worker.example:8080 --workspace " + ws + " sandbox list --output json",
			"openshell --gateway openshell --gateway-endpoint https://worker.example:8080 --workspace " + ws + " sandbox delete sbx-1",
			"openshell --gateway openshell --gateway-endpoint https://worker.example:8080 --workspace " + ws + " sandbox delete sbx-2",
			"openshell --gateway openshell --gateway-endpoint https://worker.example:8080 workspace delete " + ws,
		}
		if !reflect.DeepEqual(calls, wantCalls) {
			t.Fatalf("calls = %v\nwant  = %v", calls, wantCalls)
		}
	})

	t.Run("treats explicit not found as idempotent success and fails closed on auth/network errors", func(t *testing.T) {
		notFound := &CliOpenShellWorkspaceCleaner{
			GatewayEndpoint: "https://worker.example:8080",
			Run: func(ctx context.Context, bin string, args, env []string) ([]byte, []byte, error) {
				return nil, []byte("workspace not found"), errors.New("exit status 1")
			},
		}
		if err := notFound.PurgeWorkspace(context.Background(), ws); err != nil {
			t.Fatalf("expected idempotent nil on not found, got %v", err)
		}
		absent, err := notFound.VerifyWorkspaceAbsent(context.Background(), ws)
		if err != nil || !absent {
			t.Fatalf("VerifyWorkspaceAbsent(not found) = (%v, %v), want (true, nil)", absent, err)
		}

		authFail := &CliOpenShellWorkspaceCleaner{
			GatewayEndpoint: "https://worker.example:8080",
			Run: func(ctx context.Context, bin string, args, env []string) ([]byte, []byte, error) {
				return nil, []byte("unauthorized: not found"), errors.New("exit status 1")
			},
		}
		if err := authFail.PurgeWorkspace(context.Background(), ws); err == nil {
			t.Fatal("expected auth failure to fail closed")
		}
		if absent, err := authFail.VerifyWorkspaceAbsent(context.Background(), ws); err == nil || absent {
			t.Fatalf("expected auth failure to fail closed, got (%v, %v)", absent, err)
		}
	})

	t.Run("VerifyWorkspaceAbsent checks exact workspace match", func(t *testing.T) {
		other, _ := ExpectedSharedOpenShellWorkspace("octogee-bob-coach")
		present := true
		c := &CliOpenShellWorkspaceCleaner{
			GatewayEndpoint: "https://worker.example:8080",
			Run: func(ctx context.Context, bin string, args, env []string) ([]byte, []byte, error) {
				if present {
					return []byte(`[{"name":"` + other + `"},{"name":"` + ws + `"}]`), nil, nil
				}
				return []byte(`[{"name":"` + other + `"}]`), nil, nil
			},
		}
		absent, err := c.VerifyWorkspaceAbsent(context.Background(), ws)
		if err != nil || absent {
			t.Fatalf("expected absent=false when present, got (%v, %v)", absent, err)
		}
		present = false
		absent, err = c.VerifyWorkspaceAbsent(context.Background(), ws)
		if err != nil || !absent {
			t.Fatalf("expected absent=true when gone, got (%v, %v)", absent, err)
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
				GatewayEndpoint: "https://worker.example:8080",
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

	t.Run("VerifyWorkspaceAbsent fails closed on non-JSON stdout", func(t *testing.T) {
		other, _ := ExpectedSharedOpenShellWorkspace("octogee-bob-coach")
		badOutputs := []string{
			"Warning: session expired",
			"NAME STATUS\n" + other + " running\n",
			`[{"name":"` + other + `"`,
			`{"workspaces":[]}`,
		}
		for _, out := range badOutputs {
			c := &CliOpenShellWorkspaceCleaner{
				GatewayEndpoint: "https://worker.example:8080",
				Run: func(ctx context.Context, bin string, args, env []string) ([]byte, []byte, error) {
					return []byte(out), nil, nil
				},
			}
			if absent, err := c.VerifyWorkspaceAbsent(context.Background(), ws); err == nil || absent {
				t.Errorf("VerifyWorkspaceAbsent(%q) = (%v, %v), want (false, error)", out, absent, err)
			}
		}
	})

	t.Run("VerifyWorkspaceAbsent accepts empty stdout and JSON null when exit is 0", func(t *testing.T) {
		for _, out := range []string{"", "   \n", "null", "[]"} {
			c := &CliOpenShellWorkspaceCleaner{
				GatewayEndpoint: "https://worker.example:8080",
				Run: func(ctx context.Context, bin string, args, env []string) ([]byte, []byte, error) {
					return []byte(out), nil, nil
				},
			}
			if absent, err := c.VerifyWorkspaceAbsent(context.Background(), ws); err != nil || !absent {
				t.Errorf("VerifyWorkspaceAbsent(%q) = (%v, %v), want (true, nil)", out, absent, err)
			}
		}
	})
}

func TestExecuteUserDeprovisionPurgesOpenShellWorkspaces(t *testing.T) {
	var purged []string
	deps := DeprovisionUserDeps{
		PurgeOpenShellWorkspaces: func(ctx context.Context, agentIDs []string) error {
			purged = append(purged, agentIDs...)
			return nil
		},
	}
	if err := ExecuteUserDeprovision(context.Background(), nil, deps, DeprovisionUserInput{
		UID:  "u1",
		Slug: "alice",
	}); err != nil {
		t.Fatalf("ExecuteUserDeprovision: %v", err)
	}
	if !reflect.DeepEqual(purged, []string{"octogee-alice-coach"}) {
		t.Fatalf("expected derived coach agentID to be purged, got %v", purged)
	}

	purged = nil
	if err := ExecuteUserDeprovision(context.Background(), nil, deps, DeprovisionUserInput{
		UID:      "u1",
		Slug:     "alice",
		AgentIDs: []string{"octogee-alice-coach", "octogee-alice-proj-web-coach"},
	}); err != nil {
		t.Fatalf("ExecuteUserDeprovision explicit agentIDs: %v", err)
	}
	if !reflect.DeepEqual(purged, []string{"octogee-alice-coach", "octogee-alice-proj-web-coach"}) {
		t.Fatalf("unexpected explicit agentIDs purged: %v", purged)
	}
}
