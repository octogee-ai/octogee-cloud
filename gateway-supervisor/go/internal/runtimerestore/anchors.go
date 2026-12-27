package runtimerestore

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
)

const (
	agentStoreBasename = "openclaw-agent.sqlite"
	stateStoreBasename = "openclaw.sqlite"
)

var (
	storeIDShapeRe   = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	storeIDV4ShapeRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	schemaShapeRe    = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)
	agentIDShapeRe   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,127}$`)
	safeAgentIDRe    = regexp.MustCompile(`^[a-z0-9-]{1,64}$`)

	AuxiliaryFamilies      = []string{"workboard", "logbook", "team-reports"}
	auxiliaryStoreRelPaths = map[string]string{
		"workboard":    "plugins/workboard/workboard.sqlite",
		"logbook":      "logbook/logbook.sqlite",
		"team-reports": "plugins/team-reports/team-reports.sqlite",
	}
)

type LocalStateStoreKind string

const (
	StateStoreAbsent LocalStateStoreKind = "absent"
	StateStoreAnchor LocalStateStoreKind = "anchor"
	StateStoreSQLite LocalStateStoreKind = "sqlite"
)

type PostgresAnchor struct {
	StoreID string `json:"storeId"`
	Schema  string `json:"schema"`
}

type AnchorOps interface {
	ReadPostgresAgentAnchor(ctx context.Context, file string) (*PostgresAnchor, error)
	WriteAnchorTempFile(ctx context.Context, staged string, anchor PostgresAnchor) error
	QueryPostgresStore(ctx context.Context, anchor PostgresAnchor, sql string) ([]map[string]any, error)
	SQLiteHasJournalTable(ctx context.Context, dbPath string) (bool, error)
}

const nodeAnchorHelperScript = `
import { existsSync } from 'node:fs';
import { DatabaseSync } from 'node:sqlite';

const op = process.argv[1];
if (op === 'readAnchor') {
  const file = process.argv[2];
  if (!existsSync(file)) {
    process.stdout.write(JSON.stringify({ anchor: null }));
    process.exit(0);
  }
  const db = new DatabaseSync(file, { readOnly: true });
  try {
    const present = db.prepare("SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'openclaw_engine_anchor'").get();
    if (!present) {
      process.stdout.write(JSON.stringify({ anchor: null }));
      process.exit(0);
    }
    const rows = db.prepare("SELECT store_id, engine, schema FROM openclaw_engine_anchor").all();
    const row = rows[0];
    if (rows.length !== 1 || row?.engine !== 'postgres' || typeof row.store_id !== 'string' ||
        !/^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/u.test(row.store_id) ||
        typeof row.schema !== 'string' || !/^[a-z_][a-z0-9_]{0,62}$/u.test(row.schema)) {
      throw new Error('Invalid PostgreSQL agent anchor: ' + file);
    }
    process.stdout.write(JSON.stringify({ anchor: { storeId: row.store_id, schema: row.schema } }));
  } finally {
    db.close();
  }
} else if (op === 'writeAnchor') {
  const [, staged, storeId, schema] = process.argv.slice(1);
  const db = new DatabaseSync(staged);
  try {
    db.exec("CREATE TABLE openclaw_engine_anchor (store_id TEXT NOT NULL, engine TEXT NOT NULL CHECK (engine = 'postgres'), schema TEXT NOT NULL)");
    db.prepare("INSERT INTO openclaw_engine_anchor (store_id, engine, schema) VALUES (?, 'postgres', ?)").run(storeId, schema);
  } finally {
    db.close();
  }
  process.stdout.write('{}');
} else if (op === 'schedulerOwners') {
  const db = new DatabaseSync(process.argv[2], { readOnly: true });
  try {
    const cols = new Set(db.prepare('PRAGMA table_info(cron_jobs)').all().map((c) => c.name));
    const sql = cols.has('owner_agent_id') && cols.has('declaration_key')
      ? 'SELECT DISTINCT agent_id, owner_agent_id, declaration_key FROM cron_jobs'
      : 'SELECT DISTINCT agent_id FROM cron_jobs';
    process.stdout.write(JSON.stringify(db.prepare(sql).all()));
  } finally { db.close(); }
} else if (op === 'sqliteJournal') {
  const dbPath = process.argv[2];
  const db = new DatabaseSync(dbPath, { readOnly: true });
  try {
    const ok = db.prepare("PRAGMA table_info(agent_deletion_journal)").all().some((c) => c.name === 'agent_id');
    process.stdout.write(JSON.stringify({ ok }));
  } finally {
    db.close();
  }
} else {
  throw new Error('unsupported anchor op: ' + op);
}
`

type NodeAnchorOps struct {
	LookupEnv func(string) string
}

type pgQueryError struct {
	code    string
	message string
	err     error
}

func (e *pgQueryError) Error() string {
	return e.message
}

func (e *pgQueryError) Unwrap() error {
	return e.err
}

func (n NodeAnchorOps) runNode(ctx context.Context, args ...string) ([]byte, error) {
	nodeBin := "/usr/local/bin/node"
	if _, err := os.Stat(nodeBin); err != nil {
		nodeBin = "node"
	}
	allArgs := append([]string{"--input-type=module", "-e", nodeAnchorHelperScript}, args...)
	cmd := exec.CommandContext(ctx, nodeBin, allArgs...)
	lookup := n.LookupEnv
	if lookup == nil {
		lookup = os.Getenv
	}
	overrides := map[string]string{
		"PATH":                     lookup("PATH"),
		"OPENCLAW_AGENT_STORE_DSN": lookup("OPENCLAW_AGENT_STORE_DSN"),
		"OPENCLAW_DIR":             lookup("OPENCLAW_DIR"),
		"OPENCLAW_STATE_DIR":       lookup("OPENCLAW_STATE_DIR"),
	}
	var envList []string
	for _, entry := range os.Environ() {
		k, _, ok := strings.Cut(entry, "=")
		if ok && overrides[k] == "" {
			envList = append(envList, entry)
		}
	}
	for k, v := range overrides {
		if v != "" {
			envList = append(envList, k+"="+v)
		}
	}
	cmd.Env = envList
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = err.Error()
		}
		return nil, errors.New(detail)
	}
	return stdout.Bytes(), nil
}

func (n NodeAnchorOps) ReadPostgresAgentAnchor(ctx context.Context, file string) (*PostgresAnchor, error) {
	if _, err := os.Stat(file); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if anchor, handled, err := readSQLiteAnchorNative(file); handled {
		return anchor, err
	}
	raw, err := n.runNode(ctx, "readAnchor", file)
	if err != nil {
		return nil, err
	}
	var res struct {
		Anchor *PostgresAnchor `json:"anchor"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, err
	}
	return res.Anchor, nil
}

func (n NodeAnchorOps) WriteAnchorTempFile(ctx context.Context, staged string, anchor PostgresAnchor) error {
	_, err := n.runNode(ctx, "writeAnchor", staged, anchor.StoreID, anchor.Schema)
	return err
}

func (n NodeAnchorOps) SQLiteHasJournalTable(ctx context.Context, dbPath string) (bool, error) {
	raw, err := n.runNode(ctx, "sqliteJournal", dbPath)
	if err != nil {
		return false, err
	}
	var res struct {
		OK bool `json:"ok"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return false, err
	}
	return res.OK, nil
}

func (n NodeAnchorOps) QueryPostgresStore(ctx context.Context, anchor PostgresAnchor, sql string) ([]map[string]any, error) {
	return n.QueryWithValues(ctx, anchor, sql)
}

var transcriptHistoryTables = []string{
	"conversations",
	"session_nodes",
	"session_entry_snapshots",
	"session_participants",
	"session_members",
	"session_windows",
	"session_conversations",
	"transcript_events",
	"transcript_event_identities",
	"transcript_rewrite_watermarks",
	"session_transcript_archives",
	"session_transcript_cold_archives",
	"session_transcript_cold_archive_chunks",
	"memory_session_tombstones",
}

func checkTranscriptStore(ctx context.Context, tx pgx.Tx, anchor fleetbroker.AgentAnchor, role string) (string, error) {
	schema := pgx.Identifier{anchor.Schema}.Sanitize()
	accessCheck := "n.nspowner = current_user::regrole"
	if role == "source" {
		accessCheck = "has_schema_privilege(current_user, n.nspname, 'USAGE')"
	}
	query := fmt.Sprintf(`
		SELECT 1 FROM pg_namespace n, %s.openclaw_schema_meta e, %s.schema_meta a
		WHERE n.nspname = $1 AND %s AND e.store = 'agent'
			AND e.store_id = $2 AND a.meta_key = 'primary' AND a.role = 'agent' AND a.agent_id = $3`,
		schema, schema, accessCheck)
	var one int
	if err := tx.QueryRow(ctx, query, anchor.Schema, anchor.StoreID, anchor.AgentID).Scan(&one); err != nil {
		return "", errors.New("Transcript store identity or database owner changed")
	}
	return schema, nil
}

func transcriptHistoryColumns(ctx context.Context, tx pgx.Tx, sourceSchema, targetSchema string) (map[string][]string, error) {
	rows, err := tx.Query(ctx, `
		SELECT s.table_name AS name, s.column_name AS field,
			COALESCE(t.udt_name = s.udt_name AND t.is_generated = 'NEVER', false) AS compatible
		FROM information_schema.columns s LEFT JOIN information_schema.columns t
			ON t.table_schema = $2 AND t.table_name = s.table_name AND t.column_name = s.column_name
		WHERE s.table_schema = $1 AND s.table_name = ANY($3) AND s.is_generated = 'NEVER'
		ORDER BY s.table_name, s.ordinal_position`, sourceSchema, targetSchema, transcriptHistoryTables)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	columns := make(map[string][]string)
	for rows.Next() {
		var name, field string
		var compatible bool
		if err := rows.Scan(&name, &field, &compatible); err != nil {
			return nil, err
		}
		if !compatible {
			return nil, fmt.Errorf("Incompatible OpenClaw history column in %s", name)
		}
		if name == "session_nodes" && field == "snapshot_revision" {
			continue
		}
		columns[name] = append(columns[name], pgx.Identifier{field}.Sanitize())
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return columns, nil
}

func transferAgentTranscriptsTx(ctx context.Context, tx pgx.Tx, source, target fleetbroker.AgentAnchor) error {
	if source.AgentID != target.AgentID || source.Schema == target.Schema || source.StoreID == target.StoreID {
		return errors.New("Transcript transfer requires distinct stores for the same agent")
	}
	from, err := checkTranscriptStore(ctx, tx, source, "source")
	if err != nil {
		return err
	}
	to, err := checkTranscriptStore(ctx, tx, target, "target")
	if err != nil {
		return err
	}
	columns, err := transcriptHistoryColumns(ctx, tx, source.Schema, target.Schema)
	if err != nil {
		return err
	}
	invalidQuery := fmt.Sprintf(`
		SELECT 1 FROM %s.session_nodes WHERE session_key LIKE 'agent:%%' AND split_part(session_key, ':', 2) <> $1
		UNION ALL SELECT 1 FROM %s.session_windows WHERE session_key LIKE 'agent:%%' AND split_part(session_key, ':', 2) <> $1
		UNION ALL SELECT 1 FROM %s.session_transcript_archives WHERE session_key LIKE 'agent:%%' AND split_part(session_key, ':', 2) <> $1
		UNION ALL SELECT 1 FROM %s.memory_session_tombstones WHERE agent_id <> $1
		UNION ALL SELECT 1 FROM %s.session_transcript_cold_archives WHERE storage = 'file'
		LIMIT 1`, from, from, from, from, from)
	var bad int
	if err := tx.QueryRow(ctx, invalidQuery, source.AgentID).Scan(&bad); err == nil {
		return errors.New("Transcript checkpoint contains foreign sessions or external cold files")
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	for _, table := range transcriptHistoryTables {
		fields := columns[table]
		if len(fields) == 0 {
			if table == "session_transcript_cold_archive_chunks" {
				continue
			}
			return fmt.Errorf("Missing OpenClaw history table %s", table)
		}
		names := strings.Join(fields, ", ")
		original := fmt.Sprintf("SELECT %s FROM %s.%s", names, from, table)
		restored := fmt.Sprintf("SELECT %s FROM %s.%s", names, to, table)
		if _, err := tx.Exec(ctx, fmt.Sprintf("INSERT INTO %s.%s (%s) %s ON CONFLICT DO NOTHING", to, table, names, original)); err != nil {
			return err
		}
		var missing int
		if err := tx.QueryRow(ctx, fmt.Sprintf("SELECT 1 FROM (%s EXCEPT %s) AS missing LIMIT 1", original, restored)).Scan(&missing); err == nil {
			return fmt.Errorf("Transcript verification failed for %s", table)
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
	}
	return nil
}

func (n NodeAnchorOps) TransferTranscripts(ctx context.Context, from, to fleetbroker.AgentAnchor) error {
	if !IsAgentAnchorValid(from) || !IsAgentAnchorValid(to) || from.AgentID != to.AgentID || from.Schema == to.Schema || from.StoreID == to.StoreID {
		return errors.New("invalid transcript transfer scope")
	}
	pool, err := GetAgentStorePool(ctx, n.LookupEnv)
	if err != nil {
		return err
	}
	return pool.WriteAgentStore(ctx, PostgresAnchor{StoreID: to.StoreID, Schema: to.Schema}, func(tx pgx.Tx, _ string) error {
		return transferAgentTranscriptsTx(ctx, tx, from, to)
	})
}

func (n NodeAnchorOps) QueryWithValues(ctx context.Context, anchor PostgresAnchor, sql string, values ...string) ([]map[string]any, error) {
	pool, err := GetAgentStorePool(ctx, n.LookupEnv)
	if err != nil {
		return nil, err
	}
	args := make([]any, len(values))
	for i, v := range values {
		args[i] = v
	}
	return queryPostgresRows(ctx, pool, anchor.Schema, sql, args...)
}

func (n NodeAnchorOps) FetchSessionTranscriptArchives(ctx context.Context, anchor PostgresAnchor, names []string) (map[string][]byte, error) {
	if len(names) == 0 {
		return map[string][]byte{}, nil
	}
	pool, err := GetAgentStorePool(ctx, n.LookupEnv)
	if err != nil {
		return nil, err
	}
	formatted, err := FormatSchemaQuery(anchor.Schema, "SELECT archive_name, archive_blob FROM $schema.session_transcript_archives WHERE archive_name = ANY($1)")
	if err != nil {
		return nil, err
	}
	out := make(map[string][]byte, len(names))
	for start := 0; start < len(names); start += archiveBatchChunkSize {
		end := min(start+archiveBatchChunkSize, len(names))
		chunk := names[start:end]
		if err := pool.withConn(ctx, func(conn *pgx.Conn) error {
			rows, err := conn.Query(ctx, formatted, chunk)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var name string
				var blob []byte
				if err := rows.Scan(&name, &blob); err != nil {
					return err
				}
				cp := make([]byte, len(blob))
				copy(cp, blob)
				out[name] = cp
			}
			return rows.Err()
		}); err != nil {
			return nil, wrapPGError(err)
		}
	}
	return out, nil
}

func newUUIDv4() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func PublishAnchor(ctx context.Context, ops AnchorOps, file string, anchor PostgresAnchor, staged string) (bool, error) {
	if staged == "" {
		staged = fmt.Sprintf("%s.anchor-%s.tmp", file, newUUIDv4())
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return false, err
	}
	defer func() { _ = os.Remove(staged) }()
	if err := ops.WriteAnchorTempFile(ctx, staged, anchor); err != nil {
		return false, err
	}
	if err := os.Chmod(staged, 0o600); err != nil {
		return false, err
	}
	if err := os.Link(staged, file); err != nil {
		if errors.Is(err, os.ErrExist) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func AssertUserStorePath(stateDir, file string) error {
	root := filepath.Clean(stateDir)
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	absFile, err := filepath.Abs(file)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(absRoot, absFile)
	if err != nil || rel == "" || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) || filepath.Clean(file) != absFile {
		return fmt.Errorf("User store path is not canonical and contained by its state root: %s", file)
	}
	current := absRoot
	parts := append([]string{""}, strings.Split(rel, string(filepath.Separator))...)
	for _, part := range parts {
		if part != "" {
			current = filepath.Join(current, part)
		}
		info, err := os.Lstat(current)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("User store path contains a symlink: %s", current)
		}
		if info.Mode().IsRegular() {
			if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Nlink != 1 {
				return fmt.Errorf("User store path contains a hard link: %s", current)
			}
		}
	}
	return nil
}

func OpenClawStateRoot(lookup func(string) string) string {
	if lookup == nil {
		lookup = os.Getenv
	}
	if stateDir := strings.TrimSpace(lookup("OPENCLAW_STATE_DIR")); stateDir != "" {
		return stateDir
	}
	if openclawDir := strings.TrimSpace(lookup("OPENCLAW_DIR")); openclawDir != "" {
		return openclawDir
	}
	home := lookup("HOME")
	if home == "" {
		home = "/home/node"
	}
	return filepath.Join(home, ".openclaw")
}

func ClusterIsolatedGateway(lookup func(string) string) bool {
	if lookup == nil {
		lookup = os.Getenv
	}
	return isIsolatedClass(lookup("GATEWAY_CLASS")) && lookup("GATEWAY_RUNTIME_KIND") == "cluster"
}

func isIsolatedClass(v string) bool {
	trimmed := strings.TrimSpace(v)
	return trimmed == "isolated" || trimmed == "builder"
}

func LocalStateStorePath(stateRoot string) string {
	return filepath.Join(stateRoot, "state", stateStoreBasename)
}

func AgentStorePath(stateDir, agentID string) string {
	return filepath.Join(stateDir, "agents", agentID, "agent", agentStoreBasename)
}

func AuxiliaryStorePath(stateDir, family string) (string, error) {
	rel, ok := auxiliaryStoreRelPaths[family]
	if !ok {
		return "", errors.New("invalid auxiliary family")
	}
	return filepath.Join(stateDir, rel), nil
}

func InspectLocalStateStoreKind(ctx context.Context, ops AnchorOps, file string) (LocalStateStoreKind, error) {
	if _, err := os.Stat(file); errors.Is(err, os.ErrNotExist) {
		return StateStoreAbsent, nil
	} else if err != nil {
		return StateStoreAbsent, err
	}
	anchor, err := ops.ReadPostgresAgentAnchor(ctx, file)
	if err != nil {
		return StateStoreAbsent, err
	}
	if anchor != nil {
		return StateStoreAnchor, nil
	}
	return StateStoreSQLite, nil
}

func IsPostgresAnchorValid(anchor PostgresAnchor) bool {
	return storeIDShapeRe.MatchString(anchor.StoreID) && schemaShapeRe.MatchString(anchor.Schema)
}

func IsAgentAnchorValid(anchor fleetbroker.AgentAnchor) bool {
	return agentIDShapeRe.MatchString(anchor.AgentID) &&
		storeIDShapeRe.MatchString(anchor.StoreID) &&
		schemaShapeRe.MatchString(anchor.Schema)
}

func isUndefinedTableError(err error) bool {
	var pgErr *pgQueryError
	if errors.As(err, &pgErr) && pgErr.code == "42P01" {
		return true
	}
	var connErr *pgconn.PgError
	if errors.As(err, &connErr) && connErr.Code == "42P01" {
		return true
	}
	return false
}

func VerifyAgentAnchorInPostgres(ctx context.Context, ops AnchorOps, anchor fleetbroker.AgentAnchor) error {
	target := PostgresAnchor{StoreID: anchor.StoreID, Schema: anchor.Schema}
	missingErr := fmt.Errorf("PostgreSQL schema %s for %s is missing; refusing to land an anchor that would open an empty store", anchor.Schema, anchor.AgentID)
	rows, err := ops.QueryPostgresStore(ctx, target, "SELECT store_id FROM $schema.openclaw_schema_meta WHERE store = 'agent'")
	if err != nil {
		if isUndefinedTableError(err) {
			return missingErr
		}
		return err
	}
	if len(rows) == 0 {
		return missingErr
	}
	if rows[0]["store_id"] != anchor.StoreID {
		return fmt.Errorf("PostgreSQL schema %s holds store %v, not %s recorded for %s", anchor.Schema, rows[0]["store_id"], anchor.StoreID, anchor.AgentID)
	}
	primaryRows, err := ops.QueryPostgresStore(ctx, target, "SELECT agent_id FROM $schema.schema_meta WHERE meta_key = 'primary'")
	if err != nil {
		if isUndefinedTableError(err) {
			return missingErr
		}
		return err
	}
	if len(primaryRows) == 0 || primaryRows[0]["agent_id"] != anchor.AgentID {
		var found any
		if len(primaryRows) > 0 {
			found = primaryRows[0]["agent_id"]
		}
		return fmt.Errorf("PostgreSQL schema %s belongs to %v, not %s", anchor.Schema, found, anchor.AgentID)
	}
	return nil
}

func VerifyGatewayStateAnchorInPostgres(ctx context.Context, ops AnchorOps, anchor fleetbroker.GatewayStateAnchor) error {
	target := PostgresAnchor{StoreID: anchor.StoreID, Schema: anchor.Schema}
	rows, err := ops.QueryPostgresStore(ctx, target, "SELECT store_id FROM $schema.openclaw_schema_meta WHERE store = 'state'")
	if err != nil {
		if !isUndefinedTableError(err) {
			return err
		}
		rows = nil
	}
	if len(rows) == 0 {
		return fmt.Errorf("PostgreSQL state schema %s is missing; refusing to land an anchor that would open an empty store", anchor.Schema)
	}
	if rows[0]["store_id"] != anchor.StoreID {
		return fmt.Errorf("PostgreSQL schema %s holds state store %v, not %s", anchor.Schema, rows[0]["store_id"], anchor.StoreID)
	}
	return nil
}

func VerifyAuxiliaryAnchorInPostgres(ctx context.Context, ops AnchorOps, anchor fleetbroker.AuxiliaryAnchor) error {
	if err := validateAuxiliaryAnchors([]fleetbroker.AuxiliaryAnchor{anchor}); err != nil {
		return err
	}
	target := PostgresAnchor{StoreID: anchor.StoreID, Schema: anchor.Schema}
	rows, err := ops.QueryPostgresStore(ctx, target, fmt.Sprintf("SELECT store_id FROM $schema.openclaw_schema_meta WHERE store = '%s'", anchor.Family))
	if err != nil {
		if !isUndefinedTableError(err) {
			return err
		}
		rows = nil
	}
	if len(rows) == 0 {
		return fmt.Errorf("PostgreSQL %s schema %s is missing", anchor.Family, anchor.Schema)
	}
	if rows[0]["store_id"] != anchor.StoreID {
		return fmt.Errorf("PostgreSQL %s schema %s holds a different store", anchor.Family, anchor.Schema)
	}
	return nil
}

func validateAuxiliaryAnchors(anchors []fleetbroker.AuxiliaryAnchor) error {
	seen := map[string]bool{}
	for _, a := range anchors {
		if _, validFamily := auxiliaryStoreRelPaths[a.Family]; !validFamily || seen[a.Family] ||
			!storeIDShapeRe.MatchString(a.StoreID) || !schemaShapeRe.MatchString(a.Schema) {
			return errors.New("invalid auxiliary anchor identity")
		}
		seen[a.Family] = true
	}
	return nil
}

func LandGatewayStateAnchor(
	ctx context.Context,
	ops AnchorOps,
	stateDir string,
	anchor fleetbroker.GatewayStateAnchor,
	verify func(context.Context, fleetbroker.GatewayStateAnchor) error,
) (string, error) {
	if !storeIDShapeRe.MatchString(anchor.StoreID) || !schemaShapeRe.MatchString(anchor.Schema) {
		return "", fmt.Errorf("gateway state anchor identity is invalid: %+v", anchor)
	}
	file := LocalStateStorePath(stateDir)
	if _, err := os.Stat(file); err == nil {
		return "preserved", nil
	}
	if verify == nil {
		verify = func(c context.Context, a fleetbroker.GatewayStateAnchor) error {
			return VerifyGatewayStateAnchorInPostgres(c, ops, a)
		}
	}
	if err := verify(ctx, anchor); err != nil {
		return "", err
	}
	published, err := PublishAnchor(ctx, ops, file, PostgresAnchor{StoreID: anchor.StoreID, Schema: anchor.Schema}, "")
	if err != nil {
		return "", err
	}
	if published {
		return "landed", nil
	}
	return "preserved", nil
}

func assertLocalAuxiliaryIdentity(ctx context.Context, ops AnchorOps, stateDir string, anchor fleetbroker.AuxiliaryAnchor, required bool) error {
	file, err := AuxiliaryStorePath(stateDir, anchor.Family)
	if err != nil {
		return err
	}
	if err := AssertUserStorePath(stateDir, file); err != nil {
		return err
	}
	if _, err := os.Lstat(file); err != nil {
		if !required && errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	local, err := ops.ReadPostgresAgentAnchor(ctx, file)
	if err != nil {
		return err
	}
	if local == nil || local.StoreID != anchor.StoreID || local.Schema != anchor.Schema {
		return fmt.Errorf("Local %s has a different identity from its recorded PostgreSQL store", anchor.Family)
	}
	return nil
}

func LandAuxiliaryAnchors(
	ctx context.Context,
	ops AnchorOps,
	stateDir string,
	anchors []fleetbroker.AuxiliaryAnchor,
	verify func(context.Context, fleetbroker.AuxiliaryAnchor) error,
) error {
	if err := validateAuxiliaryAnchors(anchors); err != nil {
		return err
	}
	if verify == nil {
		verify = func(c context.Context, a fleetbroker.AuxiliaryAnchor) error {
			return VerifyAuxiliaryAnchorInPostgres(c, ops, a)
		}
	}
	for _, anchor := range anchors {
		if err := assertLocalAuxiliaryIdentity(ctx, ops, stateDir, anchor, false); err != nil {
			return err
		}
		if err := verify(ctx, anchor); err != nil {
			return err
		}
	}
	for _, anchor := range anchors {
		if err := assertLocalAuxiliaryIdentity(ctx, ops, stateDir, anchor, false); err != nil {
			return err
		}
		file, err := AuxiliaryStorePath(stateDir, anchor.Family)
		if err != nil {
			return err
		}
		if _, err := PublishAnchor(ctx, ops, file, PostgresAnchor{StoreID: anchor.StoreID, Schema: anchor.Schema}, ""); err != nil {
			return err
		}
		if err := assertLocalAuxiliaryIdentity(ctx, ops, stateDir, anchor, true); err != nil {
			return err
		}
	}
	return nil
}

func LandAgentAnchors(
	ctx context.Context,
	ops AnchorOps,
	stateDir string,
	anchors []fleetbroker.AgentAnchor,
	verify func(context.Context, fleetbroker.AgentAnchor) error,
) ([]string, []string, error) {
	for _, anchor := range anchors {
		if !IsAgentAnchorValid(anchor) {
			return nil, nil, fmt.Errorf("agent anchor identity is invalid: %+v", anchor)
		}
	}
	var missing []fleetbroker.AgentAnchor
	var preserved []string
	for _, anchor := range anchors {
		if _, err := os.Stat(AgentStorePath(stateDir, anchor.AgentID)); err == nil {
			preserved = append(preserved, anchor.AgentID)
		} else {
			missing = append(missing, anchor)
		}
	}
	if verify != nil {
		for _, anchor := range missing {
			if err := verify(ctx, anchor); err != nil {
				return nil, nil, err
			}
		}
	}
	var landed []string
	for _, anchor := range missing {
		published, err := PublishAnchor(ctx, ops, AgentStorePath(stateDir, anchor.AgentID), PostgresAnchor{StoreID: anchor.StoreID, Schema: anchor.Schema}, "")
		if err != nil {
			return nil, nil, err
		}
		if published {
			landed = append(landed, anchor.AgentID)
		} else {
			preserved = append(preserved, anchor.AgentID)
		}
	}
	return landed, preserved, nil
}

func ReadLocalAgentAnchors(ctx context.Context, ops AnchorOps, stateDir string, agentIDs []string) ([]fleetbroker.AgentAnchor, error) {
	seen := map[string]bool{}
	sorted := make([]string, 0, len(agentIDs))
	for _, id := range agentIDs {
		if !seen[id] {
			seen[id] = true
			sorted = append(sorted, id)
		}
	}
	sort.Strings(sorted)
	var anchors []fleetbroker.AgentAnchor
	for _, id := range sorted {
		if !agentIDShapeRe.MatchString(id) {
			continue
		}
		anchor, err := ops.ReadPostgresAgentAnchor(ctx, AgentStorePath(stateDir, id))
		if err != nil {
			return nil, err
		}
		if anchor != nil {
			anchors = append(anchors, fleetbroker.AgentAnchor{
				AgentID: id,
				StoreID: anchor.StoreID,
				Schema:  anchor.Schema,
			})
		}
	}
	return anchors, nil
}

func ReadLocalGatewayStateAnchor(ctx context.Context, ops AnchorOps, stateDir string) (*fleetbroker.GatewayStateAnchor, error) {
	anchor, err := ops.ReadPostgresAgentAnchor(ctx, LocalStateStorePath(stateDir))
	if err != nil {
		return nil, err
	}
	if anchor == nil {
		return nil, nil
	}
	return &fleetbroker.GatewayStateAnchor{StoreID: anchor.StoreID, Schema: anchor.Schema}, nil
}

func ReadLocalAuxiliaryAnchors(ctx context.Context, ops AnchorOps, stateDir string) ([]fleetbroker.AuxiliaryAnchor, error) {
	var anchors []fleetbroker.AuxiliaryAnchor
	for _, family := range AuxiliaryFamilies {
		file, err := AuxiliaryStorePath(stateDir, family)
		if err != nil {
			return nil, err
		}
		if err := AssertUserStorePath(stateDir, file); err != nil {
			return nil, err
		}
		anchor, err := ops.ReadPostgresAgentAnchor(ctx, file)
		if err != nil {
			return nil, err
		}
		if anchor != nil {
			anchors = append(anchors, fleetbroker.AuxiliaryAnchor{
				Family:  family,
				StoreID: anchor.StoreID,
				Schema:  anchor.Schema,
			})
		}
	}
	return anchors, nil
}

func AgentIDsFromConfig(config map[string]any) []string {
	if config == nil {
		return nil
	}
	agents, _ := config["agents"].(map[string]any)
	if agents == nil {
		return nil
	}
	if entries, ok := agents["entries"].(map[string]any); ok && entries != nil {
		ids := make([]string, 0, len(entries))
		for id, entry := range entries {
			if id != "" && entry != nil {
				ids = append(ids, id)
			}
		}
		sort.Strings(ids)
		return ids
	}
	list, ok := agents["list"].([]any)
	if !ok {
		return nil
	}
	ids := make([]string, 0, len(list))
	for _, item := range list {
		rec, ok := item.(map[string]any)
		if !ok || rec == nil {
			continue
		}
		if id, ok := rec["id"].(string); ok && id != "" {
			ids = append(ids, id)
		}
	}
	return ids
}

// QuerySchedulerOwnersInPostgres reads scheduler ownership rows from $schema.cron_jobs,
// selecting owner_agent_id and declaration_key only when both columns exist so legacy
// schemas without those columns still succeed for tenant-owned rows and fail closed on NULLs.
func QuerySchedulerOwnersInPostgres(ctx context.Context, ops AnchorOps, anchor PostgresAnchor) ([]map[string]any, error) {
	if !schemaShapeRe.MatchString(anchor.Schema) {
		return nil, fmt.Errorf("invalid PostgreSQL schema identifier: %q", anchor.Schema)
	}
	colQuery := fmt.Sprintf(
		"SELECT column_name FROM information_schema.columns WHERE table_schema = '%s' AND table_name = 'cron_jobs' AND column_name IN ('owner_agent_id', 'declaration_key')",
		anchor.Schema,
	)
	cols, err := ops.QueryPostgresStore(ctx, anchor, colQuery)
	if err != nil {
		return nil, err
	}
	var hasOwner, hasKey bool
	for _, col := range cols {
		switch col["column_name"] {
		case "owner_agent_id":
			hasOwner = true
		case "declaration_key":
			hasKey = true
		}
	}
	query := "SELECT DISTINCT agent_id FROM $schema.cron_jobs"
	if hasOwner && hasKey {
		query = "SELECT DISTINCT agent_id, owner_agent_id, declaration_key FROM $schema.cron_jobs"
	}
	return ops.QueryPostgresStore(ctx, anchor, query)
}

func (n NodeAnchorOps) SchedulerOwners(ctx context.Context, file string) ([]map[string]any, error) {
	if anchor, err := n.ReadPostgresAgentAnchor(ctx, file); err == nil && anchor != nil {
		return QuerySchedulerOwnersInPostgres(ctx, n, *anchor)
	}
	raw, err := n.runNode(ctx, "schedulerOwners", file)
	if err != nil {
		return nil, err
	}
	var rows []map[string]any
	err = json.Unmarshal(raw, &rows)
	return rows, err
}
