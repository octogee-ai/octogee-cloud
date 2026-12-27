package internalroutes

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/workspace"
)

func TestProjectFlushCleanAutosaveShortCircuitAndLifecycle(t *testing.T) {
	root := t.TempDir()
	userDir := filepath.Join(root, "alice")
	if err := os.MkdirAll(filepath.Join(userDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}

	var readUserCalls atomic.Int32
	var recordCalls atomic.Int32
	var epoch atomic.Int64
	epoch.Store(1)
	var dirtyNext atomic.Bool

	svc := NewPersistenceService(ProjectPersistenceDeps{
		Getenv: func(k string) string {
			switch k {
			case "GATEWAY_CLASS":
				return "shared"
			case "GATEWAY_ID":
				return "gw-shared-1"
			case "CUSTOMERS_DIR":
				return root
			default:
				return ""
			}
		},
		AuthMW: func(next http.Handler) http.Handler { return next },
		ReadUser: func(_ context.Context, slug string) (PersistenceUser, error) {
			readUserCalls.Add(1)
			return PersistenceUser{
				UID:             "u-alice",
				Slug:            slug,
				GatewayID:       "gw-shared-1",
				Status:          "complete",
				CheckpointEpoch: epoch.Load(),
				CheckpointState: "serving",
			}, nil
		},
		ResolveUser: func(r, s string) (string, bool) {
			return filepath.Join(r, s), true
		},
		TrustedGitea: func(dir, repo string) bool { return repo == "workspace" },
		CommitAndPush: func(_ context.Context, _ string, _ workspace.CommitAndPushOptions) (workspace.CommitAndPushResult, *workspace.GitError) {
			if dirtyNext.Swap(false) {
				return workspace.CommitAndPushResult{
					Committed:       true,
					Pushed:          true,
					NothingToCommit: false,
					Commit:          strings.Repeat("b", 40),
				}, nil
			}
			return workspace.CommitAndPushResult{
				Committed:       false,
				Pushed:          true,
				NothingToCommit: true,
				Commit:          strings.Repeat("a", 40),
			}, nil
		},
		RecordCheckpoint: func(_ context.Context, _ CheckpointRecordInput) error {
			recordCalls.Add(1)
			return nil
		},
	})

	h := NewProjectPersistenceHandler(svc)

	callFlush := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/flush", strings.NewReader(body))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	r1 := callFlush(`{"slug":"alice","autosave":true}`)
	if r1.Code != http.StatusOK || readUserCalls.Load() != 2 || recordCalls.Load() != 1 {
		t.Fatalf("first autosave unexpected: code=%d reads=%d records=%d body=%s", r1.Code, readUserCalls.Load(), recordCalls.Load(), r1.Body.String())
	}

	readUserCalls.Store(0)
	recordCalls.Store(0)
	r2 := callFlush(`{"slug":"alice","autosave":true}`)
	if r2.Code != http.StatusOK || readUserCalls.Load() != 1 || recordCalls.Load() != 0 {
		t.Fatalf("second clean autosave should short-circuit post-loop readUser & recordCheckpoint: code=%d reads=%d records=%d", r2.Code, readUserCalls.Load(), recordCalls.Load())
	}

	readUserCalls.Store(0)
	recordCalls.Store(0)
	dirtyNext.Store(true)
	r3 := callFlush(`{"slug":"alice","autosave":true}`)
	if r3.Code != http.StatusOK || readUserCalls.Load() != 2 || recordCalls.Load() != 1 {
		t.Fatalf("dirty autosave must run post-loop verification & recordCheckpoint: code=%d reads=%d records=%d", r3.Code, readUserCalls.Load(), recordCalls.Load())
	}

	readUserCalls.Store(0)
	recordCalls.Store(0)
	epoch.Store(2)
	r4 := callFlush(`{"slug":"alice","autosave":true}`)
	if r4.Code != http.StatusOK || readUserCalls.Load() != 2 || recordCalls.Load() != 1 {
		t.Fatalf("epoch change must bypass clean autosave short-circuit: code=%d reads=%d records=%d", r4.Code, readUserCalls.Load(), recordCalls.Load())
	}

	idleReq := httptest.NewRequest(http.MethodPost, "/idle", strings.NewReader(`{"slug":"alice"}`))
	idleRec := httptest.NewRecorder()
	h.ServeHTTP(idleRec, idleReq)
	if idleRec.Code != http.StatusOK || !strings.Contains(idleRec.Body.String(), `"idle":true`) {
		t.Fatalf("idle failed: %d %s", idleRec.Code, idleRec.Body.String())
	}

	cpReq := httptest.NewRequest(http.MethodPost, "/checkpoint", strings.NewReader(`{"slug":"alice"}`))
	cpRec := httptest.NewRecorder()
	h.ServeHTTP(cpRec, cpReq)
	if cpRec.Code != http.StatusConflict {
		t.Fatalf("shared checkpoint should 409, got %d", cpRec.Code)
	}
}

func TestByotSyncEd25519CanonicalAndWorkspaceCommit(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pubDER, _ := x509.MarshalPKIXPublicKey(pub)
	privDER, _ := x509.MarshalPKCS8PrivateKey(priv)
	pubPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER}))
	privPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privDER}))

	now := time.Unix(1_700_000_000, 0)
	synced := false
	h := NewByotSyncHandler(ByotSyncDeps{
		Getenv: func(k string) string {
			switch k {
			case "BYOT_SYNC_INTERNAL_PUBLIC_KEY":
				return pubPEM
			case "GATEWAY_ID":
				return "gw-1"
			default:
				return ""
			}
		},
		Now: func() time.Time { return now },
		SyncHandler: func(_ context.Context, payload map[string]any) error {
			synced = payload["username"] == "alice"
			return nil
		},
	})

	bodyObj := map[string]any{
		"username":     "alice",
		"planInputs":   map[string]any{"tier": "pro"},
		"provisioning": map[string]any{"openclaw": map[string]any{"status": "complete"}},
	}
	rawBody, _ := json.Marshal(bodyObj)
	ts, sig, err := SignByotSyncRequest(bodyObj, "gw-1", privPEM, now.UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/byot-sync", strings.NewReader(string(rawBody)))
	req.Header.Set(ByotSyncTimestampHeader, ts)
	req.Header.Set(ByotSyncSignatureHeader, sig)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !synced {
		t.Fatalf("byot-sync failed: %d %s", rec.Code, rec.Body.String())
	}

	badReq := httptest.NewRequest(http.MethodPost, "/byot-sync", strings.NewReader(string(rawBody)))
	badReq.Header.Set(ByotSyncTimestampHeader, ts)
	badReq.Header.Set(ByotSyncSignatureHeader, strings.Repeat("0", 128))
	badRec := httptest.NewRecorder()
	h.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on bad signature, got %d", badRec.Code)
	}
}

func TestConnectorsAndOwnerAutomations(t *testing.T) {
	connH := NewInternalConnectorsHandler(ConnectorsDeps{
		Getenv: func(k string) string {
			if k == "GATEWAY_CLASS" {
				return "isolated"
			}
			return ""
		},
		AuthMW:           func(next http.Handler) http.Handler { return next },
		ClaimedOwnerSlug: func() string { return "alice" },
		ReadRuntimeToken: func(_ context.Context, id string) (string, bool, error) {
			if id == "github" {
				return "gho_secret", true, nil
			}
			return "", false, nil
		},
	})

	req := httptest.NewRequest(http.MethodGet, "/github/materialize", nil)
	rec := httptest.NewRecorder()
	connH.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"connected"`) {
		t.Fatalf("materialize github failed: %d %s", rec.Code, rec.Body.String())
	}

	badReq := httptest.NewRequest(http.MethodGet, "/google/materialize", nil)
	badRec := httptest.NewRecorder()
	connH.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-materializable google, got %d", badRec.Code)
	}

	autoH := NewInternalOwnerAutomationsHandler(OwnerAutomationDeps{
		Authorize: func(_ context.Context, _, agentID, _ string) (OwnerAutomationAuthOutcome, error) {
			return OwnerAutomationAuthOutcome{
				Kind: "authorized",
				Tenant: OwnerAutomationTenant{
					Slug:                  "alice",
					AgentID:               agentID,
					OwnerMattermostUserID: "aaaaaaaaaaaaaaaaaaaaaaaaaa",
					CoachChannelID:        "bbbbbbbbbbbbbbbbbbbbbbbbbb",
				},
			}, nil
		},
		CallRPC: func(_ context.Context, method string, params map[string]any) (json.RawMessage, error) {
			switch method {
			case "cron.list":
				return json.RawMessage(`{"total":0,"offset":0,"limit":200,"hasMore":false,"nextOffset":null,"snapshotRevision":"rev1","jobs":[]}`), nil
			case "cron.add":
				b, _ := json.Marshal(map[string]any{
					"created": true,
					"job": map[string]any{
						"id":                  "job-1",
						"declarationKey":      params["declarationKey"],
						"agentId":             params["agentId"],
						"name":                params["name"],
						"displayName":         params["displayName"],
						"enabled":             true,
						"sessionTarget":       "isolated",
						"schedule":            params["schedule"],
						"payload":             params["payload"],
						"owner":               params["owner"],
						"scheduledToolPolicy": params["scheduledToolPolicy"],
						"delivery":            params["delivery"],
					},
				})
				return b, nil
			default:
				return json.RawMessage(`{}`), nil
			}
		},
	})

	saveReq := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"agentId":"octogee-alice-coach","action":"save","params":{"key":"daily","name":"Daily Brief","schedule":{"expr":"0 9 * * *","tz":"UTC"},"prompt":"Summarize updates"}}`))
	saveReq.Header.Set("X-Octogee-Turn-Token", "v1.test.sig")
	saveRec := httptest.NewRecorder()
	autoH.ServeHTTP(saveRec, saveReq)
	if saveRec.Code != http.StatusOK || !strings.Contains(saveRec.Body.String(), `"created":true`) {
		t.Fatalf("owner automation save failed: %d %s", saveRec.Code, saveRec.Body.String())
	}
}

func TestModelRefreshRPC(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	pubDER, _ := x509.MarshalPKIXPublicKey(pub)
	privDER, _ := x509.MarshalPKCS8PrivateKey(priv)
	env := map[string]string{"OPENCLAW_DIR": t.TempDir(), "GATEWAY_ID": "gw1", "GATEWAY_CLASS": "shared", "BYOT_SYNC_INTERNAL_PUBLIC_KEY": string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER}))}
	body := map[string]any{"username": "alice", "planInputs": map[string]any{}, "provisioning": map[string]any{"openclaw": map[string]any{"status": "complete"}}, "resolvedPolicy": map[string]any{"modelAccess": "house_only"}}
	data, _ := json.Marshal(body)
	ts, sig, err := SignByotSyncRequest(body, "gw1", string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privDER})), time.Now().UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	for _, fail := range []string{"", "config.get", "config.patch", "secrets.reload", "models.authRefresh"} {
		calls := []string{}
		h := NewByotSyncHandler(ByotSyncDeps{Getenv: func(k string) string { return env[k] }, CallRPC: func(ctx context.Context, method string, p map[string]any) (json.RawMessage, error) {
			calls = append(calls, method)
			if method == fail {
				return nil, os.ErrInvalid
			}
			switch method {
			case "config.get":
				return []byte(`{"config":{"agents":{"entries":{"octogee-alice-coach":{}}}},"hash":"h1"}`), nil
			case "config.patch":
				if !strings.Contains(p["raw"].(string), "platform-openai/gpt-6-luna") {
					t.Fatal("missing house pin")
				}
				return []byte(`{"ok":true}`), nil
			case "secrets.reload":
				return []byte("{}"), nil
			case "models.authRefresh":
				if p["agentId"] != "octogee-alice-coach" {
					t.Fatal(p)
				}
				return []byte(`{"refreshed":true}`), nil
			}
			t.Fatal(method)
			return nil, nil
		}})
		req := httptest.NewRequest("POST", "/model-credential-sync", strings.NewReader(string(data)))
		req.Header.Set(ByotSyncTimestampHeader, ts)
		req.Header.Set(ByotSyncSignatureHeader, sig)
		out := httptest.NewRecorder()
		h.ServeHTTP(out, req)
		if fail == "" {
			if out.Code != 200 || strings.Join(calls, ",") != "config.get,config.patch,secrets.reload,models.authRefresh" {
				t.Fatal(out.Code, calls)
			}
		} else if out.Code != 500 || len(calls) == 0 || calls[len(calls)-1] != fail {
			t.Fatal(fail, out.Code, calls)
		}
	}
}
