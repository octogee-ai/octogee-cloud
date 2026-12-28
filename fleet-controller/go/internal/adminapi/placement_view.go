package adminapi

import (
	"context"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

const placementRecentOperations = 200

// A short park can leave the old "ready" sample inside the heartbeat TTL.
// GCE updates startedAt on resume even when OpenClaw keeps the same process.
// Match the channel readiness broker: require an observed RUNNING state.
// A missing or transitional power state cannot confirm this wake.
func waitingForVMHeartbeat(rt *platformstate.FleetRegistryRecord) bool {
	if rt == nil || ptrStringValue(rt.Runtime) != "gce-vm" || rt.Heartbeat["status"] != "ready" {
		return false
	}
	started, ok := parseJSONNumberInt64(rt.VM["startedAt"])
	at, reported := parseJSONNumberInt64(rt.Heartbeat["lastHeartbeatAt"])
	if rt.ParkUnsettled() || rt.IdleCoachPending() || rt.VM["status"] != "RUNNING" || !ok || started <= 0 || !reported || at < started {
		return true
	}
	// A responsive supervisor can precede the owner's Mattermost subscription.
	// Empty Builders and older supervisors have no Coach gate.
	if raw := rt.Heartbeat["coachReadyForBoot"]; rt.WakeGateActive() {
		boot, valid := parseJSONNumberInt64(raw)
		return !rt.WakeOwnerMatches() || !valid || boot != started
	}
	return false
}

// VM parking is owned by the VM reconciler. Project its durable intent into
// the same read-only sleep view as pods so placement can request a return
// without treating a suspended VM as a failed or a ready guest.
func gatewaySleepView(root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, pod *platformstate.GatewaySleepState) *platformstate.GatewaySleepState {
	if rt == nil || ptrStringValue(rt.Runtime) != "gce-vm" {
		return pod
	}
	intent, _ := rt.VMHome["idleSleep"].(map[string]any)
	epoch, ok := parseJSONNumberInt64(intent["epoch"])
	if root.DesiredStatus != "running" || root.GatewayClass != "isolated" {
		return nil
	}
	if rt.VMHome["idleSleep"] != nil {
		a := root.Allocation
		generation, _ := parseJSONNumberInt64(intent["generation"])
		if !ok || epoch <= 0 || !rt.HasWakeOwner() || !rt.IdleAssignmentCurrent || root.OwnerUID == nil || root.BuilderSlug == nil ||
			intent["uid"] != *root.OwnerUID || intent["slug"] != *root.BuilderSlug || a == nil || a.Kind != "disposable-builder" ||
			a.ClaimedByUID != *root.OwnerUID || a.LeaseID == "" || intent["leaseId"] != a.LeaseID || generation <= 0 || generation != int64(a.Generation) ||
			asString(intent["instanceId"]) == "" || intent["instanceId"] != rt.VM["instanceId"] {
			return nil
		}
	}
	last, _ := parseJSONNumberInt64(rt.VMHome["idleActivityAt"])
	ss := &platformstate.GatewaySleepState{
		GatewayID: root.GatewayID, SleepState: platformstate.SleepStateSleepingPrep,
		SleepDriver: platformstate.SleepDriverGCESuspend, SleepEpoch: epoch, WakeMode: platformstate.WakeModeSnapshot,
		LastActivityAt: last, LastStateChangeAt: epoch,
	}
	if !ok || epoch <= 0 {
		if last <= 0 {
			return nil
		}
		ss.SleepState = platformstate.SleepStateAwake
		ss.LastStateChangeAt = last
		return ss
	}
	if since, ok := parseJSONNumberInt64(intent["eventFromMs"]); ok && since > 0 {
		ss.LastStateChangeAt = since
	}
	if next, ok := parseJSONNumberInt64(intent["nextWakeAt"]); ok && next > 0 {
		ss.NextScheduledWakeAt = &next
	}
	switch {
	case intent["wakeRequestedAt"] != nil || (intent["prepared"] == true && rt.VMHome["parkRequestedAt"] == nil && rt.VM["status"] == "RUNNING"):
		ss.SleepState = platformstate.SleepStateWaking
		if at, valid := parseJSONNumberInt64(intent["wakeRequestedAt"]); valid && at > ss.LastStateChangeAt {
			ss.LastStateChangeAt = at
		}
	case rt.VM["status"] == "SUSPENDED":
		ss.SleepState = platformstate.SleepStateSleeping
	}
	return ss
}

func sleepSummaryView(s *platformstate.GatewaySleepState) map[string]any {
	if s == nil {
		return nil
	}
	return map[string]any{
		"state":               s.SleepState,
		"driver":              s.SleepDriver,
		"epoch":               s.SleepEpoch,
		"wakeMode":            s.WakeMode,
		"lastActivityAt":      s.LastActivityAt,
		"lastStateChangeAt":   s.LastStateChangeAt,
		"lastWokeAt":          s.LastWokeAt,
		"nextScheduledWakeAt": s.NextScheduledWakeAt,
		"hasSnapshot":         s.SnapshotRef != nil && *s.SnapshotRef != "",
		"snapshotRelease":     s.SnapshotRelease,
		"lastSleepError":      s.LastSleepError,
	}
}

func gatewayTelemetry(root platformstate.GatewayRoot, rt platformstate.FleetRegistryRecord, now int64, sleep ...*platformstate.GatewaySleepState) (string, any, any, []any) {
	heartbeat := rt.Heartbeat
	mounted, _ := heartbeat["mountedCustomers"].([]any)
	if mounted == nil {
		mounted = []any{}
	}
	tag := asString(heartbeat["version"])
	if tag == "" {
		tag = asString(rt.Helm["imageTag"])
	}
	if tag == "" {
		image, _ := rt.VMInstance["image"].(map[string]any)
		tag = asString(image["tag"])
	}
	at, ok := parseJSONNumberInt64(heartbeat["lastHeartbeatAt"])
	var last any
	if ok {
		last = time.UnixMilli(at).UTC().Format(time.RFC3339Nano)
	}
	var ss *platformstate.GatewaySleepState
	if len(sleep) > 0 {
		ss = sleep[0]
	}
	status := asString(heartbeat["status"])
	replicas, applied := parseJSONNumberInt64(rt.VMInstance["replicas"])
	switch {
	case root.DesiredStatus == "paused" || root.DesiredStatus == "retired":
		status = root.DesiredStatus
	case ss != nil && ss.SleepState == platformstate.SleepStateSleeping:
		status = "sleeping"
	case applied && replicas == 0:
		status = "booting"
	case ok && now-at > gatewayUnreachableAfterMs:
		status = "unreachable"
	case status == "" || waitingForVMHeartbeat(&rt):
		status = "booting"
		if root.DesiredStatus == "draining" {
			status = "draining"
		}
	}
	return status, optionalText(tag), last, mounted
}

func optionalText(v string) any {
	if v == "" {
		return nil
	}
	return v
}

func optionalRef(v *string) any {
	if v == nil {
		return nil
	}
	return *v
}

func textRef(v string) *string {
	if v == "" {
		return nil
	}
	return &v
}

type placementSnapshot struct {
	roots       []platformstate.GatewayRoot
	runtimes    []platformstate.FleetRegistryRecord
	sleepStates map[string]*platformstate.GatewaySleepState
	users       []platformstate.PlatformUserRecord
	assignments []platformstate.GatewayAssignment
	accounts    []platformstate.UserAccountRecord
	operations  []platformstate.OperationRecord
	release     *platformstate.PlatformReleaseRecord
	liveRelease map[string]*platformstate.GatewayRelease
	now         time.Time
	sizing      func(uid string) (bool, error)
}

func readPlacementSnapshot(ctx context.Context, deps *ServerDeps) (*placementSnapshot, error) {
	s := &placementSnapshot{now: deps.Now(), liveRelease: map[string]*platformstate.GatewayRelease{}, sleepStates: map[string]*platformstate.GatewaySleepState{}}
	var err error
	if s.roots, err = deps.Store.Gateways.ListRoots(ctx, platformstate.GatewayRootFilter{}); err != nil {
		return nil, err
	}
	if s.runtimes, err = deps.Store.FleetRegistry.List(ctx, ""); err != nil {
		return nil, err
	}
	if deps.Store.SleepState != nil {
		rows, err := deps.Store.SleepState.List(ctx)
		if err != nil {
			return nil, err
		}
		for i := range rows {
			s.sleepStates[rows[i].GatewayID] = &rows[i]
		}
	}
	if s.users, err = deps.Store.Users.ListAll(ctx); err != nil {
		return nil, err
	}
	if s.assignments, err = deps.Store.Gateways.ListAllAssignments(ctx); err != nil {
		return nil, err
	}
	if s.accounts, err = deps.Store.UserAccounts.ListAll(ctx); err != nil {
		return nil, err
	}
	ops, audits, err := deps.Store.Journal.RecentHistory(ctx, "", placementRecentOperations)
	if err != nil {
		return nil, err
	}
	for range placementRecentOperations {
		if len(ops) == 0 {
			break
		}
		if len(audits) > 0 {
			at, _ := audits[0]["createdAt"].(int64)
			if at > ops[0].CreatedAt || at == ops[0].CreatedAt && asString(audits[0]["id"]) > ops[0].ID {
				audits = audits[1:]
				continue
			}
		}
		s.operations = append(s.operations, ops[0])
		ops = ops[1:]
	}
	if s.release, err = deps.Store.ControllerState.GetPlatformRelease(ctx); err != nil {
		return nil, err
	}
	if s.release != nil {
		_, members := sharedPoolConfig(s.roots)
		for _, root := range s.roots {
			if !slices.Contains(members, root.GatewayID) || root.DesiredStatus == "retired" || root.LiveRelease == nil {
				continue
			}
			if s.liveRelease[root.GatewayID], err = deps.Store.Gateways.GetRelease(ctx, root.GatewayID, *root.LiveRelease); err != nil {
				return nil, err
			}
		}
	}
	s.sizing = func(uid string) (bool, error) {
		key, err := deps.lookupSizing(ctx, uid)
		if err != nil || key == nil {
			return err == nil, err
		}
		return *key != "", nil
	}
	return s, nil
}

func sharedPoolConfig(roots []platformstate.GatewayRoot) (string, []string) {
	members := []string{}
	running := map[string]bool{}
	for _, root := range roots {
		if !isValidGatewayID(root.GatewayID) || root.GatewayClass != "shared" || root.DesiredStatus != "running" && root.DesiredStatus != "draining" && root.DesiredStatus != "paused" {
			continue
		}
		if !slices.Contains(members, root.GatewayID) {
			members = append(members, root.GatewayID)
		}
		if root.DesiredStatus == "running" {
			running[root.GatewayID] = true
		}
	}
	if len(members) == 0 {
		return "", members
	}
	sort.Strings(members)
	def := members[0]
	for _, id := range members {
		if running[id] {
			def = id
			break
		}
	}
	return def, append([]string{def}, slices.DeleteFunc(members, func(id string) bool { return id == def })...)
}

type placementGateway struct {
	root      platformstate.GatewayRoot
	runtime   *platformstate.FleetRegistryRecord
	sleep     *platformstate.GatewaySleepState
	heartbeat map[string]any
}

func (g *placementGateway) desiredStatus() string {
	switch g.root.DesiredStatus {
	case "running", "paused", "draining", "retired":
		return g.root.DesiredStatus
	}
	return ""
}

func (g *placementGateway) class() string {
	if g.root.GatewayClass == "isolated" {
		return "isolated"
	}
	return "shared"
}

func requestedGatewayStatus(desired string) string {
	switch desired {
	case "running":
		return "booting"
	case "paused", "draining":
		return desired
	}
	return "unknown"
}

func (g *placementGateway) status(now int64) string {
	desired := g.desiredStatus()
	if desired == "retired" || desired == "paused" {
		return desired
	}
	if g.sleep != nil && g.sleep.SleepState == platformstate.SleepStateSleeping {
		return "sleeping"
	}
	if g.runtime != nil {
		if replicas, ok := parseJSONNumberFloat64(g.runtime.Helm["replicas"]); ok && replicas == 0 {
			return requestedGatewayStatus(desired)
		}
	}
	if at, ok := parseJSONNumberFloat64(g.heartbeat["lastHeartbeatAt"]); ok && float64(now)-at > float64(gatewayUnreachableAfterMs) {
		return "unreachable"
	}
	if status, ok := g.heartbeat["status"].(string); ok && !waitingForVMHeartbeat(g.runtime) {
		return status
	}
	return requestedGatewayStatus(desired)
}

func (g *placementGateway) imageTag() any {
	if version, ok := g.heartbeat["version"].(string); ok {
		return version
	}
	if g.runtime != nil {
		if tag, ok := g.runtime.Helm["imageTag"].(string); ok {
			return tag
		}
	}
	return nil
}

func (g *placementGateway) openclawVersion() any {
	tag := ""
	if g.runtime != nil {
		tag = asString(g.runtime.Helm["imageTag"])
	}
	return summaryOpenClawVersion(asString(g.heartbeat["openclawVersion"]), tag)
}

type placementOperation struct {
	record platformstate.OperationRecord
	input  map[string]any
	view   map[string]any
}

func newPlacementOperation(op platformstate.OperationRecord) *placementOperation {
	input := op.Input
	if input == nil {
		input = map[string]any{}
	}
	kind, status := op.Kind, op.Status
	if kind == "" {
		kind = "unknown"
	}
	if status == "" {
		status = "unknown"
	}
	view := map[string]any{"id": op.ID, "kind": kind, "status": status, "gatewayId": optionalText(ptrStringValue(op.GatewayID)), "inputUid": optionalText(ptrStringValue(op.InputUID)), "createdAt": op.CreatedAt, "startedAt": op.StartedAt, "completedAt": op.CompletedAt, "input": input}
	if op.Error != nil {
		view["error"] = *op.Error
	}
	return &placementOperation{record: op, input: input, view: view}
}

func (o *placementOperation) uid() string {
	if uid := asString(o.input["uid"]); uid != "" {
		return uid
	}
	return ptrStringValue(o.record.InputUID)
}

func (o *placementOperation) touches(gatewayID string) bool {
	if gatewayID != "" && ptrStringValue(o.record.GatewayID) == gatewayID {
		return true
	}
	for _, field := range []string{"gatewayId", "fromGatewayId", "toGatewayId"} {
		if id, ok := o.input[field].(string); ok && id == gatewayID {
			return true
		}
	}
	return false
}

func latestPlacementOperation(ops []*placementOperation, match func(*placementOperation) bool) *placementOperation {
	for _, op := range ops {
		if match(op) {
			return op
		}
	}
	return nil
}

type placementUser struct {
	uid, username, email            string
	slug, assigned, mounted, roster *string
	policy                          string
	assignment                      *platformstate.GatewayAssignment
	provisioning                    any
	drift                           string
	latest                          *placementOperation
	warnings                        []map[string]any
}

func (u *placementUser) touched() []string {
	ids := []string{u.policy}
	for _, id := range []*string{u.assigned, u.mounted} {
		if id != nil && !slices.Contains(ids, *id) {
			ids = append(ids, *id)
		}
	}
	return ids
}

func (u *placementUser) label() string {
	if u.slug != nil {
		return *u.slug
	}
	return u.uid
}

func (u *placementUser) warning(code, severity string, gatewayID *string, message string) {
	w := map[string]any{"code": code, "severity": severity, "uid": u.uid, "message": message}
	if u.slug != nil {
		w["slug"] = *u.slug
	}
	if gatewayID != nil {
		w["gatewayId"] = *gatewayID
	}
	u.warnings = append(u.warnings, w)
}

func noneIfNil(id *string) string {
	if id == nil {
		return "none"
	}
	return *id
}

func (u *placementUser) classify(gateways map[string]*placementGateway) {
	missing := func(id string) bool {
		g := gateways[id]
		return id != "" && (g == nil || g.desiredStatus() == "retired")
	}
	switch {
	case u.latest != nil && (u.latest.record.Status == "pending" || u.latest.record.Status == "running"):
		u.drift = "in-flight"
	case missing(u.policy) || missing(ptrStringValue(u.assigned)):
		u.drift = "missing-gateway"
	case u.roster != nil && *u.roster != "serving":
		u.drift = "not-serving"
	case u.assigned != nil && u.policy != "" && *u.assigned != u.policy:
		u.drift = "pointer-drift"
	case ptrStringValue(u.mounted) != ptrStringValue(u.assigned):
		u.drift = "assigned-not-mounted"
		if u.mounted != nil {
			u.drift = "mounted-orphan"
		}
	default:
		u.drift = "healthy"
	}
	u.warnings = []map[string]any{}
	switch u.drift {
	case "not-serving":
		u.warning("not-serving", "error", u.assigned, u.label()+" is "+*u.roster+" on "+noneIfNil(u.assigned)+" with no move in flight, so its agent does not answer")
	case "pointer-drift":
		u.warning("pointer-drift", "warning", u.assigned, u.label()+" is assigned to "+noneIfNil(u.assigned)+" but policy targets "+u.policy)
	case "assigned-not-mounted":
		u.warning("assigned-not-mounted", "warning", u.assigned, u.label()+" is assigned to "+noneIfNil(u.assigned)+" but is not mounted there")
	case "mounted-orphan":
		u.warning("mounted-orphan", "warning", u.mounted, u.label()+" is mounted on "+noneIfNil(u.mounted)+" but assigned to "+noneIfNil(u.assigned))
	case "in-flight":
		slug := "unresolved-user"
		if u.slug != nil {
			slug = *u.slug
		}
		u.warning("migration-in-flight", "info", nil, u.latest.record.Kind+" "+slug+" ("+u.uid+") is "+u.latest.record.Status)
		u.warnings[0]["operationId"] = u.latest.record.ID
	}
}

func (u *placementUser) view() map[string]any {
	var latest, revision, epoch any
	if u.latest != nil {
		latest = u.latest.view
	}
	if u.assignment != nil {
		revision, epoch = u.assignment.GatewayID, u.assignment.Epoch
	}
	return map[string]any{"id": u.uid, "name": optionalRef(u.slug), "username": u.username, "email": u.email, "policyTargetGatewayId": u.policy, "assignedGatewayId": optionalRef(u.assigned), "mountedGatewayId": optionalRef(u.mounted), "provisioningStatus": u.provisioning, "driftState": u.drift, "rosterState": optionalRef(u.roster), "rosterRevisionId": revision, "rosterEpoch": epoch, "warnings": u.warnings, "latestOperation": latest}
}

func interactiveAccount(lifecycle *platformstate.AccountLifecycle) bool {
	return lifecycle == nil || lifecycle.Status == "" || lifecycle.Status == "active"
}

func (s *placementSnapshot) activationTarget(u platformstate.PlatformUserRecord, assigned *string, gateways map[string]*placementGateway) (string, error) {
	lease := u.ActivationLease
	status := lease["status"]
	target := asString(lease["targetGatewayId"])
	if status != "provisioning" && status != "activating" && status != "active" || target == "" {
		return "", nil
	}
	g := gateways[target]
	if g == nil || g.class() != "isolated" || ptrStringValue(g.root.OwnerUID) != u.UID || g.root.OwnerUID == nil || g.root.Allocation == nil || g.root.Allocation.Kind != "disposable-builder" || g.desiredStatus() != "running" || ptrStringValue(assigned) != target {
		return "", nil
	}
	if granted, err := s.sizing(u.UID); err != nil || !granted {
		return "", err
	}
	return target, nil
}

func (s *placementSnapshot) view() (map[string]any, error) {
	now := s.now.UnixMilli()
	defaultID, sharedIDs := sharedPoolConfig(s.roots)
	runtimes := map[string]*platformstate.FleetRegistryRecord{}
	for i := range s.runtimes {
		runtimes[s.runtimes[i].GatewayID] = &s.runtimes[i]
	}
	gateways := map[string]*placementGateway{}
	mountedBySlug := map[string]string{}
	for _, root := range s.roots {
		g := &placementGateway{root: root, runtime: runtimes[root.GatewayID]}
		g.sleep = gatewaySleepView(root, g.runtime, s.sleepStates[root.GatewayID])
		if g.runtime != nil && len(g.runtime.Heartbeat) > 0 {
			g.heartbeat = g.runtime.Heartbeat
		}
		gateways[root.GatewayID] = g
		mounted, _ := g.heartbeat["mountedCustomers"].([]any)
		for _, raw := range mounted {
			if slug, ok := raw.(string); ok {
				mountedBySlug[slug] = root.GatewayID
			}
		}
	}
	accounts := map[string]platformstate.UserAccountRecord{}
	for _, account := range s.accounts {
		accounts[account.UID] = account
	}
	assignments := map[string][]platformstate.GatewayAssignment{}
	for _, a := range s.assignments {
		assignments[a.UID] = append(assignments[a.UID], a)
	}
	ops := make([]*placementOperation, 0, len(s.operations))
	for _, op := range s.operations {
		ops = append(ops, newPlacementOperation(op))
	}

	users := []*placementUser{}
	for _, record := range s.users {
		account := accounts[record.UID]
		mirror := (*string)(nil)
		if record.Gateway != nil {
			mirror = textRef(record.Gateway.GatewayID)
		}
		if !interactiveAccount(record.AccountLifecycle) || account.Name == "" && mirror == nil {
			continue
		}
		u := &placementUser{uid: record.UID, username: account.Name, email: account.Email, slug: textRef(ptrStringValue(record.Slug))}
		if u.slug == nil {
			u.slug = textRef(account.Name)
		}
		rows := assignments[record.UID]
		for i := range rows {
			if mirror != nil && rows[i].GatewayID == *mirror {
				u.assignment = &rows[i]
				break
			}
		}
		if u.assignment == nil && len(rows) == 1 {
			u.assignment = &rows[0]
		}
		u.assigned = mirror
		if u.assignment != nil {
			u.assigned, u.roster = &u.assignment.GatewayID, &u.assignment.State
		}
		target, err := s.activationTarget(record, u.assigned, gateways)
		if err != nil {
			return nil, err
		}
		switch {
		case target != "":
			u.policy = target
		case u.assigned != nil && (record.OpenClaw.ManagedBy == "operator" || slices.Contains(sharedIDs, *u.assigned)):
			u.policy = *u.assigned
		default:
			u.policy = defaultID
		}
		if u.slug != nil {
			if id, ok := mountedBySlug[*u.slug]; ok {
				u.mounted = &id
			}
		}
		u.provisioning = optionalText(record.Provisioning.Status)
		if u.provisioning == nil {
			u.provisioning = optionalText(record.OpenClaw.Status)
		}
		u.latest = latestPlacementOperation(ops, func(op *placementOperation) bool { return op.uid() == u.uid })
		u.classify(gateways)
		users = append(users, u)
	}
	sort.SliceStable(users, func(i, j int) bool {
		key := func(u *placementUser) string {
			if u.slug != nil {
				return strings.ToLower(*u.slug)
			}
			return strings.ToLower(u.username)
		}
		return key(users[i]) < key(users[j])
	})

	assignedCount, mountedCount, driftCount := map[string]int{}, map[string]int{}, map[string]int{}
	summary := map[string]int{"healthy": 0, "not-serving": 0, "pointer-drift": 0, "assigned-not-mounted": 0, "mounted-orphan": 0, "missing-gateway": 0, "in-flight": 0}
	ids := map[string]bool{}
	for id := range gateways {
		ids[id] = true
	}
	for _, u := range users {
		summary[u.drift]++
		if u.assigned != nil {
			assignedCount[*u.assigned]++
		}
		if u.mounted != nil {
			mountedCount[*u.mounted]++
		}
		for _, id := range u.touched() {
			ids[id] = true
			if u.drift != "healthy" {
				driftCount[id]++
			}
		}
	}
	gatewayViews := []map[string]any{}
	for _, id := range slices.Sorted(maps.Keys(ids)) {
		warnings := []map[string]any{}
		for _, u := range users {
			if slices.Contains(u.touched(), id) {
				warnings = append(warnings, u.warnings...)
			}
		}
		var lastOperation any
		if op := latestPlacementOperation(ops, func(op *placementOperation) bool { return op.touches(id) }); op != nil {
			lastOperation = op.view
		}
		v := map[string]any{"gatewayId": id, "gatewayClass": "shared", "desiredStatus": nil, "status": nil, "imageTag": nil, "openclawVersion": nil, "assignableAsDefault": false, "defaultTarget": defaultID == id, "assignedCount": assignedCount[id], "mountedCount": mountedCount[id], "driftCount": driftCount[id], "warnings": warnings, "lastOperation": lastOperation}
		if g := gateways[id]; g != nil {
			status := g.status(now)
			v["gatewayClass"], v["desiredStatus"], v["status"] = g.class(), optionalText(g.desiredStatus()), status
			v["imageTag"], v["openclawVersion"] = g.imageTag(), g.openclawVersion()
			v["assignableAsDefault"] = g.class() == "shared" && g.desiredStatus() == "running" && status == "ready"
			if g.sleep != nil {
				v["sleep"] = sleepSummaryView(g.sleep)
			}
		}
		gatewayViews = append(gatewayViews, v)
	}

	warnings := []map[string]any{}
	if defaultID == "" {
		warnings = append(warnings, map[string]any{"code": "default-gateway-missing", "severity": "error", "message": "No default gateway is configured"})
	} else if g := gateways[defaultID]; g == nil {
		warnings = append(warnings, map[string]any{"code": "default-gateway-missing", "severity": "error", "gatewayId": defaultID, "message": "Shared gateway anchor " + defaultID + " has no desired state"})
	} else if g.desiredStatus() == "retired" {
		warnings = append(warnings, map[string]any{"code": "default-gateway-retired", "severity": "error", "gatewayId": defaultID, "message": "Shared gateway anchor " + defaultID + " is retired"})
	} else if g.class() != "shared" {
		warnings = append(warnings, map[string]any{"code": "default-gateway-not-shared", "severity": "warning", "gatewayId": defaultID, "message": "Shared gateway anchor " + defaultID + " is not a shared gateway"})
	}
	for _, record := range s.users {
		if w := accountLifecycleWarning(record, accounts[record.UID], ops); w != nil {
			warnings = append(warnings, w)
		}
	}
	warnings = append(warnings, s.buildWarnings(sharedIDs)...)
	for _, u := range users {
		warnings = append(warnings, u.warnings...)
	}
	userViews := make([]map[string]any, 0, len(users))
	for _, u := range users {
		userViews = append(userViews, u.view())
	}
	return map[string]any{
		"config":       map[string]any{"defaultGatewayId": optionalText(defaultID), "sharedGatewayIds": sharedIDs},
		"gateways":     gatewayViews,
		"users":        userViews,
		"driftSummary": summary,
		"warnings":     warnings,
		"generatedAt":  s.now.UTC().Format("2006-01-02T15:04:05.000Z"),
	}, nil
}

func accountLifecycleWarning(record platformstate.PlatformUserRecord, account platformstate.UserAccountRecord, ops []*placementOperation) map[string]any {
	lifecycle := record.AccountLifecycle
	if lifecycle == nil || lifecycle.Status != "deletion_scheduled" && lifecycle.Status != "erasing" {
		return nil
	}
	op := latestPlacementOperation(ops, func(op *placementOperation) bool {
		return op.record.Kind == "erase-user" && op.uid() == record.UID
	})
	slug := ptrStringValue(record.Slug)
	if slug == "" {
		slug = account.Name
	}
	if slug == "" && op != nil {
		slug = asString(op.input["userSlug"])
	}
	state := "is scheduled for deletion"
	if lifecycle.Status == "erasing" {
		state = "is being deleted"
		if lifecycle.DeletionID == "" {
			state = "was left erasing by a stopped cloud teardown; retry its deprovision-user operation"
		}
	}
	w := map[string]any{"code": "account-deletion-pending", "severity": "info", "uid": record.UID}
	label := "unresolved-user"
	if slug != "" {
		w["slug"], label = slug, slug
	}
	if op != nil {
		w["operationId"] = op.record.ID
	}
	if lifecycle.EraseAfter != nil {
		w["expiresAt"] = *lifecycle.EraseAfter
	}
	w["message"] = label + " (" + record.UID + ") " + state
	return w
}

func buildName(imageTag string) string {
	name, _, _ := strings.Cut(imageTag, "@")
	return name
}

func (s *placementSnapshot) buildWarnings(sharedIDs []string) []map[string]any {
	warnings := []map[string]any{}
	if s.release == nil {
		return warnings
	}
	for _, root := range s.roots {
		if !slices.Contains(sharedIDs, root.GatewayID) || root.DesiredStatus == "retired" {
			continue
		}
		release := s.liveRelease[root.GatewayID]
		if release != nil && release.PayloadHash == s.release.PayloadHash {
			continue
		}
		running := "runs no build yet"
		if release != nil {
			running = "runs build " + buildName(asString(release.Payload["imageTag"]))
		}
		warnings = append(warnings, map[string]any{"code": "shared-gateway-behind-platform-build", "severity": "warning", "gatewayId": root.GatewayID, "message": root.GatewayID + " " + running + "; the platform runs " + buildName(s.release.ImageTag)})
	}
	return warnings
}
