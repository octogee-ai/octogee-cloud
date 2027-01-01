package controller

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
)

func TestPostgresSharedMoveOfATenantWithAnArchivedProject(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		sourceDroppedArchivedAgent bool
		interrupt                  func(*sharedPairFake, *testing.T, *autoSharedFixture)
	}{
		"source still holds the archived agent":     {},
		"source no longer holds the archived agent": {sourceDroppedArchivedAgent: true},
		"restore reply lost":                        {interrupt: (*sharedPairFake).loseRestoreReplyOnce},
		"parked after the restore and resumed": {interrupt: func(p *sharedPairFake, t *testing.T, f *autoSharedFixture) {
			p.parkAfterRestore(t, f)
			if rec := postOperatorAction(sharedRetryServer(t, f.d), f.opID, "resume-parked", "resume-"+f.opID, `{"reason":"target answers again"}`); rec.Code != http.StatusAccepted {
				t.Fatalf("operator resume returned %d %s", rec.Code, rec.Body)
			}
			if err := f.d.runOperation(t.Context(), f.mustOp(t)); err != nil || f.mustOp(t).Status != "running" {
				t.Fatalf("parked move did not resume: %v", err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newAutoSharedFixture(t, "quiescing")
			kept := f.addProject(t, "kept")
			archived := f.addArchivedProject(t, "paused")
			served := []string{f.agent, kept}
			p := &sharedPairFake{source: []string{f.agent, kept, archived}, jobs: []any{}, scratch: []any{}}
			if tc.sourceDroppedArchivedAgent {
				p.source = slices.Clone(served)
			}
			p.attach(t, f)
			if tc.interrupt != nil {
				tc.interrupt(p, t, f)
				if op := f.mustOp(t); op.Output["phase"] != "holding" || !slices.Equal(p.target, served) {
					t.Fatalf("interrupted in phase %v with target agents %v", op.Output["phase"], p.target)
				}
			}
			if err := f.d.runOperation(t.Context(), f.mustOp(t)); err != nil {
				t.Fatalf("tenant with an archived project stopped in phase %v: %v", f.mustOp(t).Output["phase"], err)
			}
			op := f.mustOp(t)
			if op.Status != "succeeded" || f.mustUser(t).Gateway.GatewayID != f.to {
				t.Fatalf("status=%s output=%v", op.Status, op.Output)
			}
			if want := [][]string{{f.agent, kept, archived}}; !slices.EqualFunc(p.unmounted, want, slices.Equal) {
				t.Fatalf("source removed %v; want %v", p.unmounted, want)
			}
			if !slices.Equal(p.target, served) {
				t.Fatalf("target serves %v; want %v", p.target, served)
			}
			if len(p.readable) != 0 {
				t.Fatalf("target can still read the source stores %v", p.readable)
			}
		})
	}
}

// loseRestoreReplyOnce leaves the move holding after the target has bound its stores.
func (p *sharedPairFake) loseRestoreReplyOnce(t *testing.T, f *autoSharedFixture) {
	t.Helper()
	p.loseRestoreReply = true
	if err := f.d.runOperation(t.Context(), f.mustOp(t)); err == nil {
		t.Fatal("move continued without the restore reply")
	}
	p.loseRestoreReply = false
}

// parkAfterRestore loses the target's replies and the cleanup of the read
// grants until the move parks with the target's stores bound.
func (p *sharedPairFake) parkAfterRestore(t *testing.T, f *autoSharedFixture) {
	t.Helper()
	ctx := t.Context()
	p.loseRestoreReply, p.loseReadRevoke = true, true
	for f.mustOp(t).Output["stalledSince"] == nil {
		if err := f.d.runOperation(ctx, f.mustOp(t)); err == nil {
			t.Fatal("move continued without the restore reply")
		}
	}
	f.now = time.UnixMilli(number(f.mustOp(t).Output["stalledSince"]) + stallInterval)
	for i, id := range []string{f.from, f.to} {
		f.updateRegistryPod(t, id, f.pods[i])
	}
	_ = f.d.runOperation(ctx, f.mustOp(t))
	if op := f.mustOp(t); op.Status != "pending" || op.StallPark == nil || len(p.readable) == 0 {
		t.Fatalf("status=%s park=%v readable=%v", op.Status, op.StallPark, p.readable)
	}
	p.loseRestoreReply, p.loseReadRevoke = false, false
}

func TestPostgresParkedSharedMoveOfATenantWithAnArchivedProjectLeavesItsTarget(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ resume, targetLetGo, noSpare bool }{
		"retargeted by the operator":                    {},
		"resumed after the target let go of the import": {resume: true, targetLetGo: true},
		"resumed while the target holds the import":     {resume: true},
		"resumed with no other gateway to take it":      {resume: true, targetLetGo: true, noSpare: true},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			f := newAutoSharedFixture(t, "quiescing")
			kept := f.addProject(t, "kept")
			archived := f.addArchivedProject(t, "paused")
			served, held := []string{f.agent, kept}, []string{f.agent, kept, archived}
			recorded := func() []platformstate.AgentStoreRecord {
				t.Helper()
				rows, err := f.db.AgentStores.List(ctx, f.uid)
				if err != nil {
					t.Fatal(err)
				}
				for i := range rows {
					rows[i].Revision = ""
				}
				return rows
			}
			original := recorded()
			p := &sharedPairFake{source: slices.Clone(held), jobs: []any{}, scratch: []any{}}
			p.attach(t, f)
			p.parkAfterRestore(t, f)
			bound := recorded()

			const spare = "shared-spare"
			first := f.to
			pod := f.pods[1]
			if !tc.noSpare {
				pod = addSpareSharedGateway(t, f.db, first, spare, pod, f.now)
			}
			recordSharedHeartbeat(t, f.db, first, "neighbor", f.now)
			if tc.targetLetGo {
				p.evicted = first
			}
			var dropped, revoked []string
			srv := adminapi.NewServer(adminapi.ServerDeps{Store: f.db, Now: f.d.now, Identity: fixtureAdminIdentity(), SharedTargetHolds: f.d.sharedTargetHolds, CleanupRetargetStores: func(_ context.Context, q adminapi.RetargetStores, current func() error) (map[string]any, error) {
				for _, row := range q.Bound {
					dropped = append(dropped, row.AgentID)
				}
				for _, row := range q.Source {
					revoked = append(revoked, row.AgentID)
					p.readable = slices.DeleteFunc(p.readable, func(schema string) bool { return schema == row.Schema })
				}
				return map[string]any{"droppedSchemas": dropped, "revokedSourceSchemas": revoked}, current()
			}})
			t.Cleanup(func() { srv.Shutdown(context.Background()) })
			act := func() *httptest.ResponseRecorder { return postSharedRetarget(srv, f.opID, spare, "") }
			if tc.resume {
				act = func() *httptest.ResponseRecorder {
					return postOperatorAction(srv, f.opID, "resume-parked", "resume-"+f.opID, `{"reason":"target answers again"}`)
				}
			}
			if rec := act(); rec.Code != http.StatusAccepted {
				t.Fatalf("operator action returned %d %s", rec.Code, rec.Body)
			}
			want, cleaned, stores := spare, [][]string{served, held}, original
			if tc.resume && (tc.noSpare || !tc.targetLetGo) {
				want, cleaned, stores = first, [][]string{nil, nil}, bound
			} else {
				f.to, f.pods[1], f.endpoints[spare], p.target = spare, pod, pod, nil
			}
			if !slices.Equal(dropped, cleaned[0]) || !slices.Equal(revoked, cleaned[1]) {
				t.Fatalf("cleanup dropped the target stores of %v and closed the source stores of %v", dropped, revoked)
			}
			if got := recorded(); !reflect.DeepEqual(got, stores) {
				t.Fatalf("recorded stores after the operator action: %+v; want %+v", got, stores)
			}
			if tc.noSpare {
				if op := f.mustOp(t); op.Input["toGatewayId"] != first || op.StallPark["resumedAt"] == nil {
					t.Fatalf("move to %v resumed at %v; want a plain resume toward %s", op.Input["toGatewayId"], op.StallPark["resumedAt"], first)
				}
				return
			}

			for _, step := range []string{"resume", "move"} {
				if err := f.d.runOperation(ctx, f.mustOp(t)); err != nil {
					t.Fatalf("move stopped at %s in phase %v: %v", step, f.mustOp(t).Output["phase"], err)
				}
			}
			if op := f.mustOp(t); op.Status != "succeeded" || f.mustUser(t).Gateway.GatewayID != want || !slices.Equal(p.target, served) || len(p.readable) != 0 {
				t.Fatalf("status=%s gateway=%s target=%v readable=%v", op.Status, f.mustUser(t).Gateway.GatewayID, p.target, p.readable)
			}
		})
	}
}

func TestPostgresSharedMoveRefusesATargetStoreForAnAgentTheSourceNeverHeld(t *testing.T) {
	t.Parallel()
	f := newAutoSharedFixture(t, "quiescing")
	f.addArchivedProject(t, "paused")
	p := &sharedPairFake{source: []string{f.agent}, jobs: []any{}, scratch: []any{}, strayAgent: projectCoachID(f.slug, "stray")}
	p.attach(t, f)
	for range 2 {
		if err := f.d.runOperation(t.Context(), f.mustOp(t)); !errors.Is(err, errRebuildStores) {
			t.Fatalf("got %v; want %v", err, errRebuildStores)
		}
	}
	if op := f.mustOp(t); op.Output["phase"] != "holding" || op.CutoverCommittedAt != nil || f.mustUser(t).Gateway.GatewayID != f.from {
		t.Fatalf("move continued in phase %v", op.Output["phase"])
	}
}
