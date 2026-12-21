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

	t.Run("treats explicit target not found as idempotent on purge and fails closed on list/gateway/auth errors", func(t *testing.T) {
		notFound := &CliOpenShellWorkspaceCleaner{
			GatewayEndpoint: "https://worker.example:8080",
			Run: func(ctx context.Context, bin string, args, env []string) ([]byte, []byte, error) {
				return nil, []byte("workspace " + ws + " not found"), errors.New("exit status 1")
			},
		}
		if err := notFound.PurgeWorkspace(context.Background(), ws); err != nil {
			t.Fatalf("expected idempotent nil on target-specific not found, got %v", err)
		}
		// workspace list MUST never treat CLI errors as absent.
		if absent, err := notFound.VerifyWorkspaceAbsent(context.Background(), ws); err == nil || absent {
			t.Fatalf("VerifyWorkspaceAbsent(error) = (%v, %v), want (false, error)", absent, err)
		}

		for _, msg := range []string{
			"unauthorized: " + ws + " not found",
			`gateway "openshell" not found`,
			"not found",
			"unknown command workspace for " + ws + " not found",
			"certificate error: " + ws + " not found",
		} {
			fail := &CliOpenShellWorkspaceCleaner{
				GatewayEndpoint: "https://worker.example:8080",
				Run: func(ctx context.Context, bin string, args, env []string) ([]byte, []byte, error) {
					return nil, []byte(msg), errors.New("exit status 1")
				},
			}
			if err := fail.PurgeWorkspace(context.Background(), ws); err == nil {
				t.Errorf("expected PurgeWorkspace to fail closed for %q", msg)
			}
			if absent, err := fail.VerifyWorkspaceAbsent(context.Background(), ws); err == nil || absent {
				t.Errorf("expected VerifyWorkspaceAbsent to fail closed for %q, got (%v, %v)", msg, absent, err)
			}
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

	t.Run("VerifyWorkspaceAbsent rejects empty stdout or null and requires valid JSON array", func(t *testing.T) {
		for _, out := range []string{"", "   \n", "null"} {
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
		c := &CliOpenShellWorkspaceCleaner{
			GatewayEndpoint: "https://worker.example:8080",
			Run: func(ctx context.Context, bin string, args, env []string) ([]byte, []byte, error) {
				return []byte("[]"), nil, nil
			},
		}
		if absent, err := c.VerifyWorkspaceAbsent(context.Background(), ws); err != nil || !absent {
			t.Errorf("VerifyWorkspaceAbsent(\"[]\") = (%v, %v), want (true, nil)", absent, err)
		}
	})
}
