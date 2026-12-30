package runtimerestore

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

func TestNormalizePostgresDSNAndPoolCaching(t *testing.T) {
	t.Cleanup(CloseAgentStorePools)

	norm1, err := NormalizePostgresDSN("postgres://user:pass@db.example:5432/app?sslmode=no-verify&uselibpqcompat=true")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	norm2, err := NormalizePostgresDSN("postgres://user:pass@db.example:5432/app?sslmode=require")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if norm1 != norm2 {
		t.Fatalf("normalized DSNs differ: %q vs %q", norm1, norm2)
	}

	for _, bad := range []string{
		"",
		"postgres://user:pass@db.example:5432/app?uselibpqcompat=false",
		"postgres://user:pass@db.example:5432/app?sslmode=no-verify&ssl=true",
		"postgres://user:pass@db.example:5432/app?sslmode=require&sslmode=disable",
	} {
		if _, err := NormalizePostgresDSN(bad); err == nil {
			t.Fatalf("expected invalid DSN %q to fail", bad)
		}
	}

	lookup1 := func(k string) string {
		if k == "OPENCLAW_AGENT_STORE_DSN" {
			return "postgres://user:pass@db.example:5432/app?sslmode=no-verify&uselibpqcompat=true"
		}
		return ""
	}
	lookup2 := func(k string) string {
		if k == "AGENT_STORE_CELL_DSNS" {
			return `{"default":"postgres://user:pass@db.example:5432/app?sslmode=require"}`
		}
		return ""
	}

	p1, err := GetAgentStorePool(context.Background(), lookup1)
	if err != nil {
		t.Fatalf("GetAgentStorePool lookup1 failed: %v", err)
	}
	p2, err := GetAgentStorePool(context.Background(), lookup2)
	if err != nil {
		t.Fatalf("GetAgentStorePool lookup2 failed: %v", err)
	}
	if p1 != p2 {
		t.Fatal("expected equivalent normalized DSNs to share one pooled client")
	}
	if _, err := ResolveAgentStoreDSN(func(string) string { return "" }); err == nil {
		t.Fatal("expected missing DSN to error")
	}
}

func TestFormatSchemaQueryAndNormalizePGValue(t *testing.T) {
	formatted, err := FormatSchemaQuery("octogee_agent_1", "SELECT store_id FROM $schema.openclaw_schema_meta")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if formatted != `SELECT store_id FROM "octogee_agent_1".openclaw_schema_meta` {
		t.Fatalf("unexpected formatted query: %q", formatted)
	}
	for _, bad := range []string{"", "BadUpper", "a;drop table x", "1starts_digit"} {
		if _, err := FormatSchemaQuery(bad, "SELECT 1 FROM $schema.t"); err == nil {
			t.Fatalf("expected invalid schema %q to fail", bad)
		}
	}

	uuidBytes := [16]byte{0x11, 0x11, 0x11, 0x11, 0x22, 0x22, 0x43, 0x33, 0x84, 0x44, 0x55, 0x55, 0x55, 0x55, 0x55, 0x55}
	gotUUID := normalizePGValue(pgtype.UUIDOID, uuidBytes)
	if gotUUID != "11111111-2222-4333-8444-555555555555" {
		t.Fatalf("unexpected UUID normalization: %v", gotUUID)
	}
	if got := normalizePGValue(pgtype.Int4OID, int32(42)); got != float64(42) {
		t.Fatalf("unexpected int32 normalization: %T %v", got, got)
	}
	if !isUndefinedTableError(&pgconn.PgError{Code: "42P01", Message: "missing"}) {
		t.Fatal("expected pgconn 42P01 to be classified as undefined table")
	}
	if !isUndefinedTableError(wrapPGError(&pgconn.PgError{Code: "42P01", Message: "missing"})) {
		t.Fatal("expected wrapped pgconn 42P01 to be classified as undefined table")
	}
}

func execTestSQLite(t *testing.T, dbPath, sql string) {
	t.Helper()
	cmd := exec.Command("/usr/bin/sqlite3", "-bail", "-batch", "-init", "/dev/null", dbPath, sql)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("sqlite3 %s failed: %v %s", dbPath, err, out)
	}
}

func TestReadSQLiteAnchorNativeMatchesCreatedAnchorsWithoutNode(t *testing.T) {
	t.Setenv("PATH", "/usr/bin:/bin")
	dir := t.TempDir()
	anchorPath := filepath.Join(dir, "openclaw-agent.sqlite")
	want := PostgresAnchor{
		StoreID: "11111111-2222-4333-8444-555555555555",
		Schema:  "octogee_agent_0123456789abcdef",
	}
	ops := NodeAnchorOps{}
	if err := ops.WriteAnchorTempFile(context.Background(), anchorPath, want); err != nil {
		t.Fatalf("WriteAnchorTempFile failed: %v", err)
	}

	got, handled, err := readSQLiteAnchorNative(anchorPath)
	if err != nil || !handled || got == nil || *got != want {
		t.Fatalf("native anchor read mismatch: got=%+v handled=%v err=%v", got, handled, err)
	}

	noPathOps := NodeAnchorOps{LookupEnv: func(string) string { return "" }}
	gotViaOps, err := noPathOps.ReadPostgresAgentAnchor(context.Background(), anchorPath)
	if err != nil || gotViaOps == nil || *gotViaOps != want {
		t.Fatalf("ReadPostgresAgentAnchor native path failed: got=%+v err=%v", gotViaOps, err)
	}

	walAnchorPath := filepath.Join(dir, "wal-anchor.sqlite")
	execTestSQLite(t, walAnchorPath, fmt.Sprintf(
		"PRAGMA journal_mode = WAL; CREATE TABLE openclaw_engine_anchor (store_id TEXT NOT NULL, engine TEXT NOT NULL, schema TEXT NOT NULL); INSERT INTO openclaw_engine_anchor VALUES ('%s', 'postgres', '%s');",
		want.StoreID, want.Schema,
	))
	if err := os.WriteFile(walAnchorPath+"-journal", []byte("nonempty"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, handledWAL, err := readSQLiteAnchorNative(walAnchorPath); handledWAL || err != nil {
		t.Fatalf("expected non-empty journal sidecar to defer to sqlite3 fallback: handled=%v err=%v", handledWAL, err)
	}
	_ = os.Remove(walAnchorPath + "-journal")
	gotWAL, err := noPathOps.ReadPostgresAgentAnchor(context.Background(), walAnchorPath)
	if err != nil || gotWAL == nil || *gotWAL != want {
		t.Fatalf("ReadPostgresAgentAnchor WAL path failed: got=%+v err=%v", gotWAL, err)
	}

	plainPath := filepath.Join(dir, "plain.sqlite")
	execTestSQLite(t, plainPath, "CREATE TABLE items (id INTEGER PRIMARY KEY, name TEXT); INSERT INTO items VALUES (1, 'a');")
	gotPlain, handledPlain, err := readSQLiteAnchorNative(plainPath)
	if err != nil || !handledPlain || gotPlain != nil {
		t.Fatalf("expected plain sqlite to return nil anchor natively: got=%+v handled=%v err=%v", gotPlain, handledPlain, err)
	}
	hasJournal, err := ops.SQLiteHasJournalTable(context.Background(), plainPath)
	if err != nil || hasJournal {
		t.Fatalf("expected false SQLiteHasJournalTable on plain db: got=%v err=%v", hasJournal, err)
	}
	execTestSQLite(t, plainPath, "CREATE TABLE agent_deletion_journal (agent_id TEXT PRIMARY KEY, deleted_at INTEGER);")
	hasJournal, err = ops.SQLiteHasJournalTable(context.Background(), plainPath)
	if err != nil || !hasJournal {
		t.Fatalf("expected true SQLiteHasJournalTable: got=%v err=%v", hasJournal, err)
	}
	execTestSQLite(t, plainPath, "CREATE TABLE cron_jobs (agent_id TEXT, owner_agent_id TEXT, declaration_key TEXT); INSERT INTO cron_jobs VALUES (NULL, NULL, 'memory-core:memory-dreaming-promotion');")
	owners, err := ops.SchedulerOwners(context.Background(), plainPath)
	if err != nil || len(owners) != 1 || owners[0]["agent_id"] != nil || owners[0]["declaration_key"] != "memory-core:memory-dreaming-promotion" {
		t.Fatalf("SchedulerOwners mismatch: got=%+v err=%v", owners, err)
	}

	invalidPath := filepath.Join(dir, "invalid-anchor.sqlite")
	execTestSQLite(t, invalidPath, "CREATE TABLE openclaw_engine_anchor (store_id TEXT, engine TEXT, schema TEXT); INSERT INTO openclaw_engine_anchor VALUES ('not-a-uuid', 'postgres', 'octogee_x');")
	if _, handledInvalid, err := readSQLiteAnchorNative(invalidPath); !handledInvalid || err == nil || !strings.Contains(err.Error(), "Invalid PostgreSQL agent anchor") {
		t.Fatalf("expected invalid anchor error natively: handled=%v err=%v", handledInvalid, err)
	}
	if err := os.WriteFile(anchorPath+"-wal", []byte("wal-frame"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, handledWAL, err := readSQLiteAnchorNative(anchorPath); handledWAL || err != nil {
		t.Fatalf("expected non-empty WAL sidecar to defer to sqlite3 fallback: handled=%v err=%v", handledWAL, err)
	}
	_ = os.Remove(anchorPath + "-wal")

	holdUncheckpointedWAL := func(dbPath, insertValues string) func() {
		execTestSQLite(t, dbPath, "PRAGMA journal_mode = WAL; CREATE TABLE openclaw_engine_anchor (store_id TEXT, engine TEXT, schema TEXT);")
		holder := exec.Command("/usr/bin/sqlite3", "-bail", "-batch", "-init", "/dev/null", dbPath)
		stdin, err := holder.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		stdout, err := holder.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := holder.Start(); err != nil {
			t.Fatal(err)
		}
		script := "PRAGMA wal_autocheckpoint = 0;\n" +
			"INSERT INTO openclaw_engine_anchor VALUES (" + insertValues + ");\n" +
			"BEGIN;\n" +
			"SELECT count(*) FROM openclaw_engine_anchor;\n" +
			"SELECT 'WAL_HELD';\n"
		if _, err := io.WriteString(stdin, script); err != nil {
			t.Fatal(err)
		}
		scanner := bufio.NewScanner(stdout)
		ready := make(chan bool, 1)
		go func() {
			for scanner.Scan() {
				if strings.Contains(scanner.Text(), "WAL_HELD") {
					ready <- true
					return
				}
			}
			ready <- false
		}()
		select {
		case ok := <-ready:
			if !ok {
				t.Fatal("WAL holder exited early")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for WAL holder")
		}
		info, err := os.Stat(dbPath + "-wal")
		if err != nil || info.Size() == 0 {
			t.Fatalf("expected non-empty uncheckpointed -wal for %s: info=%v err=%v", dbPath, info, err)
		}
		if _, handled, err := readSQLiteAnchorNative(dbPath); handled || err != nil {
			t.Fatalf("expected live non-empty -wal to defer native reader: handled=%v err=%v", handled, err)
		}
		return func() {
			_, _ = io.WriteString(stdin, "COMMIT;\n.quit\n")
			_ = stdin.Close()
			_ = holder.Wait()
		}
	}

	liveValidPath := filepath.Join(dir, "live-valid-wal.sqlite")
	releaseValid := holdUncheckpointedWAL(liveValidPath, fmt.Sprintf("'%s', 'postgres', '%s'", want.StoreID, want.Schema))
	defer releaseValid()
	gotLiveValid, err := ops.ReadPostgresAgentAnchor(context.Background(), liveValidPath)
	if err != nil || gotLiveValid == nil || *gotLiveValid != want {
		t.Fatalf("expected valid uncheckpointed WAL anchor via fallback, got=%+v err=%v", gotLiveValid, err)
	}

	liveInvalidPath := filepath.Join(dir, "live-invalid-wal.sqlite")
	releaseInvalid := holdUncheckpointedWAL(liveInvalidPath, "'not-a-uuid', 'postgres', 'octogee_x'")
	defer releaseInvalid()
	if _, err := ops.ReadPostgresAgentAnchor(context.Background(), liveInvalidPath); err == nil || !strings.Contains(err.Error(), "Invalid PostgreSQL agent anchor") {
		t.Fatalf("expected invalid uncheckpointed WAL anchor error, got %v", err)
	}

	liveBlobPath := filepath.Join(dir, "live-blob-wal.sqlite")
	releaseBlob := holdUncheckpointedWAL(liveBlobPath, fmt.Sprintf("CAST('%s' AS BLOB), 'postgres', '%s'", want.StoreID, want.Schema))
	defer releaseBlob()
	if _, err := ops.ReadPostgresAgentAnchor(context.Background(), liveBlobPath); err == nil || !strings.Contains(err.Error(), "Invalid PostgreSQL agent anchor") {
		t.Fatalf("expected BLOB store_id in fallback anchor reader to fail, got %v", err)
	}
}

func writePGMsg(w io.Writer, msgType byte, body []byte) error {
	var hdr [5]byte
	hdr[0] = msgType
	binary.BigEndian.PutUint32(hdr[1:5], uint32(len(body)+4))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	if len(body) > 0 {
		_, err := w.Write(body)
		return err
	}
	return nil
}

func serveMockPGConn(conn net.Conn, dropAfterQueries int, onQuery func(sql string) (rowVal string, pgErrCode string)) {
	defer func() { _ = conn.Close() }()
	var startupLenBuf [4]byte
	if _, err := io.ReadFull(conn, startupLenBuf[:]); err != nil {
		return
	}
	startupLen := int(binary.BigEndian.Uint32(startupLenBuf[:]))
	if startupLen < 4 || startupLen > 8192 {
		return
	}
	startupBody := make([]byte, startupLen-4)
	if _, err := io.ReadFull(conn, startupBody); err != nil {
		return
	}
	_ = writePGMsg(conn, 'R', []byte{0, 0, 0, 0})
	_ = writePGMsg(conn, 'S', []byte("standard_conforming_strings\x00on\x00"))
	_ = writePGMsg(conn, 'S', []byte("client_encoding\x00UTF8\x00"))
	_ = writePGMsg(conn, 'Z', []byte{'I'})

	queryCount := 0
	for {
		var hdr [5]byte
		if _, err := io.ReadFull(conn, hdr[:]); err != nil {
			return
		}
		msgType := hdr[0]
		msgLen := int(binary.BigEndian.Uint32(hdr[1:5])) - 4
		if msgLen < 0 || msgLen > 1<<20 {
			return
		}
		payload := make([]byte, msgLen)
		if msgLen > 0 {
			if _, err := io.ReadFull(conn, payload); err != nil {
				return
			}
		}
		switch msgType {
		case 'X':
			return
		case 'Q':
			queryCount++
			if dropAfterQueries > 0 && queryCount > dropAfterQueries {
				return
			}
			sql := strings.TrimSuffix(string(payload), "\x00")
			val, errCode := onQuery(sql)
			if errCode != "" {
				var errBody []byte
				errBody = append(errBody, 'S')
				errBody = append(errBody, []byte("ERROR\x00")...)
				errBody = append(errBody, 'C')
				errBody = append(errBody, []byte(errCode+"\x00")...)
				errBody = append(errBody, 'M')
				errBody = append(errBody, []byte("relation does not exist\x00")...)
				errBody = append(errBody, 0)
				_ = writePGMsg(conn, 'E', errBody)
				_ = writePGMsg(conn, 'Z', []byte{'I'})
				continue
			}
			var rowDesc []byte
			rowDesc = append(rowDesc, 0, 1)
			rowDesc = append(rowDesc, []byte("store_id\x00")...)
			var meta [18]byte
			binary.BigEndian.PutUint32(meta[6:10], pgtype.TextOID)
			binary.BigEndian.PutUint16(meta[10:12], 0xffff)
			binary.BigEndian.PutUint32(meta[12:16], 0xffffffff)
			rowDesc = append(rowDesc, meta[:]...)
			_ = writePGMsg(conn, 'T', rowDesc)

			var dataRow []byte
			dataRow = append(dataRow, 0, 1)
			var lenBuf [4]byte
			binary.BigEndian.PutUint32(lenBuf[:], uint32(len(val)))
			dataRow = append(dataRow, lenBuf[:]...)
			dataRow = append(dataRow, []byte(val)...)
			_ = writePGMsg(conn, 'D', dataRow)
			_ = writePGMsg(conn, 'C', []byte("SELECT 1\x00"))
			_ = writePGMsg(conn, 'Z', []byte{'I'})
		}
	}
}

func TestAgentStorePoolReusesConnAndReconnectsAfterDrop(t *testing.T) {
	var connects atomic.Int32
	pool, err := newAgentStorePool("postgres://user:pass@127.0.0.1:5432/app?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	pool.cfg.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	pool.connect = func(ctx context.Context, cfg *pgx.ConnConfig) (*pgx.Conn, error) {
		n := connects.Add(1)
		cfg.DialFunc = func(context.Context, string, string) (net.Conn, error) {
			c, s := net.Pipe()
			dropAfter := 0
			if n == 1 {
				dropAfter = 2
			}
			go serveMockPGConn(s, dropAfter, func(sql string) (string, string) {
				if strings.Contains(sql, "missing_table") {
					return "", "42P01"
				}
				return "11111111-2222-4333-8444-555555555555", ""
			})
			return c, nil
		}
		return pgx.ConnectConfig(ctx, cfg)
	}

	rows1, err := queryPostgresRows(context.Background(), pool, "octogee_agent_1", "SELECT store_id FROM $schema.openclaw_schema_meta")
	if err != nil || len(rows1) != 1 || rows1[0]["store_id"] != "11111111-2222-4333-8444-555555555555" {
		t.Fatalf("first query failed: rows=%+v err=%v", rows1, err)
	}
	_, err = queryPostgresRows(context.Background(), pool, "octogee_agent_1", "SELECT store_id FROM $schema.missing_table")
	if err == nil || !isUndefinedTableError(err) {
		t.Fatalf("expected 42P01 error, got %v", err)
	}
	if got := connects.Load(); got != 1 {
		t.Fatalf("expected 1 connect reused across 2 queries, got %d", got)
	}

	rows3, err := queryPostgresRows(context.Background(), pool, "octogee_agent_1", "SELECT store_id FROM $schema.openclaw_schema_meta")
	if err != nil || len(rows3) != 1 || rows3[0]["store_id"] != "11111111-2222-4333-8444-555555555555" {
		t.Fatalf("third query after drop failed: rows=%+v err=%v", rows3, err)
	}
	if got := connects.Load(); got != 2 {
		t.Fatalf("expected transparent reconnect to connect once more (total 2), got %d", got)
	}

	rows4, err := queryPostgresRows(context.Background(), pool, "octogee_agent_1", "SELECT store_id FROM $schema.openclaw_schema_meta")
	if err != nil || len(rows4) != 1 {
		t.Fatalf("fourth query failed: rows=%+v err=%v", rows4, err)
	}
	if got := connects.Load(); got != 2 {
		t.Fatalf("expected fourth query to reuse reconnected conn (total 2), got %d", got)
	}

	ctxCanceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := queryPostgresRows(ctxCanceled, pool, "octogee_agent_1", "SELECT store_id FROM $schema.openclaw_schema_meta"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}
