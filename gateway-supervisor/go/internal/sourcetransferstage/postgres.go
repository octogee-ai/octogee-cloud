// Native PostgreSQL handoff mirrors lib/agent-store-snapshot.ts. Only the
// closed local identity travels. PostgreSQL data stays in its existing schema.
package sourcetransferstage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
)

const anchorSnapshotFile = "database.sqlite"
const anchorManifestFile = "manifest.json"

var errHandoff = errors.New("PostgreSQL handoff does not match the current agent roster")

type handoffManifest struct {
	Version  int `json:"schemaVersion"`
	Database struct {
		Role   string `json:"role"`
		Engine string `json:"engine"`
		fleetbroker.AgentAnchor
	} `json:"database"`
	Artifact struct {
		Path   string `json:"path"`
		SHA256 string `json:"sha256"`
		Size   int64  `json:"sizeBytes"`
	} `json:"artifact"`
}

// PostgresHandoff holds the immutable broker roster for one transfer.
// Current must reread the broker's assignment, claim and agents before
// detaching, and again before any artifacts can leave private staging.
type PostgresHandoff struct {
	Slug    string
	Anchors []fleetbroker.AgentAnchor
	Current func(context.Context) error
	Ops     runtimerestore.AnchorOps

	// FirstActivation refuses files and identities that only an earlier lease
	// could have left behind.
	FirstActivation bool
}

func (h PostgresHandoff) roster() (map[string]fleetbroker.AgentAnchor, error) {
	if h.Current == nil || h.Ops == nil || !identity.IsValidUsername(h.Slug) || len(h.Anchors) == 0 || len(h.Anchors) > 256 {
		return nil, errHandoff
	}
	rows := map[string]fleetbroker.AgentAnchor{}
	ids, schemas := map[string]bool{}, map[string]bool{}
	for _, a := range h.Anchors {
		if !runtimerestore.IsAgentAnchorValid(a) || !agentIDBelongsToSlug(a.AgentID, h.Slug) || rows[a.AgentID].AgentID != "" ||
			ids[a.StoreID] || schemas[a.Schema] {
			return nil, errHandoff
		}
		rows[a.AgentID] = a
		ids[a.StoreID], schemas[a.Schema] = true, true
	}
	return rows, nil
}

func (h PostgresHandoff) verify(ctx context.Context, root, file string, expected fleetbroker.AgentAnchor) error {
	a, err := h.readAnchor(ctx, root, file)
	if err != nil {
		return err
	}
	if !sameAnchor(a, expected) {
		return errHandoff
	}
	return nil
}

func (h PostgresHandoff) readAnchor(ctx context.Context, root, file string) (*runtimerestore.PostgresAnchor, error) {
	if err := runtimerestore.AssertUserStorePath(root, file); err != nil {
		return nil, err
	}
	info, err := os.Lstat(file)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxBytesLimit {
		return nil, errHandoff
	}
	a, err := h.Ops.ReadPostgresAgentAnchor(ctx, file)
	if err != nil {
		return nil, err
	}
	if a == nil {
		return nil, errHandoff
	}
	return a, nil
}

func sameAnchor(a *runtimerestore.PostgresAnchor, expected fleetbroker.AgentAnchor) bool {
	return a.StoreID == expected.StoreID && a.Schema == expected.Schema
}

func handoffFile(root, file string, limit int64) (*os.File, os.FileInfo, error) {
	if err := runtimerestore.AssertUserStorePath(root, file); err != nil {
		return nil, nil, err
	}
	f, err := os.OpenFile(file, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > limit {
		_ = f.Close()
		return nil, nil, errHandoff
	}
	return f, info, nil
}

func copyArtifact(source, src, landing, dst string, limit int64) (codexArtifact, error) {
	in, info, err := handoffFile(source, src, limit)
	if err != nil {
		return codexArtifact{}, err
	}
	defer in.Close()
	if err := runtimerestore.AssertUserStorePath(landing, dst); err != nil {
		return codexArtifact{}, err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0700); err != nil {
		return codexArtifact{}, err
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return codexArtifact{}, err
	}
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(out, hash), io.LimitReader(in, info.Size()+1))
	if err := errors.Join(err, out.Close()); err != nil {
		return codexArtifact{}, err
	}
	after, err := os.Lstat(src)
	if err != nil || !os.SameFile(info, after) || n != info.Size() || n != after.Size() || !info.ModTime().Equal(after.ModTime()) {
		return codexArtifact{}, errHandoff
	}
	return codexArtifact{Size: n, SHA256: hex.EncodeToString(hash.Sum(nil))}, nil
}

func copyAnchor(source, src, landing, dst string, a fleetbroker.AgentAnchor, budget *int64) (handoffManifest, error) {
	var m handoffManifest
	artifact, err := copyArtifact(source, src, landing, dst, *budget)
	if err != nil {
		return m, err
	}
	*budget -= artifact.Size
	m.Version = 1
	m.Database.Role, m.Database.Engine, m.Database.AgentAnchor = "agent", "postgres", a
	m.Artifact.Path, m.Artifact.Size, m.Artifact.SHA256 = anchorSnapshotFile, artifact.Size, artifact.SHA256
	return m, nil
}

func readHandoffManifest(root, path string) (handoffManifest, error) {
	var actual handoffManifest
	f, info, err := handoffFile(root, path, 64*1024)
	if err != nil {
		return actual, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, info.Size()+1))
	if err != nil || int64(len(data)) != info.Size() || json.Unmarshal(data, &actual) != nil {
		return actual, errHandoff
	}
	return actual, nil
}

func writeHandoffManifest(path string, m handoffManifest) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	return errors.Join(json.NewEncoder(f).Encode(m), f.Close())
}

func snapshotRelative(id string) string {
	return filepath.Join("agents", id, "agent", agentSnapshotDirname, "postgres-anchor")
}

func closedAnchor(file string) bool {
	for _, ext := range []string{"-wal", "-journal"} {
		info, err := os.Lstat(file + ext)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil || !info.Mode().IsRegular() || info.Size() != 0 {
			return false
		}
	}
	return true
}

// Export writes only to a fresh private tree. The caller owns its removal
// on failure or after rsync, including if the source changes during detach.
func (h PostgresHandoff) Export(ctx context.Context, root, stage string, sources []TransferSource, detach func(context.Context, []string) error) ([]TransferSource, error) {
	rows, err := h.roster()
	if err != nil || detach == nil {
		return nil, errHandoff
	}
	if _, _, err := AdmitSourceTree(root, h.Slug, sources); err != nil {
		return nil, err
	}
	stores, err := findPortableAgentStores(sources)
	if err != nil || len(stores) != len(rows) {
		return nil, errHandoff
	}
	ids := make([]string, 0, len(rows))
	for _, st := range stores {
		a, ok := rows[st.AgentID]
		file := filepath.Join(st.SourceAgentDir, agentStoreBasename)
		if !ok || file != runtimerestore.AgentStorePath(root, st.AgentID) {
			return nil, errHandoff
		}
		if err := h.verify(ctx, root, file, a); err != nil {
			return nil, err
		}
		ids = append(ids, st.AgentID)
	}
	if err := h.Current(ctx); err != nil {
		return nil, err
	}
	if err := detach(ctx, slices.Clone(ids)); err != nil {
		return nil, err
	}
	if err := h.Current(ctx); err != nil {
		return nil, err
	}
	out := make([]TransferSource, 0, len(rows))
	left := int64(maxBytesLimit)
	for _, id := range ids {
		file := runtimerestore.AgentStorePath(root, id)
		if !closedAnchor(file) {
			return nil, errHandoff
		}
		rel := snapshotRelative(id)
		dir := filepath.Join(stage, rel)
		dest := filepath.Join(dir, anchorSnapshotFile)
		manifest, err := copyAnchor(root, file, stage, dest, rows[id], &left)
		if err != nil {
			return nil, err
		}
		if err := h.verify(ctx, stage, dest, rows[id]); err != nil {
			return nil, err
		}
		if !closedAnchor(file) {
			return nil, errHandoff
		}
		if err := writeHandoffManifest(filepath.Join(dir, anchorManifestFile), manifest); err != nil {
			return nil, err
		}
		out = append(out, TransferSource{Cwd: stage, Path: filepath.Dir(rel)})
	}
	if err := h.Current(ctx); err != nil {
		return nil, err
	}
	return out, nil
}

// Prepare verifies one snapshot per broker-authorized agent and restores
// only into a private landing tree. Publication remains a separate step.
func (h PostgresHandoff) Prepare(ctx context.Context, stage, landing string) error {
	rows, err := h.roster()
	if err != nil {
		return err
	}
	if err := h.Current(ctx); err != nil {
		return err
	}
	expected := map[string]bool{}
	for id := range rows {
		expected[filepath.Dir(filepath.Join(stage, snapshotRelative(id)))] = true
	}
	err = filepath.WalkDir(stage, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && !d.Type().IsRegular() || d.Name() == agentStoreBasename || strings.HasPrefix(d.Name(), agentStoreBasename+"-") {
			return errHandoff
		}
		if !d.IsDir() && isSqliteStorePath(d.Name()) {
			rel, err := filepath.Rel(stage, path)
			if err != nil {
				return err
			}
			parts := strings.Split(rel, string(filepath.Separator))
			if len(parts) > 1 && parts[0] == "agents" && !isCodexDatabase(filepath.ToSlash(rel)) {
				if _, ok := rows[parts[1]]; !ok || rel != filepath.Join(snapshotRelative(parts[1]), anchorSnapshotFile) {
					return errHandoff
				}
			}
		}
		if d.Name() == agentSnapshotDirname {
			if !expected[path] || !d.IsDir() {
				return errHandoff
			}
			delete(expected, path)
			entries, err := os.ReadDir(path)
			if err != nil || len(entries) != 1 || entries[0].Name() != "postgres-anchor" || !entries[0].IsDir() {
				return errHandoff
			}
			files, err := os.ReadDir(filepath.Join(path, "postgres-anchor"))
			if err != nil || len(files) != 2 {
				return errHandoff
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if len(expected) != 0 {
		return errHandoff
	}
	left := int64(maxBytesLimit)
	for id, a := range rows {
		dir := filepath.Join(stage, snapshotRelative(id))
		actual, err := readHandoffManifest(stage, filepath.Join(dir, anchorManifestFile))
		if err != nil {
			return err
		}
		dest := runtimerestore.AgentStorePath(landing, id)
		manifest, err := copyAnchor(stage, filepath.Join(dir, anchorSnapshotFile), landing, dest, a, &left)
		if err != nil {
			return err
		}
		if actual != manifest {
			return errHandoff
		}
		if err := h.verify(ctx, landing, dest, a); err != nil {
			return err
		}
	}
	return h.Current(ctx)
}

// VerifyRetainedAgent checks the detached local identity without exporting
// or opening it for writes. The full incoming roster is broker-authorized.
func (h PostgresHandoff) VerifyRetainedAgent(ctx context.Context, root, landing, id string) error {
	_, err := h.VerifyRetainedAgentReason(ctx, root, landing, id)
	return err
}

// VerifyRetainedAgentReason performs VerifyRetainedAgent and returns a bounded
// static reason tag when verification refuses an existing agent directory, or
// SupersededIdentity without an error when it accepts one.
func (h PostgresHandoff) VerifyRetainedAgentReason(ctx context.Context, root, landing, id string) (string, error) {
	rows, err := h.roster()
	if err != nil || rows[id].AgentID != id || id == "" {
		return "roster", errHandoff
	}
	sources := []TransferSource{{Cwd: root, Path: filepath.Join("agents", id)}}
	if _, _, err := AdmitSourceTree(root, h.Slug, sources); err != nil {
		return "source-tree", err
	}
	// Neither an intact local identity nor a prelaunch backup can replace
	// the broker-matched identity from this transfer's private landing.
	if err := h.verifyStandaloneAnchor(ctx, landing, runtimerestore.AgentStorePath(landing, id), rows[id]); err != nil {
		return "landing-anchor", err
	}
	stores, err := findPortableAgentStores(sources)
	file := runtimerestore.AgentStorePath(root, id)
	if err == nil && len(stores) == 0 {
		return h.verifyDetachedAgent(ctx, root, rows[id])
	}
	if err != nil || len(stores) != 1 || stores[0].AgentID != id || filepath.Join(stores[0].SourceAgentDir, agentStoreBasename) != file || !closedAnchor(file) {
		return "stores", errHandoff
	}
	if err := h.verify(ctx, root, file, rows[id]); err != nil {
		return "store-verify", err
	}
	return "", nil
}

func (h PostgresHandoff) verifyStandaloneAnchor(ctx context.Context, root, file string, expected fleetbroker.AgentAnchor) error {
	a, err := h.readStandaloneAnchor(ctx, root, file)
	if err != nil {
		return err
	}
	if !sameAnchor(a, expected) {
		return errHandoff
	}
	return nil
}

func (h PostgresHandoff) readStandaloneAnchor(ctx context.Context, root, file string) (*runtimerestore.PostgresAnchor, error) {
	if err := runtimerestore.AssertUserStorePath(root, file); err != nil {
		return nil, err
	}
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if _, err := os.Lstat(file + suffix); !errors.Is(err, os.ErrNotExist) {
			return nil, errHandoff
		}
	}
	return h.readAnchor(ctx, root, file)
}

func isDetachedDoctorBackupPath(agent, path string, entry fs.DirEntry) (inBackupDir bool, isBackupFile bool) {
	parent := filepath.Dir(path)
	if parent == agent {
		if entry.IsDir() {
			return isAgentDoctorMigrationBackupDir(entry.Name()), false
		}
		return false, isAgentDoctorMigrationBackupFile(entry.Name())
	}
	if !entry.IsDir() && filepath.Dir(parent) == agent && isAgentDoctorMigrationBackupDir(filepath.Base(parent)) {
		return true, false
	}
	return false, false
}

func isAllowedDetachedDir(dir, agent, sessions, codexHome, path string, inSessions, inCodexHome, inBackupDir bool) bool {
	return path == dir || path == agent || path == sessions || path == codexHome || inSessions || inCodexHome || inBackupDir
}

// UnrecognizedAgentFileError carries a bounded Kind, never the file's name.
type UnrecognizedAgentFileError struct {
	Kind string
	Err  error
}

func (e *UnrecognizedAgentFileError) Error() string { return e.Err.Error() }
func (e *UnrecognizedAgentFileError) Unwrap() error { return e.Err }

func unrecognizedAgentFileKind(name string) string {
	switch {
	case strings.HasPrefix(name, agentStoreBasename+"."):
		return "store"
	case strings.HasPrefix(name, "auth"):
		return "auth"
	case strings.HasPrefix(name, "models.json."):
		return "models"
	}
	return "other"
}

// SupersededIdentity is the reason returned without an error when every held
// identity of a retained agent differs from the broker's current one.
const SupersededIdentity = "held-superseded"

type detachedAgent struct {
	needsHeldAnchor  bool
	unrecognizedFile string
}

func inspectDetachedAgent(ctx context.Context, root, agentID string) (detachedAgent, string, error) {
	dir := filepath.Join(root, "agents", agentID)
	agent := filepath.Join(dir, "agent")
	sessions := filepath.Join(dir, "sessions")
	codexHome := filepath.Join(agent, "codex-home")
	if info, err := os.Lstat(agent); err != nil || !info.IsDir() {
		return detachedAgent{}, "detached-agent-dir", errHandoff
	}
	var found detachedAgent
	failReason := ""
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			failReason = "detached-meta"
			return err
		}
		if err := ctx.Err(); err != nil {
			failReason = "detached-meta"
			return err
		}
		inCodexHome := strings.HasPrefix(path, codexHome+string(filepath.Separator))
		inBackupDir, isBackupFile := isDetachedDoctorBackupPath(agent, path, entry)
		inAuxDir := inCodexHome || inBackupDir
		if inAuxDir || isBackupFile {
			found.needsHeldAnchor = true
		}
		name := strings.ToLower(entry.Name())
		if !inAuxDir && (strings.HasSuffix(name, ".sqlite") || strings.Contains(name, ".sqlite-")) {
			failReason = "detached-sqlite"
			return errHandoff
		}
		if inAuxDir && (name == agentStoreBasename || strings.HasPrefix(name, agentStoreBasename+"-")) {
			failReason = "detached-sqlite"
			return errHandoff
		}
		inSessions := strings.HasPrefix(path, sessions+string(filepath.Separator))
		// Prelaunch creates an empty sessions directory even with only
		// generated files. Any child, including an empty subdirectory,
		// still requires an unambiguous held identity.
		if inSessions {
			found.needsHeldAnchor = true
		}
		if entry.IsDir() {
			if !isAllowedDetachedDir(dir, agent, sessions, codexHome, path, inSessions, inCodexHome, inBackupDir) {
				failReason = "detached-dir"
				return errHandoff
			}
			return nil
		}
		if !inSessions && !inAuxDir && !isBackupFile && (filepath.Dir(path) != agent || !runtimerestore.IsGeneratedAgentFile(entry.Name())) {
			found.needsHeldAnchor = true
			if found.unrecognizedFile == "" {
				found.unrecognizedFile = unrecognizedAgentFileKind(name)
			}
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Nlink != 1 {
			failReason = "detached-meta"
			return errHandoff
		}
		return nil
	})
	if err != nil {
		return detachedAgent{}, failReason, err
	}
	return found, "", nil
}

// InspectOrphanedDetachedAgent validates a single owner agent directory using the
// same strict tree, portable-store, and detached-agent checks as PostgresHandoff.
// It returns needsHeldAnchor=true only when no SQLite agent store exists on disk
// and the directory holds non-empty detached state requiring a held anchor.
func InspectOrphanedDetachedAgent(ctx context.Context, root, slug, agentID string) (bool, string, error) {
	if !identity.IsValidUsername(slug) || agentID == "" || agentID == "." || agentID == ".." || filepath.Base(agentID) != agentID || strings.Contains(agentID, string(filepath.Separator)) {
		return false, "detached-agent-dir", errHandoff
	}
	sources := []TransferSource{{Cwd: root, Path: filepath.Join("agents", agentID)}}
	if _, _, err := AdmitSourceTree(root, slug, sources); err != nil {
		return false, "source-tree", err
	}
	stores, err := findPortableAgentStores(sources)
	if err != nil {
		return false, "stores", err
	}
	if len(stores) != 0 {
		return false, "stores", errHandoff
	}
	found, reason, err := inspectDetachedAgent(ctx, root, agentID)
	if err == nil && found.unrecognizedFile != "" {
		return false, "detached-file", errHandoff
	}
	return found.needsHeldAnchor, reason, err
}

func (h PostgresHandoff) verifyDetachedAgent(ctx context.Context, root string, expected fleetbroker.AgentAnchor) (string, error) {
	found, failReason, err := inspectDetachedAgent(ctx, root, expected.AgentID)
	if err != nil {
		return failReason, err
	}
	if h.FirstActivation && found.unrecognizedFile != "" {
		return "detached-file", &UnrecognizedAgentFileError{Kind: found.unrecognizedFile, Err: errHandoff}
	}
	if !found.needsHeldAnchor {
		return "", nil
	}
	reason, err := h.verifyHeldAnchor(ctx, root, expected)
	if err != nil && found.unrecognizedFile != "" {
		err = &UnrecognizedAgentFileError{Kind: found.unrecognizedFile, Err: err}
	}
	return reason, err
}

// preservePrelaunchAgentAnchors creates held-[a-zA-Z0-9]{6} directories;
// earlier Go builds used os.MkdirTemp(archiveRoot, "held-"), which emits
// held-[0-9]{1,10}. Match both formats while still validating every anchor.
var prelaunchArchive = regexp.MustCompile(`^held-([a-zA-Z0-9]{6}|[0-9]{1,10})$`)

// preservePrelaunchAgentAnchors moves closed identities into mkdtemp directories.
// A Shared rebuild gives every agent a new store, so a computer parked before it
// holds only superseded identities. The publication journal archives that agent's
// files. Never choose by age or restore anything from the archive.
func (h PostgresHandoff) verifyHeldAnchor(ctx context.Context, root string, expected fleetbroker.AgentAnchor) (string, error) {
	base := filepath.Join(root, ".octogee-prelaunch-anchors")
	if err := runtimerestore.AssertUserStorePath(root, base); err != nil {
		return "held-dir", err
	}
	entries, err := os.ReadDir(base)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "held-dir-missing", err
		}
		return "held-dir", err
	}
	matched, superseded := false, false
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return "held-dir", err
		}
		if !entry.IsDir() || !prelaunchArchive.MatchString(entry.Name()) {
			continue
		}
		file := filepath.Join(base, entry.Name(), expected.AgentID+".sqlite")
		if _, err := os.Lstat(file); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return "held-dir", err
		}
		anchor, err := h.readStandaloneAnchor(ctx, root, file)
		if err != nil {
			return "held-invalid", err
		}
		if sameAnchor(anchor, expected) {
			matched = true
		} else {
			superseded = true
		}
	}
	switch {
	case matched:
		return "", nil
	case superseded && h.FirstActivation:
		return "held-mismatch", errHandoff
	case superseded:
		return SupersededIdentity, nil
	}
	return "held-missing", errHandoff
}
