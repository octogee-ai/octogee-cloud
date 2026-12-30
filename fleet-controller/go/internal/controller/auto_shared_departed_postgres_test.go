package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
)

// sharedPairFake holds the agents each gateway has registered. Like the real
// gateway, it refuses an unmount that does not name every agent of the tenant.
// Its target scheduler answers for the agents a request names, served or not.
type sharedPairFake struct {
	source, target                       []string
	targetSchedule                       any
	heldExport, otherCustomers, incoming []string
	jobs, scratch                        []any
	unmounted                            [][]string
	editExport                           func(snapshot map[string]any)

	runningSessions  int
	loseUnmountReply bool
	onUnmount        func()

	readable                         []string
	loseRestoreReply, loseReadRevoke bool
	strayAgent                       string
	// evicted names the gateway that let go of the import after binding its
	// stores. It no longer lists the tenant and refuses a repeated restore.
	evicted string
}

func (p *sharedPairFake) attach(t *testing.T, f *autoSharedFixture) {
	t.Helper()
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	f.d.env = map[string]string{"OPENCLAW_AGENT_STORE_ADMIN_DSN": "postgres://fixture/agent", "OPENCLAW_AGENT_STORE_DSN": "postgres://fixture/agent"}
	f.d.transcriptRead = func(_ context.Context, scope transcriptScope, allow bool, current func() error) error {
		if err := current(); err != nil {
			return err
		}
		if !allow && p.loseReadRevoke {
			return errors.New("connection reset")
		}
		for _, a := range scope.handoff.Anchors {
			p.readable = slices.DeleteFunc(p.readable, func(schema string) bool { return schema == a.Schema })
			if allow {
				p.readable = append(p.readable, a.Schema)
			}
		}
		return nil
	}
	f.d.surge.Transport = registryTransport(func(req *http.Request) (*http.Response, error) {
		var b map[string]any
		check(json.NewDecoder(req.Body).Decode(&b))
		path := strings.Split(req.URL.Path, "/")
		action, onSource := path[1], path[2] == f.from
		out := map[string]any{"migrationId": f.migID, "slug": f.slug}
		status := http.StatusOK
		switch action {
		case "quiesce":
			out["drained"], out["runningCount"] = p.runningSessions == 0, p.runningSessions
		case "scheduler":
			var agents any = p.source
			if !onSource {
				if named, ok := b["agentIds"]; ok {
					p.targetSchedule = named
				}
				agents = p.targetSchedule
			} else if b["phase"] == "export" && p.heldExport != nil {
				agents = p.heldExport
			}
			out["operationId"], out["phase"], out["drained"], out["agentIds"] = b["migrationId"], b["phase"], true, agents
			if b["phase"] == "export" {
				snapshot := map[string]any{"version": 1, "agentIds": agents, "operationId": f.migID, "jobs": p.jobs, "scratch": p.scratch, "retainedJobIds": []string{}}
				if p.editExport != nil {
					p.editExport(snapshot)
				}
				out["snapshot"] = snapshot
			}
		case "flush":
			check(f.db.Users.Patch(ctx, f.uid, map[string]any{"workspaceCheckpoint": map[string]any{"gatewayId": f.from, "assignmentEpoch": f.epoch, "commits": map[string]any{"workspace": f.rev}, "observedAt": f.now.UnixMilli()}}, nil))
			out["ok"], out["systemConfigCommit"] = true, f.rev
		case "durable-rebuild-preflight":
			out["configRevision"], out["skippedSettings"] = f.rev, []any{}
		case "unmount":
			scope := nestedMap(b, "agentStoreErasure")
			ids, _ := scope["agentIds"].([]any)
			for _, id := range p.source {
				if !slices.Contains(ids, any(id)) {
					status = http.StatusInternalServerError
					out = map[string]any{"error": "unmount failed"}
				}
			}
			var removed []string
			for _, id := range ids {
				if slices.Contains(removed, id.(string)) {
					status = http.StatusBadRequest
					out = map[string]any{"error": "invalid Shared user erasure coverage or pod identity"}
				}
				removed = append(removed, id.(string))
			}
			if status == http.StatusOK {
				p.unmounted = append(p.unmounted, removed)
				p.source = nil
				if p.onUnmount != nil {
					p.onUnmount()
				}
				if p.loseUnmountReply {
					p.loseUnmountReply = false
					return nil, errors.New("connection reset")
				}
				out["agentStoreErasure"] = scope
			}
		case "fleet-state":
			if !onSource {
				importing := []string{}
				if path[2] != p.evicted && len(p.target) > 0 {
					importing = append(importing, f.slug)
				}
				out = map[string]any{"gatewayId": path[2], "podUid": f.pods[1].UID, "startedAt": 1, "customers": []string{"neighbor"}, "migratingIn": importing, "status": "ready"}
				break
			}
			customers := append([]string{"neighbor"}, p.otherCustomers...)
			if len(p.source) > 0 {
				customers = append(customers, f.slug)
			}
			out = map[string]any{"gatewayId": f.from, "podUid": f.pods[0].UID, "startedAt": 1, "customers": customers, "migratingIn": append([]string{}, p.incoming...), "status": "ready"}
		case "resume-restore":
			if path[2] == p.evicted {
				status, out = http.StatusConflict, map[string]any{"error": "fresh target restore not confirmed"}
				break
			}
			p.restore(t, f, nestedMap(b, "snapshot"), check)
			if p.loseRestoreReply {
				return nil, errors.New("connection reset")
			}
			out["restored"] = true
		case "verify":
			out["ready"] = true
		case "resume":
			out["resumed"] = true
		default:
			t.Errorf("unexpected gateway action %s", action)
		}
		w := httptest.NewRecorder()
		w.WriteHeader(status)
		check(json.NewEncoder(w).Encode(out))
		return w.Result(), nil
	})
}

// restore mounts the agents that the dispatched snapshot serves and replaces
// the recorded stores with theirs, as the receiving gateway and its broker do.
// An archived project keeps its agent but is not served. A repeated request
// finds the stores bound and changes nothing. strayAgent makes the gateway
// also bind a store for an agent that the source never held.
func (p *sharedPairFake) restore(t *testing.T, f *autoSharedFixture, snapshot map[string]any, check func(error)) {
	t.Helper()
	ctx := t.Context()
	op := f.mustOp(t)
	if nestedMap(op.RestoreAttempt, "freshRuntimeStoreReceipt")["boundAt"] != nil {
		return
	}
	rows, err := f.db.AgentStores.List(ctx, f.uid)
	check(err)
	raw, err := json.Marshal(rows)
	check(err)
	var archived []any
	check(json.Unmarshal(raw, &archived))
	for _, row := range archived {
		delete(row.(map[string]any), "revision")
	}
	unserved, _ := snapshot["archivedProjectIds"].([]any)
	var anchors []any
	next, at := f.epoch+1, f.now.UnixMilli()
	bind := func(agent, schema string) {
		store := platformstate.AgentStoreRecord{Kind: "agent", AgentID: agent, GatewayID: &f.to, AssignmentEpoch: &next, Schema: schema + "_new", StoreID: fmt.Sprintf("22222222-0000-0000-0000-%012d", len(anchors)+1), RecordedAt: at}
		check(f.db.AgentStores.Put(ctx, f.uid, store))
		anchors = append(anchors, map[string]any{"agentId": agent, "schema": store.Schema, "storeId": store.StoreID})
		p.target = append(p.target, agent)
	}
	for _, row := range rows {
		if slices.ContainsFunc(unserved, func(project any) bool { return row.AgentID == projectCoachID(f.slug, project.(string)) }) {
			check(f.db.AgentStores.Delete(ctx, f.uid, row.AgentID))
			continue
		}
		bind(row.AgentID, row.Schema)
	}
	if p.strayAgent != "" {
		bind(p.strayAgent, "agent_stray")
	}
	attempt := maps.Clone(op.RestoreAttempt)
	attempt["freshRuntimeStoreReceipt"] = map[string]any{"podUid": f.pods[1].UID, "anchors": anchors, "state": nil, "auxiliary": []any{}, "sourceAnchors": archived, "roster": p.target, "reservedAt": at, "boundAt": at}
	check(f.db.Journal.PatchOperation(ctx, op.ID, map[string]any{"restoreAttempt": attempt}, opFence(op)))
}

func (f *autoSharedFixture) addWorkspace(t *testing.T) {
	t.Helper()
	if err := f.db.Workspaces.Put(t.Context(), map[string]any{"slug": f.slug, "id": "ws-" + f.slug, "ownerUid": f.uid, "ownerActive": true, "giteaOrgName": f.slug}); err != nil {
		t.Fatal(err)
	}
}

func (f *autoSharedFixture) addProjectRow(t *testing.T, project string) {
	t.Helper()
	f.addWorkspace(t)
	if err := f.db.Workspaces.PutProject(t.Context(), map[string]any{"workspaceSlug": f.slug, "projectSlug": project, "ownerUid": f.uid, "ownerActive": true, "giteaRepoName": project, "visibility": "private", "provisioningState": "active", "agent": map[string]any{"enabled": true}}); err != nil {
		t.Fatal(err)
	}
}

func (f *autoSharedFixture) addProject(t *testing.T, project string) string {
	t.Helper()
	f.addProjectRow(t, project)
	return f.addStore(t, project)
}

func (f *autoSharedFixture) addStore(t *testing.T, project string) string {
	t.Helper()
	id := projectCoachID(f.slug, project)
	rows, err := f.db.AgentStores.List(t.Context(), f.uid)
	if err == nil {
		err = f.db.AgentStores.Put(t.Context(), f.uid, platformstate.AgentStoreRecord{Kind: "agent", AgentID: id, GatewayID: &f.from, AssignmentEpoch: &f.epoch, StoreID: fmt.Sprintf("11111111-0000-0000-0000-%012d", len(rows)+1), Schema: "agent_resil_" + project, RecordedAt: 1})
	}
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// addArchivedProject adds a project that was archived after its agent had
// worked: the agent keeps its store, and no gateway serves it.
func (f *autoSharedFixture) addArchivedProject(t *testing.T, project string) string {
	t.Helper()
	id := f.addProject(t, project)
	row, err := f.db.Workspaces.GetProject(t.Context(), f.slug, project)
	if err == nil {
		err = f.db.Workspaces.PatchProject(t.Context(), f.slug, project, map[string]any{"commercialLifecycleStatus": "archived"}, row.Revision)
	}
	if err != nil {
		t.Fatal(err)
	}
	return id
}

const (
	goneCoach  = "octogee-resil-proj-gone-coach"
	maxIDCoach = "octogee-resil-proj-oldsite123456789-coach"
)

func TestPostgresSharedMoveAfterProjectDeletion(t *testing.T) {
	t.Parallel()
	for name, replyLost := range map[string]bool{"first attempt": false, "unmount reply lost": true} {
		t.Run(name, func(t *testing.T) {
			f := newAutoSharedFixture(t, "quiescing")
			kept := f.addProject(t, "kept")
			live := []string{f.agent, kept}
			held := []string{f.agent, goneCoach, kept, maxIDCoach}
			job := map[string]any{"id": "job-1", "agentId": kept, "name": "weekly report", "enabled": true}
			p := &sharedPairFake{source: held, jobs: []any{job}, scratch: []any{}, loseUnmountReply: replyLost}
			p.attach(t, f)

			want := [][]string{held}
			if replyLost {
				if err := f.d.runOperation(t.Context(), f.mustOp(t)); err == nil {
					t.Fatal("move continued without the unmount reply")
				}
				want = append(want, held)
			}
			if err := f.d.runOperation(t.Context(), f.mustOp(t)); err != nil {
				t.Fatalf("tenant with deleted projects did not move: %v", err)
			}
			op := f.mustOp(t)
			if op.Status != "succeeded" || f.mustUser(t).Gateway.GatewayID != f.to {
				t.Fatalf("status=%s output=%v", op.Status, op.Output)
			}
			if !slices.EqualFunc(p.unmounted, want, slices.Equal) {
				t.Fatalf("source removed %v; want %v", p.unmounted, want)
			}
			if !slices.Equal(p.target, live) {
				t.Fatalf("target holds %v; want %v", p.target, live)
			}
		})
	}
}

// refused runs the move and expects it to stop for reason, leave the source
// mounted and return it to service.
func (p *sharedPairFake) refused(t *testing.T, f *autoSharedFixture, reason string) {
	t.Helper()
	source := slices.Clone(p.source)
	if err := f.d.runOperation(t.Context(), f.mustOp(t)); err == nil || !strings.Contains(err.Error(), reason) {
		t.Fatalf("got %v; want reason %q", err, reason)
	}
	if err := f.d.runOperation(t.Context(), f.mustOp(t)); err != nil {
		t.Fatalf("source did not resume: %v", err)
	}
	if op := f.mustOp(t); op.Status != "failed" || op.SourceRuntimeRecovery["sharedSourceRollback"] != "complete" {
		t.Fatalf("status=%s recovery=%v", op.Status, op.SourceRuntimeRecovery)
	}
	if len(p.unmounted) != 0 || !slices.Equal(p.source, source) || f.mustUser(t).Gateway.GatewayID != f.from {
		t.Fatalf("source changed: unmounted=%v agents=%v", p.unmounted, p.source)
	}
}

// advance runs one step for each phase that the move should reach.
func (f *autoSharedFixture) advance(t *testing.T, phases ...string) {
	t.Helper()
	for _, phase := range phases {
		if err := f.d.durableRebuildStep(t.Context(), f.mustOp(t)); err != nil {
			t.Fatal(err)
		}
		if got := f.mustOp(t).Output["phase"]; got != phase {
			t.Fatalf("phase=%v; want %s", got, phase)
		}
	}
}

func (p *sharedPairFake) refusedUnmount(t *testing.T, f *autoSharedFixture) {
	t.Helper()
	source := slices.Clone(p.source)
	if err := f.d.runOperation(t.Context(), f.mustOp(t)); !errors.Is(err, errRebuildOwner) {
		t.Fatalf("got %v; want %v", err, errRebuildOwner)
	}
	if len(p.unmounted) != 0 || !slices.Equal(p.source, source) || f.mustUser(t).Gateway.GatewayID != f.from {
		t.Fatalf("source changed: unmounted=%v agents=%v", p.unmounted, p.source)
	}
}

func (f *autoSharedFixture) retryable(t *testing.T) {
	t.Helper()
	for id, mounted := range map[string][]string{f.from: {f.slug}, f.to: {"neighbor"}} {
		if err := f.db.FleetRegistry.Patch(t.Context(), id, map[string]any{"heartbeat": map[string]any{"status": "ready", "lastHeartbeatAt": f.now.UnixMilli(), "mountedCustomers": mounted}}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if rec := postSharedRetry(sharedRetryServer(t, f.d), f.opID, ""); rec.Code != http.StatusAccepted {
		t.Fatalf("operator retry returned %d %s", rec.Code, rec.Body)
	}
}

func TestPostgresSharedMoveWithRecreatedProject(t *testing.T) {
	t.Parallel()
	start := func(t *testing.T, phases ...string) (*autoSharedFixture, *sharedPairFake) {
		f := newAutoSharedFixture(t, "quiescing")
		p := &sharedPairFake{source: []string{f.agent, goneCoach}, jobs: []any{}, scratch: []any{}}
		p.attach(t, f)
		f.advance(t, phases...)
		return f, p
	}
	completes := func(t *testing.T, f *autoSharedFixture, p *sharedPairFake) {
		t.Helper()
		if err := f.d.runOperation(t.Context(), f.mustOp(t)); err != nil {
			t.Fatal(err)
		}
		if op := f.mustOp(t); op.Status != "succeeded" || f.mustUser(t).Gateway.GatewayID != f.to {
			t.Fatalf("status=%s output=%v", op.Status, op.Output)
		}
		if len(p.source) != 0 || !slices.Equal(p.target, []string{f.agent}) {
			t.Fatalf("source=%v target=%v", p.source, p.target)
		}
		if project, err := f.db.Workspaces.GetProject(t.Context(), f.slug, "gone"); err != nil || project == nil {
			t.Fatalf("recreated project is missing: %v", err)
		}
	}
	t.Run("project before exclusion starts", func(t *testing.T) {
		f, p := start(t, "saved", "prepared")
		f.addProjectRow(t, "gone")
		p.refused(t, f, "project of departed agent "+goneCoach+" exists again")
	})
	t.Run("agent before exclusion starts", func(t *testing.T) {
		f, p := start(t, "saved", "prepared")
		f.addProject(t, "gone")
		p.refused(t, f, "deleted project agent is registered again")
	})
	t.Run("agent removed before exclusion starts", func(t *testing.T) {
		f := newAutoSharedFixture(t, "quiescing")
		removed := f.addProject(t, "removed")
		p := &sharedPairFake{source: []string{f.agent, goneCoach, removed}, jobs: []any{}, scratch: []any{}}
		p.attach(t, f)
		f.advance(t, "saved", "prepared")
		if err := errors.Join(f.db.AgentStores.Delete(t.Context(), f.uid, removed), f.db.Workspaces.DeleteProject(t.Context(), f.slug, "removed")); err != nil {
			t.Fatal(err)
		}
		p.refused(t, f, "agent "+removed+" was removed after the checkpoint")
		f.retryable(t)
	})
	t.Run("project after exclusion starts", func(t *testing.T) {
		f, p := start(t, "saved", "prepared", "excluding")
		f.addProjectRow(t, "gone")
		completes(t, f, p)
	})
	t.Run("project during the unmount", func(t *testing.T) {
		f, p := start(t, "saved", "prepared", "excluding")
		p.onUnmount = func() { f.addProjectRow(t, "gone") }
		completes(t, f, p)
	})
	t.Run("project after a lost unmount reply", func(t *testing.T) {
		f, p := start(t, "saved", "prepared", "excluding")
		p.loseUnmountReply = true
		if err := f.d.runOperation(t.Context(), f.mustOp(t)); err == nil {
			t.Fatal("move continued without the unmount reply")
		}
		f.addProjectRow(t, "gone")
		completes(t, f, p)
	})
	t.Run("project and agent refused after a lost unmount reply", func(t *testing.T) {
		f, p := start(t, "saved", "prepared", "excluding")
		f.addWorkspace(t)
		p.loseUnmountReply = true
		if err := f.d.runOperation(t.Context(), f.mustOp(t)); err == nil {
			t.Fatal("move continued without the unmount reply")
		}
		recreate := func() error {
			return f.db.Workspaces.ReserveProject(t.Context(), map[string]any{"workspaceSlug": f.slug, "projectSlug": "gone", "ownerUid": f.uid})
		}
		register := func() error { return f.db.Users.RegisterAgents(t.Context(), f.uid, []string{goneCoach}) }
		for _, change := range []func() error{recreate, register} {
			if err := change(); !errors.Is(err, platformstate.ErrUserMoving) {
				t.Fatalf("got %v; want %v", err, platformstate.ErrUserMoving)
			}
		}
		if err := f.d.runOperation(t.Context(), f.mustOp(t)); err != nil {
			t.Fatal(err)
		}
		if op := f.mustOp(t); op.Status != "succeeded" || !slices.Equal(p.target, []string{f.agent}) {
			t.Fatalf("status=%s target=%v", op.Status, p.target)
		}
		if err := errors.Join(recreate(), register()); err != nil {
			t.Fatalf("project was refused after the move: %v", err)
		}
	})
}

func TestPostgresSharedMoveDropsTheRecordOfADeletedProject(t *testing.T) {
	t.Parallel()
	recorded := func(t *testing.T, f *autoSharedFixture) []string {
		t.Helper()
		rows, err := f.db.AgentStores.List(t.Context(), f.uid)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, row := range rows {
			ids = append(ids, row.AgentID)
		}
		return ids
	}
	t.Run("nothing else knows the agent", func(t *testing.T) {
		f := newAutoSharedFixture(t, "quiescing")
		kept := f.addProject(t, "kept")
		f.addStore(t, "gone")
		live := []string{f.agent, kept}
		p := &sharedPairFake{source: live, jobs: []any{}, scratch: []any{}}
		p.attach(t, f)
		if err := f.d.runOperation(t.Context(), f.mustOp(t)); err != nil {
			t.Fatal(err)
		}
		if op := f.mustOp(t); op.Status != "succeeded" || f.mustUser(t).Gateway.GatewayID != f.to {
			t.Fatalf("status=%s output=%v", op.Status, op.Output)
		}
		if got := recorded(t, f); !slices.EqualFunc(p.unmounted, [][]string{live}, slices.Equal) || !slices.Equal(p.target, live) || !slices.Equal(got, live) {
			t.Fatalf("unmounted=%v target=%v recorded=%v; want %v", p.unmounted, p.target, got, live)
		}
	})
	t.Run("the move is rolled back later and repeated", func(t *testing.T) {
		f := newAutoSharedFixture(t, "quiescing")
		removed := f.addProject(t, "removed")
		f.addStore(t, "gone")
		p := &sharedPairFake{source: []string{f.agent, removed}, jobs: []any{}, scratch: []any{}}
		p.attach(t, f)
		f.advance(t, "saved", "prepared")
		if err := errors.Join(f.db.AgentStores.Delete(t.Context(), f.uid, removed), f.db.Workspaces.DeleteProject(t.Context(), f.slug, "removed")); err != nil {
			t.Fatal(err)
		}
		p.refused(t, f, "agent "+removed+" was removed after the checkpoint")
		if got := recorded(t, f); !slices.Equal(got, []string{f.agent}) {
			t.Fatalf("recorded agents after the rollback: %v", got)
		}
		f.retryable(t)
	})
	for name, know := range map[string]func(*testing.T, *autoSharedFixture){
		"the project exists": func(t *testing.T, f *autoSharedFixture) { f.addProjectRow(t, "gone") },
		"the user still has the agent": func(t *testing.T, f *autoSharedFixture) {
			if err := f.db.Users.AddAgents(t.Context(), f.uid, []string{goneCoach}); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newAutoSharedFixture(t, "quiescing")
			f.addStore(t, "gone")
			know(t, f)
			p := &sharedPairFake{source: []string{f.agent}, jobs: []any{}, scratch: []any{}}
			p.attach(t, f)
			p.refused(t, f, "source gateway does not hold registered agent "+goneCoach)
			if got := recorded(t, f); !slices.Contains(got, goneCoach) {
				t.Fatalf("a refused move dropped the record: %v", got)
			}
		})
	}
}

func TestPostgresSharedMoveRefusesARegisteredAgentWithoutAProjectBeforeTheSourceIsExcluded(t *testing.T) {
	t.Parallel()
	for name, register := range map[string]func(*testing.T, *autoSharedFixture){
		"store record": func(t *testing.T, f *autoSharedFixture) { f.addStore(t, "gone") },
		"user's agent list": func(t *testing.T, f *autoSharedFixture) {
			if err := f.db.Users.AddAgents(t.Context(), f.uid, []string{goneCoach}); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newAutoSharedFixture(t, "quiescing")
			register(t, f)
			p := &sharedPairFake{source: []string{f.agent, goneCoach}, jobs: []any{}, scratch: []any{}}
			p.attach(t, f)
			p.refused(t, f, "source gateway still holds registered agent "+goneCoach+" of a deleted project")
		})
	}
}

func TestPostgresSharedMoveRefusesNewAgentsUntilItEnds(t *testing.T) {
	t.Parallel()
	f := newAutoSharedFixture(t, "quiescing")
	p := &sharedPairFake{source: []string{f.agent}, jobs: []any{}, scratch: []any{}}
	p.attach(t, f)
	f.addWorkspace(t)
	const agent = "octogee-resil-proj-tide-coach"
	add := func() []error {
		return []error{
			f.db.Workspaces.ReserveProject(t.Context(), map[string]any{"workspaceSlug": f.slug, "projectSlug": "tide", "ownerUid": f.uid, "ownerActive": true}),
			f.db.Users.RegisterAgents(t.Context(), f.uid, []string{agent}),
		}
	}
	cutOver := 0
	for f.mustOp(t).Status == "running" {
		if f.mustUser(t).Fences.Migration == nil {
			cutOver++
			metrics := adminapi.NewMetricsRegistry()
			now := f.d.now
			f.d.now = func() time.Time { return now().Add(time.Hour) }
			err := f.d.observeStalls(t.Context(), metrics)
			f.d.now = now
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(metrics.Render(), `reason="unfinished-after-cutover",state="parked"`) {
				t.Fatalf("no alert for a move left in phase %v", f.mustOp(t).Output["phase"])
			}
		}
		for _, err := range add() {
			if !errors.Is(err, platformstate.ErrUserMoving) {
				t.Fatalf("in phase %v: got %v; want %v", f.mustOp(t).Output["phase"], err, platformstate.ErrUserMoving)
			}
		}
		if err := f.d.durableRebuildStep(t.Context(), f.mustOp(t)); err != nil {
			t.Fatal(err)
		}
	}
	if op := f.mustOp(t); op.Status != "succeeded" || cutOver == 0 {
		t.Fatalf("status=%s phases after cutover=%d", op.Status, cutOver)
	}
	if err := errors.Join(add()...); err != nil {
		t.Fatalf("refused after the move ended: %v", err)
	}
}

func TestPostgresSharedMoveRefusesOversizedExport(t *testing.T) {
	t.Parallel()
	f := newAutoSharedFixture(t, "quiescing")
	p := &sharedPairFake{source: append([]string{f.agent}, projectCoaches(f.slug, maxSharedAgents+1)...), jobs: []any{}, scratch: []any{}}
	p.attach(t, f)
	p.refused(t, f, "source gateway holds too many agents")
}

func TestSharedExclusionRequiresTransfer(t *testing.T) {
	r := rebuildRun{automatic: true, op: &platformstate.OperationRecord{}}
	if err := r.admitExclusion(t.Context(), nil, []string{"octogee-resil-coach"}, nil); !errors.Is(err, errRebuildOwner) {
		t.Fatalf("got %v, want ownership error", err)
	}
}

func (f *autoSharedFixture) editTransfer(t *testing.T, edit func(map[string]any)) {
	t.Helper()
	ctx := t.Context()
	tr, err := f.db.ScheduleTransfers.Get(ctx, f.uid, f.migID)
	if err != nil || tr == nil {
		t.Fatalf("transfer missing: %v", err)
	}
	edit(tr.NativeExport)
	if err := f.db.ScheduleTransfers.Patch(ctx, f.uid, f.migID, map[string]any{"nativeExport": tr.NativeExport}, tr.Revision); err != nil {
		t.Fatal(err)
	}
}

// The older controller accepted old-site. A lost reply leaves its original
// scheduler export frozen, even though the pod has detached the tenant.
func TestPostgresSharedMoveLegacyUnmountReplay(t *testing.T) {
	t.Parallel()
	const oldSite = "octogee-resil-proj-old-site-coach"
	for _, state := range []string{"detached", "still mounted", "roster changed", "another tenant owns the ID"} {
		t.Run(state, func(t *testing.T) {
			ctx := t.Context()
			f := newAutoSharedFixture(t, "excluding")
			op := f.mustOp(t)
			held := []string{f.agent, goneCoach, oldSite}
			op.SourceRuntimeRecovery["departedAgentIds"] = held[1:]
			if err := f.db.Journal.PatchOperation(ctx, op.ID, map[string]any{"sourceRuntimeRecovery": op.SourceRuntimeRecovery}, opFence(op)); err != nil {
				t.Fatal(err)
			}
			p := &sharedPairFake{heldExport: held, jobs: []any{}, scratch: []any{}}
			if state == "still mounted" {
				p.source = held
			}
			if state == "another tenant owns the ID" {
				p.otherCustomers = []string{"resil-proj-old-site"}
			}
			if state == "roster changed" {
				p.heldExport = held[:2]
			}
			p.attach(t, f)
			if state != "detached" {
				p.refusedUnmount(t, f)
				return
			}
			// The original request is frozen even if a project appears after
			// detachment. Its agent cannot enroll until the move completes.
			f.addProjectRow(t, "new")
			if err := f.db.Users.RegisterAgents(ctx, f.uid, []string{projectCoachID(f.slug, "new")}); !errors.Is(err, platformstate.ErrUserMoving) {
				t.Fatalf("agent enrollment after detachment: %v", err)
			}
			if err := f.d.durableRebuildStep(ctx, f.mustOp(t)); err != nil {
				t.Fatal(err)
			}
			if f.mustOp(t).Output["phase"] != "excluded" || !slices.EqualFunc(p.unmounted, [][]string{held}, slices.Equal) {
				t.Fatalf("lost unmount not confirmed: %v", p.unmounted)
			}
		})
	}
}

func TestPostgresSharedMoveRefusesOverlappingOwner(t *testing.T) {
	t.Parallel()
	const owner = "resil-proj-gone"
	for _, when := range []string{"checkpoint", "legacy", "legacy incoming", "before exclusion", "before unmount"} {
		t.Run(when, func(t *testing.T) {
			f := newAutoSharedFixture(t, "quiescing")
			p := &sharedPairFake{source: []string{f.agent, goneCoach}, jobs: []any{}, scratch: []any{}}
			p.attach(t, f)
			if when == "checkpoint" {
				p.otherCustomers = []string{owner}
				p.refused(t, f, "agent "+goneCoach+" overlaps another tenant")
				return
			}
			f.advance(t, "saved", "prepared")
			if when == "before exclusion" {
				p.incoming = []string{owner}
				p.refused(t, f, "agent "+goneCoach+" overlaps another tenant")
				return
			}
			f.advance(t, "excluding")
			if when != "before unmount" {
				f.editTransfer(t, func(export map[string]any) { delete(export, "departedAgentIdsHash") })
			}
			if when == "legacy incoming" {
				p.incoming = []string{owner}
			} else {
				p.otherCustomers = []string{owner}
			}
			p.refusedUnmount(t, f)
			tr, err := f.db.ScheduleTransfers.Get(t.Context(), f.uid, f.migID)
			if err != nil || tr == nil || when != "before unmount" && tr.NativeExport["departedAgentIdsHash"] != nil {
				t.Fatalf("bound ambiguous transfer: %v, %v", tr, err)
			}
		})
	}
}

func TestPostgresSharedMoveRetainedOnlyOverlap(t *testing.T) {
	t.Parallel()
	for _, stage := range []string{"prepared", "excluding", "unmount"} {
		t.Run(stage, func(t *testing.T) {
			f := newAutoSharedFixture(t, "quiescing")
			agent := f.addProject(t, "gone")
			p := &sharedPairFake{source: []string{f.agent, agent}, jobs: []any{}, scratch: []any{}}
			p.attach(t, f)
			f.advance(t, "saved", "prepared")
			collide := func() { p.incoming = []string{"resil-proj-gone"} }
			if stage == "prepared" {
				collide()
				p.refused(t, f, "agent "+agent+" overlaps another tenant")
				return
			}
			f.advance(t, "excluding")
			if stage == "excluding" {
				collide()
				p.refusedUnmount(t, f)
				return
			}
			p.onUnmount = collide
			if err := f.d.durableRebuildStep(t.Context(), f.mustOp(t)); !errors.Is(err, errRebuildOwner) || f.mustOp(t).Output["phase"] != "excluding" {
				t.Fatalf("confirmed conflicting unmount: %v", err)
			}
		})
	}
}

func TestPostgresSharedMovePrimaryOnlyOverlap(t *testing.T) {
	t.Parallel()
	f := newAutoSharedWorkspace(t, "quiescing", "resil-proj-gone")
	p := &sharedPairFake{source: []string{f.agent}, otherCustomers: []string{"resil"}, jobs: []any{}, scratch: []any{}}
	p.attach(t, f)
	p.refused(t, f, "agent "+f.agent+" overlaps another tenant")
}

func TestPostgresSharedMoveLegacyBindFailure(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newAutoSharedFixture(t, "excluding")
	op := f.mustOp(t)
	op.SourceRuntimeRecovery["departedAgentIds"] = []string{goneCoach}
	if err := f.db.Journal.PatchOperation(ctx, op.ID, map[string]any{"sourceRuntimeRecovery": op.SourceRuntimeRecovery}, opFence(op)); err != nil {
		t.Fatal(err)
	}
	p := &sharedPairFake{source: []string{f.agent, maxIDCoach}, jobs: []any{}, scratch: []any{}}
	p.attach(t, f)
	r := f.d.rebuildRun(f.mustOp(t))
	if err := r.tx(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if err := r.automaticExclusion(ctx); !errors.Is(err, errRebuildOwner) {
		t.Fatalf("mismatched export: %v", err)
	}
	if _, bound := r.transfer.NativeExport["departedAgentIdsHash"]; bound {
		t.Fatal("unverified fingerprint escaped failed transaction")
	}
}

func TestPostgresSharedMoveResumesLegacyDepartures(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"prepared", "excluding", "substituted", "lost reply"} {
		t.Run(state, func(t *testing.T) {
			f := newAutoSharedFixture(t, "quiescing")
			held := []string{f.agent, goneCoach}
			p := &sharedPairFake{source: held, jobs: []any{}, scratch: []any{}}
			p.attach(t, f)
			f.advance(t, "saved", "prepared")
			if state != "prepared" {
				f.advance(t, "excluding")
			}
			f.editTransfer(t, func(export map[string]any) { delete(export, "departedAgentIdsHash") })
			if state == "substituted" {
				op := f.mustOp(t)
				op.SourceRuntimeRecovery["departedAgentIds"] = []string{maxIDCoach}
				if err := f.db.Journal.PatchOperation(t.Context(), op.ID, map[string]any{"sourceRuntimeRecovery": op.SourceRuntimeRecovery}, opFence(op)); err != nil {
					t.Fatal(err)
				}
				p.refusedUnmount(t, f)
				return
			}
			want := [][]string{held}
			if state == "lost reply" {
				p.loseUnmountReply = true
				if err := f.d.runOperation(t.Context(), f.mustOp(t)); err == nil || len(p.unmounted) != 1 {
					t.Fatalf("expected lost reply after unmount, got %v %v", err, p.unmounted)
				}
				want = append(want, held)
			}
			if err := f.d.runOperation(t.Context(), f.mustOp(t)); err != nil {
				t.Fatal(err)
			}
			if f.mustOp(t).Status != "succeeded" || !slices.EqualFunc(p.unmounted, want, slices.Equal) || !slices.Equal(p.target, []string{f.agent}) {
				t.Fatalf("unmounted=%v target=%v", p.unmounted, p.target)
			}
		})
	}
}

func TestPostgresSharedMoveRefusesChangedDepartureList(t *testing.T) {
	t.Parallel()
	const malformed = "malformed project after valid one"
	for name, saved := range map[string][]string{
		"missing":            nil,
		"unexported project": {goneCoach, maxIDCoach},
		malformed:            {goneCoach, "octogee-resil-proj-invalid-project-coach"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newAutoSharedFixture(t, "quiescing")
			p := &sharedPairFake{source: []string{f.agent, goneCoach}, jobs: []any{}, scratch: []any{}}
			p.attach(t, f)
			f.advance(t, "saved", "prepared", "excluding")
			op := f.mustOp(t)
			if saved == nil {
				delete(op.SourceRuntimeRecovery, "departedAgentIds")
			} else {
				op.SourceRuntimeRecovery["departedAgentIds"] = saved
			}
			if err := f.db.Journal.PatchOperation(t.Context(), op.ID, map[string]any{"sourceRuntimeRecovery": op.SourceRuntimeRecovery}, opFence(op)); err != nil {
				t.Fatal(err)
			}
			if name == malformed {
				f.editTransfer(t, func(export map[string]any) { export["departedAgentIdsHash"] = helm.CanonicalFingerprint(saved) })
			}
			p.refusedUnmount(t, f)
		})
	}
}

func TestPostgresSharedMoveRefusesMissingCheckpointAgent(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name              string
		departed, replace bool
	}{
		{name: "no previous deletions"},
		{name: "another deleted project", departed: true},
		{name: "same count but different agent", replace: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f := newAutoSharedFixture(t, "quiescing")
			id := f.addProject(t, "kept")
			p := &sharedPairFake{source: []string{f.agent, id}, jobs: []any{}, scratch: []any{}}
			if tc.departed {
				p.source = append(p.source, goneCoach)
			}
			p.attach(t, f)
			f.advance(t, "saved", "prepared")
			// Simulate a project deletion that raced the source checkpoint.
			project, err := f.db.Workspaces.GetProject(ctx, f.slug, "kept")
			if err != nil || project == nil {
				t.Fatalf("project setup: %v", err)
			}
			if err := f.db.AgentStores.Delete(ctx, f.uid, id); err != nil {
				t.Fatal(err)
			}
			if err := f.db.Workspaces.DeleteProjectRevision(ctx, project); err != nil {
				t.Fatal(err)
			}
			if tc.replace {
				f.addProject(t, "new")
			}
			p.refused(t, f, "agent "+id+" was removed after the checkpoint")
			if f.mustOp(t).SourceRuntimeRecovery["sharedSourceExclusionStarted"] != nil {
				t.Fatal("started exclusion with incomplete roster")
			}
		})
	}
}

func TestPostgresSharedMoveRefusesRosterGrowthPastUnmountLimit(t *testing.T) {
	t.Parallel()
	f := newAutoSharedFixture(t, "quiescing")
	source := append([]string{f.agent, goneCoach}, f.registerProjects(t, maxSharedAgents-2)...)
	p := &sharedPairFake{source: source, jobs: []any{}, scratch: []any{}}
	p.attach(t, f)
	f.advance(t, "saved", "prepared")
	f.addProject(t, "new")
	p.refused(t, f, "source gateway holds too many agents")
}

func (f *autoSharedFixture) registerProjects(t *testing.T, count int) []string {
	t.Helper()
	for i := range count {
		f.addProjectRow(t, fmt.Sprintf("p%d", i))
	}
	ids := projectCoaches(f.slug, count)
	if err := f.db.Users.AddAgents(t.Context(), f.uid, ids); err != nil {
		t.Fatal(err)
	}
	return ids
}

func projectCoaches(slug string, count int) []string {
	ids := make([]string, count)
	for i := range ids {
		ids[i] = fmt.Sprintf("octogee-%s-proj-p%d-coach", slug, i)
	}
	return ids
}

func TestPostgresSharedMoveCountsArchivedAgentsInUnmountLimit(t *testing.T) {
	t.Parallel()
	f := newAutoSharedFixture(t, "quiescing")
	f.addArchivedProject(t, "archived")
	source := append([]string{f.agent, goneCoach}, f.registerProjects(t, maxSharedAgents-2)...)
	p := &sharedPairFake{source: source, jobs: []any{}, scratch: []any{}}
	p.attach(t, f)
	p.refused(t, f, "source gateway holds too many agents")
}

func TestPostgresSharedMoveRefusesUnexplainedAgents(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		projects, source []string
		jobs             []any
		dropStore        bool
		editExport       func(snapshot map[string]any)
		reason           string
	}{
		"deleted project still has a job": {
			source: []string{goneCoach},
			jobs:   []any{map[string]any{"id": "job-1", "agentId": goneCoach, "name": "weekly report"}},
			reason: "agent " + goneCoach + " of a deleted project still has scheduled jobs",
		},
		"job without a known owner": {
			source:     []string{goneCoach},
			editExport: func(s map[string]any) { s["retainedJobIds"] = []string{"job-2"} },
			reason:     "scheduled jobs that cannot move may belong to deleted project agents " + goneCoach,
		},
		"project exists but its agent is not registered": {
			projects:  []string{"gone"},
			source:    []string{goneCoach},
			dropStore: true,
			reason:    "agent " + goneCoach + " of an existing project is not registered",
		},
		"registered agent is missing": {
			projects: []string{"gone"},
			reason:   "source gateway does not hold registered agent " + goneCoach,
		},
		"only a delimiter": {
			source: []string{"octogee-resil-proj---coach"},
			reason: "source gateway holds unknown agent",
		},
		"nested project discriminator": {
			source: []string{"octogee-resil-proj-x-proj-y-coach"},
			reason: "source gateway holds unknown agent",
		},
		"project ID over 16 characters": {
			source: []string{"octogee-resil-proj-oldsite1234567890-coach"},
			reason: "source gateway holds unknown agent",
		},
		"agent has no project name": {
			source: []string{"octogee-resil-proj-coach"},
			reason: "source gateway holds unknown agent octogee-resil-proj-coach",
		},
		"job names no agent": {
			source: []string{goneCoach},
			jobs:   []any{map[string]any{"id": "job-1", "name": "weekly report"}},
			reason: "schedule export has a job without an agent",
		},
		"export has no job list": {
			source:     []string{goneCoach},
			editExport: func(s map[string]any) { delete(s, "jobs") },
			reason:     "schedule export has no job list",
		},
		"export omits the jobs that cannot move": {
			source:     []string{goneCoach},
			editExport: func(s map[string]any) { delete(s, "retainedJobIds") },
			reason:     "schedule export does not say which jobs cannot move",
		},
		"export has a malformed list of jobs that cannot move": {
			source:     []string{goneCoach},
			editExport: func(s map[string]any) { s["retainedJobIds"] = "job-2" },
			reason:     "schedule export does not say which jobs cannot move",
		},
		"agent is not a project coach": {
			source: []string{"octogee-resil-proj-gone-helper"},
			reason: "source gateway holds unknown agent octogee-resil-proj-gone-helper",
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newAutoSharedFixture(t, "quiescing")
			for _, project := range tc.projects {
				id := f.addProject(t, project)
				if tc.dropStore {
					if err := f.db.AgentStores.Delete(t.Context(), f.uid, id); err != nil {
						t.Fatal(err)
					}
				}
			}
			source := append([]string{f.agent}, tc.source...)
			p := &sharedPairFake{source: source, jobs: tc.jobs, scratch: []any{}, editExport: tc.editExport}
			if p.jobs == nil {
				p.jobs = []any{}
			}
			p.attach(t, f)
			p.refused(t, f, tc.reason)
		})
	}
}

func TestProjectCoachIDs(t *testing.T) {
	for id, want := range map[string]bool{
		goneCoach:                                    true,
		"octogee-resil-proj-0-coach":                 true,
		maxIDCoach:                                   true,
		"octogee-resil-proj-a-b-coach":               false,
		"octogee-resil-proj-Alpha-coach":             false,
		"octogee-resil-proj-oldsite1234567890-coach": false,
		"octogee-resil-proj-coach-coach":             true,
		"octogee-resil-coach":                        false,
		"octogee-resil-ops-coach":                    false,
		"octogee-resil-proj-coach":                   false,
		"octogee-resil-proj--coach":                  false,
		"octogee-resil-proj-gone":                    false,
		"octogee-other-proj-gone-coach":              false,
		"octogee-resil-proj-../x-coach":              false,
	} {
		if got := isProjectCoach("resil", id); got != want {
			t.Errorf("isProjectCoach(%q)=%v; want %v", id, got, want)
		}
	}
}

func (p *sharedPairFake) attachPending(t *testing.T, f *autoSharedFixture) {
	t.Helper()
	p.attach(t, f)
	f.d.namespace = "ns"
	f.d.env["POD_NAME"], f.d.env["POD_UID"] = "fleet", "live"
	next := f.d.surge.Transport
	f.d.surge.Transport = registryTransport(func(req *http.Request) (*http.Response, error) {
		i := 0
		id, customers := f.from, []string{f.slug}
		if req.URL.Hostname() == f.pods[1].PodIP {
			i, id, customers = 1, f.to, []string{}
		}
		var out map[string]any
		switch req.URL.Path {
		case "/health":
			out = map[string]any{"podUid": f.pods[i].UID, "status": "ready"}
		case "/surge-ready":
			out = map[string]any{"handoffReleased": true, "openclawUp": true}
		case "/fleet-state/" + id:
			if len(p.source) == 0 {
				return next.RoundTrip(req)
			}
			out = map[string]any{"status": "ready", "gatewayId": id, "podUid": f.pods[i].UID, "version": f.tags[i], "startedAt": 1, "customers": customers, "migratingIn": []string{}}
		case "/durable-rebuild-preflight/" + id:
			if i == 0 {
				out = map[string]any{"durableExclusionReceipts": true, "sourcePodUid": f.pods[i].UID, "sourceOpenClawSourceSha": f.shas[i]}
			} else {
				out = map[string]any{"eligible": true, "targetPodUid": f.pods[i].UID, "targetOpenClawSourceSha": f.shas[i], "configRevision": f.rev, "skippedSettings": []any{}}
			}
		default:
			return next.RoundTrip(req)
		}
		w := httptest.NewRecorder()
		err := json.NewEncoder(w).Encode(out)
		return w.Result(), err
	})
}

func TestPostgresSharedRebuildStartsOnClaim(t *testing.T) {
	for _, scenario := range []string{"idle", "busy", "lost unmount reply"} {
		t.Run(scenario, func(t *testing.T) {
			f := newAutoSharedFixture(t, "pending")
			p := &sharedPairFake{source: []string{f.agent}, jobs: []any{}, scratch: []any{}}
			p.attachPending(t, f)
			run := func() error { return f.d.operationTick(t.Context()) }
			switch scenario {
			case "busy":
				p.runningSessions = 1
				err := run()
				op := f.mustOp(t)
				if !errors.Is(err, errRebuildDrain) || op.Status != "running" || op.SourceRuntimeRecovery != nil ||
					len(p.unmounted) != 0 || f.mustUser(t).Gateway.GatewayID != f.from {
					t.Fatalf("busy user must remain on source for retry: phase=%v err=%v", op.Output["phase"], err)
				}
				p.runningSessions = 0
			case "lost unmount reply":
				p.loseUnmountReply = true
				err := run()
				op := f.mustOp(t)
				if err == nil || len(p.unmounted) != 1 || op.CutoverCommittedAt != nil || op.SourceRuntimeRecovery["sharedSourceRollback"] != nil || number(op.Output["failures"]) != 1 {
					t.Fatalf("lost reply did not stay with the claimed rebuild: phase=%v err=%v", op.Output["phase"], err)
				}
			}
			if err := run(); err != nil {
				t.Fatal(err)
			}
			if op := f.mustOp(t); op.Status != "succeeded" || f.mustUser(t).Gateway.GatewayID != f.to || !slices.Equal(p.target, []string{f.agent}) {
				t.Fatalf("worker left move %s in phase %v", op.Status, op.Output["phase"])
			}
		})
	}
}

func TestPostgresSharedMoveOfNewTenantSavesFirstConfig(t *testing.T) {
	for _, scenario := range []string{"no computer requested", "computer requested"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			f := newAutoSharedPlacement(t, "pending", "resil", "shared-0123456789ab", 0)
			if err := f.db.Users.Patch(ctx, f.uid, map[string]any{"provisioning": map[string]any{"gitCreatedAt": 3}}, nil); err != nil {
				t.Fatal(err)
			}
			if scenario == "computer requested" {
				request := map[string]any{"leaseId": "lease-1", "generation": 2, "status": "requested", "cause": "manual", "requestedAt": 4, "sourceGatewayId": f.from, "sourceAssignmentEpoch": f.epoch}
				if err := f.db.Users.SetActivationLease(ctx, f.uid, request, platformstate.ActivationLeaseFence{}); err != nil {
					t.Fatal(err)
				}
			}
			p := &sharedPairFake{source: []string{f.agent}, jobs: []any{}, scratch: []any{}}
			p.attachPending(t, f)
			var saved []string
			f.d.initializeSharedConfig = func(_ context.Context, uid, slug string, startedAt, gitCreatedAt int64) (string, error) {
				saved = append(saved, fmt.Sprintf("%s/%s/%d/%d", uid, slug, startedAt, gitCreatedAt))
				return f.rev, nil
			}
			next := f.d.surge.Transport
			f.d.surge.Transport = registryTransport(func(req *http.Request) (*http.Response, error) {
				if strings.HasPrefix(req.URL.Path, "/flush/") && len(saved) == 0 {
					w := httptest.NewRecorder()
					err := json.NewEncoder(w).Encode(map[string]any{"migrationId": f.migID, "slug": f.slug, "ok": false})
					return w.Result(), err
				}
				return next.RoundTrip(req)
			})
			if err := f.d.operationTick(ctx); err != nil {
				t.Fatal(err)
			}
			op, user := f.mustOp(t), f.mustUser(t)
			if op.Status != "succeeded" || user.Gateway.GatewayID != f.to {
				t.Fatalf("new tenant stayed on %s: move %s, output %v", user.Gateway.GatewayID, op.Status, op.Output)
			}
			if want := []string{f.uid + "/" + f.slug + "/2/3"}; !slices.Equal(saved, want) {
				t.Fatalf("first config saves = %v, want %v", saved, want)
			}
			if scenario == "computer requested" && user.ActivationLease["status"] != "requested" {
				t.Fatalf("the move dropped the computer request: %v", user.ActivationLease)
			}
		})
	}
}
