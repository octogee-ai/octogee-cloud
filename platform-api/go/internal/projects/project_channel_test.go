package projects

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/publicroutes"
)

type fakeChatChannel struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Type     string `json:"type"`
	DeleteAt int64  `json:"delete_at"`
}

type fakeProjectChat struct {
	mu       sync.Mutex
	channels []*fakeChatChannel
	created  int
}

func (f *fakeProjectChat) named(name string, includeArchived bool) *fakeChatChannel {
	for _, ch := range f.channels {
		if ch.Name == name && (includeArchived || ch.DeleteAt == 0) {
			return ch
		}
	}
	return nil
}

func (f *fakeProjectChat) byID(id string) *fakeChatChannel {
	for _, ch := range f.channels {
		if ch.ID == id {
			return ch
		}
	}
	return nil
}

func (f *fakeProjectChat) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	path := strings.TrimPrefix(r.URL.Path, "/api/v4")
	answer := func(ch *fakeChatChannel) {
		if ch == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(ch)
	}
	switch {
	case r.Method == http.MethodPost && path == "/channels":
		var body fakeChatChannel
		_ = json.NewDecoder(r.Body).Decode(&body)
		if f.named(body.Name, true) != nil {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"id":"store.sql_channel.save_channel.exists.app_error"}`)
			return
		}
		f.created++
		ch := &fakeChatChannel{ID: fmt.Sprintf("created-%d", f.created), Name: body.Name, Type: body.Type}
		f.channels = append(f.channels, ch)
		w.WriteHeader(http.StatusCreated)
		answer(ch)
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/teams/team-1/channels/name/"):
		answer(f.named(strings.TrimPrefix(path, "/teams/team-1/channels/name/"), r.URL.Query().Get("include_deleted") == "true"))
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/restore"):
		ch := f.byID(strings.TrimSuffix(strings.TrimPrefix(path, "/channels/"), "/restore"))
		if ch != nil {
			ch.DeleteAt = 0
		}
		answer(ch)
	case r.Method == http.MethodPut && strings.HasSuffix(path, "/patch"):
		ch := f.byID(strings.TrimSuffix(strings.TrimPrefix(path, "/channels/"), "/patch"))
		var body struct {
			Name string `json:"name"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if ch != nil && body.Name != "" {
			ch.Name = body.Name
		}
		answer(ch)
	case r.Method == http.MethodDelete && strings.HasPrefix(path, "/channels/"):
		ch := f.byID(strings.TrimPrefix(path, "/channels/"))
		if ch != nil {
			ch.DeleteAt = 1_800_000_000_000
		}
		answer(ch)
	default:
		w.WriteHeader(http.StatusTeapot)
	}
}

func projectStoreOver(t *testing.T, chat *fakeProjectChat) *PlatformStateProjectsStore {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(chat.serve))
	t.Cleanup(server.Close)
	return &PlatformStateProjectsStore{ChatHost: hosts.NewMattermostChatHost(hosts.ChatHostConfig{BaseURL: server.URL, AdminToken: "admin"})}
}

func TestProjectChannelCreateRefusesALiveChannelOfTheSameName(t *testing.T) {
	for _, kind := range []string{"O", "P"} {
		chat := &fakeProjectChat{channels: []*fakeChatChannel{{ID: "existing", Name: "alice-demo", Type: kind}}}
		id, err := projectStoreOver(t, chat).CreatePrivateChannel(t.Context(), "team-1", "alice-demo", "Demo")
		if err == nil || !strings.Contains(err.Error(), "in use") {
			t.Fatalf("type %s: adopted %q err=%v", kind, id, err)
		}
	}
}

func TestProjectChannelCreateRetiresAnArchivedNameAndCreatesAFreshChannel(t *testing.T) {
	chat := &fakeProjectChat{channels: []*fakeChatChannel{{ID: "archived", Name: "alice-demo", Type: "P", DeleteAt: 1_700_000_000_000}}}
	id, err := projectStoreOver(t, chat).CreatePrivateChannel(t.Context(), "team-1", "alice-demo", "Demo")
	if err != nil || id != "created-1" {
		t.Fatalf("CreatePrivateChannel: id=%q err=%v", id, err)
	}
	old := chat.byID("archived")
	if old.DeleteAt == 0 || !regexp.MustCompile(`^alice-demo-x[0-9a-z]+$`).MatchString(old.Name) {
		t.Fatalf("archived channel left as %+v", old)
	}
	if fresh := chat.byID("created-1"); fresh.Name != "alice-demo" || fresh.Type != "P" || fresh.DeleteAt != 0 {
		t.Fatalf("fresh channel is %+v", fresh)
	}
}

func TestProjectChannelCreateMakesAPrivateChannel(t *testing.T) {
	chat := &fakeProjectChat{}
	id, err := projectStoreOver(t, chat).CreatePrivateChannel(t.Context(), "team-1", "alice-demo", "Demo")
	if err != nil || id != "created-1" || chat.byID(id).Type != "P" {
		t.Fatalf("CreatePrivateChannel: id=%q err=%v channels=%v", id, err, chat.channels)
	}
}

func TestProjectCreateSaysWhenTheChatChannelNameIsInUse(t *testing.T) {
	store := newFakeProjectsStore()
	slug, teamID, ownerUID := "alice", "team1234567890123456789012", "u1"
	store.users["u1"] = &platformstate.PlatformUserRecord{UID: "u1", Slug: &slug, Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: "gw-alice"}}
	store.gateways["gw-alice"] = &platformstate.GatewayRoot{GatewayID: "gw-alice", GatewayClass: "isolated", OwnerUID: &ownerUID, BuilderSlug: &slug}
	store.workspaces[slug] = &platformstate.WorkspaceRecord{Slug: slug, OwnerUID: "u1", MattermostTeamID: &teamID}
	h := NewProjectsHandler(ProjectsDeps{
		Store:           store,
		DeliveryIntents: NewMemoryDeliveryIntentsStore(),
		FeaturePolicy:   publicroutes.NewFeaturePolicy(publicroutes.NewStaticFeatureFlagProvider(nil), time.Second, nil),
		VerifyToken:     testVerifier(map[string]middleware.AuthUser{"tok": {UID: "u1", WorkspaceSlug: "alice"}}),
	})
	for err, want := range map[error]string{
		fmt.Errorf("%w: taken", hosts.ErrChatChannelNameInUse): "chat channel name is in use",
		fmt.Errorf("chat server refused"):                      "could not create chat channel",
	} {
		store.channelErr = err
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"name":"Demo App","slug":"demo"}`))
		req.Header.Set("Authorization", "Bearer tok")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), want) || store.projects["alice:demo"] != nil {
			t.Fatalf("%v: %d %s", err, rec.Code, rec.Body.String())
		}
	}
}
