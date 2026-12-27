package sourcetransferstage

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/atomicfile"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/jstext"
)

const (
	defaultOpenClawRoot    = "/home/node/.openclaw"
	maxStoresLimit         = 2
	maxBytesLimit          = 256 * 1024 * 1024
	maxFilesLimit          = 16384
	minHeadroomBytes       = 4096 * 1024 * 1024
	maxConfigFileBytes     = 1024 * 1024
	maxActivationBytes     = 256 * 1024 * 1024
	agentStoreBasename     = "openclaw-agent.sqlite"
	agentSnapshotDirname   = ".octogee-snapshot"
	codexSnapshotsDir      = ".octogee-codex-snapshots"
	codexBudget            = 5 * time.Second
	codexMaxBytes          = 64 * 1024 * 1024
	codexMaxTotalBytes     = 128 * 1024 * 1024
	codexMaxStores         = 32
	migrationTLSServerName = "octogee-migration"
	opensslBin             = "/usr/bin/openssl"
)

var (
	scratchRe               = regexp.MustCompile(`^/tmp/octogee-source-transfer-[A-Za-z0-9_-]+$`)
	transferIdentityRe      = regexp.MustCompile(`^[A-Za-z0-9_-]{1,200}$`)
	certPemRe               = regexp.MustCompile(`^-----BEGIN CERTIFICATE-----\n[A-Za-z0-9+/=\n]+-----END CERTIFICATE-----\n?$`)
	uuidRe                  = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	codexDBBaseRe           = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,100}\.sqlite$`)
	sqliteSidecarSuffixRe   = regexp.MustCompile(`(?i)-(?:wal|shm|journal)$`)
	sqliteLockShapeRe       = regexp.MustCompile(`(?i)\.sqlite\.(?:generation-lock|generation-writer|reindex-lock)\.sqlite$`)
	sqliteTempShapeRe       = regexp.MustCompile(`(?i)\.sqlite\.(?:backup|memory-reindex|tmp)-([0-9a-f-]{36})$`)
	doctorBackupDirRe       = regexp.MustCompile(`(?i)\.sqlite\.(?:pre-startup-migration-([0-9a-f-]{36})\.postgres|auth-profile-migration-([0-9a-f-]{36}))\.bak$`)
	agentDoctorBackupFileRe = regexp.MustCompile(`(?i)^openclaw-agent\.sqlite\.(?:pre-startup-migration-(?:restart-recovery-)?([0-9a-f-]{36})(?:\.scoped)?|auth-profile-migration-([0-9a-f-]{36}))\.bak$`)
	hex16Re                 = regexp.MustCompile(`^[0-9a-f]{16}$`)
	nodeErrorExtractRe      = regexp.MustCompile(`(?:^|\n)(?:\w*Error)(?: \[[^\]]+\])?: ([^\n]+)`)
	requestFieldNames       = []string{"version", "executionId", "operationId", "claimStartedAt", "migrationId", "uid", "slug", "sourceGatewayId", "sourcePodUid", "assignmentEpoch", "mode", "includeActivationManifest", "targetHost", "targetPort", "targetCertificatePem", "transferUser", "transferKey", "resourceAdmission"}
	transferIdentityFields  = []string{"executionId", "operationId", "migrationId", "uid", "sourceGatewayId", "sourcePodUid", "transferUser"}
	sqliteCarryExcludeArgs  = []string{
		"--exclude=*.sqlite-wal",
		"--exclude=*.sqlite-shm",
		"--exclude=*.sqlite.reindex-lock.sqlite*",
		"--exclude=*.sqlite.generation-lock.sqlite*",
		"--exclude=*.sqlite.generation-writer.sqlite*",
		"--exclude=*.sqlite.memory-reindex-????????-????-????-????-????????????*",
		"--exclude=*.sqlite.backup-????????-????-????-????-????????????*",
		"--exclude=*.sqlite.tmp-????????-????-????-????-????????????*",
		"--exclude=*.sqlite.pre-startup-migration-????????-????-????-????-????????????*",
	}
	codexStoreExcludeArgs = []string{
		"--exclude=/agents/*/agent/codex-home/*.sqlite",
		"--exclude=/agents/*/agent/codex-home/*.sqlite-wal",
		"--exclude=/agents/*/agent/codex-home/*.sqlite-shm",
		"--exclude=/agents/*/agent/codex-home/*.sqlite-journal",
	}
	codexTempExcludeArgs = []string{
		"--exclude=/agents/*/agent/codex-home/tmp",
		"--exclude=/agents/*/agent/codex-home/.tmp",
	}
	gitMetadataLockFilterArgs = []string{
		"--filter=H /git-metadata/*/workspace.git/**.lock",
		"--filter=H /git-metadata/*/projects/*.git/**.lock",
	}
)

const codexWorkerScript = `
import { DatabaseSync, backup } from 'node:sqlite';
import { createHash } from 'node:crypto';
import { createReadStream } from 'node:fs';
import { chmod, stat } from 'node:fs/promises';
const [source, target, max] = process.argv.slice(1);
const limit = Number(max);
if ((await stat(source)).size > limit) throw Error('database exceeds optional byte budget');
const db = new DatabaseSync(source, { readOnly: true });
try {
  db.exec('PRAGMA busy_timeout=100');
  const pageSize = Number(db.prepare('PRAGMA page_size').get().page_size);
  if (Number(db.prepare('PRAGMA page_count').get().page_count) * pageSize > limit) throw Error('database exceeds optional byte budget');
  if (target) await backup(db, target, { progress: ({ totalPages }) => {
    if (totalPages * pageSize > limit) throw Error('database exceeds optional byte budget');
  }});
} finally { db.close(); }
const file = target || source;
const verify = new DatabaseSync(file, { readOnly: true });
try {
  verify.exec('PRAGMA busy_timeout=100');
  if (verify.prepare('PRAGMA quick_check(1)').get().quick_check !== 'ok') throw Error('optional database integrity check failed');
} finally { verify.close(); }
const size = (await stat(file)).size;
if (size > limit) throw Error('database exceeds optional byte budget');
if (target) await chmod(target, 0o600);
const hash = createHash('sha256');
for await (const chunk of createReadStream(file)) hash.update(chunk);
process.stdout.write(JSON.stringify({ sha256: hash.digest('hex'), size }));
`

const postgresAnchorCheckScript = `
import { existsSync } from 'node:fs';
import { DatabaseSync } from 'node:sqlite';
const file = process.argv[1];
if (!existsSync(file)) { process.stdout.write('false'); process.exit(0); }
const db = new DatabaseSync(file, { readOnly: true });
try {
  const present = db.prepare("SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'openclaw_engine_anchor'").get();
  if (!present) { process.stdout.write('false'); process.exit(0); }
  const rows = db.prepare("SELECT store_id, engine, schema FROM openclaw_engine_anchor").all();
  const row = rows[0];
  if (rows.length !== 1 || row?.engine !== 'postgres' || typeof row.store_id !== 'string' ||
      !/^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/u.test(row.store_id) ||
      typeof row.schema !== 'string' || !/^[a-z_][a-z0-9_]{0,62}$/u.test(row.schema)) {
    throw new Error('Invalid PostgreSQL agent anchor: ' + file);
  }
  process.stdout.write('true');
} finally { db.close(); }
`

type TransferSource struct {
	Cwd  string
	Path string
}

type SourceTransferRequest struct {
	Version                   int
	ExecutionID               string
	OperationID               string
	ClaimStartedAt            int64
	MigrationID               string
	UID                       string
	Slug                      string
	SourceGatewayID           string
	SourcePodUID              string
	AssignmentEpoch           int64
	Mode                      string
	IncludeActivationManifest bool
	TargetHost                string
	TargetPort                int
	TargetCertificatePem      string
	TransferUser              string
	TransferKey               string
}

type PortableAgentStore struct {
	AgentID        string
	AgentDir       string
	SourceAgentDir string
}

type StageOptions struct {
	CheckPostgresAnchor func(ctx context.Context, file string) (bool, error)
	ExportCodexSnapshot func(ctx context.Context, source, target string, maxBytes int64) (codexArtifact, error)
	Log                 func(string)
}

type codexArtifact struct {
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

func safePositiveInt(v any) (int64, bool) {
	n, ok := v.(float64)
	if !ok || n < 1 || n != float64(int64(n)) || n > 9007199254740991 {
		return 0, false
	}
	return int64(n), true
}

func safeNonNegInt(v any) (int64, bool) {
	n, ok := v.(float64)
	if !ok || n < 0 || n != float64(int64(n)) || n > 9007199254740991 {
		return 0, false
	}
	return int64(n), true
}

func isMigrationCertificatePem(v any) (string, bool) {
	s, ok := v.(string)
	if !ok || len(s) > 8192 || !certPemRe.MatchString(s) {
		return "", false
	}
	return s, true
}

func validateResourceAdmission(v any) error {
	m, ok := v.(map[string]any)
	if !ok || m == nil {
		return errors.New("missing resource admission")
	}
	keys := []string{"observedAt", "sourceMemoryMax", "sourceMemoryCurrent"}
	if len(m) != len(keys) {
		return errors.New("invalid resource admission")
	}
	vals := make(map[string]int64, len(keys))
	for _, k := range keys {
		n, ok := safeNonNegInt(m[k])
		if !ok {
			return errors.New("invalid resource admission")
		}
		vals[k] = n
	}
	if vals["sourceMemoryMax"]-vals["sourceMemoryCurrent"] < minHeadroomBytes {
		return errors.New("insufficient source headroom")
	}
	return nil
}

func ParseSourceTransferRequest(raw []byte, executionID, podUID string) (SourceTransferRequest, error) {
	var parsed any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return SourceTransferRequest{}, errors.New("invalid transfer request")
	}
	r, ok := parsed.(map[string]any)
	if !ok || r == nil {
		return SourceTransferRequest{}, errors.New("invalid transfer request")
	}
	if len(r) != len(requestFieldNames) {
		return SourceTransferRequest{}, errors.New("invalid transfer fields")
	}
	for _, k := range requestFieldNames {
		if _, exists := r[k]; !exists {
			return SourceTransferRequest{}, errors.New("invalid transfer fields")
		}
	}
	for _, k := range transferIdentityFields {
		s, ok := r[k].(string)
		if !ok || !transferIdentityRe.MatchString(s) {
			return SourceTransferRequest{}, errors.New("invalid transfer identity")
		}
	}
	claimStartedAt, ok := safePositiveInt(r["claimStartedAt"])
	if !ok {
		return SourceTransferRequest{}, errors.New("invalid transfer epoch")
	}
	assignmentEpoch, ok := safePositiveInt(r["assignmentEpoch"])
	if !ok {
		return SourceTransferRequest{}, errors.New("invalid transfer epoch")
	}
	slug, _ := r["slug"].(string)
	sourceGatewayID, _ := r["sourceGatewayId"].(string)
	if !identity.IsValidUsername(slug) || !strings.HasPrefix(sourceGatewayID, "shared-") {
		return SourceTransferRequest{}, errors.New("invalid source identity")
	}
	includeManifest, ok := r["includeActivationManifest"].(bool)
	if !ok {
		return SourceTransferRequest{}, errors.New("invalid transfer target")
	}
	targetHost, ok := r["targetHost"].(string)
	if !ok || net.ParseIP(targetHost) == nil {
		return SourceTransferRequest{}, errors.New("invalid transfer target")
	}
	portVal, ok := safePositiveInt(r["targetPort"])
	if !ok || portVal < 1 || portVal > 65535 {
		return SourceTransferRequest{}, errors.New("invalid transfer target")
	}
	certPem, ok := isMigrationCertificatePem(r["targetCertificatePem"])
	if !ok {
		return SourceTransferRequest{}, errors.New("invalid transfer target")
	}
	transferKey, ok := r["transferKey"].(string)
	if !ok || len(transferKey) < 1 || len(transferKey) > 4096 || strings.ContainsAny(transferKey, "\r\n\x00") {
		return SourceTransferRequest{}, errors.New("invalid transfer credential")
	}
	if err := validateResourceAdmission(r["resourceAdmission"]); err != nil {
		return SourceTransferRequest{}, err
	}
	ver, ok := safePositiveInt(r["version"])
	mode, _ := r["mode"].(string)
	reqExecID, _ := r["executionId"].(string)
	reqPodUID, _ := r["sourcePodUid"].(string)
	if !ok || ver != 1 || mode != "final" || reqExecID != executionID || reqPodUID != podUID {
		return SourceTransferRequest{}, errors.New("transfer authority mismatch")
	}
	return SourceTransferRequest{
		Version:                   1,
		ExecutionID:               reqExecID,
		OperationID:               r["operationId"].(string),
		ClaimStartedAt:            claimStartedAt,
		MigrationID:               r["migrationId"].(string),
		UID:                       r["uid"].(string),
		Slug:                      slug,
		SourceGatewayID:           sourceGatewayID,
		SourcePodUID:              reqPodUID,
		AssignmentEpoch:           assignmentEpoch,
		Mode:                      mode,
		IncludeActivationManifest: includeManifest,
		TargetHost:                targetHost,
		TargetPort:                int(portVal),
		TargetCertificatePem:      certPem,
		TransferUser:              r["transferUser"].(string),
		TransferKey:               transferKey,
	}, nil
}

func agentIDBelongsToSlug(agentID, slug string) bool {
	parsed := identity.ParseAgentID(agentID)
	return parsed.Kind != identity.AgentKindUnknown && parsed.Username == slug
}

func SharedMigrationAgentIDs(stateDir, slug string) ([]string, error) {
	if !identity.IsValidUsername(slug) {
		return nil, errors.New("invalid user slug")
	}
	ids := map[string]struct{}{
		"octogee-" + slug + "-coach": {},
	}
	dir := filepath.Join(stateDir, "agents")
	info, err := os.Lstat(dir)
	if err == nil {
		if !info.IsDir() {
			return nil, errors.New("agent root is not a directory")
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			if !agentIDBelongsToSlug(entry.Name(), slug) {
				continue
			}
			entryInfo, lerr := os.Lstat(filepath.Join(dir, entry.Name()))
			if lerr != nil {
				return nil, lerr
			}
			if !entryInfo.IsDir() {
				return nil, errors.New("owned agent state is not a directory")
			}
			ids[entry.Name()] = struct{}{}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	out := make([]string, 0, len(ids))
	for id := range ids {
		out = append(out, id)
	}
	sort.Strings(out)
	return out, nil
}

func userFileStatePaths(root, slug string) ([]TransferSource, error) {
	if !identity.IsValidUsername(slug) {
		return nil, errors.New("Invalid user slug")
	}
	var out []TransferSource
	for _, dir := range []string{"customers", "git-metadata", "customer-keys"} {
		rel := filepath.Join(dir, slug)
		info, err := os.Lstat(filepath.Join(root, rel))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, err
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("User state is not a directory: %s", rel)
		}
		out = append(out, TransferSource{Cwd: root, Path: rel})
	}
	return out, nil
}

func SourcesForPushMode(sources []TransferSource, slug, mode string) []TransferSource {
	key := filepath.Join("customer-keys", slug)
	if mode == "keys" {
		var out []TransferSource
		for _, s := range sources {
			if s.Path == key {
				out = append(out, s)
			}
		}
		return out
	}
	if mode == "pre" || mode == "final" {
		var out []TransferSource
		for _, s := range sources {
			if s.Path != key {
				out = append(out, s)
			}
		}
		return out
	}
	return append([]TransferSource(nil), sources...)
}

func SharedMigrationExportPaths(root, slug string) ([]TransferSource, error) {
	agentIDs, err := SharedMigrationAgentIDs(root, slug)
	if err != nil {
		return nil, err
	}
	var candidates []TransferSource
	for _, id := range agentIDs {
		candidates = append(candidates, TransferSource{Cwd: root, Path: filepath.Join("agents", id)})
	}
	filePaths, err := userFileStatePaths(root, slug)
	if err != nil {
		return nil, err
	}
	candidates = append(candidates, filePaths...)

	var result []TransferSource
	for _, src := range candidates {
		if _, err := os.Lstat(filepath.Join(src.Cwd, src.Path)); err == nil {
			result = append(result, src)
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	return result, nil
}

func isCodexTemporaryDirectory(rel string) bool {
	parts := strings.Split(rel, "/")
	return len(parts) == 5 && parts[0] == "agents" && parts[1] != "" &&
		parts[2] == "agent" && parts[3] == "codex-home" &&
		(parts[4] == "tmp" || parts[4] == ".tmp")
}

func isCodexDatabase(rel string) bool {
	parts := strings.Split(rel, "/")
	return len(parts) == 5 && parts[0] == "agents" && parts[1] != "" &&
		parts[2] == "agent" && parts[3] == "codex-home" &&
		codexDBBaseRe.MatchString(parts[4]) && parts[4] != agentStoreBasename
}

func isDoctorMigrationBackupDir(name string) bool {
	m := doctorBackupDirRe.FindStringSubmatch(name)
	if m == nil {
		return false
	}
	id := m[1]
	if id == "" {
		id = m[2]
	}
	return uuidRe.MatchString(id)
}

func isAgentDoctorMigrationBackupDir(name string) bool {
	return strings.HasPrefix(strings.ToLower(name), agentStoreBasename+".") && isDoctorMigrationBackupDir(name)
}

func isAgentDoctorMigrationBackupFile(name string) bool {
	m := agentDoctorBackupFileRe.FindStringSubmatch(name)
	if m == nil {
		return false
	}
	id := m[1]
	if id == "" {
		id = m[2]
	}
	return uuidRe.MatchString(id)
}

func isSqliteVolatileArtifactPath(candidate string) bool {
	base := sqliteSidecarSuffixRe.ReplaceAllString(candidate, "")
	if sqliteLockShapeRe.MatchString(base) {
		return true
	}
	if m := sqliteTempShapeRe.FindStringSubmatch(base); m != nil {
		return uuidRe.MatchString(m[1])
	}
	return false
}

func isSqliteStorePath(candidate string) bool {
	return strings.HasSuffix(candidate, ".sqlite") && !isSqliteVolatileArtifactPath(candidate)
}

// TreeRefusal is a source that must not be copied. Its code is safe to log.
type TreeRefusal struct{ Code, reason string }

func (r TreeRefusal) Error() string { return r.reason }

// ReadSourceDir lists a directory for the source checks. Tests replace it to
// change a source between listing a directory and reading its entries.
var ReadSourceDir = os.ReadDir

func AdmitSourceTree(root, slug string, sources []TransferSource) (int64, int, error) {
	return admitSourceTree(root, slug, sources, false)
}

// AdmitLiveSourceTree accepts that a working owner removes entries below a
// source during the check, but not the source itself. Only a copy that a later
// strict one completes may use it.
func AdmitLiveSourceTree(root, slug string, sources []TransferSource) (int64, int, error) {
	return admitSourceTree(root, slug, sources, true)
}

func admitSourceTree(root, slug string, sources []TransferSource, live bool) (int64, int, error) {
	canonical, err := filepath.EvalSymlinks(root)
	if err != nil {
		return 0, 0, err
	}
	if canonical != filepath.Clean(root) {
		return 0, 0, TreeRefusal{"path", "source root is not canonical"}
	}
	var bytesCount int64
	var filesCount, entriesCount int

	var walk func(file string) error
	walk = func(file string) error {
		entriesCount++
		if entriesCount > maxFilesLimit {
			return TreeRefusal{"limit", "source exceeds entry limit"}
		}
		rel, err := filepath.Rel(canonical, file)
		if err != nil {
			return err
		}
		relPosix := filepath.ToSlash(rel)
		if isCodexTemporaryDirectory(relPosix) {
			return nil
		}
		info, err := os.Lstat(file)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 || (!info.IsDir() && !info.Mode().IsRegular()) {
			return TreeRefusal{"type", "unsupported source file type"}
		}
		if info.IsDir() {
			children, err := ReadSourceDir(file)
			if err != nil {
				return err
			}
			for _, child := range children {
				err := walk(filepath.Join(file, child.Name()))
				if err != nil && !(live && errors.Is(err, os.ErrNotExist)) {
					return err
				}
			}
			return nil
		}
		trimmed := sqliteSidecarSuffixRe.ReplaceAllString(relPosix, "")
		if isCodexDatabase(trimmed) {
			return nil
		}
		bytesCount += info.Size()
		filesCount++
		if bytesCount > maxBytesLimit || filesCount > maxFilesLimit {
			return TreeRefusal{"limit", "source exceeds transfer limits"}
		}
		return nil
	}

	for _, src := range sources {
		parts := strings.Split(src.Path, string(filepath.Separator))
		owned := (len(parts) == 2 && (parts[0] == "customers" || parts[0] == "git-metadata" || parts[0] == "customer-keys") && parts[1] == slug) ||
			(len(parts) == 2 && parts[0] == "agents" && agentIDBelongsToSlug(parts[1], slug))
		badSegment := false
		for _, p := range parts {
			if p == ".." || p == "." {
				badSegment = true
				break
			}
		}
		if filepath.Clean(src.Cwd) != canonical || !owned || badSegment {
			return 0, 0, TreeRefusal{"path", "foreign source path"}
		}
		if err := requireSourceDir(canonical, parts); err != nil {
			return 0, 0, err
		}
		if err := walk(filepath.Join(canonical, src.Path)); err != nil {
			return 0, 0, err
		}
		if live {
			if err := requireSourceDir(canonical, parts); err != nil {
				return 0, 0, err
			}
		}
	}
	return bytesCount, filesCount, nil
}

func requireSourceDir(root string, parts []string) error {
	for _, part := range parts {
		root = filepath.Join(root, part)
		info, err := os.Lstat(root)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return TreeRefusal{"path", "source ancestor is not a directory"}
		}
	}
	return nil
}

func validateSourceConfigFiles(root, configPath string) error {
	// Only accept the chart's two runtime layouts. Never silently switch to
	// a stale root config when a configured Builder projection is unavailable.
	if configPath != filepath.Join(root, "openclaw.json") && configPath != filepath.Join(root, "system_config", "openclaw.json") {
		return errors.New("unexpected source config location")
	}
	for _, filename := range []string{configPath, filepath.Join(root, "applied-fingerprints.json"), filepath.Join(root, "secrets", "mattermost-accounts.json")} {
		real, err := filepath.EvalSymlinks(filename)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return err
		}
		if real != filename {
			return errors.New("source config path is not canonical")
		}
		info, err := os.Lstat(filename)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return err
		}
		if !info.Mode().IsRegular() || info.Size() > maxConfigFileBytes {
			return errors.New("source config exceeds bounds")
		}
	}
	return nil
}

func agentStateSourceRoot(src TransferSource) string {
	abs := filepath.Clean(filepath.Join(src.Cwd, src.Path))
	rel, err := filepath.Rel(src.Cwd, abs)
	if err != nil {
		return ""
	}
	if rel == "." {
		return filepath.Join(abs, "agents")
	}
	if rel == "agents" || strings.HasPrefix(rel, "agents"+string(filepath.Separator)) {
		return abs
	}
	return ""
}

func listSqliteStores(root string) ([]string, error) {
	info, err := os.Stat(root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	if info.Mode().IsRegular() {
		if isSqliteStorePath(root) {
			return []string{root}, nil
		}
		return nil, nil
	}
	if !info.IsDir() {
		return nil, nil
	}
	var stores []string
	var collect func(dir string) error
	collect = func(dir string) error {
		skipSubdirs := filepath.Base(dir) == "codex-home"
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			abs := filepath.Join(dir, entry.Name())
			entryInfo, err := os.Stat(abs)
			if err != nil {
				continue
			}
			if entryInfo.IsDir() {
				if !skipSubdirs && !isDoctorMigrationBackupDir(entry.Name()) {
					if err := collect(abs); err != nil {
						return err
					}
				}
				continue
			}
			if entryInfo.Mode().IsRegular() && isSqliteStorePath(entry.Name()) {
				stores = append(stores, abs)
			}
		}
		return nil
	}
	if err := collect(root); err != nil {
		return nil, err
	}
	sort.Strings(stores)
	return stores, nil
}

func findPortableAgentStores(sources []TransferSource) ([]PortableAgentStore, error) {
	byAgent := make(map[string]PortableAgentStore)
	for _, src := range sources {
		root := agentStateSourceRoot(src)
		if root == "" {
			continue
		}
		stores, err := listSqliteStores(root)
		if err != nil {
			return nil, err
		}
		for _, store := range stores {
			rel, err := filepath.Rel(src.Cwd, store)
			if err != nil {
				return nil, err
			}
			relPosix := filepath.ToSlash(rel)
			if isCodexDatabase(relPosix) {
				continue
			}
			segments := strings.Split(relPosix, "/")
			if len(segments) < 3 || segments[0] != "agents" {
				continue
			}
			agentID := segments[1]
			if path.Base(relPosix) != agentStoreBasename {
				return nil, fmt.Errorf("unexpected OpenClaw SQLite store in agent state: %s", relPosix)
			}
			agentDir := path.Dir(relPosix)
			sourceAgentDir, err := filepath.Abs(filepath.Dir(store))
			if err != nil {
				return nil, err
			}
			if existing, exists := byAgent[agentID]; exists && existing.SourceAgentDir != sourceAgentDir {
				return nil, fmt.Errorf("agent %s has more than one database: %s, %s", agentID, existing.SourceAgentDir, sourceAgentDir)
			}
			byAgent[agentID] = PortableAgentStore{
				AgentID:        agentID,
				AgentDir:       agentDir,
				SourceAgentDir: sourceAgentDir,
			}
		}
	}
	out := make([]PortableAgentStore, 0, len(byAgent))
	for _, st := range byAgent {
		out = append(out, st)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].AgentID < out[j].AgentID
	})
	return out, nil
}

func resolveNodeExecutable() string {
	if _, err := os.Stat("/usr/local/bin/node"); err == nil {
		return "/usr/local/bin/node"
	}
	return "node"
}

func defaultCheckPostgresAnchor(ctx context.Context, file string) (bool, error) {
	if _, err := os.Stat(file); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	cmd := exec.CommandContext(ctx, resolveNodeExecutable(), "--input-type=module", "-e", postgresAnchorCheckScript, file)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return false, errors.New(msg)
	}
	return strings.TrimSpace(stdout.String()) == "true", nil
}

func defaultExportCodexSnapshot(ctx context.Context, source, target string, maxBytes int64) (codexArtifact, error) {
	realSrc, err := filepath.EvalSymlinks(source)
	if err != nil || realSrc != filepath.Clean(source) {
		return codexArtifact{}, errors.New("optional database path is not canonical")
	}
	info, err := os.Lstat(source)
	if err != nil || !info.Mode().IsRegular() {
		return codexArtifact{}, errors.New("optional database is not a regular file")
	}
	limit := codexMaxBytes
	if maxBytes < int64(limit) {
		limit = int(maxBytes)
	}
	cmd := exec.CommandContext(ctx, resolveNodeExecutable(), "--input-type=module", "-e", codexWorkerScript, source, target, fmt.Sprintf("%d", limit))
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"LANG=C.UTF-8",
		"NODE_NO_WARNINGS=1",
		"UV_THREADPOOL_SIZE=1",
		"NODE_OPTIONS=--jitless --max-old-space-size=64 --max-semi-space-size=4 --v8-pool-size=1",
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return codexArtifact{}, errors.New("optional database time budget exhausted")
		}
		if m := nodeErrorExtractRe.FindStringSubmatch(stderr.String()); m != nil {
			return codexArtifact{}, errors.New(m[1])
		}
		return codexArtifact{}, errors.New("optional database worker failed")
	}
	var art codexArtifact
	if err := json.Unmarshal(stdout.Bytes(), &art); err != nil {
		return codexArtifact{}, err
	}
	return art, nil
}

func pendingImportAppliedFingerprint(fp string) string {
	const cloneSuffix = "!clones-pending"
	const importSuffix = "!import-reconcile-pending"
	base := fp
	if strings.HasSuffix(fp, cloneSuffix) {
		base = fp[:len(fp)-len(cloneSuffix)]
	} else if strings.HasSuffix(fp, importSuffix) {
		base = fp[:len(fp)-len(importSuffix)]
	}
	if !hex16Re.MatchString(base) {
		return ""
	}
	return base + importSuffix
}

func loadAppliedFingerprint(filePath, slug string) string {
	raw, err := os.ReadFile(filePath)
	if err != nil {
		return ""
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return ""
	}
	fp, _ := m[slug].(string)
	return fp
}

func readMattermostAccountSecrets(openclawDir string) (map[string]string, error) {
	filePath := filepath.Join(openclawDir, "secrets", "mattermost-accounts.json")
	raw, err := os.ReadFile(filePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]string{}, nil
		}
		return nil, err
	}
	var parsed any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, err
	}
	m, ok := parsed.(map[string]any)
	if !ok || m == nil {
		return nil, fmt.Errorf("%s must contain a JSON object", filePath)
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		s, ok := v.(string)
		if k == "" || !ok || s == "" {
			return nil, fmt.Errorf("%s contains an invalid Mattermost account secret", filePath)
		}
		out[k] = s
	}
	return out, nil
}

func expectedProjectAccountID(slug, agentID string) string {
	parsed := identity.ParseAgentID(agentID)
	if parsed.Kind != identity.AgentKindProject || parsed.Username != slug {
		return ""
	}
	return slug + "-proj-" + parsed.Project
}

func isAccountBinding(v any) bool {
	m, ok := v.(map[string]any)
	if !ok || m == nil {
		return false
	}
	match, ok := m["match"].(map[string]any)
	if !ok || match == nil {
		return false
	}
	ch, _ := match["channel"].(string)
	acc, okAcc := match["accountId"].(string)
	_, hasPeer := match["peer"]
	return ch == "mattermost" && okAcc && !hasPeer && acc != ""
}

func validateManifestAgent(agent map[string]any, account any, bindings []any, slug, expectedID, expectedAccount string) (map[string]any, error) {
	if agent == nil || agent["id"] != expectedID {
		return nil, fmt.Errorf("[migration-activation:%s] activation manifest agent missing or mismatched", slug)
	}
	accMap, ok := account.(map[string]any)
	if !ok || accMap == nil {
		return nil, fmt.Errorf("[migration-activation:%s] activation manifest mattermost account is missing botToken", slug)
	}
	botToken, _ := accMap["botToken"].(string)
	if botToken == "" {
		return nil, fmt.Errorf("[migration-activation:%s] activation manifest mattermost account is missing botToken", slug)
	}
	if len(bindings) == 0 {
		return nil, fmt.Errorf("[migration-activation:%s] activation manifest has no channel bindings", slug)
	}
	hasAccount := false
	for _, b := range bindings {
		bm, ok := b.(map[string]any)
		if !ok || bm == nil || bm["agentId"] != expectedID {
			return nil, fmt.Errorf("[migration-activation:%s] activation manifest contains foreign binding scope", slug)
		}
		match, ok := bm["match"].(map[string]any)
		if !ok || match == nil || match["channel"] != "mattermost" || match["accountId"] != expectedAccount {
			return nil, fmt.Errorf("[migration-activation:%s] activation manifest contains foreign binding scope", slug)
		}
		if isAccountBinding(b) {
			hasAccount = true
		}
	}
	normBindings := bindings
	if !hasAccount {
		stable := map[string]any{
			"agentId": expectedID,
			"match": map[string]any{
				"channel":   "mattermost",
				"accountId": expectedAccount,
			},
		}
		normBindings = append([]any{stable}, bindings...)
	}
	return map[string]any{
		"agentId":           expectedID,
		"accountId":         expectedAccount,
		"agent":             agent,
		"mattermostAccount": accMap,
		"bindings":          normBindings,
	}, nil
}

func exportActivationManifestWithSecret(configPath, openclawDir, slug string) (map[string]any, error) {
	fp := loadAppliedFingerprint(filepath.Join(openclawDir, "applied-fingerprints.json"), slug)
	if fp == "" || strings.HasSuffix(fp, "!accounts-verify-pending") || (strings.Contains(fp, "!import-reconcile-pending") && pendingImportAppliedFingerprint(fp) != fp) {
		return nil, fmt.Errorf("[migration-activation:%s] source has no applied fingerprint; converge it before migration", slug)
	}
	secrets, err := readMattermostAccountSecrets(openclawDir)
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(configPath)
	if err != nil {
		return nil, err
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, err
	}
	var agentsList []map[string]any
	if agentsObj, ok := parsed["agents"].(map[string]any); ok && agentsObj != nil {
		if entries, ok := agentsObj["entries"].(map[string]any); ok && entries != nil {
			for id, rawAgent := range entries {
				am, ok := rawAgent.(map[string]any)
				if !ok || am == nil {
					continue
				}
				copied := make(map[string]any, len(am)+1)
				for k, v := range am {
					copied[k] = v
				}
				copied["id"] = id
				agentsList = append(agentsList, copied)
			}
		} else if list, ok := agentsObj["list"].([]any); ok {
			for _, item := range list {
				if am, ok := item.(map[string]any); ok && am != nil {
					agentsList = append(agentsList, am)
				}
			}
		}
	}
	var bindings []any
	if rawBindings, ok := parsed["bindings"].([]any); ok {
		bindings = rawBindings
	}
	var accounts map[string]any
	if ch, ok := parsed["channels"].(map[string]any); ok && ch != nil {
		if mm, ok := ch["mattermost"].(map[string]any); ok && mm != nil {
			accounts, _ = mm["accounts"].(map[string]any)
		}
	}

	buildSection := func(agent map[string]any, accountID string) (map[string]any, error) {
		var filteredBindings []any
		agentID, _ := agent["id"].(string)
		for _, b := range bindings {
			if bm, ok := b.(map[string]any); ok && bm != nil && bm["agentId"] == agentID {
				filteredBindings = append(filteredBindings, b)
			}
		}
		var srcAccount any
		if accounts != nil {
			srcAccount = accounts[accountID]
		}
		if sm, ok := srcAccount.(map[string]any); ok && sm != nil {
			copied := make(map[string]any, len(sm)+1)
			for k, v := range sm {
				copied[k] = v
			}
			if tok, exists := secrets[accountID]; exists {
				copied["botToken"] = tok
			} else {
				delete(copied, "botToken")
			}
			srcAccount = copied
		}
		return validateManifestAgent(agent, srcAccount, filteredBindings, slug, agentID, accountID)
	}

	coachID := "octogee-" + slug + "-coach"
	coachAcc := slug + "-coach"
	var coachAgent map[string]any
	var projAgents []map[string]any
	for _, a := range agentsList {
		id, _ := a["id"].(string)
		if id == coachID {
			coachAgent = a
		} else if expectedProjectAccountID(slug, id) != "" {
			projAgents = append(projAgents, a)
		}
	}
	workspaceSec, err := buildSection(coachAgent, coachAcc)
	if err != nil {
		return nil, err
	}
	sort.Slice(projAgents, func(i, j int) bool {
		return projAgents[i]["id"].(string) < projAgents[j]["id"].(string)
	})
	projectSections := make([]map[string]any, 0, len(projAgents))
	seenIDs := map[string]struct{}{coachID: {}}
	seenAccs := map[string]struct{}{coachAcc: {}}
	for _, pa := range projAgents {
		pid := pa["id"].(string)
		pacc := expectedProjectAccountID(slug, pid)
		if _, dup := seenIDs[pid]; dup {
			return nil, fmt.Errorf("[migration-activation:%s] activation manifest contains duplicate agent/account", slug)
		}
		if _, dup := seenAccs[pacc]; dup {
			return nil, fmt.Errorf("[migration-activation:%s] activation manifest contains duplicate agent/account", slug)
		}
		seenIDs[pid] = struct{}{}
		seenAccs[pacc] = struct{}{}
		sec, err := buildSection(pa, pacc)
		if err != nil {
			return nil, err
		}
		projectSections = append(projectSections, sec)
	}

	return map[string]any{
		"version":            2,
		"slug":               slug,
		"appliedFingerprint": fp,
		"agentId":            workspaceSec["agentId"],
		"accountId":          workspaceSec["accountId"],
		"agent":              workspaceSec["agent"],
		"mattermostAccount":  workspaceSec["mattermostAccount"],
		"bindings":           workspaceSec["bindings"],
		"projectAgents":      projectSections,
	}, nil
}

func newUUIDv4() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

func writeActivationManifest(rootDir, slug string, manifest map[string]any) (TransferSource, error) {
	encoded, err := json.Marshal(manifest)
	if err != nil {
		return TransferSource{}, err
	}
	encoded = append(encoded, '\n')
	if len(encoded) > maxActivationBytes {
		return TransferSource{}, errors.New("Source activation manifest exceeds transfer limit")
	}
	relPath := filepath.Join(activationDir, slug, activationFile)
	fullPath := filepath.Join(rootDir, relPath)
	if err := os.MkdirAll(filepath.Dir(fullPath), 0o700); err != nil {
		return TransferSource{}, err
	}
	if err := atomicfile.WriteFileStrictAtomically(fullPath, encoded, 0o600); err != nil {
		return TransferSource{}, err
	}
	return TransferSource{Cwd: rootDir, Path: relPath}, nil
}

func isDeferredPlaceholder(filename string, expected []byte) (bool, error) {
	f, err := os.OpenFile(filename, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ELOOP) {
			return false, nil
		}
		return false, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() || info.Size() != int64(len(expected)) {
		return false, nil
	}
	actual, err := io.ReadAll(io.LimitReader(f, int64(len(expected))+1))
	if err != nil {
		return false, err
	}
	return bytes.Equal(actual, expected), nil
}

func deferredProjectPlaceholder(slug, projectSlug string) []byte {
	return []byte(strings.Join([]string{
		"# " + projectSlug,
		"",
		fmt.Sprintf("This project's source lives on GitHub and is checked out on %s's own", slug),
		"isolated runtime, not here. Files you expect may be absent until then.",
		"",
		"Replace this file once the checkout lands.",
		"",
	}, "\n"))
}

func deferredProjectPlaceholderPaths(stateDir, slug string) ([]string, error) {
	if !identity.IsValidUsername(slug) {
		return nil, errors.New("invalid deferred project workspace owner")
	}
	projectsDir := filepath.Join(stateDir, "customers", slug, "projects")
	entries, err := os.ReadDir(projectsDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var out []string
	for _, entry := range entries {
		if !entry.IsDir() || !identity.IsValidProjectID(entry.Name()) {
			continue
		}
		filename := filepath.Join(projectsDir, entry.Name(), "AGENTS.md")
		ok, err := isDeferredPlaceholder(filename, deferredProjectPlaceholder(slug, entry.Name()))
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, path.Join("customers", slug, "projects", entry.Name(), "AGENTS.md"))
		}
	}
	return out, nil
}

// RsyncTransferOptions returns fixed flags shared by the native and staged senders.
func RsyncTransferOptions(mode string) []string {
	if mode == "final-no-basis" {
		return RsyncTransferOptionsForBasis("final", false)
	}
	return RsyncTransferOptionsForBasis(mode, mode == "final")
}

func RsyncTransferOptionsForBasis(mode string, hasBasis bool) []string {
	args := []string{"-a", "--relative"}
	if mode == "final" {
		args = append(args, "--delete-delay")
		if hasBasis {
			args = append(args, "--checksum")
		}
	}
	args = append(args, "--ignore-missing-args", "--compress", "--compress-choice=zstd", "--checksum-choice=xxh128")
	args = append(args, rsyncExcludeFilterArgs()...)
	return args
}

func RsyncLocalCopyOptions() []string {
	args := []string{"-a", "--relative", "--whole-file", "--ignore-missing-args"}
	args = append(args, rsyncExcludeFilterArgs()...)
	return args
}

func rsyncExcludeFilterArgs() []string {
	args := []string{"--exclude=" + agentStoreBasename, "--exclude=" + agentStoreBasename + "-*"}
	args = append(args, codexStoreExcludeArgs...)
	args = append(args, codexTempExcludeArgs...)
	args = append(args, sqliteCarryExcludeArgs...)
	args = append(args, gitMetadataLockFilterArgs...)
	return args
}

// Native sends one admitted tree per invocation. Pass relative source names
// as NUL-delimited data, never as executable options. Rsync's --files-from
// disables archive recursion unless --recursive is explicitly restored.
func NativeRsyncList(sources []TransferSource) (root, list, filters string, err error) {
	if len(sources) == 0 {
		return "", "", "", errors.New("empty transfer source list")
	}
	root = sources[0].Cwd
	var files, rules strings.Builder
	for _, src := range sources {
		if src.Cwd != root || !filepath.IsAbs(root) || !filepath.IsLocal(src.Path) || filepath.Clean(src.Path) != src.Path || src.Path == "." || strings.ContainsAny(src.Path, "\x00\n\r") {
			return "", "", "", errors.New("invalid transfer source path")
		}
		files.WriteString(filepath.ToSlash(src.Path))
		files.WriteByte(0)
		parts := strings.Split(src.Path, string(filepath.Separator))
		if len(parts) == 2 && parts[0] == "customers" {
			placeholders, e := deferredProjectPlaceholderPaths(root, parts[1])
			if e != nil {
				return "", "", "", e
			}
			for _, path := range placeholders {
				rules.WriteString("H /" + path + "\x00")
			}
		}
	}
	return root, files.String(), rules.String(), nil
}

func SourceTransferRsyncArgs(sources []TransferSource, passwordFile, destination, mode string) ([]string, error) {
	args := RsyncTransferOptions(mode)
	for _, src := range sources {
		parts := strings.Split(src.Path, string(filepath.Separator))
		if len(parts) == 2 && parts[0] == "customers" && identity.IsValidUsername(parts[1]) {
			placeholders, err := deferredProjectPlaceholderPaths(src.Cwd, parts[1])
			if err != nil {
				return nil, err
			}
			for _, rel := range placeholders {
				args = append(args, "--filter=H /"+rel)
			}
		}
	}
	args = append(args, "--password-file", passwordFile)
	for _, src := range sources {
		absCwd, err := filepath.Abs(src.Cwd)
		if err != nil {
			return nil, err
		}
		args = append(args, absCwd+"/./"+filepath.ToSlash(src.Path))
	}
	args = append(args, destination)
	return args, nil
}

func RsyncTLSConnectProgram(certificatePath, host string, port int) string {
	addr := host
	if ip := net.ParseIP(host); ip != nil && ip.To4() == nil {
		addr = "[" + host + "]"
	}
	return strings.Join([]string{
		opensslBin, "s_client", "-quiet", "-nocommands", "-verify_return_error", "-verify_quiet", "-tls1_3",
		"-CAfile", certificatePath,
		"-verify_hostname", migrationTLSServerName,
		"-connect", fmt.Sprintf("%s:%d", addr, port),
	}, " ")
}

func exportCodexSnapshots(ctx context.Context, sources []TransferSource, exportRoot string, opts StageOptions) ([]TransferSource, error) {
	logFn := opts.Log
	if logFn == nil {
		logFn = func(msg string) {
			_, _ = fmt.Fprintln(os.Stdout, msg)
		}
	}
	exportFn := opts.ExportCodexSnapshot
	if exportFn == nil {
		exportFn = defaultExportCodexSnapshot
	}

	deadline := time.Now().Add(codexBudget)
	visited := make(map[string]struct{})
	dirsSet := make(map[string]struct{})
	var bytesCount int64
	var count int

	for _, src := range sources {
		root := agentStateSourceRoot(src)
		if root == "" {
			continue
		}
		files, err := listSqliteStores(root)
		if err != nil {
			return nil, err
		}
		for _, file := range files {
			rel, err := filepath.Rel(src.Cwd, file)
			if err != nil {
				continue
			}
			relPosix := filepath.ToSlash(rel)
			if !isCodexDatabase(relPosix) {
				continue
			}
			if _, seen := visited[relPosix]; seen {
				continue
			}
			visited[relPosix] = struct{}{}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			dir := path.Join(path.Dir(relPosix), codexSnapshotsDir)
			base := path.Base(relPosix)
			output := filepath.Join(exportRoot, dir, base+".backup")
			if count+1 > codexMaxStores {
				logFn(fmt.Sprintf("[codex-store-snapshot] omitted optional database %s: optional database count budget exhausted", relPosix))
				count++
				continue
			}
			count++
			if err := os.MkdirAll(filepath.Dir(output), 0o700); err != nil {
				logFn(fmt.Sprintf("[codex-store-snapshot] omitted optional database %s: %s", relPosix, err.Error()))
				continue
			}
			remaining := time.Until(deadline)
			if remaining <= 0 {
				logFn(fmt.Sprintf("[codex-store-snapshot] omitted optional database %s: optional database time budget exhausted", relPosix))
				continue
			}
			subCtx, cancel := context.WithTimeout(ctx, remaining)
			art, err := exportFn(subCtx, file, output, codexMaxTotalBytes-bytesCount)
			cancel()
			if err != nil {
				for _, suffix := range []string{"", "-wal", "-shm", ".json"} {
					_ = os.RemoveAll(output + suffix)
				}
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				msg := jstext.Truncate(strings.SplitN(err.Error(), "\n", 2)[0], 240)
				logFn(fmt.Sprintf("[codex-store-snapshot] omitted optional database %s: %s", relPosix, msg))
				continue
			}
			artBytes, _ := json.Marshal(art)
			if err := os.WriteFile(output+".json", artBytes, 0o600); err != nil {
				for _, suffix := range []string{"", "-wal", "-shm", ".json"} {
					_ = os.RemoveAll(output + suffix)
				}
				continue
			}
			bytesCount += art.Size
			dirsSet[dir] = struct{}{}
			logFn(fmt.Sprintf("[codex-store-snapshot] preserved optional database %s (%d bytes)", relPosix, art.Size))
		}
	}
	out := make([]TransferSource, 0, len(dirsSet))
	for dir := range dirsSet {
		out = append(out, TransferSource{Cwd: exportRoot, Path: dir})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Path < out[j].Path
	})
	return out, nil
}

func Prepare(ctx context.Context, phase, scratch, executionID, podUID, root string, opts StageOptions) error {
	if root == "" {
		root = defaultOpenClawRoot
	}
	if scratch == "" || executionID == "" || !scratchRe.MatchString(scratch) {
		return errors.New("invalid private scratch")
	}
	reqRaw, err := os.ReadFile(filepath.Join(scratch, "request.json"))
	if err != nil {
		return err
	}
	req, err := ParseSourceTransferRequest(reqRaw, executionID, podUID)
	if err != nil {
		return err
	}
	allSources, err := SharedMigrationExportPaths(root, req.Slug)
	if err != nil {
		return err
	}
	sources := SourcesForPushMode(allSources, req.Slug, "final")
	if len(sources) == 0 {
		return errors.New("source export is empty")
	}
	if _, _, err := AdmitSourceTree(root, req.Slug, sources); err != nil {
		return err
	}
	if err := validateSourceConfigFiles(root, filepath.Join(root, "openclaw.json")); err != nil {
		return err
	}
	stores, err := findPortableAgentStores(sources)
	if err != nil {
		return err
	}
	checkAnchor := opts.CheckPostgresAnchor
	if checkAnchor == nil {
		checkAnchor = defaultCheckPostgresAnchor
	}
	for _, st := range stores {
		anchored, err := checkAnchor(ctx, filepath.Join(st.SourceAgentDir, agentStoreBasename))
		if err != nil {
			return err
		}
		if anchored {
			return errors.New("PostgreSQL agent handoff requires a live source Gateway with agents.detach; retained-pod SQLite recovery cannot move it")
		}
	}
	manifest, err := exportActivationManifestWithSecret(filepath.Join(root, "openclaw.json"), root, req.Slug)
	if err != nil {
		return err
	}
	if len(stores) > maxStoresLimit {
		return errors.New("source exceeds store limit")
	}

	configPath := filepath.Join(scratch, "openclaw.json")
	exportRoot := filepath.Join(scratch, "snapshots")
	type snapshotEntry struct {
		AgentID    string `json:"agentId"`
		Relative   string `json:"relative"`
		Repository string `json:"repository"`
	}
	snapshots := make([]snapshotEntry, 0, len(stores))
	for _, st := range stores {
		rel := path.Join(st.AgentDir, agentSnapshotDirname)
		repo := filepath.Join(exportRoot, filepath.FromSlash(st.AgentDir), agentSnapshotDirname)
		snapshots = append(snapshots, snapshotEntry{
			AgentID:    st.AgentID,
			Relative:   rel,
			Repository: repo,
		})
	}

	if phase == "plan" {
		entries := make(map[string]any, len(stores))
		for _, st := range stores {
			entries[st.AgentID] = map[string]any{"agentDir": st.SourceAgentDir}
		}
		cfgBytes, err := json.Marshal(map[string]any{
			"plugins": map[string]any{"enabled": false},
			"agents": map[string]any{
				"ownership": "explicit",
				"entries":   entries,
			},
		})
		if err != nil {
			return err
		}
		if err := os.WriteFile(configPath, cfgBytes, 0o600); err != nil {
			return err
		}
		for _, sn := range snapshots {
			if err := os.MkdirAll(sn.Repository, 0o700); err != nil {
				return err
			}
		}
		planBytes, err := json.Marshal(map[string]any{"snapshots": snapshots})
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(scratch, "plan.json"), planBytes, 0o600)
	}

	if phase != "finish" {
		return errors.New("invalid transfer phase")
	}

	for i, sn := range snapshots {
		rawRes, err := os.ReadFile(filepath.Join(scratch, fmt.Sprintf("snapshot-%d.json", i)))
		if err != nil {
			return err
		}
		var res struct {
			OK           bool   `json:"ok"`
			SnapshotPath string `json:"snapshotPath"`
		}
		if err := json.Unmarshal(rawRes, &res); err != nil || !res.OK || res.SnapshotPath == "" || filepath.Dir(res.SnapshotPath) != sn.Repository {
			return errors.New("snapshot publication failed")
		}
		sources = append(sources, TransferSource{Cwd: exportRoot, Path: sn.Relative})
	}

	codexSources, err := exportCodexSnapshots(ctx, sources, exportRoot, opts)
	if err != nil {
		return err
	}
	sources = append(sources, codexSources...)

	if req.IncludeActivationManifest {
		manifestSrc, err := writeActivationManifest(scratch, req.Slug, manifest)
		if err != nil {
			return err
		}
		sources = append(sources, manifestSrc)
	}

	passwordFile := filepath.Join(scratch, "rsync.pass")
	certificatePath := filepath.Join(scratch, "target.crt")
	if err := os.WriteFile(passwordFile, []byte(req.TransferKey+"\n"), 0o600); err != nil {
		return err
	}
	if err := os.WriteFile(certificatePath, []byte(req.TargetCertificatePem), 0o600); err != nil {
		return err
	}
	host := req.TargetHost
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	args, err := SourceTransferRsyncArgs(sources, passwordFile, fmt.Sprintf("rsync://%s@%s/state/", req.TransferUser, host), "final")
	if err != nil {
		return err
	}
	transferBytes, err := json.Marshal(map[string]any{
		"args":           args,
		"connectProgram": RsyncTLSConnectProgram(certificatePath, req.TargetHost, req.TargetPort),
	})
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(scratch, "transfer.json"), transferBytes, 0o600)
}

func RunWithIO(ctx context.Context, args []string, lookup func(string) string, opts StageOptions, stderr io.Writer) int {
	if lookup == nil {
		lookup = os.Getenv
	}
	var phase, scratch, executionID string
	if len(args) > 0 {
		phase = args[0]
	}
	if len(args) > 1 {
		scratch = args[1]
	}
	if len(args) > 2 {
		executionID = args[2]
	}
	if err := Prepare(ctx, phase, scratch, executionID, lookup("SOURCE_POD_UID"), "", opts); err != nil {
		_, _ = io.WriteString(stderr, "source transfer stage failed\n")
		return 1
	}
	return 0
}

func Run(args []string) int {
	return RunWithIO(context.Background(), args, os.Getenv, StageOptions{}, os.Stderr)
}

// CanExportActivationManifest checks the full export without revealing any account secrets.
func CanExportActivationManifest(root, slug, configPath string) bool {
	if root == "" || validateSourceConfigFiles(root, configPath) != nil {
		return false
	}
	_, err := exportActivationManifestWithSecret(configPath, root, slug)
	return err == nil
}
