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
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type migrationRow struct {
	status   string
	agentIDs []any
	jobs     []any
}

type stagedScheduler struct {
	GatewayRPCClient
	mu                       sync.Mutex
	crash, loseStageResponse bool
	busy                     bool
	rows                     map[string]*migrationRow
	live                     []any
	touched                  []string
}

func (*stagedScheduler) WatchScheduleInventory(ctx context.Context, onChange func(string)) error {
	onChange("connected")
	<-ctx.Done()
	return ctx.Err()
}

func (*stagedScheduler) ConfigGet(context.Context) (ConfigGetResult, error) {
	return ConfigGetResult{Config: map[string]any{"agents": map[string]any{"list": []any{map[string]any{"id": "octogee-alice-coach"}}}}}, nil
}

func (s *stagedScheduler) held() []any {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []any
	for _, id := range slices.Sorted(func(yield func(string) bool) {
		for id := range s.rows {
			if !yield(id) {
				return
			}
		}
	}) {
		if s.rows[id].status == "staged" {
			out = append(out, s.rows[id].agentIDs...)
		}
	}
	return out
}

func (s *stagedScheduler) SchedulerMigration(ctx context.Context, b map[string]any) (map[string]any, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	op, phase := b["operationId"].(string), b["phase"].(string)
	s.mu.Lock()
	row := s.rows[op]
	if phase != "checkpoint" {
		s.touched = append(s.touched, phase+":"+op)
	}
	agentIDs, scoped := b["agentIds"].([]any)
	if !scoped {
		if v, ok := b["agentIds"].([]string); ok {
			for _, id := range v {
				agentIDs = append(agentIDs, id)
			}
			scoped = true
		}
	}
	// OpenClaw rejects every phase except another abort for a terminal abort.
	if row != nil && row.status == "aborted" && phase != "abort" {
		s.mu.Unlock()
		return nil, fmt.Errorf("gateway rpc cron.migration failed: %s", schedulerAbortedOperationMessage)
	}
	switch phase {
	case "abort":
		row.status = "aborted"
	case "stage":
		snapshot := b["snapshot"].(map[string]any)
		s.rows[op] = &migrationRow{status: "staged", agentIDs: agentIDs, jobs: snapshot["jobs"].([]any)}
		if s.loseStageResponse {
			s.mu.Unlock()
			return nil, context.DeadlineExceeded
		}
	case "activate":
		if row == nil && !scoped {
			s.mu.Unlock()
			return nil, errors.New(schedulerMissingOperationMessage)
		}
		if row != nil && row.status == "activated" {
			s.mu.Unlock()
			return map[string]any{"drained": true}, nil
		}
		if s.crash {
			s.mu.Unlock()
			<-ctx.Done()
			return nil, ctx.Err()
		}
		if s.busy {
			s.mu.Unlock()
			return map[string]any{"drained": false}, nil
		}
		row.status = "activated"
		s.live = append(s.live, row.jobs...)
	}
	jobs := slices.Clone(s.live)
	for _, r := range s.rows {
		if r.status == "staged" {
			jobs = append(jobs, r.jobs...)
		}
	}
	s.mu.Unlock()
	return map[string]any{"drained": true, "snapshot": map[string]any{"version": 1, "operationId": op, "agentIds": agentIDs, "jobs": jobs, "scratch": []any{}}}, nil
}

func TestScheduleObserverActivatesStagedRestoreBeforeReporting(t *testing.T) {
	recorded := map[string]any{"id": "job-daily", "agentId": "octogee-alice-coach", "enabled": true}
	setup := func(t *testing.T, rpc *stagedScheduler) (ScheduleObserverDeps, func() (int, int, int, []string)) {
		var mu sync.Mutex
		restores, accepted, acceptedWhileHeld := 0, 0, 0
		var lines []string
		broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			defer mu.Unlock()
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
				accepted++
				if slices.Contains(rpc.held(), any("octogee-alice-coach")) {
					acceptedWhileHeld++
				}
				w.WriteHeader(http.StatusNoContent)
			case "/internal/fleet/schedule-restore":
				restores++
				_ = json.NewEncoder(w).Encode(map[string]any{"snapshot": map[string]any{"version": 1, "operationId": "checkpoint-alice", "agentIds": []any{"octogee-alice-coach"}, "jobs": []any{recorded}, "scratch": []any{}}})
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
		deps := ScheduleObserverDeps{RPC: rpc, Broker: NewProvisionerBroker("gw", "gw", env, broker.Client()), Log: func(line string) {
			mu.Lock()
			defer mu.Unlock()
			lines = append(lines, line)
		}}
		return deps, func() (int, int, int, []string) {
			mu.Lock()
			defer mu.Unlock()
			return restores, accepted, acceptedWhileHeld, slices.Clone(lines)
		}
	}
	waitFor := func(t *testing.T, what string, ok func() bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for !ok() {
			if time.Now().After(deadline) {
				t.Fatal("timed out waiting for", what)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	touched := func(rpc *stagedScheduler, prefix string) []string {
		rpc.mu.Lock()
		defer rpc.mu.Unlock()
		var out []string
		for _, call := range rpc.touched {
			if strings.HasPrefix(call, prefix) || strings.HasSuffix(call, prefix) {
				out = append(out, call)
			}
		}
		return out
	}
	t.Run("lost stage response activates existing jobs without restaging", func(t *testing.T) {
		rpc := &stagedScheduler{loseStageResponse: true, rows: map[string]*migrationRow{}}
		deps, state := setup(t, rpc)
		settled := newSettledOwners()
		for range 3 {
			if err := checkpointGatewaySchedules(t.Context(), deps, "", &settled); err != nil {
				t.Fatal(err)
			}
		}
		restores, accepted, held, _ := state()
		if restores != 1 || accepted != 1 || held != 0 || len(rpc.live) != 1 || len(touched(rpc, "stage:")) != 1 {
			t.Fatal(rpc.touched, rpc.live, restores, accepted, held)
		}
	})
	t.Run("recovers a legacy abort and resumes its busy successor after restart", func(t *testing.T) {
		old := restoreOperationID("u1")
		rpc := &stagedScheduler{busy: true, rows: map[string]*migrationRow{old: {status: "aborted"}}}
		deps, state := setup(t, rpc)
		poll := func(s *settledOwners) {
			t.Helper()
			if err := checkpointGatewaySchedules(t.Context(), deps, "", s); err != nil {
				t.Fatal(err)
			}
		}
		first := newSettledOwners()
		for range 4 {
			poll(&first)
		}
		if _, accepted, _, _ := state(); accepted != 0 || len(rpc.held()) != 1 || len(touched(rpc, "stage:")) != 1 || len(touched(rpc, "abort:")) != 0 || slices.Contains(rpc.touched, "stage:"+old) {
			t.Fatal("must retry activation without publishing staged jobs or reusing a terminal ID", rpc.touched)
		}
		rpc.busy = false
		restarted := newSettledOwners()
		for range 4 {
			poll(&restarted)
		}
		restores, accepted, held, _ := state()
		if len(rpc.live) != 1 || len(rpc.held()) != 0 || restores != 1 || accepted != 1 || held != 0 || rpc.rows[old].status != "aborted" {
			t.Fatal(rpc.touched, rpc.live, restores, accepted, held)
		}
	})
	t.Run("activates a restore a stopped observer left staged, and leaves a handoff alone", func(t *testing.T) {
		rpc := &stagedScheduler{crash: true, rows: map[string]*migrationRow{"handoff-bob": {status: "staged", agentIDs: []any{"octogee-bob-coach"}}}}
		deps, state := setup(t, rpc)
		first := StartGatewayScheduleObserver(context.Background(), deps, 5*time.Millisecond)
		waitFor(t, "the first observer to stall in activate", func() bool { return len(touched(rpc, "activate:restore-")) == 2 })
		first.Close()
		if held := rpc.held(); !slices.Equal(held, []any{"octogee-bob-coach", "octogee-alice-coach"}) {
			t.Fatal(held)
		}
		rpc.mu.Lock()
		rpc.crash = false
		rpc.mu.Unlock()
		second := StartGatewayScheduleObserver(context.Background(), deps, 5*time.Millisecond)
		defer second.Close()
		waitFor(t, "an accepted report", func() bool { _, accepted, _, _ := state(); return accepted > 0 })
		restores, _, acceptedWhileHeld, lines := state()
		rpc.mu.Lock()
		live := slices.Clone(rpc.live)
		rpc.mu.Unlock()
		if len(live) != 1 || restores != 1 || acceptedWhileHeld != 0 || len(touched(rpc, "stage:")) != 1 {
			t.Fatal(live, restores, acceptedWhileHeld, rpc.touched, lines)
		}
		if held := rpc.held(); !slices.Equal(held, []any{"octogee-bob-coach"}) || len(touched(rpc, ":handoff-bob")) != 0 {
			t.Fatal(held, rpc.touched)
		}
	})
	t.Run("reports nothing for an owner while a staged restore does not activate, and reports once it is aborted", func(t *testing.T) {
		rpc := &stagedScheduler{busy: true, rows: map[string]*migrationRow{}}
		sum := restoreOperationID("u1")
		rpc.rows[sum] = &migrationRow{status: "staged", agentIDs: []any{"octogee-alice-coach"}, jobs: []any{recorded}}
		deps, state := setup(t, rpc)
		obs := StartGatewayScheduleObserver(context.Background(), deps, 5*time.Millisecond)
		defer obs.Close()
		waitFor(t, "repeated activation attempts", func() bool { return len(touched(rpc, "activate:")) > 5 })
		_, accepted, _, lines := state()
		unresolved := 0
		for _, line := range lines {
			if strings.Contains(line, "staged restore unresolved for alice") {
				unresolved++
			}
		}
		if accepted != 0 || unresolved != 1 {
			t.Fatal(accepted, lines)
		}
		rpc.mu.Lock()
		rpc.rows[sum].status = "aborted"
		rpc.live = []any{recorded}
		rpc.mu.Unlock()
		waitFor(t, "an accepted report", func() bool { _, accepted, _, _ := state(); return accepted > 0 })
	})
}
