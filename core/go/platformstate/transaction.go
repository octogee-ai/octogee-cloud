package platformstate

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	DefaultTransactionMaxAttempts = 5
	DefaultRetryBaseDelay         = 25 * time.Millisecond
	DefaultRetryMaxDelay          = 1 * time.Second
	DefaultRetryBudget            = 10 * time.Second
)

type RetryPolicy struct {
	BaseDelay time.Duration
	MaxDelay  time.Duration
	Budget    time.Duration
}

func DefaultRetryPolicy() RetryPolicy {
	return RetryPolicy{
		BaseDelay: DefaultRetryBaseDelay,
		MaxDelay:  DefaultRetryMaxDelay,
		Budget:    DefaultRetryBudget,
	}
}

type TransactionOptions struct {
	// Only for transactions that explicitly lock the entire read set
	// and need a fresh snapshot after a lock wait.
	readCommitted          bool
	Label                  string
	ReadOnly               bool
	MaxAttempts            int
	LockTimeout            string
	StatementTimeout       string
	IdleInTxSessionTimeout string
}

func poolHasDefaultTimeouts(pool *pgxpool.Pool) bool {
	if pool == nil {
		return false
	}
	cfg := pool.Config()
	if cfg == nil || cfg.ConnConfig == nil {
		return false
	}
	params := cfg.ConnConfig.RuntimeParams
	return params["lock_timeout"] == lockTimeoutMs &&
		params["statement_timeout"] == statementTimeoutMs &&
		params["idle_in_transaction_session_timeout"] == idleInTxSessionTimeoutMs
}

func transactionTimeoutSQL(pool *pgxpool.Pool, opts TransactionOptions) string {
	hasOverride := opts.LockTimeout != "" || opts.StatementTimeout != "" || opts.IdleInTxSessionTimeout != ""
	if !hasOverride && poolHasDefaultTimeouts(pool) {
		return ""
	}
	lockTimeout := opts.LockTimeout
	if lockTimeout == "" {
		lockTimeout = "5s"
	}
	stmtTimeout := opts.StatementTimeout
	if stmtTimeout == "" {
		stmtTimeout = "60s"
	}
	idleTimeout := opts.IdleInTxSessionTimeout
	if idleTimeout == "" {
		idleTimeout = "30s"
	}
	return fmt.Sprintf(
		"SET LOCAL lock_timeout = '%s'; SET LOCAL statement_timeout = '%s'; SET LOCAL idle_in_transaction_session_timeout = '%s'",
		lockTimeout, stmtTimeout, idleTimeout,
	)
}

type Session interface {
	SchemaIdent() string
	Transactional() bool
	ReadOnly() bool
	Query(ctx context.Context, operation, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, operation, sql string, args ...any) pgx.Row
	Exec(ctx context.Context, operation string, record RecordKey, sql string, args ...any) (pgconn.CommandTag, error)
	ExecRaw(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	QueryRaw(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	Atomically(ctx context.Context, operation string, fn func(Session) error) error
}

type DirectSession struct {
	pool        *pgxpool.Pool
	schemaIdent string
	retry       RetryPolicy
}

func NewDirectSession(pool *pgxpool.Pool, schema string, retry RetryPolicy) *DirectSession {
	if schema == "" {
		schema = DefaultSchema
	}
	if retry.BaseDelay <= 0 {
		retry = DefaultRetryPolicy()
	}
	return &DirectSession{
		pool:        pool,
		schemaIdent: pgx.Identifier{schema}.Sanitize(),
		retry:       retry,
	}
}

func Qualify(sqlText, schemaIdent string) string {
	return strings.ReplaceAll(sqlText, "$schema", schemaIdent)
}

func (s *DirectSession) SchemaIdent() string { return s.schemaIdent }
func (s *DirectSession) Transactional() bool { return false }
func (s *DirectSession) ReadOnly() bool      { return false }

func (s *DirectSession) Query(ctx context.Context, _ string, sqlText string, args ...any) (pgx.Rows, error) {
	return s.pool.Query(ctx, Qualify(sqlText, s.schemaIdent), args...)
}

func (s *DirectSession) QueryRow(ctx context.Context, _ string, sqlText string, args ...any) pgx.Row {
	return s.pool.QueryRow(ctx, Qualify(sqlText, s.schemaIdent), args...)
}

func (s *DirectSession) Exec(ctx context.Context, _ string, record RecordKey, sqlText string, args ...any) (pgconn.CommandTag, error) {
	tag, err := s.pool.Exec(ctx, Qualify(sqlText, s.schemaIdent), args...)
	if err != nil {
		return tag, TranslateWriteError(err, record)
	}
	return tag, nil
}

func (s *DirectSession) ExecRaw(ctx context.Context, sqlText string, args ...any) (pgconn.CommandTag, error) {
	return s.pool.Exec(ctx, Qualify(sqlText, s.schemaIdent), args...)
}

func (s *DirectSession) QueryRaw(ctx context.Context, sqlText string, args ...any) (pgx.Rows, error) {
	return s.pool.Query(ctx, Qualify(sqlText, s.schemaIdent), args...)
}

func (s *DirectSession) Atomically(ctx context.Context, operation string, fn func(Session) error) error {
	return WithTransaction(ctx, s.pool, s.schemaIdent, s.retry, TransactionOptions{Label: operation}, fn)
}

type TxSession struct {
	tx          pgx.Tx
	schemaIdent string
	label       string
	readOnly    bool
	attempt     int
	wrote       bool
	firstErr    error
}

func (s *TxSession) SchemaIdent() string { return s.schemaIdent }
func (s *TxSession) Transactional() bool { return true }
func (s *TxSession) ReadOnly() bool      { return s.readOnly }
func (s *TxSession) Label() string       { return s.label }
func (s *TxSession) Attempt() int        { return s.attempt }

func (s *TxSession) Query(ctx context.Context, operation, sqlText string, args ...any) (pgx.Rows, error) {
	if s.wrote {
		return nil, &UnsupportedOperationError{Backend: "postgresql", Operation: operation, Reason: "read-after-write"}
	}
	return s.QueryRaw(ctx, sqlText, args...)
}

// pgx reports server errors lazily on Scan, iteration or Close. Keep the
// original SQLSTATE even if a later statement only sees an aborted transaction.
func (s *TxSession) remember(err error) error {
	if err != nil && s.firstErr == nil && !errors.Is(err, pgx.ErrNoRows) {
		s.firstErr = err
	}
	return err
}

type txRow struct {
	pgx.Row
	session *TxSession
}

func (r txRow) Scan(dest ...any) error {
	return r.session.remember(r.Row.Scan(dest...))
}

type txRows struct {
	pgx.Rows
	session *TxSession
}

func (r txRows) Next() bool {
	if r.Rows.Next() {
		return true
	}
	r.session.remember(r.Rows.Err())
	return false
}

func (r txRows) Close() {
	r.Rows.Close()
	r.session.remember(r.Rows.Err())
}

func (r txRows) Scan(dest ...any) error {
	return r.session.remember(r.Rows.Scan(dest...))
}

func (r txRows) Values() ([]any, error) {
	values, err := r.Rows.Values()
	return values, r.session.remember(err)
}

func (s *TxSession) QueryRow(ctx context.Context, operation, sqlText string, args ...any) pgx.Row {
	if s.wrote {
		return errRow{err: &UnsupportedOperationError{Backend: "postgresql", Operation: operation, Reason: "read-after-write"}}
	}
	return txRow{s.tx.QueryRow(ctx, Qualify(sqlText, s.schemaIdent), args...), s}
}

func (s *TxSession) Exec(ctx context.Context, operation string, record RecordKey, sqlText string, args ...any) (pgconn.CommandTag, error) {
	if s.readOnly {
		return pgconn.CommandTag{}, &UnsupportedOperationError{Backend: "postgresql", Operation: operation, Reason: "write-in-read-only-transaction"}
	}
	s.wrote = true
	tag, err := s.tx.Exec(ctx, Qualify(sqlText, s.schemaIdent), args...)
	if err != nil {
		s.remember(err)
		return tag, TranslateWriteError(err, record)
	}
	return tag, nil
}

func (s *TxSession) ExecRaw(ctx context.Context, sqlText string, args ...any) (pgconn.CommandTag, error) {
	tag, err := s.tx.Exec(ctx, Qualify(sqlText, s.schemaIdent), args...)
	return tag, s.remember(err)
}

func (s *TxSession) QueryRaw(ctx context.Context, sqlText string, args ...any) (pgx.Rows, error) {
	rows, err := s.tx.Query(ctx, Qualify(sqlText, s.schemaIdent), args...)
	if err != nil {
		return rows, s.remember(err)
	}
	return txRows{rows, s}, nil
}

func (s *TxSession) Atomically(_ context.Context, _ string, fn func(Session) error) error {
	return fn(s)
}

type errRow struct {
	err error
}

func (r errRow) Scan(...any) error {
	return r.err
}

func contentionBackoff(policy RetryPolicy, attempt int) time.Duration {
	ceilingMs := float64(policy.BaseDelay.Milliseconds()) * math.Pow(2, float64(attempt-1))
	maxMs := float64(policy.MaxDelay.Milliseconds())
	if ceilingMs > maxMs {
		ceilingMs = maxMs
	}
	c := int64(math.Floor(ceilingMs))
	if c <= 0 {
		return 0
	}
	n, err := rand.Int(rand.Reader, big.NewInt(c+1))
	if err != nil {
		return time.Duration(c) * time.Millisecond
	}
	return time.Duration(n.Int64()) * time.Millisecond
}

func WithTransaction(
	ctx context.Context,
	pool *pgxpool.Pool,
	schemaIdent string,
	policy RetryPolicy,
	opts TransactionOptions,
	body func(Session) error,
) error {
	maxAttempts := opts.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = DefaultTransactionMaxAttempts
	}
	if policy.BaseDelay <= 0 {
		policy = DefaultRetryPolicy()
	}
	if !strings.HasPrefix(schemaIdent, `"`) {
		schemaIdent = pgx.Identifier{schemaIdent}.Sanitize()
	}

	txOpts := pgx.TxOptions{
		IsoLevel: pgx.Serializable,
	}
	if opts.readCommitted {
		txOpts.IsoLevel = pgx.ReadCommitted
	}
	if opts.ReadOnly {
		txOpts.AccessMode = pgx.ReadOnly
		txOpts.DeferrableMode = pgx.Deferrable
	}

	startedAt := time.Now()
	for attempt := 1; ; attempt++ {
		tx, err := pool.BeginTx(ctx, txOpts)
		if err != nil {
			if IsConnectionLoss(err) && attempt < maxAttempts {
				delay := contentionBackoff(policy, attempt)
				if time.Since(startedAt)+delay <= policy.Budget {
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-time.After(delay):
						continue
					}
				}
			}
			if IsConnectionLoss(err) {
				return &ContentionExhaustedError{Backend: "postgresql", TransactionLabel: opts.Label, Attempts: attempt, Cause: err}
			}
			return err
		}

		var commitSent bool
		runErr := func() error {
			defer func() {
				if !commitSent {
					_ = tx.Rollback(ctx)
				}
			}()
			if timeoutSQL := transactionTimeoutSQL(pool, opts); timeoutSQL != "" {
				if _, err := tx.Exec(ctx, timeoutSQL); err != nil {
					return err
				}
			}
			session := &TxSession{
				tx:          tx,
				schemaIdent: schemaIdent,
				label:       opts.Label,
				readOnly:    opts.ReadOnly,
				attempt:     attempt,
			}
			if err := body(session); err != nil {
				if SQLState(err) == "25P02" && session.firstErr != nil {
					return session.firstErr
				}
				return err
			}
			if session.firstErr != nil {
				if IsContention(session.firstErr) || IsConnectionLoss(session.firstErr) {
					return session.firstErr
				}
				return &BackendFailureError{Backend: "postgresql", Operation: opts.Label, Cause: session.firstErr}
			}
			commitSent = true
			return tx.Commit(ctx)
		}()

		if runErr == nil {
			return nil
		}

		retryable := IsContention(runErr) || (!commitSent && IsConnectionLoss(runErr))
		if !retryable {
			return runErr
		}

		delay := contentionBackoff(policy, attempt)
		if attempt >= maxAttempts || time.Since(startedAt)+delay > policy.Budget {
			return &ContentionExhaustedError{
				Backend:          "postgresql",
				TransactionLabel: opts.Label,
				Attempts:         attempt,
				Cause:            runErr,
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
}

func WithReadSnapshot(
	ctx context.Context,
	pool *pgxpool.Pool,
	schemaIdent string,
	fn func(query func(sqlText string, args ...any) (pgx.Rows, error)) error,
) error {
	if !strings.HasPrefix(schemaIdent, `"`) {
		schemaIdent = pgx.Identifier{schemaIdent}.Sanitize()
	}
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{
		IsoLevel:   pgx.RepeatableRead,
		AccessMode: pgx.ReadOnly,
	})
	if err != nil {
		return err
	}
	defer func() {
		_ = tx.Rollback(ctx)
	}()
	query := func(sqlText string, args ...any) (pgx.Rows, error) {
		return tx.Query(ctx, Qualify(sqlText, schemaIdent), args...)
	}
	if err := fn(query); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func formatSchemaQualified(schemaIdent, format string, args ...any) string {
	return Qualify(fmt.Sprintf(format, args...), schemaIdent)
}
