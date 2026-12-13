package agentruntimedirs

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
)

var (
	safeConfiguredAgentIDRe     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	portableConfiguredAgentIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
	sqliteSidecarShapeRe        = regexp.MustCompile(`\.sqlite-(?:wal|shm|journal)$`)
	sqliteVolatileSidecarRe     = regexp.MustCompile(`(?i)-(?:wal|shm|journal)$`)
	sqliteVolatileLockRe        = regexp.MustCompile(`(?i)\.sqlite\.(?:generation-lock|generation-writer|reindex-lock)\.sqlite$`)
	sqliteVolatileTempRe        = regexp.MustCompile(`(?i)\.sqlite\.(?:backup|memory-reindex|tmp)-([0-9a-f-]{36})$`)
	uuidShapeRe                 = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

type Options struct {
	ConfigPath string
	AgentsDir  string
	StateDir   string
}

type PortableStatePath struct {
	RelativePath string
	Kind         string
}

type PortableStatePlan struct {
	AgentIDs          []string
	AgentDirs         []string
	SessionStorePaths []string
	Paths             []PortableStatePath
}

func isPortableConfiguredAgentID(v any) (string, bool) {
	s, ok := v.(string)
	if !ok {
		return "", false
	}
	return s, safeConfiguredAgentIDRe.MatchString(s) && portableConfiguredAgentIDRe.MatchString(s)
}

func isRecord(v any) (map[string]any, bool) {
	m, ok := v.(map[string]any)
	return m, ok && m != nil
}

func declaredUserAgentIDs(config map[string]any) ([]string, error) {
	agents, _ := isRecord(config["agents"])
	if agents != nil {
		if rawEntries, hasEntries := agents["entries"]; hasEntries && rawEntries != nil {
			entries, ok := isRecord(rawEntries)
			if !ok {
				return nil, errors.New("agents.entries must be an object")
			}
			var ids []string
			for agentID, entry := range entries {
				if entry == nil {
					continue
				}
				if _, ok := isPortableConfiguredAgentID(agentID); !ok {
					return nil, fmt.Errorf("configured user agent id is not a portable canonical id: %s", agentID)
				}
				ids = append(ids, agentID)
			}
			sort.Strings(ids)
			return ids, nil
		}
		if rawList, hasList := agents["list"]; hasList && rawList != nil {
			list, ok := rawList.([]any)
			if !ok {
				return nil, errors.New("agents.list must be an array")
			}
			seen := make(map[string]struct{})
			var ids []string
			for _, item := range list {
				rec, ok := isRecord(item)
				if !ok {
					return nil, errors.New("configured user agents.list entry must be an object")
				}
				id, ok := isPortableConfiguredAgentID(rec["id"])
				if !ok {
					return nil, fmt.Errorf("configured user agent id is not a portable canonical id: %v", rec["id"])
				}
				if _, dup := seen[id]; !dup {
					seen[id] = struct{}{}
					ids = append(ids, id)
				}
			}
			sort.Strings(ids)
			return ids, nil
		}
	}
	return nil, nil
}

func configuredUserAgentIDs(config map[string]any) ([]string, error) {
	declared, err := declaredUserAgentIDs(config)
	if err != nil {
		return nil, err
	}
	if len(declared) == 0 {
		return []string{"main"}, nil
	}
	return declared, nil
}

func configuredAgentRecords(config map[string]any, agentID string) ([]map[string]any, error) {
	agents, _ := isRecord(config["agents"])
	if agents == nil {
		return nil, nil
	}
	if rawEntries, hasEntries := agents["entries"]; hasEntries && rawEntries != nil {
		entries, _ := isRecord(rawEntries)
		if entries == nil {
			return nil, nil
		}
		entry, exists := entries[agentID]
		if !exists || entry == nil {
			return nil, nil
		}
		rec, ok := isRecord(entry)
		if !ok {
			return nil, fmt.Errorf("agents.entries.%s must be an object", agentID)
		}
		return []map[string]any{rec}, nil
	}
	list, _ := agents["list"].([]any)
	var records []map[string]any
	for _, item := range list {
		rec, ok := isRecord(item)
		if !ok || rec["id"] != agentID {
			continue
		}
		records = append(records, rec)
	}
	if len(records) > 1 {
		return nil, fmt.Errorf("configured user agent %s appears more than once in agents.list", agentID)
	}
	return records, nil
}

func configuredPathField(records []map[string]any, field, ctxName string) (string, bool, error) {
	for _, rec := range records {
		raw, exists := rec[field]
		if !exists {
			continue
		}
		s, ok := raw.(string)
		if !ok || s == "" {
			return "", false, fmt.Errorf("%s.%s must be a non-empty string", ctxName, field)
		}
		return s, true, nil
	}
	return "", false, nil
}

func configuredDefaultAgent(records []map[string]any, agentID string) (bool, error) {
	for _, rec := range records {
		raw, exists := rec["default"]
		if !exists {
			continue
		}
		b, ok := raw.(bool)
		if !ok {
			return false, fmt.Errorf("configured user agent %s.default must be a boolean", agentID)
		}
		if b {
			return true, nil
		}
	}
	return false, nil
}

func portableRelativePath(stateDir, absPath, ctxName string) (string, error) {
	root := filepath.Clean(stateDir)
	resolved := filepath.Clean(absPath)
	rel, err := filepath.Rel(root, resolved)
	if err != nil || rel == "" || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("%s is outside the user OpenClaw state root", ctxName)
	}
	segments := strings.Split(rel, string(filepath.Separator))
	for _, seg := range segments {
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("%s is not a portable user state path", ctxName)
		}
	}
	return strings.Join(segments, "/"), nil
}

func resolveExplicitPortablePath(value, stateDir, ctxName string) (string, error) {
	if strings.TrimSpace(value) != value ||
		!filepath.IsAbs(value) ||
		strings.HasPrefix(value, "~") ||
		strings.Contains(value, "{") ||
		strings.Contains(value, "}") {
		return "", fmt.Errorf("%s is not an absolute portable user state path", ctxName)
	}
	for _, seg := range strings.FieldsFunc(value, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == ".." {
			return "", fmt.Errorf("%s is not an absolute portable user state path", ctxName)
		}
	}
	return portableRelativePath(stateDir, value, ctxName)
}

func defaultPortablePath(stateDir string, segments ...string) (string, error) {
	parts := append([]string{filepath.Clean(stateDir)}, segments...)
	return portableRelativePath(stateDir, filepath.Join(parts...), "default path")
}

func configuredDefaultWorkspace(config map[string]any, stateDir string) (string, bool, error) {
	agents, _ := isRecord(config["agents"])
	if agents == nil {
		return "", false, nil
	}
	rawDefaults, exists := agents["defaults"]
	if !exists {
		return "", false, nil
	}
	defaults, ok := isRecord(rawDefaults)
	if !ok {
		return "", false, errors.New("agents.defaults must be an object")
	}
	rawWS, hasWS := defaults["workspace"]
	if !hasWS {
		return "", false, nil
	}
	ws, ok := rawWS.(string)
	if !ok || ws == "" {
		return "", false, errors.New("agents.defaults.workspace must be a non-empty string")
	}
	rel, err := resolveExplicitPortablePath(ws, stateDir, "agents.defaults.workspace")
	if err != nil {
		return "", false, err
	}
	if rel != "workspace" {
		return "", false, errors.New("agents.defaults.workspace must be the canonical user workspace")
	}
	return rel, true, nil
}

func configuredSessionStoreTemplate(config map[string]any) (string, bool, error) {
	rawSession, exists := config["session"]
	if !exists {
		return "", false, nil
	}
	session, ok := isRecord(rawSession)
	if !ok {
		return "", false, errors.New("session must be an object")
	}
	rawStore, hasStore := session["store"]
	if !hasStore {
		return "", false, nil
	}
	store, ok := rawStore.(string)
	if !ok || store == "" || !strings.Contains(store, "{agentId}") {
		return "", false, errors.New("session.store must be an absolute {agentId} User state template")
	}
	stripped := strings.ReplaceAll(store, "{agentId}", "")
	if strings.Contains(stripped, "{") || strings.Contains(stripped, "}") {
		return "", false, errors.New("session.store must be an absolute {agentId} User state template")
	}
	return store, true, nil
}

func platformManagedWorkspaces(agentID string) []string {
	parsed := identity.ParseAgentID(agentID)
	if parsed.Kind == identity.AgentKindCoach {
		return []string{path.Join("customers", parsed.Username)}
	}
	if parsed.Kind == identity.AgentKindProject {
		return []string{
			path.Join("customers", parsed.Username, "projects", parsed.Project),
			path.Join("customers", parsed.Username, ".system", "project-coaches", parsed.Project),
		}
	}
	return nil
}

func assertPortableWorkspace(relPath, agentID string, isDefault bool) error {
	allowed := map[string]bool{
		"workspace-" + agentID:  true,
		"workspaces/" + agentID: true,
	}
	if isDefault || agentID == "main" {
		allowed["workspace"] = true
	}
	for _, p := range platformManagedWorkspaces(agentID) {
		allowed[p] = true
	}
	if !allowed[relPath] {
		return fmt.Errorf("configured user agent %s.workspace is outside its canonical workspace root", agentID)
	}
	return nil
}

func dedupePortableStatePaths(paths []PortableStatePath) []PortableStatePath {
	var dirs []PortableStatePath
	var files []PortableStatePath
	for _, p := range paths {
		if p.Kind == "directory" {
			dirs = append(dirs, p)
		} else {
			files = append(files, p)
		}
	}
	sort.Slice(dirs, func(i, j int) bool {
		if len(dirs[i].RelativePath) != len(dirs[j].RelativePath) {
			return len(dirs[i].RelativePath) < len(dirs[j].RelativePath)
		}
		return dirs[i].RelativePath < dirs[j].RelativePath
	})
	var retainedDirs []PortableStatePath
	for _, d := range dirs {
		covered := false
		for _, parent := range retainedDirs {
			if d.RelativePath == parent.RelativePath || strings.HasPrefix(d.RelativePath, parent.RelativePath+"/") {
				covered = true
				break
			}
		}
		if !covered {
			retainedDirs = append(retainedDirs, d)
		}
	}

	seenFiles := make(map[string]struct{})
	var retainedFiles []PortableStatePath
	for _, f := range files {
		if _, dup := seenFiles[f.RelativePath]; dup {
			continue
		}
		seenFiles[f.RelativePath] = struct{}{}
		covered := false
		for _, d := range retainedDirs {
			if strings.HasPrefix(f.RelativePath, d.RelativePath+"/") {
				covered = true
				break
			}
		}
		if !covered {
			retainedFiles = append(retainedFiles, f)
		}
	}

	out := append(retainedDirs, retainedFiles...)
	sort.Slice(out, func(i, j int) bool {
		return out[i].RelativePath < out[j].RelativePath
	})
	return out
}

func ConfiguredUserPortableStatePlanFromConfig(config map[string]any, stateDir string) (PortableStatePlan, error) {
	if !filepath.IsAbs(stateDir) {
		return PortableStatePlan{}, errors.New("User OpenClaw state root must be absolute")
	}
	agentIDs, err := configuredUserAgentIDs(config)
	if err != nil {
		return PortableStatePlan{}, err
	}
	defaultWSPath, hasDefaultWS, err := configuredDefaultWorkspace(config, stateDir)
	if err != nil {
		return PortableStatePlan{}, err
	}
	sessionTemplate, hasSessionTemplate, err := configuredSessionStoreTemplate(config)
	if err != nil {
		return PortableStatePlan{}, err
	}

	var declaredDefaults []string
	for _, id := range agentIDs {
		recs, err := configuredAgentRecords(config, id)
		if err != nil {
			return PortableStatePlan{}, err
		}
		isDef, err := configuredDefaultAgent(recs, id)
		if err != nil {
			return PortableStatePlan{}, err
		}
		if isDef {
			declaredDefaults = append(declaredDefaults, id)
		}
	}
	if len(declaredDefaults) > 1 {
		return PortableStatePlan{}, errors.New("configured user roster has more than one default agent")
	}
	defaultAgentID := ""
	if len(declaredDefaults) == 1 {
		defaultAgentID = declaredDefaults[0]
	} else if len(agentIDs) == 1 {
		defaultAgentID = agentIDs[0]
	}
	if hasDefaultWS && defaultAgentID == "" {
		for _, id := range agentIDs {
			recs, err := configuredAgentRecords(config, id)
			if err != nil {
				return PortableStatePlan{}, err
			}
			_, hasWS, err := configuredPathField(recs, "workspace", "configured user agent "+id)
			if err != nil {
				return PortableStatePlan{}, err
			}
			if !hasWS {
				return PortableStatePlan{}, errors.New("agents.defaults.workspace requires a unique default user agent")
			}
		}
	}

	var rawPaths []PortableStatePath
	agentDirsSet := make(map[string]struct{})
	sessionStoresSet := make(map[string]struct{})

	for _, id := range agentIDs {
		recs, err := configuredAgentRecords(config, id)
		if err != nil {
			return PortableStatePlan{}, err
		}
		isDef := defaultAgentID == id
		explicitAgentDir, hasAgentDir, err := configuredPathField(recs, "agentDir", "configured user agent "+id)
		if err != nil {
			return PortableStatePlan{}, err
		}
		var agentDir string
		if !hasAgentDir {
			agentDir, err = defaultPortablePath(stateDir, "agents", id, "agent")
		} else {
			agentDir, err = resolveExplicitPortablePath(explicitAgentDir, stateDir, "configured user agent "+id+".agentDir")
		}
		if err != nil {
			return PortableStatePlan{}, err
		}
		if !strings.HasPrefix(agentDir, "agents/"+id+"/") {
			return PortableStatePlan{}, fmt.Errorf("configured user agent %s.agentDir is outside its canonical agent root", id)
		}

		explicitWS, hasWS, err := configuredPathField(recs, "workspace", "configured user agent "+id)
		if err != nil {
			return PortableStatePlan{}, err
		}
		var workspace string
		if !hasWS {
			if hasDefaultWS && isDef {
				workspace = defaultWSPath
			} else {
				name := "workspace-" + id
				if isDef {
					name = "workspace"
				}
				workspace, err = defaultPortablePath(stateDir, name)
			}
		} else {
			workspace, err = resolveExplicitPortablePath(explicitWS, stateDir, "configured user agent "+id+".workspace")
		}
		if err != nil {
			return PortableStatePlan{}, err
		}
		if err := assertPortableWorkspace(workspace, id, isDef); err != nil {
			return PortableStatePlan{}, err
		}

		defaultAgentRoot, err := defaultPortablePath(stateDir, "agents", id)
		if err != nil {
			return PortableStatePlan{}, err
		}
		memoryFile, err := defaultPortablePath(stateDir, "memory", id+".sqlite")
		if err != nil {
			return PortableStatePlan{}, err
		}
		rawPaths = append(rawPaths,
			PortableStatePath{RelativePath: defaultAgentRoot, Kind: "directory"},
			PortableStatePath{RelativePath: agentDir, Kind: "directory"},
			PortableStatePath{RelativePath: workspace, Kind: "directory"},
			PortableStatePath{RelativePath: memoryFile, Kind: "file"},
		)
		agentDirsSet[agentDir] = struct{}{}

		var sessionStore string
		if !hasSessionTemplate {
			sessionStore, err = defaultPortablePath(stateDir, "agents", id, "sessions", "sessions.json")
		} else {
			sessionStore, err = resolveExplicitPortablePath(
				strings.ReplaceAll(sessionTemplate, "{agentId}", id),
				stateDir,
				"session.store for "+id,
			)
		}
		if err != nil {
			return PortableStatePlan{}, err
		}
		if sessionStore != "agents/"+id+"/sessions/sessions.json" {
			return PortableStatePlan{}, fmt.Errorf("session.store for %s is outside its canonical session root", id)
		}
		sessionStoresSet[sessionStore] = struct{}{}
		rawPaths = append(rawPaths, PortableStatePath{RelativePath: path.Dir(sessionStore), Kind: "directory"})
	}

	agentDirs := make([]string, 0, len(agentDirsSet))
	for d := range agentDirsSet {
		agentDirs = append(agentDirs, d)
	}
	sort.Strings(agentDirs)
	sessionStores := make([]string, 0, len(sessionStoresSet))
	for s := range sessionStoresSet {
		sessionStores = append(sessionStores, s)
	}
	sort.Strings(sessionStores)

	return PortableStatePlan{
		AgentIDs:          agentIDs,
		AgentDirs:         agentDirs,
		SessionStorePaths: sessionStores,
		Paths:             dedupePortableStatePaths(rawPaths),
	}, nil
}

func isSqliteVolatileArtifactPath(name string) bool {
	base := sqliteVolatileSidecarRe.ReplaceAllString(name, "")
	if sqliteVolatileLockRe.MatchString(base) {
		return true
	}
	if m := sqliteVolatileTempRe.FindStringSubmatch(base); m != nil {
		return uuidShapeRe.MatchString(m[1])
	}
	return false
}

func isVolatileStateEntry(name string) bool {
	return strings.HasSuffix(name, ".lock") || sqliteSidecarShapeRe.MatchString(name) || isSqliteVolatileArtifactPath(name)
}

func assertNoSymlinkPathPrefix(stateDir, relPath string) (bool, error) {
	cur := filepath.Clean(stateDir)
	rootInfo, err := os.Lstat(cur)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if rootInfo.Mode()&os.ModeSymlink != 0 || !rootInfo.IsDir() {
		return false, errors.New("User OpenClaw state root is not a real directory")
	}
	for _, seg := range strings.Split(relPath, "/") {
		cur = filepath.Join(cur, seg)
		info, err := os.Lstat(cur)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return false, nil
			}
			return false, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return false, fmt.Errorf("configured user durable state path contains a symlink: %s", relPath)
		}
	}
	return true, nil
}

func assertPortableStateTree(absPath, relPath string, info os.FileInfo) error {
	if info.Mode()&os.ModeSymlink != 0 {
		return nil
	}
	if !info.IsDir() && !info.Mode().IsRegular() {
		return fmt.Errorf("configured user durable state path is not regular: %s", relPath)
	}
	if !info.IsDir() {
		return nil
	}
	entries, err := os.ReadDir(absPath)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		childPath := filepath.Join(absPath, entry.Name())
		childInfo, err := os.Lstat(childPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) && isVolatileStateEntry(entry.Name()) {
				continue
			}
			return err
		}
		if err := assertPortableStateTree(childPath, relPath+"/"+entry.Name(), childInfo); err != nil {
			return err
		}
	}
	return nil
}

func AssertConfiguredUserPortableStatePlanOnDisk(stateDir string, plan PortableStatePlan) error {
	cleanRoot := filepath.Clean(stateDir)
	for _, item := range plan.Paths {
		present, err := assertNoSymlinkPathPrefix(cleanRoot, item.RelativePath)
		if err != nil {
			return err
		}
		if !present {
			continue
		}
		absPath := filepath.Join(cleanRoot, filepath.FromSlash(item.RelativePath))
		info, err := os.Lstat(absPath)
		if err != nil {
			return err
		}
		if item.Kind == "directory" && !info.IsDir() {
			return fmt.Errorf("configured user durable state directory is not a directory: %s", item.RelativePath)
		}
		if item.Kind == "file" && !info.Mode().IsRegular() {
			return fmt.Errorf("configured user durable state file is not a file: %s", item.RelativePath)
		}
		if err := assertPortableStateTree(absPath, item.RelativePath, info); err != nil {
			return err
		}
	}
	return nil
}

func EnsureConfiguredAgentRuntimeDirs(opts Options) ([]string, error) {
	raw, err := os.ReadFile(opts.ConfigPath)
	if err != nil {
		return nil, fmt.Errorf("[agent-runtime] %s: invalid JSON: %s", opts.ConfigPath, err.Error())
	}
	var parsed any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("[agent-runtime] %s: invalid JSON: %s", opts.ConfigPath, err.Error())
	}
	config, ok := isRecord(parsed)
	if !ok {
		return nil, fmt.Errorf("[agent-runtime] %s: invalid JSON: expected JSON object", opts.ConfigPath)
	}
	stateDir := opts.StateDir
	if stateDir == "" {
		absAgents, err := filepath.Abs(opts.AgentsDir)
		if err != nil {
			return nil, err
		}
		stateDir = filepath.Dir(absAgents)
	}
	plan, err := ConfiguredUserPortableStatePlanFromConfig(config, stateDir)
	if err != nil {
		return nil, err
	}
	if err := AssertConfiguredUserPortableStatePlanOnDisk(stateDir, plan); err != nil {
		return nil, err
	}
	for _, relAgentDir := range plan.AgentDirs {
		agentDir := filepath.Join(stateDir, filepath.FromSlash(relAgentDir))
		if err := os.MkdirAll(agentDir, 0o700); err != nil {
			return nil, err
		}
		if err := os.Chmod(agentDir, 0o700); err != nil {
			return nil, err
		}
	}
	if err := AssertConfiguredUserPortableStatePlanOnDisk(stateDir, plan); err != nil {
		return nil, err
	}
	return plan.AgentIDs, nil
}

func RunWithIO(lookup func(string) string, stderr io.Writer) int {
	if lookup == nil {
		lookup = os.Getenv
	}
	openclawDir := lookup("OPENCLAW_DIR")
	if openclawDir == "" {
		openclawDir = "/home/node/.openclaw"
	}
	configPath := lookup("OPENCLAW_CONFIG_PATH")
	if configPath == "" {
		configPath = filepath.Join(openclawDir, "openclaw.json")
	}
	agentsDir := lookup("OPENCLAW_AGENTS_DIR")
	if agentsDir == "" {
		agentsDir = filepath.Join(openclawDir, "agents")
	}
	stateDir := lookup("OPENCLAW_STATE_DIR")
	if stateDir == "" {
		stateDir = openclawDir
	}
	agentIDs, err := EnsureConfiguredAgentRuntimeDirs(Options{
		ConfigPath: configPath,
		AgentsDir:  agentsDir,
		StateDir:   stateDir,
	})
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err.Error())
		return 1
	}
	_, _ = fmt.Fprintf(stderr, "[agent-runtime] ensured %d configured agent runtime dir(s)\n", len(agentIDs))
	return 0
}

func Run(args []string) int {
	return RunWithIO(os.Getenv, os.Stderr)
}
