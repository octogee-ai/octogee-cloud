package worker

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	mathrand "math/rand/v2"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/hosts"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/logger"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/metrics"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/store"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/types"
)

const (
	DefaultLeaseDuration     = 60 * time.Second
	DefaultHeartbeatInterval = 20 * time.Second
	MaxTransientAttempts     = 12
	DefaultResyncAfter       = 6 * time.Hour
	backoffBase              = 5 * time.Second
	backoffCap               = 10 * time.Minute
	KeyRefusalBackoff        = 60 * time.Second
	KeyRefusalMaxBackoff     = 6 * time.Hour
)

func BackoffDuration(failedAttempts int, randomFn func() float64) time.Duration {
	if randomFn == nil {
		randomFn = mathrand.Float64
	}
	exponent := failedAttempts - 1
	if exponent < 0 {
		exponent = 0
	}
	if exponent > 20 {
		exponent = 20
	}
	baseMs := float64(backoffBase.Milliseconds()) * math.Pow(2, float64(exponent))
	if baseMs > float64(backoffCap.Milliseconds()) {
		baseMs = float64(backoffCap.Milliseconds())
	}
	ms := math.Round(baseMs * (0.8 + 0.4*randomFn()))
	return time.Duration(ms) * time.Millisecond
}

type Claim struct {
	UID        string
	LeaseToken string
	Takeover   bool
	KeysOnly   bool
	ClaimedAt  time.Time
}

type AttemptOutcome struct {
	Succeeded bool
	ErrorKind hosts.HostErrorKind
	Reason    string
	Message   string
}

type FinishAttemptRecord struct {
	Generation int
	StartedAt  time.Time
	FinishedAt time.Time
	Reason     string
	Steps      []types.ProvisioningStepRecord
}

type FinishInput struct {
	Generation int
	Conditions []types.ProvisioningCondition
	Attempt    FinishAttemptRecord
	Outcome    AttemptOutcome
}

type FinishResult struct {
	State    string
	Attempts int
}

type QueueOptions struct {
	Holder      string
	Log         *logger.Logger
	LeaseDur    time.Duration
	ResyncAfter time.Duration
	Random      func() float64
}

type WorkQueue struct {
	db          *store.Database
	holder      string
	log         *logger.Logger
	leaseDur    time.Duration
	resyncAfter time.Duration
	random      func() float64
}

func NewWorkQueue(db *store.Database, opts QueueOptions) *WorkQueue {
	leaseDur := opts.LeaseDur
	if leaseDur <= 0 {
		leaseDur = DefaultLeaseDuration
	}
	resyncAfter := opts.ResyncAfter
	if resyncAfter <= 0 {
		resyncAfter = DefaultResyncAfter
	}
	randomFn := opts.Random
	if randomFn == nil {
		randomFn = mathrand.Float64
	}
	return &WorkQueue{
		db:          db,
		holder:      opts.Holder,
		log:         opts.Log,
		leaseDur:    leaseDur,
		resyncAfter: resyncAfter,
		random:      randomFn,
	}
}

func (q *WorkQueue) LeaseDuration() time.Duration {
	return q.leaseDur
}

func newLeaseToken() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

type claimRow struct {
	uid        string
	state      string
	attempts   int
	keysOnly   bool
	generation int
}

func (q *WorkQueue) Claim(ctx context.Context, limit int) ([]Claim, error) {
	if limit <= 0 {
		return nil, nil
	}
	t := q.db.Table
	claimedAt := time.Now()
	var claims []Claim
	err := q.db.Write(ctx, func(tx pgx.Tx, bumpVersion store.BumpVersionFunc) error {
		rows, err := tx.Query(ctx,
			fmt.Sprintf(`SELECT w.uid, w.state, w.attempts, w.keys_only, p.generation FROM %s w JOIN %s p ON p.uid = w.uid
          WHERE (w.due_at <= now() AND w.state IN ('queued', 'retrying', 'idle'))
             OR (w.state = 'running' AND w.lease_expires_at < now())
          ORDER BY w.due_at LIMIT $1 FOR UPDATE OF w SKIP LOCKED`, t("provisioning_work"), t("provisionings")),
			limit,
		)
		if err != nil {
			return err
		}
		var picked []claimRow
		for rows.Next() {
			var r claimRow
			if err := rows.Scan(&r.uid, &r.state, &r.attempts, &r.keysOnly, &r.generation); err != nil {
				rows.Close()
				return err
			}
			picked = append(picked, r)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()

		for _, r := range picked {
			takeover := r.state == "running"
			ver, err := bumpVersion(r.uid)
			if err != nil {
				return err
			}
			if takeover && !r.keysOnly && r.attempts+1 >= MaxTransientAttempts {
				if err := q.parkUnfinished(ctx, tx, r, ver); err != nil {
					return err
				}
				continue
			}
			inc := 0
			if takeover && !r.keysOnly {
				inc = 1
			}
			token, err := q.lease(ctx, tx, r.uid, inc, ver)
			if err != nil {
				return err
			}
			claims = append(claims, Claim{
				UID:        r.uid,
				LeaseToken: token,
				Takeover:   takeover,
				KeysOnly:   r.keysOnly,
				ClaimedAt:  claimedAt,
			})
		}

		if len(claims) < limit {
			parkedClaims, err := q.claimParkedKeys(ctx, tx, bumpVersion, limit-len(claims), claimedAt)
			if err != nil {
				return err
			}
			claims = append(claims, parkedClaims...)
		}
		return nil
	})
	return claims, err
}

func (q *WorkQueue) claimParkedKeys(ctx context.Context, tx pgx.Tx, bumpVersion store.BumpVersionFunc, limit int, claimedAt time.Time) ([]Claim, error) {
	t := q.db.Table
	rows, err := tx.Query(ctx,
		fmt.Sprintf(`SELECT w.uid FROM %s w JOIN %s p ON p.uid = w.uid
        WHERE w.state = 'parked' AND (
          EXISTS (SELECT 1 FROM %s k WHERE k.uid = w.uid AND (k.retry_after IS NULL OR k.retry_after <= now())
            AND (k.deletion_requested_at IS NOT NULL OR k.put_sequence > k.observed_put_sequence))
          OR (w.due_at <= now() AND p.outputs->'git'->>'owner' IS NOT NULL
            AND EXISTS (SELECT 1 FROM %s k WHERE k.uid = w.uid AND k.deletion_requested_at IS NULL)))
        ORDER BY w.uid LIMIT $1 FOR UPDATE OF w SKIP LOCKED`,
			t("provisioning_work"), t("provisionings"), t("git_keys"), t("git_keys")),
		limit,
	)
	if err != nil {
		return nil, err
	}
	var uids []string
	for rows.Next() {
		var uid string
		if err := rows.Scan(&uid); err != nil {
			rows.Close()
			return nil, err
		}
		uids = append(uids, uid)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	var claims []Claim
	for _, uid := range uids {
		if _, err := tx.Exec(ctx, fmt.Sprintf(`UPDATE %s SET keys_only = true WHERE uid = $1`, t("provisioning_work")), uid); err != nil {
			return nil, err
		}
		ver, err := bumpVersion(uid)
		if err != nil {
			return nil, err
		}
		token, err := q.lease(ctx, tx, uid, 0, ver)
		if err != nil {
			return nil, err
		}
		claims = append(claims, Claim{
			UID:        uid,
			LeaseToken: token,
			Takeover:   false,
			KeysOnly:   true,
			ClaimedAt:  claimedAt,
		})
	}
	return claims, nil
}

func (q *WorkQueue) lease(ctx context.Context, tx pgx.Tx, uid string, attemptInc int, version int64) (string, error) {
	t := q.db.Table
	token, err := newLeaseToken()
	if err != nil {
		return "", err
	}
	if _, err := tx.Exec(ctx,
		fmt.Sprintf(`UPDATE %s
          SET state = 'running', lease_holder = $2, lease_token = $3, lease_expires_at = now() + make_interval(secs => $4),
              attempts = attempts + $5, dirty = CASE WHEN keys_only THEN dirty ELSE false END,
              last_attempt_at = CASE WHEN keys_only THEN last_attempt_at ELSE now() END
        WHERE uid = $1`, t("provisioning_work")),
		uid, q.holder, token, q.leaseDur.Seconds(), attemptInc,
	); err != nil {
		return "", err
	}
	if _, err := tx.Exec(ctx, fmt.Sprintf(`UPDATE %s SET resource_version = $2 WHERE uid = $1`, t("provisionings")), uid, version); err != nil {
		return "", err
	}
	return token, nil
}

func (q *WorkQueue) parkUnfinished(ctx context.Context, tx pgx.Tx, row claimRow, version int64) error {
	t := q.db.Table
	attempts := row.attempts + 1
	if _, err := tx.Exec(ctx,
		fmt.Sprintf(`UPDATE %s
          SET state = 'parked', attempts = $2, dirty = false, lease_holder = NULL, lease_token = NULL, lease_expires_at = NULL,
              last_error_reason = NULL, last_error_message = 'attempts repeatedly ended without finishing'
        WHERE uid = $1`, t("provisioning_work")),
		row.uid, attempts,
	); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, fmt.Sprintf(`UPDATE %s SET resource_version = $2 WHERE uid = $1`, t("provisionings")), row.uid, version); err != nil {
		return err
	}
	now := time.Now().UTC()
	if err := q.recordAttempt(ctx, tx, row.uid, FinishAttemptRecord{
		Generation: row.generation,
		StartedAt:  now,
		FinishedAt: now,
		Steps:      []types.ProvisioningStepRecord{},
	}, "parked"); err != nil {
		return err
	}
	if q.log != nil {
		q.log.Error("provisioning work parked at claim after repeated unfinished attempts", map[string]any{
			"uid":      row.uid,
			"attempts": attempts,
		})
	}
	return nil
}

func (q *WorkQueue) Heartbeat(ctx context.Context, uid, leaseToken string) (bool, error) {
	tag, err := q.db.Pool.Exec(ctx,
		fmt.Sprintf(`UPDATE %s SET lease_expires_at = now() + make_interval(secs => $3)
        WHERE uid = $1 AND lease_token = $2 AND state = 'running'`, q.db.Table("provisioning_work")),
		uid, leaseToken, q.leaseDur.Seconds(),
	)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

func (q *WorkQueue) Fenced(ctx context.Context, uid, leaseToken string, work func(tx pgx.Tx, bumpVersion func() (int64, error)) error) error {
	t := q.db.Table
	return q.db.Write(ctx, func(tx pgx.Tx, bumpVersion store.BumpVersionFunc) error {
		var ignored int
		err := tx.QueryRow(ctx, fmt.Sprintf(`SELECT 1 FROM %s WHERE uid = $1 FOR UPDATE`, t("provisionings")), uid).Scan(&ignored)
		if errors.Is(err, pgx.ErrNoRows) {
			return &store.LeaseLostError{UID: uid}
		}
		if err != nil {
			return err
		}
		err = tx.QueryRow(ctx,
			fmt.Sprintf(`SELECT 1 FROM %s WHERE uid = $1 AND lease_token = $2 AND state = 'running' FOR UPDATE`, t("provisioning_work")),
			uid, leaseToken,
		).Scan(&ignored)
		if errors.Is(err, pgx.ErrNoRows) {
			return &store.LeaseLostError{UID: uid}
		}
		if err != nil {
			return err
		}
		return work(tx, func() (int64, error) {
			return bumpVersion(uid)
		})
	})
}

func (q *WorkQueue) nextKeyRetry(ctx context.Context, tx pgx.Tx, uid string) (*time.Duration, error) {
	var delayMs *float64
	if err := tx.QueryRow(ctx,
		fmt.Sprintf(`SELECT (EXTRACT(EPOCH FROM min(retry_after) - now()) * 1000)::float AS delay_ms
         FROM %s WHERE uid = $1 AND deletion_requested_at IS NULL AND retry_after IS NOT NULL`, q.db.Table("git_keys")),
		uid,
	).Scan(&delayMs); err != nil {
		return nil, err
	}
	if delayMs == nil {
		return nil, nil
	}
	ms := math.Max(0, *delayMs)
	d := time.Duration(ms) * time.Millisecond
	return &d, nil
}

func (q *WorkQueue) FinishParkedKeys(ctx context.Context, uid, leaseToken string) (FinishResult, error) {
	t := q.db.Table
	var res FinishResult
	err := q.Fenced(ctx, uid, leaseToken, func(tx pgx.Tx, bumpVersion func() (int64, error)) error {
		nextRetry, err := q.nextKeyRetry(ctx, tx, uid)
		if err != nil {
			return err
		}
		observeAfter := q.resyncAfter
		if nextRetry != nil && *nextRetry < observeAfter {
			observeAfter = *nextRetry
		}
		if observeAfter < KeyRefusalBackoff {
			observeAfter = KeyRefusalBackoff
		}
		if err := tx.QueryRow(ctx,
			fmt.Sprintf(`UPDATE %s
            SET state = CASE WHEN dirty THEN 'queued' ELSE 'parked' END, attempts = CASE WHEN dirty THEN 0 ELSE attempts END,
                due_at = CASE WHEN dirty THEN now() ELSE now() + make_interval(secs => $2) END,
                dirty = false, keys_only = false, lease_holder = NULL, lease_token = NULL, lease_expires_at = NULL
          WHERE uid = $1 RETURNING state, attempts`, t("provisioning_work")),
			uid, observeAfter.Seconds(),
		).Scan(&res.State, &res.Attempts); err != nil {
			return err
		}
		ver, err := bumpVersion()
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, fmt.Sprintf(`UPDATE %s SET resource_version = $2 WHERE uid = $1`, t("provisionings")), uid, ver)
		return err
	})
	return res, err
}

func (q *WorkQueue) Finish(ctx context.Context, uid, leaseToken string, input FinishInput) (FinishResult, error) {
	t := q.db.Table
	var res FinishResult
	err := q.Fenced(ctx, uid, leaseToken, func(tx pgx.Tx, bumpVersion func() (int64, error)) error {
		var attempts int
		var dirty bool
		if err := tx.QueryRow(ctx, fmt.Sprintf(`SELECT attempts, dirty FROM %s WHERE uid = $1`, t("provisioning_work")), uid).
			Scan(&attempts, &dirty); err != nil {
			return err
		}
		var (
			nextState    string
			nextAttempts int
			delay        time.Duration
			errReason    *string
			errMessage   *string
		)
		if input.Outcome.Succeeded {
			if dirty {
				nextState = "queued"
				delay = 0
			} else {
				nextState = "idle"
				delay = q.resyncAfter
				nextRetry, err := q.nextKeyRetry(ctx, tx, uid)
				if err != nil {
					return err
				}
				if nextRetry != nil && *nextRetry < delay {
					delay = *nextRetry
				}
			}
			nextAttempts = 0
		} else {
			failed := attempts + 1
			r := input.Outcome.Reason
			m := input.Outcome.Message
			errReason = &r
			errMessage = &m
			if dirty {
				nextState = "queued"
				nextAttempts = 0
				delay = 0
			} else if input.Outcome.ErrorKind == hosts.HostErrorTerminal || failed >= MaxTransientAttempts {
				nextState = "parked"
				nextAttempts = failed
				delay = 0
			} else {
				nextState = "retrying"
				nextAttempts = failed
				delay = BackoffDuration(failed, q.random)
			}
		}

		if _, err := tx.Exec(ctx,
			fmt.Sprintf(`UPDATE %s
            SET state = $2, attempts = $3, due_at = now() + make_interval(secs => $4), dirty = false,
                lease_holder = NULL, lease_token = NULL, lease_expires_at = NULL,
                last_error_reason = $5, last_error_message = $6,
                last_success_at = CASE WHEN $7 THEN now() ELSE last_success_at END
          WHERE uid = $1`, t("provisioning_work")),
			uid, nextState, nextAttempts, delay.Seconds(), errReason, errMessage, input.Outcome.Succeeded,
		); err != nil {
			return err
		}
		ver, err := bumpVersion()
		if err != nil {
			return err
		}
		condsJSON, err := json.Marshal(input.Conditions)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			fmt.Sprintf(`UPDATE %s SET resource_version = $2, observed_generation = $3, conditions = $4 WHERE uid = $1`, t("provisionings")),
			uid, ver, input.Generation, string(condsJSON),
		); err != nil {
			return err
		}
		attemptResult := "failed"
		if input.Outcome.Succeeded {
			attemptResult = "succeeded"
		} else if nextState == "parked" {
			attemptResult = "parked"
		}
		if err := q.recordAttempt(ctx, tx, uid, input.Attempt, attemptResult); err != nil {
			return err
		}
		res = FinishResult{State: nextState, Attempts: nextAttempts}
		return nil
	})
	return res, err
}

func (q *WorkQueue) RecordLeaseLost(ctx context.Context, uid string, attempt FinishAttemptRecord) error {
	return q.db.Write(ctx, func(tx pgx.Tx, _ store.BumpVersionFunc) error {
		var exists int
		err := tx.QueryRow(ctx, fmt.Sprintf(`SELECT 1 FROM %s WHERE uid = $1`, q.db.Table("provisionings")), uid).Scan(&exists)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		return q.recordAttempt(ctx, tx, uid, attempt, "lease-lost")
	})
}

func (q *WorkQueue) recordAttempt(ctx context.Context, tx pgx.Tx, uid string, attempt FinishAttemptRecord, result string) error {
	t := q.db.Table
	steps := attempt.Steps
	if steps == nil {
		steps = []types.ProvisioningStepRecord{}
	}
	stepsJSON, err := json.Marshal(steps)
	if err != nil {
		return err
	}
	var reason *string
	if attempt.Reason != "" {
		r := attempt.Reason
		reason = &r
	}
	if _, err := tx.Exec(ctx,
		fmt.Sprintf(`INSERT INTO %s (uid, generation, started_at, finished_at, result, reason, steps) VALUES ($1, $2, $3, $4, $5, $6, $7)`, t("attempts")),
		uid, attempt.Generation, attempt.StartedAt.UTC(), attempt.FinishedAt.UTC(), result, reason, string(stepsJSON),
	); err != nil {
		return err
	}
	_, err = tx.Exec(ctx,
		fmt.Sprintf(`DELETE FROM %s WHERE uid = $1 AND id NOT IN (SELECT id FROM %s WHERE uid = $1 ORDER BY id DESC LIMIT 50)`, t("attempts"), t("attempts")),
		uid,
	)
	return err
}

func (q *WorkQueue) Snapshot(ctx context.Context) (metrics.WorkSnapshot, error) {
	t := q.db.Table
	states := map[string]int64{
		"queued":   0,
		"running":  0,
		"retrying": 0,
		"parked":   0,
		"idle":     0,
	}
	rows, err := q.db.Pool.Query(ctx, fmt.Sprintf(`SELECT state, count(*) AS count FROM %s GROUP BY state`, t("provisioning_work")))
	if err != nil {
		return metrics.WorkSnapshot{}, err
	}
	for rows.Next() {
		var st string
		var cnt int64
		if err := rows.Scan(&st, &cnt); err != nil {
			rows.Close()
			return metrics.WorkSnapshot{}, err
		}
		states[st] = cnt
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return metrics.WorkSnapshot{}, err
	}
	rows.Close()

	var (
		oldestDue *float64
		lag       *float64
		expired   int64
	)
	if err := q.db.Pool.QueryRow(ctx,
		fmt.Sprintf(`SELECT
         (SELECT EXTRACT(EPOCH FROM now() - min(due_at))::float FROM %s WHERE state IN ('queued', 'retrying') AND due_at <= now()) AS oldest_due,
         (SELECT EXTRACT(EPOCH FROM now() - min(w.last_attempt_at))::float FROM %s w JOIN %s p ON p.uid = w.uid
            WHERE p.observed_generation < p.generation) AS lag,
         (SELECT count(*) FROM %s WHERE state = 'running' AND lease_expires_at < now()) AS expired`,
			t("provisioning_work"), t("provisioning_work"), t("provisionings"), t("provisioning_work")),
	).Scan(&oldestDue, &lag, &expired); err != nil {
		return metrics.WorkSnapshot{}, err
	}

	var oldestVal, lagVal float64
	if oldestDue != nil {
		oldestVal = *oldestDue
	}
	if lag != nil {
		lagVal = *lag
	}
	return metrics.WorkSnapshot{
		States:               states,
		GitKeys:              q.gitKeyCounts(ctx),
		OldestDueSeconds:     oldestVal,
		GenerationLagSeconds: lagVal,
		ExpiredLeases:        expired,
	}, nil
}

func (q *WorkQueue) gitKeyCounts(ctx context.Context) []metrics.GitKeyRowCount {
	rows, err := q.db.Pool.Query(ctx,
		fmt.Sprintf(`SELECT c->>'status' AS status, c->>'reason' AS reason, count(*) AS count
           FROM %s k CROSS JOIN LATERAL jsonb_array_elements(k.conditions) c
          WHERE k.deletion_requested_at IS NULL AND c->>'type' = 'Registered'
          GROUP BY 1, 2 ORDER BY 1, 2`, q.db.Table("git_keys")),
	)
	if err != nil {
		if q.log != nil {
			q.log.Error("counting git key rows failed; provisioning_git_keys exports nothing until a count succeeds", map[string]any{"error": err.Error()})
		}
		return nil
	}
	defer rows.Close()
	var out []metrics.GitKeyRowCount
	for rows.Next() {
		var row metrics.GitKeyRowCount
		if err := rows.Scan(&row.Status, &row.Reason, &row.Count); err != nil {
			if q.log != nil {
				q.log.Error("counting git key rows failed; provisioning_git_keys exports nothing until a count succeeds", map[string]any{"error": err.Error()})
			}
			return nil
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		if q.log != nil {
			q.log.Error("counting git key rows failed; provisioning_git_keys exports nothing until a count succeeds", map[string]any{"error": err.Error()})
		}
		return nil
	}
	return out
}
