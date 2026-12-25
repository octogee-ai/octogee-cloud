package internalroutes

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
)

type pausedReportStore struct {
	*fleetbroker.PlatformStateFleetStore
	pause func()
}

func (s pausedReportStore) Transaction(ctx context.Context, label string, fn func(fleetbroker.FleetBrokerStore) error) error {
	return s.PlatformStateFleetStore.Transaction(ctx, label, func(tx fleetbroker.FleetBrokerStore) error {
		return fn(pausedReportStore{tx.(*fleetbroker.PlatformStateFleetStore), s.pause})
	})
}

func (s pausedReportStore) GetAssignment(ctx context.Context, gateway, uid string) (*platformstate.GatewayAssignment, error) {
	a, err := s.PlatformStateFleetStore.GetAssignment(ctx, gateway, uid)
	s.pause()
	return a, err
}

type reportedRemoval struct {
	*testing.T
	db           *platformstate.Store
	remove       http.Handler
	onRepoDelete func()
}

const (
	reportedCoach   = "octogee-alice-coach"
	reportedProject = "octogee-alice-proj-app-coach"
)

func newReportedRemoval(t *testing.T, recorded, returned bool) *reportedRemoval {
	ctx, db, must := t.Context(), removalStore(t), mustSucceed(t)
	f := &reportedRemoval{T: t, db: db, onRepoDelete: func() {}}
	must(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": "shared-a", "createdAt": 1, "createdBy": "op", "updatedAt": 1, "updatedBy": "op", "latestRelease": 1, "desiredRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
	must(db.FleetRegistry.Create(ctx, map[string]any{"gatewayId": "shared-a", "release": 1, "lifecycle": "serving", "createdAt": 1, "runtime": "cluster", "helm": map[string]any{}, "heartbeat": map[string]any{}, "lastError": map[string]any{}}))
	must(db.Transaction(ctx, platformstate.TransactionOptions{Label: "fixture"}, func(tx *platformstate.Store) error {
		if err := tx.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: "shared-a", UID: "u1", Slug: "alice", Epoch: 2, State: "serving", Source: "onboarding", CreatedAt: 1, UpdatedAt: 1}); err != nil {
			return err
		}
		return tx.Users.SetGatewayMirror(ctx, "u1", map[string]any{"gatewayId": "shared-a", "gatewayAssignedAt": 3}, nil)
	}))
	must(db.Users.AddAgents(ctx, "u1", []string{reportedCoach, reportedProject}))
	if returned {
		must(db.Users.SetFence(ctx, "u1", "pendingNativeSchedulerRetirement", map[string]any{"uid": "u1", "slug": "alice", "sourceGatewayId": "alice-s-12345678", "sharedGatewayId": "shared-a", "returnOperationId": "builder-return", "cutoverCommittedAt": 10, "completedAt": 20}, "absent"))
	}
	if recorded {
		f.report(func() {})
	}
	exists := true
	git, err := hosts.NewGiteaGitHost(hosts.GitHostConfig{APIBaseURL: "https://gitea.test/api/v1", Token: func() string { return "fixture" }, HTTPClient: &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodDelete {
			exists = false
			f.onRepoDelete()
			return projectResponse(204, ""), nil
		}
		if !exists {
			return projectResponse(404, ""), nil
		}
		return projectResponse(200, `{"name":"app","id":8,"owner":{"login":"alice"},"full_name":"alice/app"}`), nil
	})}})
	must(err)
	f.remove = NewPlatformStateAPIHandler(PlatformStateAPIDeps{Store: &FullPlatformStateAdapter{Store: db}, GitHost: git})
	return f
}

func (f *reportedRemoval) report(pause func()) {
	f.Helper()
	anchors := []any{
		map[string]any{"agentId": reportedCoach, "storeId": "11111111-aaaa-bbbb-cccc-dddddddddddd", "schema": "coach"},
		map[string]any{"agentId": reportedProject, "storeId": "22222222-aaaa-bbbb-cccc-dddddddddddd", "schema": "project"},
	}
	body, err := json.Marshal(map[string]any{"gatewayId": "shared-a", "revisionId": "shared-a", "uid": "u1", "slug": "alice", "assignmentEpoch": 2, "assignmentState": "serving", "configuredAgentIds": []string{reportedCoach, reportedProject}, "anchors": anchors})
	if err != nil {
		f.Error(err)
		return
	}
	h := fleetbroker.NewHandler(fleetbroker.FleetDeps{Store: pausedReportStore{&fleetbroker.PlatformStateFleetStore{Store: f.db}, pause}, Now: time.Now})
	req := httptest.NewRequest(http.MethodPost, "/agent-anchors/report", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	pod := middleware.BoundTenant{Kind: "gateway", GatewayID: "shared-a", PodName: "octogee-gateway-shared-a-0", PodUID: "p1"}
	res := httptest.NewRecorder()
	h.ServeHTTP(res, req.WithContext(middleware.WithBoundTenant(f.Context(), pod)))
	if res.Code != http.StatusNoContent {
		f.Errorf("report returned %d %s", res.Code, res.Body)
	}
}

func (f *reportedRemoval) delete() {
	f.Helper()
	if r := productCall(f.remove, "DELETE", "/workspaces/alice/projects/app", ""); r.Code != http.StatusNoContent {
		f.Errorf("removal returned %d %s", r.Code, r.Body)
	}
}

func (f *reportedRemoval) agents() []string {
	f.Helper()
	rows, err := f.db.AgentStores.List(f.Context(), "u1")
	mustSucceed(f.T)(err)
	var ids []string
	for _, row := range rows {
		ids = append(ids, row.AgentID)
	}
	return ids
}

func TestPostgresGatewayReportCannotBringBackADeletedProjectsAgent(t *testing.T) {
	overlaps := map[string]func(*reportedRemoval){
		"report after the removal": func(f *reportedRemoval) {
			f.delete()
			f.report(func() {})
		},
		"removal during the report": func(f *reportedRemoval) {
			f.report(sync.OnceFunc(f.delete))
		},
		"report during the removal": func(f *reportedRemoval) {
			ctx, must := f.Context(), mustSucceed(f.T)
			var blocker pgx.Tx
			f.onRepoDelete = func() {
				var err error
				blocker, err = f.db.Pool().Begin(ctx)
				must(err)
				_, err = blocker.Exec(ctx, "SELECT 1 FROM "+f.db.Schema()+".workspace_projects FOR UPDATE")
				must(err)
			}
			removed, reported := make(chan struct{}), make(chan struct{})
			go func() { defer close(removed); f.delete() }()
			waitForLock(f.T, f.db, 1, func() bool { return false })
			go func() { defer close(reported); f.report(func() {}) }()
			waitForLock(f.T, f.db, 2, func() bool {
				select {
				case <-reported:
					return true
				default:
					return false
				}
			})
			must(blocker.Rollback(ctx))
			<-removed
			<-reported
		},
	}
	for name, overlap := range overlaps {
		for _, recorded := range []bool{false, true} {
			for _, returned := range []bool{false, true} {
				t.Run(name+map[bool]string{true: ", agent known before"}[recorded]+map[bool]string{true: ", user returned from their own computer"}[returned], func(t *testing.T) {
					f := newReportedRemoval(t, recorded, returned)
					overlap(f)
					if got := f.agents(); !slices.Equal(got, []string{reportedCoach}) {
						t.Fatalf("recorded agents: %v", got)
					}
				})
			}
		}
	}
}
