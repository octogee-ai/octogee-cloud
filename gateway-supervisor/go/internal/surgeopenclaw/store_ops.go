package surgeopenclaw

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/atomicfile"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/prebootconfig"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/prestopflush"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/servicelogger"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfiglease"
)

const (
	gatewayOwnerReleaseWait      = 4 * time.Minute
	gatewayOwnerPollInterval     = 5 * time.Second
	procRootPath                 = "/proc"
	deletedLinkSuffix            = " (deleted)"
	unmatchedRouteAgentID        = "octogee-unmatched-route"
	safeDefaultAgentID           = "octogee-unmatched-route"
	prelaunchPolicyDefaultScript = "/octogee/gateway/apply-gateway-class-policy.mjs"
	builderStoreMigrationFile    = ".builder-store-migration.json"
)

var (
	digitsOnlyRe          = regexp.MustCompile(`^\d+$`)
	fdinfoFlagsRe         = regexp.MustCompile(`(?m)^flags:\s+([0-7]+)$`)
	safeConfiguredAgentRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	portableAgentRe       = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
	importAgentIDRe       = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)
	podSuffixRe           = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]*[a-z0-9])?$`)
	prelaunchAgentIDRe    = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,127}$`)
	prelaunchArchiveDirRe = regexp.MustCompile(`^held-([a-zA-Z0-9]{6}|[0-9]{1,10})$`)
	sqliteFamilySuffixes  = []string{"", "-wal", "-shm", "-journal"}
)

func envLookupMap(env map[string]string) func(string) string {
	return func(k string) string {
		return env[k]
	}
}

func envSliceFromMap(env map[string]string) []string {
	if env == nil {
		return os.Environ()
	}
	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	return out
}

func podBelongsToGateway(gatewayID, podName string) bool {
	if gatewayID == "" || podName == "" {
		return false
	}
	prefix := "octogee-gateway-" + gatewayID + "-"
	if !strings.HasPrefix(podName, prefix) {
		return false
	}
	return podSuffixRe.MatchString(strings.TrimPrefix(podName, prefix))
}

func prepareGatewayStateStore(
	ctx context.Context,
	openclawDir string,
	env map[string]string,
	log func(string),
) error {
	if !identity.IsIsolatedGatewayClassValue(env["GATEWAY_CLASS"]) || env["GATEWAY_RUNTIME_KIND"] != "cluster" {
		return nil
	}
	stateRoot := openclawStateRoot(env, openclawDir)
	ops := runtimerestore.NodeAnchorOps{LookupEnv: envLookupMap(env)}
	anchor, err := ops.ReadPostgresAgentAnchor(ctx, runtimerestore.LocalStateStorePath(stateRoot))
	if err != nil {
		return err
	}
	if anchor == nil {
		return nil
	}
	hostname, err := os.Hostname()
	if err != nil {
		return err
	}
	gatewayID := strings.TrimSpace(env["GATEWAY_ID"])
	if err := waitForGatewayOwnerRelease(ctx, *anchor, gatewayID, hostname, log, ops.QueryPostgresStore, time.Now, sleepCtx); err != nil {
		return err
	}
	clientCreds := filepath.Join(stateRoot, "client", "credentials.sqlite")
	if _, err := os.Stat(clientCreds); err == nil {
		return nil
	}
	if log != nil {
		log("[state-store] local client credentials are missing; OpenClaw prepares new local client identities at startup")
	}
	return nil
}

func waitForGatewayOwnerRelease(
	ctx context.Context,
	anchor runtimerestore.PostgresAnchor,
	gatewayID string,
	hostname string,
	log func(string),
	query func(context.Context, runtimerestore.PostgresAnchor, string) ([]map[string]any, error),
	now func() time.Time,
	sleep func(context.Context, time.Duration) error,
) error {
	deadline := now().Add(gatewayOwnerReleaseWait)
	waiting := false
	for {
		rows, err := query(ctx, anchor, "SELECT payload_json FROM $schema.state_leases WHERE scope = 'gateway-owner' AND lease_key = 'global'")
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		var holderHost string
		if raw := rows[0]["payload_json"]; raw != nil {
			var parsed struct {
				Owner struct {
					Host *string `json:"host"`
				} `json:"owner"`
			}
			_ = json.Unmarshal([]byte(fmt.Sprint(raw)), &parsed)
			if parsed.Owner.Host != nil {
				holderHost = *parsed.Owner.Host
			}
		}
		if holderHost == hostname && hostname != "" {
			return nil
		}
		if holderHost == "" || !podBelongsToGateway(gatewayID, holderHost) {
			shown := holderHost
			if shown == "" {
				shown = "<unreadable>"
			}
			return fmt.Errorf("state owner %s is not a pod of gateway %s; refusing foreign state ownership", shown, gatewayID)
		}
		if !waiting {
			if log != nil {
				log(fmt.Sprintf("[state-store] waiting for the state owner lease of pod %s to be released normally", holderHost))
			}
			waiting = true
		}
		remaining := deadline.Sub(now())
		if remaining <= 0 {
			return fmt.Errorf("state owner %s has not released its lease; recovery requires independent physical-stop proof, then inspect with openclaw gateway recover-lock --json and explicitly confirm the reviewed selection with --confirm", holderHost)
		}
		if remaining > gatewayOwnerPollInterval {
			remaining = gatewayOwnerPollInterval
		}
		if err := sleep(ctx, remaining); err != nil {
			return err
		}
	}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func sqliteFamily(databasePath string) []string {
	out := make([]string, len(sqliteFamilySuffixes))
	for i, suffix := range sqliteFamilySuffixes {
		out[i] = databasePath + suffix
	}
	return out
}

type heldDescriptor struct {
	path     string
	writable *bool
}

func vanishedProcessErr(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.ESRCH)
}

func readDescriptorWritable(fdinfoPath string) (*bool, error) {
	raw, err := os.ReadFile(fdinfoPath)
	if err != nil {
		if vanishedProcessErr(err) {
			return nil, nil
		}
		return nil, err
	}
	m := fdinfoFlagsRe.FindStringSubmatch(string(raw))
	if len(m) < 2 {
		return nil, nil
	}
	mode, err := strconv.ParseUint(m[1], 8, 64)
	if err != nil {
		return nil, nil
	}
	w := (mode & 0o3) != 0
	return &w, nil
}

func isDetachedRegularFile(fdPath, logicalPath string) bool {
	descInfo, err := os.Stat(fdPath)
	if err != nil || !descInfo.Mode().IsRegular() {
		return false
	}
	descSys, ok := descInfo.Sys().(*syscall.Stat_t)
	if !ok || descSys.Nlink != 0 {
		return false
	}
	curInfo, err := os.Stat(logicalPath)
	if err != nil {
		return errors.Is(err, os.ErrNotExist)
	}
	curSys, ok := curInfo.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	return curSys.Dev != descSys.Dev || curSys.Ino != descSys.Ino
}

func connectionDatabasePath(heldPath string) string {
	for _, suffix := range []string{"-wal", "-shm"} {
		if strings.HasSuffix(heldPath, suffix) {
			return strings.TrimSuffix(heldPath, suffix)
		}
	}
	return heldPath
}

func filterOutReadOnlyConnections(descriptors []heldDescriptor) []heldDescriptor {
	dbModes := map[string][]bool{}
	for _, d := range descriptors {
		if !strings.HasSuffix(d.path, ".sqlite") {
			continue
		}
		ro := d.writable != nil && !*d.writable
		dbModes[d.path] = append(dbModes[d.path], ro)
	}
	readOnlyDBs := map[string]bool{}
	for db, modes := range dbModes {
		allRO := len(modes) > 0
		for _, ro := range modes {
			if !ro {
				allRO = false
				break
			}
		}
		if allRO {
			readOnlyDBs[db] = true
		}
	}
	var kept []heldDescriptor
	for _, d := range descriptors {
		if !readOnlyDBs[connectionDatabasePath(d.path)] {
			kept = append(kept, d)
		}
	}
	return kept
}

func findHeldPaths(candidates []string, procRoot string, ignoreReadOnly bool) ([]string, error) {
	if procRoot == "" {
		procRoot = procRootPath
	}
	candidateSet := make(map[string]bool, len(candidates))
	for _, c := range candidates {
		candidateSet[c] = true
	}
	entries, err := os.ReadDir(procRoot)
	if err != nil {
		return nil, err
	}
	heldSet := map[string]bool{}
	for _, entry := range entries {
		if !digitsOnlyRe.MatchString(entry.Name()) {
			continue
		}
		procDir := filepath.Join(procRoot, entry.Name())
		fdDir := filepath.Join(procDir, "fd")
		fds, err := os.ReadDir(fdDir)
		if err != nil {
			if vanishedProcessErr(err) {
				continue
			}
			return nil, err
		}
		var procHeld []heldDescriptor
		for _, fd := range fds {
			target, err := os.Readlink(filepath.Join(fdDir, fd.Name()))
			if err != nil {
				if vanishedProcessErr(err) {
					continue
				}
				return nil, err
			}
			linked := strings.TrimSuffix(target, deletedLinkSuffix)
			if !candidateSet[linked] {
				continue
			}
			deleted := strings.HasSuffix(target, deletedLinkSuffix)
			var writable *bool
			if ignoreReadOnly || deleted {
				writable, err = readDescriptorWritable(filepath.Join(procDir, "fdinfo", fd.Name()))
				if err != nil {
					return nil, err
				}
			}
			if !ignoreReadOnly && deleted && writable != nil && !*writable && isDetachedRegularFile(filepath.Join(fdDir, fd.Name()), linked) {
				continue
			}
			procHeld = append(procHeld, heldDescriptor{path: linked, writable: writable})
		}
		if ignoreReadOnly {
			procHeld = filterOutReadOnlyConnections(procHeld)
		}
		for _, h := range procHeld {
			heldSet[h.path] = true
		}
	}
	out := make([]string, 0, len(heldSet))
	for p := range heldSet {
		out = append(out, p)
	}
	sort.Strings(out)
	return out, nil
}

func assertFilesNotHeld(candidates []string, procRoot string, ignoreReadOnly bool) error {
	held, err := findHeldPaths(candidates, procRoot, ignoreReadOnly)
	if err != nil {
		return err
	}
	if len(held) > 0 {
		return fmt.Errorf("agent database files are still held open: %s", strings.Join(held, ", "))
	}
	return nil
}

func existingCanonicalRegularFile(file string) (os.FileInfo, error) {
	info, err := os.Lstat(file)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	realPath, rerr := filepath.EvalSymlinks(file)
	if !info.Mode().IsRegular() || !ok || st.Nlink != 1 || rerr != nil || realPath != file {
		return nil, fmt.Errorf("User store inspection requires a canonical regular file: %s", file)
	}
	return info, nil
}

func portableRelativePath(stateDir, absolutePath, ctxLabel string) (string, error) {
	root := filepath.Clean(stateDir)
	resolved := filepath.Clean(absolutePath)
	rel, err := filepath.Rel(root, resolved)
	if err != nil || rel == "" || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("%s is outside the user OpenClaw state root", ctxLabel)
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	for _, seg := range parts {
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("%s is not a portable user state path", ctxLabel)
		}
	}
	return strings.Join(parts, "/"), nil
}

func resolveExplicitPortablePath(value, stateDir, ctxLabel string) (string, error) {
	if strings.TrimSpace(value) != value ||
		!filepath.IsAbs(value) ||
		strings.HasPrefix(value, "~") ||
		strings.Contains(value, "{") ||
		strings.Contains(value, "}") {
		return "", fmt.Errorf("%s is not an absolute portable user state path", ctxLabel)
	}
	for _, seg := range strings.FieldsFunc(value, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == ".." {
			return "", fmt.Errorf("%s is not an absolute portable user state path", ctxLabel)
		}
	}
	return portableRelativePath(stateDir, value, ctxLabel)
}

func configuredUserAgentDirs(configPath, stateDir string) ([]string, error) {
	raw, err := os.ReadFile(configPath)
	if err != nil {
		return nil, errors.New("configured user openclaw config is unreadable")
	}
	var cfg map[string]any
	if err := json.Unmarshal(raw, &cfg); err != nil || cfg == nil {
		return nil, errors.New("configured user openclaw config is unreadable")
	}
	agentsMap, _ := cfg["agents"].(map[string]any)
	var agentIDs []string
	recordsByID := map[string][]map[string]any{}
	if keyed, hasEntries := agentsMap["entries"]; hasEntries && keyed != nil {
		entries, ok := keyed.(map[string]any)
		if !ok {
			return nil, errors.New("agents.entries must be an object")
		}
		for aid, val := range entries {
			if val == nil {
				continue
			}
			if !safeConfiguredAgentRe.MatchString(aid) || !portableAgentRe.MatchString(aid) {
				return nil, fmt.Errorf("configured user agent id is not a portable canonical id: %s", aid)
			}
			rec, ok := val.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("agents.entries.%s must be an object", aid)
			}
			agentIDs = append(agentIDs, aid)
			recordsByID[aid] = []map[string]any{rec}
		}
	} else {
		list, _ := agentsMap["list"].([]any)
		seen := map[string]bool{}
		for _, item := range list {
			rec, ok := item.(map[string]any)
			if !ok || rec == nil {
				return nil, errors.New("configured user agents.list entry must be an object")
			}
			aid, _ := rec["id"].(string)
			if !safeConfiguredAgentRe.MatchString(aid) || !portableAgentRe.MatchString(aid) {
				return nil, fmt.Errorf("configured user agent id is not a portable canonical id: %v", rec["id"])
			}
			recordsByID[aid] = append(recordsByID[aid], rec)
			if len(recordsByID[aid]) > 1 {
				return nil, fmt.Errorf("configured user agent %s appears more than once in agents.list", aid)
			}
			if !seen[aid] {
				seen[aid] = true
				agentIDs = append(agentIDs, aid)
			}
		}
	}
	sort.Strings(agentIDs)
	if len(agentIDs) == 0 {
		agentIDs = []string{"main"}
	}
	dirSet := map[string]bool{}
	for _, aid := range agentIDs {
		var relDir string
		for _, rec := range recordsByID[aid] {
			if val, exists := rec["agentDir"]; exists {
				s, ok := val.(string)
				if !ok || s == "" {
					return nil, fmt.Errorf("configured user agent %s.agentDir must be a non-empty string", aid)
				}
				var rerr error
				relDir, rerr = resolveExplicitPortablePath(s, stateDir, fmt.Sprintf("configured user agent %s.agentDir", aid))
				if rerr != nil {
					return nil, rerr
				}
				break
			}
		}
		if relDir == "" {
			relDir = fmt.Sprintf("agents/%s/agent", aid)
		}
		if !strings.HasPrefix(relDir, fmt.Sprintf("agents/%s/", aid)) {
			return nil, fmt.Errorf("configured user agent %s.agentDir is outside its canonical agent root", aid)
		}
		dirSet[relDir] = true
	}
	dirs := make([]string, 0, len(dirSet))
	for d := range dirSet {
		dirs = append(dirs, d)
	}
	sort.Strings(dirs)
	return dirs, nil
}

func InspectConfiguredUserAgentStores(ctx context.Context, stateDir, configPath, procRoot string, lookup func(string) string) error {
	absStateDir, err := filepath.Abs(stateDir)
	if err != nil {
		return err
	}
	realStateDir, err := filepath.EvalSymlinks(absStateDir)
	if err != nil || realStateDir != absStateDir {
		return errors.New("User store state root is not canonical")
	}
	agentDirs, err := configuredUserAgentDirs(configPath, absStateDir)
	if err != nil {
		return err
	}
	type storeRef struct {
		agentID string
		file    string
	}
	var stores []storeRef
	var candidates []string
	for _, rel := range agentDirs {
		dir := absStateDir
		for _, part := range strings.Split(rel, "/") {
			dir = filepath.Join(dir, part)
			info, lerr := os.Lstat(dir)
			if lerr != nil {
				if errors.Is(lerr, os.ErrNotExist) {
					break
				}
				return lerr
			}
			realDir, rerr := filepath.EvalSymlinks(dir)
			if !info.IsDir() || rerr != nil || realDir != dir {
				return fmt.Errorf("User store inspection requires a canonical directory: %s", dir)
			}
		}
		file := filepath.Join(absStateDir, filepath.FromSlash(rel), "openclaw-agent.sqlite")
		family := sqliteFamily(file)
		baseInfo, err := existingCanonicalRegularFile(family[0])
		if err != nil {
			return err
		}
		anySidecar := false
		for _, sf := range family[1:] {
			info, err := existingCanonicalRegularFile(sf)
			if err != nil {
				return err
			}
			if info != nil {
				anySidecar = true
			}
		}
		if baseInfo == nil {
			if anySidecar {
				return fmt.Errorf("User store inspection found an orphaned SQLite sidecar: %s", file)
			}
			continue
		}
		parts := strings.Split(rel, "/")
		agentID := ""
		if len(parts) > 1 {
			agentID = parts[1]
		}
		stores = append(stores, storeRef{agentID: agentID, file: file})
		candidates = append(candidates, family...)
	}
	if err := assertFilesNotHeld(candidates, procRoot, true); err != nil {
		return err
	}
	ops := runtimerestore.NodeAnchorOps{LookupEnv: lookup}
	for _, s := range stores {
		anchor, err := ops.ReadPostgresAgentAnchor(ctx, s.file)
		if err != nil {
			return err
		}
		if anchor == nil {
			return errors.New("SQLite user agents are unsupported after the PostgreSQL cutover; use a fresh Gateway state root")
		}
	}
	return nil
}

type importedAgentStore struct {
	agentID    string
	anchorPath string
	storeID    string
	schema     string
}

type fileByteSnapshot struct {
	bytes []byte
	mode  os.FileMode
	dev   uint64
	ino   uint64
	nlink uint64
}

func captureFileByteSnapshot(filePath string) (fileByteSnapshot, error) {
	info, err := os.Lstat(filePath)
	if err != nil {
		return fileByteSnapshot{}, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !info.Mode().IsRegular() || !ok {
		return fileByteSnapshot{}, fmt.Errorf("file is not a regular file: %s", filePath)
	}
	raw, err := os.ReadFile(filePath)
	if err != nil {
		return fileByteSnapshot{}, err
	}
	return fileByteSnapshot{
		bytes: raw,
		mode:  info.Mode().Perm(),
		dev:   uint64(st.Dev),
		ino:   uint64(st.Ino),
		nlink: uint64(st.Nlink),
	}, nil
}

func sameFileByteSnapshot(a, b fileByteSnapshot) bool {
	return a.dev == b.dev && a.ino == b.ino && a.nlink == b.nlink && bytes.Equal(a.bytes, b.bytes)
}

func readPostgresAnchorBytes(raw []byte) (*runtimerestore.PostgresAnchor, error) {
	tmpDir, err := os.MkdirTemp("", "pg-anchor-bytes-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()
	file := filepath.Join(tmpDir, "openclaw-agent.sqlite")
	if err := os.WriteFile(file, raw, 0o600); err != nil {
		return nil, err
	}
	return (runtimerestore.NodeAnchorOps{}).ReadPostgresAgentAnchor(context.Background(), file)
}

type cachedImportBaseline struct {
	initialized map[string]any
	files       []baselineFileEntry
}

type baselineFileEntry struct {
	relPath string
	bytes   []byte
	mode    os.FileMode
}

var (
	importDescriptorMu   sync.Mutex
	importDescriptorVer  int
	importBaselineMu     sync.Mutex
	importCachedBaseline *cachedImportBaseline
)

func runOpenClawCLI(ctx context.Context, binary string, args []string, env map[string]string, timeout time.Duration) (int, []byte, []byte, error) {
	if binary == "" {
		binary = OpenClawBinary
	}
	rctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(rctx, binary, args...)
	cmd.Env = envSliceFromMap(env)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil {
		return 0, stdout.Bytes(), stderr.Bytes(), nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode(), stdout.Bytes(), stderr.Bytes(), nil
	}
	return 1, stdout.Bytes(), stderr.Bytes(), err
}

func resolveExpectedAgentSchemaVersion(ctx context.Context, root, agentID string, env map[string]string, assertCurrent func() error) (int, error) {
	if v, err := runtimerestore.ImageAgentSchemaVersion(); err == nil && v > 0 {
		return v, nil
	} else {
		installRoot, _, resolveErr := runtimerestore.ResolveOpenClawInstallPaths("")
		if resolveErr != nil {
			return 0, err
		}
		if _, statErr := os.Lstat(filepath.Join(installRoot, "octogee-agent-schema.json")); statErr == nil || !errors.Is(statErr, os.ErrNotExist) {
			return 0, err
		}
	}
	importDescriptorMu.Lock()
	defer importDescriptorMu.Unlock()
	if importDescriptorVer > 0 {
		return importDescriptorVer, nil
	}
	if err := assertCurrent(); err != nil {
		return 0, err
	}
	probeFile := filepath.Join(root, "absent-schema-probe.sqlite")
	cliEnv := map[string]string{
		"PATH":               nonEmptyString(env["PATH"], "/usr/local/bin:/usr/bin:/bin"),
		"LANG":               "C.UTF-8",
		"NO_COLOR":           "1",
		"OPENCLAW_STATE_DIR": root,
	}
	code, stdout, _, err := runOpenClawCLI(ctx, OpenClawBinary, []string{"database", "preflight-agent", probeFile, "--agent-id", agentID, "--json"}, cliEnv, 180*time.Second)
	if err := assertCurrent(); err != nil {
		return 0, err
	}
	if err != nil || code != 1 {
		return 0, errors.New("OpenClaw agent descriptor probe failed")
	}
	var report map[string]any
	if err := json.Unmarshal(stdout, &report); err != nil {
		return 0, errors.New("invalid OpenClaw agent descriptor")
	}
	found, present := report["foundVersion"]
	v := runtimerestore.PositiveSchemaVersion(report["targetVersion"])
	if report["schema"] != "openclaw.agent-schema-preflight.v1" ||
		report["agentId"] != agentID ||
		report["databasePath"] != probeFile ||
		report["status"] != "indeterminate" ||
		!present || found != nil ||
		report["requiresWrite"] != false || v == 0 {
		return 0, errors.New("OpenClaw agent descriptor does not match the installed artifact")
	}
	importDescriptorVer = v
	return v, nil
}

func nonEmptyString(v, def string) string {
	if strings.TrimSpace(v) != "" {
		return v
	}
	return def
}

func snapshotImportBaselineFiles(root, current string, out []baselineFileEntry) ([]baselineFileEntry, error) {
	entries, err := os.ReadDir(current)
	if err != nil {
		return out, err
	}
	for _, entry := range entries {
		full := filepath.Join(current, entry.Name())
		rel, err := filepath.Rel(root, full)
		if err != nil {
			return out, err
		}
		if rel == "agents" || rel == "openclaw.json" {
			continue
		}
		if entry.IsDir() {
			out, err = snapshotImportBaselineFiles(root, full, out)
			if err != nil {
				return out, err
			}
			continue
		}
		if entry.Type().IsRegular() {
			raw, err := os.ReadFile(full)
			if err != nil {
				return out, err
			}
			info, err := entry.Info()
			if err != nil {
				return out, err
			}
			out = append(out, baselineFileEntry{
				relPath: rel,
				bytes:   raw,
				mode:    info.Mode().Perm(),
			})
		}
	}
	return out, nil
}

func upgradeImportedAgentStores(
	ctx context.Context,
	stores []importedAgentStore,
	env map[string]string,
	assertCurrent func() error,
	log func(string),
) error {
	dsn := strings.TrimSpace(env["OPENCLAW_AGENT_STORE_DSN"])
	if dsn == "" {
		return errors.New("import upgrade requires a PostgreSQL DSN")
	}
	if len(stores) == 0 {
		return errors.New("import upgrade requires a unique valid agent roster")
	}
	seenID, seenStore, seenSchema := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, s := range stores {
		if seenID[s.agentID] || seenStore[s.storeID] || seenSchema[s.schema] || !importAgentIDRe.MatchString(s.agentID) {
			return errors.New("import upgrade requires a unique valid agent roster")
		}
		seenID[s.agentID] = true
		seenStore[s.storeID] = true
		seenSchema[s.schema] = true
	}
	type capturedStore struct {
		importedAgentStore
		snap fileByteSnapshot
	}
	captured := make([]capturedStore, 0, len(stores))
	for _, s := range stores {
		if !filepath.IsAbs(s.anchorPath) {
			return fmt.Errorf("import upgrade anchor is not canonical: %s", s.agentID)
		}
		for _, suffix := range []string{"-wal", "-shm", "-journal"} {
			if _, err := os.Lstat(s.anchorPath + suffix); err == nil {
				return fmt.Errorf("import upgrade anchor is not closed: %s", s.agentID)
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		snap, err := captureFileByteSnapshot(s.anchorPath)
		if err != nil {
			return err
		}
		anchor, err := readPostgresAnchorBytes(snap.bytes)
		if err != nil || anchor == nil || anchor.StoreID != s.storeID || anchor.Schema != s.schema {
			return fmt.Errorf("import upgrade anchor identity mismatch: %s", s.agentID)
		}
		captured = append(captured, capturedStore{importedAgentStore: s, snap: snap})
	}
	checkCurrent := func() error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := assertCurrent(); err != nil {
			return err
		}
		for _, s := range captured {
			cur, err := captureFileByteSnapshot(s.anchorPath)
			if err != nil || !sameFileByteSnapshot(s.snap, cur) {
				return fmt.Errorf("import upgrade anchor changed: %s", s.agentID)
			}
		}
		return ctx.Err()
	}

	tmpRaw, err := os.MkdirTemp("", "import-upgrade-")
	if err != nil {
		return err
	}
	root, err := filepath.EvalSymlinks(tmpRaw)
	if err != nil {
		_ = os.RemoveAll(tmpRaw)
		return err
	}
	defer func() { _ = os.RemoveAll(root) }()

	configPath := filepath.Join(root, "openclaw.json")
	expectedSchemaVersion, err := resolveExpectedAgentSchemaVersion(ctx, root, captured[0].agentID, env, checkCurrent)
	if err != nil {
		return err
	}
	ops := runtimerestore.NodeAnchorOps{LookupEnv: envLookupMap(env)}
	verifyMetadata := func(exact bool) (bool, error) {
		if err := checkCurrent(); err != nil {
			return false, err
		}
		needsUpgrade := false
		for _, s := range captured {
			anchor := runtimerestore.PostgresAnchor{StoreID: s.storeID, Schema: s.schema}
			if err := runtimerestore.VerifyAgentSchema(ctx, ops, anchor, s.agentID, expectedSchemaVersion, exact); err != nil {
				return false, fmt.Errorf("import upgrade PostgreSQL identity/version metadata mismatch: %s", s.agentID)
			}
			rows, qerr := ops.QueryPostgresStore(ctx, anchor, "SELECT physical.version FROM $schema.openclaw_schema_meta physical WHERE physical.store='agent'")
			if qerr == nil && len(rows) == 1 {
				if v := runtimerestore.PositiveSchemaVersion(rows[0]["version"]); v > 0 && v < expectedSchemaVersion {
					needsUpgrade = true
				}
			}
		}
		if err := checkCurrent(); err != nil {
			return false, err
		}
		return needsUpgrade, nil
	}
	needsUpgrade, err := verifyMetadata(false)
	if err != nil {
		return err
	}
	if !needsUpgrade {
		if log != nil {
			log("[import-upgrade] upgrade=skipped schemas=current")
		}
		return nil
	}
	if log != nil {
		log("[import-upgrade] upgrade=required schemas=older")
	}
	cliEnv := map[string]string{
		"PATH":                     nonEmptyString(env["PATH"], "/usr/local/bin:/usr/bin:/bin"),
		"LANG":                     "C.UTF-8",
		"NO_COLOR":                 "1",
		"HOME":                     root,
		"OPENCLAW_STATE_DIR":       root,
		"OPENCLAW_CONFIG_PATH":     configPath,
		"OPENCLAW_NO_RESPAWN":      "1",
		"OPENCLAW_AGENT_STORE_DSN": dsn,
	}
	isolatedGW := map[string]any{"mode": "local", "bind": "loopback", "port": 18799}

	importBaselineMu.Lock()
	cached := importCachedBaseline
	importBaselineMu.Unlock()

	var initialized map[string]any
	if cached != nil {
		if err := checkCurrent(); err != nil {
			return err
		}
		for _, bf := range cached.files {
			target := filepath.Join(root, bf.relPath)
			if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
				return err
			}
			mode := bf.mode
			if mode == 0 {
				mode = 0o600
			}
			if err := os.WriteFile(target, bf.bytes, mode); err != nil {
				return err
			}
		}
		if err := checkCurrent(); err != nil {
			return err
		}
		initialized = maps.Clone(cached.initialized)
	} else {
		seedCfg, _ := json.Marshal(map[string]any{
			"gateway":  isolatedGW,
			"plugins":  map[string]any{"enabled": false},
			"agents":   map[string]any{"ownership": "explicit", "entries": map[string]any{"octogee-import-upgrade-bootstrap": map[string]any{"workspace": filepath.Join(root, "bootstrap-workspace")}}},
			"database": map[string]any{"engine": "sqlite"},
		})
		if err := os.WriteFile(configPath, seedCfg, 0o600); err != nil {
			return err
		}
		if err := checkCurrent(); err != nil {
			return err
		}
		code, _, _, runErr := runOpenClawCLI(ctx, OpenClawBinary, []string{"setup", "--baseline", "--skip-bootstrap", "--json"}, cliEnv, 5*time.Minute)
		if err := checkCurrent(); err != nil {
			return err
		}
		if runErr != nil || code != 0 {
			return fmt.Errorf("import bootstrap setup failed (exit %d)", code)
		}
		rawInit, err := os.ReadFile(configPath)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(rawInit, &initialized); err != nil {
			return err
		}
		_ = os.RemoveAll(filepath.Join(root, "agents"))
		files, err := snapshotImportBaselineFiles(root, root, nil)
		if err != nil {
			return err
		}
		importBaselineMu.Lock()
		importCachedBaseline = &cachedImportBaseline{initialized: maps.Clone(initialized), files: files}
		importBaselineMu.Unlock()
	}

	entries := map[string]any{}
	for _, s := range captured {
		f := filepath.Join(root, "agents", s.agentID, "agent", "openclaw-agent.sqlite")
		if err := os.MkdirAll(filepath.Dir(f), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(f, s.snap.bytes, 0o600); err != nil {
			return err
		}
		entries[s.agentID] = map[string]any{"workspace": filepath.Join(root, "workspaces", s.agentID)}
	}
	nextCfg := maps.Clone(initialized)
	nextCfg["gateway"] = isolatedGW
	nextCfg["plugins"] = map[string]any{"enabled": false}
	nextCfg["agents"] = map[string]any{"ownership": "explicit", "entries": entries}
	nextCfg["database"] = map[string]any{
		"engine": "sqlite",
		"families": map[string]any{
			"agent": map[string]any{"engine": "postgres"},
		},
		"postgres": map[string]any{
			"connection": map[string]any{
				"source":   "env",
				"provider": "default",
				"id":       "OPENCLAW_AGENT_STORE_DSN",
			},
			"schemaPrefix": "octogee",
		},
	}
	encodedCfg, _ := json.Marshal(nextCfg)
	if err := os.WriteFile(configPath, encodedCfg, 0o600); err != nil {
		return err
	}
	if err := checkCurrent(); err != nil {
		return err
	}
	fastCode, _, _, fastErr := runOpenClawCLI(ctx, OpenClawBinary, []string{"doctor", "--fix", "--non-interactive", "--skip-recovery-backups"}, cliEnv, 5*time.Minute)
	if err := checkCurrent(); err != nil {
		return err
	}
	if fastErr != nil || fastCode != 0 {
		if log != nil {
			log(fmt.Sprintf("[import-upgrade] fast Doctor failed (exit %d); retrying full Doctor", fastCode))
		}
		fullCode, _, _, fullErr := runOpenClawCLI(ctx, OpenClawBinary, []string{"doctor", "--fix", "--non-interactive"}, cliEnv, 5*time.Minute)
		if err := checkCurrent(); err != nil {
			return err
		}
		if fullErr != nil || fullCode != 0 {
			return fmt.Errorf("import full PostgreSQL repair failed (exit %d)", fullCode)
		}
		if _, err := verifyMetadata(true); err != nil {
			return err
		}
		if log != nil {
			log("[import-upgrade] full Doctor repair completed and metadata verified")
		}
		return nil
	}
	_, err = verifyMetadata(true)
	return err
}

func prepareUserSystemStore(
	ctx context.Context,
	root, podUID, expectedAuth string,
	hasAuth bool,
	readAuth func(context.Context) (string, bool, error),
	env map[string]string,
	assertCurrent func() error,
	log func(string),
) error {
	checkCurrent := func() error {
		if err := assertCurrent(); err != nil {
			return err
		}
		if hasAuth && readAuth != nil {
			nextAuth, _, err := readAuth(ctx)
			if err != nil {
				return err
			}
			if nextAuth != expectedAuth {
				return errors.New("User system-store allocation changed")
			}
		}
		return nil
	}
	if err := checkCurrent(); err != nil {
		return err
	}
	anchorPath := filepath.Join(root, "agents", unmatchedRouteAgentID, "agent", "openclaw-agent.sqlite")
	info, err := os.Lstat(anchorPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	absAnchor, _ := filepath.Abs(anchorPath)
	realAnchor, rerr := filepath.EvalSymlinks(anchorPath)
	st, ok := info.Sys().(*syscall.Stat_t)
	if !info.Mode().IsRegular() || !ok || st.Nlink != 1 || rerr != nil || realAnchor != absAnchor {
		return errors.New("User system agent anchor is not canonical")
	}
	if err := assertFilesNotHeld(sqliteFamily(anchorPath), procRootPath, true); err != nil {
		return err
	}
	ops := runtimerestore.NodeAnchorOps{LookupEnv: envLookupMap(env)}
	anchor, err := ops.ReadPostgresAgentAnchor(ctx, anchorPath)
	if err != nil {
		return err
	}
	if anchor == nil {
		return errors.New("User system agent requires a PostgreSQL anchor")
	}
	if err := upgradeImportedAgentStores(ctx, []importedAgentStore{{
		agentID:    unmatchedRouteAgentID,
		anchorPath: anchorPath,
		storeID:    anchor.StoreID,
		schema:     anchor.Schema,
	}}, env, checkCurrent, log); err != nil {
		return err
	}
	return checkCurrent()
}

func isStandalonePostgresAnchor(ctx context.Context, file string, lookup func(string) string) bool {
	anchor, err := (runtimerestore.NodeAnchorOps{LookupEnv: lookup}).ReadPostgresAgentAnchor(ctx, file)
	return err == nil && anchor != nil
}

func preservePrelaunchAgentAnchors(ctx context.Context, stateDir, slug, procRoot string, lookup func(string) string, log func(string)) error {
	root, err := filepath.EvalSymlinks(stateDir)
	if err != nil {
		return err
	}
	agentsDir := filepath.Join(root, "agents")
	agentRoot, err := os.Lstat(agentsDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if !agentRoot.IsDir() {
		return errors.New("Builder prelaunch requires a canonical agent directory")
	}
	entries, err := os.ReadDir(agentsDir)
	if err != nil {
		return err
	}
	type anchorCandidate struct {
		agentID string
		file    string
		snap    fileByteSnapshot
		family  []string
	}
	var candidates []anchorCandidate
	var heldCheck []string
	for _, entry := range entries {
		aid := entry.Name()
		if !prelaunchAgentIDRe.MatchString(aid) || !sysconfig.AgentIDBelongsToConfigOwner(aid, slug) {
			continue
		}
		file := runtimerestore.AgentStorePath(root, aid)
		info, lerr := os.Lstat(file)
		if lerr != nil {
			if errors.Is(lerr, os.ErrNotExist) {
				continue
			}
			return lerr
		}
		realFile, rerr := filepath.EvalSymlinks(file)
		st, ok := info.Sys().(*syscall.Stat_t)
		if !info.Mode().IsRegular() || !ok || st.Nlink != 1 || rerr != nil || realFile != file {
			return fmt.Errorf("Builder prelaunch agent store is not canonical: %s", aid)
		}
		if !isStandalonePostgresAnchor(ctx, file, lookup) {
			continue
		}
		family := sqliteFamily(file)
		for _, sf := range family[1:] {
			if _, serr := os.Lstat(sf); serr == nil {
				return fmt.Errorf("Builder prelaunch agent anchor has a SQLite sidecar: %s", aid)
			} else if !errors.Is(serr, os.ErrNotExist) {
				return serr
			}
		}
		snap, err := captureFileByteSnapshot(file)
		if err != nil {
			return err
		}
		candidates = append(candidates, anchorCandidate{agentID: aid, file: file, snap: snap, family: family})
		heldCheck = append(heldCheck, family...)
	}
	if len(candidates) == 0 {
		return nil
	}
	if err := assertFilesNotHeld(heldCheck, procRoot, false); err != nil {
		return err
	}
	archiveRoot := filepath.Join(root, ".octogee-prelaunch-anchors")
	if err := os.MkdirAll(archiveRoot, 0o700); err != nil {
		return err
	}
	if realArchive, err := filepath.EvalSymlinks(archiveRoot); err != nil || realArchive != archiveRoot {
		return errors.New("Builder prelaunch anchor backup directory is not canonical")
	}
	archive, err := mkdirHeldArchive(archiveRoot)
	if err != nil {
		return err
	}
	for _, c := range candidates {
		cur, err := captureFileByteSnapshot(c.file)
		if err != nil {
			return fmt.Errorf("Builder prelaunch agent anchor changed before backup: %s", c.agentID)
		}
		realCur, rerr := filepath.EvalSymlinks(c.file)
		if !sameFileByteSnapshot(c.snap, cur) || rerr != nil || realCur != c.file {
			return fmt.Errorf("Builder prelaunch agent anchor changed before backup: %s", c.agentID)
		}
		for _, sf := range c.family[1:] {
			if _, serr := os.Lstat(sf); serr == nil {
				return fmt.Errorf("Builder prelaunch agent anchor changed before backup: %s", c.agentID)
			}
		}
		if err := os.Rename(c.file, filepath.Join(archive, c.agentID+".sqlite")); err != nil {
			return err
		}
	}
	preserved := make([]string, len(candidates))
	for i, c := range candidates {
		preserved[i] = c.agentID + ".sqlite"
	}
	prunePriorHeldPrelaunchAnchors(archiveRoot, filepath.Base(archive), preserved)
	if log != nil {
		log(fmt.Sprintf("[system_config] %s: preserved %d prelaunch agent anchor(s)", slug, len(candidates)))
	}
	return nil
}

func prunePriorHeldPrelaunchAnchors(archiveRoot, keepDir string, fileNames []string) {
	entries, err := os.ReadDir(archiveRoot)
	if err != nil {
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		if name == keepDir || !entry.IsDir() || !prelaunchArchiveDirRe.MatchString(name) {
			continue
		}
		dirPath := filepath.Join(archiveRoot, name)
		info, err := os.Lstat(dirPath)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		for _, fn := range fileNames {
			_ = os.Remove(filepath.Join(dirPath, fn))
		}
		if rem, err := os.ReadDir(dirPath); err == nil && len(rem) == 0 {
			_ = os.Remove(dirPath)
		}
	}
}

func mkdirHeldArchive(archiveRoot string) (string, error) {
	const alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	var raw [6]byte
	for range 64 {
		if _, err := rand.Read(raw[:]); err != nil {
			return "", err
		}
		var suffix [6]byte
		for i, b := range raw {
			suffix[i] = alphabet[int(b)%len(alphabet)]
		}
		candidate := filepath.Join(archiveRoot, "held-"+string(suffix[:]))
		err := os.Mkdir(candidate, 0o700)
		if err == nil {
			return candidate, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return "", err
		}
	}
	return "", errors.New("failed to allocate prelaunch anchor archive directory")
}

func localStateStoreKind(ctx context.Context, stateDir string, lookup func(string) string) runtimerestore.LocalStateStoreKind {
	file := runtimerestore.LocalStateStorePath(stateDir)
	if _, err := os.Stat(file); err != nil {
		return runtimerestore.StateStoreAbsent
	}
	if isStandalonePostgresAnchor(ctx, file, lookup) {
		return runtimerestore.StateStoreAnchor
	}
	return runtimerestore.StateStoreSQLite
}

func prepareIsolatedPrelaunchConfig(ctx context.Context, openclawDir, slug string, env map[string]string, log func(string)) error {
	lookup := envLookupMap(env)
	if _, err := sysconfiglease.DisableSystemConfigWatch(ctx, openclawDir, slug, sysconfiglease.WatchFenceOptions{RuntimeProjection: true}); err != nil {
		return err
	}
	_ = os.Remove(filepath.Join(openclawDir, "customers", slug, ".system", ".mounted"))
	accepted, err := sysconfig.ReadAcceptedUserConfig(openclawDir, lookup)
	if err != nil {
		return err
	}
	if _, err := prebootconfig.ApplyPreBootPatches(accepted, lookup, log, prebootconfig.PatchOptions{
		StateStore: localStateStoreKind(ctx, openclawDir, lookup),
	}); err != nil {
		return err
	}

	tmpPolicyDir, err := os.MkdirTemp(openclawDir, ".prelaunch-policy-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmpPolicyDir) }()
	tmpCfgPath := filepath.Join(tmpPolicyDir, "openclaw.json")
	encodedAcc, err := json.Marshal(accepted)
	if err != nil {
		return err
	}
	if err := os.WriteFile(tmpCfgPath, encodedAcc, 0o600); err != nil {
		return err
	}

	nodeBin := "/usr/local/bin/node"
	if _, err := os.Stat(nodeBin); err != nil {
		nodeBin = "node"
	}
	policyScript := prelaunchPolicyDefaultScript
	if override := strings.TrimSpace(env["GATEWAY_CLASS_POLICY_PATH"]); override != "" {
		policyScript = override
	}
	policyEnv := maps.Clone(env)
	policyEnv["GATEWAY_CLASS"] = "isolated"
	policyEnv["OPENCLAW_DIR"] = openclawDir
	policyCmd := exec.CommandContext(ctx, nodeBin, policyScript, tmpCfgPath)
	policyCmd.Env = envSliceFromMap(policyEnv)
	var pStderr bytes.Buffer
	policyCmd.Stderr = &pStderr
	if err := policyCmd.Run(); err != nil {
		msg := strings.TrimSpace(pStderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("Gateway class policy failed: %s", msg)
	}
	appliedBytes, err := os.ReadFile(tmpCfgPath)
	if err != nil {
		return err
	}
	var config map[string]any
	if err := json.Unmarshal(appliedBytes, &config); err != nil || config == nil {
		return errors.New("Gateway class policy left an unreadable isolated prelaunch config")
	}

	acceptedAgentIDs := sysconfig.AgentIDsFromConfigMap(config)
	safeDefault := prebootconfig.BuildSafeDefaultAgent(lookup)
	delete(safeDefault, "id")

	agents, _ := config["agents"].(map[string]any)
	if agents == nil {
		agents = map[string]any{}
	}
	delete(agents, "list")
	agents["entries"] = map[string]any{safeDefaultAgentID: safeDefault}
	agents["ownership"] = "explicit"
	defaults, _ := agents["defaults"].(map[string]any)
	if defaults == nil {
		defaults = map[string]any{}
	} else {
		defaults = maps.Clone(defaults)
	}
	defaults["authInheritance"] = map[string]any{"agentId": safeDefaultAgentID}
	defaults["systemAgent"] = map[string]any{"agentId": safeDefaultAgentID}
	agents["defaults"] = defaults
	config["agents"] = agents
	config["bindings"] = []any{}

	if channels, ok := config["channels"].(map[string]any); ok {
		for chID, rawCh := range channels {
			entry, ok := rawCh.(map[string]any)
			if !ok || entry == nil {
				continue
			}
			_, hasBotToken := entry["botToken"]
			if chID == "mattermost" && !hasBotToken {
				if entry["enabled"] != false {
					entry["enabled"] = true
				}
			} else {
				entry["enabled"] = false
			}
			if accts, ok := entry["accounts"].(map[string]any); ok {
				for _, rawAcct := range accts {
					if acct, ok := rawAcct.(map[string]any); ok && acct != nil {
						acct["enabled"] = false
					}
				}
			}
		}
	}
	cronMap, _ := config["cron"].(map[string]any)
	if cronMap == nil {
		cronMap = map[string]any{}
	} else {
		cronMap = maps.Clone(cronMap)
	}
	cronMap["enabled"] = false
	config["cron"] = cronMap
	if talkMap, ok := config["talk"].(map[string]any); ok && talkMap != nil {
		clonedTalk := maps.Clone(talkMap)
		clonedTalk["agentId"] = safeDefaultAgentID
		config["talk"] = clonedTalk
	}

	if err := writeIsolatedPrelaunchConfig(ctx, openclawDir, config, acceptedAgentIDs, env); err != nil {
		return err
	}
	return preservePrelaunchAgentAnchors(ctx, openclawDir, slug, procRootPath, lookup, log)
}

func writeIsolatedPrelaunchConfig(ctx context.Context, openclawDir string, config map[string]any, acceptedAgentIDs []string, env map[string]string) error {
	delete(config, "meta")
	agents, _ := config["agents"].(map[string]any)
	entries, _ := agents["entries"].(map[string]any)
	configPath := filepath.Join(openclawDir, "system_config", "openclaw.json")
	curRaw, err := os.ReadFile(configPath)
	if err != nil {
		return errors.New("Isolated prelaunch requires a readable current config")
	}
	var current map[string]any
	if err := json.Unmarshal(curRaw, &current); err != nil || current == nil {
		return errors.New("Isolated prelaunch requires a readable current config")
	}
	if prebootconfig.RemoveRetiredCompactionMode(current) {
		pretty, _ := json.MarshalIndent(current, "", "  ")
		_ = atomicfile.ReplaceFileAtomically(configPath, append(pretty, '\n'), 0o600)
	}
	dropIDs := map[string]bool{}
	for _, id := range acceptedAgentIDs {
		dropIDs[id] = true
	}
	for _, id := range sysconfig.AgentIDsFromConfigMap(current) {
		dropIDs[id] = true
	}
	for id := range dropIDs {
		if id != safeDefaultAgentID {
			entries[id] = nil
		}
	}
	for key := range current {
		if key != "meta" {
			if _, exists := config[key]; !exists {
				config[key] = nil
			}
		}
	}
	if curAgents, ok := current["agents"].(map[string]any); ok {
		for key := range curAgents {
			if key != "list" {
				if _, exists := agents[key]; !exists {
					agents[key] = nil
				}
			}
		}
	}
	var replacePaths []string
	for k, v := range config {
		if k != "agents" && v != nil {
			replacePaths = append(replacePaths, k)
		}
	}
	for k, v := range agents {
		if k != "entries" && v != nil {
			replacePaths = append(replacePaths, "agents."+k)
		}
	}
	replacePaths = append(replacePaths, "agents.entries."+safeDefaultAgentID)
	sort.Strings(replacePaths)

	tmpPatchDir, err := os.MkdirTemp(openclawDir, ".prelaunch-config-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmpPatchDir) }()
	patchFile := filepath.Join(tmpPatchDir, "patch.json")
	patchBytes, err := json.Marshal(config)
	if err != nil {
		return err
	}
	if err := os.WriteFile(patchFile, patchBytes, 0o600); err != nil {
		return err
	}
	args := []string{"config", "patch", "--file", patchFile, "--allow-size-drop"}
	for _, rp := range replacePaths {
		args = append(args, "--replace-path", rp)
	}
	cliEnv := maps.Clone(env)
	cliEnv["OPENCLAW_STATE_DIR"] = openclawDir
	cliEnv["OPENCLAW_CONFIG_PATH"] = configPath
	code, _, stderr, runErr := runOpenClawCLI(ctx, OpenClawBinary, args, cliEnv, 2*time.Minute)
	if runErr != nil || code != 0 {
		msg := strings.TrimSpace(servicelogger.RedactSecrets(string(stderr)))
		if len(msg) > 2000 {
			msg = msg[:2000]
		}
		if msg != "" {
			msg = ": " + msg
		}
		return fmt.Errorf("Native isolated prelaunch config write failed (exit %d)%s", code, msg)
	}
	return nil
}

func configEngine(cfg map[string]any, family string) (string, error) {
	dbMap, _ := cfg["database"].(map[string]any)
	fams, _ := dbMap["families"].(map[string]any)
	famCfg, _ := fams[family].(map[string]any)
	sel, _ := famCfg["engine"].(string)
	if sel == "" {
		sel, _ = dbMap["engine"].(string)
	}
	if sel == "" {
		sel = "sqlite"
	}
	if sel != "sqlite" && sel != "postgres" {
		return "", fmt.Errorf("Invalid database engine for %s", family)
	}
	return sel, nil
}

func durableStorePaths(stateDir, family string, cfg map[string]any, slug string) ([]string, error) {
	if family == "state" {
		return []string{runtimerestore.LocalStateStorePath(stateDir)}, nil
	}
	if family == "agent" {
		var out []string
		for _, id := range sysconfig.AgentIDsFromConfigMap(cfg) {
			if id == unmatchedRouteAgentID || sysconfig.AgentIDBelongsToSlug(id, slug) {
				out = append(out, runtimerestore.AgentStorePath(stateDir, id))
			}
		}
		return out, nil
	}
	p, err := runtimerestore.AuxiliaryStorePath(stateDir, family)
	if err != nil {
		return nil, err
	}
	return []string{p}, nil
}

func migrateUserStores(ctx context.Context, env map[string]string, assertHeld func() error, log func(string)) error {
	lookup := envLookupMap(env)
	slug, _ := identity.UserClaimSlug(lookup)
	gatewayID := strings.TrimSpace(env["GATEWAY_ID"])
	podUID := strings.TrimSpace(env["POD_UID"])
	if !identity.IsIsolatedGatewayClassValue(env["GATEWAY_CLASS"]) || slug == "" || gatewayID == "" || podUID == "" {
		return errors.New("Store migration requires a claimed isolated allocation")
	}
	stateDir := openclawStateRoot(env, "")
	configPath := filepath.Join(stateDir, "system_config", "openclaw.json")
	if filepath.Clean(env["OPENCLAW_CONFIG_PATH"]) != configPath {
		return errors.New("Store migration requires the active durable user system_config")
	}
	if err := assertHeld(); err != nil {
		return err
	}
	manifest := filepath.Join(stateDir, "recovery", "database-port", "manifest.json")
	if _, err := os.Stat(manifest); err == nil {
		return errors.New("Active native database port recovery requires native --resume or --rollback before retrying migration")
	}
	readCfg := func() (map[string]any, []byte, error) {
		raw, err := os.ReadFile(configPath)
		if err != nil {
			return nil, nil, err
		}
		var cfg map[string]any
		if err := json.Unmarshal(raw, &cfg); err != nil {
			return nil, nil, err
		}
		return cfg, raw, nil
	}
	if err := runtimerestore.AssertUserStorePath(stateDir, configPath); err != nil {
		return err
	}
	cfg, _, err := readCfg()
	if err != nil {
		return err
	}
	allFamilies := append([]string{"state", "agent"}, runtimerestore.AuxiliaryFamilies...)
	assertPaths := func(c map[string]any) error {
		for _, fam := range allFamilies {
			paths, err := durableStorePaths(stateDir, fam, c, slug)
			if err != nil {
				return err
			}
			for _, p := range paths {
				if err := runtimerestore.AssertUserStorePath(stateDir, p); err != nil {
					return err
				}
			}
		}
		for _, extra := range []string{configPath, filepath.Join(stateDir, builderStoreMigrationFile), manifest} {
			if err := runtimerestore.AssertUserStorePath(stateDir, extra); err != nil {
				return err
			}
		}
		return nil
	}
	if err := assertPaths(cfg); err != nil {
		return err
	}

	var sqliteFamilies []string
	for _, fam := range allFamilies {
		eng, err := configEngine(cfg, fam)
		if err != nil {
			return err
		}
		if eng == "sqlite" {
			sqliteFamilies = append(sqliteFamilies, fam)
		}
	}
	pendingPath := filepath.Join(stateDir, builderStoreMigrationFile)
	pendingID := map[string]any{"gatewayId": gatewayID, "slug": slug, "podUid": podUID}
	if _, statErr := os.Stat(pendingPath); statErr == nil {
		rawPend, err := os.ReadFile(pendingPath)
		if err != nil {
			return err
		}
		var saved map[string]any
		if json.Unmarshal(rawPend, &saved) != nil ||
			saved["gatewayId"] != gatewayID ||
			saved["slug"] != slug ||
			saved["podUid"] != podUID {
			return errors.New("Pending store migration belongs to another user")
		}
	} else {
		encPend, _ := json.Marshal(pendingID)
		f, err := os.OpenFile(pendingPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		_, werr := f.Write(encPend)
		_ = f.Close()
		if werr != nil {
			return werr
		}
	}

	cliEnv := maps.Clone(env)
	cliEnv["OPENCLAW_STATE_DIR"] = stateDir
	heldCmd := func(args []string) ([]byte, error) {
		if err := assertHeld(); err != nil {
			return nil, err
		}
		code, stdout, _, runErr := runOpenClawCLI(ctx, OpenClawBinary, args, cliEnv, 5*time.Minute)
		if runErr != nil || code != 0 {
			return nil, fmt.Errorf("Native %s %s failed (exit %d); inspect native diagnostics before retrying", args[0], args[1], code)
		}
		if err := assertHeld(); err != nil {
			return nil, err
		}
		return stdout, nil
	}

	if len(sqliteFamilies) > 0 {
		if _, err := heldCmd([]string{"doctor", "--fix", "--non-interactive"}); err != nil {
			return err
		}
		afterDoctor, cfgBeforeBytes, err := readCfg()
		if err != nil {
			return err
		}
		for _, fam := range allFamilies {
			beforeEng, _ := configEngine(cfg, fam)
			afterEng, err := configEngine(afterDoctor, fam)
			if err != nil || afterEng != beforeEng {
				return errors.New("Doctor changed database engine selection; inspect before retrying")
			}
		}
		inventories := map[string][]string{}
		for _, fam := range sqliteFamilies {
			paths, err := durableStorePaths(stateDir, fam, afterDoctor, slug)
			if err != nil {
				return err
			}
			allowed := map[string]bool{}
			for _, p := range paths {
				allowed[p] = true
			}
			invRaw, err := heldCmd([]string{"database", "port", "--family", fam, "--to", "postgres", "--dry-run", "--json"})
			if err != nil {
				return err
			}
			var inv struct {
				Phase      string   `json:"phase"`
				Family     string   `json:"family"`
				Engine     string   `json:"engine"`
				To         string   `json:"to"`
				Stores     []string `json:"stores"`
				Migrations []any    `json:"migrations"`
			}
			if err := json.Unmarshal(invRaw, &inv); err != nil ||
				inv.Phase != "preflight" || inv.Family != fam ||
				inv.Engine != "sqlite" || inv.To != "postgres" ||
				len(inv.Migrations) != 0 {
				return fmt.Errorf("Invalid or unmigrated native inventory for %s; run native Doctor while held", fam)
			}
			seenInv := map[string]bool{}
			for _, st := range inv.Stores {
				if st == "" || !allowed[st] || seenInv[st] {
					return fmt.Errorf("%s inventory contains a store without a supported durable anchor path", fam)
				}
				seenInv[st] = true
			}
			inventories[fam] = inv.Stores
		}
		_, cfgNowBytes, err := readCfg()
		if err != nil || !bytes.Equal(cfgNowBytes, cfgBeforeBytes) {
			return errors.New("User config changed during native inventory; retry while held")
		}
		for _, fam := range sqliteFamilies {
			if err := assertPaths(afterDoctor); err != nil {
				return err
			}
			stores := inventories[fam]
			if len(stores) > 0 {
				portRaw, err := heldCmd([]string{"database", "port", "--family", fam, "--to", "postgres", "--json"})
				if err != nil {
					return err
				}
				var res struct {
					Phase  string   `json:"phase"`
					Engine string   `json:"engine"`
					Family string   `json:"family"`
					Stores []string `json:"stores"`
				}
				if err := json.Unmarshal(portRaw, &res); err != nil ||
					res.Phase != "complete" || res.Engine != "postgres" || res.Family != fam ||
					len(res.Stores) != len(stores) {
					return fmt.Errorf("Native %s port did not complete the inventoried stores", fam)
				}
				for _, f := range stores {
					if !slices.Contains(res.Stores, f) {
						return fmt.Errorf("Native %s port did not complete the inventoried stores", fam)
					}
					if !isStandalonePostgresAnchor(ctx, f, lookup) {
						return fmt.Errorf("Native %s port did not publish its PostgreSQL anchor", fam)
					}
				}
			} else {
				expFlag := []string{"--expect-current-absent"}
				if fams, _ := afterDoctor["database"].(map[string]any)["families"].(map[string]any); fams != nil {
					if famCfg, _ := fams[fam].(map[string]any); famCfg != nil {
						if _, has := famCfg["engine"]; has {
							expFlag = []string{"--expect-current-json", `"sqlite"`}
						}
					}
				}
				args := append([]string{"config", "set", fmt.Sprintf("database.families.%s.engine", fam), `"postgres"`, "--strict-json"}, expFlag...)
				if _, err := heldCmd(args); err != nil {
					return err
				}
			}
			if log != nil {
				log(fmt.Sprintf("[user-stores] migrated %s to PostgreSQL (%d retained stores)", fam, len(stores)))
			}
		}
	}

	repaired, _, err := readCfg()
	if err != nil {
		return err
	}
	for _, fam := range allFamilies {
		if eng, err := configEngine(repaired, fam); err != nil || eng != "postgres" {
			return errors.New("Native config writer did not leave every user family on PostgreSQL")
		}
	}
	if err := assertHeld(); err != nil {
		return err
	}
	broker := fleetbroker.NewClient(gatewayID, strings.TrimSpace(env["GATEWAY_REVISION_ID"]), fleetbroker.ClientOptions{LookupEnv: lookup})
	if err := prestopflush.CheckpointUserStoreAnchors(ctx, prestopflush.CheckpointUserAnchorsDeps{
		StateDir:  stateDir,
		Slug:      slug,
		GatewayID: gatewayID,
		Config:    repaired,
		Broker:    broker,
	}); err != nil {
		return err
	}
	if err := assertHeld(); err != nil {
		return err
	}
	if _, err := prebootconfig.ApplyPreBootPatches(repaired, lookup, log, prebootconfig.PatchOptions{
		StateStore: localStateStoreKind(ctx, stateDir, lookup),
	}); err != nil {
		return err
	}
	pretty, err := json.MarshalIndent(repaired, "", "  ")
	if err != nil {
		return err
	}
	if err := atomicfile.ReplaceFileAtomically(configPath, append(pretty, '\n'), 0o600); err != nil {
		return err
	}
	if _, err := sysconfig.CheckpointDurableSystemConfigForSlug(slug, sysconfig.SyncOptions{
		OpenClawDir: stateDir,
		LookupEnv:   lookup,
		Log:         log,
	}); err != nil {
		return err
	}
	if err := assertHeld(); err != nil {
		return err
	}
	persisted, _, err := readCfg()
	if err != nil {
		return err
	}
	for _, fam := range allFamilies {
		if eng, err := configEngine(persisted, fam); err != nil || eng != "postgres" {
			return errors.New("User store selection changed during durable checkpoint; migration remains incomplete")
		}
	}
	if err := os.Remove(pendingPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if log != nil {
		log("[user-stores] store anchors and PostgreSQL config durably recorded; user remains held")
	}
	return nil
}

func callProcessSupervisorSocket(ctx context.Context, openclawDir string, req any) (GateState, error) {
	socketPath := filepath.Join(openclawDir, SurgeOpenClawProcessSocketFile)
	body, err := json.Marshal(req)
	if err != nil {
		return GateState{}, err
	}
	client := &http.Client{
		Transport: &http.Transport{
			DisableKeepAlives: true,
			DialContext: func(c context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(c, "unix", socketPath)
			},
		},
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://unix/", bytes.NewReader(body))
	if err != nil {
		return GateState{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(httpReq)
	if err != nil {
		return GateState{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if err != nil {
		return GateState{}, err
	}
	if resp.StatusCode != http.StatusOK {
		var errBody struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &errBody) == nil && errBody.Error != "" {
			return GateState{}, errors.New(errBody.Error)
		}
		return GateState{}, fmt.Errorf("surge OpenClaw process supervisor returned HTTP %d", resp.StatusCode)
	}
	return ParseGateState(raw)
}

func RunMigrateUserStoresCommand(args []string) int {
	return runMigrateUserStoresCommand(args, callProcessSupervisorSocket)
}

func runMigrateUserStoresCommand(args []string, call func(context.Context, string, any) (GateState, error)) int {
	fs := flag.NewFlagSet("migrate-user-stores", flag.ContinueOnError)
	expectedPodUID := fs.String("expected-pod-uid", "", "source pod UID")
	apply := fs.Bool("apply", false, "apply migration")
	resume := fs.Bool("resume", false, "resume after migration")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if !*apply || *expectedPodUID == "" || !identity.IsIsolatedGatewayClassValue(os.Getenv("GATEWAY_CLASS")) {
		fmt.Fprintln(os.Stderr, "User store migration failed: Run on the retained source user: migrate-user-stores.ts --expected-pod-uid=<source UID> --apply")
		return 1
	}
	stateDir := openclawStateRoot(environMap(), "")
	ctx := context.Background()
	held, err := call(ctx, stateDir, map[string]any{
		"action":         "migrate-builder-stores",
		"expectedPodUid": *expectedPodUID,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "User store migration failed: %v\n", err)
		return 1
	}
	state := held
	next := "Migration complete. user remains held; rerun with --resume to start it."
	if *resume {
		state, err = call(ctx, stateDir, map[string]any{
			"action": "permit-normal",
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "User store migration failed: %v\n", err)
			return 1
		}
		next = "Migration complete; user resumed."
	}
	out, _ := json.Marshal(map[string]any{
		"gatewayId": os.Getenv("GATEWAY_ID"),
		"podUid":    state.PodUID,
		"mode":      state.Mode,
		"phase":     state.Phase,
		"next":      next,
	})
	fmt.Println(string(out))
	return 0
}

var _ = sha256.Size
var _ = hex.EncodeToString
