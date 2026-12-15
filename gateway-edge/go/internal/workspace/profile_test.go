package workspace

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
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
