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
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

type agentRow = platformstate.AgentStoreRecord
type anchorStore interface {
	recoveryStore
	allAssignments(context.Context, string) ([]platformstate.GatewayAssignment, error)
	anchors(context.Context, string) ([]agentRow, error)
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
		if alloc.ClaimedByUID != s.uid || alloc.Generation < 1 || alloc.LeaseID == "" || !middleware.ConfiguredCredentialBootstrapAllowed(root, b.GatewayID, b.PodName, s.slug, s.uid) {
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
	if gen != nil && a == nil && u.Gateway != nil && u.Gateway.GatewayID != b.GatewayID &&
		slices.ContainsFunc(rows, func(row agentRow) bool { return row.Kind == "agent" && row.AgentID != fallbackAgent }) {
		return nil, errAnchorDenied
	}
	for _, row := range rows {
		key := anchorKey(row)
		prior, known := existing[key]
		if known && (prior.StoreID != row.StoreID || prior.Schema != row.Schema) || !known && shared && a.State != "serving" {
			return nil, errAnchorConflict
		}
		if !shared && gen == nil && !known {
			for _, foreign := range s.rows {
				if anchorKey(foreign) == key {
					return nil, errAnchorConflict
				}
			}
		}
	}
	existingProject, archived, err := s.projectAnchors(ctx, tx)
	if err != nil {
		return nil, err
	}
	// An isolated gateway refuses to stop until it reads back every agent it reported.
	deleted := func(row agentRow) bool {
		return shared && row.AgentID != "octogee-"+s.slug+"-coach" && !existingProject[row.AgentID]
	}
	if a != nil && a.State == "serving" && u.Gateway != nil && u.Gateway.GatewayID == b.GatewayID {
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
		for _, row := range owned {
			if !fenced && row.Kind == "agent" && (deleted(row) || !configured[row.AgentID] && !archived[row.AgentID]) {
				if err := tx.deleteAnchor(ctx, s.uid, anchorKey(row)); err != nil {
					return nil, err
				}
			}
		}
	}
	for _, row := range rows {
		if deleted(row) {
			continue
		}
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
		w.WriteHeader(204)
	default:
		server.WriteJSON(w, 200, result)
	}
}

// Use the same definition for admission during transfer and retention
// during later roster reconciliation.
func (s *anchorSession) projectAnchors(ctx context.Context, tx anchorStore) (existing, archived map[string]bool, err error) {
	projects, err := tx.ListWorkspaceProjects(ctx, s.slug)
	if err != nil {
		return nil, nil, err
	}
	existing, archived = map[string]bool{}, map[string]bool{}
	for _, project := range projects {
		id := "octogee-" + s.slug + "-proj-" + project.ProjectSlug + "-coach"
		existing[id] = true
		if project.OwnerUID == s.uid && project.Agent != nil && (str(project.Status) == "archived" || str(project.CommercialLifecycleStatus) == "archived") {
			archived[id] = true
		}
	}
	return existing, archived, nil
}
