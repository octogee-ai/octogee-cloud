package edgeroutes

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/auth"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/openclawrpc"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/vmroutes"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

func withAuthUID(uid string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(auth.WithAuthenticatedUser(r.Context(), uid, nil)))
	})
}

func makeTestZip(t *testing.T, entries map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range entries {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestAutomationsHandlerAndReadOnlyGuards(t *testing.T) {
	chID := "abcdefghijklmnopqrstuvwxyz"
	ownedJob := map[string]any{
		"id":               "job-1",
		"name":             "Daily Summary",
		"enabled":          true,
		"configRevision":   "rev-1",
		"agentId":          "octogee-alice-coach",
		"effectiveAgentId": "octogee-alice-coach",
		"sessionKey":       "agent:octogee-alice-coach:mattermost:channel:" + chID,
		"sessionTarget":    "isolated",
		"payload":          map[string]any{"kind": "agentTurn", "text": "hello"},
		"schedule":         map[string]any{"kind": "cron", "expr": "0 * * * *"},
		"state":            map[string]any{"nextRunAtMs": json.Number("1700000000000")},
	}
	otherJob := map[string]any{
		"id":               "job-other",
		"name":             "Foreign Job",
		"enabled":          true,
		"configRevision":   "rev-1",
		"agentId":          "octogee-bob-coach",
		"effectiveAgentId": "octogee-bob-coach",
		"sessionKey":       "agent:octogee-bob-coach:mattermost:channel:" + chID,
		"sessionTarget":    "isolated",
		"payload":          map[string]any{"kind": "agentTurn", "text": "hello"},
		"schedule":         map[string]any{"kind": "cron", "expr": "0 * * * *"},
		"state":            map[string]any{},
	}

	var returnChangedErr bool
	h := NewAutomationsHandler(AutomationsConfig{
		LocalGatewayID: func() string { return "gw-alice" },
		AuthorizeOwner: func(ctx context.Context, gatewayID, authorization, uid string) (AutomationAuthOutcome, error) {
			return AutomationAuthOutcome{
				Kind:           "authorized",
				Slug:           "alice",
				GatewayID:      "gw-alice",
				CoachChannelID: chID,
			}, nil
		},
		Invoke: func(ctx context.Context, method string, params map[string]any) (any, error) {
			if returnChangedErr {
				return nil, &NativeAutomationError{
					Code:    "INVALID_REQUEST",
					Message: "conflict",
					Details: map[string]any{
						"code":                   "CRON_JOB_CHANGED",
						"expectedConfigRevision": "rev-1",
						"actualConfigRevision":   "rev-2",
					},
				}
			}
			switch method {
			case "cron.list":
				return map[string]any{
					"jobs":             []any{ownedJob, otherJob},
					"snapshotRevision": "snap-1",
					"total":            json.Number("2"),
					"offset":           json.Number("0"),
					"limit":            json.Number("200"),
					"hasMore":          false,
					"nextOffset":       nil,
				}, nil
			case "cron.status":
				return map[string]any{"enabled": true, "triggersEnabled": true}, nil
			case "cron.get":
				return ownedJob, nil
			default:
				return nil, nil
			}
		},
	})

	req := httptest.NewRequest(http.MethodPost, "/rpc", strings.NewReader(`{"method":"automations.context","params":{}}`))
	req = WithGatewayID(req, "gw-alice")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"octogee-alice-coach"`) {
		t.Fatalf("unexpected context response %d %s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodPost, "/rpc", strings.NewReader(`{"method":"cron.list","params":{}}`))
	req = WithGatewayID(req, "gw-alice")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"job-1"`) || strings.Contains(rec.Body.String(), `"job-other"`) {
		t.Fatalf("unexpected list response %d %s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodPost, "/rpc", strings.NewReader(`{"method":"cron.add","params":{}}`))
	req = WithGatewayID(req, "gw-alice")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"automation_read_only"`) {
		t.Fatalf("expected 403 read only, got %d %s", rec.Code, rec.Body.String())
	}

	returnChangedErr = true
	req = httptest.NewRequest(http.MethodPost, "/rpc", strings.NewReader(`{"method":"cron.get","params":{"id":"job-1"}}`))
	req = WithGatewayID(req, "gw-alice")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"CRON_JOB_CHANGED"`) {
		t.Fatalf("expected 409 CRON_JOB_CHANGED, got %d %s", rec.Code, rec.Body.String())
	}
}

func TestGitleaksRunnerAndAgentImportsRouter(t *testing.T) {
	tmp := t.TempDir()
	fakeGitleaks := filepath.Join(tmp, "gitleaks")
	reportDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(reportDir, 0o755); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
report=""
for arg in "$@"; do
  if [ "$prev" = "--report-path" ]; then
    report="$arg"
  fi
  prev="$arg"
done
if [ -f "$PWD/SECRET.txt" ]; then
  printf '[{"RuleID":"generic-api-key","File":"SECRET.txt","Commit":""}]\n' > "$report"
  exit 1
fi
exit 0
`
	if err := os.WriteFile(fakeGitleaks, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	confPath := filepath.Join(tmp, "gitleaks.toml")
	if err := os.WriteFile(confPath, []byte("[extend]\nuseDefault = true\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	findings, err := RunGitleaksScan(context.Background(), reportDir, GitleaksRunnerConfig{
		GitleaksBin: fakeGitleaks,
		ConfigPath:  confPath,
	})
	if err != nil || len(findings) != 0 {
		t.Fatalf("expected clean scan, got %v %v", findings, err)
	}

	if err := os.WriteFile(filepath.Join(reportDir, "SECRET.txt"), []byte("tok"), 0o644); err != nil {
		t.Fatal(err)
	}
	findings, err = RunGitleaksScan(context.Background(), reportDir, GitleaksRunnerConfig{
		GitleaksBin: fakeGitleaks,
		ConfigPath:  confPath,
	})
	if err != nil || len(findings) != 1 || findings[0].RuleID != "generic-api-key" {
		t.Fatalf("expected 1 finding, got %v %v", findings, err)
	}

	zipBytes := makeTestZip(t, map[string]string{
		"manifest.json":       `{"formatVersion":1,"sourceAgentId":"agent-1","hadGit":false,"uncommittedFileCount":1}`,
		"openclaw.json":       `{"agents":{"entries":{"agent-1":{}}}}`,
		"workspace/README.md": "# Hello\n",
	})

	var appliedID string
	fakeRT := &stubImportRuntime{
		onLocalPreview: func(archive []byte) (any, error) {
			return map[string]any{"id": "imp-1", "status": "previewed", "size": len(archive)}, nil
		},
		onApply: func(id, ah string) (any, error) {
			appliedID = id
			return map[string]any{"id": id, "status": "complete", "approvalHash": ah}, nil
		},
	}
	h := NewAgentImportsHandler(AgentImportsConfig{
		LocalGatewayID: func() string { return "gw-alice" },
		AuthMW:         func(next http.Handler) http.Handler { return withAuthUID("uid-1", next) },
		CreateRuntime:  func(authorization, gatewayID string) AgentImportRuntime { return fakeRT },
	})

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	hdr := make(textproto.MIMEHeader)
	hdr.Set("Content-Disposition", `form-data; name="archive"; filename="source.zip"`)
	hdr.Set("Content-Type", "application/zip")
	pw, err := mw.CreatePart(hdr)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pw.Write(zipBytes); err != nil {
		t.Fatal(err)
	}
	_ = mw.Close()

	req := httptest.NewRequest(http.MethodPost, "/preview/local", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer tok")
	req = WithGatewayID(req, "gw-alice")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), `"imp-1"`) {
		t.Fatalf("unexpected local preview %d %s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodPost, "/imp-1/apply", strings.NewReader(`{"approvalHash":"sha256:abc"}`))
	req.Header.Set("Authorization", "Bearer tok")
	req = WithGatewayID(req, "gw-alice")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || appliedID != "imp-1" {
		t.Fatalf("unexpected apply %d %s", rec.Code, rec.Body.String())
	}
}

type stubImportRuntime struct {
	onLocalPreview func([]byte) (any, error)
	onApply        func(string, string) (any, error)
}

func (s *stubImportRuntime) Authorize(context.Context, string) (*AgentImportAuthorization, error) {
	return &AgentImportAuthorization{
		Slug:            "alice",
		GatewayID:       "gw-alice",
		WorkspacePolicy: map[string]any{"preserveConvergedContextFiles": true},
	}, nil
}
func (s *stubImportRuntime) ListGithubSources(context.Context) (any, error) {
	return []string{}, nil
}
func (s *stubImportRuntime) PreviewGithub(context.Context, string, string, string, map[string]any, string, string, string, map[string]any) (any, error) {
	return nil, nil
}
func (s *stubImportRuntime) PreviewLocal(_ context.Context, _, _, _ string, _ map[string]any, archive []byte) (any, error) {
	return s.onLocalPreview(archive)
}
func (s *stubImportRuntime) Apply(_ context.Context, importID, _, approvalHash string, _ map[string]any) (any, error) {
	return s.onApply(importID, approvalHash)
}
func (s *stubImportRuntime) Latest(context.Context, string) (any, error)           { return nil, nil }
func (s *stubImportRuntime) Get(context.Context, string, string) (any, error)      { return nil, nil }
func (s *stubImportRuntime) Rollback(context.Context, string, string) (any, error) { return nil, nil }
func (s *stubImportRuntime) Abandon(context.Context, string, string) (any, error)  { return nil, nil }

func TestAgentExportsCaptureAndHandler(t *testing.T) {
	tmp := t.TempDir()
	_ = os.WriteFile(filepath.Join(tmp, "AGENTS.md"), []byte("hello"), 0o644)
	_ = os.WriteFile(filepath.Join(tmp, "state.sqlite3"), []byte("ignore"), 0o644)
	_ = os.MkdirAll(filepath.Join(tmp, "projects", "demo"), 0o755)
	_ = os.WriteFile(filepath.Join(tmp, "projects", "demo", "README.md"), []byte("ignore"), 0o644)
	_ = os.MkdirAll(filepath.Join(tmp, ".files"), 0o755)
	_ = os.WriteFile(filepath.Join(tmp, ".files", "manifest.json"), []byte("{}"), 0o644)

	pinned, err := os.OpenRoot(tmp)
	if err != nil {
		t.Fatal(err)
	}
	defer pinned.Close()
	files, _, err := capturePinnedFiles(pinned, true, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || files[0].Path != "AGENTS.md" {
		t.Fatalf("unexpected captured export files: %+v", files)
	}

	h := NewAgentExportsHandler(AgentExportsConfig{
		LocalGatewayID: func() string { return "gw-alice" },
		CreateRuntime:  func(gatewayID, authorization string) AgentExportRuntime { return &stubExportRuntime{} },
	})
	req := httptest.NewRequest(http.MethodPost, "/export-1/apply", strings.NewReader(`{"approvalHash":"`+strings.Repeat("a", 64)+`"}`))
	req.Header.Set("Authorization", "Bearer tok")
	req = WithGatewayID(req, "gw-alice")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"complete"`) {
		t.Fatalf("unexpected export apply response %d %s", rec.Code, rec.Body.String())
	}
}

type stubExportRuntime struct{}

func (s *stubExportRuntime) Agents(context.Context) (any, error) { return map[string]any{}, nil }
func (s *stubExportRuntime) Repos(context.Context) (any, error)  { return map[string]any{}, nil }
func (s *stubExportRuntime) Latest(context.Context) (any, error) { return nil, nil }
func (s *stubExportRuntime) Preview(context.Context, string, string, string) (any, error) {
	return map[string]any{"id": "export-1"}, nil
}
func (s *stubExportRuntime) Apply(_ context.Context, id, _ string) (any, error) {
	return map[string]any{"id": id, "status": "complete"}, nil
}

func TestByosubAuthAndHealth(t *testing.T) {
	tmp := t.TempDir()
	customersDir := filepath.Join(tmp, "customers")
	_ = os.MkdirAll(filepath.Join(customersDir, "alice"), 0o755)
	agentDir := filepath.Join(tmp, "agents", "octogee-alice-coach", "agent")
	_ = os.MkdirAll(agentDir, 0o755)
	_ = os.WriteFile(filepath.Join(agentDir, "auth-profiles.json"), []byte(`{"profiles":{"openai:octogee-chatgpt":{"type":"oauth"}}}`), 0o600)

	healthH := NewByosubHealthHandler(ByosubHealthConfig{
		Getenv: func(k string) string {
			switch k {
			case "CUSTOMERS_DIR":
				return customersDir
			case "OPENCLAW_DIR":
				return tmp
			case "GATEWAY_ID":
				return "gw-alice"
			default:
				return ""
			}
		},
		ResolveUserGateway: func(ctx context.Context, uid string) (*ByosubGatewayAssignment, error) {
			return &ByosubGatewayAssignment{Slug: "alice", GatewayID: "gw-alice", RefProvider: "openai"}, nil
		},
		AuthMW: func(next http.Handler) http.Handler { return withAuthUID("uid-1", next) },
	})

	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	req = WithGatewayID(req, "gw-alice")
	rec := httptest.NewRecorder()
	healthH.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"healthy"`) {
		t.Fatalf("expected healthy byosub status, got %d %s", rec.Code, rec.Body.String())
	}

	var brokered bool
	authH := NewByosubAuthHandler(ByosubAuthConfig{
		Getenv: func(k string) string {
			if k == "GATEWAY_ID" {
				return "gw-alice"
			}
			if k == "GATEWAY_CLASS" {
				return "isolated"
			}
			return ""
		},
		AuthMW:        func(next http.Handler) http.Handler { return withAuthUID("uid-1", next) },
		Broker:        &stubByosubBroker{onBroker: func() { brokered = true }},
		GatewayClient: &stubByosubGW{},
	})

	req = httptest.NewRequest(http.MethodPost, "/connect", strings.NewReader(`{"provider":"openai"}`))
	rec = httptest.NewRecorder()
	authH.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !brokered {
		t.Fatalf("expected 200 and broker call, got %d %s", rec.Code, rec.Body.String())
	}
}

type stubByosubBroker struct{ onBroker func() }

func (b *stubByosubBroker) ResolveUserGateway(context.Context, string) (*ByosubGatewayAssignment, error) {
	return &ByosubGatewayAssignment{Slug: "alice", GatewayID: "gw-alice", RefProvider: "openai"}, nil
}
func (b *stubByosubBroker) ReadFlow(context.Context, string) (*ByosubFlowRecord, error) {
	return &ByosubFlowRecord{UID: "uid-1", GatewayID: "gw-alice", AgentID: "octogee-alice-coach", Provider: "openai"}, nil
}
func (b *stubByosubBroker) BrokerFlow(context.Context, string, string, string) error {
	b.onBroker()
	return nil
}

type stubByosubGW struct{}

func (g *stubByosubGW) Start(context.Context, string, string, string) (map[string]any, error) {
	return map[string]any{"flowId": "flow-1", "userCode": "ABCD"}, nil
}
func (g *stubByosubGW) Status(context.Context, string, string, string) (map[string]any, error) {
	return map[string]any{"state": "pending"}, nil
}
func (g *stubByosubGW) Submit(context.Context, string, string, string, string) (map[string]any, error) {
	return map[string]any{"state": "complete"}, nil
}

func TestChannelReadinessAfterResume(t *testing.T) {
	chID := "abcdefghijklmnopqrstuvwxyz"
	scope := ChannelReadinessScope{
		GatewayID:     "gw-alice",
		ChannelID:     chID,
		WorkspaceID:   "alice",
		PeerKind:      "channel",
		AgentID:       "octogee-alice-coach",
		AgentMMUserID: chID,
	}
	snap := ReadinessSnapshot{
		Config: map[string]any{
			"configRevisionHash": "h1",
			"appliedConfigHash":  "h1",
			"config": map[string]any{
				"agents": map[string]any{
					"entries": map[string]any{
						"octogee-alice-coach": map[string]any{"model": "openai/gpt-5"},
					},
				},
				"bindings": []any{
					map[string]any{
						"agentId": "octogee-alice-coach",
						"match": map[string]any{
							"channel":   "mattermost",
							"accountId": "alice-coach",
							"peer":      map[string]any{"kind": "group", "id": chID},
						},
					},
				},
			},
		},
		Channels: map[string]any{
			"channelAccounts": map[string]any{
				"mattermost": []any{
					map[string]any{"accountId": "alice-coach", "running": true, "connected": true, "lifecycle": "ready"},
				},
			},
		},
		Models: map[string]any{
			"providers": []any{
				map[string]any{"provider": "openai", "status": "ok"},
			},
		},
		Session: map[string]any{"session": nil},
	}
	if !ChannelAgentReady(scope, snap) {
		t.Fatal("expected channel agent ready")
	}

	channels := snap.Channels.(map[string]any)
	accounts := channels["channelAccounts"].(map[string]any)
	account := accounts["mattermost"].([]any)[0].(map[string]any)
	account["ingressUnavailable"] = true
	if ChannelAgentReady(scope, snap) {
		t.Fatal("unavailable connector reported ready")
	}
	delete(account, "ingressUnavailable")
	scope.VMStartedAt = 120000
	for _, tt := range []struct {
		connected any
		now       int64
		want      bool
	}{
		{nil, 120001, false},
		{json.Number("119999"), 164999, false},
		{json.Number("120000"), 120001, false},
		{120000.5, 120001, false},
		{json.Number("119999"), 165000, false},
		{json.Number("119999"), 720000, false},
		{nil, 720000, false},
		{120000.5, 720000, false},
		{json.Number("720001"), 720000, true},
		{json.Number("735000"), 720000, true},
		{json.Number("735001"), 720000, false},
		{json.Number("119999"), 120001, false},
		{json.Number("135000"), 720000, false},
		{json.Number("135001"), 720000, true},
	} {
		account["lastConnectedAt"] = tt.connected
		if got := channelAgentReadyAt(scope, snap, tt.now); got != tt.want {
			t.Errorf("connected=%v now=%d ready=%t", tt.connected, tt.now, got)
		}
	}
	t.Run("legacy broker receipt", func(t *testing.T) {
		// A legacy login within the skew window stays unchanged even ten
		// minutes later. Neither the client nor channels.status can opt in.
		path := filepath.Join(t.TempDir(), "projected")
		if err := os.WriteFile(path, []byte("synthetic-gateway"), 0600); err != nil {
			t.Fatal(err)
		}
		account["legacyCoachLogin"] = true
		defer delete(account, "legacyCoachLogin")
		for _, tt := range []struct {
			flag     any
			login    int
			activity bool
			want     bool
		}{
			{true, 123000, false, true},
			{true, 119999, false, false},
			{true, 735001, false, false},
			{true, 123000, true, false},
			{nil, 123000, false, false},
			{"true", 123000, false, false},
			{false, 123000, false, false},
		} {
			account["lastConnectedAt"] = tt.login
			delete(account, "lastTransportActivityAt")
			if tt.activity {
				account["lastTransportActivityAt"] = 127000
			}
			broker := map[string]any{"gatewayId": scope.GatewayID, "channelId": chID, "workspaceId": "alice", "agentId": scope.AgentID, "agentMmUserId": chID, "peerKind": "channel", "vmStartedAt": scope.VMStartedAt}
			if tt.flag != nil {
				broker["legacyCoachLogin"] = tt.flag
			}
			handler := NewChannelAgentReadinessHandler(ChannelAgentReadinessConfig{
				TokenPath: path,
				HTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
					rec := httptest.NewRecorder()
					writeJSON(rec, 200, broker)
					return rec.Result(), nil
				})},
				Getenv: func(k string) string {
					return map[string]string{"GATEWAY_ID": scope.GatewayID, "OPENCLAW_RUNTIME_BROKER_URL": "http://octogee-api"}[k]
				},
				Read: func(_ context.Context, authorized ChannelReadinessScope) (bool, error) {
					return channelAgentReadyAt(authorized, snap, 720000), nil
				},
			})
			req := WithGatewayID(httptest.NewRequest("GET", "/"+chID+"?legacyCoachLogin=true", nil), scope.GatewayID)
			req.Header.Set("Authorization", "Bearer synthetic-user")
			result := httptest.NewRecorder()
			handler.ServeHTTP(result, req)
			var response struct{ Ready *bool }
			if result.Code != 200 || json.Unmarshal(result.Body.Bytes(), &response) != nil || response.Ready == nil || *response.Ready != tt.want {
				t.Errorf("broker=%#v login=%d transport=%v want ready=%v got %d %s", tt.flag, tt.login, tt.activity, tt.want, result.Code, result.Body.String())
			}
		}
	})
	// A retained socket can prove liveness without authenticating again.
	// The timestamp is when the acknowledged challenge was sent.
	const now = 720000
	for _, tt := range []struct {
		login, activity any
		want            bool
	}{
		// Sent three seconds before suspension by a guest ten seconds fast.
		{119999, 127000, false},
		{119999, json.Number("135000"), false},
		{119999, json.Number("135001"), true},
		{119999, 119999, false},
		{119999, 735000, true},
		{119999, 735001, false},
		{119999, 120000.5, false},
		{nil, 135001, false},
		{0, 135001, false},
		{119999.5, 135001, false},
		{735001, 135001, false},
		{135001, 735001, false},
		{135001, json.Number("9007199254740992"), false},
		{135001, 119999, true},
		{135001, 120000.5, true},
		{135001, "ignored", true},
		{119999, "135001", false},
	} {
		account["lastConnectedAt"], account["lastTransportActivityAt"] = tt.login, tt.activity
		if got := channelAgentReadyAt(scope, snap, now); got != tt.want {
			t.Errorf("login=%v activity=%v ready=%t", tt.login, tt.activity, got)
		}
	}
	account["lastConnectedAt"] = 119999
	other := map[string]any{"accountId": "bob-coach", "running": true, "connected": true, "lifecycle": "ready", "lastConnectedAt": 119999, "lastTransportActivityAt": 135001}
	accounts["mattermost"] = []any{other, account}
	if channelAgentReadyAt(scope, snap, now) {
		t.Fatal("borrowed transport proof from another account")
	}
	account["lastTransportActivityAt"] = 135001
	if !channelAgentReadyAt(scope, snap, now) {
		t.Fatal("current account's post-resume liveness was ignored")
	}
	other["accountId"] = "alice-coach"
	if channelAgentReadyAt(scope, snap, now) {
		t.Fatal("ambiguous account reported ready")
	}
	accounts["mattermost"] = []any{account}
	for key, value := range map[string]any{"connected": false, "running": false, "ingressUnavailable": true, "lifecycle": "starting", "lastError": "disconnected"} {
		previous := account[key]
		account[key] = value
		if channelAgentReadyAt(scope, snap, now) {
			t.Errorf("transport activity overrode %s=%v", key, value)
		}
		account[key] = previous
	}
	// OpenClaw reports connected on WebSocket open, before authentication.
	account["lastConnectedAt"] = json.Number("135001")
	account["lifecycle"] = "starting"
	if ChannelAgentReady(scope, snap) {
		t.Fatal("unauthenticated socket reported ready")
	}
	delete(account, "lifecycle")
	if ChannelAgentReady(scope, snap) {
		t.Error("VM connector without authenticated lifecycle reported ready")
	}
	// A gateway without a VM wake boundary still supports legacy snapshots.
	nonVM := scope
	nonVM.VMStartedAt = 0
	if !ChannelAgentReady(nonVM, snap) {
		t.Fatal("legacy non-VM snapshot lost readiness")
	}
	account["lifecycle"] = "ready"
	channels["partial"] = true
	if ChannelAgentReady(scope, snap) {
		t.Fatal("recorded account state during a Mattermost reload reported ready")
	}
	delete(channels, "partial")
	if !ChannelAgentReady(scope, snap) {
		t.Fatal("authenticated connector after reload should be ready")
	}
}
func TestChannelsRunControlAndModel(t *testing.T) {
	chID := "abcdefghijklmnopqrstuvwxyz"
	cmHandler := NewChatModelHandler(ChatModelConfig{
		LocalGatewayID: func() string { return "gw-alice" },
		AuthMW:         func(next http.Handler) http.Handler { return withAuthUID("uid-1", next) },
		LookupConversation: func(ctx context.Context, gatewayID, uid, channelID, threadRootPostID string) (*ChatModelAccess, error) {
			return &ChatModelAccess{
				SessionKey:  "agent:octogee-alice-coach:mattermost:channel:" + chID,
				AgentID:     "octogee-alice-coach",
				HasLocked:   true,
				LockedRef:   "openai/gpt-free",
				LockedLabel: "Free",
			}, nil
		},
		Invoke: func(ctx context.Context, method string, params map[string]any) (any, error) {
			return map[string]any{
				"session": map[string]any{"modelProvider": "openai", "model": "gpt-free"},
			}, nil
		},
	})
	req := httptest.NewRequest(http.MethodPost, "/?channelId="+chID, strings.NewReader(`{"model":"anthropic/claude"}`))
	req = WithGatewayID(req, "gw-alice")
	rec := httptest.NewRecorder()
	cmHandler.ServeHTTP(rec, req)
	if rec.Code != http.StatusPaymentRequired {
		t.Fatalf("expected 402 for locked model switch, got %d", rec.Code)
	}
}

func TestTerminalWSBridgeOverPipeListener(t *testing.T) {
	chID := "abcdefghijklmnopqrstuvwxyz"
	dec := DecideTerminalRequest(`{"type":"req","id":"r1","method":"terminal.open","params":{"cols":80,"rows":24}}`, "octogee-alice-coach")
	if !dec.Allowed || !strings.Contains(dec.Outbound, "octogee-alice-coach") {
		t.Fatalf("unexpected terminal decision %+v", dec)
	}
	if DecideTerminalRequest(`{"type":"req","id":"r2","method":"exec.run","params":{}}`, "").Allowed {
		t.Fatal("expected forbidden terminal method")
	}

	upLn := ws.NewPipeListener()
	defer upLn.Close()
	upSrv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c, err := ws.Accept(w, r, ws.AcceptOptions{})
			if err != nil {
				return
			}
			defer c.Close()
			_, data, err := c.ReadMessage()
			if err != nil {
				return
			}
			var reqFrame map[string]any
			_ = json.Unmarshal(data, &reqFrame)
			_ = c.WriteText(`{"type":"res","id":"` + reqFrame["id"].(string) + `","ok":true,"payload":{"sessionId":"term-1","agentId":"octogee-alice-coach"}}`)
			time.Sleep(50 * time.Millisecond)
		}),
	}
	go func() { _ = upSrv.Serve(upLn) }()
	defer upSrv.Close()

	tr := NewTerminalRouter(TerminalConfig{
		LocalGatewayID: func() string { return "gw-alice" },
		Available:      true,
		AuthMW:         func(next http.Handler) http.Handler { return withAuthUID("uid-1", next) },
		ResolveAccess: func(ctx context.Context, gatewayID, authorization string) (vmroutes.NativeAdminAccessOutcome, error) {
			return vmroutes.NativeAdminAccessOutcome{Kind: "allowed", GatewayID: "gw-alice", WorkspaceSlug: "alice", CanControl: true}, nil
		},
		ResolveChannel: func(ctx context.Context, uid, gatewayID, channelID string) (*TerminalConversation, error) {
			return &TerminalConversation{
				AgentID:    "octogee-alice-coach",
				SessionKey: "agent:octogee-alice-coach:mattermost:channel:" + chID,
			}, nil
		},
		OpenUpstream: func(ctx context.Context, session *TerminalSession) (*TerminalUpstream, error) {
			c, _, err := ws.Dial(ctx, "ws://upstream/", ws.DialOptions{DialContext: upLn.DialContext})
			if err != nil {
				return nil, err
			}
			return &TerminalUpstream{Conn: c, Scopes: map[string]bool{"operator.admin": true}}, nil
		},
	})

	req := httptest.NewRequest(http.MethodPost, "/ticket", strings.NewReader(`{"channelId":"`+chID+`"}`))
	req.Header.Set("Authorization", "Bearer tok")
	req = WithGatewayID(req, "gw-alice")
	rec := httptest.NewRecorder()
	tr.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected ticket 200, got %d %s", rec.Code, rec.Body.String())
	}
	var tickResp struct {
		Ticket string `json:"ticket"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &tickResp)

	wsRouter := ws.NewUpgradeRouter()
	tr.RegisterWS(wsRouter, func(origin string, hasOrigin bool) bool { return true })

	browserLn := ws.NewPipeListener()
	defer browserLn.Close()
	edgeSrv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !wsRouter.Dispatch(w, r) {
				http.NotFound(w, r)
			}
		}),
	}
	go func() { _ = edgeSrv.Serve(browserLn) }()
	defer edgeSrv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client, _, err := ws.Dial(ctx, "ws://edge"+TerminalWSPrefix+tickResp.Ticket, ws.DialOptions{DialContext: browserLn.DialContext})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	if err := client.WriteText(`{"type":"req","id":"1","method":"terminal.open","params":{"cols":80,"rows":24}}`); err != nil {
		t.Fatal(err)
	}
	_, msg, err := client.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(msg), `"term-1"`) {
		t.Fatalf("expected term-1 response, got %s", string(msg))
	}
}

func TestToolSurfaceValidatorsAndWSBridge(t *testing.T) {
	chID := "abcdefghijklmnopqrstuvwxyz"
	params, err := BrowserRequestParams(map[string]any{
		"method": "GET",
		"path":   "/tabs",
	}, "default", BrowserScope{SessionKey: "sk-1", ReferencedTabs: map[string]BrowserTabRef{}})
	if err != nil || params["target"] != "host" {
		t.Fatalf("unexpected browser request params %v %v", params, err)
	}

	rawKey := make([]byte, 32)
	for i := range rawKey {
		rawKey[i] = byte(i + 1)
	}
	pubKey := base64.RawURLEncoding.EncodeToString(rawKey)
	sum := sha256.Sum256(rawKey)
	devID := hex.EncodeToString(sum[:])
	tmp := t.TempDir()
	idPath := filepath.Join(tmp, "node-id.json")
	_ = os.WriteFile(idPath, []byte(`{"deviceId":"`+devID+`","publicKey":"`+pubKey+`"}`), 0o600)
	gotDev, err := ReadDesktopNodeIdentity(idPath)
	if err != nil || gotDev != devID {
		t.Fatalf("unexpected device identity %s %v", gotDev, err)
	}

	upLn := ws.NewPipeListener()
	defer upLn.Close()
	upSrv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c, err := ws.Accept(w, r, ws.AcceptOptions{})
			if err != nil {
				return
			}
			defer c.Close()
			for {
				_, data, err := c.ReadMessage()
				if err != nil {
					return
				}
				var f map[string]any
				_ = json.Unmarshal(data, &f)
				if f["method"] == "browser.request" {
					_ = c.WriteText(`{"type":"res","id":"` + f["id"].(string) + `","ok":true,"payload":{"profile":"default"}}`)
				} else {
					_ = c.WriteText(`{"type":"res","id":"` + f["id"].(string) + `","ok":true,"payload":{"subscribed":true,"key":"agent:octogee-alice-coach:mattermost:channel:` + chID + `","messages":[]}}`)
				}
			}
		}),
	}
	go func() { _ = upSrv.Serve(upLn) }()
	defer upSrv.Close()

	ts := NewToolSurface(ToolSurfaceConfig{
		Getenv: func(k string) string {
			switch k {
			case "GATEWAY_ID":
				return "gw-alice"
			case "GATEWAY_CLASS":
				return "isolated"
			case "OPENCLAW_CONTROL_IDENTITY":
				return "per-user"
			default:
				return ""
			}
		},
		AuthMW: func(next http.Handler) http.Handler { return withAuthUID("uid-1", next) },
		ResolveAccess: func(ctx context.Context, gatewayID, authorization string) (vmroutes.NativeAdminAccessOutcome, error) {
			return vmroutes.NativeAdminAccessOutcome{Kind: "allowed", GatewayID: "gw-alice", WorkspaceSlug: "alice", CanControl: true}, nil
		},
		ResolveChannel: func(ctx context.Context, uid, gatewayID, channelID string) (*ToolConversation, error) {
			return &ToolConversation{
				UID:           "uid-1",
				GatewayID:     "gw-alice",
				WorkspaceSlug: "alice",
				ChannelID:     chID,
				AgentID:       "octogee-alice-coach",
				SessionKey:    "agent:octogee-alice-coach:mattermost:channel:" + chID,
			}, nil
		},
		OpenUpstream: func(ctx context.Context, uid, gatewayID string) (*openclawrpc.NativeUserSocket, error) {
			c, _, err := ws.Dial(ctx, "ws://up/", ws.DialOptions{DialContext: upLn.DialContext})
			if err != nil {
				return nil, err
			}
			rpc := openclawrpc.AttachUpstreamRPCClient(c, 5*time.Second)
			return &openclawrpc.NativeUserSocket{
				Conn:   c,
				Scopes: map[string]bool{"operator.admin": true},
				RPC:    rpc,
			}, nil
		},
	})

	req := httptest.NewRequest(http.MethodPost, "/ticket", strings.NewReader(`{"channelId":"`+chID+`","surface":"browser"}`))
	req = WithGatewayID(req, "gw-alice")
	rec := httptest.NewRecorder()
	ts.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 tool ticket, got %d %s", rec.Code, rec.Body.String())
	}
	var tickResp struct {
		Ticket string `json:"ticket"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &tickResp)

	wsRouter := ws.NewUpgradeRouter()
	ts.RegisterWS(wsRouter, func(origin string, hasOrigin bool) bool { return true })
	edgeLn := ws.NewPipeListener()
	defer edgeLn.Close()
	edgeSrv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !wsRouter.Dispatch(w, r) {
				http.NotFound(w, r)
			}
		}),
	}
	go func() { _ = edgeSrv.Serve(edgeLn) }()
	defer edgeSrv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client, _, err := ws.Dial(ctx, "ws://edge"+ToolsRPCPrefix+tickResp.Ticket, ws.DialOptions{DialContext: edgeLn.DialContext})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	_, readyMsg, err := client.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(readyMsg), `"tools.ready"`) {
		t.Fatalf("expected tools.ready, got %s", string(readyMsg))
	}
	_ = io.Discard
}

func TestCoachReadinessBrokerContract(t *testing.T) {
	const channel = "abcdefghijklmnopqrstuvwxyz"
	path := filepath.Join(t.TempDir(), "projected")
	if err := os.WriteFile(path, []byte("synthetic-gateway"), 0600); err != nil {
		t.Fatal(err)
	}
	broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/internal/channel-agent-readiness/authorize" ||
			r.Header.Get("X-K8s-Sa-Token") != "synthetic-gateway" || r.Header.Get("Authorization") != "Bearer synthetic-user" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		writeJSON(w, 200, map[string]any{"gatewayId": "shared-a", "channelId": channel, "workspaceId": "alice", "project": nil, "agentId": "octogee-alice-coach", "agentMmUserId": channel, "peerKind": "group"})
	}))
	defer broker.Close()
	handler := NewChannelAgentReadinessHandler(ChannelAgentReadinessConfig{
		TokenPath: path, HTTPClient: broker.Client(),
		Getenv: func(k string) string {
			return map[string]string{"GATEWAY_ID": "shared-a", "OPENCLAW_RUNTIME_BROKER_URL": broker.URL}[k]
		},
		Read: func(_ context.Context, scope ChannelReadinessScope) (bool, error) {
			return scope.ChannelID == channel && scope.GatewayID == "shared-a", nil
		},
	})
	for _, tc := range []struct {
		user string
		want int
	}{{"synthetic-user", 200}, {"unconfirmed", 404}} {
		req := WithGatewayID(httptest.NewRequest("GET", "/"+channel, nil), "shared-a")
		req.Header.Set("Authorization", "Bearer "+tc.user)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != tc.want || tc.want == 200 && !strings.Contains(rec.Body.String(), `"ready":true`) {
			t.Errorf("readiness returned %d, want %d", rec.Code, tc.want)
		}
	}
}
