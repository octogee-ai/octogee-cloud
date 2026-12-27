package store

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/apierr"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/giteanaming"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/resources"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/types"
)

const DefaultChangeRetention = 24 * time.Hour

type ProvisioningStore struct {
	db              *Database
	changeRetention time.Duration
}

func NewProvisioningStore(db *Database, changeRetention time.Duration) *ProvisioningStore {
	if changeRetention <= 0 {
		changeRetention = DefaultChangeRetention
	}
	return &ProvisioningStore{
		db:              db,
		changeRetention: changeRetention,
	}
}

func (s *ProvisioningStore) ChangeRetention() time.Duration {
	return s.changeRetention
}

type GitKeyRow struct {
	UID                 string
	GatewayID           string
	Holder              string
	Generation          int
	ResourceVersion     int64
	PublicKey           string
	RegisteredPublicKey *string
	DeletionRequestedAt *time.Time
	ObservedGeneration  int
	Conditions          []types.ProvisioningCondition
	Refusals            int
	RetryAfter          *time.Time
	PutSequence         int
	ObservedPutSequence int
	LastPutAt           time.Time
}

func ToGitKey(row GitKeyRow) types.GitKey {
	var delAt *string
	if row.DeletionRequestedAt != nil {
		s := types.FormatISO(*row.DeletionRequestedAt)
		delAt = &s
	}
	var nextAt *string
	if row.RetryAfter != nil {
		s := types.FormatISO(*row.RetryAfter)
		nextAt = &s
	}
	conds := row.Conditions
	if conds == nil {
		conds = []types.ProvisioningCondition{}
	}
	return types.GitKey{
		UID:                 row.UID,
		GatewayID:           row.GatewayID,
		Holder:              row.Holder,
		Generation:          row.Generation,
		PutSequence:         row.PutSequence,
		ResourceVersion:     strconv.FormatInt(row.ResourceVersion, 10),
		DeletionRequestedAt: delAt,
		Spec:                types.GitKeySpec{PublicKey: row.PublicKey},
		Status: types.GitKeyStatus{
			ObservedGeneration:  row.ObservedGeneration,
			Conditions:          conds,
			NextAttemptAt:       nextAt,
			ObservedPutSequence: row.ObservedPutSequence,
		},
	}
}

func (s *ProvisioningStore) selectResourceSQL() string {
	t := s.db.Table
	return fmt.Sprintf(`SELECT p.uid, p.generation, p.resource_version, p.source_revision, p.spec, p.observed_generation, p.conditions, p.outputs,
        w.state, w.due_at, w.attempts, w.last_attempt_at, w.lease_expires_at,
        (SELECT array_agg(c.name ORDER BY c.name) FROM %s c WHERE c.uid = p.uid) AS credential_names
      FROM %s p JOIN %s w ON w.uid = p.uid`,
		t("credentials"), t("provisionings"), t("provisioning_work"))
}

func scanResource(row pgx.Row) (*types.UserProvisioning, error) {
	var (
		uid                string
		generation         int
		resourceVersion    int64
		sourceRevision     int64
		specRaw            []byte
		observedGeneration int
		conditionsRaw      []byte
		outputsRaw         []byte
		state              string
		dueAt              time.Time
		attempts           int
		lastAttemptAt      *time.Time
		leaseExpiresAt     *time.Time
		credNames          []string
	)
	err := row.Scan(
		&uid, &generation, &resourceVersion, &sourceRevision, &specRaw,
		&observedGeneration, &conditionsRaw, &outputsRaw,
		&state, &dueAt, &attempts, &lastAttemptAt, &leaseExpiresAt, &credNames,
	)
	if err != nil {
		return nil, err
	}
	var spec types.UserProvisioningSpec
	if err := json.Unmarshal(specRaw, &spec); err != nil {
		return nil, err
	}
	if spec.Git.Repositories == nil {
		spec.Git.Repositories = []string{}
	}
	if spec.AgentIDs == nil {
		spec.AgentIDs = []string{}
	}
	var conditions []types.ProvisioningCondition
	if err := json.Unmarshal(conditionsRaw, &conditions); err != nil {
		return nil, err
	}
	if conditions == nil {
		conditions = []types.ProvisioningCondition{}
	}
	var storedOutputs types.StoredOutputs
	if err := json.Unmarshal(outputsRaw, &storedOutputs); err != nil {
		return nil, err
	}
	if credNames == nil {
		credNames = []string{}
	}
	sort.Strings(credNames)

	var nextAttemptAt *string
	if state == "queued" || state == "retrying" || state == "idle" {
		formatted := types.FormatISO(dueAt)
		nextAttemptAt = &formatted
	}
	var lastAttemptStr *string
	if lastAttemptAt != nil {
		formatted := types.FormatISO(*lastAttemptAt)
		lastAttemptStr = &formatted
	}

	return &types.UserProvisioning{
		UID:             uid,
		Generation:      generation,
		ResourceVersion: strconv.FormatInt(resourceVersion, 10),
		SourceRevision:  strconv.FormatInt(sourceRevision, 10),
		Spec:            spec,
		Status: types.UserProvisioningStatus{
			ObservedGeneration: observedGeneration,
			Conditions:         conditions,
			Outputs: types.UserProvisioningOutputs{
				Chat:        storedOutputs.Chat,
				Git:         storedOutputs.Git,
				Credentials: credNames,
			},
			Work: types.ProvisioningWorkStatus{
				State:         state,
				Attempts:      attempts,
				NextAttemptAt: nextAttemptAt,
				LastAttemptAt: lastAttemptStr,
			},
		},
	}, nil
}

func (s *ProvisioningStore) readResource(ctx context.Context, db DBTX, uid string) (*types.UserProvisioning, error) {
	res, err := scanResource(db.QueryRow(ctx, s.selectResourceSQL()+` WHERE p.uid = $1`, uid))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return res, err
}

func (s *ProvisioningStore) Get(ctx context.Context, uid string) (*types.UserProvisioning, error) {
	return s.readResource(ctx, s.db.Pool, uid)
}

func (s *ProvisioningStore) deletedSourceRevision(ctx context.Context, db DBTX, uid string) (*int64, error) {
	var rev int64
	err := db.QueryRow(ctx, fmt.Sprintf(`SELECT source_revision FROM %s WHERE uid = $1`, s.db.Table("deleted_sources")), uid).Scan(&rev)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &rev, nil
}

func (s *ProvisioningStore) makeDue(ctx context.Context, tx pgx.Tx, uid string) error {
	_, err := tx.Exec(ctx,
		fmt.Sprintf(`UPDATE %s
         SET dirty = (state = 'running'),
             state = CASE WHEN state = 'running' THEN state ELSE 'queued' END,
             attempts = CASE WHEN state = 'running' THEN attempts ELSE 0 END,
             due_at = CASE WHEN state = 'running' THEN due_at ELSE now() END
       WHERE uid = $1`, s.db.Table("provisioning_work")),
		uid,
	)
	return err
}

func (s *ProvisioningStore) makeKeyWorkDue(ctx context.Context, tx pgx.Tx, uid string) error {
	_, err := tx.Exec(ctx,
		fmt.Sprintf(`UPDATE %s
         SET dirty = dirty OR (state = 'running' AND NOT keys_only),
             state = CASE WHEN state IN ('running', 'parked') THEN state ELSE 'queued' END,
             due_at = CASE WHEN state IN ('running', 'parked') THEN due_at ELSE now() END
       WHERE uid = $1`, s.db.Table("provisioning_work")),
		uid,
	)
	return err
}

func (s *ProvisioningStore) Put(ctx context.Context, uid string, spec types.UserProvisioningSpec, sourceRevision int64, expectedResourceVersion *string) (string, *types.UserProvisioning, error) {
	t := s.db.Table
	var outcome string
	var resource *types.UserProvisioning
	err := s.db.Write(ctx, func(tx pgx.Tx, bumpVersion BumpVersionFunc) error {
		var (
			curRV      int64
			curSrcRev  int64
			curSpecRaw []byte
		)
		err := tx.QueryRow(ctx, fmt.Sprintf(`SELECT resource_version, source_revision, spec FROM %s WHERE uid = $1 FOR UPDATE`, t("provisionings")), uid).
			Scan(&curRV, &curSrcRev, &curSpecRaw)
		exists := !errors.Is(err, pgx.ErrNoRows)
		if err != nil && exists {
			return err
		}
		if exists && sourceRevision < curSrcRev {
			return apierr.New(409, "stale-source-revision", fmt.Sprintf("sourceRevision %d is older than this provisioning's %d", sourceRevision, curSrcRev))
		}
		if !exists {
			deleted, err := s.deletedSourceRevision(ctx, tx, uid)
			if err != nil {
				return err
			}
			if deleted != nil && sourceRevision <= *deleted {
				return apierr.New(409, "stale-source-revision", fmt.Sprintf("sourceRevision %d does not follow the deletion of this user's provisioning at %d; a readmission needs a newer one", sourceRevision, *deleted))
			}
		}
		if expectedResourceVersion != nil && (!exists || strconv.FormatInt(curRV, 10) != *expectedResourceVersion) {
			return apierr.New(409, "precondition-failed", "expectedResourceVersion no longer holds")
		}

		if exists {
			var curSpec types.UserProvisioningSpec
			if err := json.Unmarshal(curSpecRaw, &curSpec); err != nil {
				return err
			}
			if resources.SameSpec(curSpec, spec) {
				if sourceRevision > curSrcRev {
					ver, err := bumpVersion(uid)
					if err != nil {
						return err
					}
					if _, err := tx.Exec(ctx, fmt.Sprintf(`UPDATE %s SET resource_version = $2, source_revision = $3 WHERE uid = $1`, t("provisionings")), uid, ver, sourceRevision); err != nil {
						return err
					}
				}
				res, err := s.readResource(ctx, tx, uid)
				if err != nil {
					return err
				}
				outcome = "unchanged"
				resource = res
				return nil
			}
		}

		ver, err := bumpVersion(uid)
		if err != nil {
			return err
		}
		specJSON, err := json.Marshal(spec)
		if err != nil {
			return err
		}
		if !exists {
			condsJSON, err := json.Marshal(resources.PendingConditions(types.UserProvisioningConditionTypes, time.Now().UTC()))
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx,
				fmt.Sprintf(`INSERT INTO %s (uid, generation, resource_version, source_revision, spec, conditions, outputs) VALUES ($1, 1, $2, $3, $4, $5, '{}'::jsonb)`, t("provisionings")),
				uid, ver, sourceRevision, string(specJSON), string(condsJSON),
			); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, fmt.Sprintf(`INSERT INTO %s (uid, state, due_at) VALUES ($1, 'queued', now())`, t("provisioning_work")), uid); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, fmt.Sprintf(`DELETE FROM %s WHERE uid = $1`, t("deleted_sources")), uid); err != nil {
				return err
			}
			res, err := s.readResource(ctx, tx, uid)
			if err != nil {
				return err
			}
			outcome = "created"
			resource = res
			return nil
		}

		if _, err := tx.Exec(ctx,
			fmt.Sprintf(`UPDATE %s SET generation = generation + 1, resource_version = $2, source_revision = $3, spec = $4 WHERE uid = $1`, t("provisionings")),
			uid, ver, sourceRevision, string(specJSON),
		); err != nil {
			return err
		}
		if err := s.makeDue(ctx, tx, uid); err != nil {
			return err
		}
		res, err := s.readResource(ctx, tx, uid)
		if err != nil {
			return err
		}
		outcome = "changed"
		resource = res
		return nil
	})
	return outcome, resource, err
}

func (s *ProvisioningStore) Delete(ctx context.Context, uid string, sourceRevision int64) error {
	t := s.db.Table
	return s.db.Write(ctx, func(tx pgx.Tx, bumpVersion BumpVersionFunc) error {
		var running bool
		var curSrcRev int64
		err := tx.QueryRow(ctx,
			fmt.Sprintf(`SELECT (w.state = 'running' AND w.lease_expires_at > now()) AS running, p.source_revision
           FROM %s p JOIN %s w ON w.uid = p.uid WHERE p.uid = $1 FOR UPDATE OF p`, t("provisionings"), t("provisioning_work")),
			uid,
		).Scan(&running, &curSrcRev)
		exists := !errors.Is(err, pgx.ErrNoRows)
		if err != nil && exists {
			return err
		}
		if exists && sourceRevision < curSrcRev {
			return apierr.New(409, "stale-source-revision", fmt.Sprintf("sourceRevision %d is older than this provisioning's %d", sourceRevision, curSrcRev))
		}
		if exists && running {
			return apierr.New(409, "work-running", "an attempt is running for this user; ask again when it finishes")
		}
		if _, err := tx.Exec(ctx,
			fmt.Sprintf(`INSERT INTO %s AS d (uid, source_revision, deleted_at) VALUES ($1, $2, now())
           ON CONFLICT (uid) DO UPDATE SET source_revision = GREATEST(d.source_revision, EXCLUDED.source_revision), deleted_at = now()`, t("deleted_sources")),
			uid, sourceRevision,
		); err != nil {
			return err
		}
		if !exists {
			return nil
		}
		if _, err := tx.Exec(ctx, fmt.Sprintf(`DELETE FROM %s WHERE uid = $1`, t("provisionings")), uid); err != nil {
			return err
		}
		ver, err := bumpVersion(uid)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, fmt.Sprintf(`INSERT INTO %s (resource_version, uid) VALUES ($1, $2)`, t("deletions")), ver, uid)
		return err
	})
}

type RetryOutcome struct {
	Replayed bool
	Status   int
	RawBody  json.RawMessage
	Resource *types.UserProvisioning
}

func (s *ProvisioningStore) Retry(ctx context.Context, uid string, expectedAttempts *int, idempotencyKey *string) (RetryOutcome, error) {
	t := s.db.Table
	hashInput, err := json.Marshal(struct {
		UID              string `json:"uid"`
		ExpectedAttempts *int   `json:"expectedAttempts"`
	}{UID: uid, ExpectedAttempts: expectedAttempts})
	if err != nil {
		return RetryOutcome{}, err
	}
	sum := sha256.Sum256(hashInput)
	requestHash := hex.EncodeToString(sum[:])

	var out RetryOutcome
	err = s.db.Write(ctx, func(tx pgx.Tx, bumpVersion BumpVersionFunc) error {
		if idempotencyKey != nil {
			if _, err := tx.Exec(ctx, fmt.Sprintf(`DELETE FROM %s WHERE created_at < now() - interval '24 hours'`, t("idempotency"))); err != nil {
				return err
			}
			var storedHash string
			var status int
			var bodyRaw []byte
			err := tx.QueryRow(ctx,
				fmt.Sprintf(`SELECT request_hash, status, body FROM %s WHERE key = $1`, t("idempotency")),
				*idempotencyKey,
			).Scan(&storedHash, &status, &bodyRaw)
			if err == nil {
				if storedHash != requestHash {
					return apierr.New(409, "idempotency-conflict", "this Idempotency-Key was used with a different request")
				}
				out = RetryOutcome{Replayed: true, Status: status, RawBody: json.RawMessage(bodyRaw)}
				return nil
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}

		var state string
		var attempts int
		var keysOnly bool
		err := tx.QueryRow(ctx,
			fmt.Sprintf(`SELECT w.state, w.attempts, w.keys_only FROM %s p JOIN %s w ON w.uid = p.uid WHERE p.uid = $1 FOR UPDATE OF p, w`, t("provisionings"), t("provisioning_work")),
			uid,
		).Scan(&state, &attempts, &keysOnly)
		if errors.Is(err, pgx.ErrNoRows) {
			return apierr.New(404, "not-found", "no provisioning for this user")
		}
		if err != nil {
			return err
		}
		if expectedAttempts != nil && attempts != *expectedAttempts {
			return apierr.New(409, "precondition-failed", fmt.Sprintf("expectedAttempts is %d; attempts is %d", *expectedAttempts, attempts))
		}
		releasingParked := state == "running" && keysOnly
		if state != "parked" && state != "retrying" && !releasingParked {
			return apierr.New(409, "not-retryable", fmt.Sprintf("work is %s; only parked or retrying work can be retried", state))
		}

		ver, err := bumpVersion(uid)
		if err != nil {
			return err
		}
		if releasingParked {
			if _, err := tx.Exec(ctx, fmt.Sprintf(`UPDATE %s SET dirty = true WHERE uid = $1`, t("provisioning_work")), uid); err != nil {
				return err
			}
		} else {
			if _, err := tx.Exec(ctx,
				fmt.Sprintf(`UPDATE %s SET state = 'queued', due_at = now(), attempts = CASE WHEN state = 'parked' THEN 0 ELSE attempts END WHERE uid = $1`, t("provisioning_work")),
				uid,
			); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, fmt.Sprintf(`UPDATE %s SET resource_version = $2 WHERE uid = $1`, t("provisionings")), uid, ver); err != nil {
			return err
		}
		resource, err := s.readResource(ctx, tx, uid)
		if err != nil {
			return err
		}
		if idempotencyKey != nil {
			resJSON, err := json.Marshal(resource)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx,
				fmt.Sprintf(`INSERT INTO %s (key, request_hash, status, body) VALUES ($1, $2, 202, $3)`, t("idempotency")),
				*idempotencyKey, requestHash, string(resJSON),
			); err != nil {
				return err
			}
		}
		out = RetryOutcome{Resource: resource}
		return nil
	})
	return out, err
}

func encodePageToken(uid string) string {
	raw, _ := json.Marshal(struct {
		After string `json:"after"`
	}{After: uid})
	return base64.RawURLEncoding.EncodeToString(raw)
}

func decodePageToken(token string) (string, error) {
	decoded, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return "", apierr.New(400, "invalid-request", "pageToken is not valid")
	}
	var obj map[string]any
	if err := json.Unmarshal(decoded, &obj); err != nil || obj == nil {
		return "", apierr.New(400, "invalid-request", "pageToken is not valid")
	}
	after, ok := obj["after"].(string)
	if !ok {
		return "", apierr.New(400, "invalid-request", "pageToken is not valid")
	}
	return after, nil
}

func (s *ProvisioningStore) List(ctx context.Context, query types.UserProvisioningListQuery) (types.UserProvisioningList, error) {
	limit := query.Limit
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}
	var where []string
	var params []any
	if query.PageToken != nil {
		after, err := decodePageToken(*query.PageToken)
		if err != nil {
			return types.UserProvisioningList{}, err
		}
		params = append(params, after)
		where = append(where, fmt.Sprintf("p.uid > $%d", len(params)))
	}
	if query.Ready != nil {
		prefix := ""
		if !*query.Ready {
			prefix = "NOT "
		}
		where = append(where, fmt.Sprintf("%sEXISTS (SELECT 1 FROM jsonb_array_elements(p.conditions) c WHERE c->>'type' = 'Ready' AND c->>'status' = 'True')", prefix))
	}
	if query.Reason != nil {
		params = append(params, *query.Reason)
		where = append(where, fmt.Sprintf("EXISTS (SELECT 1 FROM jsonb_array_elements(p.conditions) c WHERE c->>'reason' = $%d)", len(params)))
	}
	if query.WorkState != nil {
		params = append(params, *query.WorkState)
		where = append(where, fmt.Sprintf("w.state = $%d", len(params)))
	}
	params = append(params, limit+1)
	whereClause := ""
	if len(where) > 0 {
		whereClause = "WHERE " + strings.Join(where, " AND ")
	}

	var result types.UserProvisioningList
	err := s.db.Read(ctx, func(tx pgx.Tx) error {
		var counterVal int64
		if err := tx.QueryRow(ctx, fmt.Sprintf(`SELECT value FROM %s WHERE id = 1`, s.db.Table("counter"))).Scan(&counterVal); err != nil {
			return err
		}
		sqlStr := fmt.Sprintf(`%s %s ORDER BY p.uid LIMIT $%d`, s.selectResourceSQL(), whereClause, len(params))
		rows, err := tx.Query(ctx, sqlStr, params...)
		if err != nil {
			return err
		}
		defer rows.Close()
		items := make([]types.UserProvisioning, 0)
		for rows.Next() {
			item, err := scanResource(rows)
			if err != nil {
				return err
			}
			items = append(items, *item)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		var nextPageToken string
		if len(items) > limit {
			items = items[:limit]
			nextPageToken = encodePageToken(items[len(items)-1].UID)
		}
		result = types.UserProvisioningList{
			Items:           items,
			ResourceVersion: strconv.FormatInt(counterVal, 10),
			NextPageToken:   nextPageToken,
		}
		return nil
	})
	return result, err
}

type ChangesResult struct {
	Expired         bool
	Items           []types.UserProvisioning
	Deleted         []types.UserProvisioningDeletion
	ResourceVersion string
}

type changeEntry struct {
	version  int64
	item     *types.UserProvisioning
	deletion *types.UserProvisioningDeletion
}

func (s *ProvisioningStore) ChangesSince(ctx context.Context, resourceVersion int64, limit int) (ChangesResult, error) {
	var result ChangesResult
	err := s.db.Read(ctx, func(tx pgx.Tx) error {
		var current, prunedThrough int64
		if err := tx.QueryRow(ctx, fmt.Sprintf(`SELECT value, pruned_through FROM %s WHERE id = 1`, s.db.Table("counter"))).
			Scan(&current, &prunedThrough); err != nil {
			return err
		}
		if resourceVersion < prunedThrough || resourceVersion > current {
			result = ChangesResult{Expired: true}
			return nil
		}

		var changes []changeEntry
		liveRows, err := tx.Query(ctx,
			fmt.Sprintf(`%s WHERE p.resource_version > $1 ORDER BY p.resource_version LIMIT $2`, s.selectResourceSQL()),
			resourceVersion, limit+1,
		)
		if err != nil {
			return err
		}
		for liveRows.Next() {
			item, err := scanResource(liveRows)
			if err != nil {
				liveRows.Close()
				return err
			}
			ver, err := strconv.ParseInt(item.ResourceVersion, 10, 64)
			if err != nil {
				liveRows.Close()
				return err
			}
			changes = append(changes, changeEntry{version: ver, item: item})
		}
		if err := liveRows.Err(); err != nil {
			liveRows.Close()
			return err
		}
		liveRows.Close()

		goneRows, err := tx.Query(ctx,
			fmt.Sprintf(`SELECT uid, resource_version FROM %s WHERE resource_version > $1 ORDER BY resource_version LIMIT $2`, s.db.Table("deletions")),
			resourceVersion, limit+1,
		)
		if err != nil {
			return err
		}
		for goneRows.Next() {
			var uid string
			var rv int64
			if err := goneRows.Scan(&uid, &rv); err != nil {
				goneRows.Close()
				return err
			}
			del := types.UserProvisioningDeletion{UID: uid, ResourceVersion: strconv.FormatInt(rv, 10)}
			changes = append(changes, changeEntry{version: rv, deletion: &del})
		}
		if err := goneRows.Err(); err != nil {
			goneRows.Close()
			return err
		}
		goneRows.Close()

		sort.Slice(changes, func(i, j int) bool {
			return changes[i].version < changes[j].version
		})

		page := changes
		if len(page) > limit {
			page = page[:limit]
		}
		items := make([]types.UserProvisioning, 0)
		deleted := make([]types.UserProvisioningDeletion, 0)
		for _, ch := range page {
			if ch.item != nil {
				items = append(items, *ch.item)
			} else if ch.deletion != nil {
				deleted = append(deleted, *ch.deletion)
			}
		}
		through := current
		if len(changes) > limit && len(page) > 0 {
			through = page[len(page)-1].version
		}
		result = ChangesResult{
			Items:           items,
			Deleted:         deleted,
			ResourceVersion: strconv.FormatInt(through, 10),
		}
		return nil
	})
	return result, err
}

func (s *ProvisioningStore) PruneChangeLog(ctx context.Context) (int64, error) {
	t := s.db.Table
	var pruned int64
	err := s.db.Write(ctx, func(tx pgx.Tx, _ BumpVersionFunc) error {
		var through *int64
		if err := tx.QueryRow(ctx,
			fmt.Sprintf(`WITH gone AS (DELETE FROM %s WHERE written_at < now() - make_interval(secs => $1) RETURNING version)
         SELECT max(version) AS through, count(*) AS count FROM gone`, t("version_log")),
			s.changeRetention.Seconds(),
		).Scan(&through, &pruned); err != nil {
			return err
		}
		if through != nil {
			if _, err := tx.Exec(ctx, fmt.Sprintf(`UPDATE %s SET pruned_through = GREATEST(pruned_through, $1) WHERE id = 1`, t("counter")), *through); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, fmt.Sprintf(`DELETE FROM %s WHERE resource_version <= $1`, t("deletions")), *through); err != nil {
				return err
			}
		}
		return nil
	})
	return pruned, err
}

func (s *ProvisioningStore) Events(ctx context.Context, uid string) ([]types.ProvisioningAttempt, bool, error) {
	t := s.db.Table
	var found bool
	var items []types.ProvisioningAttempt
	err := s.db.Read(ctx, func(tx pgx.Tx) error {
		var exists int
		err := tx.QueryRow(ctx, fmt.Sprintf(`SELECT 1 FROM %s WHERE uid = $1`, t("provisionings")), uid).Scan(&exists)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		rows, err := tx.Query(ctx,
			fmt.Sprintf(`SELECT generation, started_at, finished_at, result, reason, steps FROM %s WHERE uid = $1 ORDER BY id DESC LIMIT 50`, t("attempts")),
			uid,
		)
		if err != nil {
			return err
		}
		defer rows.Close()
		items = make([]types.ProvisioningAttempt, 0)
		for rows.Next() {
			var (
				generation int
				startedAt  time.Time
				finishedAt time.Time
				result     string
				reason     *string
				stepsRaw   []byte
			)
			if err := rows.Scan(&generation, &startedAt, &finishedAt, &result, &reason, &stepsRaw); err != nil {
				return err
			}
			var steps []types.ProvisioningStepRecord
			if err := json.Unmarshal(stepsRaw, &steps); err != nil {
				return err
			}
			if steps == nil {
				steps = []types.ProvisioningStepRecord{}
			}
			attempt := types.ProvisioningAttempt{
				Generation: generation,
				StartedAt:  types.FormatISO(startedAt),
				FinishedAt: types.FormatISO(finishedAt),
				DurationMs: finishedAt.UnixMilli() - startedAt.UnixMilli(),
				Result:     result,
				Steps:      steps,
			}
			if reason != nil {
				attempt.Reason = *reason
			}
			items = append(items, attempt)
		}
		return rows.Err()
	})
	return items, found, err
}

func scanGitKeyRow(row pgx.Row) (GitKeyRow, error) {
	var out GitKeyRow
	var condsRaw []byte
	err := row.Scan(
		&out.UID, &out.GatewayID, &out.Generation, &out.ResourceVersion,
		&out.PublicKey, &out.RegisteredPublicKey, &out.DeletionRequestedAt,
		&out.ObservedGeneration, &condsRaw, &out.Refusals, &out.RetryAfter,
		&out.Holder, &out.PutSequence, &out.ObservedPutSequence, &out.LastPutAt,
	)
	if err != nil {
		return GitKeyRow{}, err
	}
	if err := json.Unmarshal(condsRaw, &out.Conditions); err != nil {
		return GitKeyRow{}, err
	}
	if out.Conditions == nil {
		out.Conditions = []types.ProvisioningCondition{}
	}
	return out, nil
}

const gitKeyColumns = `uid, gateway_id, generation, resource_version, public_key, registered_public_key, deletion_requested_at, observed_generation, conditions, refusals, retry_after, holder, put_sequence, observed_put_sequence, last_put_at`

func (s *ProvisioningStore) PutGitKey(ctx context.Context, uid string, holder resources.GitKeyHolder, spec types.GitKeySpec) (string, types.GitKey, error) {
	t := s.db.Table
	var outcome string
	var result types.GitKey
	err := s.db.Write(ctx, func(tx pgx.Tx, bumpVersion BumpVersionFunc) error {
		var exists int
		err := tx.QueryRow(ctx, fmt.Sprintf(`SELECT 1 FROM %s WHERE uid = $1 FOR UPDATE`, t("provisionings")), uid).Scan(&exists)
		if errors.Is(err, pgx.ErrNoRows) {
			return apierr.New(404, "not-found", "no provisioning for this user")
		}
		if err != nil {
			return err
		}

		current, err := scanGitKeyRow(tx.QueryRow(ctx,
			fmt.Sprintf(`SELECT %s FROM %s WHERE uid = $1 AND holder = $2 FOR UPDATE`, gitKeyColumns, t("git_keys")),
			uid, holder.Holder,
		))
		hasCurrent := !errors.Is(err, pgx.ErrNoRows)
		if err != nil && hasCurrent {
			return err
		}

		if hasCurrent && current.PublicKey == spec.PublicKey && current.DeletionRequestedAt == nil {
			keyVer, err := bumpVersion(uid)
			if err != nil {
				return err
			}
			touched, err := scanGitKeyRow(tx.QueryRow(ctx,
				fmt.Sprintf(`UPDATE %s SET put_sequence = put_sequence + 1, last_put_at = clock_timestamp(), refusals = 0, retry_after = NULL, resource_version = $3
            WHERE uid = $1 AND holder = $2 RETURNING %s`, t("git_keys"), gitKeyColumns),
				uid, holder.Holder, keyVer,
			))
			if err != nil {
				return err
			}
			if err := s.makeKeyWorkDue(ctx, tx, uid); err != nil {
				return err
			}
			outcome = "unchanged"
			result = ToGitKey(touched)
			return nil
		}

		keyVer, err := bumpVersion(uid)
		if err != nil {
			return err
		}
		userVer, err := bumpVersion(uid)
		if err != nil {
			return err
		}
		var written GitKeyRow
		if !hasCurrent {
			condsJSON, err := json.Marshal(resources.PendingConditions(types.GitKeyConditionTypes, time.Now().UTC()))
			if err != nil {
				return err
			}
			written, err = scanGitKeyRow(tx.QueryRow(ctx,
				fmt.Sprintf(`INSERT INTO %s (uid, gateway_id, holder, generation, resource_version, public_key, conditions, put_sequence) VALUES ($1, $2, $3, 1, $4, $5, $6, 1) RETURNING %s`, t("git_keys"), gitKeyColumns),
				uid, holder.GatewayID, holder.Holder, keyVer, spec.PublicKey, string(condsJSON),
			))
			if err != nil {
				return err
			}
			outcome = "created"
		} else {
			written, err = scanGitKeyRow(tx.QueryRow(ctx,
				fmt.Sprintf(`UPDATE %s SET generation = generation + 1, resource_version = $3, public_key = $4, deletion_requested_at = NULL,
              refusals = 0, retry_after = NULL, put_sequence = put_sequence + 1, last_put_at = clock_timestamp()
            WHERE uid = $1 AND holder = $2 RETURNING %s`, t("git_keys"), gitKeyColumns),
				uid, holder.Holder, keyVer, spec.PublicKey,
			))
			if err != nil {
				return err
			}
			outcome = "changed"
		}

		if _, err := tx.Exec(ctx, fmt.Sprintf(`UPDATE %s SET resource_version = $2 WHERE uid = $1`, t("provisionings")), uid, userVer); err != nil {
			return err
		}
		if err := s.makeKeyWorkDue(ctx, tx, uid); err != nil {
			return err
		}
		result = ToGitKey(written)
		return nil
	})
	return outcome, result, err
}

func (s *ProvisioningStore) GetGitKey(ctx context.Context, uid, holder string) (*types.GitKey, error) {
	row, err := scanGitKeyRow(s.db.Pool.QueryRow(ctx,
		fmt.Sprintf(`SELECT %s FROM %s WHERE uid = $1 AND holder = $2`, gitKeyColumns, s.db.Table("git_keys")),
		uid, holder,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	k := ToGitKey(row)
	return &k, nil
}

func (s *ProvisioningStore) DeleteGitKey(ctx context.Context, uid, holder string, expectedPublicKey *string) error {
	t := s.db.Table
	return s.db.Write(ctx, func(tx pgx.Tx, bumpVersion BumpVersionFunc) error {
		var ignored int
		err := tx.QueryRow(ctx, fmt.Sprintf(`SELECT 1 FROM %s WHERE uid = $1 FOR UPDATE`, t("provisionings")), uid).Scan(&ignored)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		row, err := scanGitKeyRow(tx.QueryRow(ctx,
			fmt.Sprintf(`SELECT %s FROM %s WHERE uid = $1 AND holder = $2 FOR UPDATE`, gitKeyColumns, t("git_keys")),
			uid, holder,
		))
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if row.DeletionRequestedAt != nil {
			return nil
		}
		if expectedPublicKey != nil && giteanaming.PublicKeyIdentity(row.PublicKey) != giteanaming.PublicKeyIdentity(*expectedPublicKey) {
			return apierr.New(409, "precondition-failed", "the git key now holds another public key")
		}
		return s.markKeyForRelease(ctx, tx, bumpVersion, uid, "holder", holder, nil)
	})
}

func (s *ProvisioningStore) markKeyForRelease(ctx context.Context, tx pgx.Tx, bumpVersion BumpVersionFunc, uid, column, value string, putBefore *time.Time) error {
	t := s.db.Table
	keyVer, err := bumpVersion(uid)
	if err != nil {
		return err
	}
	userVer, err := bumpVersion(uid)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx,
		fmt.Sprintf(`UPDATE %s SET deletion_requested_at = now(), refusals = 0, retry_after = NULL, resource_version = $3
        WHERE uid = $1 AND %s = $2 AND deletion_requested_at IS NULL AND ($4::timestamptz IS NULL OR last_put_at < $4)`, t("git_keys"), column),
		uid, value, keyVer, putBefore,
	); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, fmt.Sprintf(`UPDATE %s SET resource_version = $2 WHERE uid = $1`, t("provisionings")), uid, userVer); err != nil {
		return err
	}
	return s.makeKeyWorkDue(ctx, tx, uid)
}

func (s *ProvisioningStore) ReleaseGitKeys(ctx context.Context, column, value string, putBefore *time.Time) (types.GitKeyRelease, error) {
	if column != "holder" && column != "gateway_id" {
		return types.GitKeyRelease{}, fmt.Errorf("invalid release column %q", column)
	}
	t := s.db.Table
	var release types.GitKeyRelease
	err := s.db.Write(ctx, func(tx pgx.Tx, bumpVersion BumpVersionFunc) error {
		rows, err := tx.Query(ctx,
			fmt.Sprintf(`SELECT DISTINCT uid FROM %s
          WHERE %s = $1 AND deletion_requested_at IS NULL AND ($2::timestamptz IS NULL OR last_put_at < $2) ORDER BY uid`, t("git_keys"), column),
			value, putBefore,
		)
		if err != nil {
			return err
		}
		var uids []string
		for rows.Next() {
			var uid string
			if err := rows.Scan(&uid); err != nil {
				rows.Close()
				return err
			}
			uids = append(uids, uid)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()

		for _, uid := range uids {
			var ignored int
			if err := tx.QueryRow(ctx, fmt.Sprintf(`SELECT 1 FROM %s WHERE uid = $1 FOR UPDATE`, t("provisionings")), uid).Scan(&ignored); err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			var held int
			err := tx.QueryRow(ctx,
				fmt.Sprintf(`SELECT 1 FROM %s
            WHERE uid = $1 AND %s = $2 AND deletion_requested_at IS NULL AND ($3::timestamptz IS NULL OR last_put_at < $3) FOR UPDATE`, t("git_keys"), column),
				uid, value, putBefore,
			).Scan(&held)
			if errors.Is(err, pgx.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
			if err := s.markKeyForRelease(ctx, tx, bumpVersion, uid, column, value, putBefore); err != nil {
				return err
			}
		}

		var remaining int
		if err := tx.QueryRow(ctx,
			fmt.Sprintf(`SELECT count(*) FROM %s WHERE %s = $1`, t("git_keys"), column),
			value,
		).Scan(&remaining); err != nil {
			return err
		}
		release = types.GitKeyRelease{Remaining: remaining}
		return nil
	})
	return release, err
}

func (s *ProvisioningStore) ListGitKeyHolders(ctx context.Context) (types.GitKeyHoldersResponse, error) {
	var asOf time.Time
	if err := s.db.Pool.QueryRow(ctx, `SELECT now()`).Scan(&asOf); err != nil {
		return types.GitKeyHoldersResponse{}, err
	}
	rows, err := s.db.Pool.Query(ctx,
		fmt.Sprintf(`SELECT holder, min(gateway_id) AS gateway_id FROM %s GROUP BY holder ORDER BY holder`, s.db.Table("git_keys")),
	)
	if err != nil {
		return types.GitKeyHoldersResponse{}, err
	}
	defer rows.Close()
	holders := make([]types.GitKeyHolderSummary, 0)
	for rows.Next() {
		var h types.GitKeyHolderSummary
		if err := rows.Scan(&h.Holder, &h.GatewayID); err != nil {
			return types.GitKeyHoldersResponse{}, err
		}
		holders = append(holders, h)
	}
	if err := rows.Err(); err != nil {
		return types.GitKeyHoldersResponse{}, err
	}
	return types.GitKeyHoldersResponse{
		Holders: holders,
		AsOf:    types.FormatISO(asOf),
	}, nil
}
