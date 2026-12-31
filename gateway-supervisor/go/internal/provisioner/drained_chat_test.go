package provisioner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type chatProcess struct {
	mu         sync.Mutex
	connection int64
	running    map[string]bool
	manual     map[string]bool
	keyed      bool
	stuck      string
	broken     string
	hangs      bool
}

var chatAccounts = []string{"chris-coach", "chris-proj-web", "dana-coach"}

func (c *chatProcess) restart() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.connection++
	c.running, c.manual = map[string]bool{}, map[string]bool{}
}

func (c *chatProcess) connectAccounts() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, account := range chatAccounts {
		c.running[account] = !c.manual[account]
	}
}

func (c *chatProcess) start(account string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if account == c.broken {
		return errors.New("account did not start")
	}
	c.running[account], c.manual[account] = true, false
	return nil
}

func (c *chatProcess) stop(ctx context.Context, account string) error {
	c.mu.Lock()
	stuck, hangs := account == c.stuck, c.hangs
	c.mu.Unlock()
	if stuck {
		if hangs {
			<-ctx.Done()
		}
		return errors.New("account did not stop")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.running[account], c.manual[account] = false, true
	return nil
}

func (c *chatProcess) on() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	on := []string{}
	for _, account := range chatAccounts {
		if c.running[account] {
			on = append(on, account)
		}
	}
	return on
}

func (r *controlRPC) ChannelsStatus(context.Context) (any, error) {
	r.record("status")
	r.chat.mu.Lock()
	defer r.chat.mu.Unlock()
	rows, keyed := []any{}, map[string]any{}
	for _, account := range chatAccounts {
		row := map[string]any{"accountId": account, "running": r.chat.running[account]}
		rows, keyed[account] = append(rows, row), row
	}
	if r.chat.keyed {
		return map[string]any{"channelAccounts": map[string]any{"mattermost": keyed}}, nil
	}
	return map[string]any{"channelAccounts": map[string]any{"mattermost": rows}}, nil
}

func (r *controlRPC) ChannelsStatusConnectionGeneration() int64 {
	r.chat.mu.Lock()
	defer r.chat.mu.Unlock()
	return r.chat.connection
}

type chatSource struct {
	*controlHarness
	assignment atomic.Value
	fenced     atomic.Bool
	hangFor    atomic.Value
	onRoster   atomic.Value
}

func newChatSource(t *testing.T) *chatSource {
	s := &chatSource{controlHarness: newControlHarness(t)}
	s.assignment.Store("quiescing")
	s.hangFor.Store("")
	s.onRoster.Store(func() {})
	s.withSharedLifecycle(func(w http.ResponseWriter, r *http.Request) {
		state := s.assignment.Load().(string)
		var body struct{ UID, Slug string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch r.URL.Path {
		case "/internal/gitea/http-token":
			fmt.Fprint(w, `{"username":"chris","token":"t","authorizationHeader":"Bearer t","remoteBaseUrl":"https://git.example.test","expiresAt":4102444800000}`)
		case "/internal/fleet/uid-for-slug":
			switch state {
			case "unavailable":
				w.WriteHeader(http.StatusServiceUnavailable)
			case "moved":
				w.WriteHeader(http.StatusNotFound)
			default:
				fmt.Fprintf(w, `{"uid":"u-%s"}`, body.Slug)
			}
		case "/internal/fleet/assignment-roster":
			if state == "moved" {
				fmt.Fprint(w, `{"assignments":[]}`)
				return
			}
			fmt.Fprintf(w, `{"assignments":[{"uid":"u-chris","state":%q,"epoch":1},{"uid":"u-dana","state":"serving","epoch":1}]}`, state)
			s.onRoster.Load().(func())()
		case "/internal/fleet/user-snapshot":
			slug := strings.TrimPrefix(body.UID, "u-")
			fmt.Fprintf(w, `{"user":{"uid":%q,"slug":%q,"gatewayId":"gw-a","status":"complete","persona":null,"planInputs":{},"contextTemplateKey":"fixture","runtimeMutationFenced":%t}}`, body.UID, slug, s.fenced.Load())
		default:
			t.Error(r.URL.Path)
			w.WriteHeader(http.StatusForbidden)
		}
	})
	s.write("token", "fixture")
	s.env["FLEET_BROKER_URL"] = s.env["GITEA_ADMIN_BROKER_URL"]
	s.env["OCTOGEE_API_URL"] = s.env["GITEA_ADMIN_BROKER_URL"]
	s.env["OCTOGEE_API_SA_TOKEN_PATH"] = s.dir + "/token"
	s.env["OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH"] = s.dir + "/token"
	s.state.Lifecycle.Broker = NewProvisionerBroker("gw-a", "gw-a", s.state.LookupEnv, &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/internal/fleet/uid-for-slug" {
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				return nil, err
			}
			if strings.Contains(string(raw), fmt.Sprintf("%q", s.hangFor.Load())) {
				<-r.Context().Done()
				return nil, r.Context().Err()
			}
			r.Body = io.NopCloser(bytes.NewReader(raw))
		}
		return http.DefaultTransport.RoundTrip(r)
	})})
	for _, slug := range []string{"chris", "dana"} {
		s.write("customers/"+slug+"/keep", "")
		if err := WriteMountedMarker(s.state.Lifecycle.CustomersDir, slug); err != nil {
			t.Fatal(err)
		}
	}
	s.rpc.chat = &chatProcess{}
	s.rpc.chat.restart()
	s.rpc.chat.connectAccounts()
	return s
}

func (s *chatSource) request(route, migration, slug string, status int) {
	s.t.Helper()
	if got, body := s.signed(route, map[string]any{"migrationId": migration, "slug": slug, "timeoutMs": 5000}); got != status {
		s.t.Fatalf("%s %s: %d %v", route, migration, got, body)
	}
}

func (s *chatSource) drain(migration, slug string) {
	s.t.Helper()
	s.request("quiesce", migration, slug, http.StatusOK)
}

func (s *chatSource) check() {
	s.t.Helper()
	wait, err := s.state.checkDrainedChat(s.t.Context(), time.Second)
	if err != nil {
		s.t.Error(err)
	}
	wait()
}

func (s *chatSource) restartOpenClaw() {
	s.rpc.chat.restart()
	s.rpc.chat.connectAccounts()
}

func (s *chatSource) wantOn(want ...string) {
	s.t.Helper()
	if got := s.rpc.chat.on(); !slices.Equal(got, want) {
		s.t.Fatalf("chat on for %v, want %v", got, want)
	}
}

func TestDrainedUsersChatStaysOffAcrossRestarts(t *testing.T) {
	for _, keyed := range []bool{false, true} {
		t.Run(fmt.Sprintf("every restart is undone for the drained user only, keyed status %v", keyed), func(t *testing.T) {
			s := newChatSource(t)
			s.rpc.chat.keyed = keyed
			s.drain("mig-a", "chris")
			for range 2 {
				s.restartOpenClaw()
				s.check()
				s.wantOn("dana-coach")
				s.restartOpenClaw()
				s.rpc.chat.mu.Lock()
				s.rpc.chat.connection--
				s.rpc.chat.mu.Unlock()
				s.check()
				s.wantOn("dana-coach")
			}
		})
	}
	t.Run("a check before the accounts connect keeps them from connecting", func(t *testing.T) {
		s := newChatSource(t)
		s.drain("mig-a", "chris")
		s.check()
		s.rpc.chat.restart()
		s.check()
		s.rpc.chat.connectAccounts()
		s.wantOn("dana-coach")
	})
	t.Run("the user stays off after the move committed", func(t *testing.T) {
		s := newChatSource(t)
		s.drain("mig-a", "chris")
		s.assignment.Store("moved")
		s.restartOpenClaw()
		s.check()
		s.wantOn("dana-coach")
	})
	t.Run("a drain that broke off halfway is finished", func(t *testing.T) {
		s := newChatSource(t)
		s.rpc.chat.stuck = "chris-coach"
		s.request("quiesce", "mig-a", "chris", http.StatusInternalServerError)
		s.wantOn("chris-coach", "dana-coach")
		s.rpc.chat.stuck = ""
		s.check()
		s.wantOn("dana-coach")
	})
	t.Run("an account that runs without being configured is stopped", func(t *testing.T) {
		s := newChatSource(t)
		s.drain("mig-a", "chris")
		s.restartOpenClaw()
		s.rpc.unconfigured = "chris-proj-web"
		s.check()
		s.wantOn("dana-coach")
	})
	t.Run("an unreadable assignment changes nothing and is read again", func(t *testing.T) {
		s := newChatSource(t)
		s.drain("mig-a", "chris")
		s.restartOpenClaw()
		s.assignment.Store("unavailable")
		s.check()
		s.wantOn(chatAccounts...)
		s.assignment.Store("quiescing")
		s.check()
		s.wantOn("dana-coach")
	})
}

// This process accepted a turn between the last idle poll and stopping
// Mattermost. The new run only appears once ingress has closed.
type replyDuringStop struct{ *controlRPC }

func (r replyDuringStop) ActiveSessions(ctx context.Context, agent string) ([]GatewaySessionSummary, error) {
	if agent == "octogee-chris-coach" && !slices.Contains(r.chat.on(), "chris-coach") {
		return []GatewaySessionSummary{{Key: "agent:" + agent + ":mattermost:direct:coach", AgentID: agent, HasActiveRun: true}}, nil
	}
	return r.controlRPC.ActiveSessions(ctx, agent)
}

func TestDrainedUsersChatComesBack(t *testing.T) {
	t.Run("a reply admitted as chat stops delays transfer and the source can resume", func(t *testing.T) {
		s := newChatSource(t)
		s.state.RPC = replyDuringStop{s.rpc}
		status, body := s.signed("quiesce", map[string]any{"migrationId": "mig-a", "slug": "chris", "timeoutMs": 20})
		if status != http.StatusOK || body["drained"] != false || body["runningCount"] != float64(1) {
			t.Fatalf("source acknowledged a handoff with a live reply: %d %v", status, body)
		}
		s.wantOn("dana-coach")
		s.request("resume", "mig-a", "chris", http.StatusOK)
		s.wantOn(chatAccounts...)
	})
	t.Run("a pre-drain and a gateway without drained users cost no status request", func(t *testing.T) {
		s := newChatSource(t)
		if status, body := s.signed("quiesce", map[string]any{"migrationId": "mig-a", "slug": "chris", "timeoutMs": 5000, "stopMattermost": false}); status != http.StatusOK {
			t.Fatalf("%d %v", status, body)
		}
		s.restartOpenClaw()
		s.check()
		s.wantOn(chatAccounts...)
		if slices.Contains(s.rpc.recorded(), "status") {
			t.Fatal("polled the gateway without a drained user")
		}
	})
	t.Run("a cancelled move keeps chat on while the assignment still says quiescing", func(t *testing.T) {
		s := newChatSource(t)
		s.drain("mig-a", "chris")
		s.request("resume", "mig-a", "chris", http.StatusOK)
		s.restartOpenClaw()
		s.check()
		s.wantOn(chatAccounts...)
		if slices.Contains(s.rpc.recorded(), "status") {
			t.Fatal("polled the gateway after the drain ended")
		}
	})
	for _, tc := range []struct {
		name string
		fail func(*chatSource)
		on   []string
	}{
		{"the voice step", func(s *chatSource) { s.env["GATEWAY_EDGE_INTERNAL_URL"] = "http://127.0.0.1:1" }, chatAccounts},
		{"one account", func(s *chatSource) { s.rpc.chat.broken = "chris-coach" }, chatAccounts[1:]},
	} {
		t.Run("a resume that fails at "+tc.name+" leaves the rest of the chat on", func(t *testing.T) {
			s := newChatSource(t)
			s.drain("mig-a", "chris")
			tc.fail(s)
			s.request("resume", "mig-a", "chris", http.StatusInternalServerError)
			s.check()
			s.wantOn(tc.on...)
		})
	}
	for name, receipt := range map[string]string{
		"an unreadable receipt":      `{`,
		"a receipt it cannot act on": `{"sourceWorkspaceIdentities":{"migrationId":"mig-a","uid":"u-chris","gatewayId":"gw-a","podUid":"pod","epoch":1}}`,
	} {
		for _, candidate := range []*finalTransferCandidate{nil, {}} {
			t.Run(fmt.Sprintf("a resume refused for %s keeps the drain, final copies enabled %v", name, candidate != nil), func(t *testing.T) {
				s := newChatSource(t)
				s.drain("mig-a", "chris")
				s.state.finalCandidate = candidate
				s.write(".octogee-migration-activation/chris/activation.json", receipt)
				s.request("resume", "mig-a", "chris", http.StatusConflict)
				s.restartOpenClaw()
				s.check()
				s.wantOn("dana-coach")
				s.assignment.Store("serving")
				s.check()
				s.wantOn("dana-coach")
				if err := os.RemoveAll(s.dir + "/.octogee-migration-activation"); err != nil {
					t.Fatal(err)
				}
				s.check()
				s.wantOn(chatAccounts...)
			})
		}
	}
	t.Run("a gateway without the check does not hold a user back", func(t *testing.T) {
		s := newChatSource(t)
		old := s.state.Lifecycle
		s.state.Lifecycle = NewLifecycleService("gw-a", "isolated", s.dir, true, "chris", old.Broker, s.rpc, old.Runtime, s.state.LookupEnv, func(string) {})
		s.drain("mig-a", "chris")
		s.wantOn("dana-coach")
		s.request("resume", "mig-b", "chris", http.StatusOK)
		s.wantOn(chatAccounts...)
	})
	t.Run("a cancelled move keeps chat on when the provisioner restarts", func(t *testing.T) {
		s := newChatSource(t)
		s.drain("mig-a", "chris")
		s.request("resume", "mig-a", "chris", http.StatusOK)
		old := s.state
		s.state = NewMigrationHTTPState("gw-a", old.PublicKey, s.dir, old.Lifecycle, s.rpc, old.Runtime, nil, nil, nil, nil, nil, old.LookupEnv, old.Log)
		s.inBubble(func() {
			ctx, cancel := context.WithTimeout(s.t.Context(), drainedChatInterval+time.Second)
			defer cancel()
			s.state.runDrainedChat(ctx)
		})
		s.wantOn(chatAccounts...)
	})
	t.Run("a check during a resume does not turn chat off again", func(t *testing.T) {
		s := newChatSource(t)
		s.drain("mig-a", "chris")
		s.onVoice = s.check
		s.request("resume", "mig-a", "chris", http.StatusOK)
		s.wantOn(chatAccounts...)
	})
	t.Run("a late resume of an earlier move does not end the drain of the next", func(t *testing.T) {
		s := newChatSource(t)
		s.drain("mig-a", "chris")
		s.request("resume", "mig-a", "chris", http.StatusOK)
		s.drain("mig-b", "chris")
		s.request("resume", "mig-a", "chris", http.StatusOK)
		s.wantOn("dana-coach")
		s.check()
		s.wantOn("dana-coach")
		s.request("resume", "mig-b", "chris", http.StatusOK)
		s.check()
		s.wantOn(chatAccounts...)
	})
	t.Run("a user who serves again after a resume of another move comes back", func(t *testing.T) {
		s := newChatSource(t)
		s.drain("mig-b", "chris")
		s.request("resume", "mig-a", "chris", http.StatusOK)
		s.wantOn("dana-coach")
		s.check()
		s.wantOn("dana-coach")
		s.assignment.Store("serving")
		s.check()
		s.wantOn(chatAccounts...)
	})
	t.Run("a user who serves again before the stop takes effect comes back", func(t *testing.T) {
		s := newChatSource(t)
		s.drain("mig-a", "chris")
		s.restartOpenClaw()
		s.onRoster.Store(func() { s.assignment.Store("serving") })
		s.check()
		s.wantOn("dana-coach")
		s.onRoster.Store(func() {})
		s.check()
		s.wantOn(chatAccounts...)
	})
	t.Run("a serving user under a fence is left alone until it is lifted", func(t *testing.T) {
		s := newChatSource(t)
		s.drain("mig-a", "chris")
		s.assignment.Store("serving")
		s.fenced.Store(true)
		s.check()
		s.wantOn("dana-coach")
		s.fenced.Store(false)
		s.check()
		s.wantOn(chatAccounts...)
	})
	t.Run("a user who left this pod is forgotten", func(t *testing.T) {
		s := newChatSource(t)
		s.drain("mig-a", "chris")
		ClearMountedMarker(s.state.Lifecycle.CustomersDir, "chris")
		s.check()
		if err := WriteMountedMarker(s.state.Lifecycle.CustomersDir, "chris"); err != nil {
			t.Fatal(err)
		}
		s.restartOpenClaw()
		s.check()
		s.wantOn(chatAccounts...)
	})
}

func TestDrainedUsersDoNotHoldUpOthers(t *testing.T) {
	for _, hangs := range []bool{false, true} {
		for _, account := range chatAccounts[:2] {
			t.Run(fmt.Sprintf("%s that does not stop leaves no other account on, hanging %v", account, hangs), func(t *testing.T) {
				s := newChatSource(t)
				s.inBubble(func() {
					s.drain("mig-a", "chris")
					s.restartOpenClaw()
					s.rpc.chat.stuck, s.rpc.chat.hangs = account, hangs
					s.check()
					s.wantOn(account, "dana-coach")
				})
			})
		}
	}
	t.Run("an account that never stops is not asked in every round", func(t *testing.T) {
		s := newChatSource(t)
		s.drain("mig-a", "chris")
		s.restartOpenClaw()
		s.rpc.chat.stuck = "chris-coach"
		for range 50 {
			s.check()
		}
		stops := 0
		for _, call := range s.rpc.recorded() {
			if call == "stop mattermost:chris-coach" {
				stops++
			}
		}
		if stops > 25 {
			t.Fatalf("%d stops in 50 rounds", stops)
		}
	})
	t.Run("a restart during the pause after errors is still undone", func(t *testing.T) {
		s := newChatSource(t)
		s.drain("mig-a", "chris")
		s.restartOpenClaw()
		s.rpc.chat.stuck = "chris-coach"
		for range 10 {
			s.check()
		}
		s.restartOpenClaw()
		s.check()
		s.wantOn("chris-coach", "dana-coach")
	})
	t.Run("the pause after errors grows to 30 seconds and ends with a success", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h, failed := &chatHold{}, errors.New("failed")
			for _, want := range []time.Duration{0, 2, 4, 8, 16, 30, 30} {
				h.settled(failed)
				if got := time.Until(h.retryAt); got != want*time.Second {
					t.Fatalf("pause %v, want %v", got, want*time.Second)
				}
			}
			h.settled(nil)
			h.settled(failed)
			if got := time.Until(h.retryAt); got != 0 {
				t.Fatalf("pause %v after a success", got)
			}
		})
	})
	t.Run("a hanging user delays neither another user nor another user's config change", func(t *testing.T) {
		s := newChatSource(t)
		s.drain("mig-a", "chris")
		s.assignment.Store("moved")
		s.drain("mig-b", "dana")
		s.restartOpenClaw()
		s.rpc.chat.stuck, s.rpc.chat.hangs = "chris-coach", true
		ctx, cancel := context.WithCancel(t.Context())
		var waits []func()
		for range 2 {
			wait, err := s.state.checkDrainedChat(ctx, time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			waits = append(waits, wait)
			deadline := time.Now().Add(10 * time.Second)
			for slices.Contains(s.rpc.chat.on(), "dana-coach") {
				if time.Now().After(deadline) {
					t.Fatalf("still on: %v", s.rpc.chat.on())
				}
				time.Sleep(5 * time.Millisecond)
			}
			dana := s.state.chatHold("dana")
			if err := dana.lock(ctx); err != nil {
				t.Fatal(err)
			}
			dana.unlock()
			if err := s.rpc.chat.start("dana-coach"); err != nil {
				t.Fatal(err)
			}
		}
		if !s.state.Lifecycle.configLock.tryLock() {
			t.Fatal("a stop holds the config lock")
		}
		s.state.Lifecycle.configLock.unlock()
		cancel()
		for _, wait := range waits {
			wait()
		}
	})
	t.Run("a hanging assignment lookup delays only its own user", func(t *testing.T) {
		s := newChatSource(t)
		s.inBubble(func() {
			s.drain("mig-a", "chris")
			s.assignment.Store("moved")
			s.drain("mig-b", "dana")
			s.restartOpenClaw()
			s.hangFor.Store("chris")
			s.check()
			s.wantOn("chris-coach", "chris-proj-web")
		})
	})
	t.Run("a resume waits for a running check and wins", func(t *testing.T) {
		s := newChatSource(t)
		s.inBubble(func() {
			s.drain("mig-a", "chris")
			s.restartOpenClaw()
			s.rpc.chat.stuck, s.rpc.chat.hangs = "chris-coach", true
			var requests sync.WaitGroup
			requests.Go(s.check)
			synctest.Wait()
			s.wantOn("chris-coach", "dana-coach")
			requests.Go(func() {
				if status, body := s.signed("resume", map[string]any{"migrationId": "mig-a", "slug": "chris", "timeoutMs": 5000}); status != http.StatusOK {
					s.t.Errorf("resume: %d %v", status, body)
				}
			})
			synctest.Wait()
			s.wantOn("chris-coach", "dana-coach")
			requests.Wait()
			s.check()
			s.wantOn(chatAccounts...)
		})
	})
}
