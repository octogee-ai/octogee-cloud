package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/convergence"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

type storeErasure struct {
	d               *deploymentReconciler
	op              platformstate.OperationRecord
	job             platformstate.UserDeletionJob
	uid, slug, cell string
}

func (e *storeErasure) authority(ctx context.Context, tx *platformstate.Store) (*platformstate.UserDeletionJob, error) {
	if e.op.Kind != "erase-user" || e.op.Status != "running" || e.op.StartedAt == nil || *e.op.StartedAt <= 0 || e.uid == "" || e.slug == "" {
		return nil, errDeletionChanged
	}
	j, err := checkDeletionClaim(ctx, tx, e.op, e.d.now().UnixMilli())
	if err != nil {
		return nil, err
	}
	if value(j.UID) != e.uid || value(j.Slug) != e.slug || value(j.RequestedBy) == "" || j.RequestedAt <= 0 || j.DeletionID != e.job.DeletionID || !reflect.DeepEqual(j.CleanupContext, e.job.CleanupContext) || !reflect.DeepEqual(j.RetiredGatewayProofs, e.job.RetiredGatewayProofs) {
		return nil, errDeletionChanged
	}
	owner, err := tx.Users.Get(ctx, e.uid)
	if err != nil {
		return nil, err
	}
	if owner == nil || valueOr(value(owner.AgentStoreShardID), defaultCell) != e.cell {
		return nil, errDeletionChanged
	}
	operations, err := tx.Journal.ListOperationsByStatus(ctx, []string{"pending", "running"})
	if err != nil {
		return nil, err
	}
	tasks, err := tx.MigrationTasks.ListByStatus(ctx, []string{"running"})
	if err != nil {
		return nil, err
	}
	roots, err := tx.Gateways.ListRoots(ctx, platformstate.GatewayRootFilter{OwnerUID: e.uid})
	if err != nil {
		return nil, err
	}
	for _, root := range roots {
		if root.DesiredStatus != "retired" || root.RuntimeRestartFence != nil || j.RetiredGatewayProofs[root.GatewayID] == nil {
			return nil, errors.New("owned gateway retirement incomplete")
		}
	}
	relevant := func(id string) bool {
		return id != "" && (id == value(j.CurrentGatewayID) || j.RetiredGatewayProofs[id] != nil)
	}
	for _, candidate := range operations {
		if candidate.ID == e.op.ID {
			continue
		}
		if value(candidate.InputUID) == e.uid || candidate.Input["uid"] == e.uid || relevant(value(candidate.GatewayID)) || relevant(textField(candidate.Input, "gatewayId")) || relevant(textField(candidate.Input, "fromGatewayId")) || relevant(textField(candidate.Input, "toGatewayId")) {
			return nil, errors.New("agent store erasure conflicts with active operation")
		}
	}
	for _, task := range tasks {
		if task.Slug == e.slug || relevant(task.SourceGatewayID) || relevant(task.TargetGatewayID) {
			return nil, errors.New("agent store erasure conflicts with active transfer")
		}
	}
	return j, nil
}
func (e *storeErasure) withClaim(ctx context.Context, update func(*platformstate.Store, *platformstate.UserDeletionJob) error) error {
	return e.d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "customer-deletion.store-custody", ReadOnly: update == nil}, func(tx *platformstate.Store) error {
		j, err := e.authority(ctx, tx)
		if err != nil || update == nil {
			return err
		}
		return update(tx, j)
	})
}
func (e *storeErasure) source(ctx context.Context) (string, error) {
	var source string
	err := e.withClaim(ctx, func(tx *platformstate.Store, j *platformstate.UserDeletionJob) error {
		source = value(j.CurrentGatewayID)
		if source != "" {
			return nil
		}
		stores, err := tx.AgentStores.List(ctx, e.uid)
		if err != nil {
			return err
		}
		for _, s := range stores {
			if s.Kind != "agent" || !migration.AgentForSlug(s.AgentID, e.slug) {
				continue
			}
			id := value(s.GatewayID)
			if !convergence.IsSharedPoolSlotID(id) || source != "" && id != source {
				return errors.New("ambiguous shared store source")
			}
			source = id
		}
		if source == "" {
			return errors.New("agent store source missing")
		}
		return tx.Jobs.PatchDeletion(ctx, j.DeletionID, map[string]any{"currentGatewayId": source}, deletionFence(j))
	})
	return source, err
}

func boundStores(j platformstate.UserDeletionJob) ([]migration.ErasureTarget, error) {
	buf, err := json.Marshal(j.PostgresAgentStoreTargets)
	if err != nil {
		return nil, err
	}
	var bound []migration.ErasureTarget
	err = json.Unmarshal(buf, &bound)
	return bound, err
}

func (e *storeErasure) bind(ctx context.Context, discovered []migration.ErasureTarget) ([]migration.ErasureTarget, error) {
	var bound []migration.ErasureTarget
	err := e.withClaim(ctx, func(tx *platformstate.Store, j *platformstate.UserDeletionJob) error {
		if j.PostgresAgentStoreTargets != nil {
			var err error
			bound, err = boundStores(*j)
			return err
		}
		entries := make([]map[string]any, 0, len(discovered))
		for _, t := range discovered {
			var agent any
			if t.AgentID != "" {
				agent = t.AgentID
			}
			entries = append(entries, map[string]any{"namespace": t.Schema, "namespaceOid": t.OID, "owner": t.Owner, "family": t.Family, "role": t.Role, "agentId": agent, "storeId": t.StoreID})
		}
		bound = discovered
		return tx.Jobs.PatchDeletion(ctx, j.DeletionID, map[string]any{"postgresAgentStoreTargets": entries}, deletionFence(j))
	})
	return bound, err
}

func (e *storeErasure) stopped(ctx context.Context, scope string, targets []migration.ErasureTarget) ([]string, error) {
	if e.job.PostgresAgentStoreTargets != nil {
		var err error
		if targets, err = boundStores(e.job); err != nil {
			return nil, err
		}
	}
	source, err := e.source(ctx)
	if err != nil {
		return nil, err
	}
	logins := []string{storeRole("gateway", scope+":"+source)}
	for id, proof := range e.job.RetiredGatewayProofs {
		if err := e.retiredWriter(ctx, id, proof); err != nil {
			return nil, err
		}
		logins = append(logins, storeRole("gateway", scope+":"+id))
	}
	if convergence.IsSharedPoolSlotID(source) {
		if err := e.sharedWriter(ctx, source, targets); err != nil {
			return nil, err
		}
	} else if e.job.RetiredGatewayProofs[source] == nil {
		return nil, errors.New("no isolated retirement proof for agent store")
	}
	return logins, e.withClaim(ctx, nil)
}

func (e *storeErasure) retiredWriter(ctx context.Context, id string, proof map[string]any) error {
	d := e.d
	invalid := errors.New("retired gateway writer is not fenced")
	if id == "" || id != proof["gatewayId"] || number(proof["completedAt"]) <= 0 || number(proof["version"]) <= 0 || textField(proof, "operationId") == "" || proof["runtime"] != "cluster" && proof["runtime"] != "gce-vm" && proof["runtime"] != replacedVM {
		return invalid
	}
	root, err := d.store.Gateways.GetRoot(ctx, id)
	if err != nil {
		return err
	}
	if root != nil && (root.DesiredStatus != "retired" || root.RuntimeRestartFence != nil || root.GatewayClass != "isolated" || value(root.OwnerUID) != e.uid || root.RetirementVersion == nil || int64(*root.RetirementVersion) != number(proof["version"]) || root.RetirementClaim["operationId"] != proof["operationId"]) {
		return invalid
	}
	rt, err := d.store.FleetRegistry.Get(ctx, id)
	if err != nil {
		return err
	}
	empty, err := d.store.Gateways.IsEmpty(ctx, id)
	if err != nil {
		return err
	}
	users, err := d.store.Users.ListByGateway(ctx, id, platformstate.IsolatedGatewayFilter{Limit: 1})
	if err != nil {
		return err
	}
	if rt != nil || !empty || len(users) > 0 {
		return invalid
	}
	history, err := d.store.Journal.ListOperationsByGateway(ctx, id, 0)
	if err != nil {
		return err
	}
	for _, op := range history {
		if op.Kind == "add-gateway" && op.CreatedAt >= number(proof["completedAt"]) {
			return invalid
		}
	}
	if proof["runtime"] != "cluster" {
		if d.releaseEnvironment == "" || d.vm == nil {
			return invalid
		}
		for _, labels := range []map[string]string{{"octogee-gateway-id": strings.ToLower(id)}, {"octogee-owner-uid": strings.ToLower(e.uid)}} {
			labels["octogee-environment"] = d.releaseEnvironment
			vms, err := d.vm.List(ctx, "", labels)
			if err != nil {
				return err
			}
			if len(vms) > 0 {
				return invalid
			}
		}
	}
	return e.noPods(ctx, id)
}
func (e *storeErasure) noPods(ctx context.Context, id string) error {
	namespaces := e.d.gatewayNamespaces()
	if e.d.k8s == nil || len(namespaces) == 0 {
		return errors.New("missing pod inventory")
	}
	for _, ns := range namespaces {
		pods, err := e.d.k8s.ListResources(ctx, "v1", "Pod", ns, "app=octogee-gateway,gateway-id="+id)
		if err != nil {
			return err
		}
		if len(pods.Items) > 0 {
			return errors.New("retired gateway still has pods")
		}
	}
	return nil
}

func (e *storeErasure) retiredShared(ctx context.Context, id string) (bool, error) {
	read := func() (string, error) {
		root, err := e.d.store.Gateways.GetRoot(ctx, id)
		if err != nil {
			return "", err
		}
		if root != nil && (root.GatewayClass != "shared" || root.DesiredStatus != "retired" || root.OwnerUID != nil) {
			return "", nil
		}
		rt, err := e.d.store.FleetRegistry.Get(ctx, id)
		if err != nil {
			return "", err
		}
		empty, err := e.d.store.Gateways.IsEmpty(ctx, id)
		if err != nil {
			return "", err
		}
		users, err := e.d.store.Users.ListByGateway(ctx, id, platformstate.IsolatedGatewayFilter{Limit: 1})
		if err != nil {
			return "", err
		}
		if rt != nil || !empty || len(users) != 0 {
			return "", nil
		}
		ops, err := e.d.store.Journal.ListOperationsByGateway(ctx, id, 0)
		if err != nil {
			return "", err
		}
		for _, op := range ops {
			if op.Kind != "retire-gateway" || op.Input["gatewayId"] != id || op.Status != "succeeded" || op.CompletedAt == nil || *op.CompletedAt < op.CreatedAt || op.CreatedAt <= 0 || number(op.Input["retirementClaimVersion"]) <= 0 || op.Input["retainData"] == true || op.Input["retainServiceAccount"] == true || root != nil && !matchesRetirement(root, op) {
				continue
			}
			if op.ID != "shared-pool-retire-"+id && value(op.Origin) != "operator" {
				continue
			}
			if slices.ContainsFunc(ops, func(v platformstate.OperationRecord) bool {
				return v.Kind == "add-gateway" && v.CreatedAt >= op.CreatedAt
			}) {
				continue
			}
			return op.ID + ":" + op.Revision, nil
		}
		return "", nil
	}
	proof, err := read()
	if err != nil || proof == "" {
		return false, err
	}
	if err := e.noPods(ctx, id); err != nil {
		return false, err
	}
	next, err := read()
	return proof == next, err
}

func (e *storeErasure) sharedWriter(ctx context.Context, id string, targets []migration.ErasureTarget) error {
	retired, err := e.retiredShared(ctx, id)
	if err != nil || retired {
		return err
	}
	d := e.d
	invalid := errors.New("shared cleanup source or agent coverage changed")
	if d.surge == nil || d.k8s == nil {
		return invalid
	}
	read := func() (surge.SurgePod, surge.ErasureRoster, error) {
		var pod surge.SurgePod
		var roster surge.ErasureRoster
		root, err := d.store.Gateways.GetRoot(ctx, id)
		if err != nil {
			return pod, roster, err
		}
		if root == nil || root.GatewayClass != "shared" || root.OwnerUID != nil || root.DesiredStatus != "running" || root.RetirementClaim != nil || root.RuntimeRestartFence != nil || root.LiveRelease == nil || root.DesiredRelease != *root.LiveRelease || valueOr(value(root.AgentStoreShardID), defaultCell) != e.cell {
			return pod, roster, invalid
		}
		pod, err = d.movePod(ctx, id)
		if err != nil {
			return pod, roster, err
		}
		roster, err = d.surge.ErasureRoster(ctx, pod, id)
		if err == nil && slices.Contains(roster.MigratingIn, e.slug) {
			err = invalid
		}
		return pod, roster, err
	}
	pod, source, err := read()
	if err != nil {
		return err
	}
	ids := []string{}
	for _, target := range targets {
		if target.Family == "agent" && migration.AgentForSlug(target.AgentID, e.slug) {
			ids = append(ids, target.AgentID)
		}
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	claim := func(at int64, complete bool) map[string]any {
		return map[string]any{"gatewayId": id, "podUid": pod.UID, "startedAt": source.StartedAt, "agentIds": ids, "operationId": e.op.ID, "claimStartedAt": at, "complete": complete}
	}
	equal := func(a, b map[string]any) bool {
		first, err := json.Marshal(a)
		if err != nil {
			return false
		}
		second, err := json.Marshal(b)
		return err == nil && string(first) == string(second)
	}
	complete := false
	started := *e.op.StartedAt
	err = e.withClaim(ctx, func(tx *platformstate.Store, j *platformstate.UserDeletionJob) error {
		if value(j.CurrentGatewayID) != id {
			return invalid
		}
		suspension, err := tx.Journal.GetOperation(ctx, value(j.SuspensionOperationID))
		if err != nil {
			return err
		}
		status := "done"
		if j.CleanupContext["currentGatewayId"] == nil {
			status = "skipped"
		}
		if suspension == nil || !slices.ContainsFunc(suspension.Steps, func(raw any) bool {
			step, _ := raw.(map[string]any)
			return step["name"] == "unmount-gateway" && step["status"] == status
		}) {
			return invalid
		}
		prior := j.SharedAgentStoreCleanup
		complete = false
		if prior != nil {
			done, ok := prior["complete"].(bool)
			at := number(prior["claimStartedAt"])
			expected := claim(at, done)
			replaced := prior["podUid"] != pod.UID || number(prior["startedAt"]) != source.StartedAt
			if replaced {
				expected["podUid"], expected["startedAt"] = prior["podUid"], prior["startedAt"]
			}
			if !ok || at <= 0 || !equal(prior, expected) || replaced && done && slices.Contains(source.Customers, e.slug) {
				return invalid
			}
			complete = done && !replaced
			if complete {
				return nil
			}
		}
		return tx.Jobs.PatchDeletion(ctx, j.DeletionID, map[string]any{"sharedAgentStoreCleanup": claim(started, false)}, deletionFence(j))
	})
	if err != nil {
		return err
	}
	current := source
	if !complete {
		if err := e.withClaim(ctx, nil); err != nil {
			return err
		}
		if err := d.surge.UnmountForErasure(ctx, pod, id, fmt.Sprintf("erase-%s-claim-%d", e.op.ID, started), e.slug, ids); err != nil {
			return err
		}
		_, current, err = read()
		if err != nil {
			return err
		}
	}
	if current.PodUID != source.PodUID || current.StartedAt != source.StartedAt || slices.Contains(current.Customers, e.slug) {
		return invalid
	}
	if complete {
		return nil
	}
	return e.withClaim(ctx, func(tx *platformstate.Store, j *platformstate.UserDeletionJob) error {
		if value(j.CurrentGatewayID) != id || !equal(j.SharedAgentStoreCleanup, claim(started, false)) {
			return invalid
		}
		return tx.Jobs.PatchDeletion(ctx, j.DeletionID, map[string]any{"sharedAgentStoreCleanup": claim(started, true)}, deletionFence(j))
	})
}

func (d *deploymentReconciler) eraseAgentStores(ctx context.Context, op platformstate.OperationRecord, job platformstate.UserDeletionJob) error {
	e := storeErasure{d: d, op: op, job: job, uid: value(job.UID), slug: value(job.Slug), cell: valueOr(textField(job.CleanupContext, "agentStoreShardId"), defaultCell)}
	if e.slug == "" {
		if e.uid == "" || job.CurrentGatewayID != nil || len(job.RetiredGatewayProofs) > 0 || len(job.PostgresAgentStoreTargets) > 0 {
			return errDeletionChanged
		}
		stores, err := d.store.AgentStores.List(ctx, e.uid)
		if err != nil {
			return err
		}
		if len(stores) != 0 {
			return errDeletionChanged
		}
		return nil
	}
	catalog, err := migration.LoadCatalog(filepath.Join(d.routinesDir, "agent-store-routines.json"))
	if err != nil {
		return err
	}
	return e.erase(ctx, catalog)
}
func (e *storeErasure) erase(ctx context.Context, catalog migration.TrustedCatalog) error {
	ctx, cancel := context.WithTimeout(ctx, 6*time.Minute)
	defer cancel()
	check := func() error { return e.withClaim(ctx, nil) }
	if err := check(); err != nil {
		return err
	}
	env := e.d.env
	cells := map[string]string{}
	if raw := env["AGENT_STORE_CELL_ADMIN_DSNS"]; raw != "" {
		if err := json.Unmarshal([]byte(raw), &cells); err != nil || cells == nil {
			return errors.New("invalid store administration map")
		}
	}
	if cells[defaultCell] == "" && env["OPENCLAW_AGENT_STORE_ADMIN_DSN"] != "" {
		cells[defaultCell] = env["OPENCLAW_AGENT_STORE_ADMIN_DSN"]
	}
	if cells[e.cell] == "" || !platformstate.IsValidAgentStoreShardID(e.cell) {
		return errors.New("missing erasure store cell")
	}
	run := func(cell string, erase bool) error {
		if !platformstate.IsValidAgentStoreShardID(cell) || cells[cell] == "" {
			return errors.New("invalid verification cell")
		}
		conn, err := connectAgentStore(ctx, cells[cell])
		if err != nil {
			return errors.New("erasure store unavailable")
		}
		defer conn.Close(ctx)
		scope := conn.Config().Database
		custody := migration.ErasureCustody{
			BuilderStateCatalogPath: filepath.Join(e.d.routinesDir, "builder-state-routines.json"),
			UID:                     e.uid, Slug: e.slug, Owner: storeRole("builder", scope+":"+e.uid), AssertCurrent: check, AssertStopped: func(targets []migration.ErasureTarget) ([]string, error) { return e.stopped(ctx, scope, targets) }, Bind: func(targets []migration.ErasureTarget) ([]migration.ErasureTarget, error) {
				return e.bind(ctx, targets)
			}}
		if erase {
			return catalog.EraseBoundSchemas(ctx, conn, custody)
		}
		return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error { return custody.NoRemainingSchemas(ctx, tx) })
	}
	if err := run(e.cell, true); err != nil {
		return err
	}
	for _, cell := range slices.Sorted(maps.Keys(cells)) {
		if err := run(cell, false); err != nil {
			return err
		}
	}
	return check()
}
