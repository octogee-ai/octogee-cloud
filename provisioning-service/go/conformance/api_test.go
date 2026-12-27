package conformance_test

import (
	"encoding/json"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestCallerBoundaries(t *testing.T) {
	s := start(t, 1)[0]
	for _, tc := range []struct {
		token  string
		status int
		code   string
	}{
		{"", 401, "unauthenticated"}, {"wrong", 401, "unauthenticated"}, {"stranger", 403, "forbidden"}, {"outside", 403, "forbidden"},
	} {
		s.request(t, "GET", list, tc.token, nil, tc.status).problem(t, tc.code)
	}
	uid := "route-access"
	s.request(t, "PUT", user(uid), api, spec(uid), 403).problem(t, "forbidden")
	s.put(t, uid, spec(uid), 201)
	s.request(t, "GET", user(uid), api, nil, 200)
	s.request(t, "POST", user(uid)+"/retry", api, object{}, 403).problem(t, "forbidden")
	s.request(t, "DELETE", user(uid), api, object{"sourceRevision": "1"}, 403).problem(t, "forbidden")
	s.request(t, "PUT", keyPath(uid), writer, keyBody(publicKey('A')), 403).problem(t, "forbidden")
}

func TestRefusedWriteDoesNotConsumeOtherCallersQuota(t *testing.T) {
	s := start(t, 1, "PROVISIONING_CALLER_REQUESTS_PER_MINUTE=2")[0]
	for range 2 {
		s.get(t, list)
	}
	r := s.request(t, "PUT", user("limited"), writer, spec("limited"), 429)
	r.problem(t, "rate-limited")
	if n, err := strconv.Atoi(r.header.Get("Retry-After")); err != nil || n <= 0 {
		t.Fatal("missing positive Retry-After")
	}
	s.request(t, "GET", user("limited"), api, nil, 404).problem(t, "not-found")
	s.request(t, "GET", list, api, nil, 200)
	s.request(t, "GET", list, api, nil, 429).problem(t, "rate-limited")
	for _, path := range []string{"/healthz", "/readyz"} {
		s.request(t, "GET", path, "", nil, 200)
	}
	metrics := s.request(t, "GET", "/metrics", "", nil, 200)
	for _, name := range []string{"provisioning_work", "provisioning_oldest_due_seconds", "provisioning_generation_lag_seconds", "provisioning_lease_expired_total"} {
		if !strings.Contains(string(metrics.data), name) {
			t.Errorf("missing metric %s", name)
		}
	}
}

func TestReadyFilterExcludesPendingWork(t *testing.T) {
	s := start(t, 1, "PROVISIONING_FAKE_HOST_DELAY_MS=600000")[0]
	// The fake host is deliberately blocked beyond the graceful drain window.
	t.Cleanup(func() { _ = s.crash() })
	s.put(t, "pending", spec("pending"), 201)
	if pending := s.get(t, list+"?ready=false").Items; len(pending) != 1 || pending[0].UID != "pending" {
		t.Fatal("pending provisioning not listed")
	}
	if ready := s.get(t, list+"?ready=true").Items; len(ready) != 0 {
		t.Fatal("ready list included pending provisioning")
	}
}

func TestProvisioningContract(t *testing.T) {
	s := start(t, 1)[0]
	t.Run("outputs and credential delivery", func(t *testing.T) {
		uid := "outputs"
		body := spec(uid)
		body["spec"].(object)["git"].(object)["repositories"] = []string{"workspace", "project-coaches"}
		created := s.put(t, uid, body, 201)
		if created.UID != uid || created.Generation != 1.0 || version(t, created) == 0 {
			t.Fatalf("creation: %v", created)
		}
		state := s.ready(t, uid, 1)
		for _, name := range []string{"ChatReady", "GitReady", "CredentialsIssued", "Ready"} {
			c := state.condition(t, name)
			if c.Status != "True" || c.Reason != "Converged" {
				t.Errorf("%s: %v", name, c)
			}
		}
		if state.Status.Work.State != "idle" {
			t.Error("work still active")
		}
		out := state.Status.Outputs
		if out.Chat.UserID == "" || out.Chat.TeamID == "" || out.Chat.Channels.General == "" {
			t.Error("missing chat identity")
		}
		repos := out.Git.Repositories
		if len(repos) != 3 {
			t.Errorf("repositories: %v", repos)
		}
		for _, name := range []string{"workspace", "system-config", "project-coaches"} {
			repo := repos[name]
			if repo.CloneURL == "" || repo.SSHURL == "" {
				t.Errorf("missing repository output for %s", name)
			}
		}
		names := out.Credentials
		if len(names) != 2 || !slices.Contains(names, "user-chat-token") || !slices.Contains(names, "agent-chat-token") {
			t.Error("missing credential references")
		}
		var events struct {
			Items []struct {
				Generation int
				Result     string
				Steps      []json.RawMessage
			}
		}
		check(t, json.Unmarshal(s.request(t, "GET", user(uid)+"/events", writer, nil, 200).data, &events))
		if len(events.Items) == 0 || events.Items[0].Steps == nil || events.Items[0].Generation != 1 || events.Items[0].Result != "succeeded" {
			t.Fatalf("events: %+v", events)
		}
		path := "/v1/users/outputs/credentials/"
		for _, token := range []string{api, writer} {
			r := s.request(t, "GET", path+"user-chat-token", token, nil, 200)
			b := r.body(t)
			val, _ := b["value"].(string)
			if _, ok := b["version"].(float64); !ok || len(b) != 3 || b["name"] != "user-chat-token" || val == "" || r.header.Get("Cache-Control") != "no-store" {
				t.Error("invalid credential response or cache policy")
			}
		}
		for _, path := range []string{path + "unknown", "/v1/users/missing/credentials/user-chat-token"} {
			s.request(t, "GET", path, api, nil, 404).problem(t, "not-found")
		}
	})
	t.Run("idempotence, conflicts and retries", func(t *testing.T) {
		uid := "revisions"
		body := spec(uid)
		first := s.put(t, uid, body, 201)
		if s.put(t, uid, body, 200).Generation != 1.0 {
			t.Fatal("repeat changed generation")
		}
		settled := s.ready(t, uid, 1)
		again := s.put(t, uid, body, 200)
		if version(t, settled) < version(t, first) || version(t, again) != version(t, settled) || again.Generation != 1.0 {
			t.Fatal("stable request changed resource")
		}
		body["spec"].(object)["agentIds"] = []string{"main", "other"}
		if s.put(t, uid, body, 202).Generation != 2.0 {
			t.Error("changed spec did not advance generation")
		}
		s.ready(t, uid, 2)
		stale := spec("changed")
		stale["expectedResourceVersion"] = settled.ResourceVersion
		s.request(t, "PUT", user(uid), writer, stale, 409).problem(t, "precondition-failed")
		if s.get(t, user(uid)).Spec.Slug != uid {
			t.Error("stale change persisted")
		}
		s.request(t, "POST", user(uid)+"/retry", writer, object{}, 409).problem(t, "not-retryable")
		s.request(t, "POST", user(uid)+"/retry", writer, object{"expectedAttempts": 9}, 409).problem(t, "precondition-failed")
		s.request(t, "POST", user("missing")+"/retry", writer, object{}, 404).problem(t, "not-found")
	})
	t.Run("validation", func(t *testing.T) {
		bad := spec("invalid")
		bad["spec"].(object)["git"].(object)["repositories"] = []string{"unknown"}
		for _, body := range []object{bad, {"sourceRevision": "1", "spec": object{"slug": "invalid"}}} {
			s.request(t, "PUT", user("invalid"), writer, body, 400).problem(t, "invalid-request")
		}
	})
	t.Run("pagination and ready filter", func(t *testing.T) {
		for _, id := range []string{"page-a", "page-b", "page-c"} {
			s.put(t, id, spec(id), 201)
			s.ready(t, id, 1)
		}
		seen := map[string]bool{}
		for token := ""; ; {
			path := list + "?limit=2"
			if token != "" {
				path += "&pageToken=" + url.QueryEscape(token)
			}
			page := s.get(t, path)
			version(t, page)
			items := page.Items
			if len(items) > 2 {
				t.Fatal("page exceeded limit")
			}
			for _, item := range items {
				id := item.UID
				if seen[id] {
					t.Fatalf("duplicate %s", id)
				}
				seen[id] = true
			}
			token = page.NextPageToken
			if token == "" {
				break
			}
			if len(items) == 0 {
				t.Fatal("empty nonterminal page")
			}
		}
		if !seen["page-a"] || !seen["page-b"] || !seen["page-c"] {
			t.Fatalf("missing page: %v", seen)
		}
		ready := s.get(t, list+"?ready=true&limit=500").Items
		if len(ready) == 0 {
			t.Fatal("empty ready list")
		}
		for _, item := range ready {
			if item.condition(t, "Ready").Status != "True" {
				t.Fatal("unready item returned")
			}
		}
	})
}

func publicKey(letter byte) string {
	return "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAI" + strings.Repeat(string(letter), 43) + " gateway-a"
}
func keyPath(uid string) string { return "/v1/users/" + uid + "/git-keys/gw-1%2Fpod-a" }
func keyBody(key string) object { return object{"spec": object{"publicKey": key}} }

func TestGitKeyCustody(t *testing.T) {
	seed := object{}
	for slug, letter := range map[string]byte{"adopt": 'A', "additional": 'B', "unrelated": 'D'} {
		seed[slug] = []object{{"holder": "gw-1/pod-1", "publicKey": publicKey(letter)}}
	}
	encoded, err := json.Marshal(seed)
	check(t, err)
	s := start(t, 1, "PROVISIONING_FAKE_GIT_KEYS="+string(encoded))[0]
	s.request(t, "PUT", keyPath("missing"), api, keyBody(publicKey('A')), 404).problem(t, "not-found")
	for _, tc := range []struct {
		uid  string
		key  byte
		want string
	}{
		{"fresh", 'E', "True"}, {"adopt", 'A', "True"}, {"additional", 'C', "True"}, {"cross-account", 'D', "False"},
	} {
		t.Run(tc.uid, func(t *testing.T) {
			uid := tc.uid
			s.put(t, uid, spec(uid), 201)
			if uid != "fresh" {
				s.ready(t, uid, 1)
			}
			path, body := keyPath(uid), keyBody(publicKey(tc.key))
			key := s.request(t, "PUT", path, api, body, 201).body(t)
			deleted, exists := key["deletionRequestedAt"]
			if !exists || deleted != nil || key["uid"] != uid || key["gatewayId"] != "gw-1" || key["holder"] != "gw-1/pod-a" || key["generation"] != 1.0 || !reflect.DeepEqual(key["spec"], body["spec"]) {
				t.Fatalf("key response: %v", key)
			}
			if uid == "fresh" {
				s.ready(t, uid, 1)
			}
			deadline := time.Now().Add(10 * time.Second)
			for {
				current := s.request(t, "PUT", path, api, body, 200).resource(t)
				c := current.condition(t, "Registered")
				if c.ObservedGeneration == current.Generation && c.Reason != "Pending" {
					if c.Status != tc.want || tc.want == "False" && c.Reason != "GitKeyHeldElsewhere" {
						t.Fatalf("registration: %v", c)
					}
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("registration pending: %v", c)
				}
				time.Sleep(100 * time.Millisecond)
			}
			if uid == "fresh" {
				s.request(t, "DELETE", path, api, nil, 202)
			}
		})
	}
}
