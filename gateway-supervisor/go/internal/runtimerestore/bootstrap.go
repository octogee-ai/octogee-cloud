package runtimerestore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
)

const (
	initialStateFilename        = ".builder-native-initial-state.json"
	nativeStopGraceMs           = 60_000
	nativeReadinessTimeoutMs    = 3 * 60_000
	ephemeralReadinessTimeoutMs = 5 * 60_000
)

var (
	hex64Re        = regexp.MustCompile(`^[a-f0-9]{64}$`)
	databaseFiles  = map[string]bool{"openclaw.sqlite": true, "openclaw.sqlite.seal": true, "openclaw.sqlite-wal": true, "openclaw.sqlite-shm": true, "openclaw.sqlite-journal": true}
	generatedFiles = map[string]bool{
		"models.json":                  true,
		".platform-openai-managed":     true,
		".platform-openrouter-managed": true,
		".platform-vertex-managed":     true,
		".platform-meta-managed":       true,
	}
	nativeHostDirectories = []string{"state", "client", "agents"}
)

func absent(file string) (bool, error) {
	_, err := os.Lstat(file)
	if err == nil {
		return false, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	return false, err
}

func readDirIfPresent(dir string) ([]os.DirEntry, bool, error) {
	info, err := os.Lstat(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []os.DirEntry{}, true, nil
		}
		return nil, false, err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, false, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, false, err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	return entries, true, nil
}

// IsGeneratedAgentFile recognizes files generated directly under agent/ before first use.
func IsGeneratedAgentFile(name string) bool { return generatedFiles[name] }

func onlyGeneratedAgentFiles(stateDir, agentID string) (bool, error) {
	root := filepath.Join(stateDir, "agents", agentID)
	dirs, ok, err := readDirIfPresent(root)
	if err != nil || !ok {
		return false, err
	}
	for _, entry := range dirs {
		if entry.Name() != "agent" || !entry.IsDir() {
			return false, nil
		}
	}
	files, ok, err := readDirIfPresent(filepath.Join(root, "agent"))
	if err != nil || !ok {
		return false, err
	}
	for _, entry := range files {
		if !entry.Type().IsRegular() || !IsGeneratedAgentFile(entry.Name()) {
			return false, nil
		}
	}
	return true, nil
}

func fingerprintClient(stateDir string) (string, bool, error) {
	clientDir := filepath.Join(stateDir, "client")
	info, err := os.Lstat(clientDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "client-absent", true, nil
		}
		return "", false, err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", false, nil
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "", false, nil
	}
	h := sha256.New()
	header, _ := json.Marshal([]any{"client", uint64(st.Dev), uint64(st.Ino)})
	h.Write(header)
	entries, err := os.ReadDir(clientDir)
	if err != nil {
		return "", false, err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			return "", false, nil
		}
		raw, err := os.ReadFile(filepath.Join(clientDir, entry.Name()))
		if err != nil {
			return "", false, err
		}
		if (strings.HasSuffix(entry.Name(), "-wal") || strings.HasSuffix(entry.Name(), "-journal")) && len(raw) != 0 {
			return "", false, nil
		}
		itemHdr, _ := json.Marshal([]any{entry.Name(), len(raw)})
		h.Write(itemHdr)
		h.Write(raw)
	}
	return hex.EncodeToString(h.Sum(nil)), true, nil
}

func fingerprintNativeInitialState(stateDir string) (string, bool, error) {
	rootInfo, err := os.Lstat(stateDir)
	if err != nil || !rootInfo.IsDir() || rootInfo.Mode()&os.ModeSymlink != 0 {
		return "", false, err
	}
	dir := filepath.Join(stateDir, "state")
	dirInfo, err := os.Lstat(dir)
	if err != nil || !dirInfo.IsDir() || dirInfo.Mode()&os.ModeSymlink != 0 {
		return "", false, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", false, err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	hasSQLite := false
	for _, entry := range entries {
		if entry.Name() == stateStoreBasename {
			hasSQLite = true
		}
		if !entry.Type().IsRegular() || !databaseFiles[entry.Name()] {
			return "", false, nil
		}
	}
	if !hasSQLite {
		return "", false, nil
	}
	realStateDir, err := filepath.EvalSymlinks(stateDir)
	if err != nil {
		return "", false, err
	}
	st, ok := dirInfo.Sys().(*syscall.Stat_t)
	if !ok {
		return "", false, nil
	}
	hdr, _ := json.Marshal([]any{realStateDir, uint64(st.Dev), uint64(st.Ino)})
	h := sha256.New()
	h.Write(hdr)
	for _, entry := range entries {
		raw, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			return "", false, err
		}
		if (strings.HasSuffix(entry.Name(), "-wal") || strings.HasSuffix(entry.Name(), "-journal")) && len(raw) != 0 {
			return "", false, nil
		}
		itemHdr, _ := json.Marshal([]any{entry.Name(), len(raw)})
		h.Write(itemHdr)
		h.Write(raw)
	}
	clientHash, okClient, err := fingerprintClient(stateDir)
	if err != nil || !okClient {
		return "", false, err
	}
	h.Write([]byte(clientHash))
	return hex.EncodeToString(h.Sum(nil)), true, nil
}

func RecordIsolatedNativeInitialState(stateDir, podUID string) error {
	if podUID == "" {
		return nil
	}
	sum, ok, err := fingerprintNativeInitialState(stateDir)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("Fresh Native host state is not closed and canonical")
	}
	file := filepath.Join(stateDir, initialStateFilename)
	tmp := fmt.Sprintf("%s.%s.tmp", file, newUUIDv4())
	payload, _ := json.Marshal(map[string]any{
		"version": 2,
		"podUid":  podUID,
		"sha256":  sum,
	})
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, wErr := f.Write(payload)
	cErr := f.Close()
	if wErr != nil || cErr != nil {
		_ = os.Remove(tmp)
		if wErr != nil {
			return wErr
		}
		return cErr
	}
	defer func() { _ = os.Remove(tmp) }()
	return os.Rename(tmp, file)
}

func isolatedNativeInitialStateMatches(stateDir, podUID string) (bool, error) {
	if podUID == "" {
		return false, nil
	}
	file := filepath.Join(stateDir, initialStateFilename)
	f, err := os.OpenFile(file, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ELOOP) {
			return false, nil
		}
		return false, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > 1024 {
		return false, err
	}
	raw, err := io.ReadAll(io.LimitReader(f, 1025))
	if err != nil || len(raw) > 1024 {
		return false, err
	}
	var parsed struct {
		Version int    `json:"version"`
		PodUID  string `json:"podUid"`
		SHA256  string `json:"sha256"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return false, nil
	}
	if parsed.Version != 2 || parsed.PodUID != podUID || !hex64Re.MatchString(parsed.SHA256) {
		return false, nil
	}
	fp, ok, err := fingerprintNativeInitialState(stateDir)
	if err != nil || !ok {
		return false, err
	}
	return parsed.SHA256 == fp, nil
}

func UninitializedUserState(stateDir string, agentIDs []string, podUID string) (bool, error) {
	stateEntries, okState, err := readDirIfPresent(filepath.Join(stateDir, "state"))
	if err != nil || !okState {
		return false, err
	}
	agentsEntries, okAgents, err := readDirIfPresent(filepath.Join(stateDir, "agents"))
	if err != nil || !okAgents {
		return false, err
	}
	clientEntries, okClient, err := readDirIfPresent(filepath.Join(stateDir, "client"))
	if err != nil || !okClient {
		return false, err
	}
	stateEmpty := len(stateEntries) == 0 && len(clientEntries) == 0
	if !stateEmpty {
		matches, err := isolatedNativeInitialStateMatches(stateDir, podUID)
		if err != nil || !matches {
			return false, err
		}
	}
	for _, entry := range agentsEntries {
		if !entry.IsDir() {
			return false, nil
		}
	}
	ab1, err := absent(filepath.Join(stateDir, "workspace-identity-ready"))
	if err != nil || !ab1 {
		return false, err
	}
	ab2, err := absent(filepath.Join(stateDir, "workspace-identity-bootstrap.json"))
	if err != nil || !ab2 {
		return false, err
	}
	allIDs := map[string]bool{}
	for _, id := range agentIDs {
		allIDs[id] = true
	}
	for _, entry := range agentsEntries {
		allIDs[entry.Name()] = true
	}
	for id := range allIDs {
		okAgent, err := onlyGeneratedAgentFiles(stateDir, id)
		if err != nil || !okAgent {
			return false, err
		}
	}
	return true, nil
}

func isFreshNativeLayout(stateDir string) (bool, error) {
	uninit, err := UninitializedUserState(stateDir, nil, "")
	if err != nil || !uninit {
		return false, err
	}
	for _, family := range AuxiliaryFamilies {
		store, err := AuxiliaryStorePath(stateDir, family)
		if err != nil {
			return false, err
		}
		for _, suffix := range []string{"", "-wal", "-shm", "-journal", ".seal"} {
			ab, err := absent(store + suffix)
			if err != nil || !ab {
				return false, err
			}
		}
	}
	return true, nil
}

func expectedPostgresAnchor(storeID string) PostgresAnchor {
	short := strings.ReplaceAll(storeID, "-", "")
	if len(short) > 16 {
		short = short[:16]
	}
	return PostgresAnchor{StoreID: storeID, Schema: "octogee_state_" + short}
}

func readPreparationReceipt(file string) (*PostgresAnchor, error) {
	f, err := os.OpenFile(file, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > 128 {
		return nil, errors.New("Invalid Native state preparation receipt")
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Nlink != 1 {
		return nil, errors.New("Invalid Native state preparation receipt")
	}
	raw, err := io.ReadAll(io.LimitReader(f, 129))
	if err != nil {
		return nil, err
	}
	storeID := string(raw)
	if !storeIDV4ShapeRe.MatchString(storeID) {
		return nil, errors.New("Invalid Native state preparation identity")
	}
	anchor := expectedPostgresAnchor(storeID)
	return &anchor, nil
}

func publishPreparationReceipt(file string, anchor PostgresAnchor) error {
	staged := fmt.Sprintf("%s.%s.tmp", file, newUUIDv4())
	f, err := os.OpenFile(staged, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, wErr := f.WriteString(anchor.StoreID)
	cErr := f.Close()
	if wErr != nil || cErr != nil {
		_ = os.Remove(staged)
		if wErr != nil {
			return wErr
		}
		return cErr
	}
	defer func() { _ = os.Remove(staged) }()
	return os.Rename(staged, file)
}

func supportedFreshRuntime(lookup func(string) string) bool {
	if lookup("GATEWAY_CLASS") != "isolated" || strings.TrimSpace(lookup("OPENCLAW_AGENT_STORE_DSN")) == "" {
		return false
	}
	rt := lookup("GATEWAY_RUNTIME_KIND")
	if rt == "gce-vm" {
		return true
	}
	if rt != "cluster" {
		return false
	}
	return strings.TrimSpace(lookup("GATEWAY_ID")) != "" || lookup("GATEWAY_EPHEMERAL_HOME") == "true"
}

func removeInterruptedStage(ctx context.Context, ops AnchorOps, file, staged string, anchor PostgresAnchor) error {
	stageInfo, err := os.Lstat(staged)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if !stageInfo.Mode().IsRegular() {
		return errors.New("Invalid Native PostgreSQL anchor staging file")
	}
	targetInfo, tErr := os.Lstat(file)
	if tErr != nil && !errors.Is(tErr, os.ErrNotExist) {
		return tErr
	}
	stageStat, okS := stageInfo.Sys().(*syscall.Stat_t)
	if errors.Is(tErr, os.ErrNotExist) && okS && stageStat.Nlink == 1 {
		return os.Remove(staged)
	}
	if tErr != nil || !targetInfo.Mode().IsRegular() {
		return errors.New("Interrupted Native PostgreSQL anchor publication does not prove one matching hard link")
	}
	targetStat, okT := targetInfo.Sys().(*syscall.Stat_t)
	if !okS || !okT || targetStat.Dev != stageStat.Dev || targetStat.Ino != stageStat.Ino || targetStat.Nlink != 2 {
		return errors.New("Interrupted Native PostgreSQL anchor publication does not prove one matching hard link")
	}
	actual, err := ops.ReadPostgresAgentAnchor(ctx, file)
	if err != nil || actual == nil || actual.StoreID != anchor.StoreID || actual.Schema != anchor.Schema {
		return errors.New("Interrupted Native PostgreSQL anchor publication does not prove one matching hard link")
	}
	return os.Remove(staged)
}

func prepareBootstrapAnchor(ctx context.Context, ops AnchorOps, stateDir, stateFile string, anchor PostgresAnchor) error {
	staged := filepath.Join(stateDir, fmt.Sprintf(".native-postgres-anchor-%s.tmp", anchor.StoreID))
	if err := AssertUserStorePath(stateDir, filepath.Dir(stateFile)); err != nil {
		return err
	}
	if err := removeInterruptedStage(ctx, ops, stateFile, staged, anchor); err != nil {
		return err
	}
	_ = os.Remove(staged + "-journal")
	if err := AssertUserStorePath(stateDir, stateFile); err != nil {
		return err
	}
	if _, err := os.Lstat(stateFile); errors.Is(err, os.ErrNotExist) {
		fresh, fErr := isFreshNativeLayout(stateDir)
		if fErr != nil {
			return fErr
		}
		if !fresh {
			return errors.New("Local history appeared during pending PostgreSQL preparation")
		}
		if _, err := PublishAnchor(ctx, ops, stateFile, anchor, staged); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	actual, err := ops.ReadPostgresAgentAnchor(ctx, stateFile)
	if err != nil || actual == nil || actual.StoreID != anchor.StoreID || actual.Schema != anchor.Schema {
		return errors.New("Pending PostgreSQL preparation must preserve the existing state anchor")
	}
	return nil
}

func applyBootstrapPostgresDatabaseConfig(config map[string]any, lookup func(string) string) {
	if lookup("GATEWAY_CLASS") != "shared" && !isIsolatedClass(lookup("GATEWAY_CLASS")) {
		return
	}
	current, _ := config["database"].(map[string]any)
	next := map[string]any{}
	for k, v := range current {
		if k != "families" {
			next[k] = v
		}
	}
	pgCfg, _ := next["postgres"].(map[string]any)
	nextPG := map[string]any{}
	for k, v := range pgCfg {
		nextPG[k] = v
	}
	nextPG["connection"] = map[string]any{
		"source":   "env",
		"provider": "default",
		"id":       "OPENCLAW_AGENT_STORE_DSN",
	}
	nextPG["schemaPrefix"] = "octogee"
	next["engine"] = "postgres"
	next["postgres"] = nextPG
	config["database"] = next
}

func resolveOpenClawBin(lookup func(string) string) string {
	if lookup != nil {
		if explicit := strings.TrimSpace(lookup("OPENCLAW_BIN")); explicit != "" {
			return explicit
		}
	}
	if _, err := os.Stat("/usr/local/bin/openclaw"); err == nil {
		return "/usr/local/bin/openclaw"
	}
	return "openclaw"
}

func defaultPrepareJournal(ctx context.Context, ops AnchorOps, stateDir string, lookup func(string) string, anchor PostgresAnchor, markConverged bool) error {
	temporary, err := os.MkdirTemp("", "octogee-state-bootstrap-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(temporary) }()

	configPath := filepath.Join(temporary, "openclaw.json")
	safeEntry := sysconfig.BuildSafeDefaultAgent(func(k string) string {
		if k == "OPENCLAW_DIR" {
			return stateDir
		}
		return ""
	})
	delete(safeEntry, "id")
	cfg := map[string]any{
		"agents": map[string]any{
			"ownership": "explicit",
			"entries":   map[string]any{sysconfig.SafeDefaultAgentID: safeEntry},
		},
		"plugins": map[string]any{"enabled": false, "allow": []any{}},
		"gateway": map[string]any{"mode": "local"},
	}
	applyBootstrapPostgresDatabaseConfig(cfg, lookup)
	rawCfg, _ := json.Marshal(cfg)
	if err := os.WriteFile(configPath, rawCfg, 0o600); err != nil {
		return err
	}
	execCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	args := []string{
		"database", "prepare-state", "--expected-store-id", anchor.StoreID, "--expected-namespace", anchor.Schema, "--json",
	}
	if markConverged {
		args = append(args, "--mark-converged")
	}
	cmd := exec.CommandContext(execCtx, resolveOpenClawBin(lookup), args...)
	cmd.Env = []string{
		"PATH=/usr/local/bin:/usr/bin:/bin",
		"HOME=" + lookup("HOME"),
		"OPENCLAW_STATE_DIR=" + stateDir,
		"OPENCLAW_CONFIG_PATH=" + configPath,
		"OPENCLAW_NO_RESPAWN=1",
		"OPENCLAW_AGENT_STORE_DSN=" + lookup("OPENCLAW_AGENT_STORE_DSN"),
	}
	stdout, err := cmd.Output()
	if err != nil {
		return err
	}
	var receipt struct {
		OK        bool   `json:"ok"`
		Status    string `json:"status"`
		StoreID   string `json:"storeId"`
		Namespace string `json:"namespace"`
		Path      string `json:"path"`
	}
	if err := json.Unmarshal(stdout, &receipt); err != nil {
		return err
	}
	if !receipt.OK || (receipt.Status != "prepared" && receipt.Status != "ready") ||
		receipt.StoreID != anchor.StoreID || receipt.Namespace != anchor.Schema ||
		receipt.Path != LocalStateStorePath(stateDir) {
		return errors.New("Native PostgreSQL state preparation returned a different anchor")
	}
	_, err = ops.QueryPostgresStore(ctx, anchor, "SELECT agent_id FROM $schema.agent_deletion_journal LIMIT 1")
	return err
}

func PrepareFreshIsolatedPostgresState(
	ctx context.Context,
	ops AnchorOps,
	stateDir string,
	lookup func(string) string,
	noRecordedHostAnchors bool,
	markConverged bool,
	runJournal func(context.Context, PostgresAnchor) error,
) (bool, error) {
	if lookup == nil {
		lookup = os.Getenv
	}
	if !supportedFreshRuntime(lookup) {
		return false, nil
	}
	pendingPath := filepath.Join(stateDir, ".native-postgres-prepare")
	stateFile := LocalStateStorePath(stateDir)
	realStateDir, err := filepath.EvalSymlinks(stateDir)
	if err != nil || realStateDir != stateDir {
		return false, err
	}
	anchor, err := readPreparationReceipt(pendingPath)
	if err != nil {
		return false, err
	}
	// A retry may already have local state. Let the ordinary upgrade inspect it.
	markConverged = markConverged && anchor == nil
	if anchor == nil {
		fresh, fErr := isFreshNativeLayout(stateDir)
		if fErr != nil || !noRecordedHostAnchors || !fresh {
			return false, fErr
		}
		if err := AssertUserStorePath(stateDir, stateFile); err != nil {
			return false, err
		}
		generated := expectedPostgresAnchor(newUUIDv4())
		anchor = &generated
		if err := publishPreparationReceipt(pendingPath, *anchor); err != nil {
			return false, err
		}
	} else if !noRecordedHostAnchors {
		return false, errors.New("Recorded Native state appeared during pending PostgreSQL preparation")
	}
	if err := prepareBootstrapAnchor(ctx, ops, stateDir, stateFile, *anchor); err != nil {
		return false, err
	}
	if runJournal == nil {
		runJournal = func(c context.Context, a PostgresAnchor) error {
			return defaultPrepareJournal(c, ops, stateDir, lookup, a, markConverged)
		}
	}
	if err := runJournal(ctx, *anchor); err != nil {
		return false, err
	}
	if err := os.Remove(pendingPath); err != nil {
		return false, err
	}
	return true, nil
}

func entryNamesSet(dir string) (map[string]bool, bool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	out := make(map[string]bool, len(entries))
	for _, e := range entries {
		out[e.Name()] = true
	}
	return out, true, nil
}

func bootRestoringHostLayout(stateDir string, boot func() error) error {
	before := make([]map[string]bool, len(nativeHostDirectories))
	existed := make([]bool, len(nativeHostDirectories))
	for i, name := range nativeHostDirectories {
		set, ok, err := entryNamesSet(filepath.Join(stateDir, name))
		if err != nil {
			return err
		}
		before[i] = set
		existed[i] = ok
	}
	err := boot()
	if err == nil {
		return nil
	}
	for i, name := range nativeHostDirectories {
		dir := filepath.Join(stateDir, name)
		if !existed[i] {
			_ = os.RemoveAll(dir)
			continue
		}
		cur, _, rErr := entryNamesSet(dir)
		if rErr != nil {
			continue
		}
		for item := range cur {
			if !before[i][item] {
				_ = os.RemoveAll(filepath.Join(dir, item))
			}
		}
	}
	return err
}

func defaultBootFreshUserHost(ctx context.Context, stateDir string, lookup func(string) string) error {
	temporary, err := os.MkdirTemp("", "octogee-native-bootstrap-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(temporary) }()

	configPath := filepath.Join(temporary, "openclaw.json")
	safeEntry := sysconfig.BuildSafeDefaultAgent(func(k string) string {
		if k == "OPENCLAW_DIR" {
			return stateDir
		}
		return ""
	})
	delete(safeEntry, "id")
	cfg := map[string]any{
		"agents":    map[string]any{"ownership": "explicit", "entries": map[string]any{sysconfig.SafeDefaultAgentID: safeEntry}},
		"plugins":   map[string]any{"enabled": false, "allow": []any{}},
		"discovery": map[string]any{"mdns": map[string]any{"mode": "off"}},
		"gateway": map[string]any{
			"mode": "local", "bind": "loopback", "port": 18791,
			"auth": map[string]any{"mode": "token", "token": "${OPENCLAW_GATEWAY_TOKEN}"},
		},
	}
	applyBootstrapPostgresDatabaseConfig(cfg, lookup)
	rawCfg, _ := json.Marshal(cfg)
	if err := os.WriteFile(configPath, rawCfg, 0o600); err != nil {
		return err
	}

	cmd := exec.Command(resolveOpenClawBin(lookup), "gateway", "run", "--bind", "loopback", "--port", "18791")
	envList := []string{
		"PATH=/usr/local/bin:/usr/bin:/bin",
		"HOME=" + lookup("HOME"),
		"OPENCLAW_STATE_DIR=" + stateDir,
		"OPENCLAW_CONFIG_PATH=" + configPath,
		"OPENCLAW_GATEWAY_TOKEN=" + newUUIDv4(),
		"OPENCLAW_NO_RESPAWN=1",
	}
	if dsn := lookup("OPENCLAW_AGENT_STORE_DSN"); dsn != "" {
		envList = append(envList, "OPENCLAW_AGENT_STORE_DSN="+dsn)
	}
	cmd.Env = envList
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()

	timeoutMs := nativeReadinessTimeoutMs
	if lookup("GATEWAY_EPHEMERAL_HOME") == "true" {
		timeoutMs = ephemeralReadinessTimeoutMs
	}
	deadline := time.Now().Add(time.Duration(timeoutMs) * time.Millisecond)
	client := &http.Client{Timeout: time.Second}
	var bootErr error
	for {
		select {
		case wErr := <-waitCh:
			if wErr != nil {
				return wErr
			}
			return errors.New("native initialization stopped")
		default:
		}
		resp, reqErr := client.Get("http://127.0.0.1:18791/readyz")
		if reqErr == nil {
			_ = resp.Body.Close()
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				break
			}
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			bootErr = errors.New("native initialization readiness timed out")
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	if cmd.Process != nil {
		_ = cmd.Process.Signal(syscall.SIGTERM)
	}
	select {
	case wErr := <-waitCh:
		if bootErr != nil {
			return bootErr
		}
		return wErr
	case <-time.After(time.Duration(nativeStopGraceMs) * time.Millisecond):
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		<-waitCh
		if bootErr != nil {
			return bootErr
		}
		return errors.New("native initialization timed out stopping")
	}
}

func journalAvailable(ctx context.Context, ops AnchorOps, dbPath string) (bool, error) {
	anchor, err := ops.ReadPostgresAgentAnchor(ctx, dbPath)
	if err != nil {
		return false, err
	}
	if anchor != nil {
		if _, err := ops.QueryPostgresStore(ctx, *anchor, "SELECT agent_id FROM $schema.agent_deletion_journal LIMIT 1"); err != nil {
			return false, err
		}
		return true, nil
	}
	return ops.SQLiteHasJournalTable(ctx, dbPath)
}

func InitializeIsolatedNativeState(
	ctx context.Context,
	ops AnchorOps,
	stateDir string,
	boot func(context.Context, string) error,
	lookup func(string) string,
) error {
	if lookup == nil {
		lookup = os.Getenv
	}
	dbPath := LocalStateStorePath(stateDir)
	if _, err := os.Stat(dbPath); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	initialEmpty, err := UninitializedUserState(stateDir, nil, "")
	if err != nil {
		return err
	}
	if boot == nil {
		boot = func(c context.Context, root string) error {
			return defaultBootFreshUserHost(c, root, lookup)
		}
	}
	if err := bootRestoringHostLayout(stateDir, func() error {
		return boot(ctx, stateDir)
	}); err != nil {
		return err
	}
	jOK, err := journalAvailable(ctx, ops, dbPath)
	if err != nil {
		return err
	}
	if !jOK {
		return errors.New("User native deletion journal unavailable; preserve existing history and use explicit native Doctor recovery before importing agents")
	}
	anchor, err := ops.ReadPostgresAgentAnchor(ctx, dbPath)
	if err != nil {
		return err
	}
	if initialEmpty && anchor == nil {
		return RecordIsolatedNativeInitialState(stateDir, lookup("POD_UID"))
	}
	return nil
}
