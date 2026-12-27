package internalroutes

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
)

type fakeEnsureChat struct {
	named    map[string]string
	refuse   int
	requests []string
	created  []map[string]any
	winner   func()
}

func (f *fakeEnsureChat) host() *hosts.MattermostChatHost {
	return hosts.NewMattermostChatHost(hosts.ChatHostConfig{BaseURL: "https://chat.test", AdminToken: "admin", HTTPClient: &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
		path := strings.TrimPrefix(r.URL.Path, "/api/v4")
		f.requests = append(f.requests, r.Method+" "+r.URL.RequestURI())
		if r.Method == http.MethodGet {
			if body, ok := f.named[strings.TrimPrefix(r.URL.RequestURI(), "/api/v4")]; ok {
				return projectResponse(200, body), nil
			}
			return projectResponse(404, `{"id":"app.channel.get_by_name.missing.app_error"}`), nil
		}
		if r.Method == http.MethodPost && (path == "/teams" || path == "/channels") {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.created = append(f.created, body)
			if f.winner != nil {
				f.winner()
			}
			if f.refuse != 0 {
				return projectResponse(f.refuse, `{"id":"store.sql_channel.save_channel.exists.app_error"}`), nil
			}
			key := "/teams/name/" + body["name"].(string)
			if path == "/channels" {
				key = "/teams/" + body["team_id"].(string) + "/channels/name/" + body["name"].(string)
			}
			_, live := f.named[key]
			_, archived := f.named[key+"?include_deleted=true"]
			if live || archived {
				return projectResponse(http.StatusBadRequest, `{"id":"store.sql_channel.save_channel.exists.app_error"}`), nil
			}

			body["id"] = strings.Repeat("n", 26)
			body["delete_at"] = 0
			raw, _ := json.Marshal(body)
			return projectResponse(201, string(raw)), nil
		}
		return projectResponse(500, "{}"), nil
	})}})
}

func ensureCall(t *testing.T, chat *fakeEnsureChat, collection, body string) (int, string) {
	t.Helper()
	h := NewPlatformStateAPIHandler(PlatformStateAPIDeps{ChatHost: chat.host()})
	rec := productCall(h, "POST", "/mattermost/"+collection+"/ensure", body)
	out, _ := io.ReadAll(rec.Body)
	return rec.Code, strings.TrimSpace(string(out))
}

func TestMattermostEnsureRejectsInvalidResources(t *testing.T) {
	team := strings.Repeat("t", 26)
	for name, tc := range map[string]struct{ collection, body string }{
		"team without a name":            {"teams", `{"displayName":"Team","type":"O"}`},
		"team with an invalid name":      {"teams", `{"name":"Team Name","displayName":"Team","type":"O"}`},
		"team with a blank display name": {"teams", `{"name":"team","displayName":"  ","type":"O"}`},
		"team with a long display name":  {"teams", `{"name":"team","displayName":"` + strings.Repeat("d", 65) + `","type":"O"}`},
		"team with an unknown type":      {"teams", `{"name":"team","displayName":"Team","type":"P"}`},
		"team without a type":            {"teams", `{"name":"team","displayName":"Team"}`},
		"channel with an unknown type":   {"channels", `{"teamId":"` + team + `","name":"general","displayName":"General","type":"X","purpose":""}`},
		"channel without a type":         {"channels", `{"teamId":"` + team + `","name":"general","displayName":"General","purpose":""}`},
		"channel with an invalid team":   {"channels", `{"teamId":"team-1","name":"general","displayName":"General","type":"O","purpose":""}`},
		"channel without a purpose":      {"channels", `{"teamId":"` + team + `","name":"general","displayName":"General","type":"O"}`},
		"channel with a long purpose":    {"channels", `{"teamId":"` + team + `","name":"general","displayName":"General","type":"O","purpose":"` + strings.Repeat("p", 251) + `"}`},
	} {
		t.Run(name, func(t *testing.T) {
			chat := &fakeEnsureChat{}
			status, body := ensureCall(t, chat, tc.collection, tc.body)
			if status != http.StatusBadRequest || !strings.Contains(body, "invalid_mattermost_resource") || len(chat.requests) != 0 {
				t.Fatalf("status=%d body=%s requests=%v", status, body, chat.requests)
			}
		})
	}
}

func TestMattermostEnsureCreatesWithWhatWasAsked(t *testing.T) {
	team := strings.Repeat("t", 26)
	chat := &fakeEnsureChat{}
	status, body := ensureCall(t, chat, "channels", `{"teamId":"`+team+`","name":"general","displayName":" General ","type":"P","purpose":"Talk here"}`)
	if status != http.StatusOK || body != `{"id":"`+strings.Repeat("n", 26)+`"}` {
		t.Fatalf("status=%d body=%s", status, body)
	}
	if len(chat.created) != 1 || chat.created[0]["purpose"] != "Talk here" || chat.created[0]["type"] != "P" || chat.created[0]["display_name"] != "General" {
		t.Fatalf("created %v", chat.created)
	}

	chat = &fakeEnsureChat{}
	status, body = ensureCall(t, chat, "teams", `{"name":"team","displayName":"Team","type":"I"}`)
	if status != http.StatusOK || body != `{"id":"`+strings.Repeat("n", 26)+`"}` || chat.created[0]["type"] != "I" {
		t.Fatalf("status=%d body=%s created=%v", status, body, chat.created)
	}
}

func TestMattermostEnsureAnswersOnlyTheIDOfWhatExists(t *testing.T) {
	team, channel := strings.Repeat("t", 26), strings.Repeat("c", 26)
	chat := &fakeEnsureChat{named: map[string]string{
		"/teams/" + team + "/channels/name/general": `{"id":"` + channel + `","team_id":"` + team + `","name":"general","type":"O","delete_at":0,"purpose":"old"}`,
	}}
	status, body := ensureCall(t, chat, "channels", `{"teamId":"`+team+`","name":"general","displayName":"General","type":"O","purpose":"new"}`)
	if status != http.StatusOK || body != `{"id":"`+channel+`"}` || len(chat.created) != 0 {
		t.Fatalf("status=%d body=%s created=%v", status, body, chat.created)
	}
}

func TestMattermostEnsureResolvesAConcurrentCreate(t *testing.T) {
	team := strings.Repeat("t", 26)
	for _, refusal := range []int{http.StatusBadRequest, http.StatusConflict} {
		chat := &fakeEnsureChat{refuse: refusal, named: map[string]string{}}
		chat.winner = func() {
			chat.named["/teams/name/team"] = `{"id":"` + team + `","name":"team","type":"I","delete_at":0}`
		}
		status, body := ensureCall(t, chat, "teams", `{"name":"team","displayName":"Team","type":"I"}`)
		if status != http.StatusOK || body != `{"id":"`+team+`"}` || len(chat.created) != 1 {
			t.Fatalf("refused %d: status=%d body=%s requests=%v", refusal, status, body, chat.requests)
		}
	}

	for _, refusal := range []int{http.StatusForbidden, http.StatusInternalServerError} {
		chat := &fakeEnsureChat{refuse: refusal, named: map[string]string{}}
		chat.winner = func() {
			chat.named["/teams/name/team"] = `{"id":"` + team + `","name":"team","type":"I","delete_at":0}`
		}
		status, body := ensureCall(t, chat, "teams", `{"name":"team","displayName":"Team","type":"I"}`)
		if status < 500 || strings.Contains(body, team) {
			t.Fatalf("refused %d: status=%d body=%s", refusal, status, body)
		}
	}
}

func TestMattermostEnsureRefusesAConflictingResource(t *testing.T) {
	team, channel := strings.Repeat("t", 26), strings.Repeat("c", 26)
	for name, tc := range map[string]struct {
		collection, body string
		named            map[string]string
	}{
		"public channel when private was asked": {"channels", `{"teamId":"` + team + `","name":"general","displayName":"General","type":"P","purpose":""}`, map[string]string{
			"/teams/" + team + "/channels/name/general": `{"id":"` + channel + `","team_id":"` + team + `","name":"general","type":"O","delete_at":0}`,
		}},
		"open team when invite only was asked": {"teams", `{"name":"team","displayName":"Team","type":"I"}`, map[string]string{
			"/teams/name/team": `{"id":"` + team + `","name":"team","type":"O","delete_at":0}`,
		}},
		"deleted team": {"teams", `{"name":"team","displayName":"Team","type":"I"}`, map[string]string{
			"/teams/name/team": `{"id":"` + team + `","name":"team","type":"I","delete_at":1700000000000}`,
		}},
	} {
		t.Run(name, func(t *testing.T) {
			chat := &fakeEnsureChat{named: tc.named}
			status, body := ensureCall(t, chat, tc.collection, tc.body)
			if status != http.StatusConflict || !strings.Contains(body, "mattermost_resource_conflict") || len(chat.created) != 0 {
				t.Fatalf("status=%d body=%s created=%v", status, body, chat.created)
			}
		})
	}
}

func TestMattermostEnsureDoesNotRestoreAnArchivedChannel(t *testing.T) {
	team, channel := strings.Repeat("t", 26), strings.Repeat("c", 26)
	chat := &fakeEnsureChat{refuse: http.StatusBadRequest, named: map[string]string{
		"/teams/" + team + "/channels/name/general?include_deleted=true": `{"id":"` + channel + `","team_id":"` + team + `","name":"general","type":"O","delete_at":1700000000000}`,
	}}
	status, body := ensureCall(t, chat, "channels", `{"teamId":"`+team+`","name":"general","displayName":"General","type":"O","purpose":""}`)
	if status < 400 || strings.Contains(body, channel) {
		t.Fatalf("status=%d body=%s", status, body)
	}
	for _, request := range chat.requests {
		if strings.Contains(request, "include_deleted") || strings.Contains(request, "/restore") {
			t.Fatalf("archived channel touched: %v", chat.requests)
		}
	}
}

func TestMattermostEnsureServesOnlyTeamsAndChannels(t *testing.T) {
	for _, collection := range []string{"users", "bots", "commands"} {
		status, body := ensureCall(t, &fakeEnsureChat{}, collection, `{"name":"x"}`)
		if status != http.StatusNotFound {
			t.Fatalf("%s: status=%d body=%s", collection, status, body)
		}
	}
}
