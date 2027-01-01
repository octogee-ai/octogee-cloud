package adminapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
)

var fleetSections = []string{"config", "sharedPoolAutomation", "users", "gateways", "releases", "assignments", "runtimes", "operations", "migrations", "placementAutomation"}

type fleetRequest struct {
	sections, statuses []string
	target             *ResolvedGatewayRelease
	now                int64
}

func parseFleetRequest(r *http.Request, deps *ServerDeps, q url.Values) (fleetRequest, error) {
	v := fleetRequest{now: deps.Now().UnixMilli(), statuses: []string{"pending", "running"}}
	if q.Has("operationStatus") {
		v.statuses = nil
		for _, s := range strings.Split(q.Get("operationStatus"), ",") {
			switch status := strings.TrimSpace(s); status {
			case "pending", "running", "succeeded", "failed", "rolled-back":
				v.statuses = append(v.statuses, status)
			case "":
			default:
				return v, errors.New("invalid operationStatus")
			}
		}
		if len(v.statuses) == 0 {
			return v, errors.New("operationStatus must not be empty")
		}
	}
	if q.Has("sections") {
		selected := map[string]bool{}
		for _, part := range strings.Split(q.Get("sections"), ",") {
			s := strings.TrimSpace(part)
			if !slices.Contains(fleetSections, s) {
				return v, fmt.Errorf("sections must be a comma-separated list of %s", strings.Join(fleetSections, ", "))
			}
			selected[s] = true
		}
		for _, s := range fleetSections {
			if selected[s] {
				v.sections = append(v.sections, s)
			}
		}
	}
	if q.Has("targetSourceSha") {
		sha := q.Get("targetSourceSha")
		if len(q["targetSourceSha"]) != 1 || !slices.Contains(v.sections, "releases") || !sourceSHAPattern.MatchString(sha) {
			return v, errors.New("targetSourceSha requires a valid SHA and releases section")
		}
		if deps.ReleaseAuthority == nil {
			return v, &HTTPRefusalError{Status: 503, Body: map[string]any{"error": "release authority unavailable"}}
		}
		build, err := deps.ReleaseAuthority.ResolveBySourceSHA(r.Context(), sha)
		if err != nil || build == nil || build.SourceSHA != sha || build.Payload == nil || build.PayloadHash != helm.CanonicalFingerprint(build.Payload) {
			return v, &HTTPRefusalError{Status: 502, Body: map[string]any{"error": "immutable build manifest unavailable"}}
		}
		v.target = build
	}
	return v, nil
}

func (v fleetRequest) want(section string) bool {
	if v.sections == nil {
		return section != "migrations" && section != "placementAutomation"
	}
	return slices.Contains(v.sections, section)
}

func handleGetFleetState(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		serveFleetState(w, r, deps, false)
	}
}

func serveFleetState(w http.ResponseWriter, r *http.Request, deps *ServerDeps, assessmentOnly bool) {
	q := r.URL.Query()
	if assessmentOnly {
		q = url.Values{"sections": {"releases"}, "targetSourceSha": q["targetSourceSha"]}
	}
	query, err := parseFleetRequest(r, deps, q)
	if err != nil {
		if !RespondAuditOrRefusalError(w, err) {
			writeJSON(w, 400, map[string]any{"error": err.Error()})
		}
		return
	}
	var view *fleetSnapshot
	err = deps.Store.Transaction(r.Context(), platformstate.TransactionOptions{ReadOnly: true, Label: "admin.fleet.state"}, func(tx *platformstate.Store) error {
		view = &fleetSnapshot{fleetRequest: query, body: map[string]any{"generatedAt": query.now, "fleetControllerStartedAt": deps.ControllerStartedAt}}
		return view.read(r.Context(), tx)
	})
	if err != nil {
		writeClientError(w, 500, errInternalError, err.Error())
		return
	}
	if query.want("releases") {
		view.publishReleases(r.Context(), deps)
	}
	if query.target != nil {
		w.Header().Set("Cache-Control", "no-store")
	}
	if assessmentOnly {
		writeJSON(w, 200, map[string]any{"gatewayReleaseAssessment": view.body["gatewayReleaseAssessment"]})
		return
	}
	writeJSON(w, 200, view.body)
}

type fleetSnapshot struct {
	fleetRequest
	body        map[string]any
	roots       []platformstate.GatewayRoot
	runtimes    map[string]*platformstate.FleetRegistryRecord
	sleepStates map[string]*platformstate.GatewaySleepState
	assignments []platformstate.GatewayAssignment
	users       map[string]platformstate.PlatformUserRecord
	operations  []platformstate.OperationRecord
	scaler      *platformstate.SharedPoolScalerState
	releases    map[string]map[int]platformstate.GatewayRelease
	decisions   map[string]releaseDecision
}

func (s *fleetSnapshot) read(ctx context.Context, tx *platformstate.Store) error {
	var err error
	if s.sections != nil {
		s.body["sections"] = s.sections
	}
	if s.want("config") || s.want("placementAutomation") {
		cfg, err := tx.Config.GetOrchestrator(ctx)
		if err != nil {
			return err
		}
		if s.want("placementAutomation") {
			var yieldedAt *int64
			if cfg != nil {
				yieldedAt = cfg.PlacementAutomationYieldedAt
			}
			s.body["placementAutomation"] = map[string]any{"owner": "client", "phase": "client", "yieldedAt": yieldedAt}
		}
		if s.want("config") {
			if cfg == nil {
				cfg = &platformstate.OrchestratorConfig{}
			}
			s.body["config"] = map[string]any{"sharedGatewayAutoscaling": cfg.SharedGatewayAutoscaling, "sizingProfiles": nonNilMap(cfg.SizingProfiles), "disposableGatewayIdleMs": cfg.DisposableGatewayIdleMs}
		}
	}
	if s.want("sharedPoolAutomation") || s.target != nil {
		s.scaler, err = tx.ControllerState.GetSharedPoolScaler(ctx)
		if err != nil {
			return err
		}
		if s.want("sharedPoolAutomation") {
			s.body["sharedPoolAutomation"] = s.scaler
		}
	}
	if s.want("gateways") || s.want("releases") {
		s.roots, err = tx.Gateways.ListRoots(ctx, platformstate.GatewayRootFilter{})
		if err != nil {
			return err
		}
		if tx.SleepState != nil {
			rows, err := tx.SleepState.List(ctx)
			if err != nil {
				return err
			}
			s.sleepStates = make(map[string]*platformstate.GatewaySleepState, len(rows))
			for i := range rows {
				s.sleepStates[rows[i].GatewayID] = &rows[i]
			}
		}
	}
	if s.want("users") {
		users, err := tx.Users.ListAll(ctx)
		if err != nil {
			return err
		}
		s.users = make(map[string]platformstate.PlatformUserRecord, len(users))
		rows := make([]map[string]any, 0, len(users))
		for _, u := range users {
			s.users[u.UID] = u
			rows = append(rows, projectFleetUser(u, s.sections != nil))
		}
		s.body["users"] = rows
	} else if s.target != nil {
		var uids []string
		for _, root := range s.roots {
			if root.OwnerUID != nil {
				uids = append(uids, *root.OwnerUID)
			}
		}
		s.users, err = tx.Users.GetMany(ctx, uids)
		if err != nil {
			return err
		}
	}
	if s.want("assignments") || s.target != nil {
		s.assignments, err = tx.Gateways.ListAllAssignments(ctx)
		if err != nil {
			return err
		}
		if s.want("assignments") {
			s.body["assignments"] = s.assignments
		}
	}
	if s.want("runtimes") || s.want("gateways") || s.target != nil {
		runtimes, err := tx.FleetRegistry.List(ctx, "")
		if err != nil {
			return err
		}
		s.runtimes = make(map[string]*platformstate.FleetRegistryRecord, len(runtimes))
		for i := range runtimes {
			s.runtimes[runtimes[i].GatewayID] = &runtimes[i]
		}
		if s.want("runtimes") {
			s.body["runtimes"] = runtimes
		}
	}
	needActive := s.target != nil || s.want("gateways") || s.want("migrations")
	active := []string{"pending", "running"}
	if needActive {
		s.operations, err = tx.Journal.ListOperationsByStatus(ctx, active)
		if err != nil {
			return err
		}
	}
	if s.want("operations") {
		if needActive && slices.Equal(s.statuses, active) {
			s.body["operations"] = s.operations
		} else {
			s.body["operations"], err = tx.Journal.ListOperationsByStatus(ctx, s.statuses)
			if err != nil {
				return err
			}
		}
	}
	if s.want("migrations") {
		rows := []platformstate.OperationRecord{}
		for _, op := range s.operations {
			if op.Kind == "migrate-user" {
				rows = append(rows, op)
			}
		}
		s.body["migrations"] = viewOperations(rows)
	}
	if s.want("gateways") {
		if s.sections == nil {
			s.body["gateways"] = s.roots
		} else {
			s.body["gateways"] = s.gatewayViews()
		}
	}
	if s.want("releases") {
		s.releases, err = tx.Gateways.ListFleetReleases(ctx)
		if err != nil {
			return err
		}
		if s.target != nil {
			return s.assess(ctx, tx)
		}
	}
	return nil
}
func projectFleetUser(u platformstate.PlatformUserRecord, placement bool) map[string]any {
	out := map[string]any{"uid": u.UID, "slug": u.Slug, "admitted": u.Admitted, "accountLifecycle": u.AccountLifecycle, "gateway": nil}
	if u.AgentStoreShardID != nil {
		out["agentStoreShardId"] = u.AgentStoreShardID
	}
	if u.Home.HomeArchive != nil && u.Home.HomeArchive["phase"] != "restored" {
		out["homeArchiveUnderSnapshotCustody"] = true
	}
	p := platformstate.UserProvisioning{Status: u.Provisioning.Status}
	claw := platformstate.UserOpenClawState{ManagedBy: u.OpenClaw.ManagedBy}
	if placement {
		p.StartedAt = u.Provisioning.StartedAt
		claw.Status = u.OpenClaw.Status
		out["gateway"], out["activationLease"], out["home"], out["fences"] = u.Gateway, u.ActivationLease, u.Home, u.Fences
	} else {
		if u.Gateway != nil {
			out["gateway"] = map[string]any{"gatewayId": u.Gateway.GatewayID}
		}
		out["fences"] = platformstate.UserFences{RestoreFence: u.Fences.RestoreFence}
	}
	out["provisioning"], out["openclaw"] = p, claw
	return out
}

type gatewayView struct {
	Sleep map[string]any `json:"sleep,omitempty"`
	platformstate.GatewayRoot
	Kubernetes            map[string]any `json:"kubernetes"`
	Observed              *int64         `json:"kubernetesObservedAt"`
	RetainedRebuildSource bool           `json:"retainedRebuildSource,omitempty"`
	Prewarm               bool           `json:"parkedPrewarmActive"`
}

func (s *fleetSnapshot) gatewayViews() []gatewayView {
	warm := map[string]bool{}
	for _, op := range s.operations {
		if op.Kind == "prewarm-gateway" {
			warm[ptrStringValue(op.GatewayID)] = true
			warm[asString(op.Input["gatewayId"])] = true
		}
	}
	retained := map[string]bool{}
	if s.want("assignments") && s.want("users") {
		roots := make(map[string]*platformstate.GatewayRoot, len(s.roots))
		for i := range s.roots {
			roots[s.roots[i].GatewayID] = &s.roots[i]
		}
		for _, root := range roots {
			if owner, ok := s.users[ptrStringValue(root.OwnerUID)]; ok {
				if id := retainedSourceFor(root, &owner, roots, s.runtimes); id != "" {
					retained[id] = true
				}
			}
		}
		for _, a := range s.assignments {
			delete(retained, a.GatewayID)
		}
	}
	views := make([]gatewayView, 0, len(s.roots))
	for _, root := range s.roots {
		k := map[string]any{"status": "unknown", "totalPods": nil, "readyPods": nil, "ageMs": nil}
		v := gatewayView{GatewayRoot: root, Kubernetes: k, Prewarm: warm[root.GatewayID]}
		v.RetainedRebuildSource = retained[root.GatewayID]
		v.Sleep = sleepSummaryView(gatewaySleepView(root, s.runtimes[root.GatewayID], s.sleepStates[root.GatewayID]))
		if rt := s.runtimes[root.GatewayID]; rt != nil {
			if at, ok := parseJSONNumberInt64(rt.Kubernetes["observedAt"]); ok && at > 0 && at <= s.now {
				v.Observed = &at
				k["ageMs"] = s.now - at
				if s.now-at <= 180000 {
					for _, key := range []string{"status", "totalPods", "readyPods"} {
						k[key] = rt.Kubernetes[key]
					}
				}
			}
		}
		views = append(views, v)
	}
	return views
}
