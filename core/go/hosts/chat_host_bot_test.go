package hosts

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

func botHostWith(t *testing.T, existing string, requests *[]string) *MattermostChatHost {
	return chatHostAnswering(t, func(w http.ResponseWriter, r *http.Request) {
		*requests = append(*requests, r.Method+" "+r.URL.Path)
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v4/bots":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"id":"app.user.save.username_exists.app_error"}`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v4/users/username/helper" && existing != "":
			_, _ = io.WriteString(w, existing)
		case r.Method == http.MethodPut && r.URL.Path == "/api/v4/users/user-1/active":
			_, _ = io.WriteString(w, `{"status":"OK"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
}

func TestEnsureBotRefusesToAdoptAUserThatIsNotABot(t *testing.T) {
	var requests []string
	mm := botHostWith(t, `{"id":"user-1","username":"helper","is_bot":false}`, &requests)
	if bot, err := mm.EnsureBot(t.Context(), ChannelBotSpec{Username: "helper"}); err == nil || !strings.Contains(err.Error(), "not a bot") {
		t.Fatalf("EnsureBot adopted a non-bot user: bot=%v err=%v", bot, err)
	}
}

func TestEnsureBotReactivatesARetiredBot(t *testing.T) {
	var requests []string
	mm := botHostWith(t, `{"id":"user-1","username":"helper","is_bot":true,"delete_at":1700000000000}`, &requests)
	bot, err := mm.EnsureBot(t.Context(), ChannelBotSpec{Username: "helper"})
	if err != nil || bot["id"] != "user-1" {
		t.Fatalf("EnsureBot: bot=%v err=%v", bot, err)
	}
	if !strings.Contains(strings.Join(requests, "\n"), "PUT /api/v4/users/user-1/active") {
		t.Fatalf("retired bot was adopted without reactivation: %v", requests)
	}
}

func TestEnsureBotReportsARefusedCreateWhenTheLookupFindsNoID(t *testing.T) {
	var requests []string
	mm := botHostWith(t, `{}`, &requests)
	if bot, err := mm.EnsureBot(t.Context(), ChannelBotSpec{Username: "helper"}); err == nil || !strings.Contains(err.Error(), "400") {
		t.Fatalf("EnsureBot: bot=%v err=%v", bot, err)
	}
}

func TestEnsureBotAdoptsAnActiveBotAsIs(t *testing.T) {
	var requests []string
	mm := botHostWith(t, `{"id":"user-1","username":"helper","is_bot":true,"delete_at":0}`, &requests)
	bot, err := mm.EnsureBot(t.Context(), ChannelBotSpec{Username: "helper"})
	if err != nil || bot["id"] != "user-1" || strings.Contains(strings.Join(requests, "\n"), "/active") {
		t.Fatalf("EnsureBot: bot=%v err=%v requests=%v", bot, err, requests)
	}
}

func TestEnsureBotReportsTheLookupWhenNothingCanBeAdopted(t *testing.T) {
	var requests []string
	mm := botHostWith(t, "", &requests)
	if bot, err := mm.EnsureBot(t.Context(), ChannelBotSpec{Username: "helper"}); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("EnsureBot: bot=%v err=%v", bot, err)
	}
}
