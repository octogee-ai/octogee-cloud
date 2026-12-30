package byosubsyncback

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sqlitecli"
)

const (
	primaryRowKey           = "primary"
	sharedStoreStateKey     = "authProfiles.store"
	sharedStateStateKey     = "authProfiles.state"
	sharedStoreOwnershipKey = "auth.sharedStore"
	agentDirMode            = 0o700
	dbFileMode              = 0o600
	sqliteBusyTimeoutMs     = 30000
	sqliteBusyRetryAttempts = 3
	sqliteBusyRetryBackoff  = 50 * time.Millisecond
	sqliteNowMsExpr         = "(CAST(strftime('%s', 'now') AS INTEGER) * 1000 + CAST(substr(strftime('%f', 'now'), 4, 3) AS INTEGER))"
)

var dbSidecarSuffixes = []string{"", "-shm", "-wal"}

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

func (r NodeStoreReader) sqliteOptions(readOnly bool) sqlitecli.Options {
	timeout := sqliteBusyTimeoutMs
	return sqlitecli.Options{
		ReadOnly:      readOnly,
		BusyTimeoutMs: &timeout,
		LookupEnv:     r.lookupEnv(),
	}
}

func ensureAuthDbPermissions(agentDir string) error {
	if err := os.MkdirAll(agentDir, agentDirMode); err != nil {
		return err
	}
	if err := os.Chmod(agentDir, agentDirMode); err != nil {
		return err
	}
	dbPath := filepath.Join(agentDir, agentStoreFilename)
	for _, suffix := range dbSidecarSuffixes {
		candidate := dbPath + suffix
		if fileExists(candidate) {
			if err := os.Chmod(candidate, dbFileMode); err != nil {
				return err
			}
		}
	}
	return nil
}

func cellText(raw *string) *string {
	if raw == nil || *raw == "" {
		return nil
	}
	v := *raw
	return &v
}

func (r NodeStoreReader) sharedSQLiteDbPath(ctx context.Context, agentDir string) (string, error) {
	dbPath := sharedStateDbCandidatePath(agentDir)
	if dbPath == "" {
		return "", nil
	}
	type cellRow struct {
		V *string `json:"v"`
	}
	rows, err := sqlitecli.QueryJSON[cellRow](
		ctx,
		dbPath,
		"SELECT value_json AS v FROM config_machine_state WHERE state_key = "+sqlitecli.TextLiteral(sharedStoreOwnershipKey),
		r.sqliteOptions(true),
	)
	if err != nil {
		return "", err
	}
	if len(rows) == 0 || rows[0].V == nil || *rows[0].V == "" {
		return "", nil
	}
	var ownership map[string]any
	if err := json.Unmarshal([]byte(*rows[0].V), &ownership); err != nil || ownership == nil {
		return "", nil
	}
	if loc, _ := ownership["location"].(string); loc == "state-db" {
		return dbPath, nil
	}
	return "", nil
}

func (r NodeStoreReader) readSQLiteCell(ctx context.Context, dbPath, querySQL string) (*string, error) {
	if !fileExists(dbPath) {
		return nil, nil
	}
	type cellRow struct {
		V *string `json:"v"`
	}
	rows, err := sqlitecli.QueryJSON[cellRow](ctx, dbPath, querySQL, r.sqliteOptions(true))
	if err != nil {
		if ctx.Err() == nil && strings.Contains(strings.ToLower(err.Error()), "no such table:") {
			return nil, nil
		}
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	return cellText(rows[0].V), nil
}

func (r NodeStoreReader) execSQLiteWithRetry(ctx context.Context, dbPath, stmtSQL, label string) error {
	txSQL := "BEGIN IMMEDIATE;\n" + stmtSQL + ";\nCOMMIT;"
	var lastErr error
	for attempt := 0; attempt < sqliteBusyRetryAttempts; attempt++ {
		err := sqlitecli.Exec(ctx, dbPath, txSQL, r.sqliteOptions(false))
		if err == nil {
			return nil
		}
		lastErr = err
		if !sqlitecli.IsBusyError(err) {
			return err
		}
		if attempt+1 < sqliteBusyRetryAttempts {
			timer := time.NewTimer(sqliteBusyRetryBackoff * time.Duration(attempt+1))
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
	}
	return fmt.Errorf("auth-profile-sqlite: %s held busy after %d attempts — %v", label, sqliteBusyRetryAttempts, lastErr)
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
		rows, err = withArgs.QueryWithValues(ctx, *anchor, "SELECT value_json AS payload FROM $schema.config_machine_state WHERE state_key = $1", sharedStoreOwnershipKey)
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
		if sharedPath, err := r.sharedSQLiteDbPath(ctx, agentDir); err != nil {
			return authProfileOwner{}, err
		} else if sharedPath != "" {
			return authProfileOwner{kind: "sqlite", agentOnly: false}, nil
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
	sharedPath, err := r.sharedSQLiteDbPath(ctx, mainDir)
	if err != nil {
		return false, err
	}
	return sharedPath != "" || fileExists(filepath.Join(mainDir, agentStoreFilename)), nil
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
		if !owner.agentOnly {
			sharedPath, err := r.sharedSQLiteDbPath(ctx, agentDir)
			if err != nil {
				return nil, err
			}
			if sharedPath != "" {
				key := sharedStoreStateKey
				if state {
					key = sharedStateStateKey
				}
				return r.readSQLiteCell(
					ctx,
					sharedPath,
					"SELECT value_json AS v FROM config_machine_state WHERE state_key = "+sqlitecli.TextLiteral(key),
				)
			}
		}
		dbPath := filepath.Join(agentDir, agentStoreFilename)
		if state {
			return r.readSQLiteCell(
				ctx,
				dbPath,
				"SELECT state_json AS v FROM auth_profile_state WHERE state_key = "+sqlitecli.TextLiteral(primaryRowKey),
			)
		}
		return r.readSQLiteCell(
			ctx,
			dbPath,
			"SELECT store_json AS v FROM auth_profile_store WHERE store_key = "+sqlitecli.TextLiteral(primaryRowKey),
		)
	}

	key := primaryRowKey
	query := "SELECT store_json AS payload FROM $schema.auth_profile_store WHERE store_key = $1"
	if state {
		query = "SELECT state_json AS payload FROM $schema.auth_profile_state WHERE state_key = $1"
	}
	if owner.kind == "state" {
		query = "SELECT value_json AS payload FROM $schema.config_machine_state WHERE state_key = $1"
		key = sharedStoreStateKey
		if state {
			key = sharedStateStateKey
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
		if !owner.agentOnly {
			sharedPath, err := r.sharedSQLiteDbPath(ctx, agentDir)
			if err != nil {
				return err
			}
			if sharedPath != "" {
				stmt := fmt.Sprintf(
					"INSERT INTO config_machine_state (state_key, value_json, updated_at_ms) VALUES (%s, %s, %s) ON CONFLICT(state_key) DO UPDATE SET value_json = excluded.value_json, updated_at_ms = excluded.updated_at_ms",
					sqlitecli.TextLiteral(sharedStoreStateKey),
					sqlitecli.TextLiteral(encoded),
					sqliteNowMsExpr,
				)
				return r.execSQLiteWithRetry(ctx, sharedPath, stmt, "writeAuthProfileStore shared BEGIN IMMEDIATE")
			}
		}
		dbPath := filepath.Join(agentDir, agentStoreFilename)
		if !fileExists(dbPath) {
			return ErrAgentDatabaseNotInitialized{AgentDir: agentDir}
		}
		if err := ensureAuthDbPermissions(agentDir); err != nil {
			return err
		}
		stmt := fmt.Sprintf(
			"INSERT INTO auth_profile_store (store_key, store_json, updated_at) VALUES (%s, %s, %s) ON CONFLICT(store_key) DO UPDATE SET store_json = excluded.store_json, updated_at = excluded.updated_at",
			sqlitecli.TextLiteral(primaryRowKey),
			sqlitecli.TextLiteral(encoded),
			sqliteNowMsExpr,
		)
		if err := r.execSQLiteWithRetry(ctx, dbPath, stmt, "writeAuthProfileStore BEGIN IMMEDIATE"); err != nil {
			return err
		}
		return ensureAuthDbPermissions(agentDir)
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
				sharedStoreStateKey,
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
			primaryRowKey,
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
		if !owner.agentOnly {
			sharedPath, err := r.sharedSQLiteDbPath(ctx, agentDir)
			if err != nil {
				return err
			}
			if sharedPath != "" {
				stmt := "DELETE FROM config_machine_state WHERE state_key = " + sqlitecli.TextLiteral(sharedStoreStateKey)
				return r.execSQLiteWithRetry(ctx, sharedPath, stmt, "deleteAuthProfileStore shared BEGIN IMMEDIATE")
			}
		}
		dbPath := filepath.Join(agentDir, agentStoreFilename)
		if !fileExists(dbPath) {
			return nil
		}
		stmt := "DELETE FROM auth_profile_store WHERE store_key = " + sqlitecli.TextLiteral(primaryRowKey)
		if err := r.execSQLiteWithRetry(ctx, dbPath, stmt, "deleteAuthProfileStore BEGIN IMMEDIATE"); err != nil {
			return err
		}
		return ensureAuthDbPermissions(agentDir)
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
				sharedStoreStateKey,
			)
			return err
		}
		_, err := tx.Exec(
			ctx,
			fmt.Sprintf(`DELETE FROM %s.auth_profile_store WHERE store_key = $1`, quotedSchema),
			primaryRowKey,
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
	err = tx.QueryRow(ctx, fmt.Sprintf(`SELECT value_json AS payload FROM %s.config_machine_state WHERE state_key = $1 FOR UPDATE`, quotedSchema), sharedStoreOwnershipKey).Scan(&rawVal)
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
