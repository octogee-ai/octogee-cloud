package fleetbroker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"sort"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/usersnapshot"
)

func configuredRoster(ctx context.Context, tx recoveryStore, uid, slug string) ([]string, error) {
	projects, err := tx.ListWorkspaceProjects(ctx, slug)
	if err != nil {
		return nil, err
	}
	creds, err := tx.ProjectAgents(ctx, uid)
	if err != nil {
		return nil, err
	}
	agents, _ := snapshotAgents(projects, creds, uid)
	ids := []string{"octogee-" + slug + "-coach"}
	for _, a := range agents {
		pid := stringField(a, "projectId")
		if usersnapshot.Serves(a) && validProjectRe.MatchString(pid) {
			ids = append(ids, "octogee-"+slug+"-proj-"+pid+"-coach")
		}
	}
	return ids, nil
}

func inventory(rows []agentRow) []any {
	out := make([]any, 0, len(rows))
	for _, row := range rows {
		v := anchorWire(row)
		v["kind"] = row.Kind
		v["gatewayId"] = nil
		v["generation"] = nil
		v["assignmentEpoch"] = nil
		v["recordedAt"] = row.RecordedAt
		if row.GatewayID != nil {
			v["gatewayId"] = *row.GatewayID
		}
		if row.Generation != nil {
			v["generation"] = *row.Generation
		}
		if row.AssignmentEpoch != nil {
			v["assignmentEpoch"] = *row.AssignmentEpoch
		}
		out = append(out, v)
	}
	return out
}

func (s *anchorSession) fresh(ctx context.Context, tx anchorStore) (recoveryObject, error) {
	op, err := s.restoreOperation(ctx, tx)
	if err != nil {
		return nil, err
	}
	auth, err := s.dispatched(op)
	if err != nil {
		return nil, err
	}
	req := asObject(s.body["freshRuntimeStoreRestore"])
	if req["migrationId"] != auth["migrationId"] || req["attemptId"] != auth["attemptId"] || s.body["uid"] != s.uid || !sameInt(req["assignmentEpoch"], int64(s.assignment.Epoch)) {
		return nil, errAnchorDenied
	}
	roster, err := configuredRoster(ctx, tx, s.uid, s.slug)
	if err != nil {
		return nil, err
	}
	slices.Sort(roster)
	supplied, _ := s.body["configuredAgentIds"].([]any)
	ids := make([]string, len(supplied))
	for i, v := range supplied {
		ids[i], _ = v.(string)
	}
	slices.Sort(ids)
	if !slices.Equal(ids, roster) {
		return nil, errAnchorConflict
	}
	receipt := asObject(op.RestoreAttempt["freshRuntimeStoreReceipt"])
	_, reserved := op.RestoreAttempt["freshRuntimeStoreReceipt"]
	source, loaded := receipt["sourceAnchors"].([]any)
	if reserved {
		if receipt["podUid"] != s.bound.PodUID || !sameRecoveryValue(receipt["roster"], roster) || !loaded {
			return nil, errAnchorDenied
		}
	} else {
		if s.report {
			return nil, errAnchorConflict
		}
		source = inventory(s.rows)
		receipt = recoveryObject{"sourceAnchors": source, "podUid": s.bound.PodUID, "roster": roster, "reservedAt": s.now}
	}
	for _, raw := range source {
		v := asObject(raw)
		if !storeUUID.MatchString(stringField(v, "storeId")) || !storeSchema.MatchString(stringField(v, "schema")) {
			return nil, errAnchorConflict
		}
	}
	_, bound := receipt["anchors"]
	if !bound && !sameRecoveryValue(source, inventory(s.rows)) {
		return nil, errAnchorConflict
	}
	if s.report {
		return nil, s.bindFresh(ctx, tx, op, receipt, roster, source, bound)
	}
	fingerprints := []string{}
	transcripts := []recoveryObject{}
	withSources := !bound && op.Input["durableRebuild"] == true && !(s.root.GatewayClass == "isolated" && stringField(op.Input, "sourcePodUid") != "")
	seen := map[string]bool{}
	for _, raw := range source {
		v := asObject(raw)
		for _, part := range []string{"id:" + stringField(v, "storeId"), "schema:" + stringField(v, "schema")} {
			sum := sha256.Sum256([]byte(part))
			fingerprints = append(fingerprints, hex.EncodeToString(sum[:]))
		}
		id := stringField(v, "agentId")
		if !withSources || v["kind"] != "agent" || !slices.Contains(roster, id) {
			continue
		}
		if seen[id] || v["gatewayId"] != op.Input["fromGatewayId"] || v["assignmentEpoch"] != nil && !sameRecoveryValue(v["assignmentEpoch"], op.Input["expectedSourceEpoch"]) {
			return nil, errAnchorConflict
		}
		seen[id] = true
		transcripts = append(transcripts, recoveryObject{"agentId": id, "storeId": v["storeId"], "schema": v["schema"]})
	}
	if withSources && len(transcripts) != len(roster) {
		return nil, errAnchorConflict
	}
	response := recoveryObject{"freshRuntimeStoreState": "staging", "anchors": []any{}, "sourceAnchorFingerprints": fingerprints, "transcriptSources": transcripts}
	if bound {
		if _, ok := receipt["anchors"].([]any); !ok {
			return nil, errAnchorConflict
		}
		response["freshRuntimeStoreState"] = "bound"
		response["anchors"] = receipt["anchors"]
	} else if !reserved {
		if err := tx.patchReceipt(ctx, op, receipt); err != nil {
			return nil, err
		}
		response["freshRuntimeStoreState"] = "new"
	}
	return response, nil
}

func (s *anchorSession) bindFresh(ctx context.Context, tx anchorStore, op *platformstate.OperationRecord, receipt recoveryObject, roster []string, source []any, bound bool) error {
	shared := s.root.GatewayClass == "shared"
	rows, _, err := anchorReport(s.body, s.slug, shared)
	if err != nil {
		return err
	}
	wire := normalizeAnchors(rows)
	agents := wire["anchors"].([]recoveryObject)
	if len(agents) != len(roster) || !shared && wire["state"] == nil {
		return errAnchorConflict
	}
	for i, id := range roster {
		if agents[i]["agentId"] != id {
			return errAnchorConflict
		}
	}
	seen := map[string]bool{}
	for _, raw := range source {
		v := asObject(raw)
		seen[stringField(v, "storeId")] = true
		seen[stringField(v, "schema")] = true
	}
	for _, row := range rows {
		if seen[row.StoreID] || seen[row.Schema] {
			return errAnchorConflict
		}
		seen[row.StoreID] = true
		seen[row.Schema] = true
	}
	aux, ok := wire["auxiliary"].([]recoveryObject)
	if !ok {
		aux = []recoveryObject{}
	}
	sort.Slice(aux, func(i, j int) bool { return stringField(aux[i], "family") < stringField(aux[j], "family") })
	if bound {
		if !sameRecoveryValue(agents, receipt["anchors"]) || !sameRecoveryValue(aux, receipt["auxiliary"]) || !sameRecoveryValue(wire["state"], receipt["state"]) {
			return errAnchorConflict
		}
		return nil
	}
	for _, row := range s.rows {
		if err := tx.deleteAnchor(ctx, s.uid, anchorKey(row)); err != nil {
			return err
		}
	}
	for _, row := range rows {
		row.GatewayID = &s.bound.GatewayID
		row.AssignmentEpoch = &s.assignment.Epoch
		row.RecordedAt = s.now
		if a := s.root.Allocation; a != nil {
			row.Generation = &a.Generation
		}
		if err := tx.recordAnchor(ctx, s.uid, row); err != nil {
			return err
		}
	}
	receipt["anchors"] = agents
	receipt["state"] = wire["state"]
	receipt["auxiliary"] = aux
	receipt["boundAt"] = s.now
	return tx.patchReceipt(ctx, op, receipt)
}
