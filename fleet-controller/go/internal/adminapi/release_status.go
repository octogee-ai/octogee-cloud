package adminapi

import (
	"net/http"
	"regexp"
	"sort"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

type releaseStatusGateway struct {
	GatewayID        string   `json:"gatewayId"`
	IsDefault        bool     `json:"isDefault"`
	DesiredStatus    *string  `json:"desiredStatus"`
	DesiredRelease   *int     `json:"desiredRelease"`
	LiveRelease      *int     `json:"liveRelease"`
	DesiredImageTag  *string  `json:"desiredImageTag"`
	RuntimeRelease   *int     `json:"runtimeRelease"`
	RuntimeLifecycle *string  `json:"runtimeLifecycle"`
	HeartbeatStatus  *string  `json:"heartbeatStatus"`
	HeartbeatVersion *string  `json:"heartbeatVersion"`
	LastHeartbeatAt  *float64 `json:"lastHeartbeatAt"`
	SleepState       *string  `json:"sleepState,omitempty"`
	Observation      string   `json:"observation"`
	sleep            *platformstate.GatewaySleepState
}

type releaseCounts struct {
	Status    string   `json:"status"`
	Serving   int      `json:"serving"`
	Converged int      `json:"converged"`
	Excluded  int      `json:"excluded"`
	Blockers  []string `json:"blockers"`
}
type releaseStatus struct {
	DefaultGatewayID *string                `json:"defaultGatewayId"`
	DefaultSelection string                 `json:"defaultSelection"`
	Gateways         []releaseStatusGateway `json:"gateways"`
	Summary          releaseCounts          `json:"summary"`
}

func handleReleaseStatus(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("targetSourceSha") {
			serveFleetState(w, r, deps, true)
			return
		}
		now := deps.Now().UnixMilli()
		var snapshot releaseStatus
		err := deps.Store.Transaction(r.Context(), platformstate.TransactionOptions{ReadOnly: true, Label: "admin.release-status"}, func(tx *platformstate.Store) error {
			roots, err := tx.Gateways.ListRoots(r.Context(), platformstate.GatewayRootFilter{})
			if err != nil {
				return err
			}
			runtimes, err := tx.FleetRegistry.List(r.Context(), "")
			if err != nil {
				return err
			}
			tags, err := tx.Gateways.DesiredImageTags(r.Context())
			if err != nil {
				return err
			}
			var sleepByID map[string]*platformstate.GatewaySleepState
			if tx.SleepState != nil {
				rows, err := tx.SleepState.List(r.Context())
				if err != nil {
					return err
				}
				sleepByID = make(map[string]*platformstate.GatewaySleepState, len(rows))
				for i := range rows {
					sleepByID[rows[i].GatewayID] = &rows[i]
				}
			}
			snapshot = projectReleaseStatus(roots, runtimes, tags, now, sleepByID)
			return nil
		})
		if err != nil {
			writeClientError(w, 500, errInternalError, err.Error())
			return
		}
		writeJSON(w, 200, snapshot)
	}
}

func projectReleaseStatus(roots []platformstate.GatewayRoot, runtimes []platformstate.FleetRegistryRecord, tags map[string]string, now int64, sleepByID ...map[string]*platformstate.GatewaySleepState) releaseStatus {
	var sleepMap map[string]*platformstate.GatewaySleepState
	if len(sleepByID) > 0 {
		sleepMap = sleepByID[0]
	}
	sort.Slice(roots, func(i, j int) bool { return roots[i].GatewayID < roots[j].GatewayID })
	byID := make(map[string]*platformstate.FleetRegistryRecord, len(runtimes))
	for i := range runtimes {
		byID[runtimes[i].GatewayID] = &runtimes[i]
	}
	out := releaseStatus{DefaultSelection: "unconfigured", Gateways: make([]releaseStatusGateway, 0, len(roots)), Summary: releaseCounts{Blockers: []string{}}}
	// Membership is determined before validation, so an invalid first member
	// remains visible instead of silently selecting a different default.
	selected := -1
	for i, r := range roots {
		if r.GatewayClass == "shared" && slugPattern.MatchString(r.GatewayID) && (r.DesiredStatus == "running" || r.DesiredStatus == "paused" || r.DesiredStatus == "draining") {
			if selected < 0 || r.DesiredStatus == "running" {
				selected = i
			}
			if r.DesiredStatus == "running" {
				break
			}
		}
	}
	if selected >= 0 {
		out.DefaultGatewayID = &roots[selected].GatewayID
		out.DefaultSelection = "selected"
		if !validReleaseRoot(&roots[selected]) {
			out.DefaultSelection = "invalid"
		}
	}
	counts := &out.Summary
	if out.DefaultSelection != "selected" {
		counts.Blockers = append(counts.Blockers, "default gateway: "+out.DefaultSelection)
	} else if roots[selected].DesiredStatus == "paused" {
		counts.Blockers = append(counts.Blockers, "default gateway: paused")
	}
	for i := range roots {
		root := &roots[i]
		id := root.GatewayID
		row := releaseStatusGateway{GatewayID: id, IsDefault: i == selected && out.DefaultSelection == "selected", Observation: "invalid-root"}
		if validReleaseRoot(root) {
			row.DesiredStatus, row.DesiredRelease, row.LiveRelease = &root.DesiredStatus, &root.DesiredRelease, root.LiveRelease
			if tag, ok := tags[id]; ok {
				row.DesiredImageTag = &tag
			}
			if ss := sleepMap[id]; ss != nil {
				row.sleep = ss
				state := ss.SleepState
				row.SleepState = &state
			}
			row.readRuntime(byID[id])
			row.Observation = row.observe(now)
		}
		out.Gateways = append(out.Gateways, row)
		switch row.Observation {
		case "retired", "paused":
			counts.Excluded++
			continue
		case "invalid-root":
		default:
			counts.Serving++
		}
		if row.Observation == "converged" || row.Observation == "sleeping-current" {
			counts.Converged++
		} else {
			counts.Blockers = append(counts.Blockers, id+": "+row.Observation)
		}
	}
	if counts.Serving == 0 {
		counts.Blockers = append(counts.Blockers, "no serving gateways")
	}
	counts.Status = "converged"
	if len(counts.Blockers) > 0 {
		counts.Status = "incomplete"
	}
	return out
}

func (g *releaseStatusGateway) readRuntime(rt *platformstate.FleetRegistryRecord) {
	if rt == nil {
		return
	}
	status := asString(rt.Heartbeat["status"])
	version, hasVersion := rt.Heartbeat["version"].(string)
	at, ok := parseJSONNumberFloat64(rt.Heartbeat["lastHeartbeatAt"])
	if status == "" || rt.Heartbeat["version"] != nil && !hasVersion || !ok || at < -8.64e15 || at > 8.64e15 {
		return
	}
	g.RuntimeRelease, g.RuntimeLifecycle, g.HeartbeatStatus, g.LastHeartbeatAt = &rt.Release, &rt.Lifecycle, &status, &at
	if hasVersion {
		g.HeartbeatVersion = &version
	}
}

func (g *releaseStatusGateway) observe(now int64) string {
	switch {
	case *g.DesiredStatus == "retired" || *g.DesiredStatus == "paused":
		return *g.DesiredStatus
	case g.DesiredImageTag == nil || *g.DesiredImageTag == "":
		return "missing-release"
	case g.sleep != nil && g.sleep.SleepState == platformstate.SleepStateSleeping:
		if g.LiveRelease != nil && *g.LiveRelease == *g.DesiredRelease &&
			(g.sleep.SnapshotRelease == nil || *g.sleep.SnapshotRelease == int64(*g.DesiredRelease)) &&
			g.sleep.WakeMode != platformstate.WakeModeColdUpgrade {
			return "sleeping-current"
		}
		return "sleeping-behind"
	case g.RuntimeRelease == nil:
		return "missing-runtime"
	case g.LiveRelease == nil || *g.LiveRelease != *g.DesiredRelease:
		return "rolling"
	case *g.RuntimeRelease != *g.DesiredRelease:
		return "runtime-stale"
	case *g.RuntimeLifecycle != "serving":
		return "not-serving"
	case *g.HeartbeatStatus != "ready":
		return "unhealthy"
	case float64(now)-*g.LastHeartbeatAt > float64(surge.GatewayUnreachableAfterMs):
		return "heartbeat-stale"
	}
	tag, _, _ := strings.Cut(*g.DesiredImageTag, "@")
	current, _, _ := strings.Cut(ptrStringValue(g.HeartbeatVersion), "@")
	if g.HeartbeatVersion == nil || tag != current {
		return "version-drift"
	}
	return "converged"
}

var revisionSuffix = regexp.MustCompile(`-r[1-9][0-9]*$`)

func validReleaseRoot(r *platformstate.GatewayRoot) bool {
	if !slugPattern.MatchString(r.GatewayID) || revisionSuffix.MatchString(r.GatewayID) || r.ConfigSchemaVersion != 1 {
		return false
	}
	switch r.DesiredStatus {
	case "paused", "running", "draining", "retired":
	default:
		return false
	}
	if r.Profile != nil && *r.Profile != r.ImageProfile || r.SizingTier != nil && *r.SizingTier != "s" && *r.SizingTier != "m" && *r.SizingTier != "l" ||
		r.AgentStoreShardID != nil && !platformstate.IsValidAgentStoreShardID(*r.AgentStoreShardID) {
		return false
	}
	if !validReleaseOverrides(r) {
		return false
	}
	switch r.GatewayClass {
	case "shared":
		return r.ImageProfile == "standard" && r.OwnerUID == nil && r.BuilderSlug == nil && r.Allocation == nil
	case "isolated":
		if r.ImageProfile != "isolated" || ptrStringValue(r.OwnerUID) == "" || ptrStringValue(r.BuilderSlug) == "" {
			return false
		}
		a := r.Allocation
		return a == nil || a.Kind == "disposable-builder" && a.SchemaVersion == 1 && a.Generation > 0 && a.LeaseID != "" && a.ClaimedByUID == *r.OwnerUID && (a.EphemeralHomeGiB == nil || *a.EphemeralHomeGiB > 0)
	}
	return false
}

// The PostgreSQL root decoder validates the scalar column types. These
// remaining shape checks match the mutable configuration read by release-status.
func validReleaseOverrides(r *platformstate.GatewayRoot) bool {
	if name := ptrStringValue(r.ServiceAccountName); name != "" {
		if !isValidGatewayID(name) {
			return false
		}
		switch name {
		case "default", "octogee-api", "octogee-gateway", "octogee-cron", "glm-controller", "llm-broker", "octogee-glm-controller":
			return false
		}
		for _, prefix := range []string{"octogee-gw-", "octogee-gateway-"} {
			if strings.HasPrefix(name, prefix) && name != prefix+r.GatewayID {
				return false
			}
		}
	}
	if v, ok := r.ServiceAccount["create"]; ok {
		if _, ok := v.(bool); !ok {
			return false
		}
	}
	if value, ok := r.ServiceAccount["annotations"]; ok {
		entries, ok := value.(map[string]any)
		if !ok {
			return false
		}
		for _, item := range entries {
			if _, ok := item.(string); !ok {
				return false
			}
		}
	}
	for k, v := range r.BuilderAccess {
		switch k {
		case "controlUiEnabled", "allowPasswordlessSudo":
			if _, ok := v.(bool); !ok {
				return false
			}
		case "controlIdentity":
			if v != "per-user" && v != "shared-operator" {
				return false
			}
		case "reason", "verifiedBy":
			if _, ok := v.(string); !ok {
				return false
			}
		case "verifiedAt":
			if _, ok := parseJSONNumberFloat64(v); !ok {
				return false
			}
		case "kubeApiServerEgressCidrs":
			cidrs, ok := v.([]any)
			if !ok {
				return false
			}
			for _, entry := range cidrs {
				if asString(entry) == "" {
					return false
				}
			}
		default:
			return false
		}
	}
	for _, key := range []string{"spendWindowUsd", "spendWeekUsd", "requestsPerMinute"} {
		if v := r.ModelBrokerLimits[key]; v != nil {
			if n, ok := parseJSONNumberFloat64(v); !ok || n < 0 {
				return false
			}
		}
	}
	return true
}
