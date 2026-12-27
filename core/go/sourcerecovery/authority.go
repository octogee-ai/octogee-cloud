package sourcerecovery

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"regexp"
	"sort"
	"strings"
)

type Object = map[string]any

var (
	ErrConflict   = errors.New("shared source recovery authority changed")
	slugPattern   = regexp.MustCompile("^[a-z0-9][a-z0-9-]*$")
	schemaPattern = regexp.MustCompile("^[a-z_][a-z0-9_]{0,62}$")
	uuidPattern   = regexp.MustCompile("^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$")
)

type Authority struct {
	Root        Object
	Assignments []Object
	Agents      []Object
	Stores      []Object
}

func Same(a, b any) bool {
	x, e := json.Marshal(a)
	y, f := json.Marshal(b)
	return e == nil && f == nil && string(x) == string(y)
}

func (a Authority) Matches(input Object) bool {
	return input["schedulerStateRecovery"] == true && Same(a.Root, input["root"]) && Same(a.Assignments, input["assignments"]) && Same(a.Stores, input["postgresAgentStores"])
}

func (a Authority) MatchesTarget(target Object) bool {
	return target["schedulerStateRecovery"] == true && Same(target["agents"], a.Agents) && Same(target["postgresAgentStores"], a.Stores)
}

func value[T any](p *T) (v T) {
	if p != nil {
		return *p
	}
	return
}

func identity(r *platformstate.GatewayRoot) (Object, error) {
	if r == nil || r.GatewayID == "" || r.GatewayClass != "shared" || r.OwnerUID != nil || r.BuilderSlug != nil || r.Allocation != nil || r.RetirementClaim != nil || r.DesiredStatus != "running" && r.DesiredStatus != "draining" || r.DesiredRelease <= 0 || value(r.LiveRelease) != r.DesiredRelease {
		return nil, ErrConflict
	}
	return Object{"gatewayId": r.GatewayID, "gatewayClass": r.GatewayClass, "ownerUid": nil, "builderSlug": nil, "desiredStatus": r.DesiredStatus, "liveRelease": r.DesiredRelease, "desiredRelease": r.DesiredRelease, "latestRelease": r.LatestRelease}, nil
}

func coachID(row platformstate.GatewayAssignment) string { return "octogee-" + row.Slug + "-coach" }

func assignmentObject(row platformstate.GatewayAssignment) (Object, error) {
	bytes, err := json.Marshal(row)
	if err != nil {
		return nil, err
	}
	var assignment Object
	if err := json.Unmarshal(bytes, &assignment); err != nil {
		return nil, err
	}
	delete(assignment, "revision")
	return Object{"uid": row.UID, "slug": row.Slug, "assignmentEpoch": row.Epoch, "agentId": coachID(row), "assignment": assignment}, nil
}

func ownerStore(s platformstate.AgentStoreRecord) bool {
	return s.Kind != "gateway-state" && (s.Kind != "agent" || s.AgentID != "octogee-unmatched-route")
}

func storeObject(row platformstate.GatewayAssignment, s platformstate.AgentStoreRecord) Object {
	return Object{"uid": row.UID, "slug": row.Slug, "assignmentEpoch": row.Epoch, "agentId": s.AgentID, "storeId": s.StoreID, "schema": s.Schema}
}

func sortStores(stores []Object) {
	sort.Slice(stores, func(i, j int) bool { return stores[i]["agentId"].(string) < stores[j]["agentId"].(string) })
}

func (a *Authority) addOwner(gw string, row platformstate.GatewayAssignment, u platformstate.PlatformUserRecord, records []platformstate.AgentStoreRecord, projects []platformstate.WorkspaceProject) error {
	uid, slug, coach := row.UID, row.Slug, coachID(row)
	if row.GatewayID != gw || row.State != "serving" || row.Epoch < 0 || !slugPattern.MatchString(slug) || uid == "" || strings.Contains(uid, "/") || u.UID != uid || value(u.Slug) != slug || u.Gateway == nil || u.Gateway.GatewayID != gw || u.OpenClaw.Status != "complete" || u.Fences.Migration != nil || u.Fences.RestoreFence != nil {
		return ErrConflict
	}
	assignment, err := assignmentObject(row)
	if err != nil {
		return err
	}
	prefix := "octogee-" + slug + "-proj-"
	a.Agents = append(a.Agents, Object{"uid": uid, "slug": slug, "assignmentEpoch": row.Epoch, "agentId": coach})
	a.Assignments = append(a.Assignments, assignment)
	required := map[string]bool{coach: true}
	for _, p := range projects {
		if p.Agent != nil && value(p.Status) != "archived" && value(p.CommercialLifecycleStatus) != "archived" {
			required[prefix+p.ProjectSlug+"-coach"] = true
		}
	}
	for _, s := range records {
		if !ownerStore(s) {
			continue
		}
		if s.Kind != "agent" || s.AgentID != coach && (!strings.HasPrefix(s.AgentID, prefix) || !strings.HasSuffix(s.AgentID, "-coach") || !slugPattern.MatchString(s.AgentID)) || value(s.GatewayID) != gw || s.AssignmentEpoch == nil || *s.AssignmentEpoch != row.Epoch || !uuidPattern.MatchString(s.StoreID) || !schemaPattern.MatchString(s.Schema) {
			return ErrConflict
		}
		delete(required, s.AgentID)
		a.Stores = append(a.Stores, storeObject(row, s))
	}
	if len(required) != 0 {
		return ErrConflict
	}
	return nil
}

func pristine(op platformstate.OperationRecord, gw string, owner bool) bool {
	to, _ := op.Input["toGatewayId"].(string)
	return owner && op.Kind == "migrate-user" && op.Status == "pending" && value(op.Origin) == "automatic" && value(op.CreatedBy) == "glm-controller-placement-policy" && op.StartedAt == nil && op.CompletedAt == nil && value(op.Attempts) == 0 && len(op.Steps) == 0 && len(op.AttemptHistory) == 0 && op.Input["fromGatewayId"] == gw && to != "" && to != gw && op.CancellationRequestedAt == nil && op.CutoverCommittedAt == nil && op.RestoreAttempt == nil && op.SchedulerHandoff == nil && op.UserMigrationV2 == nil && op.SourceTransferExecution == nil && op.FirstStartedAt == nil && op.LastProgressAt == nil && op.ResumeCount == nil && op.LastResumedAt == nil && op.Error == nil && op.Output == nil && op.RolledBack == nil
}

func Capture(ctx context.Context, tx *platformstate.Store, r *platformstate.GatewayRoot, id string) (a Authority, err error) {
	return CaptureFor(ctx, tx, r, id, id)
}

func CaptureFor(ctx context.Context, tx *platformstate.Store, r *platformstate.GatewayRoot, id, fenceOwner string) (a Authority, err error) {
	a.Root, err = identity(r)
	if err != nil {
		return
	}
	gw := r.GatewayID
	f := r.RuntimeRestartFence
	if f != nil && (fenceOwner == "" || f["kind"] != "source-recovery" || f["attemptId"] != fenceOwner || f["auditId"] != fenceOwner || f["gatewayId"] != gw) {
		return a, ErrConflict
	}
	rows, err := tx.Gateways.ListAssignments(ctx, gw, 0)
	if err != nil {
		return
	}
	if len(rows) == 0 {
		return a, ErrConflict
	}
	owners := map[string]bool{}
	for _, row := range rows {
		if owners[row.UID] {
			return a, ErrConflict
		}
		owners[row.UID] = true
		u, e := tx.Users.Get(ctx, row.UID)
		if e != nil {
			return a, e
		}
		if u == nil {
			return a, ErrConflict
		}
		stores, e := tx.AgentStores.List(ctx, row.UID)
		if e != nil {
			return a, e
		}
		projects, e := tx.Workspaces.ListProjects(ctx, row.Slug)
		if e != nil {
			return a, e
		}
		if e = a.addOwner(gw, row, *u, stores, projects); e != nil {
			return a, e
		}
	}
	for _, key := range []string{"storeId", "schema", "agentId"} {
		seen := map[any]bool{}
		for _, s := range a.Stores {
			if seen[s[key]] {
				return a, ErrConflict
			}
			seen[s[key]] = true
		}
	}
	sortStores(a.Stores)
	ops, err := tx.Journal.ListOperationsByStatus(ctx, []string{"pending", "running"})
	if err != nil {
		return
	}
	for _, op := range ops {
		uid, _ := op.Input["uid"].(string)
		if op.ID == id || !owners[uid] && op.Input["gatewayId"] != gw && op.Input["fromGatewayId"] != gw && op.Input["toGatewayId"] != gw {
			continue
		}
		if f != nil && pristine(op, gw, owners[uid]) && noEffects(op) {
			continue
		}
		target, e := PairedTarget(ctx, tx, r)
		if e != nil {
			return a, e
		}
		allowed := false
		for _, row := range rows {
			if row.UID != uid {
				continue
			}
			allowed = recoverable(op, row, target)
			if !allowed && op.StallPark != nil {
				allowed, e = parkedPreflight(ctx, tx, op, row, target)
				if e != nil {
					return a, e
				}
			}
			break
		}
		if !allowed {
			return a, ErrConflict
		}
	}
	tasks, err := tx.MigrationTasks.ListByStatus(ctx, []string{"running"})
	if err != nil {
		return
	}
	for _, task := range tasks {
		if task.SourceGatewayID == gw || task.TargetGatewayID == gw {
			return a, ErrConflict
		}
	}
	return a, nil
}
