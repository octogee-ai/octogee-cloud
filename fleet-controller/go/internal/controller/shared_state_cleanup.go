package controller

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

const sharedStateMinimumAge = time.Hour

var sharedStateLostWork = []struct{ name, table, pending string }{
	{"pendingDeliveries", "delivery_queue_entries", "status = 'pending'"},
	{"pendingInboxMessages", "session_inbox", "state = 'pending'"},
	{"unfinishedPublications", "github_publication_requests", "status IN ('requested', 'publishing')"},
	{"pendingApprovals", "operator_approvals", "status = 'pending'"},
}

type sharedStateSchema struct {
	OID, Name, StoreID string
	CreatedAt          int64
}

type sharedStateCleanup struct {
	store   *platformstate.Store
	env     map[string]string
	now     func() time.Time
	pods    func(context.Context, string) ([]surge.SurgePod, error)
	live    func(context.Context, surge.SurgePod) (surge.PodStateStore, error)
	connect func(context.Context, string) (*pgx.Conn, error)
}

func (d *deploymentReconciler) sharedStateCleanup() *sharedStateCleanup {
	return &sharedStateCleanup{
		store: d.store, env: d.env, now: d.now, live: d.surge.ReadPodStateStore, connect: connectAgentStore,
		pods: func(ctx context.Context, id string) ([]surge.SurgePod, error) {
			list, err := d.k8s.ListResources(ctx, "v1", "Pod", d.namespace, "app=octogee-gateway,gateway-id="+id)
			if err != nil {
				return nil, err
			}
			return observeSurgePods(id, list.Items)
		},
	}
}

func (c *sharedStateCleanup) tick(ctx context.Context) error {
	roots, err := c.store.Gateways.ListRoots(ctx, platformstate.GatewayRootFilter{GatewayClass: "shared"})
	if err != nil {
		return err
	}
	var failures []error
	for _, root := range roots {
		if err := c.gateway(ctx, root); err != nil {
			failures = append(failures, fmt.Errorf("%s state store cleanup: %w", root.GatewayID, err))
		}
	}
	return errors.Join(failures...)
}

func sharedStateSettled(root platformstate.GatewayRoot) bool {
	return root.GatewayClass == "shared" && root.OwnerUID == nil && root.DesiredStatus == "running" && root.RetirementClaim == nil &&
		root.RuntimeRestartFence == nil && root.LiveRelease != nil && *root.LiveRelease == root.DesiredRelease
}

func (c *sharedStateCleanup) observe(ctx context.Context, root platformstate.GatewayRoot) (surge.SurgePod, surge.PodStateStore, error) {
	pods, err := c.pods(ctx, root.GatewayID)
	if err != nil {
		return surge.SurgePod{}, surge.PodStateStore{}, err
	}
	if len(pods) != 1 || !pods[0].Ready {
		return surge.SurgePod{}, surge.PodStateStore{}, errors.New("cleanup needs exactly one ready pod")
	}
	live, err := c.live(ctx, pods[0])
	return pods[0], live, err
}

func (c *sharedStateCleanup) gateway(ctx context.Context, root platformstate.GatewayRoot) error {
	if !sharedStateSettled(root) {
		return nil
	}
	pod, live, err := c.observe(ctx, root)
	if err != nil {
		return err
	}
	assignments, err := c.store.Gateways.ListAssignments(ctx, root.GatewayID, 0)
	if err != nil {
		return err
	}
	for _, a := range assignments {
		if a.State == "quiescing" || a.SharedSurgeForwardRecovery != nil {
			return nil
		}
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
	schemas, err := readSharedStateSchemas(ctx, conn, owner)
	if err != nil {
		return err
	}
	orphan, err := c.pickOrphan(ctx, schemas, live)
	if err != nil || orphan == nil {
		return err
	}
	tx, err := conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	return c.drop(ctx, tx, root, owner, *orphan, pod, live)
}

func readSharedStateSchemas(ctx context.Context, q interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
	QueryRow(context.Context, string, ...any) pgx.Row
}, owner string) ([]sharedStateSchema, error) {
	rows, err := q.Query(ctx, `SELECT n.oid::text, n.nspname::text FROM pg_catalog.pg_namespace n
		JOIN pg_catalog.pg_roles r ON r.oid = n.nspowner
		WHERE r.rolname = $1 AND (SELECT count(*) FROM pg_catalog.pg_class c WHERE c.relnamespace = n.oid AND c.relkind = 'r'
			AND c.relname IN ('schema_meta', 'openclaw_schema_meta')) = 2
		ORDER BY n.oid`, owner)
	if err != nil {
		return nil, err
	}
	found, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (sharedStateSchema, error) {
		var s sharedStateSchema
		return s, row.Scan(&s.OID, &s.Name)
	})
	if err != nil {
		return nil, err
	}
	var out []sharedStateSchema
	for _, s := range found {
		ns := pgx.Identifier{s.Name}.Sanitize()
		var stores, primaries int
		var store, role string
		var agent *string
		if err := q.QueryRow(ctx, `SELECT (SELECT count(*) FROM `+ns+`.openclaw_schema_meta), (SELECT count(*) FROM `+ns+`.schema_meta WHERE meta_key = 'primary'),
			m.store::text, m.store_id::text, p.role::text, p.agent_id::text, p.created_at::bigint
			FROM `+ns+`.openclaw_schema_meta m CROSS JOIN `+ns+`.schema_meta p WHERE p.meta_key = 'primary' LIMIT 1`).
			Scan(&stores, &primaries, &store, &s.StoreID, &role, &agent, &s.CreatedAt); errors.Is(err, pgx.ErrNoRows) {
			continue
		} else if err != nil {
			return nil, err
		}
		if stores == 1 && primaries == 1 && store == "state" && role == "global" && agent == nil {
			out = append(out, s)
		}
	}
	return out, nil
}

func (c *sharedStateCleanup) pickOrphan(ctx context.Context, schemas []sharedStateSchema, live surge.PodStateStore) (*sharedStateSchema, error) {
	now := c.now().UnixMilli()
	var liveFound bool
	var pick *sharedStateSchema
	for i, s := range schemas {
		if s.Name == live.Schema || s.StoreID == live.StoreID {
			liveFound = s.Name == live.Schema && s.StoreID == live.StoreID
			continue
		}
		if s.CreatedAt <= 0 || now-s.CreatedAt < sharedStateMinimumAge.Milliseconds() || pick != nil && s.CreatedAt >= pick.CreatedAt {
			continue
		}
		recorded, err := c.store.AgentStores.NamesStore(ctx, s.Name, s.StoreID)
		if err != nil {
			return nil, err
		}
		if !recorded {
			pick = &schemas[i]
		}
	}
	if !liveFound {
		return nil, errors.New("the reported state store is not owned by this gateway")
	}
	return pick, nil
}

func (c *sharedStateCleanup) drop(ctx context.Context, tx pgx.Tx, root platformstate.GatewayRoot, owner string, target sharedStateSchema, pod surge.SurgePod, live surge.PodStateStore) error {
	if _, err := tx.Exec(ctx, "SET LOCAL lock_timeout = '5s'"); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", "octogee-agent-store-credentials:gateway:"+root.GatewayID); err != nil {
		return err
	}
	current, err := readSharedStateSchemas(ctx, tx, owner)
	if err != nil {
		return err
	}
	var still bool
	for _, s := range current {
		still = still || s == target
	}
	if !still {
		return errors.New("state store identity changed before cleanup")
	}
	if err := migration.AssertNoExternalStoreDependency(ctx, tx, target.OID, target.Name); err != nil {
		return err
	}
	lost := map[string]any{}
	for _, w := range sharedStateLostWork {
		table := pgx.Identifier{target.Name, w.table}.Sanitize()
		var exists bool
		if err := tx.QueryRow(ctx, "SELECT to_regclass($1) IS NOT NULL", table).Scan(&exists); err != nil {
			return err
		}
		var n int64
		if exists {
			if err := tx.QueryRow(ctx, "SELECT count(*) FROM "+table+" WHERE "+w.pending).Scan(&n); err != nil {
				return fmt.Errorf("count %s: %w", w.table, err)
			}
		}
		lost[w.name] = n
	}
	if _, _, err := c.observe(ctx, root); err != nil {
		return err
	}
	now := c.now().UnixMilli()
	key := fmt.Sprintf("shared-state-schema-drop:%s:%s:%s:%d", root.GatewayID, target.OID, target.StoreID, now)
	auditID := fmt.Sprintf("audit-%x", sha256.Sum256([]byte(key)))
	compared := []any{map[string]any{"uid": pod.UID, "name": pod.Name, "stateStore": map[string]any{"storeId": live.StoreID, "schema": live.Schema}}}
	mutation := map[string]any{"kind": "drop-shared-state-schema", "schema": target.Name, "storeId": target.StoreID, "ageMs": now - target.CreatedAt, "comparedPods": compared, "lostWork": lost}
	if err := c.store.Journal.CreateAudit(ctx, map[string]any{
		"id": auditID, "idempotencyKey": key, "recordType": "audit", "schemaVersion": 1,
		"actor": "fleet-controller", "forced": false, "what": "drop an orphaned shared gateway state store",
		"why":             "No running pod of the gateway reports this state store",
		"target":          map[string]any{"gatewayId": root.GatewayID, "schema": target.Name, "storeId": target.StoreID, "namespaceOid": target.OID, "owner": owner},
		"preActionStatus": map[string]any{"createdAt": target.CreatedAt}, "mutation": mutation, "mutationFingerprint": helm.CanonicalFingerprint(mutation),
		"aliasPlan": []any{}, "actionClaimId": auditID, "actionStartedAt": now, "actionRecoveryCount": 0,
		"status": "in-progress", "lifecycleStage": "action-started", "createdAt": now, "expireAt": platformstate.JournalExpiry(now),
	}); err != nil {
		return err
	}
	fence := &platformstate.OperationAuditFence{Statuses: []string{"in-progress"}, HasActionClaimID: true, ActionClaimID: &auditID}
	_, err = tx.Exec(ctx, "DROP SCHEMA "+pgx.Identifier{target.Name}.Sanitize()+" CASCADE")
	if err == nil {
		err = tx.Commit(ctx)
	}
	patch := map[string]any{"status": "completed", "lifecycleStage": "action-completed", "outcome": "completed", "completedAt": c.now().UnixMilli()}
	if err != nil {
		patch = map[string]any{"status": "failed", "lifecycleStage": "action-failed", "outcome": "failed", "completedAt": c.now().UnixMilli(), "error": err.Error()}
	}
	return errors.Join(err, c.store.Journal.PatchAudit(ctx, auditID, patch, fence))
}
