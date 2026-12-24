package store_test

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/apierr"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/config"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/logger"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/store"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/types"
)

type fakePGServer struct {
	mu             sync.Mutex
	schemaVersion  int
	queries        []string
	deletedSources map[string]int64
}

func newFakePGServer(initialSchemaVersion int) *fakePGServer {
	return &fakePGServer{
		schemaVersion:  initialSchemaVersion,
		deletedSources: map[string]int64{},
	}
}

func (s *fakePGServer) dial(_ context.Context, _, _ string) (net.Conn, error) {
	clientConn, serverConn := net.Pipe()
	go s.handleConn(serverConn)
	return clientConn, nil
}

func (s *fakePGServer) recordedQueries() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := make([]string, len(s.queries))
	copy(cp, s.queries)
	return cp
}

func decodeParamString(raw []byte) string {
	return string(raw)
}

func decodeParamInt64(raw []byte, format int16) int64 {
	if format == pgproto3.BinaryFormat && len(raw) == 8 {
		return int64(binary.BigEndian.Uint64(raw))
	}
	v, _ := strconv.ParseInt(string(raw), 10, 64)
	return v
}

func (s *fakePGServer) handleConn(conn net.Conn) {
	defer conn.Close()
	backend := pgproto3.NewBackend(conn, conn)
	msg, err := backend.ReceiveStartupMessage()
	if err != nil {
		return
	}
	if _, isSSL := msg.(*pgproto3.SSLRequest); isSSL {
		if _, err := conn.Write([]byte{'N'}); err != nil {
			return
		}
		if _, err := backend.ReceiveStartupMessage(); err != nil {
			return
		}
	}
	backend.Send(&pgproto3.AuthenticationOk{})
	backend.Send(&pgproto3.ParameterStatus{Name: "server_version", Value: "16.0"})
	backend.Send(&pgproto3.ParameterStatus{Name: "client_encoding", Value: "UTF8"})
	backend.Send(&pgproto3.BackendKeyData{ProcessID: 1, SecretKey: []byte{0, 0, 0, 2}})
	backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	if err := backend.Flush(); err != nil {
		return
	}

	var activeSQL string
	var activeParams [][]byte
	var activeFormats []int16
	stmts := map[string]string{}
	for {
		frontMsg, err := backend.Receive()
		if err != nil {
			return
		}
		switch m := frontMsg.(type) {
		case *pgproto3.Terminate:
			return
		case *pgproto3.Query:
			s.recordSQL(m.String)
			s.replySimpleQuery(backend, m.String)
		case *pgproto3.Parse:
			stmts[m.Name] = m.Query
			activeSQL = m.Query
			s.recordSQL(m.Query)
			backend.Send(&pgproto3.ParseComplete{})
		case *pgproto3.Describe:
			if m.ObjectType == 'S' {
				if q, ok := stmts[m.Name]; ok {
					activeSQL = q
				}
			}
			s.replyDescribe(backend, activeSQL)
		case *pgproto3.Bind:
			if q, ok := stmts[m.PreparedStatement]; ok {
				activeSQL = q
				s.recordSQL(q)
			}
			activeParams = m.Parameters
			activeFormats = m.ParameterFormatCodes
			backend.Send(&pgproto3.BindComplete{})
		case *pgproto3.Execute:
			s.replyExecute(backend, activeSQL, activeParams, activeFormats)
		case *pgproto3.Close:
			backend.Send(&pgproto3.CloseComplete{})
		case *pgproto3.Sync:
			backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
			if err := backend.Flush(); err != nil {
				return
			}
		}
	}
}

func (s *fakePGServer) recordSQL(q string) {
	s.mu.Lock()
	s.queries = append(s.queries, q)
	if strings.Contains(q, `UPDATE "prov"."schema_version" SET version =`) {
		s.schemaVersion = 6
	}
	s.mu.Unlock()
}

func binField(name string, oid uint32, size int16) pgproto3.FieldDescription {
	return pgproto3.FieldDescription{
		Name:         []byte(name),
		DataTypeOID:  oid,
		DataTypeSize: size,
		TypeModifier: -1,
		Format:       pgproto3.BinaryFormat,
	}
}

func int4Bytes(v int32) []byte {
	b := make([]byte, 4)
	binary.BigEndian.PutUint32(b, uint32(v))
	return b
}

func int8Bytes(v int64) []byte {
	b := make([]byte, 8)
	binary.BigEndian.PutUint64(b, uint64(v))
	return b
}

func (s *fakePGServer) fieldsFor(sql string) []pgproto3.FieldDescription {
	switch {
	case strings.Contains(sql, `SELECT version FROM`):
		return []pgproto3.FieldDescription{binField("version", 23, 4)}
	case strings.Contains(sql, `SELECT value FROM`):
		return []pgproto3.FieldDescription{binField("value", 20, 8)}
	case strings.Contains(sql, `SELECT max(version) AS through, count(*) AS count FROM gone`):
		return []pgproto3.FieldDescription{binField("through", 20, 8), binField("count", 20, 8)}
	case strings.Contains(sql, `SELECT (w.state = 'running'`):
		return []pgproto3.FieldDescription{binField("running", 16, 1), binField("source_revision", 20, 8)}
	case strings.Contains(sql, `SELECT resource_version, source_revision, spec FROM`):
		return []pgproto3.FieldDescription{binField("resource_version", 20, 8), binField("source_revision", 20, 8), binField("spec", 3802, -1)}
	case strings.Contains(sql, `SELECT source_revision FROM "prov"."deleted_sources"`):
		return []pgproto3.FieldDescription{binField("source_revision", 20, 8)}
	case strings.Contains(sql, `SELECT pg_advisory_xact_lock`):
		return []pgproto3.FieldDescription{binField("pg_advisory_xact_lock", 2278, 4)}
	default:
		return nil
	}
}

func (s *fakePGServer) replyDescribe(b *pgproto3.Backend, sql string) {
	maxParam := 0
	for n := 1; n <= 9; n++ {
		if strings.Contains(sql, "$"+strconv.Itoa(n)) {
			maxParam = n
		}
	}
	oids := make([]uint32, maxParam)
	b.Send(&pgproto3.ParameterDescription{ParameterOIDs: oids})
	if fields := s.fieldsFor(sql); len(fields) > 0 {
		b.Send(&pgproto3.RowDescription{Fields: fields})
	} else {
		b.Send(&pgproto3.NoData{})
	}
}

func paramFormat(formats []int16, idx int) int16 {
	if len(formats) == 1 {
		return formats[0]
	}
	if idx < len(formats) {
		return formats[idx]
	}
	return pgproto3.TextFormat
}

func (s *fakePGServer) replyExecute(b *pgproto3.Backend, sql string, params [][]byte, formats []int16) {
	switch {
	case strings.Contains(sql, `SELECT version FROM`):
		s.mu.Lock()
		ver := int32(s.schemaVersion)
		s.mu.Unlock()
		b.Send(&pgproto3.DataRow{Values: [][]byte{int4Bytes(ver)}})
		b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
	case strings.Contains(sql, `SELECT value FROM`):
		b.Send(&pgproto3.DataRow{Values: [][]byte{int8Bytes(10)}})
		b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
	case strings.Contains(sql, `SELECT max(version) AS through, count(*) AS count FROM gone`):
		b.Send(&pgproto3.DataRow{Values: [][]byte{nil, int8Bytes(0)}})
		b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
	case strings.Contains(sql, `SELECT (w.state = 'running'`),
		strings.Contains(sql, `SELECT resource_version, source_revision, spec FROM`):
		b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 0")})
	case strings.Contains(sql, `INSERT INTO "prov"."deleted_sources"`):
		if len(params) >= 2 {
			uid := decodeParamString(params[0])
			rev := decodeParamInt64(params[1], paramFormat(formats, 1))
			s.mu.Lock()
			if rev > s.deletedSources[uid] {
				s.deletedSources[uid] = rev
			}
			s.mu.Unlock()
		}
		b.Send(&pgproto3.CommandComplete{CommandTag: []byte("INSERT 0 1")})
	case strings.Contains(sql, `DELETE FROM "prov"."deleted_sources"`):
		s.mu.Lock()
		if strings.Contains(sql, "WHERE uid = $1") && len(params) >= 1 {
			delete(s.deletedSources, decodeParamString(params[0]))
		} else {
			// If PruneChangeLog prunes deleted_sources by deleted_at, clear tombstones to expose stale-write resurrection!
			clear(s.deletedSources)
		}
		s.mu.Unlock()
		b.Send(&pgproto3.CommandComplete{CommandTag: []byte("DELETE 1")})
	case strings.Contains(sql, `SELECT source_revision FROM "prov"."deleted_sources"`):
		uid := ""
		if len(params) >= 1 {
			uid = decodeParamString(params[0])
		}
		s.mu.Lock()
		rev, ok := s.deletedSources[uid]
		s.mu.Unlock()
		if ok {
			b.Send(&pgproto3.DataRow{Values: [][]byte{int8Bytes(rev)}})
			b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
		} else {
			b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 0")})
		}
	case strings.Contains(sql, `SELECT pg_advisory_xact_lock`):
		b.Send(&pgproto3.DataRow{Values: [][]byte{{}}})
		b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
	default:
		b.Send(&pgproto3.CommandComplete{CommandTag: []byte("OK")})
	}
}

func (s *fakePGServer) replySimpleQuery(b *pgproto3.Backend, sql string) {
	if fields := s.fieldsFor(sql); len(fields) > 0 {
		b.Send(&pgproto3.RowDescription{Fields: fields})
		s.replyExecute(b, sql, nil, nil)
	} else {
		b.Send(&pgproto3.CommandComplete{CommandTag: []byte("OK")})
	}
	b.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	_ = b.Flush()
}

func TestMigrateAndPruneChangeLogPreservesDeletedSourceTombstones(t *testing.T) {
	pg := newFakePGServer(5)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	settings := config.DatabaseSettings{
		Host:     "127.0.0.1",
		Port:     5432,
		Database: "testdb",
		User:     "postgres",
		Password: "unused",
		SSLMode:  config.SSLModeDisable,
		PoolMax:  2,
	}
	poolCfg, err := settings.BuildPgxPoolConfig("test")
	if err != nil {
		t.Fatal(err)
	}
	poolCfg.ConnConfig.DialFunc = pg.dial
	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		t.Fatalf("NewWithConfig failed: %v", err)
	}
	db := &store.Database{
		Pool:       pool,
		PoolConfig: poolCfg,
		Settings:   settings,
		Schema:     "prov",
		Log:        logger.NewWithWriters("test", logger.LevelError, io.Discard, io.Discard),
	}
	defer db.Close()

	from, to, err := db.Migrate(ctx)
	if err != nil {
		t.Fatalf("Migrate failed: %v", err)
	}
	if from != 5 || to != 6 {
		t.Fatalf("expected migration v5 -> v6 adding deleted_sources.deleted_at, got from=%d to=%d", from, to)
	}

	provStore := store.NewProvisioningStore(db, time.Second)
	if err := provStore.Delete(ctx, "u-erased", 7); err != nil {
		t.Fatalf("Delete failed: %v", err)
	}
	if _, err := provStore.PruneChangeLog(ctx); err != nil {
		t.Fatalf("PruneChangeLog failed: %v", err)
	}

	joined := strings.Join(pg.recordedQueries(), "\n")
	if !strings.Contains(joined, `ALTER TABLE "prov"."deleted_sources"`) || !strings.Contains(joined, "deleted_at") {
		t.Fatalf("expected migration 6 to add deleted_at on deleted_sources, queries:\n%s", joined)
	}
	if strings.Contains(joined, `DELETE FROM "prov"."deleted_sources" WHERE deleted_at`) {
		t.Fatalf("PruneChangeLog must NOT prune deleted_sources tombstones on the change_log clock, queries:\n%s", joined)
	}

	// Stale/replayed upsert at revision <= 7 after PruneChangeLog MUST still be rejected with 409 stale-source-revision!
	spec := types.UserProvisioningSpec{
		Slug:        "alice",
		DisplayName: types.DisplayName{First: "Alice", Last: "A"},
		Email:       "alice@example.com",
	}
	for _, staleRev := range []int64{6, 7} {
		_, _, err := provStore.Put(ctx, "u-erased", spec, staleRev, nil)
		var apiErr *apierr.APIError
		if !errors.As(err, &apiErr) || apiErr.Status != 409 || apiErr.Code != "stale-source-revision" {
			t.Fatalf("Put at stale revision %d after PruneChangeLog was not rejected with 409 stale-source-revision: %v", staleRev, err)
		}
	}
}
