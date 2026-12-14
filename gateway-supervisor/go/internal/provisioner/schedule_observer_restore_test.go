package provisioner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

type restoreScheduler struct {
	GatewayRPCClient
	conflict, stuck bool
	phases          []string
	staged          map[string]any
	live            []any
}

func (*restoreScheduler) ConfigGet(context.Context) (ConfigGetResult, error) {
	return ConfigGetResult{Config: map[string]any{"agents": map[string]any{"list": []any{map[string]any{"id": "octogee-alice-coach"}}}}}, nil
}

func (s *restoreScheduler) SchedulerMigration(_ context.Context, b map[string]any) (map[string]any, error) {
	phase := b["phase"].(string)
	if _, scoped := b["agentIds"]; phase == "activate" && !scoped {
		return nil, errors.New("Cron migration requires an exact nonempty agentIds scope")
	}
	s.phases = append(s.phases, phase)
	switch phase {
	case "stage":
		if s.conflict {
			return nil, errors.New("Cron migration target job conflict")
		}
		s.staged = b["snapshot"].(map[string]any)
	case "activate":
		if s.stuck {
			return map[string]any{"drained": false}, nil
		}
		s.live = s.staged["jobs"].([]any)
	}
	return map[string]any{"drained": true, "snapshot": map[string]any{"version": 1, "operationId": b["operationId"], "agentIds": b["agentIds"], "jobs": s.live, "scratch": []any{}}}, nil
}

func TestScheduleObserverRestoresRecordedSchedules(t *testing.T) {
	recorded := map[string]any{"id": "job-daily", "agentId": "octogee-alice-coach", "enabled": true, "state": map[string]any{"nextRunAtMs": float64(1)}}
	setup := func(t *testing.T) (*restoreScheduler, ScheduleObserverDeps, *[]string, *int) {
		restores := 0
		broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			switch r.URL.Path {
			case "/internal/fleet/assignment-roster":
				fmt.Fprint(w, `{"assignments":[{"uid":"u1","epoch":2,"state":"serving"}]}`)
			case "/internal/fleet/assigned-users":
				fmt.Fprint(w, `{"users":[{"uid":"u1","slug":"alice","gatewayId":"gw","status":"complete","persona":null,"planInputs":{},"contextTemplateKey":"fixture","customerMmUserId":"abcdefghijklmnopqrstuvwxyz"}]}`)
			case "/internal/fleet/schedule-checkpoint":
				if jobs, _ := body["snapshot"].(map[string]any)["jobs"].([]any); len(jobs) == 0 {
					w.WriteHeader(http.StatusConflict)
					fmt.Fprint(w, `{"error":"schedule_checkpoint_writer_conflict","reason":"schedule_checkpoint_missing_jobs"}`)
					return
				}
				w.WriteHeader(http.StatusNoContent)
			case "/internal/fleet/schedule-restore":
				restores++
				if body["uid"] != "u1" || body["assignmentEpoch"] != float64(2) {
					t.Error("restore request", body)
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"snapshot": map[string]any{"version": 1, "operationId": "restore-op", "agentIds": []any{"octogee-alice-coach"}, "jobs": []any{recorded}, "scratch": []any{}}})
			default:
				t.Error("unexpected broker call", r.URL.Path)
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(broker.Close)
		token := filepath.Join(t.TempDir(), "token")
		if err := os.WriteFile(token, []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
		env := func(k string) string {
			switch k {
			case "OCTOGEE_API_SA_TOKEN_PATH", "OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH":
				return token
			case "GATEWAY_EDGE_INTERNAL_URL", "FLEET_BROKER_URL", "OCTOGEE_API_URL":
				return broker.URL
			}
			return ""
		}
		rpc := &restoreScheduler{}
		lines := []string{}
		deps := ScheduleObserverDeps{RPC: rpc, Broker: NewProvisionerBroker("gw", "gw", env, broker.Client()), Log: func(line string) { lines = append(lines, line) }}
		return rpc, deps, &lines, &restores
	}
	logged := func(lines []string, text string) bool {
		for _, line := range lines {
			if strings.Contains(line, text) {
				return true
			}
		}
		return false
	}
	t.Run("stages and activates the recorded schedules, then reports them", func(t *testing.T) {
		rpc, deps, lines, _ := setup(t)
		settled := &settledOwners{owners: map[string]settledCapture{}, logged: map[string]bool{}, resolved: map[string]bool{}}
		if err := checkpointGatewaySchedules(t.Context(), deps, "", settled); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(rpc.phases, []string{"checkpoint", "stage", "activate", "checkpoint"}) || !reflect.DeepEqual(rpc.staged["jobs"], []any{recorded}) {
			t.Fatal(rpc.phases, rpc.staged)
		}
		if !logged(*lines, "restored recorded schedules for alice") || settled.logged["u1"] {
			t.Fatal(*lines)
		}
	})
	t.Run("stages nothing on a conflict and tries again only in a new generation", func(t *testing.T) {
		rpc, deps, lines, restores := setup(t)
		rpc.conflict = true
		settled := &settledOwners{owners: map[string]settledCapture{}, logged: map[string]bool{}, resolved: map[string]bool{}}
		if err := checkpointGatewaySchedules(t.Context(), deps, "", settled); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(rpc.phases, []string{"checkpoint", "stage"}) || !logged(*lines, "schedule restore failed for alice: Cron migration target job conflict") {
			t.Fatal(rpc.phases, *lines)
		}
		settled.owners["u1"] = settledCapture{settled.generation, time.Now().Add(-11 * time.Minute)}
		if err := checkpointGatewaySchedules(t.Context(), deps, "", settled); err != nil {
			t.Fatal(err)
		}
		if *restores != 1 || len(rpc.phases) != 3 {
			t.Fatal("restored twice in one generation", *restores, rpc.phases)
		}
		settled.generation++
		rpc.conflict = false
		if err := checkpointGatewaySchedules(t.Context(), deps, "", settled); err != nil {
			t.Fatal(err)
		}
		if *restores != 2 || rpc.phases[len(rpc.phases)-1] != "checkpoint" || len(rpc.live) != 1 {
			t.Fatal(*restores, rpc.phases)
		}
	})
	t.Run("aborts a staged restore the scheduler cannot activate", func(t *testing.T) {
		rpc, deps, lines, _ := setup(t)
		rpc.stuck = true
		settled := &settledOwners{owners: map[string]settledCapture{}, logged: map[string]bool{}, resolved: map[string]bool{}}
		if err := checkpointGatewaySchedules(t.Context(), deps, "", settled); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(rpc.phases, []string{"checkpoint", "stage", "activate", "abort"}) || !logged(*lines, "scheduler did not activate the recorded schedules") {
			t.Fatal(rpc.phases, *lines)
		}
	})
}
