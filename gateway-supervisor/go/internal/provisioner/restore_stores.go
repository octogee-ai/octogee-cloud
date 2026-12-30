package provisioner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
)

type freshAnchorBroker interface {
	ReadAgentAnchors(context.Context, fleetbroker.ReadAgentAnchorsInput) (fleetbroker.AgentAnchorsResponse, error)
	ReportAgentAnchors(context.Context, fleetbroker.ReportAgentAnchorsInput) error
}
type freshAnchorOps interface {
	runtimerestore.AnchorOps
	TransferTranscripts(context.Context, fleetbroker.AgentAnchor, fleetbroker.AgentAnchor) error
	QueryWithValues(context.Context, runtimerestore.PostgresAnchor, string, ...string) ([]map[string]any, error)
}
type freshStores struct {
	root      string
	authority RestoreAuthority
	ids       []string
	isolated  bool
	broker    freshAnchorBroker
	ops       freshAnchorOps
	current   func() error
	sources   []fleetbroker.AgentAnchor
	previous  map[string]bool
	bound     bool
	initial   []fleetbroker.AgentAnchor
	state     *fleetbroker.GatewayStateAnchor
	aux       []fleetbroker.AuxiliaryAnchor
}

var errFreshStore = errors.New("fresh restore cannot establish exclusive target store custody")

type storeRefusal struct {
	check string
	cause error
}

func (r *storeRefusal) Error() string { return r.cause.Error() }
func (r *storeRefusal) Unwrap() error { return r.cause }

func refused(check string) error { return refusedBy(check, errFreshStore) }

func refusedBy(check string, cause error) error {
	var named *storeRefusal
	if errors.As(cause, &named) {
		return cause
	}
	return &storeRefusal{check: check, cause: cause}
}

var archiveName = regexp.MustCompile(`^[\w.-]+\.jsonl\.(reset|deleted)\.[\w.:-]+$`)

func (s *freshStores) marker() string {
	return filepath.Join(s.root, ".fresh-runtime-restore", fmt.Sprintf("%x", sha256.Sum256([]byte(s.authority.MigrationID))))
}
func (s *freshStores) retainMarker(create bool) error {
	a := s.authority
	path := s.marker()
	if err := runtimerestore.AssertUserStorePath(s.root, path); err != nil {
		return refusedBy("marker-path", err)
	}
	expected := map[string]any{"attemptId": a.AttemptID, "uid": a.UID, "assignmentEpoch": a.AssignmentEpoch, "agents": s.ids}
	raw, err := json.Marshal(expected)
	if err != nil {
		return err
	}
	if create {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return refusedBy("marker-write", err)
		}
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err == nil {
			defer f.Close()
			if _, err = f.Write(raw); err != nil {
				return refusedBy("marker-write", err)
			}
			if err = f.Sync(); err != nil {
				return refusedBy("marker-write", err)
			}
			return nil
		}
		if !errors.Is(err, os.ErrExist) {
			return refusedBy("marker-write", err)
		}
	}
	found, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return refused("marker-missing")
	}
	var stored map[string]json.RawMessage
	if err != nil || json.Unmarshal(found, &stored) != nil {
		return refused("marker-unreadable")
	}
	canonical, err := json.Marshal(stored)
	if err != nil || !bytes.Equal(canonical, raw) {
		return refused("marker-changed")
	}
	return nil
}

func (s *freshStores) local(ctx context.Context) ([]fleetbroker.AgentAnchor, error) {
	count := 0
	for _, id := range s.ids {
		path := runtimerestore.AgentStorePath(s.root, id)
		if err := runtimerestore.AssertUserStorePath(s.root, path); err != nil {
			return nil, refusedBy("store-path", err)
		}
		for _, ext := range []string{"-wal", "-shm", "-journal"} {
			if _, err := os.Lstat(path + ext); !errors.Is(err, os.ErrNotExist) {
				return nil, refused("leftover-store-file")
			}
		}
		if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() {
			count++
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, refused("store-file")
		}
	}
	rows, err := runtimerestore.ReadLocalAgentAnchors(ctx, s.ops, s.root, s.ids)
	if err != nil {
		return nil, refused("local-anchors-unreadable")
	}
	if len(rows) != count {
		return nil, refused("local-anchor-count")
	}
	return rows, nil
}

func fingerprints(id, schema string) []string {
	return []string{fmt.Sprintf("%x", sha256.Sum256([]byte("id:"+id))), fmt.Sprintf("%x", sha256.Sum256([]byte("schema:"+schema)))}
}

const freshStoreMaxConcurrency = 4

func runBounded(ctx context.Context, count int, fn func(context.Context, int) error) error {
	if count <= 0 {
		return nil
	}
	if count == 1 {
		return fn(ctx, 0)
	}
	workCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	workers := min(count, freshStoreMaxConcurrency)
	jobs := make(chan int, count)
	for i := 0; i < count; i++ {
		jobs <- i
	}
	close(jobs)
	var (
		wg       sync.WaitGroup
		errMu    sync.Mutex
		firstErr error
	)
	recordErr := func(err error) {
		if err == nil {
			return
		}
		errMu.Lock()
		if firstErr == nil {
			firstErr = err
			cancel()
		}
		errMu.Unlock()
	}
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				if workCtx.Err() != nil {
					return
				}
				if err := fn(workCtx, idx); err != nil {
					recordErr(err)
					return
				}
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}
	return ctx.Err()
}

func (s *freshStores) verify(ctx context.Context, agents []fleetbroker.AgentAnchor, final bool) error {
	seen := map[string]bool{}
	markSeen := func(id, schema string) error {
		for _, fp := range fingerprints(id, schema) {
			if seen[fp] || s.previous[fp] {
				return errFreshStore
			}
			seen[fp] = true
		}
		return nil
	}
	checkOwner := func(checkCtx context.Context, id, schema string) error {
		rows, err := s.ops.QueryWithValues(checkCtx, runtimerestore.PostgresAnchor{StoreID: id, Schema: schema}, "SELECT current_user = pg_get_userbyid(nspowner) AS own FROM pg_namespace WHERE nspname = $1", schema)
		if err != nil || len(rows) != 1 || rows[0]["own"] != true {
			return errFreshStore
		}
		return nil
	}
	for _, a := range agents {
		if !runtimerestore.IsAgentAnchorValid(a) || markSeen(a.StoreID, a.Schema) != nil {
			return errFreshStore
		}
	}
	if err := runBounded(ctx, len(agents), func(workCtx context.Context, i int) error {
		a := agents[i]
		if err := checkOwner(workCtx, a.StoreID, a.Schema); err != nil {
			return err
		}
		return runtimerestore.VerifyAgentAnchorInPostgres(workCtx, s.ops, a)
	}); err != nil {
		return err
	}
	if !s.isolated {
		return nil
	}
	if err := runtimerestore.AssertUserStorePath(s.root, runtimerestore.LocalStateStorePath(s.root)); err != nil {
		return err
	}
	state, err := runtimerestore.ReadLocalGatewayStateAnchor(ctx, s.ops, s.root)
	if err != nil || state == nil || markSeen(state.StoreID, state.Schema) != nil || final && (s.state == nil || *state != *s.state) {
		return errFreshStore
	}
	if err := checkOwner(ctx, state.StoreID, state.Schema); err != nil {
		return err
	}
	if err := runtimerestore.VerifyGatewayStateAnchorInPostgres(ctx, s.ops, *state); err != nil {
		return err
	}
	aux, err := runtimerestore.ReadLocalAuxiliaryAnchors(ctx, s.ops, s.root)
	if err != nil {
		return err
	}
	for _, a := range aux {
		if err := markSeen(a.StoreID, a.Schema); err != nil {
			return err
		}
	}
	if err := runBounded(ctx, len(aux), func(workCtx context.Context, i int) error {
		a := aux[i]
		if err := checkOwner(workCtx, a.StoreID, a.Schema); err != nil {
			return err
		}
		return runtimerestore.VerifyAuxiliaryAnchorInPostgres(workCtx, s.ops, a)
	}); err != nil {
		return err
	}
	if final {
		for _, a := range s.aux {
			if !slices.Contains(aux, a) {
				return errFreshStore
			}
		}
	}
	s.state, s.aux = state, aux
	return nil
}

func (s *freshStores) scope() *fleetbroker.FreshRuntimeStoreRestore {
	a := s.authority
	return &fleetbroker.FreshRuntimeStoreRestore{MigrationID: a.MigrationID, AssignmentEpoch: a.AssignmentEpoch, AttemptID: a.AttemptID}
}

func (s *freshStores) prepare(ctx context.Context) error {
	a := s.authority
	s.ids = slices.Clone(s.ids)
	slices.Sort(s.ids)
	if !a.FreshRuntimeStores || a.UID == "" || a.AttemptID == "" || a.MigrationID == "" || a.AssignmentEpoch < 1 || !slices.Contains(s.ids, "octogee-"+a.Slug+"-coach") {
		return refused("authority")
	}
	for i, id := range s.ids {
		if !sysconfig.AgentIDBelongsToSlug(id, a.Slug) || i > 0 && s.ids[i-1] == id {
			return refused("roster")
		}
	}
	if err := s.current(); err != nil {
		return refusedBy("custody", err)
	}
	local, err := s.local(ctx)
	if err != nil {
		return err
	}
	if err := s.retainMarker(len(local) == 0); err != nil {
		return err
	}
	observed, err := s.broker.ReadAgentAnchors(ctx, fleetbroker.ReadAgentAnchorsInput{UID: a.UID, Slug: a.Slug, ConfiguredAgentIDs: s.ids, FreshRuntimeStoreRestore: s.scope()})
	if err != nil {
		return refusedBy("read-anchors", err)
	}
	if observed.SourceAnchorFingerprints == nil || observed.Anchors == nil {
		return refused("anchors-incomplete")
	}
	if observed.FreshRuntimeStoreState == "bound" {
		s.bound = true
		slices.SortFunc(observed.Anchors, func(a, b fleetbroker.AgentAnchor) int { return strings.Compare(a.AgentID, b.AgentID) })
		if len(local) != len(s.ids) {
			return refused("bound-store-count")
		}
		if !slices.Equal(local, observed.Anchors) {
			return refused("bound-anchors-changed")
		}
	} else if observed.FreshRuntimeStoreState != "staging" && (observed.FreshRuntimeStoreState != "new" || len(local) != 0) || len(observed.Anchors) != 0 || observed.TranscriptSources == nil {
		return refused("store-state")
	}
	s.previous = map[string]bool{}
	for _, v := range observed.SourceAnchorFingerprints {
		s.previous[v] = true
	}
	s.sources = observed.TranscriptSources
	if len(s.sources) > 0 {
		if len(s.sources) != len(s.ids) {
			return refused("transcript-source-count")
		}
		slices.SortFunc(s.sources, func(a, b fleetbroker.AgentAnchor) int { return strings.Compare(a.AgentID, b.AgentID) })
		for i, row := range s.sources {
			if row.AgentID != s.ids[i] || !runtimerestore.IsAgentAnchorValid(row) {
				return refused("transcript-source-invalid")
			}
			for _, fp := range fingerprints(row.StoreID, row.Schema) {
				if !s.previous[fp] {
					return refused("transcript-source-unknown")
				}
			}
		}
	}
	s.initial = local
	if err := s.verify(ctx, local, false); err != nil {
		return refusedBy("verify-stores", err)
	}
	if err := s.current(); err != nil {
		return refusedBy("custody", err)
	}
	return nil
}

func (s *freshStores) report(ctx context.Context) error {
	if err := s.current(); err != nil {
		return err
	}
	if err := s.retainMarker(false); err != nil {
		return err
	}
	agents, err := s.local(ctx)
	if err != nil || len(agents) != len(s.ids) {
		return errFreshStore
	}
	for _, old := range s.initial {
		if !slices.Contains(agents, old) {
			return errFreshStore
		}
	}
	if err := s.verify(ctx, agents, true); err != nil {
		return err
	}
	// Complete history and archive transfer before changing the broker inventory.
	for i, src := range s.sources {
		if agents[i].AgentID != src.AgentID {
			return errFreshStore
		}
	}
	if len(s.sources) > 0 {
		if err := s.current(); err != nil {
			return err
		}
		if err := runBounded(ctx, len(s.sources), func(workCtx context.Context, i int) error {
			src := s.sources[i]
			dst := agents[i]
			if err := s.ops.TransferTranscripts(workCtx, src, dst); err != nil {
				return err
			}
			return s.publishArchives(workCtx, dst)
		}); err != nil {
			return err
		}
	}
	if err := s.current(); err != nil {
		return err
	}
	latest, err := s.local(ctx)
	if err != nil || !slices.Equal(latest, agents) {
		return errFreshStore
	}
	if err := s.verify(ctx, agents, true); err != nil {
		return err
	}
	if err := s.current(); err != nil {
		return err
	}
	return s.broker.ReportAgentAnchors(ctx, fleetbroker.ReportAgentAnchorsInput{UID: s.authority.UID, Slug: s.authority.Slug, FreshRuntimeStoreRestore: s.scope(), ConfiguredAgentIDs: s.ids, Anchors: agents, State: s.state, Auxiliary: s.aux})
}

type batchArchiveReader interface {
	FetchSessionTranscriptArchives(ctx context.Context, anchor runtimerestore.PostgresAnchor, names []string) (map[string][]byte, error)
}

const archiveQueryBatchSize = 32

func (s *freshStores) publishArchives(ctx context.Context, dst fleetbroker.AgentAnchor) error {
	anchor := runtimerestore.PostgresAnchor{StoreID: dst.StoreID, Schema: dst.Schema}
	rows, err := s.ops.QueryPostgresStore(ctx, anchor, "SELECT archive_name, archive_sha256 FROM $schema.session_transcript_archives")
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		return nil
	}
	type archiveMeta struct {
		name   string
		sha256 string
		path   string
	}
	items := make([]archiveMeta, 0, len(rows))
	names := make([]string, 0, len(rows))
	seen := make(map[string]bool, len(rows))
	for _, row := range rows {
		name, _ := row["archive_name"].(string)
		sha, okSHA := row["archive_sha256"].(string)
		if !archiveName.MatchString(name) || !okSHA || seen[name] {
			return errFreshStore
		}
		seen[name] = true
		path := filepath.Join(s.root, "agents", dst.AgentID, "sessions", name)
		if err := runtimerestore.AssertUserStorePath(s.root, path); err != nil {
			return err
		}
		items = append(items, archiveMeta{name: name, sha256: sha, path: path})
		names = append(names, name)
	}

	var blobs map[string][]byte
	if reader, ok := s.ops.(batchArchiveReader); ok {
		blobs, err = reader.FetchSessionTranscriptArchives(ctx, anchor, names)
		if err != nil {
			return errFreshStore
		}
	} else {
		blobs, err = s.fetchArchiveBlobsBatched(ctx, anchor, names)
		if err != nil {
			return err
		}
	}
	if len(blobs) != len(items) {
		return errFreshStore
	}
	for _, item := range items {
		data, ok := blobs[item.name]
		if !ok || fmt.Sprintf("%x", sha256.Sum256(data)) != item.sha256 {
			return errFreshStore
		}
		if err := publishArchive(item.path, data); err != nil {
			return err
		}
	}
	return nil
}

func (s *freshStores) fetchArchiveBlobsBatched(ctx context.Context, anchor runtimerestore.PostgresAnchor, names []string) (map[string][]byte, error) {
	blobs := make(map[string][]byte, len(names))
	for start := 0; start < len(names); start += archiveQueryBatchSize {
		end := min(start+archiveQueryBatchSize, len(names))
		chunk := names[start:end]
		placeholders := make([]string, len(chunk))
		for i := range chunk {
			placeholders[i] = fmt.Sprintf("$%d", i+1)
		}
		query := "SELECT archive_name, encode(archive_blob,'base64') AS data FROM $schema.session_transcript_archives WHERE archive_name IN (" + strings.Join(placeholders, ",") + ")"
		rows, err := s.ops.QueryWithValues(ctx, anchor, query, chunk...)
		if err != nil || len(rows) != len(chunk) {
			return nil, errFreshStore
		}
		for _, row := range rows {
			name, hasName := row["archive_name"].(string)
			if !hasName && len(chunk) == 1 {
				name = chunk[0]
				hasName = true
			}
			encoded, ok := row["data"].(string)
			if !hasName || !ok {
				return nil, errFreshStore
			}
			data, err := base64.StdEncoding.DecodeString(encoded)
			if err != nil {
				return nil, errFreshStore
			}
			blobs[name] = data
		}
	}
	return blobs, nil
}

func publishArchive(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	stage, err := os.CreateTemp(dir, ".restore-")
	if err != nil {
		return err
	}
	defer os.Remove(stage.Name())
	_, err = stage.Write(data)
	if err := errors.Join(err, stage.Close()); err != nil {
		return err
	}
	if err := os.Link(stage.Name(), path); err != nil {
		if !errors.Is(err, os.ErrExist) {
			return err
		}
		current, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(current, data) {
			return errFreshStore
		}
	}
	return nil
}
