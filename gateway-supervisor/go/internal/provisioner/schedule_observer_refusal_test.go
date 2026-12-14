package provisioner

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type refusalScheduler struct {
	GatewayRPCClient
	calls  atomic.Int64
	events chan func(string)
}

func (s *refusalScheduler) WatchScheduleInventory(ctx context.Context, onChange func(string)) error {
	s.events <- onChange
	<-ctx.Done()
	return ctx.Err()
}

func (*refusalScheduler) ConfigGet(context.Context) (ConfigGetResult, error) {
	return ConfigGetResult{Config: map[string]any{"agents": map[string]any{"list": []any{map[string]any{"id": "octogee-alice-coach"}}}}}, nil
}

func (s *refusalScheduler) SchedulerMigration(_ context.Context, b map[string]any) (map[string]any, error) {
	if _, scoped := b["agentIds"]; b["phase"] == "activate" && !scoped {
		return nil, errors.New("Cron migration requires an exact nonempty agentIds scope")
	}
	s.calls.Add(1)
	return map[string]any{"drained": true, "snapshot": map[string]any{"version": 1, "operationId": b["operationId"], "agentIds": b["agentIds"], "jobs": []any{}, "scratch": []any{}}}, nil
}

func TestScheduleObserverCapturesOnlyAfterSchedulerEvents(t *testing.T) {
	var refuse atomic.Bool
	var reports atomic.Int64
	refuse.Store(true)
	broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/fleet/assignment-roster":
			fmt.Fprint(w, `{"assignments":[{"uid":"u1","epoch":2,"state":"serving"}]}`)
		case "/internal/fleet/assigned-users":
			fmt.Fprint(w, `{"users":[{"uid":"u1","slug":"alice","gatewayId":"gw","status":"complete","persona":null,"planInputs":{},"contextTemplateKey":"fixture","customerMmUserId":"abcdefghijklmnopqrstuvwxyz"}]}`)
		case "/internal/fleet/schedule-checkpoint":
			reports.Add(1)
			if refuse.Load() {
				w.WriteHeader(http.StatusConflict)
				fmt.Fprint(w, `{"error":"schedule_checkpoint_writer_conflict","reason":"schedule_checkpoint_missing_jobs"}`)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case "/internal/fleet/schedule-restore":
			w.WriteHeader(http.StatusConflict)
			fmt.Fprint(w, `{"error":"schedule_restore_refused","reason":"user_fenced"}`)
		default:
			t.Error("unexpected broker call", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer broker.Close()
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
		case "POD_UID":
			return "pod-two"
		}
		return ""
	}
	var mu sync.Mutex
	var lines []string
	rpc := &refusalScheduler{events: make(chan func(string), 4)}
	deps := ScheduleObserverDeps{RPC: rpc, Broker: NewProvisionerBroker("gw", "gw", env, broker.Client()), Log: func(line string) {
		mu.Lock()
		defer mu.Unlock()
		lines = append(lines, line)
	}}
	count := func() int {
		mu.Lock()
		defer mu.Unlock()
		n := 0
		for _, line := range lines {
			if strings.Contains(line, "schedule_checkpoint_missing_jobs") {
				n++
			}
		}
		return n
	}
	waitFor := func(what string, ok func() bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for !ok() {
			if time.Now().After(deadline) {
				t.Fatal("timed out waiting for", what, rpc.calls.Load(), reports.Load(), count())
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	obs := StartGatewayScheduleObserver(context.Background(), deps, 5*time.Millisecond)
	defer obs.Close()
	onChange := <-rpc.events
	onChange("connected")
	waitFor("first refusal", func() bool { return reports.Load() >= 1 && count() == 1 })
	time.Sleep(100 * time.Millisecond)
	if rpc.calls.Load() != 1 || reports.Load() != 1 {
		t.Fatal("audit ticks retried a refused owner", rpc.calls.Load(), reports.Load())
	}
	onChange("cron.inventory.changed")
	waitFor("retry on inventory change", func() bool { return reports.Load() == 2 })
	if count() != 1 {
		t.Fatal(lines)
	}
	refuse.Store(false)
	obs.Wake()
	waitFor("accepted report", func() bool { return reports.Load() == 3 })
	time.Sleep(50 * time.Millisecond)
	if accepted := reports.Load(); accepted != 3 || rpc.calls.Load() != 3 {
		t.Fatal("audit ticks re-captured an unchanged owner", accepted, rpc.calls.Load())
	}
	refuse.Store(true)
	onChange("cron.inventory.changed")
	waitFor("second refusal logged", func() bool { return count() == 2 })
}
