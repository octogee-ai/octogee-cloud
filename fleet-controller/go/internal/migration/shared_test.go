package migration

import (
	"context"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func TestLegacySharedRecovery(t *testing.T) {
	if err := QualifyLegacySharedRecovery(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestBuilderStoreCustody(t *testing.T) {
	a := platformstate.GatewayAssignment{UID: "owner", Slug: "alice", GatewayID: "gw-alice", Epoch: 1, State: "serving"}
	previous, foreign, archived := "shared-a", "shared-b", "archived"
	zero, one, two := 0, 1, 2
	root := platformstate.GatewayRoot{GatewayID: a.GatewayID, GatewayClass: "isolated", OwnerUID: &a.UID, BuilderSlug: &a.Slug,
		Allocation: &platformstate.IsolatedGatewayAllocation{Kind: "disposable-builder", Generation: 2, LeaseID: "lease", ClaimedByUID: a.UID}}
	user := platformstate.PlatformUserRecord{UID: a.UID, Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: a.GatewayID}, ActivationLease: platformstate.UserActivationLease{
		"leaseId": "lease", "status": "returning", "targetGatewayId": a.GatewayID, "generation": float64(2),
		"sourceGatewayId": previous, "sourceAssignmentEpoch": float64(0),
	}}
	project := platformstate.WorkspaceProject{WorkspaceSlug: a.Slug, ProjectSlug: "p", OwnerUID: a.UID, Agent: map[string]any{}, Status: &archived}
	coach := platformstate.AgentStoreRecord{Kind: "agent", AgentID: "octogee-alice-coach", Schema: "agent_coach", StoreID: "11111111-2222-3333-4444-555555555555", GatewayID: &a.GatewayID, Generation: &two}
	for _, tc := range []struct {
		name              string
		gateway           *string
		generation, epoch *int
		change            func(*platformstate.WorkspaceProject)
		want              bool
	}{
		{"isolated", &a.GatewayID, &two, nil, nil, true},
		{"reported", &a.GatewayID, &two, &one, nil, true},
		{"expired allocation", &a.GatewayID, &one, nil, nil, false},
		{"missing allocation", &a.GatewayID, nil, &one, nil, false},
		{"old report", &a.GatewayID, &two, &zero, nil, false},
		{"dormant", &previous, nil, &zero, nil, true},
		{"billing archive", &previous, nil, &zero, func(p *platformstate.WorkspaceProject) { p.Status = nil; p.CommercialLifecycleStatus = &archived }, true},
		{"active", &previous, nil, &zero, func(p *platformstate.WorkspaceProject) { p.Status = nil }, false},
		{"unconfigured", &previous, nil, &zero, func(p *platformstate.WorkspaceProject) { p.Agent = nil }, false},
		{"foreign owner", &previous, nil, &zero, func(p *platformstate.WorkspaceProject) { p.OwnerUID = "other" }, false},
		{"foreign workspace", &previous, nil, &zero, func(p *platformstate.WorkspaceProject) { p.WorkspaceSlug = "other" }, false},
		{"foreign gateway", &foreign, nil, &zero, nil, false},
		{"wrong epoch", &previous, nil, &one, nil, false},
	} {
		p := project
		if tc.change != nil {
			tc.change(&p)
		}
		row := platformstate.AgentStoreRecord{Kind: "agent", AgentID: "octogee-alice-proj-p-coach", Schema: "agent_project", StoreID: "11111111-2222-3333-4444-555555555556", GatewayID: tc.gateway, Generation: tc.generation, AssignmentEpoch: tc.epoch}
		auth := SourceAuthority{Root: root, Assignment: a, User: user, Projects: []platformstate.WorkspaceProject{p}, Stores: []platformstate.AgentStoreRecord{coach, row}}
		anchors, err := auth.assignmentAnchors()
		if (err == nil) != tc.want || tc.want && len(anchors) != 2 {
			t.Error(tc.name, anchors, err)
		}
	}
}

func TestMigrationCellEquivalence(t *testing.T) {
	first, second := "agent_store_01", "agent_store_02"
	for i, tc := range []struct {
		a, b *string
		want bool
	}{
		{nil, nil, true}, {nil, &first, true}, {&second, &second, true},
		{nil, &second, false}, {&first, &second, false},
	} {
		if sameShard(tc.a, tc.b) != tc.want || sameShard(tc.b, tc.a) != tc.want {
			t.Fatalf("cell pair %d: expected equivalence %v", i, tc.want)
		}
	}
}

func TestBoundDrainHistory(t *testing.T) {
	step := func(name, status string) any { return map[string]any{"name": name, "status": status} }
	for _, late := range []bool{false, true} {
		steps := []any{"unrelated", step(resumeStep, "done")}
		if late {
			steps = append(steps, step(drainStep, "done"), step(stopStep, "skipped"))
		} else {
			steps = append(steps, step(drainStep, "skipped"))
		}
		steps = append(steps, step(resumeStep, "done"))
		for range 20 {
			steps = append(steps, step(drainStep, "skipped"), step(resumeStep, "done"))
		}
		got := boundDrainHistory(steps)
		if len(got) != 42 || got[0] != "unrelated" || len(boundDrainHistory(got)) != 42 {
			t.Fatal("unexpected journal trim", got)
		}
	}
	if len(boundDrainHistory([]any{step(resumeStep, "done")})) != 1 {
		t.Fatal("malformed journal trimmed")
	}
}

func TestScheduleSkipEvidence(t *testing.T) {
	const declared = "declared job; the platform recreates it on the target"
	row := func(id, reason string) any {
		return map[string]any{"jobId": id, "reason": reason, "name": "fixture schedule"}
	}
	valid := row("declared", declared)
	for _, tc := range []struct {
		name    string
		skipped []any
		failure string
	}{
		{"none", []any{}, ""},
		{"declared", []any{valid}, ""},
		{"missing", nil, "missing skip list"},
		{"bad type", []any{false}, "invalid skip receipt"},
		{"bad identity", []any{row("", declared)}, "invalid skip receipt"},
		{"duplicate", []any{valid, valid}, "invalid skip receipt"},
		{"already captured", []any{row("captured", declared)}, "invalid skip receipt"},
		{"command", []any{row("other", "plugin command job")}, "plugin command"},
		{"process", []any{row("other", "host-bound process schedule")}, "host-bound process"},
		{"payload", []any{row("other", "host exec payload")}, "host execution"},
		{"policy", []any{row("other", "dormant tool policy cannot be restored by this OpenClaw build")}, "dormant tool policy"},
		{"unknown", []any{valid, row("other", declared+"; unsupported")}, "capture failure"},
	} {
		err := scheduleSkipError(map[string]bool{"captured": true}, tc.skipped)
		if tc.failure == "" && err != nil || tc.failure != "" && (err == nil || err.Error() != "incomplete schedule snapshot: "+tc.failure) {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}

func TestIsolatedFallbackIdentity(t *testing.T) {
	valid := platformstate.AgentStoreRecord{Kind: "agent", AgentID: "octogee-unmatched-route", StoreID: "11111111-2222-3333-4444-555555555555", Schema: "agent_router"}
	if !ValidFallbackStore(valid) {
		t.Fatal("valid fallback refused")
	}
	// PostgreSQL only preserves Family on auxiliary stores. Exercise
	// malformed records here before persistence normalizes the fields.
	for name, change := range map[string]func(*platformstate.AgentStoreRecord){
		"family":         func(row *platformstate.AgentStoreRecord) { row.Family = "workboard" },
		"kind":           func(row *platformstate.AgentStoreRecord) { row.Kind = "gateway-state" },
		"similar-name":   func(row *platformstate.AgentStoreRecord) { row.AgentID += "-other" },
		"invalid-id":     func(row *platformstate.AgentStoreRecord) { row.StoreID = "invalid" },
		"invalid-schema": func(row *platformstate.AgentStoreRecord) { row.Schema = "invalid-name" },
		"postgres":       func(row *platformstate.AgentStoreRecord) { row.Schema = "pg_catalog" },
		"public":         func(row *platformstate.AgentStoreRecord) { row.Schema = "public" },
	} {
		t.Run(name, func(t *testing.T) {
			row := valid
			change(&row)
			if ValidFallbackStore(row) {
				t.Fatal("malformed agent admitted as a gateway fallback")
			}
		})
	}
}
