package workspace

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func agentProfileHandlerWithGuidance(guidance string) http.Handler {
	soul := "<!-- octogee:onboarding-personality -->\n## Personality and directions from your human\n\n<!-- source-sha256: " + strings.Repeat("a", 64) + " -->\n\n" + guidance + "\n<!-- /octogee:onboarding-personality -->"
	file, _ := json.Marshal(map[string]any{"file": map[string]any{"content": soul, "hash": "h1"}})
	return NewWorkspaceAgentProfileHandler(AgentProfileDeps{
		LocalGatewayID: func() string { return "gw-1" },
		AuthorizeOwner: func(_ context.Context, gwID, _ string) (AutomationOwnerOutcome, error) {
			return AutomationOwnerOutcome{Kind: "authorized", Slug: "alice", GatewayID: gwID, CoachChannelID: "abcdefghijklmnopqrstuvwxyz"}, nil
		},
		CallRPC: func(_ context.Context, method string, _ map[string]any) (json.RawMessage, error) {
			switch method {
			case "agent.identity.get":
				return json.RawMessage(`{"name":"Octo"}`), nil
			case "agents.files.get":
				return file, nil
			default:
				return json.RawMessage(`{}`), nil
			}
		},
	}, func(*http.Request) string { return "gw-1" })
}

func TestAgentProfileSummaryIsCutAtThreeHundredTwentyCharacters(t *testing.T) {
	for _, tc := range []struct {
		name, guidance, summary string
	}{
		{"200 accented characters", strings.Repeat("é", 200), strings.Repeat("é", 200)},
		{"320 CJK characters", strings.Repeat("あ", 320), strings.Repeat("あ", 320)},
		{"400 accented characters", strings.Repeat("é", 400), strings.Repeat("é", 317) + "…"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/g/gw-1/workspace/agent-profile", nil)
			req.Header.Set("Authorization", "Bearer tok")
			rec := httptest.NewRecorder()
			agentProfileHandlerWithGuidance(tc.guidance).ServeHTTP(rec, req)
			var body struct{ Summary string }
			if err := json.Unmarshal(rec.Body.Bytes(), &body); rec.Code != http.StatusOK || err != nil || body.Summary != tc.summary {
				t.Fatalf("GET agent-profile = %d, summary of %d bytes (replacement character %v), want %d bytes", rec.Code, len(body.Summary), strings.ContainsRune(body.Summary, utf8.RuneError), len(tc.summary))
			}
		})
	}
}

func TestAgentProfileNameLimitCountsCharactersAsTypeScript(t *testing.T) {
	for _, tc := range []struct {
		name, agentName string
		refused         bool
	}{
		{"60 CJK characters", strings.Repeat("あ", 60), false},
		{"61 CJK characters", strings.Repeat("あ", 61), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, _ := json.Marshal(map[string]string{"name": tc.agentName, "preferredName": tc.agentName})
			req := httptest.NewRequest(http.MethodPost, "/api/g/gw-1/workspace/agent-profile", strings.NewReader(string(body)))
			req.Header.Set("Authorization", "Bearer tok")
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			agentProfileHandlerWithGuidance("Calm.").ServeHTTP(rec, req)
			refused := rec.Code == http.StatusBadRequest && strings.Contains(rec.Body.String(), "Invalid agent profile")
			if refused != tc.refused {
				t.Fatalf("POST agent-profile = %d %s, want refused=%v", rec.Code, rec.Body, tc.refused)
			}
		})
	}
}

func TestGitCommitMessageLimitCountsCharactersAsTypeScript(t *testing.T) {
	for _, tc := range []struct {
		name, message string
		code          int
	}{
		{"3000 accented characters", strings.Repeat("é", 3000), http.StatusOK},
		{"5001 accented characters", strings.Repeat("é", 5001), http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			userDir := filepath.Join(root, "alice")
			initTestRepo(t, userDir)
			if err := os.WriteFile(filepath.Join(userDir, "notes.txt"), []byte("updated\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			h := NewWorkspaceGitHandler(GitHandlerDeps{
				LocalGatewayID: func() string { return "gw-1" },
				UsersRoot:      func() string { return root },
				Authorize: func(_ context.Context, req GitAuthRequest) (GitAuthOutcome, error) {
					return GitAuthOutcome{Kind: "authorized", Authorization: &GitAuthorization{
						GatewayID: req.GatewayID, UID: "u-1", Slug: req.Slug, ProjectSlug: req.ProjectSlug,
						CommitAuthor: CommitAuthor{Name: "Alice", Email: "alice@example.invalid"},
						Repository:   CheckoutRepository{Kind: "workspace"},
					}}, nil
				},
			}, func(*http.Request) string { return "gw-1" })
			body, _ := json.Marshal(map[string]string{"slug": "alice", "message": tc.message})
			req := httptest.NewRequest(http.MethodPost, "/git/commit", strings.NewReader(string(body)))
			req.Header.Set("Authorization", "Bearer tok")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.code {
				t.Fatalf("POST /git/commit = %d %s, want %d", rec.Code, rec.Body, tc.code)
			}
		})
	}
}
