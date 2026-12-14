package fleetbroker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
)

func snapshotFixture() (*mockFleetStore, middleware.BoundTenant) {
	slug, name := "alice", "app1"
	store := &mockFleetStore{
		users: map[string]*platformstate.PlatformUserRecord{
			"u1": {UID: "u1", Slug: &slug, Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: "gw1"}, OpenClaw: platformstate.UserOpenClawState{Status: "complete"}, Revision: "1"},
		},
		roots:       map[string]*platformstate.GatewayRoot{"gw1": {GatewayID: "gw1", GatewayClass: "shared", DesiredStatus: "running", LatestRelease: 1, DesiredRelease: 1}},
		assignments: map[string][]platformstate.GatewayAssignment{"gw1": {{GatewayID: "gw1", UID: "u1", Slug: slug, Epoch: 2, State: "serving"}}},
		projects:    map[string][]platformstate.WorkspaceProject{slug: {{ProjectSlug: name, WorkspaceSlug: slug, GiteaRepoName: &name}}},
		fleet:       map[string]*platformstate.FleetRegistryRecord{"gw1": {GatewayID: "gw1", Kubernetes: map[string]any{"status": "ready", "totalPods": 1, "readyPods": 1, "observedAt": 1000000, "pods": []any{map[string]any{"uid": "p1", "name": "octogee-gateway-gw1-0"}}}}},
	}
	return store, middleware.BoundTenant{Kind: "gateway", GatewayID: "gw1", PodName: "octogee-gateway-gw1-0", PodUID: "p1"}
}

func postFleet(t *testing.T, deps FleetDeps, bound middleware.BoundTenant, path, body string, status int) map[string]any {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	res := httptest.NewRecorder()
	NewHandler(deps).ServeHTTP(res, req.WithContext(middleware.WithBoundTenant(req.Context(), bound)))
	if res.Code != status {
		t.Fatalf("%s: got %d, want %d: %s", path, res.Code, status, res.Body.String())
	}
	var doc map[string]any
	if res.Code != 204 {
		if err := json.Unmarshal(res.Body.Bytes(), &doc); err != nil {
			t.Fatal(err)
		}
	} else if res.Body.Len() != 0 {
		t.Error("204 has body")
	}
	return doc
}

func TestGatewayConsumersReceiveTypedSnapshots(t *testing.T) {
	s, b := snapshotFixture()
	other := "bob"
	s.users["u2"] = &platformstate.PlatformUserRecord{UID: "u2", Slug: &other, Gateway: s.users["u1"].Gateway, OpenClaw: platformstate.UserOpenClawState{Status: "provisioning"}}
	deps := FleetDeps{Store: s}
	roster := postFleet(t, deps, b, "/assigned-users", `{"gatewayId":"gw1","revisionId":"gw1","completeOnly":true}`, 200)
	rows, ok := roster["users"].([]any)
	if !ok || len(rows) != 1 {
		t.Fatalf("complete roster: %v", roster)
	}
	single := postFleet(t, deps, b, "/user-snapshot", `{"uid":"u1"}`, 200)
	for _, raw := range []any{rows[0], single["user"]} {
		u, ok := raw.(map[string]any)
		if !ok {
			t.Fatalf("missing snapshot %v", raw)
		}
		if _, ok := u["planInputs"].(map[string]any); !ok {
			t.Error("missing planInputs")
		}
		if v, ok := u["contextTemplateKey"].(string); !ok || v == "" {
			t.Error("missing template")
		}
		if _, ok := u["persona"]; !ok {
			t.Error("missing persona")
		}
		if u["gatewayId"] != "gw1" || u["status"] != "complete" || u["slug"] != "alice" || u["uid"] != "u1" {
			t.Errorf("checkpoint owner absent: %v", u)
		}
		if u["projects"].([]any)[0].(map[string]any)["giteaRepoName"] != "app1" {
			t.Error("invalid restore repository")
		}
		if _, ok := u["channels"].([]any); !ok {
			t.Error("missing channels array")
		}
	}
}

func TestRosterRestoreAndRevision(t *testing.T) {
	s, b := snapshotFixture()
	s.users["u1"].Fences.RestoreFence = map[string]any{}
	deps := FleetDeps{Store: s}
	for _, path := range []string{"/assignment-roster", "/assigned-users", "/assignment-watch"} {
		res := postFleet(t, deps, b, path, `{"revisionId":"gw2"}`, 400)
		if res["error"] != "invalid_revision" || res["gatewayId"] != "gw1" || res["revisionId"] != "gw2" {
			t.Fatalf("unexpected response %v", res)
		}
	}
	res := postFleet(t, deps, b, "/assignment-roster", `{"revisionId":"gw1"}`, 200)
	row := res["assignments"].([]any)[0].(map[string]any)
	if len(row) != 4 || row["restorePending"] != true || row["epoch"] != float64(2) {
		t.Fatal(row)
	}
	b.PodName = "octogee-gateway-gw2-0"
	postFleet(t, deps, b, "/assignment-roster", `{"revisionId":"gw1"}`, 400)
}

func TestWorkspaceCheckpointWriter(t *testing.T) {
	s, b := snapshotFixture()
	deps := FleetDeps{Store: s, Now: func() time.Time { return time.UnixMilli(1000000) }}
	const body = `{"uid":"u1","gatewayId":"gw1","assignmentEpoch":2,"observedAt":999999,"commits":{"workspace":"0123456789012345678901234567890123456789"}}`
	postFleet(t, deps, b, "/workspace-checkpoint", body, 204)
	cp := s.users["u1"].WorkspaceCheckpoint
	if cp["gatewayId"] != "gw1" || cp["commits"] == nil {
		t.Fatalf("bad checkpoint %v", cp)
	}
	for _, tc := range []struct{ body, reason string }{
		{strings.Replace(body, "999999", "900000", 1), "report_stale"},
		{strings.Replace(body, `"assignmentEpoch":2`, `"assignmentEpoch":1`, 1), "assignment_not_owned"},
	} {
		if res := postFleet(t, deps, b, "/workspace-checkpoint", tc.body, 409); res["reason"] != tc.reason {
			t.Fatal(res)
		}
	}
	postFleet(t, deps, b, "/workspace-checkpoint", strings.Replace(body, "workspace", "invalid", 1), 400)
	b.PodUID = "other"
	if res := postFleet(t, deps, b, "/workspace-checkpoint", body, 409); res["reason"] != "kubernetes_writer_mismatch" {
		t.Fatal(res)
	}
}

func TestScheduleCheckpointScope(t *testing.T) {
	s, b := snapshotFixture()
	deps := FleetDeps{Store: s, Now: func() time.Time { return time.UnixMilli(1000000) }}
	const body = `{"uid":"u1","assignmentEpoch":2,"observedAt":999999,"snapshot":{"version":1,"operationId":"op","agentIds":["octogee-alice-coach"],"jobs":[],"scratch":[]}}`
	postFleet(t, deps, b, "/schedule-checkpoint", body, 204)
	if s.users["u1"].ScheduleCheckpoint["snapshot"] == nil {
		t.Fatal("missing snapshot")
	}
	if res := postFleet(t, deps, b, "/schedule-checkpoint", strings.Replace(body, "alice", "bob", 1), 409); res["reason"] != "foreign_schedules" {
		t.Fatal(res)
	}
	s.assignments["gw1"][0].State = "quiescing"
	if res := postFleet(t, deps, b, "/schedule-checkpoint", body, 409); res["reason"] != "assignment_not_serving" {
		t.Fatal(res)
	}
}

type concurrentSnapshots struct {
	*mockFleetStore
	rows                []platformstate.PlatformUserRecord
	active, peak, count atomic.Int64
	unblock             chan struct{}
}

func (s *concurrentSnapshots) ListUsersByGateway(context.Context, string) ([]platformstate.PlatformUserRecord, error) {
	return slices.Clone(s.rows), nil
}
func (s *concurrentSnapshots) ListWorkspaceProjects(ctx context.Context, slug string) ([]platformstate.WorkspaceProject, error) {
	n := s.active.Add(1)
	defer s.active.Add(-1)
	for peak := s.peak.Load(); n > peak && !s.peak.CompareAndSwap(peak, n); peak = s.peak.Load() {
	}
	if s.count.Add(1) == 8 {
		close(s.unblock)
	}
	select {
	case <-s.unblock:
		return nil, nil
	case <-time.After(time.Second):
		return nil, errors.New("users not concurrent")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestAssignedUsersBoundedOrderedAndPolicy(t *testing.T) {
	s, b := snapshotFixture()
	store := &concurrentSnapshots{mockFleetStore: s, unblock: make(chan struct{})}
	for i := range 20 {
		slug := fmt.Sprintf("builder%d", i)
		store.rows = append(store.rows, platformstate.PlatformUserRecord{UID: slug, Slug: &slug, Gateway: s.users["u1"].Gateway})
	}
	deps := FleetDeps{Store: store, ReadRuntimePolicies: func(_ context.Context, uids []string) (map[string]RuntimePolicy, error) {
		policies := map[string]RuntimePolicy{}
		for _, uid := range uids {
			pol := DefaultRuntimePolicy()
			pol.ContextTemplateKey = uid
			policies[uid] = pol
		}
		return policies, nil
	}}
	out := postFleet(t, deps, b, "/assigned-users", "{}", 200)
	if store.count.Load() != 20 || store.peak.Load() != 8 {
		t.Fatalf("project reads=%d, peak parallelism=%d", store.count.Load(), store.peak.Load())
	}
	for i, v := range out["users"].([]any) {
		row := v.(map[string]any)
		if row["uid"] != store.rows[i].UID || row["contextTemplateKey"] != store.rows[i].UID {
			t.Fatal(row)
		}
	}
	deps.ReadRuntimePolicies = func(context.Context, []string) (map[string]RuntimePolicy, error) { return nil, nil }
	if got := postFleet(t, deps, b, "/assigned-users", "{}", 503); got["error"] != "runtime_model_policy_unavailable" {
		t.Fatal(got)
	}
}

func TestWriterClaimCannotReplaceActiveWriter(t *testing.T) {
	s, b := snapshotFixture()
	size, uid := 8, "u1"
	root := s.roots[b.GatewayID]
	root.GatewayClass = "isolated"
	root.OwnerUID = &uid
	root.Allocation = &platformstate.IsolatedGatewayAllocation{Kind: "disposable-builder", ClaimedByUID: uid, EphemeralHomeGiB: &size}
	b.OwnerUID = uid
	deps := FleetDeps{Store: s}
	postFleet(t, deps, b, "/ephemeral-writer/claim", "{}", 204)
	postFleet(t, deps, b, "/ephemeral-writer/claim", "{}", 204)
	b.PodUID = "p2"
	postFleet(t, deps, b, "/ephemeral-writer/claim", "{}", 409)
}

func TestSnapshotPolicyWarnings(t *testing.T) {
	for _, tc := range []struct {
		err    error
		phase  string
		status any
	}{
		{&RuntimePolicyError{Phase: "callback", Status: 502}, "callback", float64(502)},
		{errors.New("private-callback-detail"), "lookup", nil},
		{nil, "validate", float64(200)},
	} {
		store, bound := snapshotFixture()
		var logs bytes.Buffer
		deps := FleetDeps{Store: store, Logger: servicelogger.New("test", servicelogger.WithWriter(&logs)), ReadRuntimePolicies: func(context.Context, []string) (map[string]RuntimePolicy, error) { return nil, tc.err }}
		got := postFleet(t, deps, bound, "/assigned-users", "{}", 503)
		var entry map[string]any
		if got["error"] != "runtime_model_policy_unavailable" || json.Unmarshal(logs.Bytes(), &entry) != nil || entry["phase"] != tc.phase || entry["status"] != tc.status {
			t.Fatalf("response=%v warning=%s", got, logs.String())
		}
		for _, private := range []string{"private-callback-detail", "u1", "gw1", "alice"} {
			if strings.Contains(logs.String(), private) {
				t.Errorf("unexpected identifier in warning: %s", logs.String())
			}
		}
	}
}
