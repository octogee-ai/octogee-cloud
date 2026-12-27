package runtimerestore

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

const (
	agentStorePoolMaxConns    = 4
	agentStorePoolIdleTimeout = 60 * time.Second
	agentStoreConnectTimeout  = 10 * time.Second
	archiveBatchChunkSize     = 32
)

type pooledPGConn struct {
	conn   *pgx.Conn
	idleAt time.Time
}

type AgentStorePool struct {
	cfg         *pgx.ConnConfig
	idleTimeout time.Duration
	slots       chan struct{}
	mu          sync.Mutex
	idle        []pooledPGConn
	closed      bool
	now         func() time.Time
	connect     func(context.Context, *pgx.ConnConfig) (*pgx.Conn, error)
}

var (
	agentStorePoolsMu sync.Mutex
	agentStorePools   = map[string]*AgentStorePool{}
)

func ResolveAgentStoreDSN(lookup func(string) string) (string, error) {
	if lookup == nil {
		lookup = os.Getenv
	}
	if dsn := strings.TrimSpace(lookup("OPENCLAW_AGENT_STORE_DSN")); dsn != "" {
		return dsn, nil
	}
	rawCells := strings.TrimSpace(lookup("AGENT_STORE_CELL_DSNS"))
	if rawCells == "" {
		rawCells = strings.TrimSpace(lookup("AGENT_STORE_CELL_CLIENT_DSNS"))
	}
	if rawCells != "" {
		var cells map[string]string
		if err := json.Unmarshal([]byte(rawCells), &cells); err == nil {
			if dsn := strings.TrimSpace(cells["default"]); dsn != "" {
				return dsn, nil
			}
		}
	}
	return "", errors.New("OPENCLAW_AGENT_STORE_DSN is required for the PostgreSQL agent store")
}

func NormalizePostgresDSN(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("empty PostgreSQL DSN")
	}
	if u, err := url.Parse(trimmed); err == nil && (u.Scheme == "postgres" || u.Scheme == "postgresql") {
		q, err := url.ParseQuery(u.RawQuery)
		if err != nil || len(q["sslmode"]) > 1 || len(q["uselibpqcompat"]) > 1 {
			return "", errors.New("invalid PostgreSQL DSN query parameters")
		}
		if q.Has("uselibpqcompat") {
			if q.Get("uselibpqcompat") != "true" {
				return "", errors.New("unsupported uselibpqcompat parameter in PostgreSQL DSN")
			}
			q.Del("uselibpqcompat")
		}
		if q.Get("sslmode") == "no-verify" {
			if q.Has("ssl") {
				return "", errors.New("conflicting ssl and sslmode parameters in PostgreSQL DSN")
			}
			q.Set("sslmode", "require")
		}
		u.RawQuery = q.Encode()
		trimmed = u.String()
	}
	if _, err := pgx.ParseConfig(trimmed); err != nil {
		return "", err
	}
	return trimmed, nil
}

func newAgentStorePool(normalizedDSN string) (*AgentStorePool, error) {
	cfg, err := pgx.ParseConfig(normalizedDSN)
	if err != nil {
		return nil, err
	}
	cfg.ConnectTimeout = agentStoreConnectTimeout
	return &AgentStorePool{
		cfg:         cfg,
		idleTimeout: agentStorePoolIdleTimeout,
		slots:       make(chan struct{}, agentStorePoolMaxConns),
		now:         time.Now,
		connect:     pgx.ConnectConfig,
	}, nil
}

func GetAgentStorePool(_ context.Context, lookup func(string) string) (*AgentStorePool, error) {
	rawDSN, err := ResolveAgentStoreDSN(lookup)
	if err != nil {
		return nil, err
	}
	return getPoolForDSN(rawDSN)
}

func getPoolForDSN(rawDSN string) (*AgentStorePool, error) {
	normalized, err := NormalizePostgresDSN(rawDSN)
	if err != nil {
		return nil, err
	}
	agentStorePoolsMu.Lock()
	if existing, ok := agentStorePools[normalized]; ok {
		agentStorePoolsMu.Unlock()
		return existing, nil
	}
	agentStorePoolsMu.Unlock()

	pool, err := newAgentStorePool(normalized)
	if err != nil {
		return nil, err
	}

	agentStorePoolsMu.Lock()
	if existing, ok := agentStorePools[normalized]; ok {
		agentStorePoolsMu.Unlock()
		pool.Close()
		return existing, nil
	}
	agentStorePools[normalized] = pool
	agentStorePoolsMu.Unlock()
	return pool, nil
}

func CloseAgentStorePools() {
	agentStorePoolsMu.Lock()
	active := make([]*AgentStorePool, 0, len(agentStorePools))
	for k, p := range agentStorePools {
		active = append(active, p)
		delete(agentStorePools, k)
	}
	agentStorePoolsMu.Unlock()
	for _, p := range active {
		p.Close()
	}
}

func (p *AgentStorePool) acquire(ctx context.Context) (*pgx.Conn, bool, error) {
	select {
	case p.slots <- struct{}{}:
	case <-ctx.Done():
		return nil, false, ctx.Err()
	}

	var stale []*pgx.Conn
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		<-p.slots
		return nil, false, errors.New("agent store pool closed")
	}
	now := p.now()
	for len(p.idle) > 0 {
		last := p.idle[len(p.idle)-1]
		p.idle = p.idle[:len(p.idle)-1]
		if last.conn.IsClosed() || now.Sub(last.idleAt) > p.idleTimeout {
			stale = append(stale, last.conn)
			continue
		}
		p.mu.Unlock()
		closeConns(stale)
		return last.conn, true, nil
	}
	p.mu.Unlock()
	closeConns(stale)

	conn, err := p.connect(ctx, p.cfg.Copy())
	if err != nil {
		<-p.slots
		return nil, false, err
	}

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		_ = conn.Close(context.Background())
		<-p.slots
		return nil, false, errors.New("agent store pool closed")
	}
	p.mu.Unlock()
	return conn, false, nil
}

func (p *AgentStorePool) release(conn *pgx.Conn, healthy bool) {
	if !healthy || conn.IsClosed() {
		_ = conn.Close(context.Background())
		<-p.slots
		return
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		_ = conn.Close(context.Background())
		<-p.slots
		return
	}
	p.idle = append(p.idle, pooledPGConn{conn: conn, idleAt: p.now()})
	p.mu.Unlock()
	<-p.slots
}

func (p *AgentStorePool) withConn(ctx context.Context, fn func(*pgx.Conn) error) error {
	for attempt := 0; attempt < 2; attempt++ {
		conn, reused, err := p.acquire(ctx)
		if err != nil {
			return err
		}
		err = fn(conn)
		if err == nil {
			p.release(conn, true)
			return nil
		}
		var pgErr *pgconn.PgError
		isPGAppErr := errors.As(err, &pgErr)
		if isPGAppErr {
			p.release(conn, !conn.IsClosed())
			return err
		}
		p.release(conn, false)
		if reused && attempt == 0 && ctx.Err() == nil {
			continue
		}
		return err
	}
	return nil
}

func (p *AgentStorePool) Close() {
	p.mu.Lock()
	p.closed = true
	idle := p.idle
	p.idle = nil
	p.mu.Unlock()
	for _, entry := range idle {
		_ = entry.conn.Close(context.Background())
	}
}

func closeConns(conns []*pgx.Conn) {
	for _, c := range conns {
		_ = c.Close(context.Background())
	}
}

func FormatSchemaQuery(schema, query string) (string, error) {
	if !schemaShapeRe.MatchString(schema) {
		return "", fmt.Errorf("invalid PostgreSQL schema identifier: %q", schema)
	}
	quoted := pgx.Identifier{schema}.Sanitize()
	return strings.ReplaceAll(query, "$schema", quoted), nil
}

func wrapPGError(err error) error {
	if err == nil {
		return nil
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return &pgQueryError{code: pgErr.Code, message: pgErr.Message, err: pgErr}
	}
	return err
}

func normalizePGValue(oid uint32, v any) any {
	if v == nil {
		return nil
	}
	switch val := v.(type) {
	case [16]byte:
		if oid == pgtype.UUIDOID {
			return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", val[0:4], val[4:6], val[6:8], val[8:10], val[10:16])
		}
		return val
	case int16:
		return float64(val)
	case int32:
		return float64(val)
	case int64:
		return float64(val)
	case float32:
		return float64(val)
	case pgtype.Numeric:
		if f, err := val.Float64Value(); err == nil && f.Valid {
			return f.Float64
		}
		return val
	default:
		return v
	}
}

func queryPostgresRows(ctx context.Context, pool *AgentStorePool, schema, query string, args ...any) ([]map[string]any, error) {
	formatted, err := FormatSchemaQuery(schema, query)
	if err != nil {
		return nil, err
	}
	var result []map[string]any
	err = pool.withConn(ctx, func(conn *pgx.Conn) error {
		rows, err := conn.Query(ctx, formatted, args...)
		if err != nil {
			return err
		}
		defer rows.Close()

		fields := rows.FieldDescriptions()
		collected := []map[string]any{}
		for rows.Next() {
			vals, err := rows.Values()
			if err != nil {
				return err
			}
			rec := make(map[string]any, len(fields))
			for i, fd := range fields {
				rec[string(fd.Name)] = normalizePGValue(fd.DataTypeOID, vals[i])
			}
			collected = append(collected, rec)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		result = collected
		return nil
	})
	if err != nil {
		return nil, wrapPGError(err)
	}
	return result, nil
}

func (p *AgentStorePool) WriteAgentStore(ctx context.Context, anchor PostgresAnchor, write func(pgx.Tx, string) error) error {
	if !IsPostgresAnchorValid(anchor) {
		return fmt.Errorf("invalid PostgreSQL anchor: %+v", anchor)
	}
	quoted := pgx.Identifier{anchor.Schema}.Sanitize()
	sum := sha256.Sum256([]byte(anchor.StoreID))
	lockKey := int64(binary.BigEndian.Uint64(sum[:8]))
	err := p.withConn(ctx, func(conn *pgx.Conn) error {
		tx, err := conn.Begin(ctx)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1::bigint)", lockKey); err != nil {
			_ = tx.Rollback(ctx)
			return err
		}
		if err := write(tx, quoted); err != nil {
			_ = tx.Rollback(ctx)
			return err
		}
		return tx.Commit(ctx)
	})
	return wrapPGError(err)
}
