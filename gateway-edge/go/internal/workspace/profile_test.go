package workspace

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/logging"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/openclawrpc"
)

func profileRequest(t *testing.T, body, document string) (*httptest.ResponseRecorder, []map[string]any) {
	t.Helper()
	var writes []map[string]any
	handler := NewWorkspaceAgentProfileHandler(AgentProfileDeps{
		LocalGatewayID: func() string { return "gw" },
		AuthorizeOwner: func(context.Context, string, string) (AutomationOwnerOutcome, error) {
			return AutomationOwnerOutcome{Kind: "authorized", Slug: "alice", GatewayID: "gw"}, nil
		},
		CallRPC: func(_ context.Context, method string, params map[string]any) (json.RawMessage, error) {
			switch method {
			case "agent.identity.get":
				return json.RawMessage(`{"name":"Coach"}`), nil
			case "agents.files.get":
				if document == "" {
					return nil, errors.New("read failed")
				}
				return json.RawMessage(document), nil
			case "agents.files.set":
				writes = append(writes, params)
				return json.RawMessage(`{}`), nil
			default:
				t.Fatalf("unexpected %s", method)
				return nil, nil
			}
		},
	}, func(*http.Request) string { return "gw" })
	method := http.MethodPost
	if body == "" {
		method = http.MethodGet
	}
	req := httptest.NewRequest(method, "/api/g/gw/workspace/agent-profile", strings.NewReader(body))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec, writes
}

func TestProfileNullIsNotAnExplicitClear(t *testing.T) {
	for _, name := range []string{"personality", "personalityJobId", "name", "preferredName", "avatarPng"} {
		rec, writes := profileRequest(t, `{"`+name+`":null}`, `{"file":{"content":"<!-- octogee:onboarding-personality -->Keep<!-- /octogee:onboarding-personality -->","hash":"h1"}}`)
		if rec.Code != 400 || len(writes) != 0 {
			t.Errorf("%s: got %d and %d writes", name, rec.Code, len(writes))
		}
	}
}

func TestProfileRejectsIncompleteDocumentReads(t *testing.T) {
	for _, body := range []string{`{"preferredName":"Jo"}`, `{"personality":""}`} {
		for _, doc := range []string{"", `{}`, `{"file":{"hash":"h"}}`, `{"file":{"content":"text"}}`, `{"file":{"content":null,"hash":"h"}}`} {
			rec, writes := profileRequest(t, body, doc)
			if rec.Code != 503 || len(writes) != 0 {
				t.Errorf("%s read %q: got %d and %d writes", body, doc, rec.Code, len(writes))
			}
		}
	}
}

func TestProfileDocumentUpdates(t *testing.T) {
	rec, writes := profileRequest(t, `{"preferredName":"Jo"}`, `{"file":{"missing":true}}`)
	if rec.Code != 200 || len(writes) != 1 || writes[0]["name"] != "USER.md" || writes[0]["expectedHash"] != nil || !strings.Contains(writes[0]["content"].(string), "Jo") {
		t.Fatalf("new file: %d %v", rec.Code, writes)
	}
	rec, writes = profileRequest(t, `{"personality":""}`, `{"file":{"content":"Keep.\n\n<!-- octogee:onboarding-personality -->Remove<!-- /octogee:onboarding-personality -->","hash":"h1"}}`)
	if rec.Code != 200 || len(writes) != 1 || writes[0]["name"] != "SOUL.md" || writes[0]["expectedHash"] != "h1" || writes[0]["content"] != "Keep.\n" {
		t.Fatalf("explicit reset: %d %v", rec.Code, writes)
	}
}

func TestProfileSummaryUsesWholeParagraph(t *testing.T) {
	for _, tc := range []struct{ soul, want string }{
		{"# SOUL.md\n\n## Who You Are\n\na software engineer who\nplans and ships.\n\n## Work\n\nOther.", "a software engineer who plans and ships."},
		{"Intro\r\n\r\n## Who You Are\r\n\r\nFallback.\r\n\r\n## Vibe\r\n\r\n**Calm** and\r\npractical.\r\n\r\nLater.", "Calm and practical."},
		{"Intro\n\n## Your Personality\n\n<!-- note -->\n\nFriendly.", "Friendly."},
	} {
		doc, _ := json.Marshal(map[string]any{"file": map[string]string{"content": tc.soul}})
		rec, _ := profileRequest(t, "", string(doc))
		var got struct{ Summary string }
		if json.Unmarshal(rec.Body.Bytes(), &got) != nil || rec.Code != 200 || got.Summary != tc.want {
			t.Errorf("got %s, want %q", rec.Body, tc.want)
		}
	}
}

func TestProfileReusesSingleRPCSessionPerRequest(t *testing.T) {
	usersRoot := t.TempDir()
	wsDir := filepath.Join(usersRoot, "alice")
	if err := os.MkdirAll(filepath.Join(wsDir, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	var opens, closes int
	var methods []string
	handler := NewWorkspaceAgentProfileHandler(AgentProfileDeps{
		LocalGatewayID: func() string { return "gw" },
		UsersRoot:      func() string { return usersRoot },
		AuthorizeOwner: func(context.Context, string, string) (AutomationOwnerOutcome, error) {
			return AutomationOwnerOutcome{Kind: "authorized", Slug: "alice", GatewayID: "gw"}, nil
		},
		OpenRPC: func(context.Context) (openclawrpc.LocalRPCCaller, func(), error) {
			opens++
			call := func(_ context.Context, method string, params map[string]any) (json.RawMessage, error) {
				methods = append(methods, method)
				switch method {
				case "agent.identity.get":
					return json.RawMessage(`{"name":"Coach"}`), nil
				case "agents.files.get":
					if params["name"] == "IDENTITY.md" {
						b, _ := json.Marshal(map[string]any{"workspace": wsDir})
						return b, nil
					}
					return json.RawMessage(`{"file":{"content":"Friendly.","hash":"h1"}}`), nil
				case "agents.update", "agents.files.set":
					return json.RawMessage(`{}`), nil
				default:
					t.Fatalf("unexpected %s", method)
					return nil, nil
				}
			}
			return call, func() { closes++ }, nil
		},
	}, func(*http.Request) string { return "gw" })

	// GET uses 2 RPCs over 1 connection.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/g/gw/workspace/agent-profile", nil))
	if rec.Code != 200 || opens != 1 || closes != 1 || len(methods) != 2 {
		t.Fatalf("GET: code=%d opens=%d closes=%d methods=%v", rec.Code, opens, closes, methods)
	}

	// POST with avatar + name + preferredName uses 4 RPCs over 1 connection.
	opens, closes, methods = 0, 0, nil
	pngBytes := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0x00}
	body, _ := json.Marshal(map[string]any{
		"name":          "Pip",
		"preferredName": "Jo",
		"avatarPng":     base64.StdEncoding.EncodeToString(pngBytes),
	})
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/g/gw/workspace/agent-profile", bytes.NewReader(body)))
	if rec.Code != 200 || opens != 1 || closes != 1 || len(methods) != 4 {
		t.Fatalf("POST: code=%d opens=%d closes=%d methods=%v body=%s", rec.Code, opens, closes, methods, rec.Body)
	}
}

func TestProfileLogsReasonWhenWorkspaceUnmountedOrRPCFails(t *testing.T) {
	t.Run("unmounted workspace skips RPC dial and logs warning", func(t *testing.T) {
		var logs bytes.Buffer
		opens := 0
		handler := NewWorkspaceAgentProfileHandler(AgentProfileDeps{
			LocalGatewayID: func() string { return "gw" },
			UsersRoot:      func() string { return t.TempDir() },
			Logger:         logging.NewLoggerWithWriters("gateway-edge", logging.LevelDebug, &logs, &logs),
			AuthorizeOwner: func(context.Context, string, string) (AutomationOwnerOutcome, error) {
				return AutomationOwnerOutcome{Kind: "authorized", Slug: "hollybuilds", GatewayID: "gw"}, nil
			},
			OpenRPC: func(context.Context) (openclawrpc.LocalRPCCaller, func(), error) {
				opens++
				return nil, nil, errors.New("should not dial")
			},
		}, func(*http.Request) string { return "gw" })

		pngBytes := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0x00}
		body, _ := json.Marshal(map[string]any{
			"name":      "Holly",
			"avatarPng": base64.StdEncoding.EncodeToString(pngBytes),
		})
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/g/gw/workspace/agent-profile", bytes.NewReader(body)))
		if rec.Code != http.StatusServiceUnavailable || opens != 0 {
			t.Fatalf("code=%d opens=%d", rec.Code, opens)
		}
		if !strings.Contains(logs.String(), "workspace directory is not mounted") {
			t.Fatalf("expected unmounted workspace warning in logs, got %s", logs.String())
		}
	})

	t.Run("RPC failure logs reason", func(t *testing.T) {
		var logs bytes.Buffer
		handler := NewWorkspaceAgentProfileHandler(AgentProfileDeps{
			LocalGatewayID: func() string { return "gw" },
			Logger:         logging.NewLoggerWithWriters("gateway-edge", logging.LevelDebug, &logs, &logs),
			AuthorizeOwner: func(context.Context, string, string) (AutomationOwnerOutcome, error) {
				return AutomationOwnerOutcome{Kind: "authorized", Slug: "santaclaus", GatewayID: "gw"}, nil
			},
			CallRPC: func(_ context.Context, method string, _ map[string]any) (json.RawMessage, error) {
				return nil, errors.New("rpc-timeout after 23s (" + method + ")")
			},
		}, func(*http.Request) string { return "gw" })

		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/g/gw/workspace/agent-profile", strings.NewReader(`{"name":"Claus"}`)))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("code=%d", rec.Code)
		}
		if !strings.Contains(logs.String(), "OpenClaw agents.update failed") {
			t.Fatalf("expected agents.update failure warning in logs, got %s", logs.String())
		}
	})
}
