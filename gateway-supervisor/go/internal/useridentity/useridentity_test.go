package useridentity

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfiglease"
)

type pipeListener struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newPipeListener() *pipeListener {
	return &pipeListener{conns: make(chan net.Conn, 8), closed: make(chan struct{})}
}
func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}
func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}
func (l *pipeListener) Addr() net.Addr { return &net.UnixAddr{Name: "pipe", Net: "pipe"} }
func (l *pipeListener) DialContext(_ context.Context, _, _ string) (net.Conn, error) {
	c, s := net.Pipe()
	select {
	case l.conns <- s:
		return c, nil
	case <-l.closed:
		_ = c.Close()
		_ = s.Close()
		return nil, net.ErrClosed
	}
}

func TestCheckCheckpointIdentity(t *testing.T) {
	claim := &HobbyPodClaim{
		Version:         1,
		SlotID:          "gw-alice",
		GatewayID:       "gw-alice",
		SnapshotName:    "slot",
		PodUID:          "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa",
		UID:             "uid-alice",
		Slug:            "alice",
		AssignmentEpoch: 0,
	}
	id := &identity.UserIdentity{
		GatewayID:   "gw-alice",
		State:       "claimed",
		OwnerUID:    "uid-alice",
		BuilderSlug: "alice",
	}
	row := fleetbroker.AssignmentRosterEntry{UID: "uid-alice", State: "serving", Epoch: 0}

	if !CheckCheckpointIdentity(claim, id, []fleetbroker.AssignmentRosterEntry{row}) {
		t.Fatal("expected match")
	}
	if CheckCheckpointIdentity(claim, id, []fleetbroker.AssignmentRosterEntry{{UID: "uid-alice", State: "serving", Epoch: 1}}) {
		t.Fatal("expected epoch mismatch")
	}
	if CheckCheckpointIdentity(claim, id, []fleetbroker.AssignmentRosterEntry{{UID: "uid-alice", State: "quiescing", Epoch: 0}}) {
		t.Fatal("expected state mismatch")
	}
	if CheckCheckpointIdentity(claim, &identity.UserIdentity{GatewayID: "gw-alice", State: "claimed", OwnerUID: "other", BuilderSlug: "alice"}, []fleetbroker.AssignmentRosterEntry{row}) {
		t.Fatal("expected owner mismatch")
	}
	if CheckCheckpointIdentity(claim, id, []fleetbroker.AssignmentRosterEntry{row, {UID: "other", State: "serving", Epoch: 0}}) {
		t.Fatal("expected multi-entry roster rejection")
	}
}

func TestResolveUserIdentityBootExitCodes(t *testing.T) {
	dir := t.TempDir()
	claimed := &identity.UserIdentity{
		GatewayID:   "gw-alice",
		State:       "claimed",
		OwnerUID:    "uid-alice",
		BuilderSlug: "alice",
	}

	res, err := ResolveUserIdentityBoot(context.Background(), BootInput{
		LookupEnv: func(k string) string { return "" },
	})
	if err != nil || res.ExitCode != FatalExit {
		t.Fatalf("missing gatewayId: res=%+v err=%v", res, err)
	}

	res, err = ResolveUserIdentityBoot(context.Background(), BootInput{
		LookupEnv: func(k string) string {
			if k == "GATEWAY_ID" {
				return "gw-alice"
			}
			if k == "OPENCLAW_DIR" {
				return dir
			}
			return ""
		},
		FetchIdentity: func(context.Context) (*identity.UserIdentity, error) {
			return &identity.UserIdentity{GatewayID: "gw-alice", State: "unavailable", Reason: "retired"}, nil
		},
	})
	if err != nil || res.ExitCode != FatalExit {
		t.Fatalf("unavailable: res=%+v err=%v", res, err)
	}

	res, err = ResolveUserIdentityBoot(context.Background(), BootInput{
		LookupEnv: func(k string) string {
			if k == "GATEWAY_ID" {
				return "gw-alice"
			}
			return ""
		},
		FetchIdentity: func(context.Context) (*identity.UserIdentity, error) {
			return nil, errors.New("503 unavailable")
		},
	})
	if err != nil || res.ExitCode != 1 {
		t.Fatalf("transient broker error: res=%+v err=%v", res, err)
	}

	res, err = ResolveUserIdentityBoot(context.Background(), BootInput{
		LookupEnv: func(k string) string {
			if k == "GATEWAY_ID" {
				return "gw-alice"
			}
			return ""
		},
		FetchIdentity: func(context.Context) (*identity.UserIdentity, error) {
			return nil, &fleetbroker.HTTPError{
				Message:      "forbidden",
				Status:       403,
				DenialReason: fleetbroker.GatewayBindingMismatchReason,
			}
		},
	})
	if err != nil || res.ExitCode != ReboundExit {
		t.Fatalf("binding mismatch: res=%+v err=%v", res, err)
	}

	var stdout, stderr bytes.Buffer
	code, err := RunEntrypoint(context.Background(), BootInput{
		LookupEnv: func(k string) string {
			if k == "GATEWAY_ID" {
				return "gw-alice"
			}
			if k == "OPENCLAW_DIR" {
				return dir
			}
			return ""
		},
		FetchIdentity: func(context.Context) (*identity.UserIdentity, error) {
			held := *claimed
			held.BootMode = "durable-rebuild-held"
			return &held, nil
		},
		Now: func() int64 { return 1700000000000 },
		Log: func(s string) { stderr.WriteString(s + "\n") },
	}, &stdout)
	if err != nil || code != 0 || stdout.String() != "alice\ndurable-rebuild-held\n" {
		t.Fatalf("durable-rebuild-held: code=%d err=%v out=%q", code, err, stdout.String())
	}

	res, err = ResolveUserIdentityBoot(context.Background(), BootInput{
		LookupEnv: func(k string) string {
			if k == "GATEWAY_ID" {
				return "gw-alice"
			}
			if k == "OPENCLAW_DIR" {
				return dir
			}
			return ""
		},
		FetchIdentity: func(context.Context) (*identity.UserIdentity, error) {
			return &identity.UserIdentity{
				GatewayID:   "gw-alice",
				State:       "claimed",
				OwnerUID:    "uid-mallory",
				BuilderSlug: "mallory",
			}, nil
		},
		Log: func(s string) { stderr.WriteString(s + "\n") },
	})
	if err != nil || res.ExitCode != FatalExit || !strings.Contains(stderr.String(), "refusing to rebind") {
		t.Fatalf("rebind rejection: res=%+v err=%v stderr=%s", res, err, stderr.String())
	}
}

func TestExecuteEndToEndOverNetPipe(t *testing.T) {
	for _, bootMode := range []string{"normal", "prelaunch", "activating"} {
		t.Run(bootMode, func(t *testing.T) {
			dir := t.TempDir()
			credPath := filepath.Join(dir, "cred")
			if err := os.WriteFile(credPath, []byte("cred-tok\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			pl := newPipeListener()
			var seenBody map[string]any
			srv := &http.Server{
				Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_ = json.NewDecoder(r.Body).Decode(&seenBody)
					resp := map[string]any{
						"gatewayId":   "gw-alice",
						"state":       "claimed",
						"ownerUid":    "uid-alice",
						"builderSlug": "alice",
						"leaseId":     "lease-1",
						"generation":  2,
						"bootMode":    bootMode,
					}
					if bootMode == "activating" {
						resp["activationMigrationId"] = "mig-1"
					}
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{"identity": resp})
				}),
			}
			go func() { _ = srv.Serve(pl) }()
			defer func() {
				_ = srv.Close()
				_ = pl.Close()
			}()

			env := map[string]string{
				"OPENCLAW_DIR":                          dir,
				"GATEWAY_ID":                            "gw-alice",
				"GATEWAY_CLASS":                         "isolated",
				"GATEWAY_RUNTIME_KIND":                  "cluster",
				"FLEET_BROKER_URL":                      "http://pipe",
				"OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH": credPath,
			}
			lookup := func(k string) string { return env[k] }
			var stdout, stderr bytes.Buffer
			code := Execute(context.Background(), Dependencies{
				LookupEnv: lookup,
				NewBroker: func(gatewayID string) Broker {
					return fleetbroker.NewClient(gatewayID, "", fleetbroker.ClientOptions{
						LookupEnv:  lookup,
						HTTPClient: &http.Client{Transport: &http.Transport{DialContext: pl.DialContext}},
					})
				},
				Stdout: &stdout,
				Stderr: &stderr,
			})
			if code != 0 || stdout.String() != "alice\n" {
				t.Fatalf("Execute code=%d out=%q err=%s", code, stdout.String(), stderr.String())
			}
			if seenBody["nativeBoot"] != true {
				t.Fatalf("expected nativeBoot=true, got %+v", seenBody)
			}
			rtProj, err := sysconfiglease.IsSystemConfigRuntimeProjection(dir, "alice")
			if err != nil {
				t.Fatal(err)
			}
			if rtProj != (bootMode != "normal") {
				t.Fatalf("runtimeProjection=%v for %s", rtProj, bootMode)
			}
		})
	}
}

func TestExecuteCheckpointValidation(t *testing.T) {
	dir := t.TempDir()
	claimFile := filepath.Join(dir, "claim.json")
	if err := os.WriteFile(claimFile, []byte(`{"version":1,"slotId":"gw-alice","gatewayId":"gw-alice","snapshotName":"snap-1","podUid":"aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa","uid":"uid-alice","slug":"alice","assignmentEpoch":0}`), 0o600); err != nil {
		t.Fatal(err)
	}

	env := map[string]string{
		"GATEWAY_ID":                 "gw-alice",
		"OCTOGEE_CHECKPOINT_SLOT_ID": "gw-alice",
		"POD_UID":                    "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb",
	}
	var stdout, stderr bytes.Buffer
	code := Execute(context.Background(), Dependencies{
		LookupEnv:           func(k string) string { return env[k] },
		CheckpointClaimPath: claimFile,
		Stdout:              &stdout,
		Stderr:              &stderr,
	})
	if code != FatalExit || !strings.Contains(stderr.String(), "Expected the restored pod's exact gateway checkpoint claim") {
		t.Fatalf("expected fatal exit on podUid mismatch: code=%d stderr=%s", code, stderr.String())
	}

	stderr.Reset()
	code = Execute(context.Background(), Dependencies{
		LookupEnv:           func(k string) string { return env[k] },
		CheckpointClaimPath: filepath.Join(dir, "missing.json"),
		Stdout:              &stdout,
		Stderr:              &stderr,
	})
	if code != FatalExit {
		t.Fatalf("expected fatal exit on missing checkpoint claim: code=%d", code)
	}
}
