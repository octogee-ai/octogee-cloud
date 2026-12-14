package provisioner

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

type refusalScheduler struct {
	GatewayRPCClient
}

func (refusalScheduler) ConfigGet(context.Context) (ConfigGetResult, error) {
	return ConfigGetResult{Config: map[string]any{"agents": map[string]any{"list": []any{map[string]any{"id": "octogee-alice-coach"}}}}}, nil
}

func (refusalScheduler) SchedulerMigration(_ context.Context, b map[string]any) (map[string]any, error) {
	return map[string]any{"drained": true, "snapshot": map[string]any{"version": 1, "operationId": b["operationId"], "agentIds": b["agentIds"], "jobs": []any{}, "scratch": []any{}}}, nil
}

func TestScheduleObserverLogsMissingJobsRefusalOncePerOwner(t *testing.T) {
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
	var lines []string
	deps := ScheduleObserverDeps{RPC: refusalScheduler{}, Broker: NewProvisionerBroker("gw", "gw", env, broker.Client()), Log: func(line string) { lines = append(lines, line) }}
	refused := map[string]bool{}
	ctx := context.Background()
	audit := func() {
		if err := checkpointGatewaySchedules(ctx, deps, "", refused); err != nil {
			t.Fatal(err)
		}
	}
	count := func() int {
		n := 0
		for _, line := range lines {
			if strings.Contains(line, "schedule_checkpoint_missing_jobs") {
				n++
			}
		}
		return n
	}
	audit()
	audit()
	audit()
	if reports.Load() != 3 || count() != 1 {
		t.Fatal(reports.Load(), lines)
	}
	refuse.Store(false)
	audit()
	refuse.Store(true)
	audit()
	if count() != 2 {
		t.Fatal(lines)
	}
}
