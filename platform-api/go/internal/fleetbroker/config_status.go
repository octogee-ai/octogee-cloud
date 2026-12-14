package fleetbroker

import (
	"context"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"regexp"
	"time"
)

var configCommitID = regexp.MustCompile("^[0-9a-f]{7,64}$")
var configHashID = regexp.MustCompile("^(?:sha256:)?[0-9a-f]{64}$")
var configErrorCode = regexp.MustCompile("^[a-z0-9][a-z0-9-]{0,79}$")
var configVersion = regexp.MustCompile("^[A-Za-z0-9._+-]{1,80}$")

func observedConfig(raw recoveryObject) recoveryObject {
	switch raw["state"] {
	case "clean", "dirty", "syncing", "error", "unavailable":
	default:
		return nil
	}
	out := recoveryObject{"state": raw["state"]}
	for k, value := range raw {
		text, _ := value.(string)
		valid := false
		switch k {
		case "acceptedCommit", "restoredCommit":
			valid = configCommitID.MatchString(text)
		case "configHash":
			valid = configHashID.MatchString(text)
		case "dirtySince", "lastSyncedAt", "lastErrorAt", "runtimeHealthCheckedAt", "updatedAt":
			_, err := time.Parse(time.RFC3339Nano, text)
			valid = value == nil || len(text) <= 40 && err == nil
		case "lastErrorCode":
			valid = value == nil || configErrorCode.MatchString(text)
		case "doctorResult":
			valid = text == "ok" || text == "error"
		case "bootRecovery":
			valid = text == "none" || text == "recovered" || text == "unavailable"
		case "watcherState":
			valid = text == "running" || text == "stopped"
		case "runtimeReady":
			_, valid = value.(bool)
		case "runtimeHealth":
			valid = text == "repair" || text == "healthy" || text == "unhealthy"
		case "schemaVersion", "rejectedCount", "recoveryCount":
			n, ok := integer(value)
			valid = ok && n >= 0
		case "openclawVersion":
			valid = configVersion.MatchString(text)
		case "openclawForkSha":
			valid = text == "unknown" || configCommitID.MatchString(text)
		default:
			continue
		}
		if !valid {
			return nil
		}
		out[k] = value
	}
	proto, hasProto := raw["dashboardControlProtocol"]
	observed, hasAt := raw["dashboardControlObservedAt"]
	state, hasState := raw["dashboardControlState"]
	if hasState {
		switch state {
		case "ready", "missing", "stale", "invalid":
		default:
			return nil
		}
		out["dashboardControlState"] = state
	}
	if state == "ready" {
		p := asObject(proto)
		date, _ := observed.(string)
		if _, err := time.Parse(time.RFC3339Nano, date); err != nil || len(date) > 40 || p["protocol"] != "openclaw-dashboard-bridge" || !sameInt(p["version"], 1) {
			return nil
		}
		out["dashboardControlProtocol"] = recoveryObject{"protocol": "openclaw-dashboard-bridge", "version": 1}
		out["dashboardControlObservedAt"] = date
	} else if hasProto || hasAt {
		return nil
	}
	return out
}

func acceptedWriter(ctx context.Context, tx FleetBrokerStore, id, podUID, podName, owner string, mounted any) (*platformstate.GatewayAssignment, error) {
	root, err := tx.GetGatewayRoot(ctx, id)
	if err != nil || root == nil {
		return nil, err
	}
	writer := root.EphemeralWriter
	if podUID == "" || podName == "" || writer["podUid"] != podUID || writer["podName"] != podName || writer["exclusion"] != nil {
		return nil, nil
	}
	if root.GatewayClass == "isolated" && owner != "" && str(root.OwnerUID) == owner {
		a, err := tx.GetAssignment(ctx, id, owner)
		if err != nil || a == nil || a.State != "serving" || a.Slug != str(root.BuilderSlug) {
			return nil, err
		}
		return a, nil
	}
	if root.GatewayClass != "shared" || root.OwnerUID != nil || owner != "" {
		return nil, nil
	}
	rows, err := tx.ListAssignments(ctx, id)
	if err != nil || len(rows) != 1 || rows[0].State != "serving" || !sameRecoveryValue(mounted, []string{rows[0].Slug}) {
		return nil, err
	}
	u, err := tx.GetUser(ctx, rows[0].UID)
	if err != nil || u == nil || u.Gateway == nil || u.Gateway.GatewayID != id || str(u.Slug) != rows[0].Slug {
		return nil, err
	}
	return &rows[0], nil
}

func RecordRevisionSystemConfigStatus(ctx context.Context, store FleetBrokerStore, gatewayID, revisionID string, status recoveryObject, podUID, podName, writerUID string, nowMs int64) (bool, error) {
	if revisionID != gatewayID {
		return false, nil
	}
	observed := observedConfig(status)
	if observed == nil {
		return false, nil
	}
	var updated bool
	err := store.Transaction(ctx, "fleet-broker.system-config-status", func(tx FleetBrokerStore) error {
		updated = false
		rt, err := tx.GetFleetRegistry(ctx, gatewayID)
		if err != nil || rt == nil {
			return err
		}
		heartbeat := recoveryObject{}
		for k, v := range rt.Heartbeat {
			heartbeat[k] = v
		}
		checkpoint := asObject(rt.Heartbeat["configStatus"])["acceptedCheckpoint"]
		if observed["state"] == "clean" && gitCommitHexRe.MatchString(stringField(observed, "acceptedCommit")) {
			a, err := acceptedWriter(ctx, tx, gatewayID, podUID, podName, writerUID, rt.Heartbeat["mountedCustomers"])
			if err != nil {
				return err
			}
			if a != nil {
				checkpoint = recoveryObject{"uid": a.UID, "assignmentEpoch": a.Epoch, "podUid": podUID, "commit": observed["acceptedCommit"], "observedAt": nowMs}
			}
		}
		next := recoveryObject{"observedAt": nowMs}
		for k, v := range observed {
			next[k] = v
		}
		if checkpoint != nil {
			next["acceptedCheckpoint"] = checkpoint
		}
		heartbeat["configStatus"] = next
		if err := tx.PatchFleetRegistry(ctx, gatewayID, recoveryObject{"heartbeat": heartbeat}, rt.Revision); err != nil {
			return err
		}
		updated = true
		return nil
	})
	return updated, err
}
