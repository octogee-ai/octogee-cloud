package provisioner

import (
	"fmt"
	"net/http"
	"slices"
	"sync/atomic"
	"testing"
)

func TestDrainedUsersChatStaysOffAcrossOpenClawRestarts(t *testing.T) {
	everyone := []string{"chris-coach", "chris-proj-web", "dana-coach"}
	onlyDana := []string{"dana-coach"}

	type source struct {
		*controlHarness
		assignment atomic.Value
	}
	setup := func(t *testing.T) *source {
		s := &source{controlHarness: newControlHarness(t)}
		s.assignment.Store("quiescing")
		s.withSharedLifecycle(func(w http.ResponseWriter, r *http.Request) {
			state := s.assignment.Load().(string)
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
					fmt.Fprint(w, `{"uid":"u1"}`)
				}
			case "/internal/fleet/assignment-roster":
				fmt.Fprintf(w, `{"assignments":[{"uid":"u1","state":%q,"epoch":1}]}`, state)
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
		s.state.Lifecycle.Broker = NewProvisionerBroker("gw-a", "gw-a", s.state.LookupEnv, http.DefaultClient)
		s.write("customers/chris/keep", "")
		if err := WriteMountedMarker(s.state.Lifecycle.CustomersDir, "chris"); err != nil {
			t.Fatal(err)
		}
		s.rpc.setRunning(true, everyone...)
		return s
	}
	drain := func(t *testing.T, s *source, stop bool) {
		t.Helper()
		status, body := s.signed("quiesce", map[string]any{"migrationId": "mig-1", "slug": "chris", "timeoutMs": 5000, "stopMattermost": stop})
		if status != http.StatusOK || body["drained"] != true {
			t.Fatalf("%d %v", status, body)
		}
	}
	resume := func(t *testing.T, s *source) {
		t.Helper()
		if status, body := s.signed("resume", map[string]any{"migrationId": "mig-1", "slug": "chris"}); status != http.StatusOK {
			t.Fatalf("%d %v", status, body)
		}
	}
	afterRestart := func(t *testing.T, s *source, want []string) {
		t.Helper()
		s.rpc.setRunning(true, everyone...)
		s.state.stopDrainedChannels(t.Context())
		if got := s.rpc.runningAccounts(); !slices.Equal(got, want) {
			t.Fatalf("running %v, want %v", got, want)
		}
	}

	t.Run("every restart is undone for the drained user only", func(t *testing.T) {
		s := setup(t)
		drain(t, s, true)
		afterRestart(t, s, onlyDana)
		afterRestart(t, s, onlyDana)
	})
	t.Run("the user stays off after the move committed", func(t *testing.T) {
		s := setup(t)
		drain(t, s, true)
		s.assignment.Store("moved")
		afterRestart(t, s, onlyDana)
	})
	t.Run("a drain that keeps chat on holds nothing", func(t *testing.T) {
		s := setup(t)
		drain(t, s, false)
		afterRestart(t, s, everyone)
		if slices.Contains(s.rpc.recorded(), "status") {
			t.Fatal("polled the gateway without a drained user")
		}
	})
	t.Run("a cancelled move keeps chat on while the assignment still says quiescing", func(t *testing.T) {
		s := setup(t)
		drain(t, s, true)
		resume(t, s)
		afterRestart(t, s, everyone)
	})
	t.Run("a resume that overtakes a check wins", func(t *testing.T) {
		s := setup(t)
		drain(t, s, true)
		s.rpc.onStatus = func() { resume(t, s) }
		afterRestart(t, s, everyone)
	})
	t.Run("a user who serves here again is let go", func(t *testing.T) {
		s := setup(t)
		drain(t, s, true)
		s.assignment.Store("serving")
		afterRestart(t, s, everyone)
		s.assignment.Store("quiescing")
		afterRestart(t, s, everyone)
	})
	t.Run("a user who left this pod is let go", func(t *testing.T) {
		s := setup(t)
		drain(t, s, true)
		ClearMountedMarker(s.state.Lifecycle.CustomersDir, "chris")
		afterRestart(t, s, everyone)
		if err := WriteMountedMarker(s.state.Lifecycle.CustomersDir, "chris"); err != nil {
			t.Fatal(err)
		}
		afterRestart(t, s, everyone)
	})
	t.Run("an unreadable assignment is checked again", func(t *testing.T) {
		s := setup(t)
		drain(t, s, true)
		s.assignment.Store("unavailable")
		afterRestart(t, s, everyone)
		s.assignment.Store("quiescing")
		afterRestart(t, s, onlyDana)
	})
}
