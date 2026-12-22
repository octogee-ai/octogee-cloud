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

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

// sharedPairFake holds the agents each gateway has registered. Like the real
// gateway, it refuses an unmount that does not name every agent of the tenant.
type sharedPairFake struct {
	source, target []string
	jobs, scratch  []any
	unmounted      [][]string
	editExport     func(snapshot map[string]any)

	loseUnmountReply bool
	onUnmount        func()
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
	f.d.transcriptRead = func(_ context.Context, _ transcriptScope, _ bool, current func() error) error { return current() }
	f.d.surge.Transport = registryTransport(func(req *http.Request) (*http.Response, error) {
		var b map[string]any
		check(json.NewDecoder(req.Body).Decode(&b))
		path := strings.Split(req.URL.Path, "/")
		action, onSource := path[1], path[2] == f.from
		out := map[string]any{"migrationId": f.migID, "slug": f.slug}
		status := http.StatusOK
		switch action {
		case "quiesce":
			out["drained"], out["runningCount"] = true, 0
		case "scheduler":
			agents := p.target
			if onSource {
				agents = p.source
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
			customers := []string{"neighbor"}
			if len(p.source) > 0 {
				customers = append(customers, f.slug)
			}
			out = map[string]any{"gatewayId": f.from, "podUid": f.pods[0].UID, "startedAt": 1, "customers": customers, "migratingIn": []string{}, "status": "ready"}
		case "resume-restore":
			p.restore(t, f, check)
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

// restore mounts the agents the platform still registers and records the new
// stores, as the receiving gateway and its broker do.
func (p *sharedPairFake) restore(t *testing.T, f *autoSharedFixture, check func(error)) {
	t.Helper()
	ctx := t.Context()
	rows, err := f.db.AgentStores.List(ctx, f.uid)
	check(err)
	raw, err := json.Marshal(rows)
	check(err)
	var archived []any
	check(json.Unmarshal(raw, &archived))
	for _, row := range archived {
		delete(row.(map[string]any), "revision")
	}
	var anchors []any
	next, at := f.epoch+1, f.now.UnixMilli()
	for i, row := range rows {
		store := platformstate.AgentStoreRecord{Kind: "agent", AgentID: row.AgentID, GatewayID: &f.to, AssignmentEpoch: &next, Schema: row.Schema + "_new", StoreID: fmt.Sprintf("22222222-0000-0000-0000-%012d", i+1), RecordedAt: at}
		check(f.db.AgentStores.Put(ctx, f.uid, store))
		anchors = append(anchors, map[string]any{"agentId": store.AgentID, "schema": store.Schema, "storeId": store.StoreID})
		p.target = append(p.target, row.AgentID)
	}
	op := f.mustOp(t)
	attempt := maps.Clone(op.RestoreAttempt)
	attempt["freshRuntimeStoreReceipt"] = map[string]any{"podUid": f.pods[1].UID, "anchors": anchors, "state": nil, "auxiliary": []any{}, "sourceAnchors": archived, "roster": p.target, "reservedAt": at, "boundAt": at}
	check(f.db.Journal.PatchOperation(ctx, op.ID, map[string]any{"restoreAttempt": attempt}, opFence(op)))
}

func (f *autoSharedFixture) addProjectRow(t *testing.T, project string) {
	t.Helper()
	if err := errors.Join(
		f.db.Workspaces.Put(t.Context(), map[string]any{"slug": f.slug, "id": "ws-" + f.slug, "ownerUid": f.uid, "ownerActive": true, "giteaOrgName": f.slug}),
		f.db.Workspaces.PutProject(t.Context(), map[string]any{"workspaceSlug": f.slug, "projectSlug": project, "ownerUid": f.uid, "ownerActive": true, "giteaRepoName": project, "visibility": "private", "provisioningState": "active", "agent": map[string]any{"enabled": true}}),
	); err != nil {
		t.Fatal(err)
	}
}

func (f *autoSharedFixture) addProject(t *testing.T, project string) string {
	t.Helper()
	f.addProjectRow(t, project)
	id := "octogee-" + f.slug + "-proj-" + project + "-coach"
	if err := errors.Join(
		f.db.AgentStores.Put(t.Context(), f.uid, platformstate.AgentStoreRecord{Kind: "agent", AgentID: id, GatewayID: &f.from, AssignmentEpoch: &f.epoch, StoreID: "11111111-0000-0000-0000-000000000002", Schema: "agent_resil_" + project, RecordedAt: 1}),
	); err != nil {
		t.Fatal(err)
	}
	return id
}

const (
	goneCoach  = "octogee-resil-proj-gone-coach"
	maxIDCoach = "octogee-resil-proj-oldsite123456789-coach"
)

func TestPostgresSharedMoveAfterProjectDeletion(t *testing.T) {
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

func TestPostgresSharedMoveWithRecreatedProject(t *testing.T) {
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
	t.Run("agent after exclusion starts", func(t *testing.T) {
		f, p := start(t, "saved", "prepared", "excluding")
		f.addProject(t, "gone")
		p.refusedUnmount(t, f)
	})
}

func TestPostgresSharedMoveRefusesOversizedExport(t *testing.T) {
	f := newAutoSharedFixture(t, "quiescing")
	p := &sharedPairFake{source: append([]string{f.agent}, projectCoaches(f.slug, maxSharedAgents+1)...), jobs: []any{}, scratch: []any{}}
	p.attach(t, f)
	p.refused(t, f, "source gateway holds too many agents")
}

func TestPostgresSharedMoveRefusesChangedDepartureList(t *testing.T) {
	for name, saved := range map[string][]string{
		"missing":                           nil,
		"unexported project":                {goneCoach, maxIDCoach},
		"malformed project after valid one": {goneCoach, "octogee-resil-proj-invalid-project-coach"},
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
			p.refusedUnmount(t, f)
		})
	}
}

func TestPostgresSharedMoveRefusesMissingCheckpointAgent(t *testing.T) {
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
			p.refused(t, f, "checkpoint agent "+id+" is no longer registered")
			if f.mustOp(t).SourceRuntimeRecovery["sharedSourceExclusionStarted"] != nil {
				t.Fatal("started exclusion with incomplete roster")
			}
		})
	}
}

func TestPostgresSharedMoveRefusesRosterGrowthPastUnmountLimit(t *testing.T) {
	f := newAutoSharedFixture(t, "quiescing")
	source := append([]string{f.agent, goneCoach}, projectCoaches(f.slug, maxSharedAgents-2)...)
	if err := f.db.Users.AddAgents(t.Context(), f.uid, source[2:]); err != nil {
		t.Fatal(err)
	}
	p := &sharedPairFake{source: source, jobs: []any{}, scratch: []any{}}
	p.attach(t, f)
	f.advance(t, "saved", "prepared")
	f.addProject(t, "new")
	p.refused(t, f, "source gateway holds too many agents")
}

func projectCoaches(slug string, count int) []string {
	ids := make([]string, count)
	for i := range ids {
		ids[i] = fmt.Sprintf("octogee-%s-proj-p%d-coach", slug, i)
	}
	return ids
}

func TestPostgresSharedMoveCountsArchivedAgentsInUnmountLimit(t *testing.T) {
	f := newAutoSharedFixture(t, "quiescing")
	f.addProject(t, "archived")
	project, err := f.db.Workspaces.GetProject(t.Context(), f.slug, "archived")
	if err == nil {
		err = f.db.Workspaces.PatchProject(t.Context(), f.slug, "archived", map[string]any{"status": "archived"}, project.Revision)
	}
	if err != nil {
		t.Fatal(err)
	}
	source := append([]string{f.agent, goneCoach}, projectCoaches(f.slug, maxSharedAgents-2)...)
	if err := f.db.Users.AddAgents(t.Context(), f.uid, source[2:]); err != nil {
		t.Fatal(err)
	}
	p := &sharedPairFake{source: source, jobs: []any{}, scratch: []any{}}
	p.attach(t, f)
	p.refused(t, f, "source gateway holds too many agents")
}

func TestPostgresSharedMoveRefusesUnexplainedAgents(t *testing.T) {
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
