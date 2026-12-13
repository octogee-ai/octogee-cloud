package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
)

func TestConvergeControlUICommands(t *testing.T) {
	const callback = "http://mattermost-callback-router.fixture.svc.cluster.local:3001/internal/mattermost/commands/control-ui"
	for _, ns := range []string{"", " foo", "bad.name", "foo-", "-foo", "other:8000", strings.Repeat("x", 64)} {
		if _, err := convergeControlUICommands(t.Context(), ns, nil, nil); err == nil {
			t.Errorf("accepted namespace %q", ns)
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v4/teams", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `[{"id":"other"},{"id":"db-failed"},{"id":"new"},{"id":"mm-failed"},{"id":"old"},{"id":"ready"}]`)
	})
	mux.HandleFunc("GET /api/v4/commands", func(w http.ResponseWriter, r *http.Request) {
		switch id := r.URL.Query().Get("team_id"); id {
		case "new":
			fmt.Fprint(w, `[{"trigger":"other"}]`)
		case "old":
			fmt.Fprint(w, `[{"id":"stale","trigger":"ui","url":"http://old","method":"P"}]`)
		case "ready":
			fmt.Fprintf(w, `[{"id":"current","trigger":"ui","url":%q,"method":"P"}]`, callback)
		case "mm-failed":
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			t.Errorf("looked up unmanaged team %q", id)
			w.WriteHeader(http.StatusForbidden)
		}
	})
	for pattern, team := range map[string]string{"POST /api/v4/commands": "new", "PUT /api/v4/commands/stale": "old"} {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["trigger"] != "ui" || body["team_id"] != team || body["url"] != callback || body["method"] != "P" || body["display_name"] != "Control UI" || body["auto_complete"] != true {
				t.Errorf("unexpected %s body for %s", r.Method, team)
			}
			fmt.Fprint(w, `{}`)
		})
	}
	mm := httptest.NewServer(mux)
	defer mm.Close()
	host := hosts.NewMattermostChatHost(hosts.ChatHostConfig{BaseURL: mm.URL})
	got, err := convergeControlUICommands(t.Context(), "fixture", host, func(_ context.Context, id string) (*platformstate.WorkspaceRecord, error) {
		switch id {
		case "other":
			return nil, nil
		case "db-failed":
			return nil, errors.New("fixture")
		}
		return &platformstate.WorkspaceRecord{}, nil
	})
	want := servicelogger.Fields{"created": 1, "updated": 1, "present": 1, "skipped": 1, "failed": 2}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("summary %v, err %v", got, err)
	}
}
