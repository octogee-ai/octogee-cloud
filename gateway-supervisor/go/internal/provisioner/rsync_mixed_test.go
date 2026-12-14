package provisioner

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sourcetransferstage"
)

// The same signed controller requests are dispatched to the Go handler or
// the bundled TypeScript peer. Only the broker and OpenClaw are fixtures.
func mixedGateway(t *testing.T, gateway *MigrationHTTPState, key ed25519.PrivateKey, bundled bool, anchors []fleetbroker.AgentAnchor) func(string, map[string]any, int) map[string]any {
	t.Helper()
	id := gateway.GatewayID
	if !bundled {
		call := signedTransferCall(t, key)
		return func(op string, b map[string]any, status int) map[string]any {
			t.Helper()
			out := call(gateway, op, b, status)
			checkReceipt(t, id, op, status, b, out)
			return out
		}
	}
	origin := bundledGateway(t, gateway, anchors)
	client := http.Client{Timeout: 12 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	return func(op string, b map[string]any, status int) map[string]any {
		t.Helper()
		raw, path, signature := signedTransferRequest(t, key, id, op, b)
		req, err := http.NewRequestWithContext(t.Context(), "POST", origin+path, strings.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set(SignatureHeader, signature)
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != status {
			t.Fatalf("%s %s: got %d want %d: %s %v", id, op, resp.StatusCode, status, body, err)
		}
		var out map[string]any
		if err = json.Unmarshal(body, &out); err != nil {
			t.Fatal(err)
		}
		checkReceipt(t, id, op, status, b, out)
		return out
	}
}

func checkReceipt(t *testing.T, id, op string, status int, b, out map[string]any) {
	t.Helper()
	if status == 200 && (out["migrationId"] != b["migrationId"] || out["slug"] != b["slug"] || out["imported"] != (op != "abort-rsync-import")) {
		t.Fatalf("%s returned an incorrect receipt for %s", id, op)
	}
}

func bundledGateway(t *testing.T, gateway *MigrationHTTPState, anchors []fleetbroker.AgentAnchor) string {
	t.Helper()
	root, id := gateway.OpenClawDir, gateway.GatewayID
	data, err := json.Marshal(anchors)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, "node", os.Getenv("OCTOGEE_RSYNC_TS_PEER"), "gateway", id, root)
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "TMPDIR=" + t.TempDir(),
		"OPENCLAW_DIR=" + root, "OPENCLAW_STATE_DIR=" + root,
		"OPENCLAW_CONFIG_PATH=" + filepath.Join(root, "openclaw.json"),
		"POD_UID=pod-" + id, "GATEWAY_CLASS=shared", "GATEWAY_ID=" + id,
		"FIXTURE_PUBLIC_KEY=" + gateway.PublicKey, "FIXTURE_ANCHORS=" + string(data),
	}
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = in.Close()
		if err := cmd.Wait(); err != nil {
			t.Error("bundled handler", err)
		}
	})
	scanner := bufio.NewScanner(stdout)
	var port int
	for scanner.Scan() {
		if _, err := fmt.Sscanf(scanner.Text(), "READY %d", &port); err == nil {
			break
		}
	}
	if port < 1 {
		t.Fatal("bundled handler not ready", scanner.Err())
	}
	go func() { _, _ = io.Copy(io.Discard, stdout) }()

	return "http://127.0.0.1:" + strconv.Itoa(port)
}

func exerciseMixedHandoff(t *testing.T, source, target *MigrationHTTPState, key ed25519.PrivateKey, plan sourcetransferstage.PostgresHandoff, bundledSource bool, rejectNextReport *atomic.Bool, reports *atomic.Int32) {
	t.Helper()
	src, dst := source.OpenClawDir, target.OpenClawDir
	defer func() {
		if target.receiving != nil {
			target.receiving.close()
		}
	}()
	sender := mixedGateway(t, source, key, bundledSource, plan.Anchors)
	receiver := mixedGateway(t, target, key, !bundledSource, plan.Anchors)
	mounted := func() bool {
		if bundledSource {
			return HasMountedMarker(filepath.Join(dst, "customers"), "alice")
		}
		_, err := os.Stat(filepath.Join(dst, "published"))
		return err == nil
	}
	expect := func(rel, want string) {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(dst, rel))
		if err != nil || string(data) != want {
			t.Fatalf("%s got %q want %q: %v", rel, data, want, err)
		}
	}
	before := reports.Load()
	const prepare, push, finish = "prepare-rsync-import", "push-rsync-state", "finish-rsync-import"
	phase := func(mode, op string, attempt int) map[string]any {
		b := map[string]any{"migrationId": "mig-test", "slug": "alice", "rpcPhase": op, "mode": mode}
		if op != push {
			b["transferAttemptId"] = fmt.Sprintf("transfer-%d", attempt)
		}
		if op == prepare || op == push {
			b["transferUser"] = "migration"
			b["transferKey"] = strings.Repeat(strconv.Itoa(attempt), 64)
		}
		if op == prepare {
			b["transferAttempt"] = attempt
			b["sourcePodIp"] = "127.0.0.1"
		}
		return b
	}
	for _, step := range []struct {
		mode    string
		attempt int
	}{{"keys", 1}, {"pre", 1}, {"final", 1}, {"final", 2}} {
		mode, attempt := step.mode, step.attempt
		prepared := receiver(prepare, phase(mode, prepare, attempt), 200)
		if attempt == 2 {
			receiver(finish, phase("final", finish, 1), 409)
		}
		send := phase(mode, push, attempt)
		send["targetHost"], send["targetPort"], send["targetCertificatePem"] = prepared["host"], prepared["port"], prepared["certificatePem"]
		send["includeActivationManifest"] = mode == "final"
		sender(push, send, 200)
		if mounted() {
			t.Fatal("early publication")
		}
		if mode == "final" && attempt == 1 {
			if bundledSource {
				rejectNextReport.Store(true)
				receiver(finish, phase(mode, finish, attempt), 409)
				if rejectNextReport.Load() || target.RPC.(*deliveryRPC).patches != 0 {
					t.Fatal("failure did not roll back before runtime publication")
				}
			} else {
				const abort = "abort-rsync-import"
				receiver(abort, phase(mode, abort, attempt), 200)
			}
			expect("customers/alice/work.txt", "draft")
			if mounted() {
				t.Fatal("failed transfer published")
			}
			continue
		}
		if mode == "final" {
			// Once the final stream is complete the receiver must have everything
			// it needs even if the source home goes offline.
			offline := filepath.Join(t.TempDir(), "offline")
			if err := os.Rename(src, offline); err != nil {
				t.Fatal(err)
			}
			src = offline
		}
		receiver(finish, phase(mode, finish, attempt), 200)
		if mode != "final" && (mounted() || dirExists(filepath.Join(dst, "agents"))) {
			t.Fatal("partial import published")
		}
		if mode == "pre" {
			expect("customers/alice/work.txt", "draft")
			if err := os.WriteFile(filepath.Join(src, "customers/alice/work.txt"), []byte("final"), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	if !mounted() {
		t.Fatal("missing activation")
	}
	expect("customers/alice/work.txt", "final")
	expect("customers/alice/IDENTITY.md", "original")
	expect("customers/bob/proof", "keep")
	expect("customer-keys/alice/fixture", "fixture")
	a := plan.Anchors[0]
	installed, err := plan.Ops.ReadPostgresAgentAnchor(t.Context(), runtimerestore.AgentStorePath(dst, a.AgentID))
	if err != nil || installed == nil || installed.StoreID != a.StoreID || installed.Schema != a.Schema {
		t.Fatal("anchor changed", installed, err)
	}
	if bundledSource {
		if d, err := os.ReadFile(filepath.Join(src, "detached")); string(d) != "alice\nalice\n" || err != nil || reports.Load() != before+2 {
			t.Fatal("unconfirmed handoff", err)
		}
	} else if source.RPC.(*deliveryRPC).detached != 2 {
		t.Fatal("source did not detach once per attempt")
	}
	// The native handler checks session existence first. The bundled
	// handler checks attempt ownership first. Both reject a replay.
	replay := phase("final", finish, 2)
	if bundledSource {
		receiver(finish, replay, 404)
	} else {
		receiver(finish, replay, 409)
	}
}
