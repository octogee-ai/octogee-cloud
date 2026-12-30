package fleetbroker

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/usersnapshot"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

type agentRow = platformstate.AgentStoreRecord
type anchorStore interface {
	recoveryStore
	allAssignments(context.Context, string) ([]platformstate.GatewayAssignment, error)
	anchors(context.Context, string) ([]agentRow, error)
	retiredProjectStores(context.Context, string, []string) (map[string]bool, error)
	removedProjectAgents(context.Context, string, []string) (map[string]bool, error)
	recordAnchor(context.Context, string, agentRow) error
	deleteAnchor(context.Context, string, string) error
	patchReceipt(context.Context, *platformstate.OperationRecord, recoveryObject) error
}

func (p *PlatformStateFleetStore) allAssignments(ctx context.Context, uid string) ([]platformstate.GatewayAssignment, error) {
	return p.Store.Gateways.ListAssignmentsForUID(ctx, uid)
}
func (p *PlatformStateFleetStore) anchors(ctx context.Context, uid string) ([]agentRow, error) {
	return p.Store.AgentStores.List(ctx, uid)
}
func (p *PlatformStateFleetStore) retiredProjectStores(ctx context.Context, uid string, ids []string) (map[string]bool, error) {
	return p.Store.AgentStores.RetiredProjectStores(ctx, uid, ids)
}
func (p *PlatformStateFleetStore) removedProjectAgents(ctx context.Context, uid string, ids []string) (map[string]bool, error) {
	return p.Store.AgentStores.RemovedProjectAgents(ctx, uid, ids)
}
func (p *PlatformStateFleetStore) recordAnchor(ctx context.Context, uid string, row agentRow) error {
	return p.Store.AgentStores.Put(ctx, uid, row)
}
func (p *PlatformStateFleetStore) deleteAnchor(ctx context.Context, uid, key string) error {
	return p.Store.AgentStores.Delete(ctx, uid, key)
}
func (p *PlatformStateFleetStore) patchReceipt(ctx context.Context, op *platformstate.OperationRecord, receipt recoveryObject) error {
	intent := recoveryObject{}
	for k, v := range op.RestoreAttempt {
		intent[k] = v
	}
	intent["freshRuntimeStoreReceipt"] = receipt
	return p.Store.Journal.PatchOperation(ctx, op.ID, recoveryObject{"restoreAttempt": intent}, &platformstate.OperationFence{Revision: op.Revision, Statuses: []string{"running"}, HasStartedAt: true, StartedAt: op.StartedAt})
}

const fallbackAgent = "octogee-unmatched-route"

var storeUUID = regexp.MustCompile("^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$")
var storeSchema = regexp.MustCompile("^[a-z_][a-z0-9_]{0,62}$")
var auxiliaryFamilies = []string{"workboard", "logbook", "team-reports"}
var errAnchorConflict = errors.New("agent anchor conflict")
var errAnchorDenied = errors.New("agent anchor authorization changed")
var errInvalidAnchor = errors.New("invalid agent anchor")

func ownsAgent(slug, id string) bool {
	if id == "octogee-"+slug+"-coach" {
		return true
	}
	stem, ok := strings.CutSuffix(id, "-coach")
	pid, has := strings.CutPrefix(stem, "octogee-"+slug+"-proj-")
	return ok && has && validProjectRe.MatchString(pid)
}
func anchorKey(row agentRow) string { k, _ := platformstate.AgentStoreKeyOf(row); return k }
func anchorWire(row agentRow) recoveryObject {
	v := recoveryObject{"storeId": row.StoreID, "schema": row.Schema}
	if row.Kind == "agent" {
		v["agentId"] = row.AgentID
	}
	if row.Kind == "auxiliary" {
		v["family"] = row.Family
	}
	return v
}
func normalizeAnchors(rows []agentRow) recoveryObject {
	agents, aux := []recoveryObject{}, []recoveryObject{}
	result := recoveryObject{}
	for _, row := range rows {
		switch row.Kind {
		case "agent":
			agents = append(agents, anchorWire(row))
		case "gateway-state":
			result["state"] = anchorWire(row)
		case "auxiliary":
			aux = append(aux, anchorWire(row))
		}
	}
	sort.Slice(agents, func(i, j int) bool { return stringField(agents[i], "agentId") < stringField(agents[j], "agentId") })
	result["anchors"] = agents
	if len(aux) > 0 {
		sort.Slice(aux, func(i, j int) bool {
			return slices.Index(auxiliaryFamilies, stringField(aux[i], "family")) < slices.Index(auxiliaryFamilies, stringField(aux[j], "family"))
		})
		result["auxiliary"] = aux
	}
	return result
}

func anchorReport(body recoveryObject, slug string, shared bool) ([]agentRow, map[string]bool, error) {
	configured := map[string]bool{}
	ids, _ := body["configuredAgentIds"].([]any)
	items, _ := body["anchors"].([]any)
	if len(ids) == 0 || len(ids) > 512 || len(items) == 0 || len(items) > 256 {
		return nil, nil, errInvalidAnchor
	}
	for _, raw := range ids {
		id, _ := raw.(string)
		if id == "" || len(id) > 128 || shared && !ownsAgent(slug, id) {
			return nil, nil, errInvalidAnchor
		}
		configured[id] = true
	}
	rows := []agentRow{}
	marked := map[string]bool{}
	add := func(kind string, raw any) bool {
		data := asObject(raw)
		id, _ := data["storeId"].(string)
		schema, _ := data["schema"].(string)
		if !storeUUID.MatchString(id) || !storeSchema.MatchString(schema) {
			return false
		}
		row := agentRow{StoreID: id, Schema: schema, Kind: kind}
		switch kind {
		case "agent":
			row.AgentID, _ = data["agentId"].(string)
			if !configured[row.AgentID] || !ownsAgent(slug, row.AgentID) && (shared || row.AgentID != fallbackAgent) {
				return false
			}
		case "auxiliary":
			row.Family, _ = data["family"].(string)
			if shared || !slices.Contains(auxiliaryFamilies, row.Family) {
				return false
			}
		case "gateway-state":
			if shared {
				return false
			}
		}
		key := anchorKey(row)
		if marked[key] {
			return false
		}
		marked[key] = true
		rows = append(rows, row)
		return true
	}
	for _, v := range items {
		if !add("agent", v) {
			return nil, nil, errInvalidAnchor
		}
	}
	if raw, ok := body["state"]; ok && !add("gateway-state", raw) {
		return nil, nil, errInvalidAnchor
	}
	if raw, ok := body["auxiliary"]; ok {
		arr, ok := raw.([]any)
		if !ok || len(arr) > len(auxiliaryFamilies) {
			return nil, nil, errInvalidAnchor
		}
		for _, v := range arr {
			if !add("auxiliary", v) {
				return nil, nil, errInvalidAnchor
			}
		}
	}
	return rows, configured, nil
}

type anchorSession struct {
	bound      middleware.BoundTenant
	body       recoveryObject
	uid, slug  string
	report     bool
	now        int64
	user       *platformstate.PlatformUserRecord
	root       *platformstate.GatewayRoot
	assignment *platformstate.GatewayAssignment
	runtime    *platformstate.FleetRegistryRecord
	rows       []agentRow
}

func (s *anchorSession) load(ctx context.Context, tx anchorStore) error {
	b := s.bound
	root, err := tx.GetGatewayRoot(ctx, b.GatewayID)
	if err != nil {
		return err
	}
	if root == nil || root.RetirementClaim != nil || root.RuntimeRestartFence != nil || root.DesiredStatus != "running" && !(root.GatewayClass == "shared" && root.DesiredStatus == "draining") {
		return errAnchorDenied
	}
	s.root = root
	if s.uid == "" && root.GatewayClass == "isolated" {
		s.uid = str(root.OwnerUID)
	}
	if !isSafeDocID(s.uid) || !isValidSlug(s.slug) || b.PodUID == "" || !gatewayPod(b) {
		return errAnchorDenied
	}
	switch root.GatewayClass {
	case "shared":
		if b.OwnerUID != "" || root.OwnerUID != nil || root.BuilderSlug != nil {
			return errAnchorDenied
		}
	case "isolated":
		if str(root.OwnerUID) != s.uid || str(root.BuilderSlug) != s.slug || b.OwnerUID != "" && b.OwnerUID != s.uid {
			return errAnchorDenied
		}
	default:
		return errAnchorDenied
	}
	s.user, err = tx.GetUser(ctx, s.uid)
	if err != nil {
		return err
	}
	if s.user == nil || str(s.user.Slug) != s.slug {
		return errAnchorDenied
	}
	s.assignment, err = tx.GetAssignment(ctx, b.GatewayID, s.uid)
	if err != nil {
		return err
	}
	if s.assignment != nil && s.assignment.Slug != s.slug {
		return errAnchorDenied
	}
	s.runtime, err = tx.GetFleetRegistry(ctx, b.GatewayID)
	if err != nil {
		return err
	}
	if s.runtime == nil {
		return errAnchorDenied
	}
	s.rows, err = tx.anchors(ctx, s.uid)
	return err
}

func (s *anchorSession) ordinary(ctx context.Context, tx anchorStore) (recoveryObject, error) {
	b, root, u, a := s.bound, s.root, s.user, s.assignment
	shared := root.GatewayClass == "shared"
	if u.Fences.RestoreFence["freshRuntimeStores"] == true || candidatePreparing(s.runtime) {
		return nil, errAnchorDenied
	}
	var gen, epoch *int
	if shared {
		if u.Gateway == nil || u.Gateway.GatewayID != b.GatewayID || a == nil || a.State != "serving" && a.State != "quiescing" {
			return nil, errAnchorDenied
		}
		if s.report && (!sameInt(s.body["assignmentEpoch"], int64(a.Epoch)) || s.body["assignmentState"] != a.State) {
			return nil, errAnchorDenied
		}
		epoch = &a.Epoch
	} else if alloc := root.Allocation; alloc != nil {
		if alloc.ClaimedByUID != s.uid || alloc.Generation < 1 || alloc.LeaseID == "" || !middleware.ConfiguredCredentialBootstrapAllowed(root, b.GatewayID, b.PodName, s.slug, s.uid, b.PodUID) {
			return nil, errAnchorDenied
		}
		gen = &alloc.Generation
	} else {
		if u.Fences.Migration != nil || a == nil || a.State != "serving" || u.Gateway == nil || u.Gateway.GatewayID != b.GatewayID || writerRefusal(root, s.runtime, b, s.now) != "" {
			return nil, errAnchorDenied
		}
		epoch = &a.Epoch
	}
	if requested, ok := s.body["assignmentEpoch"]; ok && (a == nil || !sameInt(requested, int64(a.Epoch))) {
		return nil, errAnchorDenied
	}
	owned := []agentRow{}
	existing := map[string]agentRow{}
	for _, row := range s.rows {
		if shared {
			if row.Kind != "agent" || !ownsAgent(s.slug, row.AgentID) {
				continue
			}
			if a.State == "quiescing" && (str(row.GatewayID) != b.GatewayID || row.AssignmentEpoch == nil || *row.AssignmentEpoch != a.Epoch) {
				return nil, errAnchorConflict
			}
		} else if str(row.GatewayID) != b.GatewayID || gen != nil && (row.Generation == nil || *row.Generation != *gen) || gen == nil && (row.Generation != nil || row.AssignmentEpoch == nil || *row.AssignmentEpoch != *epoch) {
			continue
		}
		if !storeUUID.MatchString(row.StoreID) || !storeSchema.MatchString(row.Schema) {
			return nil, errAnchorConflict
		}
		existing[anchorKey(row)] = row
		owned = append(owned, row)
	}
	if !s.report {
		result := normalizeAnchors(owned)
		if ids, _ := s.body["configuredAgentIds"].([]any); len(ids) > 0 {
			if len(ids) > 512 {
				return nil, errInvalidAnchor
			}
			projects, err := s.projectAgents(ctx, tx)
			if err != nil {
				return nil, err
			}
			generations := map[string]string{}
			var absent []string
			for _, v := range ids {
				id, _ := v.(string)
				if !shared && projects[id] == nil && id != "octogee-"+s.slug+"-coach" && ownsAgent(s.slug, id) {
					absent = append(absent, id)
				}
				if p := projects[id]; p != nil && p.OwnerUID == s.uid && p.Agent != nil && str(p.Status) != "archived" && str(p.CommercialLifecycleStatus) != "archived" && (p.PendingDeletion == nil || !*p.PendingDeletion) {
					generations[id] = p.StoreGeneration
				}
			}
			result["projectStoreGenerations"] = generations
			// Absence alone is never evidence of a committed deletion. Only
			// isolated shutdown reads can use the account's retirement record.
			if len(absent) > 0 {
				removed, err := tx.removedProjectAgents(ctx, s.uid, absent)
				if err != nil {
					return nil, err
				}
				var detached []string
				for _, id := range absent {
					if removed[id] {
						detached = append(detached, id)
					}
				}
				if len(detached) > 0 {
					result["removedProjectAgentIds"] = detached
				}
			}
		}
		if shared {
			result["assignment"] = recoveryObject{"uid": s.uid, "epoch": a.Epoch, "state": a.State}
			result["builderToShared"] = false
		}
		return result, nil
	}
	rows, configured, err := anchorReport(s.body, s.slug, shared)
	if err != nil {
		return nil, err
	}
	// The user's stores belong to the gateway that holds the user. An allocated
	// gateway also reports before a move commits and after the user has left.
	if gen != nil && u.Gateway != nil && u.Gateway.GatewayID != b.GatewayID &&
		slices.ContainsFunc(rows, func(row agentRow) bool { return row.Kind == "agent" && row.AgentID != fallbackAgent }) {
		return nil, errAnchorDenied
	}
	coach := "octogee-" + s.slug + "-coach"
	isProject := func(row agentRow) bool {
		return row.Kind == "agent" && row.AgentID != coach && row.AgentID != fallbackAgent
	}
	reconcile := a != nil && a.State == "serving" && u.Gateway != nil && u.Gateway.GatewayID == b.GatewayID
	var projects map[string]*platformstate.WorkspaceProject
	if slices.ContainsFunc(rows, isProject) || (reconcile && slices.ContainsFunc(owned, isProject)) {
		projects, err = s.projectAgents(ctx, tx)
		if err != nil {
			return nil, err
		}
	}
	// A slug may be reused while a previous gateway report is still in flight.
	// Only candidate identities need the retirement check, in one bounded query.
	var candidates, missing []string
	for _, row := range rows {
		if !shared && isProject(row) && projects[row.AgentID] == nil {
			missing = append(missing, row.AgentID)
		}
		if isProject(row) && existing[anchorKey(row)].StoreID != row.StoreID {
			candidates = append(candidates, row.StoreID)
		}
	}
	var retired map[string]bool
	if len(candidates) != 0 {
		retired, err = tx.retiredProjectStores(ctx, s.uid, candidates)
		if err != nil {
			return nil, err
		}
	}
	var removed map[string]bool
	if len(missing) > 0 {
		removed, err = tx.removedProjectAgents(ctx, s.uid, missing)
		if err != nil {
			return nil, err
		}
	}
	accepted := rows[:0]
	registrations := 0
	births := asObject(s.body["projectStoreBirths"])
	for _, row := range rows {
		key := anchorKey(row)
		prior, known := existing[key]
		// Withholding a legacy unproven row must not bypass custody fences.
		if !known && shared && a.State != "serving" {
			return nil, errAnchorConflict
		}
		if !shared && gen == nil && !known {
			for _, foreign := range s.rows {
				if anchorKey(foreign) == key {
					return nil, errAnchorConflict
				}
			}
		}
		if known && (prior.StoreID != row.StoreID || prior.Schema != row.Schema) {
			return nil, errAnchorConflict
		}
		// Shared mounts report the desired snapshot. Builder checkpoints report
		// the on-disk roster, which may include a project awaiting detachment.
		if isProject(row) {
			project := projects[row.AgentID]
			// An isolated gateway must read back its legacy on-disk roster
			// before shutdown. A recorded deletion wins even if a delayed
			// report names a different, previously unregistered store.
			if project == nil {
				if !shared && removed[row.AgentID] && s.body["supportsRemovedProjectAgentIds"] != true {
					// Older supervisors cannot reconcile a dropped row at
					// shutdown. Do not acknowledge an unreadable checkpoint.
					return nil, errAnchorConflict
				}
				if !shared && !removed[row.AgentID] {
					if retired[row.StoreID] {
						return nil, errAnchorConflict
					}
					accepted = append(accepted, row)
				}
				continue
			}
			if project.OwnerUID != s.uid || project.Agent == nil && !known {
				return nil, errAnchorConflict
			}
			// A previously matched binding can outlive agent detachment.
			// Preserve its identity while accepting the other Shared rows.
			if shared && project.Agent == nil {
				continue
			}
			if !known && project.PendingDeletion != nil && *project.PendingDeletion {
				// Isolated supervisors cache successful checkpoints by digest.
				// Force a retry if deletion is canceled with an unchanged file.
				if !shared {
					return nil, errAnchorConflict
				}
				continue
			}
			refused := retired[row.StoreID]
			if !refused && !known && project.StoreGeneration != "" {
				// A Shared report can omit a project. Isolated checkpoints
				// are cached on success and must read back in full.
				if shared && births[row.StoreID] == nil {
					continue
				}
				refused = births[row.StoreID] != project.StoreGeneration
				if !refused {
					registrations++
				}
			}
			if refused {
				return nil, errAnchorConflict
			}
		}
		accepted = append(accepted, row)
	}
	if reconcile {
		fenced, err := checkpointFenced(ctx, tx, u, true)
		if err != nil {
			return nil, err
		}
		if !fenced && u.Fences.PendingNativeSchedulerRetirement != nil {
			moves, err := tx.ListOperationsForUID(ctx, s.uid, "migrate-user", []string{"running"})
			if err != nil {
				return nil, err
			}
			fenced = len(moves) > 0
		}
		// A missing token or failed activation can temporarily omit a project from
		// the runtime roster. Keep its store even during pending deletion since
		// a move can interrupt removal. FinalizeRemoval deletes the anchor and
		// project together before the slug can be reused.
		for _, row := range owned {
			if !fenced && row.Kind == "agent" && row.AgentID != coach && (shared || !configured[row.AgentID]) && projects[row.AgentID] == nil {
				if err := tx.deleteAnchor(ctx, s.uid, anchorKey(row)); err != nil {
					return nil, err
				}
			}
		}
	}
	for _, row := range accepted {
		row.GatewayID = &b.GatewayID
		row.Generation = gen
		row.AssignmentEpoch = epoch
		row.RecordedAt = s.now
		if shared {
			row.Generation = existing[anchorKey(row)].Generation
		}
		if err := tx.recordAnchor(ctx, s.uid, row); err != nil {
			return nil, err
		}
	}
	if registrations > 0 {
		return recoveryObject{"projectRegistrations": registrations, "gatewayClass": root.GatewayClass}, nil
	}
	return nil, nil
}

func handleAgentAnchors(w http.ResponseWriter, r *http.Request, d FleetDeps, report bool) {
	body, b, ok := readFleetCall(w, r)
	if !ok {
		return
	}
	if revision, ok := body["revisionId"]; ok && revision != "" && revision != b.GatewayID {
		server.WriteError(w, 403, "forbidden")
		return
	}
	now := time.Now
	if d.Now != nil {
		now = d.Now
	}
	var result recoveryObject
	ctx := r.Context()
	_, fresh := body["freshRuntimeStoreRestore"]
	runTx := d.Store.Transaction
	if !report && !fresh {
		runTx = d.Store.ReadTransaction
	}
	err := runTx(ctx, "fleet-broker.agent-anchors", func(store FleetBrokerStore) error {
		tx, ok := store.(anchorStore)
		if !ok {
			return errPreflight
		}
		s := anchorSession{uid: stringField(body, "uid"), slug: stringField(body, "slug"), body: body, bound: b, report: report, now: now().UnixMilli()}
		var err error
		result, err = s.run(ctx, tx, fresh)
		return err
	})
	switch {
	case errors.Is(err, errAnchorDenied):
		server.WriteError(w, 403, "forbidden")
	case errors.Is(err, errInvalidAnchor):
		server.WriteError(w, 400, "invalid_agent_anchors")
	case errors.Is(err, errAnchorConflict):
		code := "agent_anchor_conflict"
		if fresh {
			code = "fresh_runtime_store_conflict"
		}
		server.WriteError(w, 409, code)
	case err != nil:
		server.WriteError(w, 503, "store_unavailable")
	case report:
		// A serializable retry replaces the result. Emit only after commit,
		// without request identity, store identifiers or submitted proofs.
		if count, _ := result["projectRegistrations"].(int); count > 0 && d.Logger != nil {
			d.Logger.Info("Project store registration committed", recoveryObject{"gatewayClass": result["gatewayClass"], "count": count})
		}
		w.WriteHeader(204)
	default:
		server.WriteJSON(w, 200, result)
	}
}

func (s *anchorSession) projectAgents(ctx context.Context, tx anchorStore) (map[string]*platformstate.WorkspaceProject, error) {
	projects, err := tx.ListWorkspaceProjects(ctx, s.slug)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]*platformstate.WorkspaceProject, len(projects))
	for i := range projects {
		project := &projects[i]
		byID["octogee-"+s.slug+"-proj-"+project.ProjectSlug+"-coach"] = project
	}
	return byID, nil
}

// Transfer every store. Only project agents absent from the authenticated
// serving snapshot can be left out of the activation configuration.
func (s *anchorSession) transferProjectState(ctx context.Context, tx anchorStore, known map[string]agentRow, out recoveryObject) error {
	projects, err := tx.ListWorkspaceProjects(ctx, s.slug)
	if err != nil {
		return err
	}
	creds, err := tx.ProjectAgents(ctx, s.uid)
	if err != nil {
		return err
	}
	rows, _ := usersnapshot.Agents(projects, creds, s.uid)
	serving := make(map[string]bool, len(rows))
	for _, row := range rows {
		serving[stringField(row, "projectId")] = usersnapshot.Serves(row)
	}
	var archived, inactive []string
	for _, pr := range projects {
		id := "octogee-" + s.slug + "-proj-" + pr.ProjectSlug + "-coach"
		if _, ok := known[id]; !ok || pr.OwnerUID != s.uid {
			continue
		}
		if pr.Agent != nil && (str(pr.Status) == "archived" || str(pr.CommercialLifecycleStatus) == "archived") {
			archived = append(archived, id)
		} else if !serving[pr.ProjectSlug] {
			inactive = append(inactive, id)
		}
	}
	if len(archived) > 0 {
		slices.Sort(archived)
		out["archivedAgentIds"] = archived
	}
	if len(inactive) > 0 {
		slices.Sort(inactive)
		out["inactiveProjectAgentIds"] = inactive
	}
	return nil
}
