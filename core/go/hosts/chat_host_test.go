package hosts

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

func chatHostAnswering(t *testing.T, answer http.HandlerFunc) *MattermostChatHost {
	t.Helper()
	server := httptest.NewServer(answer)
	t.Cleanup(server.Close)
	return NewMattermostChatHost(ChatHostConfig{BaseURL: server.URL, AdminToken: "admin-token"})
}

func chatAdminOperations(mm *MattermostChatHost) map[string]func(context.Context) error {
	return map[string]func(context.Context) error{
		"ensure team": func(ctx context.Context) error {
			_, err := mm.EnsureTeam(ctx, ChannelTeamSpec{Name: "example-team", DisplayName: "Example team"})
			return err
		},
		"ensure user": func(ctx context.Context) error {
			_, err := mm.EnsureUser(ctx, ChannelUserSpec{Username: "alice", Email: "alice@example.com"})
			return err
		},
		"ensure bot": func(ctx context.Context) error {
			_, err := mm.EnsureBot(ctx, ChannelBotSpec{Username: "helper"})
			return err
		},
		"ensure channel": func(ctx context.Context) error {
			_, err := mm.EnsureChannel(ctx, ChannelSpec{TeamID: "team-1", Name: "general", DisplayName: "General"})
			return err
		},
		"find user": func(ctx context.Context) error {
			_, err := mm.FindUser(ctx, "alice")
			return err
		},
		"add team member":       func(ctx context.Context) error { return mm.AddTeamMember(ctx, "team-1", "user-1", "") },
		"add channel member":    func(ctx context.Context) error { return mm.AddChannelMember(ctx, "channel-1", "user-1") },
		"remove team member":    func(ctx context.Context) error { return mm.RemoveTeamMember(ctx, "team-1", "user-1") },
		"remove channel member": func(ctx context.Context) error { return mm.RemoveChannelMember(ctx, "channel-1", "user-1") },
		"archive channel": func(ctx context.Context) error {
			_, err := mm.ArchiveChannelByID(ctx, "channel-1")
			return err
		},
		"issue token": func(ctx context.Context) error {
			_, err := mm.IssueToken(ctx, "user-1", "agent")
			return err
		},
		"list tokens": func(ctx context.Context) error {
			_, err := mm.TokenIDs(ctx, "user-1", "agent")
			return err
		},
		"revoke token": func(ctx context.Context) error { return mm.RevokeToken(ctx, "token-1") },
	}
}

func TestChatHostAdminOperationsReportRefusals(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusInternalServerError} {
		mm := chatHostAnswering(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = fmt.Fprintf(w, `{"id":"api.context.permissions.app_error","status_code":%d}`, status)
		})
		for name, operation := range chatAdminOperations(mm) {
			t.Run(fmt.Sprintf("%s answered %d", name, status), func(t *testing.T) {
				if err := operation(t.Context()); err == nil {
					t.Fatalf("%s reported success after the chat server answered %d", name, status)
				}
			})
		}
	}
}

func TestChatHostRefusalCarriesTheStatus(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusInternalServerError} {
		mm := chatHostAnswering(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) })
		for name, operation := range chatAdminOperations(mm) {
			var refused *ChatHostError
			if err := operation(t.Context()); !errors.As(err, &refused) || refused.Status != status {
				t.Errorf("%s answered %d: got %v", name, status, err)
			}
		}
	}
}

func TestChatHostEnsureReusesWhatAlreadyExists(t *testing.T) {
	existing := map[string]string{
		"/api/v4/teams/name/example-team":            `{"id":"team-1","name":"example-team"}`,
		"/api/v4/users/username/alice":               `{"id":"user-1","username":"alice"}`,
		"/api/v4/users/username/helper":              `{"id":"bot-1","username":"helper","is_bot":true}`,
		"/api/v4/teams/team-1/channels/name/general": `{"id":"channel-1","name":"general"}`,
	}
	mm := chatHostAnswering(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"id":"store.sql_channel.save_channel.exists.app_error","status_code":400}`)
			return
		}
		body, ok := existing[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = io.WriteString(w, body)
	})
	ctx := t.Context()
	team, err := mm.EnsureTeam(ctx, ChannelTeamSpec{Name: "example-team", DisplayName: "Example team"})
	if err != nil || team["id"] != "team-1" {
		t.Fatalf("EnsureTeam: team=%v err=%v", team, err)
	}
	user, err := mm.EnsureUser(ctx, ChannelUserSpec{Username: "alice", Email: "alice@example.com"})
	if err != nil || user["id"] != "user-1" {
		t.Fatalf("EnsureUser: user=%v err=%v", user, err)
	}
	bot, err := mm.EnsureBot(ctx, ChannelBotSpec{Username: "helper"})
	if err != nil || bot["id"] != "bot-1" {
		t.Fatalf("EnsureBot: bot=%v err=%v", bot, err)
	}
	channel, err := mm.EnsureChannel(ctx, ChannelSpec{TeamID: "team-1", Name: "general", DisplayName: "General"})
	if err != nil || channel["id"] != "channel-1" {
		t.Fatalf("EnsureChannel: channel=%v err=%v", channel, err)
	}
}

func TestChatHostEnsureChannelRestoresAnArchivedChannel(t *testing.T) {
	mm := chatHostAnswering(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v4/channels":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"id":"store.sql_channel.save_channel.exists.app_error","status_code":400}`)
		case r.Method == http.MethodGet && r.URL.Query().Get("include_deleted") == "true":
			_, _ = io.WriteString(w, `{"id":"channel-1","name":"general","delete_at":1700000000000}`)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v4/channels/channel-1/restore":
			_, _ = io.WriteString(w, `{"id":"channel-1","name":"general","delete_at":0}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	channel, err := mm.EnsureChannel(t.Context(), ChannelSpec{TeamID: "team-1", Name: "general", DisplayName: "General"})
	if err != nil || channel["id"] != "channel-1" {
		t.Fatalf("EnsureChannel: channel=%v err=%v", channel, err)
	}
}

func TestChatHostEnsureReportsARefusedRestoreAndAnUnusableAnswer(t *testing.T) {
	refusedRestore := chatHostAnswering(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Query().Get("include_deleted") == "true" {
			_, _ = io.WriteString(w, `{"id":"channel-1","name":"general","delete_at":1700000000000}`)
			return
		}
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
	if channel, err := refusedRestore.EnsureChannel(t.Context(), ChannelSpec{TeamID: "team-1", Name: "general"}); err == nil {
		t.Fatalf("EnsureChannel reported success after a refused restore: %v", channel)
	}

	for name, body := range map[string]string{"unreadable": "<html>proxy</html>", "without an id": `{"name":"example-team"}`} {
		mm := chatHostAnswering(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, body)
		})
		if team, err := mm.EnsureTeam(t.Context(), ChannelTeamSpec{Name: "example-team"}); err == nil {
			t.Fatalf("EnsureTeam reported success for an answer %s: %v", name, team)
		}
	}
}

func TestChatHostEnsureUserReportsAFailedReactivation(t *testing.T) {
	mm := chatHostAnswering(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v4/users/email/"):
			_, _ = io.WriteString(w, `{"id":"user-1","username":"old-name","delete_at":1700000000000}`)
		case r.Method == http.MethodPut && r.URL.Path == "/api/v4/users/user-1/active":
			w.WriteHeader(http.StatusForbidden)
		case r.Method == http.MethodPut:
			_, _ = io.WriteString(w, `{"id":"user-1"}`)
		case r.Method == http.MethodPost:
			w.WriteHeader(http.StatusBadRequest)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	if user, err := mm.EnsureUser(t.Context(), ChannelUserSpec{Username: "alice", Email: "alice@example.com"}); err == nil {
		t.Fatalf("EnsureUser returned a deactivated account as ensured: %v", user)
	}
}

func TestChatHostEnsureChannelMemberReportsARefusedAdd(t *testing.T) {
	mm := chatHostAnswering(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusForbidden)
	})
	if _, err := mm.EnsureChannelMember(t.Context(), "channel-1", "user-1"); err == nil {
		t.Fatal("EnsureChannelMember reported success after the chat server refused the add")
	}
}

func TestChatHostFindUserSeparatesAbsentFromRefused(t *testing.T) {
	absent := chatHostAnswering(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) })
	if user, err := absent.FindUser(t.Context(), "alice"); err != nil || user != nil {
		t.Fatalf("FindUser for an absent user: user=%v err=%v", user, err)
	}
	if err := absent.SetUserPassword(t.Context(), "alice", "secret"); err == nil || !strings.Contains(err.Error(), "was not found") {
		t.Fatalf("SetUserPassword for an absent user: %v", err)
	}
}

func TestTokenIDsListsOnlyTheDescriptions(t *testing.T) {
	answer := `[{"id":"token-1","description":"agent"},{"id":"token-2","description":"other"},{"id":"token-3","description":"older agent"}]`
	mm := chatHostAnswering(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, answer) })
	if ids, err := mm.TokenIDs(t.Context(), "user-1", "agent", "older agent"); err != nil || strings.Join(ids, " ") != "token-1 token-3" {
		t.Fatalf("listed %v, %v", ids, err)
	}
	answer = `{"tokens":[]}`
	if ids, err := mm.TokenIDs(t.Context(), "user-1", "agent"); err == nil {
		t.Fatalf("accepted an invalid list as %v", ids)
	}
}

func TestEraseReportsEveryRefusalAndKeepsGoing(t *testing.T) {
	var removed []string
	mm := chatHostAnswering(t, func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, "/api/v4/")
		if id == "users/refused" || id == "teams/team" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		removed = append(removed, id)
	})
	err := mm.Erase(t.Context(), ChannelEraseSpec{TeamID: "team", UserIDs: []string{"refused", "bot"}})
	if err == nil || !strings.Contains(err.Error(), "user refused") || !strings.Contains(err.Error(), "team team") {
		t.Fatalf("reported %v", err)
	}
	if !slices.Equal(removed, []string{"users/bot"}) {
		t.Fatalf("removed %v", removed)
	}
}

func TestBotIDFindsOnlyBots(t *testing.T) {
	long := ProjectAgentUsername(strings.Repeat("w", 24), strings.Repeat("p", 40))
	mm := chatHostAnswering(t, func(w http.ResponseWriter, r *http.Request) {
		switch strings.TrimPrefix(r.URL.Path, "/api/v4/users/username/") {
		case "broken":
			w.WriteHeader(http.StatusServiceUnavailable)
		case "found":
			_, _ = io.WriteString(w, `{"id":"bot-found","is_bot":true}`)
		case "person":
			_, _ = io.WriteString(w, `{"id":"person","is_bot":false}`)
		case long:
			w.WriteHeader(http.StatusBadRequest)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	for name, want := range map[string]string{"found": "bot-found", "person": "", "missing": "", long: ""} {
		if id, err := mm.BotID(t.Context(), name); err != nil || id != want {
			t.Errorf("%s is bot %q (%v), want %q", name, id, err, want)
		}
	}
	if _, err := mm.BotID(t.Context(), "broken"); err == nil {
		t.Error("a failed lookup was not reported")
	}
}

func TestProjectAgentNeedsTheCreatorAndTheDescription(t *testing.T) {
	mm := chatHostAnswering(t, func(w http.ResponseWriter, r *http.Request) {
		switch strings.TrimPrefix(r.URL.Path, "/api/v4/") {
		case "users/me":
			_, _ = io.WriteString(w, `{"id":"admin"}`)
		case "bots/agent":
			_, _ = io.WriteString(w, `{"username":"alice-proj-app-coach","owner_id":"admin","description":"Project agent"}`)
		case "bots/older":
			_, _ = io.WriteString(w, `{"username":"alice-proj-app-coach","owner_id":"admin","description":"Octogee project agent for alice/app"}`)
		case "bots/older-neighbor":
			_, _ = io.WriteString(w, `{"username":"alice-proj-b-proj-c-coach","owner_id":"admin","description":"Octogee project agent for alice-proj-b/c"}`)
		case "bots/older-other-project":
			_, _ = io.WriteString(w, `{"username":"alice-proj-app-coach","owner_id":"admin","description":"Octogee project agent for alice/shop"}`)
		case "bots/coach":
			_, _ = io.WriteString(w, `{"owner_id":"admin","description":"Coach for Alice"}`)
		case "bots/imitation":
			_, _ = io.WriteString(w, `{"owner_id":"someone","description":"Project agent"}`)
		case "bots/broken":
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	for id, want := range map[string]bool{"agent": true, "older": true, "older-neighbor": false, "older-other-project": false, "coach": false, "imitation": false, "missing": false} {
		if _, ours, err := mm.ProjectAgent(t.Context(), id, "alice"); err != nil || ours != want {
			t.Errorf("%s is ours: %t (%v), want %t", id, ours, err, want)
		}
	}
	if name, _, err := mm.ProjectAgent(t.Context(), "agent", "alice"); err != nil || name != "alice-proj-app-coach" {
		t.Errorf("username %q, %v", name, err)
	}
	if _, _, err := mm.ProjectAgent(t.Context(), "broken", "alice"); err == nil {
		t.Error("a failed lookup was not reported")
	}
}

func TestIssueTokenRefusesATokenThatCannotBeRevoked(t *testing.T) {
	for _, answer := range []string{`{"token":"fixture"}`, `{"id":"","token":"fixture"}`, `{"id":"token-1"}`} {
		mm := chatHostAnswering(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, answer) })
		if issued, err := mm.IssueToken(t.Context(), "user-1", "agent"); err == nil {
			t.Errorf("accepted %s as %v", answer, issued)
		}
	}
}
