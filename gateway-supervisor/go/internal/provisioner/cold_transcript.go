package provisioner

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"

	"github.com/jackc/pgx/v5"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
)

var coldName = regexp.MustCompile(`^[a-f0-9]{64}\.jsonl\.zst$`)
var errColdTranscript = errors.New("cold transcript checkpoint unavailable")

type coldFile struct {
	Name string
	Size int64
	Hash string
}

func (f coldFile) read(root, agent string) ([]byte, error) {
	if !coldName.MatchString(f.Name) || f.Size < 0 || f.Size > 64<<20 {
		return nil, errColdTranscript
	}
	path := filepath.Join(root, "agents", agent, "sessions", "cold", f.Name)
	if err := runtimerestore.AssertUserStorePath(root, path); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() != f.Size {
		return nil, errColdTranscript
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Nlink != 1 {
		return nil, errColdTranscript
	}
	data := make([]byte, f.Size)
	if _, err := io.ReadFull(file, data); err != nil {
		return nil, err
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != f.Hash {
		return nil, errColdTranscript
	}
	return data, nil
}

// OpenClaw and this supervisor share the Node driver's URL. pgx already
// follows libpq TLS semantics and would send uselibpqcompat to PostgreSQL.
// Match fleet-controller's agentStoreConfig without changing the URL used
// by Node or touching certificate verification settings.
func coldTranscriptStoreConfig(raw string) (*pgx.ConnConfig, error) {
	invalid := errColdTranscript
	if u, err := url.Parse(raw); err == nil && (u.Scheme == "postgres" || u.Scheme == "postgresql") {
		q, err := url.ParseQuery(u.RawQuery)
		if err != nil || len(q["sslmode"]) > 1 || len(q["uselibpqcompat"]) > 1 {
			return nil, invalid
		}
		if q.Has("uselibpqcompat") {
			if q.Get("uselibpqcompat") != "true" {
				return nil, invalid
			}
			q.Del("uselibpqcompat")
		}
		// The GKE and EKS installers also use Node's TLS-only spelling.
		if q.Get("sslmode") == "no-verify" {
			if q.Has("ssl") {
				return nil, invalid
			}
			q.Set("sslmode", "require")
		}
		u.RawQuery = q.Encode()
		raw = u.String()
	}
	cfg, err := pgx.ParseConfig(raw)
	if err != nil {
		return nil, invalid
	}
	return cfg, nil
}

// Embed verified files before the source can be unmounted. Keep the originals
// intact so interrupted rebuilds can still resume on this gateway.
func (m *MigrationHTTPState) checkpointColdTranscripts(ctx context.Context, slug string) error {
	l := m.Lifecycle
	if l == nil || l.LookupEnv == nil || l.mountAnchorOps == nil {
		return errColdTranscript
	}
	root := l.sharedUnmountRoot()
	raw, err := os.ReadFile(l.OpenClawConfig)
	var config map[string]any
	if err != nil || json.Unmarshal(raw, &config) != nil {
		return errColdTranscript
	}
	var ids []string
	for _, id := range runtimerestore.AgentIDsFromConfig(config) {
		if !sysconfig.AgentIDBelongsToSlug(id, slug) {
			continue
		}
		if err := runtimerestore.AssertUserStorePath(root, runtimerestore.AgentStorePath(root, id)); err != nil {
			return err
		}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return errColdTranscript
	}
	anchors, err := runtimerestore.ReadLocalAgentAnchors(ctx, l.mountAnchorOps, root, ids)
	if err != nil {
		return err
	}
	// An unused agent may have no store yet. Never skip a local archive
	// directory containing data when its PostgreSQL identity is unavailable.
	recorded := map[string]bool{}
	for _, a := range anchors {
		recorded[a.AgentID] = true
	}
	for _, id := range ids {
		if recorded[id] {
			continue
		}
		dir := filepath.Join(root, "agents", id, "sessions", "cold")
		if err := runtimerestore.AssertUserStorePath(root, dir); err != nil {
			return err
		}
		entries, err := os.ReadDir(dir)
		if len(entries) != 0 || err != nil && !errors.Is(err, os.ErrNotExist) {
			return errColdTranscript
		}
	}
	if len(anchors) == 0 {
		return nil
	}
	dsn := strings.TrimSpace(l.LookupEnv("OPENCLAW_AGENT_STORE_DSN"))
	if dsn == "" {
		return errColdTranscript
	}
	cfg, err := coldTranscriptStoreConfig(dsn)
	if err != nil {
		return err
	}
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return errColdTranscript
	}
	defer conn.Close(ctx)
	for _, anchor := range anchors {
		if !runtimerestore.IsAgentAnchorValid(anchor) {
			return errColdTranscript
		}
		if err := pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
			return embedColdTranscripts(ctx, tx, root, anchor)
		}); err != nil {
			return errColdTranscript
		}
	}
	return nil
}

func embedColdTranscripts(ctx context.Context, tx pgx.Tx, root string, a fleetbroker.AgentAnchor) error {
	// Same lock as core's writeAgentStore. Recheck the physical and logical
	// identities inside this transaction before writing any transcript bytes.
	hash := sha256.Sum256([]byte(a.StoreID))
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1::bigint)", int64(binary.BigEndian.Uint64(hash[:8]))); err != nil {
		return err
	}
	schema := pgx.Identifier{a.Schema}.Sanitize()
	var store, agent string
	err := tx.QueryRow(ctx, "SELECT s.store_id::text,m.agent_id FROM "+schema+".openclaw_schema_meta s CROSS JOIN "+schema+".schema_meta m WHERE s.store='agent' AND m.meta_key='primary' FOR SHARE").Scan(&store, &agent)
	if err != nil || store != a.StoreID || agent != a.AgentID {
		return errColdTranscript
	}
	archives := schema + ".session_transcript_cold_archives"
	chunks := schema + ".session_transcript_cold_archive_chunks"
	rows, err := tx.Query(ctx, "SELECT session_id,COALESCE(archive_name,''),COALESCE(archive_bytes,0),COALESCE(archive_sha256,'') FROM "+archives+" WHERE storage='file' ORDER BY session_id FOR UPDATE")
	if err != nil {
		return err
	}
	type sessionFile struct {
		session string
		file    coldFile
	}
	files, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (sessionFile, error) {
		var f sessionFile
		err := row.Scan(&f.session, &f.file.Name, &f.file.Size, &f.file.Hash)
		return f, err
	})
	if err != nil || len(files) == 0 {
		return err
	}
	// Before agent schema 37 each archive had one self-contained file.
	var hasChunks bool
	if err := tx.QueryRow(ctx, "SELECT to_regclass($1) IS NOT NULL", chunks).Scan(&hasChunks); err != nil {
		return err
	}
	for _, item := range files {
		var chunked bool
		if hasChunks {
			chunked, err = embedColdChunks(ctx, tx, chunks, item.session, root, agent)
			if err != nil {
				return err
			}
		}
		blob := []byte{}
		if !chunked {
			blob, err = item.file.read(root, agent)
			if err != nil {
				return err
			}
		}
		result, err := tx.Exec(ctx, "UPDATE "+archives+" SET storage='sqlite',archive_blob=$1 WHERE session_id=$2 AND storage='file'", blob, item.session)
		if err != nil || result.RowsAffected() != 1 {
			return errColdTranscript
		}
	}
	return nil
}

func embedColdChunks(ctx context.Context, tx pgx.Tx, table, session, root, agent string) (bool, error) {
	rows, err := tx.Query(ctx, "SELECT chunk_index,archive_name,archive_bytes,archive_sha256 FROM "+table+" WHERE session_id=$1 ORDER BY chunk_index FOR UPDATE", session)
	if err != nil {
		return false, err
	}
	type chunk struct {
		index int64
		file  coldFile
	}
	parts, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (chunk, error) {
		var c chunk
		err := row.Scan(&c.index, &c.file.Name, &c.file.Size, &c.file.Hash)
		return c, err
	})
	if err != nil {
		return false, err
	}
	for _, part := range parts {
		data, err := part.file.read(root, agent)
		if err != nil {
			return false, err
		}
		result, err := tx.Exec(ctx, "UPDATE "+table+" SET archive_blob=$1 WHERE session_id=$2 AND chunk_index=$3", data, session, part.index)
		if err != nil || result.RowsAffected() != 1 {
			return false, errColdTranscript
		}
	}
	return len(parts) > 0, nil
}
