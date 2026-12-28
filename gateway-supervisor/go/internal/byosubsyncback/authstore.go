package byosubsyncback

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
)

const nodeSqliteAuthScript = `
import * as fs from 'node:fs';
import * as path from 'node:path';
import { DatabaseSync } from 'node:sqlite';

const AUTH_DB_FILE = 'openclaw-agent.sqlite';
const PRIMARY_ROW_KEY = 'primary';
const SHARED_MAIN_AGENT_ID = 'main';
const SHARED_STORE_STATE_KEY = 'authProfiles.store';
const SHARED_STATE_STATE_KEY = 'authProfiles.state';
const SHARED_STORE_OWNERSHIP_KEY = 'auth.sharedStore';
const AGENT_DIR_MODE = 0o700;
const DB_FILE_MODE = 0o600;
const DB_SIDECAR_SUFFIXES = ['', '-shm', '-wal'];
const BUSY_TIMEOUT_MS = 30000;
const BUSY_RETRY_ATTEMPTS = 3;
const BUSY_RETRY_BACKOFF_MS = 50;
const SLEEP_BUFFER = new Int32Array(new SharedArrayBuffer(4));

function sleepSync(ms) {
  Atomics.wait(SLEEP_BUFFER, 0, 0, ms);
}

function parseJsonCell(raw) {
  if (typeof raw !== 'string' || raw.length === 0) return null;
  try {
    return JSON.parse(raw);
  } catch {
    return null;
  }
}

function cellText(raw) {
  return typeof raw === 'string' && raw.length > 0 ? raw : null;
}

function openHardenedDatabase(dbPath, readOnly = false) {
  const db = readOnly ? new DatabaseSync(dbPath, { readOnly: true }) : new DatabaseSync(dbPath);
  db.exec('PRAGMA busy_timeout = ' + BUSY_TIMEOUT_MS + ';');
  return db;
}

function resolveAuthDbPath(agentDir) {
  return path.join(agentDir, AUTH_DB_FILE);
}

function ensureAuthDbPermissions(agentDir) {
  fs.mkdirSync(agentDir, { recursive: true, mode: AGENT_DIR_MODE });
  fs.chmodSync(agentDir, AGENT_DIR_MODE);
  const dbPath = resolveAuthDbPath(agentDir);
  for (const suffix of DB_SIDECAR_SUFFIXES) {
    const candidate = dbPath + suffix;
    if (fs.existsSync(candidate)) {
      fs.chmodSync(candidate, DB_FILE_MODE);
    }
  }
}

function sharedStateDbPath(agentDir) {
  const resolved = path.resolve(agentDir);
  const agentIdDir = path.dirname(resolved);
  const agentsDir = path.dirname(agentIdDir);
  if (path.basename(resolved) !== 'agent' || path.basename(agentIdDir) !== SHARED_MAIN_AGENT_ID || path.basename(agentsDir) !== 'agents') {
    return null;
  }
  const dbPath = path.join(path.dirname(agentsDir), 'state', sharedStateFilename);
  if (!fs.existsSync(dbPath)) return null;
  const db = openHardenedDatabase(dbPath, true);
  try {
    const row = db.prepare('SELECT value_json AS v FROM config_machine_state WHERE state_key = ?').get(SHARED_STORE_OWNERSHIP_KEY);
    const ownership = parseJsonCell(row?.v);
    return ownership?.location === 'state-db' ? dbPath : null;
  } finally {
    db.close();
  }
}

function readSharedCell(dbPath, stateKey) {
  let db;
  try {
    db = openHardenedDatabase(dbPath, true);
  } catch {
    return null;
  }
  try {
    const row = db.prepare('SELECT value_json AS v FROM config_machine_state WHERE state_key = ?').get(stateKey);
    return cellText(row?.v);
  } catch {
    return null;
  } finally {
    db.close();
  }
}

function readJsonRow(agentDir, table, column, keyColumn) {
  const dbPath = resolveAuthDbPath(agentDir);
  if (!fs.existsSync(dbPath)) return null;
  let db;
  try {
    db = openHardenedDatabase(dbPath, true);
  } catch {
    return null;
  }
  try {
    const row = db.prepare('SELECT ' + column + ' AS v FROM ' + table + ' WHERE ' + keyColumn + ' = ?').get(PRIMARY_ROW_KEY);
    return cellText(row?.v);
  } catch {
    return null;
  } finally {
    db.close();
  }
}

function withWriteRetry(dbPath, op, label) {
  let lastErr;
  for (let attempt = 0; attempt < BUSY_RETRY_ATTEMPTS; attempt++) {
    const db = openHardenedDatabase(dbPath);
    try {
      db.exec('BEGIN IMMEDIATE');
      try {
        op(db);
        db.exec('COMMIT');
        return;
      } catch (err) {
        try {
          db.exec('ROLLBACK');
        } catch {}
        throw err;
      }
    } catch (err) {
      lastErr = err;
      const code = err?.code;
      if (code !== 'SQLITE_BUSY' && code !== 'ERR_SQLITE_BUSY') throw err;
      sleepSync(BUSY_RETRY_BACKOFF_MS * (attempt + 1));
    } finally {
      db.close();
    }
  }
  throw new Error('auth-profile-sqlite: ' + label + ' held busy after ' + BUSY_RETRY_ATTEMPTS + ' attempts — ' + (lastErr?.message ?? 'unknown'));
}

const sharedStateFilename = 'openclaw.sqlite';
const op = process.argv[1];
const arg = process.argv[2];

if (op === 'sharedUsable') {
  const mainDir = path.join(arg, 'agents', SHARED_MAIN_AGENT_ID, 'agent');
  const usable = sharedStateDbPath(mainDir) !== null || fs.existsSync(resolveAuthDbPath(mainDir));
  process.stdout.write(JSON.stringify({ usable }));
} else if (op === 'readStore' || op === 'readAgentStore') {
  const shared = op === 'readStore' ? sharedStateDbPath(arg) : null;
  const val = shared ? readSharedCell(shared, SHARED_STORE_STATE_KEY) : readJsonRow(arg, 'auth_profile_store', 'store_json', 'store_key');
  process.stdout.write(JSON.stringify({ data: val }));
} else if (op === 'readState' || op === 'readAgentState') {
  const shared = op === 'readState' ? sharedStateDbPath(arg) : null;
  const val = shared ? readSharedCell(shared, SHARED_STATE_STATE_KEY) : readJsonRow(arg, 'auth_profile_state', 'state_json', 'state_key');
  process.stdout.write(JSON.stringify({ data: val }));
} else if (op === 'writeStore' || op === 'writeAgentStore') {
  const chunks = [];
  for await (const chunk of process.stdin) chunks.push(chunk);
  const payload = Buffer.concat(chunks).toString('utf8');
  const shared = op === 'writeStore' ? sharedStateDbPath(arg) : null;
  if (shared) {
    withWriteRetry(shared, (db) => {
      db.prepare('INSERT INTO config_machine_state (state_key, value_json, updated_at_ms) VALUES (?, ?, ?) ON CONFLICT(state_key) DO UPDATE SET value_json = excluded.value_json, updated_at_ms = excluded.updated_at_ms')
        .run(SHARED_STORE_STATE_KEY, payload, Date.now());
    }, 'writeAuthProfileStore shared BEGIN IMMEDIATE');
  } else {
    const dbPath = resolveAuthDbPath(arg);
    if (!fs.existsSync(dbPath)) {
      const err = new Error('auth-profile-sqlite: ' + dbPath + ' does not exist yet — openclaw creates the agent database at gateway startup; retry after it is up');
      err.name = 'AgentDatabaseNotInitializedError';
      throw err;
    }
    ensureAuthDbPermissions(arg);
    withWriteRetry(dbPath, (db) => {
      db.prepare('INSERT INTO auth_profile_store (store_key, store_json, updated_at) VALUES (?, ?, ?) ON CONFLICT(store_key) DO UPDATE SET store_json = excluded.store_json, updated_at = excluded.updated_at')
        .run(PRIMARY_ROW_KEY, payload, Date.now());
    }, 'writeAuthProfileStore BEGIN IMMEDIATE');
    ensureAuthDbPermissions(arg);
  }
  process.stdout.write('{}');
} else if (op === 'deleteStore' || op === 'deleteAgentStore') {
  const shared = op === 'deleteStore' ? sharedStateDbPath(arg) : null;
  if (shared) {
    withWriteRetry(shared, (db) => {
      db.prepare('DELETE FROM config_machine_state WHERE state_key = ?').run(SHARED_STORE_STATE_KEY);
    }, 'deleteAuthProfileStore shared BEGIN IMMEDIATE');
  } else {
    const dbPath = resolveAuthDbPath(arg);
    if (fs.existsSync(dbPath)) {
      withWriteRetry(dbPath, (db) => {
        db.prepare('DELETE FROM auth_profile_store WHERE store_key = ?').run(PRIMARY_ROW_KEY);
      }, 'deleteAuthProfileStore BEGIN IMMEDIATE');
      ensureAuthDbPermissions(arg);
    }
  }
  process.stdout.write('{}');
} else if (op === 'isSharedState') {
  process.stdout.write(JSON.stringify({ shared: sharedStateDbPath(arg) !== null }));
} else {
  throw new Error('unsupported sqlite auth op: ' + op);
}
`

type StoreReader interface {
	SharedAuthStoreUsable(ctx context.Context, openclawDir string) (bool, error)
	ReadAuthProfileStore(ctx context.Context, agentDir string) (*string, error)
	ReadAuthProfileState(ctx context.Context, agentDir string) (*string, error)
}

type ErrAgentDatabaseNotInitialized struct {
	AgentDir string
}

func (e ErrAgentDatabaseNotInitialized) Error() string {
	return fmt.Sprintf(
		"auth-profile-sqlite: %s does not exist yet — openclaw creates the agent database at gateway startup; retry after it is up",
		filepath.Join(e.AgentDir, agentStoreFilename),
	)
}

type NodeStoreReader struct {
	LookupEnv func(string) string
	AnchorOps runtimerestore.AnchorOps
}

type authProfileOwner struct {
	kind      string
	anchor    runtimerestore.PostgresAnchor
	agentOnly bool
}

func (r NodeStoreReader) lookupEnv() func(string) string {
	if r.LookupEnv != nil {
		return r.LookupEnv
	}
	return os.Getenv
}

func (r NodeStoreReader) anchorOps() runtimerestore.AnchorOps {
	if r.AnchorOps != nil {
		return r.AnchorOps
	}
	return runtimerestore.NodeAnchorOps{LookupEnv: r.lookupEnv()}
}

func (r NodeStoreReader) runSQLiteScript(ctx context.Context, op, arg string, stdin []byte) ([]byte, error) {
	nodeBin := "/usr/local/bin/node"
	if _, err := os.Stat(nodeBin); err != nil {
		nodeBin = "node"
	}
	cmd := exec.CommandContext(ctx, nodeBin, "--input-type=module", "-e", nodeSqliteAuthScript, op, arg)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	lookup := r.lookupEnv()
	envMap := map[string]string{
		"PATH":               lookup("PATH"),
		"OPENCLAW_DIR":       lookup("OPENCLAW_DIR"),
		"OPENCLAW_STATE_DIR": lookup("OPENCLAW_STATE_DIR"),
	}
	var envList []string
	for _, entry := range os.Environ() {
		k, _, ok := strings.Cut(entry, "=")
		if ok && envMap[k] == "" {
			envList = append(envList, entry)
		}
	}
	for k, v := range envMap {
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
		if strings.Contains(detail, "AgentDatabaseNotInitializedError") {
			return nil, ErrAgentDatabaseNotInitialized{AgentDir: arg}
		}
		return nil, errors.New(detail)
	}
	return stdout.Bytes(), nil
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func sharedStateDbCandidatePath(agentDir string) string {
	resolved, err := filepath.Abs(agentDir)
	if err != nil {
		resolved = filepath.Clean(agentDir)
	}
	agentIDDir := filepath.Dir(resolved)
	agentsDir := filepath.Dir(agentIDDir)
	if filepath.Base(resolved) != "agent" ||
		filepath.Base(agentIDDir) != sharedMainAgentID ||
		filepath.Base(agentsDir) != "agents" {
		return ""
	}
	dbPath := filepath.Join(filepath.Dir(agentsDir), "state", sharedStateFilename)
	if !fileExists(dbPath) {
		return ""
	}
	return dbPath
}

func parseAuthJSONPayload(val any) (any, error) {
	if val == nil {
		return nil, nil
	}
	s, ok := val.(string)
	if !ok {
		return val, nil
	}
	var parsed any
	if err := json.Unmarshal([]byte(s), &parsed); err != nil {
		return nil, errors.New("PostgreSQL auth profile payload is not valid JSON")
	}
	return parsed, nil
}

func parseSharedAuthOwnership(rows []map[string]any) (string, error) {
	if len(rows) == 0 {
		return "legacy-main", nil
	}
	parsed, err := parseAuthJSONPayload(rows[0]["payload"])
	if err != nil {
		return "", err
	}
	obj, ok := parsed.(map[string]any)
	if !ok || len(obj) != 1 {
		return "", errors.New("Invalid PostgreSQL shared auth ownership")
	}
	loc, _ := obj["location"].(string)
	if loc != "legacy-main" && loc != "state-db" {
		return "", errors.New("Invalid PostgreSQL shared auth ownership")
	}
	return loc, nil
}

func (r NodeStoreReader) sharedPostgresOwner(ctx context.Context, ops runtimerestore.AnchorOps, agentDir string) (*runtimerestore.PostgresAnchor, string, error) {
	statePath := sharedStateDbCandidatePath(agentDir)
	if statePath == "" {
		return nil, "", nil
	}
	anchor, err := ops.ReadPostgresAgentAnchor(ctx, statePath)
	if err != nil || anchor == nil {
		return nil, "", err
	}
	metaRows, err := ops.QueryPostgresStore(ctx, *anchor, "SELECT store_id FROM $schema.openclaw_schema_meta WHERE store = 'state'")
	if err != nil {
		return nil, "", err
	}
	if len(metaRows) == 0 || metaRows[0]["store_id"] != anchor.StoreID {
		return nil, "", errors.New("PostgreSQL state store identity differs from its anchor")
	}
	var rows []map[string]any
	if withArgs, ok := ops.(interface {
		QueryWithValues(context.Context, runtimerestore.PostgresAnchor, string, ...any) ([]map[string]any, error)
	}); ok {
		rows, err = withArgs.QueryWithValues(ctx, *anchor, "SELECT value_json AS payload FROM $schema.config_machine_state WHERE state_key = $1", "auth.sharedStore")
	} else {
		rows, err = ops.QueryPostgresStore(ctx, *anchor, "SELECT value_json AS payload FROM $schema.config_machine_state WHERE state_key = 'auth.sharedStore'")
	}
	if err != nil {
		return nil, "", err
	}
	loc, err := parseSharedAuthOwnership(rows)
	if err != nil {
		return nil, "", err
	}
	return anchor, loc, nil
}

func (r NodeStoreReader) resolveOwner(ctx context.Context, agentDir string) (authProfileOwner, error) {
	ops := r.anchorOps()
	sharedAnchor, loc, err := r.sharedPostgresOwner(ctx, ops, agentDir)
	if err != nil {
		return authProfileOwner{}, err
	}
	if sharedAnchor != nil && loc == "state-db" {
		return authProfileOwner{kind: "state", anchor: *sharedAnchor}, nil
	}
	if sharedAnchor == nil {
		if sharedStateDbCandidatePath(agentDir) != "" {
			raw, err := r.runSQLiteScript(ctx, "isSharedState", agentDir, nil)
			if err != nil {
				return authProfileOwner{}, err
			}
			var out struct {
				Shared bool `json:"shared"`
			}
			if err := json.Unmarshal(raw, &out); err != nil {
				return authProfileOwner{}, err
			}
			if out.Shared {
				return authProfileOwner{kind: "sqlite", agentOnly: false}, nil
			}
		}
	}
	dbPath := filepath.Join(agentDir, agentStoreFilename)
	anchor, err := ops.ReadPostgresAgentAnchor(ctx, dbPath)
	if err != nil {
		return authProfileOwner{}, err
	}
	if anchor != nil {
		return authProfileOwner{kind: "agent", anchor: *anchor}, nil
	}
	return authProfileOwner{kind: "sqlite", agentOnly: sharedAnchor != nil}, nil
}

func (r NodeStoreReader) SharedAuthStoreUsable(ctx context.Context, openclawDir string) (bool, error) {
	mainDir := filepath.Join(openclawDir, "agents", sharedMainAgentID, "agent")
	stateDir := filepath.Join(openclawDir, "state")
	if !fileExists(filepath.Join(mainDir, agentStoreFilename)) &&
		!fileExists(filepath.Join(stateDir, sharedStateFilename)) &&
		!fileExists(filepath.Join(openclawDir, "agents", sharedMainAgentID, sharedStateFilename)) {
		return false, nil
	}
	ops := r.anchorOps()
	sharedAnchor, loc, err := r.sharedPostgresOwner(ctx, ops, mainDir)
	if err != nil {
		return false, err
	}
	if sharedAnchor != nil {
		return loc == "state-db" || fileExists(filepath.Join(mainDir, agentStoreFilename)), nil
	}
	raw, err := r.runSQLiteScript(ctx, "sharedUsable", openclawDir, nil)
	if err != nil {
		return false, err
	}
	var out struct {
		Usable bool `json:"usable"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return false, err
	}
	return out.Usable, nil
}

func (r NodeStoreReader) readStringField(ctx context.Context, state bool, agentDir string) (*string, error) {
	openclawDir := filepath.Dir(filepath.Dir(filepath.Dir(agentDir)))
	if !fileExists(filepath.Join(agentDir, agentStoreFilename)) &&
		!fileExists(filepath.Join(openclawDir, "state", sharedStateFilename)) {
		return nil, nil
	}
	owner, err := r.resolveOwner(ctx, agentDir)
	if err != nil {
		return nil, err
	}
	if owner.kind == "sqlite" {
		op := "readStore"
		if state {
			op = "readState"
			if owner.agentOnly {
				op = "readAgentState"
			}
		} else if owner.agentOnly {
			op = "readAgentStore"
		}
		raw, err := r.runSQLiteScript(ctx, op, agentDir, nil)
		if err != nil {
			return nil, err
		}
		var out struct {
			Data *string `json:"data"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			return nil, err
		}
		return out.Data, nil
	}

	key := "primary"
	query := "SELECT store_json AS payload FROM $schema.auth_profile_store WHERE store_key = $1"
	if state {
		query = "SELECT state_json AS payload FROM $schema.auth_profile_state WHERE state_key = $1"
	}
	if owner.kind == "state" {
		query = "SELECT value_json AS payload FROM $schema.config_machine_state WHERE state_key = $1"
		key = "authProfiles.store"
		if state {
			key = "authProfiles.state"
		}
	}
	ops := r.anchorOps()
	var rows []map[string]any
	if withArgs, ok := ops.(interface {
		QueryWithValues(context.Context, runtimerestore.PostgresAnchor, string, ...any) ([]map[string]any, error)
	}); ok {
		rows, err = withArgs.QueryWithValues(ctx, owner.anchor, query, key)
	} else {
		rows, err = ops.QueryPostgresStore(ctx, owner.anchor, strings.ReplaceAll(query, "$1", "'"+key+"'"))
	}
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	parsed, err := parseAuthJSONPayload(rows[0]["payload"])
	if err != nil {
		return nil, err
	}
	if parsed == nil {
		return nil, nil
	}
	encoded, err := encodeCompactJSON(parsed)
	if err != nil {
		return nil, err
	}
	return &encoded, nil
}

func (r NodeStoreReader) ReadAuthProfileStore(ctx context.Context, agentDir string) (*string, error) {
	return r.readStringField(ctx, false, agentDir)
}

func (r NodeStoreReader) ReadAuthProfileState(ctx context.Context, agentDir string) (*string, error) {
	return r.readStringField(ctx, true, agentDir)
}

func (r NodeStoreReader) WriteAuthProfileStore(ctx context.Context, agentDir string, payload any) error {
	owner, err := r.resolveOwner(ctx, agentDir)
	if err != nil {
		return err
	}
	encoded, err := encodeCompactJSON(payload)
	if err != nil {
		return err
	}
	if owner.kind == "sqlite" {
		op := "writeStore"
		if owner.agentOnly {
			op = "writeAgentStore"
		}
		_, err := r.runSQLiteScript(ctx, op, agentDir, []byte(encoded))
		return err
	}
	pool, err := runtimerestore.GetAgentStorePool(ctx, r.lookupEnv())
	if err != nil {
		return err
	}
	now := time.Now().UnixMilli()
	return pool.WriteAgentStore(ctx, owner.anchor, func(tx pgx.Tx, quotedSchema string) error {
		if owner.kind == "state" {
			if err := assertSharedPostgresWriteOwner(ctx, tx, quotedSchema, owner.anchor); err != nil {
				return err
			}
			_, err := tx.Exec(
				ctx,
				fmt.Sprintf(
					`INSERT INTO %s.config_machine_state (state_key, value_json, updated_at_ms) VALUES ($1, $2, $3) ON CONFLICT (state_key) DO UPDATE SET value_json = excluded.value_json, updated_at_ms = excluded.updated_at_ms`,
					quotedSchema,
				),
				"authProfiles.store",
				encoded,
				now,
			)
			return err
		}
		_, err := tx.Exec(
			ctx,
			fmt.Sprintf(
				`INSERT INTO %s.auth_profile_store (store_key, store_json, updated_at) VALUES ($1, $2, $3) ON CONFLICT (store_key) DO UPDATE SET store_json = excluded.store_json, updated_at = excluded.updated_at`,
				quotedSchema,
			),
			"primary",
			encoded,
			now,
		)
		return err
	})
}

func (r NodeStoreReader) DeleteAuthProfileStore(ctx context.Context, agentDir string) error {
	owner, err := r.resolveOwner(ctx, agentDir)
	if err != nil {
		return err
	}
	if owner.kind == "sqlite" {
		op := "deleteStore"
		if owner.agentOnly {
			op = "deleteAgentStore"
		}
		_, err := r.runSQLiteScript(ctx, op, agentDir, nil)
		return err
	}
	pool, err := runtimerestore.GetAgentStorePool(ctx, r.lookupEnv())
	if err != nil {
		return err
	}
	return pool.WriteAgentStore(ctx, owner.anchor, func(tx pgx.Tx, quotedSchema string) error {
		if owner.kind == "state" {
			if err := assertSharedPostgresWriteOwner(ctx, tx, quotedSchema, owner.anchor); err != nil {
				return err
			}
			_, err := tx.Exec(
				ctx,
				fmt.Sprintf(`DELETE FROM %s.config_machine_state WHERE state_key = $1`, quotedSchema),
				"authProfiles.store",
			)
			return err
		}
		_, err := tx.Exec(
			ctx,
			fmt.Sprintf(`DELETE FROM %s.auth_profile_store WHERE store_key = $1`, quotedSchema),
			"primary",
		)
		return err
	})
}

func assertSharedPostgresWriteOwner(ctx context.Context, tx pgx.Tx, quotedSchema string, anchor runtimerestore.PostgresAnchor) error {
	var storeID string
	err := tx.QueryRow(ctx, fmt.Sprintf(`SELECT store_id FROM %s.openclaw_schema_meta WHERE store = 'state'`, quotedSchema)).Scan(&storeID)
	if err != nil || storeID != anchor.StoreID {
		return errors.New("PostgreSQL state store identity differs from its anchor")
	}
	var rawVal any
	err = tx.QueryRow(ctx, fmt.Sprintf(`SELECT value_json AS payload FROM %s.config_machine_state WHERE state_key = $1 FOR UPDATE`, quotedSchema), "auth.sharedStore").Scan(&rawVal)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	var rows []map[string]any
	if err == nil {
		rows = []map[string]any{{"payload": rawVal}}
	}
	loc, err := parseSharedAuthOwnership(rows)
	if err != nil || loc != "state-db" {
		return errors.New("PostgreSQL shared auth ownership changed before write")
	}
	return nil
}
