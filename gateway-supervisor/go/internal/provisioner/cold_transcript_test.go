package provisioner

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
)

func TestPostgresRebuildColdTranscriptCheckpoint(t *testing.T) {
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
	schema := fmt.Sprintf("cold_checkpoint_%d", db.PgConn().PID())
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, strings.ReplaceAll(sql, "$schema", schema), args...); err != nil {
			t.Fatal(err)
		}
	}
	exec("CREATE SCHEMA $schema")
	defer exec("DROP SCHEMA $schema CASCADE")
	const agent = "octogee-alice-coach"
	const store = "59beaa71-6bed-42ae-8124-b6dcabdaf399"
	exec(`CREATE TABLE $schema.openclaw_schema_meta(store text,store_id text);
 CREATE TABLE $schema.schema_meta(meta_key text,agent_id text);
 CREATE TABLE $schema.session_transcript_cold_archives(session_id text PRIMARY KEY,storage text,archive_name text,archive_bytes bigint,archive_sha256 text,archive_blob bytea);
 CREATE TABLE $schema.session_transcript_cold_archive_chunks(session_id text,chunk_index integer,archive_name text,archive_bytes bigint,archive_sha256 text,archive_blob bytea,PRIMARY KEY(session_id,chunk_index))`)
	exec("INSERT INTO $schema.openclaw_schema_meta VALUES('agent',$1)", store)
	exec("INSERT INTO $schema.schema_meta VALUES('primary',$1)", agent)
	root := t.TempDir()
	// The deployed URL is also consumed by OpenClaw's Node PostgreSQL driver.
	// Its libpq flag must never reach PostgreSQL as a startup parameter.
	clientDSN := dsn
	if u, err := url.Parse(dsn); err == nil && (u.Scheme == "postgres" || u.Scheme == "postgresql") {
		q := u.Query()
		q.Set("uselibpqcompat", "true")
		u.RawQuery = q.Encode()
		clientDSN = u.String()
	}
	lookup := func(key string) string {
		return map[string]string{"OPENCLAW_AGENT_STORE_DSN": clientDSN, "OPENCLAW_STATE_DIR": root}[key]
	}
	lifecycle := NewLifecycleService("shared-a", "shared", root, false, "", nil, nil, NewRuntimeTracker(), lookup, nil)
	if err := os.WriteFile(lifecycle.OpenClawConfig, []byte(`{"agents":{"entries":{"octogee-alice-coach":{},"octogee-bob-coach":{}}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	path := runtimerestore.AgentStorePath(root, agent)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := lifecycle.mountAnchorOps.WriteAnchorTempFile(ctx, path, runtimerestore.PostgresAnchor{StoreID: store, Schema: schema}); err != nil {
		t.Fatal(err)
	}
	contents := []byte("synthetic transcript")
	hash := fmt.Sprintf("%x", sha256.Sum256(contents))
	filename := hash + ".jsonl.zst"
	archive := filepath.Join(root, "agents", agent, "sessions", "cold", filename)
	if err := os.MkdirAll(filepath.Dir(archive), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(archive, contents, 0600); err != nil {
		t.Fatal(err)
	}
	exec("INSERT INTO $schema.session_transcript_cold_archives VALUES('a','file',$1,$2,$3,NULL),('b','file',$1,$2,$3,NULL)", filename, len(contents), hash)
	exec("INSERT INTO $schema.session_transcript_cold_archive_chunks VALUES('b',0,$1,$2,'invalid',NULL)", filename, len(contents))
	pub, key := testEd25519Pair(t)
	calls := 0
	m := &MigrationHTTPState{PublicKey: pub, GatewayID: "shared-a", Lifecycle: lifecycle, OpenClawDir: root, LookupEnv: lookup,
		FlushLocalState: func(context.Context, string, string, string) (map[string]any, error) {
			calls++
			return map[string]any{"ok": true}, nil
		}}
	send := func(reason string, status int) {
		t.Helper()
		signedTransferCall(t, key)(m, "flush", map[string]any{"migrationId": "mig-1", "slug": "alice", "reason": reason}, status)
	}
	verify := func(want int) {
		t.Helper()
		var count int
		err := db.QueryRow(ctx, "SELECT count(*) FROM "+schema+".session_transcript_cold_archives WHERE storage='sqlite'").Scan(&count)
		if err != nil || count != want {
			t.Fatalf("embedded %d, want %d: %v", count, want, err)
		}
	}
	send("migration-final", 200)
	send("shared-durable-rebuild", 500)
	verify(0) // bad chunk rolls back the earlier single-file update
	exec("UPDATE $schema.session_transcript_cold_archive_chunks SET archive_sha256=$1", hash)
	exec("UPDATE $schema.schema_meta SET agent_id='octogee-bob-coach'")
	send("shared-durable-rebuild", 500)
	verify(0)
	exec("UPDATE $schema.schema_meta SET agent_id=$1", agent)
	exec("UPDATE $schema.openclaw_schema_meta SET store_id='other'")
	send("shared-durable-rebuild", 500)
	verify(0)
	exec("UPDATE $schema.openclaw_schema_meta SET store_id=$1", store)
	send("shared-durable-rebuild", 200)
	verify(2)
	var ok bool
	sql := strings.ReplaceAll(`SELECT a.archive_blob=$1 AND octet_length(b.archive_blob)=0 AND c.archive_blob=$1 FROM $schema.session_transcript_cold_archives a, $schema.session_transcript_cold_archives b, $schema.session_transcript_cold_archive_chunks c WHERE a.session_id='a' AND b.session_id='b'`, "$schema", schema)
	if err := db.QueryRow(ctx, sql, contents).Scan(&ok); err != nil || !ok {
		t.Fatalf("blob mismatch: %v", err)
	}
	if raw, err := os.ReadFile(archive); err != nil || string(raw) != string(contents) {
		t.Fatal("source changed")
	}
	send("shared-durable-rebuild", 200)
	// Builder rebases use the same checkpoint, including stores which
	// predate the separate chunk table.
	exec("DROP TABLE $schema.session_transcript_cold_archive_chunks")
	exec("UPDATE $schema.session_transcript_cold_archives SET storage='file',archive_blob=NULL WHERE session_id='a'")
	lifecycle.Isolated = true
	lifecycle.BuilderSlug = "alice"
	lifecycle.GatewayClass = "isolated"
	if err := os.Rename(path, path+".away"); err != nil {
		t.Fatal(err)
	}
	send("builder-durable-rebuild", 500)
	verify(1)
	if err := os.Rename(path+".away", path); err != nil {
		t.Fatal(err)
	}
	send("builder-durable-rebuild", 200)
	verify(2)
	if calls != 4 {
		t.Fatalf("received %d downstream flushes", calls)
	}
}

func TestColdFileValidation(t *testing.T) {
	root := t.TempDir()
	const agent = "octogee-alice-coach"
	dir := filepath.Join(root, "agents", agent, "sessions", "cold")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	raw := []byte("synthetic")
	hash := fmt.Sprintf("%x", sha256.Sum256(raw))
	name := hash + ".jsonl.zst"
	file := filepath.Join(dir, name)
	if err := os.WriteFile(file, raw, 0600); err != nil {
		t.Fatal(err)
	}
	valid := coldFile{name, int64(len(raw)), hash}
	if got, err := valid.read(root, agent); err != nil || string(got) != string(raw) {
		t.Fatalf("valid cold archive: %v", err)
	}
	for _, bad := range []coldFile{{"../" + name, valid.Size, hash}, {name, valid.Size + 1, hash}, {name, 65 << 20, hash}, {name, valid.Size, "bad"}} {
		if _, err := bad.read(root, agent); err == nil {
			t.Fatalf("accepted %+v", bad)
		}
	}
	if err := os.Link(file, filepath.Join(root, "duplicate")); err != nil {
		t.Fatal(err)
	}
	if _, err := valid.read(root, agent); err == nil {
		t.Fatal("accepted hard-linked file")
	}
	if err := os.Rename(file, file+".orig"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(file+".orig", file); err != nil {
		t.Fatal(err)
	}
	if _, err := valid.read(root, agent); err == nil {
		t.Fatal("accepted symlink")
	}
}

func TestColdTranscriptStoreConfig(t *testing.T) {
	const base = "postgresql://store@db.example.test/agents?application_name=supervisor&sslmode="
	for _, mode := range []string{"verify-full&uselibpqcompat=true", "no-verify", "disable"} {
		cfg, err := coldTranscriptStoreConfig(base + mode)
		if err != nil {
			t.Fatal(err)
		}
		if _, leaked := cfg.RuntimeParams["uselibpqcompat"]; leaked || cfg.RuntimeParams["application_name"] != "supervisor" {
			t.Fatal("unexpected PostgreSQL startup parameters")
		}
		if (cfg.TLSConfig != nil) != (mode != "disable") || len(cfg.Fallbacks) != 0 {
			t.Fatal("unexpected connection fallback")
		}
		if strings.HasPrefix(mode, "verify-full") && (cfg.TLSConfig.InsecureSkipVerify || cfg.TLSConfig.ServerName != "db.example.test") {
			t.Fatal("lost certificate verification")
		}
	}
	for _, mode := range []string{"verify-ca&uselibpqcompat=false", "verify-ca&uselibpqcompat=true&uselibpqcompat=true", "verify-ca&sslmode=disable", "no-verify&ssl=true", "require&broken=%"} {
		if _, err := coldTranscriptStoreConfig(base + mode); err != errColdTranscript {
			t.Fatal("expected a sanitized error on ambiguous or invalid settings")
		}
	}
}
