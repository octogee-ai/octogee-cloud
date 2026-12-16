package internalroutes

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestOwnerAutomationTextLimitsCountCharactersAsTypeScript(t *testing.T) {
	h := NewInternalOwnerAutomationsHandler(OwnerAutomationDeps{
		Authorize: func(_ context.Context, _, _, _, agentID string) (OwnerAutomationAuthOutcome, error) {
			return OwnerAutomationAuthOutcome{Kind: "authorized", Tenant: OwnerAutomationTenant{
				Slug: "alice", AgentID: agentID, OwnerMattermostUserID: "aaaaaaaaaaaaaaaaaaaaaaaaaa", CoachChannelID: "bbbbbbbbbbbbbbbbbbbbbbbbbb",
			}}, nil
		},
		CallRPC: func(_ context.Context, method string, params map[string]any) (json.RawMessage, error) {
			switch method {
			case "cron.list":
				return json.RawMessage(`{"total":0,"offset":0,"limit":200,"hasMore":false,"nextOffset":null,"snapshotRevision":"rev1","jobs":[]}`), nil
			case "cron.add":
				return json.Marshal(map[string]any{"created": true, "job": map[string]any{
					"id": "job-1", "declarationKey": params["declarationKey"], "agentId": params["agentId"], "name": params["name"],
					"displayName": params["displayName"], "enabled": true, "sessionTarget": "isolated", "schedule": params["schedule"],
					"payload": params["payload"], "owner": params["owner"], "scheduledToolPolicy": params["scheduledToolPolicy"], "delivery": params["delivery"],
				}})
			default:
				return json.RawMessage(`{}`), nil
			}
		},
	})
	for _, tc := range []struct {
		name, automation, prompt string
		code                     int
	}{
		{"a 100 character accented name and a 4000 character CJK prompt", strings.Repeat("é", 100), strings.Repeat("あ", 4000), http.StatusOK},
		{"a 101 character accented name", strings.Repeat("é", 101), "Summarize updates", http.StatusBadRequest},
		{"a 4001 character CJK prompt", "Daily Brief", strings.Repeat("あ", 4001), http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, _ := json.Marshal(map[string]any{"agentId": "octogee-alice-coach", "requestContext": map[string]any{}, "action": "save", "params": map[string]any{
				"key": "daily", "name": tc.automation, "schedule": map[string]any{"expr": "0 9 * * *", "tz": "UTC"}, "prompt": tc.prompt,
			}})
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(string(body))))
			if rec.Code != tc.code {
				t.Fatalf("save = %d %s, want %d", rec.Code, rec.Body, tc.code)
			}
		})
	}
}
