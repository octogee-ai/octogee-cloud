package provisioningsync

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

type refusalFixture struct {
	*Sync
	t         *testing.T
	db        *platformstate.Store
	account   platformstate.UserAccountRecord
	specs     int
	onRequest func(w http.ResponseWriter, credential string) bool
}

func newRefusalFixture(t *testing.T) *refusalFixture {
	t.Helper()
	f := &refusalFixture{t: t, db: projectionStore(t), account: platformstate.UserAccountRecord{UID: "u1", Name: "alice", Email: "alice@example.test", CreatedAt: 1000}}
	f.check(f.db.Users.Admit(t.Context(), "u1", platformstate.AdmitUserInput{Slug: "alice", CreatedAt: 1000, ProvisioningStartedAt: 1000}))
	f.check(f.db.UserAccounts.Create(t.Context(), f.account))
	token := t.TempDir() + "/token"
	f.check(os.WriteFile(token, []byte("test"), 0600))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, credential, _ := strings.Cut(r.URL.Path, "/credentials/")
		if f.onRequest != nil && f.onRequest(w, credential) {
			return
		}
		if r.Method == http.MethodPut {
			f.specs++
			var doc object
			_ = json.NewDecoder(r.Body).Decode(&doc)
			_ = json.NewEncoder(w).Encode(object{"uid": "u1", "generation": 1, "spec": doc["spec"]})
			return
		}
		_ = json.NewEncoder(w).Encode(object{"name": credential, "value": "fixture-" + credential, "version": 1})
	}))
	t.Cleanup(srv.Close)
	var err error
	f.Sync, err = New(f.db, map[string]string{"PROVISIONING_SERVICE_URL": "http://provisioning-service:8080", "PROVISIONING_SERVICE_TOKEN_PATH": token, "K8S_NAMESPACE": "fixture"})
	f.check(err)
	f.base = srv.URL
	return f
}

func (f *refusalFixture) check(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *refusalFixture) patch(fields object) {
	f.t.Helper()
	f.check(f.db.Users.Patch(f.t.Context(), "u1", fields, nil))
}

func (f *refusalFixture) provisioned() *resource {
	p := &resource{UID: "u1", Generation: 2, Spec: desired(&f.account, "", nil)}
	p.Status.ObservedGeneration = 2
	p.Status.Conditions = []condition{{Type: "ChatReady", Status: "True"}, {Type: "CredentialsIssued", Status: "True"}}
	c := &p.Status.Outputs.Chat
	c.UserID, c.TeamID, c.AgentBotUserID, c.Channels.General = "caller", "team", "coach", "general"
	return p
}

func (f *refusalFixture) stored() []any {
	f.t.Helper()
	ctx := f.t.Context()
	user, err := f.db.Users.Get(ctx, "u1")
	f.check(err)
	workspace, err := f.db.Workspaces.Get(ctx, "alice")
	f.check(err)
	member, agent, err := f.db.Workspaces.MirrorIdentity(ctx, "u1", "alice")
	f.check(err)
	out := []any{user, workspace, member, agent}
	for _, id := range []string{platformstate.UserMattermostSecretID, platformstate.DefaultAgentMattermostSecretID} {
		secret, err := f.db.Secrets.Get(ctx, "u1", id)
		f.check(err)
		out = append(out, secret)
	}
	return out
}

func TestPostgresProvisioningWritesNoSpecForAUserWhoIsLeavingOrNotAdmitted(t *testing.T) {
	f := newRefusalFixture(t)
	for _, status := range []string{"deletion_scheduled", "erasing"} {
		f.patch(object{"accountLifecycle": object{"status": status, "deletionId": "deletion", "suspendedAt": 1, "eraseAfter": 2}})
		f.check(f.reconcile(t.Context(), "u1", nil))
	}
	f.check(f.db.Users.Create(t.Context(), platformstate.NewUserRecord{UID: "u2", CreatedAt: 1000}))
	f.check(f.reconcile(t.Context(), "u2", nil))
	f.check(f.reconcile(t.Context(), "removed", nil))
	if f.specs != 0 {
		t.Fatalf("wrote %d specs", f.specs)
	}
	f.patch(object{"accountLifecycle": platformstate.Clear})
	f.check(f.reconcile(t.Context(), "u1", nil))
	if f.specs != 1 {
		t.Fatalf("an admitted user got %d specs", f.specs)
	}
}

func TestPostgresProvisioningMirrorWaitsForACompleteCurrentResult(t *testing.T) {
	f := newRefusalFixture(t)
	before := f.stored()
	for name, change := range map[string]func(*resource){
		"chat is not ready":              func(p *resource) { p.Status.Conditions[0].Status = "False" },
		"credentials are not issued":     func(p *resource) { p.Status.Conditions[1].Status = "False" },
		"status describes an older spec": func(p *resource) { p.Status.ObservedGeneration = 1 },
		"the agent has no chat account":  func(p *resource) { p.Status.Outputs.Chat.AgentBotUserID = "" },
	} {
		t.Run(name, func(t *testing.T) {
			p := f.provisioned()
			change(p)
			f.check(f.reconcile(t.Context(), "u1", p))
			if !reflect.DeepEqual(f.stored(), before) {
				t.Fatal("mirrored an incomplete result")
			}
		})
	}
}

func TestPostgresProvisioningMirrorNeverReplacesAnotherChatAccount(t *testing.T) {
	other := "other-account"
	secret := func(id string) platformstate.UserSecret {
		return platformstate.UserSecret{SecretID: id, Kind: platformstate.SecretKindOf(id), PersonalToken: "existing", MattermostUserID: &other}
	}
	for name, hold := range map[string]func(*refusalFixture){
		"the user record names it": func(f *refusalFixture) { f.patch(object{"mattermostUserId": other}) },
		"the user's stored token is for it": func(f *refusalFixture) {
			f.check(f.db.Secrets.Put(f.t.Context(), "u1", secret(platformstate.UserMattermostSecretID)))
		},
		"the agent's stored token is for it": func(f *refusalFixture) {
			f.check(f.db.Secrets.Put(f.t.Context(), "u1", secret(platformstate.DefaultAgentMattermostSecretID)))
		},
		"the agent identity names it": func(f *refusalFixture) {
			f.check(f.db.Workspaces.PutAgentIdentity(f.t.Context(), "u1", other, 1))
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRefusalFixture(t)
			hold(f)
			before := f.stored()
			if err := f.reconcile(t.Context(), "u1", f.provisioned()); !errors.Is(err, errConflict) {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(f.stored(), before) {
				t.Fatal("a refused mirror changed stored records")
			}
		})
	}
}

func TestPostgresProvisioningMirrorRechecksTheUserInsideItsWrite(t *testing.T) {
	for _, tc := range []struct {
		name    string
		change  object
		refusal error
	}{
		{"another writer records a different chat account", object{"mattermostUserId": "other-account"}, errConflict},
		{"the user's deletion is scheduled", object{"accountLifecycle": object{"status": "deletion_scheduled", "deletionId": "deletion", "suspendedAt": 1, "eraseAfter": 2}}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRefusalFixture(t)
			var changed []any
			f.onRequest = func(http.ResponseWriter, string) bool {
				if changed == nil {
					f.patch(tc.change)
					changed = f.stored()
				}
				return false
			}
			if err := f.reconcile(t.Context(), "u1", f.provisioned()); !errors.Is(err, tc.refusal) {
				t.Fatal(err)
			}
			if changed == nil || !reflect.DeepEqual(f.stored(), changed) {
				t.Fatal("wrote over the change made while credentials were read")
			}
		})
	}
}

func TestPostgresProvisioningMirrorWritesNothingWithoutBothCredentials(t *testing.T) {
	f := newRefusalFixture(t)
	before := f.stored()
	redirected := false
	elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { redirected = true }))
	defer elsewhere.Close()
	for name, answer := range map[string]func(http.ResponseWriter){
		"refused":    func(w http.ResponseWriter) { w.WriteHeader(http.StatusForbidden) },
		"redirected": func(w http.ResponseWriter) { w.Header().Set("Location", elsewhere.URL); w.WriteHeader(307) },
		"mislabeled": func(w http.ResponseWriter) {
			_ = json.NewEncoder(w).Encode(object{"name": "user-chat-token", "value": "token", "version": 1})
		},
		"empty": func(w http.ResponseWriter) {
			_ = json.NewEncoder(w).Encode(object{"name": "agent-chat-token", "value": "", "version": 1})
		},
	} {
		t.Run(name, func(t *testing.T) {
			f.onRequest = func(w http.ResponseWriter, credential string) bool {
				if credential != "agent-chat-token" {
					return false
				}
				answer(w)
				return true
			}
			err := f.reconcile(t.Context(), "u1", f.provisioned())
			if err == nil || strings.Contains(err.Error(), "fixture-") {
				t.Fatal(err)
			}
			if redirected || !reflect.DeepEqual(f.stored(), before) {
				t.Fatal("followed a redirect or kept a partial mirror")
			}
		})
	}
	f.onRequest = nil
	f.check(f.reconcile(t.Context(), "u1", f.provisioned()))
	if reflect.DeepEqual(f.stored(), before) {
		t.Fatal("a later complete read was not mirrored")
	}
}

func TestProvisioningReportsRefusalsUntilTheyClear(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"items":[]}`)) }))
	defer srv.Close()
	token := t.TempDir() + "/token"
	if err := os.WriteFile(token, []byte("test"), 0600); err != nil {
		t.Fatal(err)
	}
	s := &Sync{client: srv.Client(), tokenPath: token, base: srv.URL, failures: map[string]object{}, refused: map[string]object{}}
	report := func() (failures, refusals []object) {
		t.Helper()
		out, err := s.ListProvisionings(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		return out["specWriteFailures"].([]object), out["mirrorRefusals"].([]object)
	}
	s.observe("u1", errors.New("token=secret"), 3)
	if failures, refusals := report(); len(refusals) != 0 || len(failures) != 1 || failures[0]["uid"] != "u1" || failures[0]["attempts"] != 3 || strings.Contains(failures[0]["reason"].(string), "secret") {
		t.Fatal(failures, refusals)
	}
	s.observe("u1", errConflict, 4)
	if failures, refusals := report(); len(failures) != 0 || len(refusals) != 1 || refusals[0]["outcome"] != "chat-id-mismatch" {
		t.Fatal(failures, refusals)
	}
	s.observe("u1", nil, 0)
	if failures, refusals := report(); len(failures)+len(refusals) != 0 {
		t.Fatal(failures, refusals)
	}
}
