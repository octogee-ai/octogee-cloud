package adminapi

import (
	"testing"
	"time"
)

func TestPostgresDesiredPlacementGeneration(t *testing.T) {
	eachServerLifetime(t, checkDesiredPlacementGeneration)
}

func checkDesiredPlacementGeneration(t *testing.T, serve func(*testing.T, ServerDeps) adminSender) {
	db := postgresAdminFixture(t)
	request := serve(t, ServerDeps{Store: db, InternalServiceKey: "fixture", Now: func() time.Time { return time.UnixMilli(900000) }})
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
		if code, out := request("PUT", "/users/"+step.uid+"/desired-placement", step.body); code != step.want {
			t.Fatalf("%s: status %d want %d: %v", step.name, code, step.want, out)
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
