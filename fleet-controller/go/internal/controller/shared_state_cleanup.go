package controller

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

const (
	sharedStateDropKind   = "drop-shared-state-schema"
	sharedStateMinimumAge = time.Hour
	sharedStateEarliestMs = int64(1577836800000)
)

var sharedStateLostWork = []struct{ name, table, pending string }{
	{"pendingDeliveries", "delivery_queue_entries", "status = 'pending'"},
	{"pendingInboxMessages", "session_inbox", "state = 'pending'"},
	{"unfinishedPublications", "github_publication_requests", "status IN ('requested', 'publishing')"},
	{"pendingApprovals", "operator_approvals", "status = 'pending'"},
}

var (
	errStateIdentityUnreadable = errors.New("state store identity unreadable")
	errUnstablePodSet          = errors.New("the pod set is not stable")
)

type sharedStateSchema struct {
	OID, Name, StoreID string
	CreatedAt          int64
}

type stateQuerier interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
	QueryRow(context.Context, string, ...any) pgx.Row
}

type podScan struct {
	uid     string
	expires time.Time
}

type sharedStateCleanup struct {
	store   *platformstate.Store
	env     map[string]string
	now     func() time.Time
	log     func(string)
	pods    func(context.Context, string) ([]surge.SurgePod, error)
	live    func(context.Context, surge.SurgePod) (surge.PodStateStore, error)
	connect func(context.Context, string) (*pgx.Conn, error)

	mu          sync.Mutex
	logged      map[string]bool
	clean       map[string]podScan
	lastAttempt sync.Map // gateway ID -> schema OID
}

func (d *deploymentReconciler) sharedStateCleanup(log func(string)) *sharedStateCleanup {
	return &sharedStateCleanup{
		store: d.store, env: d.env, now: d.now, log: log, live: d.surge.ReadPodStateStore, connect: connectAgentStore,
		pods: func(ctx context.Context, id string) ([]surge.SurgePod, error) {
			items, _, err := d.gatewayPodsAcrossNamespaces(ctx, id)
			if err != nil {
				return nil, err
			}
			pods, err := observeSurgePods(id, items)
			if err != nil {
				return nil, fmt.Errorf("%w: %w", errUnstablePodSet, err)
			}
			return pods, nil
		},
	}
}

func (c *sharedStateCleanup) tick(ctx context.Context) error {
	roots, err := c.store.Gateways.ListRoots(ctx, platformstate.GatewayRootFilter{GatewayClass: "shared"})
	if err != nil {
		return err
	}
	unfinished, err := c.store.Journal.ListUnfinishedAudits(ctx, sharedStateDropKind)
	if err != nil {
		return err
	}
	var failures []error
	blocked := make(map[string]bool)
	// A committed drop outlives the gateway and its current routing.
	for _, audit := range unfinished {
		if err := c.settleAudit(ctx, audit); err != nil {
			blocked[textField(nestedMap(audit, "target"), "gatewayId")] = true
			failures = append(failures, fmt.Errorf("settle drop %s: %w", textField(audit, "id"), err))
		}
	}
	for _, root := range roots {
		if blocked[root.GatewayID] {
			continue
		}
		if err := c.gateway(ctx, root); err != nil {
			failures = append(failures, fmt.Errorf("%s state store cleanup: %w", root.GatewayID, err))
		}
	}
	return errors.Join(failures...)
}

func lockGatewayStores(ctx context.Context, tx pgx.Tx, gatewayID string) error {
	if _, err := tx.Exec(ctx, "SET LOCAL lock_timeout = '5s'"); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", "octogee-agent-store-credentials:gateway:"+gatewayID)
	return err
}

func (c *sharedStateCleanup) settleAudit(ctx context.Context, audit map[string]any) error {
	target := nestedMap(audit, "target")
	id, cell := textField(target, "gatewayId"), textField(target, "agentStoreShardId")
	if cell == "" {
		return errors.New("missing original store shard")
	}
	s, err := resolveStore(platformstate.GatewayRoot{GatewayID: id, GatewayClass: "shared", AgentStoreShardID: &cell}, nil, c.env)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	conn, err := c.connect(ctx, s.admin)
	if err != nil {
		return errors.New("store administration connection failed")
	}
	defer conn.Close(ctx)
	var remains bool
	if err := pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		if err := lockGatewayStores(ctx, tx, id); err != nil {
			return err
		}
		return tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM pg_catalog.pg_namespace WHERE oid = $1::text::oid)", textField(target, "namespaceOid")).Scan(&remains)
	}); err != nil {
		return err
	}
	var failure error
	if remains {
		failure = errors.New("interrupted before the schema was dropped")
	}
	return c.finishAudit(ctx, textField(audit, "id"), failure)
}

func (c *sharedStateCleanup) finishAudit(ctx context.Context, id string, failure error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	patch := map[string]any{"status": "completed", "lifecycleStage": "action-completed", "outcome": "completed", "completedAt": c.now().UnixMilli()}
	if failure != nil {
		patch = map[string]any{"status": "failed", "lifecycleStage": "action-failed", "outcome": "failed", "completedAt": c.now().UnixMilli(), "error": failure.Error()}
	}
	return c.store.Journal.PatchAudit(ctx, id, patch, &platformstate.OperationAuditFence{Statuses: []string{"in-progress"}, HasActionClaimID: true, ActionClaimID: &id})
}

func (c *sharedStateCleanup) skip(gatewayID, reason string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.logged == nil {
		c.logged = map[string]bool{}
	}
	if key := gatewayID + "\x00" + reason; !c.logged[key] {
		c.logged[key] = true
		if c.log != nil {
			c.log("[shared-state-cleanup] " + gatewayID + ": skipped, " + reason)
		}
	}
}

func (c *sharedStateCleanup) cleanPod(gatewayID string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	scan := c.clean[gatewayID]
	if c.now().Before(scan.expires) {
		return scan.uid
	}
	return ""
}

func (c *sharedStateCleanup) setCleanPod(gatewayID, podUID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.clean == nil {
		c.clean = map[string]podScan{}
	}
	if podUID == "" {
		delete(c.clean, gatewayID)
	} else {
		c.clean[gatewayID] = podScan{podUID, c.now().Add(sharedStateMinimumAge)}
	}
}

func sharedStateSettled(root platformstate.GatewayRoot) bool {
	return root.GatewayClass == "shared" && root.OwnerUID == nil && root.DesiredStatus == "running" && root.RetirementClaim == nil &&
		root.RuntimeRestartFence == nil && root.LiveRelease != nil && *root.LiveRelease == root.DesiredRelease
}

func sharedAssignmentsSettled(assignments []platformstate.GatewayAssignment) bool {
	return !slices.ContainsFunc(assignments, func(a platformstate.GatewayAssignment) bool {
		return a.State != "serving" || a.SharedSurgeForwardRecovery != nil
	})
}

func (c *sharedStateCleanup) singlePod(ctx context.Context, gatewayID string) (surge.SurgePod, string, error) {
	pods, err := c.pods(ctx, gatewayID)
	switch {
	case errors.Is(err, errUnstablePodSet):
		return surge.SurgePod{}, "the pod set is not stable", nil
	case err != nil:
		return surge.SurgePod{}, "", err
	case len(pods) == 0:
		return surge.SurgePod{}, "no pod is running", nil
	case len(pods) > 1:
		return surge.SurgePod{}, "more than one pod is running", nil
	case !pods[0].Ready:
		return surge.SurgePod{}, "the pod is not ready", nil
	}
	return pods[0], "", nil
}

func (c *sharedStateCleanup) observe(ctx context.Context, gatewayID string) (surge.SurgePod, surge.PodStateStore, string, error) {
	pod, reason, err := c.singlePod(ctx, gatewayID)
	if reason != "" || err != nil {
		return pod, surge.PodStateStore{}, reason, err
	}
	live, err := c.live(ctx, pod)
	if err != nil {
		return pod, live, "the pod does not report its state store", nil
	}
	return pod, live, "", nil
}

func (c *sharedStateCleanup) confirm(ctx context.Context, gatewayID string, pod surge.SurgePod, live surge.PodStateStore) bool {
	again, store, reason, err := c.observe(ctx, gatewayID)
	if reason != "" || err != nil || again.UID != pod.UID || store != live {
		c.skip(gatewayID, "the pod or its state store changed during the pass")
		return false
	}
	return true
}

func (c *sharedStateCleanup) gateway(ctx context.Context, root platformstate.GatewayRoot) error {
	if !sharedStateSettled(root) {
		c.setCleanPod(root.GatewayID, "")
		return nil
	}
	if uid := c.cleanPod(root.GatewayID); uid != "" {
		pod, reason, err := c.singlePod(ctx, root.GatewayID)
		if err != nil {
			return err
		}
		if reason == "" && pod.UID == uid {
			return nil
		}
		c.setCleanPod(root.GatewayID, "")
	}
	pod, live, reason, err := c.observe(ctx, root.GatewayID)
	if err != nil {
		return err
	}
	if reason != "" {
		c.skip(root.GatewayID, reason)
		return nil
	}
	assignments, err := c.store.Gateways.ListAssignments(ctx, root.GatewayID, 0)
	if err != nil {
		return err
	}
	if !sharedAssignmentsSettled(assignments) {
		return nil
	}
	s, err := resolveStore(root, nil, c.env)
	if err != nil {
		return err
	}
	owner := storeRole("shared", s.scope+":"+s.id)
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	conn, err := c.connect(ctx, s.admin)
	if err != nil {
		return errors.New("store administration connection failed")
	}
	defer conn.Close(ctx)
	owned, err := ownedStateNamespaces(ctx, conn, owner)
	if err != nil {
		return err
	}
	if len(owned) == 0 {
		c.skip(root.GatewayID, "its own store role owns no schemas")
		return nil
	}
	var schemas []sharedStateSchema
	var serving sharedStateSchema
	unreadable := 0
	for _, ns := range owned {
		s, err := readStateIdentity(ctx, conn, ns)
		if errors.Is(err, errStateIdentityUnreadable) {
			unreadable++
			c.skip(root.GatewayID, "the identity of schema "+ns.Name+" cannot be read")
			continue
		}
		if err != nil {
			return err
		}
		if s != nil {
			if s.Name == live.Schema && s.StoreID == live.StoreID {
				serving = *s
			}
			schemas = append(schemas, *s)
		}
	}
	orphan, others, err := c.pickOrphan(ctx, root.GatewayID, schemas, live)
	if err != nil {
		return err
	}
	if others == 0 && unreadable == 0 {
		c.setCleanPod(root.GatewayID, pod.UID)
	}
	if orphan == nil {
		return nil
	}
	tx, err := conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	c.lastAttempt.Store(root.GatewayID, orphan.OID)
	return c.drop(ctx, tx, root, owner, *orphan, pod, serving)
}

func ownedStateNamespaces(ctx context.Context, q stateQuerier, owner string) ([]sharedStateSchema, error) {
	rows, err := q.Query(ctx, `SELECT n.oid::text, n.nspname::text FROM pg_catalog.pg_namespace n
		JOIN pg_catalog.pg_roles r ON r.oid = n.nspowner
		WHERE r.rolname = $1 AND (SELECT count(*) FROM pg_catalog.pg_class c WHERE c.relnamespace = n.oid AND c.relkind = 'r'
			AND c.relname IN ('schema_meta', 'openclaw_schema_meta')) = 2
		ORDER BY n.oid`, owner)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (sharedStateSchema, error) {
		var s sharedStateSchema
		return s, row.Scan(&s.OID, &s.Name)
	})
}

func readStateIdentity(ctx context.Context, q stateQuerier, ns sharedStateSchema) (*sharedStateSchema, error) {
	schema := pgx.Identifier{ns.Name}.Sanitize()
	var stores, primaries int
	var store, role string
	var agent *string
	err := q.QueryRow(ctx, `SELECT (SELECT count(*) FROM `+schema+`.openclaw_schema_meta), (SELECT count(*) FROM `+schema+`.schema_meta WHERE meta_key = 'primary'),
		m.store::text, m.store_id::text, p.role::text, p.agent_id::text, COALESCE(p.created_at::bigint, 0)
		FROM `+schema+`.openclaw_schema_meta m CROSS JOIN `+schema+`.schema_meta p WHERE p.meta_key = 'primary' LIMIT 1`).
		Scan(&stores, &primaries, &store, &ns.StoreID, &role, &agent, &ns.CreatedAt)
	var pgErr *pgconn.PgError
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil, nil
	case errors.As(err, &pgErr) && (pgErr.Code == "42703" || pgErr.Code == "42P01"):
		return nil, errStateIdentityUnreadable
	case err != nil:
		return nil, err
	}
	if stores != 1 || primaries != 1 || store != "state" || role != "global" || agent != nil {
		return nil, nil
	}
	if !(surge.PodStateStore{Schema: ns.Name, StoreID: ns.StoreID}).Valid() {
		return nil, errStateIdentityUnreadable
	}
	return &ns, nil
}

func (c *sharedStateCleanup) pickOrphan(ctx context.Context, gatewayID string, schemas []sharedStateSchema, live surge.PodStateStore) (*sharedStateSchema, int, error) {
	now := c.now().UnixMilli()
	var liveFound bool
	var pick *sharedStateSchema
	others := 0
	// Try one orphan per pass. Resume after the last attempt so a blocked
	// schema cannot monopolize later passes. The input is ordered by OID.
	slices.SortStableFunc(schemas, func(a, b sharedStateSchema) int { return cmp.Compare(a.CreatedAt, b.CreatedAt) })
	last, _ := c.lastAttempt.LoadAndDelete(gatewayID)
	start := 1 + slices.IndexFunc(schemas, func(s sharedStateSchema) bool { return s.OID == last })
	for offset := range schemas {
		i := (start + offset) % len(schemas)
		s := schemas[i]
		if s.Name == live.Schema || s.StoreID == live.StoreID {
			liveFound = liveFound || s.Name == live.Schema && s.StoreID == live.StoreID
			continue
		}
		others++
		if s.CreatedAt < sharedStateEarliestMs || s.CreatedAt > now {
			c.skip(gatewayID, "schema "+s.Name+" has a creation time that is not milliseconds since 2020")
			continue
		}
		if now-s.CreatedAt < sharedStateMinimumAge.Milliseconds() || pick != nil {
			continue
		}
		recorded, err := c.store.AgentStores.NamesStore(ctx, s.Name, s.StoreID)
		if err != nil {
			return nil, others, err
		}
		if !recorded {
			pick = &schemas[i]
		}
	}
	if !liveFound {
		return nil, others, errors.New("the reported state store is not among the schemas this gateway's store role owns")
	}
	return pick, others, nil
}

// Read both identities under write-conflicting locks until commit.
func fenceStateStore(ctx context.Context, tx pgx.Tx, owner string, ns sharedStateSchema) error {
	if _, err := tx.Exec(ctx, "LOCK TABLE "+pgx.Identifier{ns.Name, "openclaw_schema_meta"}.Sanitize()+", "+pgx.Identifier{ns.Name, "schema_meta"}.Sanitize()+" IN SHARE MODE NOWAIT"); err != nil {
		return err
	}
	var name, currentOwner string
	if err := tx.QueryRow(ctx, "SELECT n.nspname::text, r.rolname::text FROM pg_catalog.pg_namespace n JOIN pg_catalog.pg_roles r ON r.oid = n.nspowner WHERE n.oid = $1::text::oid", ns.OID).Scan(&name, &currentOwner); err != nil {
		return err
	}
	current, err := readStateIdentity(ctx, tx, sharedStateSchema{OID: ns.OID, Name: ns.Name})
	if err != nil {
		return err
	}
	if name != ns.Name || currentOwner != owner || current == nil || *current != ns {
		return errors.New("state store identity changed before cleanup")
	}
	return nil
}

func (c *sharedStateCleanup) assertOrphan(ctx context.Context, tx *platformstate.Store, root platformstate.GatewayRoot, target sharedStateSchema) error {
	current, err := tx.Gateways.GetRoot(ctx, root.GatewayID)
	if err != nil {
		return err
	}
	assignments, err := tx.Gateways.ListAssignments(ctx, root.GatewayID, 0)
	if err != nil {
		return err
	}
	if current == nil || !sharedStateSettled(*current) || value(current.AgentStoreShardID) != value(root.AgentStoreShardID) || !sharedAssignmentsSettled(assignments) {
		return errors.New("the gateway changed before cleanup")
	}
	recorded, err := tx.AgentStores.NamesStore(ctx, target.Name, target.StoreID)
	if err == nil && recorded {
		err = errors.New("the state store was recorded before cleanup")
	}
	return err
}

func (c *sharedStateCleanup) drop(ctx context.Context, tx pgx.Tx, root platformstate.GatewayRoot, owner string, target sharedStateSchema, pod surge.SurgePod, serving sharedStateSchema) error {
	if err := lockGatewayStores(ctx, tx, root.GatewayID); err != nil {
		return err
	}
	live := surge.PodStateStore{Schema: serving.Name, StoreID: serving.StoreID}
	claimed := "octogee_cleanup_" + target.OID
	if _, err := tx.Exec(ctx, "ALTER SCHEMA "+pgx.Identifier{target.Name}.Sanitize()+" RENAME TO "+pgx.Identifier{claimed}.Sanitize()); err != nil {
		return err
	}
	candidate := target
	candidate.Name = claimed
	if err := fenceStateStore(ctx, tx, owner, candidate); err != nil {
		return err
	}
	lost := map[string]any{}
	for _, w := range sharedStateLostWork {
		table := pgx.Identifier{claimed, w.table}.Sanitize()
		var exists bool
		if err := tx.QueryRow(ctx, "SELECT to_regclass($1) IS NOT NULL", table).Scan(&exists); err != nil {
			return err
		}
		var n int64
		if exists {
			if _, err := tx.Exec(ctx, "LOCK TABLE "+table+" IN SHARE MODE NOWAIT"); err != nil {
				return err
			}
			if err := tx.QueryRow(ctx, "SELECT count(*) FROM "+table+" WHERE "+w.pending).Scan(&n); err != nil {
				return fmt.Errorf("count %s: %w", w.table, err)
			}
		}
		lost[w.name] = n
	}
	if err := migration.DropStoreSchema(ctx, tx, target.OID, claimed); err != nil {
		return err
	}
	if !c.confirm(ctx, root.GatewayID, pod, live) {
		return nil
	}
	now := c.now().UnixMilli()
	key := fmt.Sprintf("shared-state-schema-drop:%s:%s:%s:%d", root.GatewayID, target.OID, target.StoreID, now)
	auditID := fmt.Sprintf("audit-%x", sha256.Sum256([]byte(key)))
	compared := []any{map[string]any{"uid": pod.UID, "name": pod.Name, "stateStore": map[string]any{"storeId": live.StoreID, "schema": live.Schema}}}
	mutation := map[string]any{"kind": sharedStateDropKind, "schema": target.Name, "storeId": target.StoreID, "ageMs": now - target.CreatedAt, "comparedPods": compared, "lostWork": lost}
	if err := c.store.Journal.CreateAudit(ctx, map[string]any{
		"id": auditID, "idempotencyKey": key, "recordType": "audit", "schemaVersion": 1,
		"actor": "fleet-controller", "forced": false, "what": "drop an orphaned shared gateway state store",
		"why":             "No running pod of the gateway reports this state store",
		"target":          map[string]any{"gatewayId": root.GatewayID, "schema": target.Name, "storeId": target.StoreID, "namespaceOid": target.OID, "owner": owner, "agentStoreShardId": valueOr(value(root.AgentStoreShardID), defaultCell)},
		"preActionStatus": map[string]any{"createdAt": target.CreatedAt}, "mutation": mutation, "mutationFingerprint": helm.CanonicalFingerprint(mutation),
		"aliasPlan": []any{}, "actionClaimId": auditID, "actionStartedAt": now, "actionRecoveryCount": 0,
		"status": "in-progress", "lifecycleStage": "action-started", "createdAt": now, "expireAt": platformstate.JournalExpiry(now),
	}); err != nil {
		return err
	}
	committing, committed := false, false
	err := c.store.HoldSharedGateway(ctx, root.GatewayID, func(held *platformstate.Store) error {
		if err := c.assertOrphan(ctx, held, root, target); err != nil {
			return err
		}
		// Bound the final observation while platform writers are fenced.
		probe, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		if !c.confirm(probe, root.GatewayID, pod, live) {
			return errors.New("gateway observation changed before cleanup commit")
		}
		if err := fenceStateStore(probe, tx, owner, serving); err != nil {
			return err
		}
		committing = true
		err := tx.Commit(ctx)
		committed = err == nil
		return err
	})
	switch {
	case committed:
		return c.finishAudit(ctx, auditID, nil)
	case committing:
		return err
	default:
		return errors.Join(err, c.finishAudit(ctx, auditID, err))
	}
}
