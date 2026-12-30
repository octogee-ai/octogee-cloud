package byosubsyncback

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sqlitecli"
)

type fakeStoreReader struct {
	mu           sync.Mutex
	sharedUsable bool
	stores       map[string]string
	states       map[string]string
}

func (f *fakeStoreReader) SharedAuthStoreUsable(_ context.Context, _ string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sharedUsable, nil
}

func (f *fakeStoreReader) ReadAuthProfileStore(_ context.Context, agentDir string) (*string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, ok := f.stores[agentDir]
	if !ok {
		return nil, nil
	}
	return &v, nil
}

func (f *fakeStoreReader) ReadAuthProfileState(_ context.Context, agentDir string) (*string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, ok := f.states[agentDir]
	if !ok {
		return nil, nil
	}
	return &v, nil
}

func makeJWT(t *testing.T, claims map[string]any) string {
	t.Helper()
	raw, _ := json.Marshal(claims)
	return "e30." + base64.RawURLEncoding.EncodeToString(raw) + ".sig"
}

func makeCodexStoreJSON(t *testing.T, refresh string, iat int64) string {
	t.Helper()
	obj := map[string]any{
		"version": 1,
		"profiles": map[string]any{
			OpenAICodexDefaultProfileID: map[string]any{
				"type":     "oauth",
				"provider": "openai",
				"access":   makeJWT(t, map[string]any{"iat": iat, "exp": iat + 864000}),
				"refresh":  refresh,
				"expires":  (iat + 864000) * 1000,
			},
		},
	}
	raw, _ := json.Marshal(obj)
	return string(raw)
}

func TestByosubSharedGatewaySkipsAndIsolatedPushesRotations(t *testing.T) {
	home := t.TempDir()
	openclawDir := filepath.Join(home, ".openclaw")
	if err := os.MkdirAll(openclawDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := map[string]any{
		"agents": map[string]any{
			"entries": map[string]any{
				"octogee-alice-coach":             map[string]any{},
				"octogee-alice-proj-garden-coach": map[string]any{},
				"../../not-an-agent":              map[string]any{},
			},
		},
	}
	cfgBytes, _ := json.Marshal(cfg)
	if err := os.WriteFile(filepath.Join(openclawDir, "openclaw.json"), cfgBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	sharedTargets, err := LoadTargets(context.Background(), RunnerOptions{
		LookupEnv: func(k string) string {
			switch k {
			case "HOME":
				return home
			case "GATEWAY_CLASS":
				return "shared"
			default:
				return ""
			}
		},
	})
	if err != nil || len(sharedTargets) != 0 {
		t.Fatalf("expected 0 targets on shared gateway, got len=%d err=%v", len(sharedTargets), err)
	}

	sharedDir := filepath.Join(openclawDir, "agents", "main", "agent")
	store := &fakeStoreReader{
		sharedUsable: true,
		stores: map[string]string{
			sharedDir: makeCodexStoreJSON(t, "r1", 1789736218),
		},
		states: map[string]string{},
	}

	var pushes [][3]string
	opts := RunnerOptions{
		LookupEnv: func(k string) string {
			switch k {
			case "HOME":
				return home
			case "GATEWAY_CLASS":
				return "isolated"
			case "GATEWAY_ID":
				return "alice-gw-1"
			default:
				return ""
			}
		},
		Store: store,
		PushFn: func(_ context.Context, agentID, provider, payload string) (fleetbroker.ByosubPushResult, error) {
			pushes = append(pushes, [3]string{agentID, provider, payload})
			return fleetbroker.ByosubPushResult{Changed: true, Destroyed: 1}, nil
		},
	}

	res1, err := SweepOnce(context.Background(), map[string]AuthFingerprint{}, opts)
	if err != nil {
		t.Fatal(err)
	}
	if res1.Pushed != 1 || len(pushes) != 1 || pushes[0][0] != "octogee-alice-coach" || pushes[0][1] != "openai" {
		t.Fatalf("unexpected first sweep: res=%+v pushes=%v", res1, pushes)
	}
	if !strings.Contains(pushes[0][2], `"refresh_token":"r1"`) || !strings.Contains(pushes[0][2], `"2026-09-18T12:56:58.000Z"`) {
		t.Fatalf("unexpected codex auth json: %s", pushes[0][2])
	}

	pushes = nil
	res2, err := SweepOnce(context.Background(), res1.Prev, opts)
	if err != nil || res2.Pushed != 0 || len(pushes) != 0 {
		t.Fatalf("expected no push when unchanged: res=%+v err=%v", res2, err)
	}

	store.mu.Lock()
	store.stores[sharedDir] = makeCodexStoreJSON(t, "r2", 1789740000)
	store.mu.Unlock()
	res3, err := SweepOnce(context.Background(), res2.Prev, opts)
	if err != nil || res3.Pushed != 1 || len(pushes) != 1 || !strings.Contains(pushes[0][2], `"refresh_token":"r2"`) {
		t.Fatalf("expected second push after rotation: res=%+v err=%v pushes=%v", res3, err, pushes)
	}
}

func TestGooglePlanAndAuthHealthAndRunLoop(t *testing.T) {
	home := t.TempDir()
	openclawDir := filepath.Join(home, ".openclaw")
	if err := os.MkdirAll(openclawDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgBytes := []byte(`{"agents":{"list":[{"id":"octogee-alice-coach"}]}}`)
	if err := os.WriteFile(filepath.Join(openclawDir, "openclaw.json"), cfgBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	nowMs := int64(1789736218000)
	agentDir := filepath.Join(openclawDir, "agents", "octogee-alice-coach", "agent")
	googleStore, _ := json.Marshal(map[string]any{
		"version": 1,
		"profiles": map[string]any{
			GooglePlanDefaultProfileID: map[string]any{
				"type":             "oauth",
				"provider":         "google",
				"access":           "ya29.g1",
				"refresh":          "1//ref-g",
				"expires":          nowMs + 3600000,
				"accountId":        "sub-g",
				"subscriptionType": "google-ai-ultra",
				"dpop": map[string]any{
					"jwk":   map[string]any{"kty": "EC", "crv": "P-256", "x": "x", "y": "y", "d": "d"},
					"nonce": "n1",
				},
			},
		},
	})
	rejectedState, _ := json.Marshal(map[string]any{
		"version": 1,
		"usageStats": map[string]any{
			ClaudeCLIDefaultProfileID: map[string]any{
				"disabledReason": "auth_permanent",
				"disabledUntil":  nowMs + 600000,
				"lastFailureAt":  nowMs - 60000,
			},
			OpenAICodexDefaultProfileID: map[string]any{
				"cooldownReason": "rate_limit",
				"cooldownUntil":  nowMs + 60000,
				"lastFailureAt":  nowMs - 1,
			},
		},
	})

	store := &fakeStoreReader{
		sharedUsable: false,
		stores:       map[string]string{agentDir: string(googleStore)},
		states:       map[string]string{agentDir: string(rejectedState)},
	}
	var signals []SubscriptionAuthRejection
	var pushCount atomic.Int32

	opts := RunnerOptions{
		LookupEnv: func(k string) string {
			switch k {
			case "HOME":
				return home
			case "GATEWAY_CLASS":
				return "isolated"
			case "GATEWAY_ID":
				return "alice-gw-1"
			case "BYOSUB_SYNCBACK_INTERVAL_MS":
				return "15"
			default:
				return ""
			}
		},
		Store: store,
		PushFn: func(_ context.Context, agentID, provider, payload string) (fleetbroker.ByosubPushResult, error) {
			if provider != "google" || !strings.Contains(payload, `"nonce":"n1"`) {
				t.Fatalf("unexpected google push: agent=%s provider=%s payload=%s", agentID, provider, payload)
			}
			pushCount.Add(1)
			return fleetbroker.ByosubPushResult{Changed: true}, nil
		},
		ReauthFn: func(_ context.Context, _ string, agentID, provider string, observedAt int64) error {
			signals = append(signals, SubscriptionAuthRejection{AgentID: agentID, Provider: provider, ObservedAt: observedAt})
			return nil
		},
	}

	if err := AuthHealthSweepOnce(context.Background(), nowMs, opts); err != nil {
		t.Fatal(err)
	}
	if len(signals) != 1 || signals[0].Provider != "anthropic" || signals[0].ObservedAt != nowMs-60000 {
		t.Fatalf("unexpected auth health signals: %+v", signals)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	RunLoop(ctx, opts)
	if pushCount.Load() != 1 {
		t.Fatalf("expected exactly 1 deduplicated google push, got %d", pushCount.Load())
	}
}

func TestNodeStoreReaderSQLiteRoundTrip(t *testing.T) {
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 required for sqlite roundtrip test")
	}
	root := t.TempDir()
	agentDir := filepath.Join(root, "agents", "main", "agent")
	if err := os.MkdirAll(agentDir, 0o700); err != nil {
		t.Fatal(err)
	}
	reader := NodeStoreReader{}
	if err := reader.WriteAuthProfileStore(context.Background(), agentDir, map[string]any{"profiles": map[string]any{}}); err == nil {
		t.Fatal("expected error when openclaw-agent.sqlite does not exist yet")
	}
	dbPath := filepath.Join(agentDir, "openclaw-agent.sqlite")
	cmd := exec.Command("sqlite3", "-bail", "-batch", "-init", "/dev/null", dbPath,
		`CREATE TABLE auth_profile_store (store_key TEXT PRIMARY KEY, store_json TEXT, updated_at INTEGER);
CREATE TABLE auth_profile_state (state_key TEXT PRIMARY KEY, state_json TEXT, updated_at INTEGER);
INSERT INTO auth_profile_state VALUES ('primary', '{"lastUsed":"openai:octogee-chatgpt"}', 1);`,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("init sqlite: %s %v", out, err)
	}
	usable, err := reader.SharedAuthStoreUsable(context.Background(), root)
	if err != nil || !usable {
		t.Fatalf("SharedAuthStoreUsable = %v, %v", usable, err)
	}
	if err := reader.WriteAuthProfileStore(context.Background(), agentDir, map[string]any{
		"version": 1,
		"profiles": map[string]any{
			"openai:octogee-chatgpt": map[string]any{"type": "oauth", "access": "a'1\n.dot", "refresh": "r1"},
		},
	}); err != nil {
		t.Fatalf("WriteAuthProfileStore: %v", err)
	}
	if dbInfo, err := os.Stat(dbPath); err != nil || dbInfo.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 dbPath mode, got %v %v", dbInfo, err)
	}
	got, err := reader.ReadAuthProfileStore(context.Background(), agentDir)
	if err != nil || got == nil || !strings.Contains(*got, `"access":"a'1\n.dot"`) {
		t.Fatalf("ReadAuthProfileStore = %v, %v", got, err)
	}
	stateVal, err := reader.ReadAuthProfileState(context.Background(), agentDir)
	if err != nil || stateVal == nil || !strings.Contains(*stateVal, `"lastUsed":"openai:octogee-chatgpt"`) {
		t.Fatalf("ReadAuthProfileState = %v, %v", stateVal, err)
	}
	if err := reader.DeleteAuthProfileStore(context.Background(), agentDir); err != nil {
		t.Fatalf("DeleteAuthProfileStore: %v", err)
	}
	after, err := reader.ReadAuthProfileStore(context.Background(), agentDir)
	if err != nil || after != nil {
		t.Fatalf("expected nil after delete, got %v %v", after, err)
	}
}

func TestSharedLoginsComeFromTheStateDatabaseThatOwnsThem(t *testing.T) {
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 is required to open OpenClaw's SQLite stores")
	}
	for name, tc := range map[string]struct {
		owner, saved, want string
	}{
		"state database owns them":     {owner: `{"location":"state-db"}`, saved: `{"in":"state"}`, want: `{"in":"state"}`},
		"main agent still owns them":   {owner: `{"location":"legacy-main"}`, saved: `{"in":"state"}`, want: `{"in":"agent"}`},
		"malformed text stays visible": {owner: `{"location":"state-db"}`, saved: `{"in":`, want: `{"in":`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			agentDir, stateDir := filepath.Join(root, "agents", "main", "agent"), filepath.Join(root, "state")
			if err := errors.Join(os.MkdirAll(agentDir, 0o700), os.MkdirAll(stateDir, 0o700)); err != nil {
				t.Fatal(err)
			}
			agentSQL := `CREATE TABLE auth_profile_store (store_key TEXT PRIMARY KEY, store_json TEXT, updated_at INTEGER);
INSERT INTO auth_profile_store VALUES ('primary', '{"in":"agent"}', 1);`
			if out, err := exec.CommandContext(t.Context(), "sqlite3", "-bail", "-batch", "-init", "/dev/null", filepath.Join(agentDir, "openclaw-agent.sqlite"), agentSQL).CombinedOutput(); err != nil {
				t.Fatalf("create agent store: %v %s", err, out)
			}
			stateSQL := `CREATE TABLE config_machine_state (state_key TEXT PRIMARY KEY, value_json TEXT, updated_at_ms INTEGER);
INSERT INTO config_machine_state VALUES ('auth.sharedStore', ` + sqlitecli.TextLiteral(tc.owner) + `, 1);
INSERT INTO config_machine_state VALUES ('authProfiles.store', ` + sqlitecli.TextLiteral(tc.saved) + `, 1);`
			if out, err := exec.CommandContext(t.Context(), "sqlite3", "-bail", "-batch", "-init", "/dev/null", filepath.Join(stateDir, "openclaw.sqlite"), stateSQL).CombinedOutput(); err != nil {
				t.Fatalf("create state store: %v %s", err, out)
			}
			got, err := NodeStoreReader{}.ReadAuthProfileStore(t.Context(), agentDir)
			if err != nil || got == nil || *got != tc.want {
				t.Fatalf("read %v, %v; want %s", got, err, tc.want)
			}
		})
	}
}

func TestReadAuthProfilePropagatesExecutionAndCancellationErrors(t *testing.T) {
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 required")
	}
	root := t.TempDir()
	agentDir := filepath.Join(root, "agents", "main", "agent")
	if err := os.MkdirAll(agentDir, 0o700); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(agentDir, "openclaw-agent.sqlite")
	initSQL := `CREATE TABLE auth_profile_store (store_key TEXT PRIMARY KEY, store_json TEXT, updated_at INTEGER);
CREATE TABLE auth_profile_state (state_key TEXT PRIMARY KEY, state_json TEXT, updated_at INTEGER);
INSERT INTO auth_profile_store VALUES ('primary', '{"version":1}', 1);
INSERT INTO auth_profile_state VALUES ('primary', '{"version":1}', 1);`
	if out, err := exec.Command("/usr/bin/sqlite3", "-bail", "-batch", "-init", "/dev/null", dbPath, initSQL).CombinedOutput(); err != nil {
		t.Fatalf("seed db: %v %s", err, out)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	reader := NodeStoreReader{}
	if val, err := reader.ReadAuthProfileStore(canceledCtx, agentDir); err == nil || val != nil {
		t.Fatalf("expected canceled ReadAuthProfileStore error, got val=%v err=%v", val, err)
	}
	if val, err := reader.ReadAuthProfileState(canceledCtx, agentDir); err == nil || val != nil {
		t.Fatalf("expected canceled ReadAuthProfileState error, got val=%v err=%v", val, err)
	}

	badBin := t.TempDir()
	failShim := filepath.Join(badBin, "sqlite3")
	shim := "#!/bin/sh\nsql=$(cat)\ncase \"$sql\" in\n  *auth_profile_*)\n    echo 'sqlite execution boom' >&2\n    exit 1\n    ;;\nesac\nprintf '%s\\n' \"$sql\" | /usr/bin/sqlite3 \"$@\"\n"
	if err := os.WriteFile(failShim, []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	brokenReader := NodeStoreReader{
		LookupEnv: func(k string) string {
			if k == "PATH" {
				return badBin
			}
			return ""
		},
	}
	if val, err := brokenReader.ReadAuthProfileStore(context.Background(), agentDir); err == nil || val != nil {
		t.Fatalf("expected subprocess failure from ReadAuthProfileStore, got val=%v err=%v", val, err)
	}
	if val, err := brokenReader.ReadAuthProfileState(context.Background(), agentDir); err == nil || val != nil {
		t.Fatalf("expected subprocess failure from ReadAuthProfileState, got val=%v err=%v", val, err)
	}
}

func TestWriteAuthProfileStoreAssignsTimestampInsideAcquiredTransaction(t *testing.T) {
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 required")
	}
	for _, sharedOwner := range []bool{false, true} {
		name := "agent-db"
		if sharedOwner {
			name = "shared-state-db"
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			agentDir := filepath.Join(root, "agents", "main", "agent")
			stateDir := filepath.Join(root, "state")
			if err := errors.Join(os.MkdirAll(agentDir, 0o700), os.MkdirAll(stateDir, 0o700)); err != nil {
				t.Fatal(err)
			}
			var targetDB, initSQL, holderUpdatePrefix, readTsSQL string
			if sharedOwner {
				targetDB = filepath.Join(stateDir, "openclaw.sqlite")
				initSQL = `CREATE TABLE config_machine_state (state_key TEXT PRIMARY KEY, value_json TEXT, updated_at_ms INTEGER);
INSERT INTO config_machine_state VALUES ('auth.sharedStore', '{"location":"state-db"}', 1);`
				holderUpdatePrefix = "INSERT INTO config_machine_state (state_key, value_json, updated_at_ms) VALUES ('authProfiles.store', '{\"holder\":true}', "
				readTsSQL = "SELECT updated_at_ms AS ts FROM config_machine_state WHERE state_key = 'authProfiles.store'"
			} else {
				targetDB = filepath.Join(agentDir, "openclaw-agent.sqlite")
				initSQL = `CREATE TABLE auth_profile_store (store_key TEXT PRIMARY KEY, store_json TEXT, updated_at INTEGER);`
				holderUpdatePrefix = "INSERT INTO auth_profile_store (store_key, store_json, updated_at) VALUES ('primary', '{\"holder\":true}', "
				readTsSQL = "SELECT updated_at AS ts FROM auth_profile_store WHERE store_key = 'primary'"
			}
			if out, err := exec.Command("/usr/bin/sqlite3", "-bail", "-batch", "-init", "/dev/null", targetDB, initSQL).CombinedOutput(); err != nil {
				t.Fatalf("init db: %v %s", err, out)
			}

			holder := exec.Command("/usr/bin/sqlite3", "-bail", "-batch", "-init", "/dev/null", targetDB)
			stdin, err := holder.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			stdout, err := holder.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := holder.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_ = stdin.Close()
				_ = holder.Wait()
			})
			if _, err := io.WriteString(stdin, "BEGIN IMMEDIATE;\nSELECT 'LOCKED';\n"); err != nil {
				t.Fatal(err)
			}
			scanner := bufio.NewScanner(stdout)
			locked := make(chan bool, 1)
			go func() {
				for scanner.Scan() {
					if strings.Contains(scanner.Text(), "LOCKED") {
						locked <- true
						return
					}
				}
				locked <- false
			}()
			if !<-locked {
				t.Fatal("failed to acquire initial write lock")
			}

			writeErrCh := make(chan error, 1)
			go func() {
				writeErrCh <- (NodeStoreReader{}).WriteAuthProfileStore(context.Background(), agentDir, map[string]any{"writer": "go"})
			}()

			time.Sleep(60 * time.Millisecond)
			holderTimestamp := time.Now().UnixMilli()
			commitSQL := holderUpdatePrefix + jsonNumber(holderTimestamp) + ");\nCOMMIT;\n.quit\n"
			if _, err := io.WriteString(stdin, commitSQL); err != nil {
				t.Fatal(err)
			}
			_ = stdin.Close()
			if err := holder.Wait(); err != nil {
				t.Fatalf("holder commit failed: %v", err)
			}
			if err := <-writeErrCh; err != nil {
				t.Fatalf("WriteAuthProfileStore failed: %v", err)
			}

			type tsRow struct {
				TS int64 `json:"ts"`
			}
			rows, err := sqlitecli.QueryJSON[tsRow](context.Background(), targetDB, readTsSQL, sqlitecli.Options{ReadOnly: true})
			if err != nil || len(rows) != 1 {
				t.Fatalf("query timestamp: rows=%+v err=%v", rows, err)
			}
			if rows[0].TS < holderTimestamp {
				t.Fatalf("expected updated timestamp >= %d (assigned inside acquired write tx), got %d", holderTimestamp, rows[0].TS)
			}
		})
	}
}

func jsonNumber(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}
