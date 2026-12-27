package provisioner

import (
	"encoding/json"
	"fmt"
	"maps"
	"strings"
)

func disklessAuthority(a *RestoreAuthority) bool {
	return a != nil && !a.FreshRuntimeStores && a.ExpectedSystemConfigCommit == "" &&
		a.FromGatewayID != "" && a.FromGatewayID != a.GatewayID && strings.HasPrefix(a.OperationID, "builder-return-"+a.FromGatewayID+"-g") &&
		a.MigrationID == "mig-"+a.OperationID && a.Phase == "dispatched" && a.AssignmentEpoch > 0 &&
		a.ClaimStartedAt > 0 && a.ClaimStartedAt == a.DispatchClaimStartedAt && a.DispatchedAt >= a.ClaimStartedAt &&
		a.AttemptID == fmt.Sprintf("%s-%d", a.OperationID, a.ClaimStartedAt)
}

func disklessScope(snap *BrokerUserSnapshot, commits map[string]string) bool {
	a := snap.RestoreAuthority
	return disklessAuthority(a) && a.UID == snap.UID && a.Slug == snap.Slug && a.GatewayID == snap.GatewayID &&
		snap.Status == "complete" && snap.RuntimeReset == nil && snap.RuntimeMutationFenced != nil && *snap.RuntimeMutationFenced &&
		preflightSHA.MatchString(commits["workspace"]) && maps.Equal(snap.RestoreWorkspaceCommits, commits)
}

func parseDisklessDispatch(env *SignedMigrationEnvelope, raw map[string]any, gatewayID string) (freshDispatch, error) {
	d := freshDispatch{}
	snap, err := decodeBrokerUserSnapshot(raw)
	if err != nil || snap == nil || !disklessAuthority(snap.RestoreAuthority) || snap.RestoreAuthority.MigrationID != env.MigrationID || env.Parsed["expectedSystemConfigCommit"] != nil || snap.UID != env.Parsed["uid"] || snap.Slug != env.Slug || snap.GatewayID != gatewayID {
		return d, errFreshDispatch
	}
	d.authority = *snap.RestoreAuthority
	encoded, err := json.Marshal(env.Parsed["workspaceCommits"])
	if err != nil || json.Unmarshal(encoded, &d.workspace) != nil {
		return d, errFreshDispatch
	}
	// Fleet sends the commits alongside the snapshot. The broker independently
	// supplies them from the current restore fence on each subsequent read.
	snap.RestoreWorkspaceCommits = d.workspace
	if !disklessScope(snap, d.workspace) {
		return d, errFreshDispatch
	}
	d.requested = snap
	d.scope, err = acknowledgedRepoScope(snap, d.workspace)
	return d, err
}
