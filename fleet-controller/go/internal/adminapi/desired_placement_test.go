package adminapi

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestPostgresDesiredPlacementGeneration(t *testing.T) {
	db := postgresAdminFixture(t)
	handler := NewServer(ServerDeps{Store: db, Identity: stubIdentity(VerifiedIdentity{OwnerID: "operator:fixture", Operator: true, OperatorOnly: true}, nil), Now: func() time.Time { return time.UnixMilli(900000) }}).Handler()
	for _, step := range []struct {
		name, uid, body string
		want            int
	}{
		{"accepts a new generation", "u1", `{"desiredMode":"isolated","sizingProfile":"small","generation":2}`, 202},
		{"replays the same generation", "u1", `{"desiredMode":"isolated","sizingProfile":"small","generation":2}`, 200},
		{"refuses a different spec at the committed generation", "u1", `{"desiredMode":"shared","generation":2}`, 409},
		{"refuses a stale generation", "u1", `{"desiredMode":"shared","generation":1}`, 409},
		{"refuses an unknown user", "missing", `{"desiredMode":"shared","generation":1}`, 404},
	} {
		r := httptest.NewRequest("PUT", "/api/admin/users/"+step.uid+"/desired-placement", strings.NewReader(step.body))
		r.Header.Set("Authorization", "Bearer fixture")
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != step.want {
			t.Fatalf("%s: status %d want %d: %s", step.name, w.Code, step.want, w.Body.String())
		}
	}
	user, err := db.Users.Get(t.Context(), "u1")
	if err != nil {
		t.Fatal(err)
	}
	desired := readDesiredPlacementFromUser(user)
	if gen, _ := parseJSONNumberInt64(desired["generation"]); gen != 2 || desired["desiredMode"] != "isolated" || desired["sizingProfile"] != "small" || user.ActivationLease["status"] != "requested" {
		t.Fatalf("refused updates changed the committed placement: %v", user.ActivationLease)
	}
}
