package runtimerestore

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
)

func TestPostgresTranscriptTransferCopiesOnlyTheAgentsHistory(t *testing.T) {
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set OCTOGEE_TEST_POSTGRES_DSN to run against disposable PostgreSQL")
	}
	ctx := t.Context()
	db, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal("test database unavailable")
	}
	defer db.Close(ctx)
	pid := db.PgConn().PID()
	names := strings.NewReplacer("$from", fmt.Sprintf("history_from_%d", pid), "$to", fmt.Sprintf("history_to_%d", pid), "$other", fmt.Sprintf("history_other_%d", pid))
	exec := func(sql string) {
		t.Helper()
		if _, err := db.Exec(ctx, names.Replace(sql)); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	exec("CREATE ROLE $other; GRANT $other TO CURRENT_USER WITH SET TRUE")
	defer exec("DROP SCHEMA IF EXISTS $from, $to CASCADE; DROP ROLE $other")

	const agent = "octogee-alice-coach"
	source := fleetbroker.AgentAnchor{AgentID: agent, StoreID: "59beaa71-6bed-42ae-8124-b6dcabdaf399", Schema: names.Replace("$from")}
	target := fleetbroker.AgentAnchor{AgentID: agent, StoreID: "0d2f0c7b-52a5-4a4e-9d0e-3f4ff9a3c1aa", Schema: names.Replace("$to")}
	extra := map[string]string{
		"session_nodes":                    ", session_key text DEFAULT 'agent:octogee-alice-coach:main', snapshot_revision bigint DEFAULT 1",
		"session_windows":                  ", session_key text DEFAULT 'agent:octogee-alice-coach:main'",
		"session_transcript_archives":      ", session_key text DEFAULT 'global'",
		"memory_session_tombstones":        ", agent_id text DEFAULT 'octogee-alice-coach'",
		"session_transcript_cold_archives": ", storage text DEFAULT 'sqlite'",
	}
	reset := func() {
		exec("DROP SCHEMA IF EXISTS $from, $to CASCADE")
		for _, anchor := range []fleetbroker.AgentAnchor{source, target} {
			ddl := "CREATE SCHEMA $s; CREATE TABLE $s.openclaw_schema_meta (store text, store_id text); CREATE TABLE $s.schema_meta (meta_key text, role text, agent_id text);" +
				"INSERT INTO $s.openclaw_schema_meta VALUES ('agent', '" + anchor.StoreID + "'); INSERT INTO $s.schema_meta VALUES ('primary', 'agent', '" + agent + "');"
			for _, table := range transcriptHistoryTables {
				ddl += "CREATE TABLE $s." + table + " (id text PRIMARY KEY, body text" + extra[table] + ");"
			}
			exec(strings.ReplaceAll(ddl, "$s", anchor.Schema))
		}
		for _, table := range transcriptHistoryTables {
			exec("INSERT INTO $from." + table + " (id, body) VALUES ('one', 'first'), ('two', NULL)")
		}
		exec("UPDATE $from.session_nodes SET snapshot_revision = 7; INSERT INTO $to.conversations VALUES ('new', 'written after the restore')")
	}
	rows := func(schema, table string) (out []string) {
		t.Helper()
		result, err := db.Query(ctx, names.Replace("SELECT id || '=' || coalesce(body, 'null') FROM "+schema+"."+table+" ORDER BY id"))
		if err == nil {
			out, err = pgx.CollectRows(result, pgx.RowTo[string])
		}
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	ops := NodeAnchorOps{LookupEnv: func(key string) string {
		return map[string]string{"OPENCLAW_AGENT_STORE_DSN": dsn}[key]
	}}

	copied := []string{"one=first", "two=null"}
	for name, setup := range map[string]string{
		"own store":                         "",
		"source belongs to its former role": "ALTER SCHEMA $from OWNER TO $other",
		"stores without the chunk table":    "DROP TABLE $from.session_transcript_cold_archive_chunks; DROP TABLE $to.session_transcript_cold_archive_chunks",
	} {
		reset()
		exec(setup)
		for attempt := range 2 {
			if err := ops.TransferTranscripts(ctx, source, target); err != nil {
				t.Fatalf("%s, attempt %d: %v", name, attempt, err)
			}
		}
		for _, table := range transcriptHistoryTables {
			if strings.Contains(setup, table) {
				continue
			}
			want := copied
			if table == "conversations" {
				want = []string{"new=written after the restore", "one=first", "two=null"}
			}
			if got := rows("$to", table); !slices.Equal(got, want) || !slices.Equal(rows("$from", table), copied) {
				t.Errorf("%s: %s holds %v", name, table, got)
			}
		}
		var revision int64
		if err := db.QueryRow(ctx, names.Replace("SELECT max(snapshot_revision) FROM $to.session_nodes")).Scan(&revision); err != nil || revision != 1 {
			t.Errorf("%s: the target took the source's snapshot revision %d: %v", name, revision, err)
		}
	}

	for _, tc := range []struct{ name, setup, want string }{
		{"another agent's session", "UPDATE $from.session_nodes SET session_key = 'agent:octogee-bob-coach:main' WHERE id = 'two'", "foreign sessions"},
		{"another agent's window", "UPDATE $from.session_windows SET session_key = 'agent:octogee-bob-coach:main' WHERE id = 'two'", "foreign sessions"},
		{"another agent's archive", "UPDATE $from.session_transcript_archives SET session_key = 'agent:octogee-bob-coach:main' WHERE id = 'two'", "foreign sessions"},
		{"another agent's tombstone", "UPDATE $from.memory_session_tombstones SET agent_id = 'octogee-bob-coach' WHERE id = 'two'", "foreign sessions"},
		{"history still in a file", "UPDATE $from.session_transcript_cold_archives SET storage = 'file' WHERE id = 'two'", "external cold files"},
		{"different history under the same key", "INSERT INTO $to.memory_session_tombstones (id, body) VALUES ('one', 'changed')", "verification failed for memory_session_tombstones"},
		{"target reused by another store", "UPDATE $to.openclaw_schema_meta SET store_id = 'other'", "identity or database owner"},
		{"source holds another agent", "UPDATE $from.schema_meta SET agent_id = 'octogee-bob-coach'", "identity or database owner"},
		{"target belongs to another role", "ALTER SCHEMA $to OWNER TO $other", "identity or database owner"},
		{"history table missing", "DROP TABLE $from.transcript_events", "Missing OpenClaw history table transcript_events"},
		{"target lacks a column", "ALTER TABLE $to.transcript_events DROP COLUMN body", "Incompatible OpenClaw history column in transcript_events"},
		{"target stores another type", "ALTER TABLE $to.transcript_events DROP COLUMN body; ALTER TABLE $to.transcript_events ADD COLUMN body bigint", "Incompatible OpenClaw history column in transcript_events"},
	} {
		reset()
		exec(tc.setup)
		if err := ops.TransferTranscripts(ctx, source, target); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", tc.name, err)
		}
		if got := rows("$to", "conversations"); !slices.Equal(got, []string{"new=written after the restore"}) {
			t.Errorf("%s: a refused transfer left %v", tc.name, got)
		}
	}

	reset()
	for name, change := range map[string]func(*fleetbroker.AgentAnchor){
		"the same store":  func(a *fleetbroker.AgentAnchor) { *a = source },
		"the same schema": func(a *fleetbroker.AgentAnchor) { a.Schema = source.Schema },
		"the same id":     func(a *fleetbroker.AgentAnchor) { a.StoreID = source.StoreID },
		"another agent":   func(a *fleetbroker.AgentAnchor) { a.AgentID = "octogee-bob-coach" },
	} {
		to := target
		change(&to)
		if err := ops.TransferTranscripts(ctx, source, to); err == nil || !strings.Contains(err.Error(), "invalid transcript transfer scope") {
			t.Errorf("%s: %v", name, err)
		}
	}
}
