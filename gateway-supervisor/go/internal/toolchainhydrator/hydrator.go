package toolchainhydrator

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/atomicfile"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/jstext"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/servicelogger"
)

const (
	DefaultFallbackRegistry = "https://registry.npmjs.org/"
	RuntimeRetiredReason    = "runtime-retired"
	statusFile              = "status.json"
	detailFile              = "detail.json"
	installedLockFile       = ".toolchain-lock.json"
	defaultLockStaleMs      = 60 * 60 * 1_000
	maxLockBytes            = 8 * 1024 * 1024
	maxGroupsBytes          = 256 * 1024
	maxDiagnosticChars      = 240
	npmExecutable           = "/usr/local/bin/npm"
	nodeExecutable          = "/usr/local/bin/node"
	invalidToolchainLock    = "invalid-toolchain-lock"
)

var (
	commandsOrder = []string{"claude", "codex", "chromium"}
	commandPaths  = map[string]string{
		"claude":   "node_modules/.bin/claude",
		"codex":    "node_modules/.bin/codex",
		"chromium": "node_modules/@sparticuz/chromium/build/index.js",
	}
	dependencyPackages = map[string]string{
		"claude":   "@anthropic-ai/claude-code",
		"codex":    "@openai/codex",
		"chromium": "@sparticuz/chromium",
	}
	allowedInstallScripts = map[string]bool{
		"@anthropic-ai/claude-code@2.1.347": true,
		"esbuild@0.28.2":                    true,
		"pnpm@12.29.0":                      true,
		"protobufjs@7.6.6":                  true,
		"re2@1.27.0":                        true,
	}
	integrityRe                = regexp.MustCompile(`^sha512-[A-Za-z0-9+/]+={0,2}$`)
	picomatchResolvedRe        = regexp.MustCompile(`^file:(vendor/picomatch/picomatch-[\d.]+-[a-f0-9]{8}\.tgz)$`)
	internalProxyHostRe        = regexp.MustCompile(`^octogee-npm-cache-proxy\.[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.svc\.cluster\.local$`)
	capabilityTokenRe          = regexp.MustCompile(`^[A-Za-z0-9_-]{43,128}$`)
	chromiumVersionRe          = regexp.MustCompile(`\b(?:Chromium|HeadlessChrome)\s+(\d+)\.`)
	deterministicFailureRe     = regexp.MustCompile(`^(?:invalid-command-version:|missing-command:|unsafe-command-path$|invalid-preinstalled-toolchain$)`)
	validDeveloperStatusValues = map[string]bool{
		"pending":     true,
		"downloading": true,
		"verifying":   true,
		"ready":       true,
		"failed":      true,
	}
)

type HydrationError struct {
	ReasonCode string
	Cause      error
}

func (e *HydrationError) Error() string {
	return "Isolated toolchain hydration failed: " + e.ReasonCode
}

func (e *HydrationError) Unwrap() error {
	return e.Cause
}

func hydrationErr(reasonCode string, cause error) error {
	return &HydrationError{ReasonCode: reasonCode, Cause: cause}
}

func isRuntimeRetired(err error) bool {
	var hErr *HydrationError
	return errors.As(err, &hErr) && hErr.ReasonCode == RuntimeRetiredReason
}

type StatusArtifact struct {
	SchemaVersion int    `json:"schemaVersion"`
	Status        string `json:"status"`
	UpdatedAt     string `json:"updatedAt"`
}

type ToolchainDetail struct {
	SchemaVersion int    `json:"schemaVersion"`
	Status        string `json:"status"`
	ToolchainID   string `json:"toolchainId,omitempty"`
	LockSha256    string `json:"lockSha256,omitempty"`
	GroupsSha256  string `json:"groupsSha256,omitempty"`
	BundleSha256  string `json:"bundleSha256,omitempty"`
	Attempt       *int   `json:"attempt,omitempty"`
	ReasonCode    string `json:"reasonCode,omitempty"`
	Diagnostic    string `json:"diagnostic,omitempty"`
	NextRetryAt   string `json:"nextRetryAt,omitempty"`
}

type ToolchainLockDescriptor struct {
	SchemaVersion int
	ID            string
	Commands      map[string]string
	Versions      map[string]string
	Packages      map[string]string
}

type InstalledToolchainLock struct {
	SchemaVersion int               `json:"schemaVersion"`
	LockSha256    string            `json:"lockSha256"`
	GroupsSha256  string            `json:"groupsSha256"`
	BundleSha256  string            `json:"bundleSha256"`
	Commands      map[string]string `json:"commands"`
}

type InstallDependenciesOptions struct {
	CachePath     string
	RegistryURL   string
	AuthToken     string
	NPMExecutable string
}

type HydrateOptions struct {
	Root                        string
	PreinstalledRoot            string
	CachePath                   string
	PackageJsonPath             string
	PackageLockPath             string
	PackageLockSha256           string
	GroupsPath                  string
	GroupsSha256                string
	FallbackRegistryURL         string
	RegistryCredentialsProvider func(context.Context) (fleetbroker.NPMRegistryCredentials, error)
	InstallDependencies         func(context.Context, string, InstallDependenciesOptions) error
	ResolveChromium             func(context.Context, string) (string, error)
	Attempt                     *int
	PublishStatus               func(context.Context, StatusArtifact) error
	Log                         func(string)
	Now                         func() time.Time
	LockStaleMs                 int64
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

func packageNameFromLockPath(lockPath string) string {
	const marker = "node_modules/"
	idx := strings.LastIndex(lockPath, marker)
	if idx < 0 {
		return ""
	}
	pkg := lockPath[idx+len(marker):]
	if pkg == "" || strings.Contains(pkg, marker) {
		return ""
	}
	return pkg
}

func platformListAllows(v any, target string) bool {
	arr, ok := v.([]any)
	if !ok {
		return true
	}
	entries := make([]string, len(arr))
	for i, item := range arr {
		s, ok := item.(string)
		if !ok {
			return true
		}
		entries[i] = s
	}
	var positives []string
	for _, entry := range entries {
		if entry == "!"+target {
			return false
		}
		if !strings.HasPrefix(entry, "!") {
			positives = append(positives, entry)
		}
	}
	if len(positives) == 0 {
		return true
	}
	for _, p := range positives {
		if p == target {
			return true
		}
	}
	return false
}

func ParseIsolatedToolchainLock(value any, manifest *IsolatedToolGroups) (*ToolchainLockDescriptor, error) {
	lock, ok := value.(map[string]any)
	if !ok || lock == nil {
		return nil, hydrationErr(invalidToolchainLock, nil)
	}
	lv, ok := lock["lockfileVersion"].(float64)
	if !ok || lv != 3 {
		return nil, hydrationErr(invalidToolchainLock, nil)
	}
	packages, ok := lock["packages"].(map[string]any)
	if !ok || packages == nil {
		return nil, hydrationErr(invalidToolchainLock, nil)
	}
	root, ok := packages[""].(map[string]any)
	if !ok || root == nil {
		return nil, hydrationErr(invalidToolchainLock, nil)
	}
	deps, ok := root["dependencies"].(map[string]any)
	if !ok || deps == nil {
		return nil, hydrationErr(invalidToolchainLock, nil)
	}
	packagesByVersion := EnabledNPMPackages(manifest)
	if len(deps) != len(packagesByVersion) {
		return nil, hydrationErr(invalidToolchainLock, nil)
	}
	for pkgName, reqVer := range packagesByVersion {
		rawReq, exists := deps[pkgName]
		reqStr, ok := rawReq.(string)
		if !exists || !ok || reqStr != reqVer || !versionRe.MatchString(reqStr) {
			return nil, hydrationErr(invalidToolchainLock, nil)
		}
		installed, ok := packages["node_modules/"+pkgName].(map[string]any)
		if !ok || installed == nil {
			return nil, hydrationErr(invalidToolchainLock, nil)
		}
		verStr, _ := installed["version"].(string)
		integStr, _ := installed["integrity"].(string)
		if verStr != reqStr || !integrityRe.MatchString(integStr) {
			return nil, hydrationErr(invalidToolchainLock, nil)
		}
	}

	commands := make(map[string]bool)
	for pkgName := range packagesByVersion {
		if installed, ok := packages["node_modules/"+pkgName].(map[string]any); ok && installed != nil {
			if bin, ok := installed["bin"].(map[string]any); ok && bin != nil {
				for cmd := range bin {
					commands[cmd] = true
				}
			}
		}
	}
	for _, cmd := range NPMGroupCommands(manifest) {
		if !commands[cmd] {
			return nil, hydrationErr("missing-command:"+cmd, nil)
		}
	}

	scripted := make(map[string]bool)
	for lockPath, rawVal := range packages {
		installed, ok := rawVal.(map[string]any)
		if !ok || installed == nil {
			continue
		}
		hasScript, _ := installed["hasInstallScript"].(bool)
		if !hasScript {
			continue
		}
		if !platformListAllows(installed["os"], "linux") || !platformListAllows(installed["cpu"], "x64") {
			continue
		}
		pkgName := packageNameFromLockPath(lockPath)
		ver, _ := installed["version"].(string)
		if pkgName != "" && versionRe.MatchString(ver) {
			scripted[pkgName+"@"+ver] = true
		}
	}
	if len(scripted) != len(allowedInstallScripts) {
		return nil, hydrationErr(invalidToolchainLock, nil)
	}
	for approval := range allowedInstallScripts {
		if !scripted[approval] {
			return nil, hydrationErr(invalidToolchainLock, nil)
		}
	}

	versions := make(map[string]string, len(commandsOrder))
	for _, cmd := range commandsOrder {
		v := packagesByVersion[dependencyPackages[cmd]]
		if v == "" {
			return nil, hydrationErr(invalidToolchainLock, nil)
		}
		versions[cmd] = v
	}
	cmdsCopy := make(map[string]string, len(commandPaths))
	for k, v := range commandPaths {
		cmdsCopy[k] = v
	}

	return &ToolchainLockDescriptor{
		SchemaVersion: 1,
		ID:            "npm-lock-sha256",
		Commands:      cmdsCopy,
		Versions:      versions,
		Packages:      packagesByVersion,
	}, nil
}

func parsePackageJson(value any, expected *ToolchainLockDescriptor) error {
	pkg, ok := value.(map[string]any)
	if !ok || pkg == nil {
		return hydrationErr("invalid-toolchain-package", nil)
	}
	priv, _ := pkg["private"].(bool)
	deps, okDeps := pkg["dependencies"].(map[string]any)
	allowScripts, okScripts := pkg["allowScripts"].(map[string]any)
	if !priv || !okDeps || deps == nil || !okScripts || allowScripts == nil {
		return hydrationErr("invalid-toolchain-package", nil)
	}
	if len(allowScripts) != len(allowedInstallScripts) {
		return hydrationErr("invalid-toolchain-package", nil)
	}
	for approval := range allowedInstallScripts {
		v, ok := allowScripts[approval].(bool)
		if !ok || !v {
			return hydrationErr("invalid-toolchain-package", nil)
		}
	}
	if len(deps) != len(expected.Packages) {
		return hydrationErr("invalid-toolchain-package", nil)
	}
	for pkgName, ver := range expected.Packages {
		v, ok := deps[pkgName].(string)
		if !ok || v != ver {
			return hydrationErr("invalid-toolchain-package", nil)
		}
	}
	return nil
}

func validatedRegistryURL(raw string, allowInternalProxy bool) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", hydrationErr("invalid-registry-url", nil)
	}
	if allowInternalProxy {
		internalProxy := u.Scheme == "http" &&
			internalProxyHostRe.MatchString(u.Hostname()) &&
			u.Port() == "3005" &&
			u.Path == "/"
		if !internalProxy {
			return "", hydrationErr("invalid-registry-url", nil)
		}
	} else if u.Scheme != "https" {
		return "", hydrationErr("invalid-registry-url", nil)
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", hydrationErr("invalid-registry-url", nil)
	}
	if !strings.HasSuffix(u.Path, "/") {
		u.Path += "/"
	}
	return u.String(), nil
}

func pinnedPicomatchArchive(lockValue any) (string, error) {
	lock, _ := lockValue.(map[string]any)
	packages, _ := lock["packages"].(map[string]any)
	pico, _ := packages["node_modules/picomatch"].(map[string]any)
	if pico == nil {
		return "", nil
	}
	name, _ := pico["name"].(string)
	if name != "@octogee/picomatch" {
		return "", nil
	}
	resolved, _ := pico["resolved"].(string)
	m := picomatchResolvedRe.FindStringSubmatch(resolved)
	integ, _ := pico["integrity"].(string)
	if m == nil || !integrityRe.MatchString(integ) {
		return "", hydrationErr(invalidToolchainLock, nil)
	}
	return m[1], nil
}

type pinnedToolchain struct {
	descriptor       *ToolchainLockDescriptor
	lockBytes        []byte
	groupsBytes      []byte
	manifest         *IsolatedToolGroups
	bundleSha256     string
	picomatchArchive string
}

func readPinnedToolchain(opts HydrateOptions) (*pinnedToolchain, error) {
	if !sha256Re.MatchString(opts.PackageLockSha256) || !sha256Re.MatchString(opts.GroupsSha256) {
		return nil, hydrationErr("invalid-toolchain-lock-pin", nil)
	}
	lockBytes, err := os.ReadFile(opts.PackageLockPath)
	if err != nil {
		return nil, hydrationErr("toolchain-lock-unavailable", err)
	}
	pkgBytes, err := os.ReadFile(opts.PackageJsonPath)
	if err != nil {
		return nil, hydrationErr("toolchain-package-unavailable", err)
	}
	groupsBytes, err := os.ReadFile(opts.GroupsPath)
	if err != nil {
		return nil, hydrationErr("toolchain-groups-unavailable", err)
	}
	if len(lockBytes) > maxLockBytes || len(groupsBytes) > maxGroupsBytes {
		return nil, hydrationErr(invalidToolchainLock, nil)
	}
	expectedLock, _ := hex.DecodeString(opts.PackageLockSha256)
	lockSum := sha256.Sum256(lockBytes)
	if subtle.ConstantTimeCompare(lockSum[:], expectedLock) != 1 {
		return nil, hydrationErr("toolchain-lock-digest-mismatch", nil)
	}
	expectedGroups, _ := hex.DecodeString(opts.GroupsSha256)
	groupsSum := sha256.Sum256(groupsBytes)
	if subtle.ConstantTimeCompare(groupsSum[:], expectedGroups) != 1 {
		return nil, hydrationErr("toolchain-groups-digest-mismatch", nil)
	}

	var lockValue, pkgValue any
	if err := json.Unmarshal(lockBytes, &lockValue); err != nil {
		return nil, hydrationErr(invalidToolchainLock, err)
	}
	if err := json.Unmarshal(pkgBytes, &pkgValue); err != nil {
		return nil, hydrationErr(invalidToolchainLock, err)
	}
	manifest, err := ParseIsolatedToolGroupsJSON(groupsBytes)
	if err != nil {
		return nil, hydrationErr("invalid-toolchain-groups", err)
	}
	descriptor, err := ParseIsolatedToolchainLock(lockValue, manifest)
	if err != nil {
		return nil, err
	}
	if err := parsePackageJson(pkgValue, descriptor); err != nil {
		return nil, err
	}
	pico, err := pinnedPicomatchArchive(lockValue)
	if err != nil {
		return nil, err
	}
	h := sha256.New()
	_, _ = h.Write(lockBytes)
	_, _ = h.Write(groupsBytes)
	bundleSha256 := hex.EncodeToString(h.Sum(nil))
	return &pinnedToolchain{
		descriptor:       descriptor,
		lockBytes:        lockBytes,
		groupsBytes:      groupsBytes,
		manifest:         manifest,
		bundleSha256:     bundleSha256,
		picomatchArchive: pico,
	}, nil
}

func validateStatusArtifact(s StatusArtifact) bool {
	if s.SchemaVersion != 1 || !validDeveloperStatusValues[s.Status] {
		return false
	}
	_, err := time.Parse(time.RFC3339Nano, s.UpdatedAt)
	return err == nil
}

func writeAtomicJSON(root, fileName string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return atomicfile.WriteFileStrictAtomically(filepath.Join(root, fileName), data, 0o600)
}

func WriteToolchainStatus(ctx context.Context, root string, status StatusArtifact, publish func(context.Context, StatusArtifact) error, logFn func(string)) error {
	if err := os.MkdirAll(root, 0o700); err != nil {
		return err
	}
	if !validateStatusArtifact(status) {
		return errors.New("invalid developer toolchain status artifact")
	}
	if err := writeAtomicJSON(root, statusFile, status); err != nil {
		return err
	}
	if publish != nil {
		if err := publish(ctx, status); err != nil {
			if logFn == nil {
				logFn = servicelogger.New("builder-toolchain-hydrator").Info
			}
			logFn(fmt.Sprintf("[isolated-toolchain] status publication failed (Error) status=%s error=%s", status.Status, err.Error()))
		}
	}
	return nil
}

func ReadToolchainStatus(root string) (*StatusArtifact, error) {
	raw, err := os.ReadFile(filepath.Join(root, statusFile))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil || m == nil || len(m) != 3 {
		return nil, nil
	}
	sv, ok := m["schemaVersion"].(float64)
	st, okSt := m["status"].(string)
	upd, okUpd := m["updatedAt"].(string)
	if !ok || sv != 1 || !okSt || !okUpd {
		return nil, nil
	}
	art := StatusArtifact{SchemaVersion: 1, Status: st, UpdatedAt: upd}
	if !validateStatusArtifact(art) {
		return nil, nil
	}
	return &art, nil
}

func ReadToolchainDetail(root string) (*ToolchainDetail, error) {
	raw, err := os.ReadFile(filepath.Join(root, detailFile))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var d ToolchainDetail
	if err := json.Unmarshal(raw, &d); err != nil {
		return nil, nil
	}
	if d.SchemaVersion != 1 || !validDeveloperStatusValues[d.Status] {
		return nil, nil
	}
	return &d, nil
}

type hydrationLock struct {
	acquired   bool
	lockPath   string
	ownerPath  string
	ownerToken string
}

func (l *hydrationLock) release() {
	if !l.acquired {
		return
	}
	raw, err := os.ReadFile(l.ownerPath)
	if err != nil {
		return
	}
	var owner struct {
		OwnerToken string `json:"ownerToken"`
	}
	if json.Unmarshal(raw, &owner) == nil && owner.OwnerToken == l.ownerToken {
		_ = os.RemoveAll(l.lockPath)
	}
}

func acquireHydrationLock(root string, staleMs int64, nowFn func() time.Time) (*hydrationLock, error) {
	lockPath := filepath.Join(root, ".hydrate.lock")
	ownerPath := filepath.Join(lockPath, "owner.json")
	ownerToken, err := newUUIDv4()
	if err != nil {
		return nil, err
	}
	attempt := func() (bool, error) {
		if err := os.Mkdir(lockPath, 0o700); err != nil {
			if errors.Is(err, os.ErrExist) {
				return false, nil
			}
			return false, err
		}
		data, err := json.Marshal(map[string]any{"pid": os.Getpid(), "ownerToken": ownerToken})
		if err != nil {
			_ = os.RemoveAll(lockPath)
			return false, err
		}
		if err := os.WriteFile(ownerPath, data, 0o600); err != nil {
			_ = os.RemoveAll(lockPath)
			return false, err
		}
		return true, nil
	}

	ok, err := attempt()
	if err != nil {
		return nil, err
	}
	if ok {
		return &hydrationLock{acquired: true, lockPath: lockPath, ownerPath: ownerPath, ownerToken: ownerToken}, nil
	}
	if info, statErr := os.Stat(lockPath); statErr == nil {
		if nowFn().UnixMilli()-info.ModTime().UnixMilli() > staleMs {
			_ = os.RemoveAll(lockPath)
			ok2, err2 := attempt()
			if err2 != nil {
				return nil, err2
			}
			if ok2 {
				return &hydrationLock{acquired: true, lockPath: lockPath, ownerPath: ownerPath, ownerToken: ownerToken}, nil
			}
		}
	}
	return &hydrationLock{acquired: false}, nil
}

func npmAuthKey(registryURL string) (string, error) {
	u, err := url.Parse(registryURL)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("//%s%s:_authToken", u.Host, u.Path), nil
}

func InstallDependenciesOS(ctx context.Context, destination string, opts InstallDependenciesOptions) error {
	npmrcPath := filepath.Join(destination, ".npmrc.hydration")
	lines := []string{
		"registry=" + opts.RegistryURL,
		"replace-registry-host=always",
		"audit=false",
		"fund=false",
	}
	if opts.AuthToken != "" {
		key, err := npmAuthKey(opts.RegistryURL)
		if err != nil {
			return err
		}
		lines = append(lines, key+"=${NODE_AUTH_TOKEN}")
	}
	lines = append(lines, "")
	if err := os.WriteFile(npmrcPath, []byte(strings.Join(lines, "\n")), 0o600); err != nil {
		return err
	}
	defer func() { _ = os.Remove(npmrcPath) }()

	bin := opts.NPMExecutable
	if bin == "" {
		bin = npmExecutable
	}
	cmd := exec.CommandContext(ctx, bin, "ci", "--omit=dev", "--include=optional", "--no-audit", "--no-fund", "--prefer-offline")
	cmd.Dir = destination
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	envSlice := make([]string, 0, len(os.Environ())+3)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "NODE_AUTH_TOKEN=") ||
			strings.HasPrefix(kv, "NPM_CONFIG_CACHE=") ||
			strings.HasPrefix(kv, "NPM_CONFIG_USERCONFIG=") {
			continue
		}
		envSlice = append(envSlice, kv)
	}
	envSlice = append(envSlice,
		"NPM_CONFIG_CACHE="+opts.CachePath,
		"NPM_CONFIG_USERCONFIG="+npmrcPath,
	)
	if opts.AuthToken != "" {
		envSlice = append(envSlice, "NODE_AUTH_TOKEN="+opts.AuthToken)
	}
	cmd.Env = envSlice
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return fmt.Errorf("npm ci exited %d", exitErr.ExitCode())
		}
		return err
	}
	return nil
}

func checkAccessExecutable(p string) error {
	if err := syscall.Access(p, 0x1); err != nil {
		return err
	}
	return nil
}

func checkAccessReadable(p string) error {
	if err := syscall.Access(p, 0x4); err != nil {
		return err
	}
	return nil
}

func validateCommandFiles(objectPath string) error {
	realRoot, err := filepath.EvalSymlinks(objectPath)
	if err != nil {
		return err
	}
	for _, cmd := range commandsOrder {
		commandPath := filepath.Join(objectPath, commandPaths[cmd])
		info, err := os.Lstat(commandPath)
		if err != nil || (!info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0) {
			return hydrationErr("missing-command:"+cmd, nil)
		}
		realCmd, err := filepath.EvalSymlinks(commandPath)
		if err != nil {
			return hydrationErr("missing-command:"+cmd, err)
		}
		if !strings.HasPrefix(realCmd, realRoot+string(filepath.Separator)) {
			return hydrationErr("unsafe-command-path", nil)
		}
		if cmd == "chromium" {
			if err := checkAccessReadable(realCmd); err != nil {
				return err
			}
		} else {
			if err := checkAccessExecutable(realCmd); err != nil {
				return err
			}
		}
	}
	return nil
}

func commandReportsPinnedVersion(command, output, version string) bool {
	if command != "chromium" {
		fields := strings.FieldsFunc(output, func(r rune) bool {
			return !((r >= '0' && r <= '9') || (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || r == '.' || r == '-')
		})
		for _, f := range fields {
			if f == version {
				return true
			}
		}
		return false
	}
	major := strings.SplitN(version, ".", 2)[0]
	m := chromiumVersionRe.FindStringSubmatch(output)
	return m != nil && m[1] == major
}

func diagnosticOutput(v string) string {
	flattened := strings.Join(strings.Fields(v), " ")
	if jstext.Length(flattened) > maxDiagnosticChars {
		return jstext.Truncate(flattened, maxDiagnosticChars) + "…"
	}
	return flattened
}

func expectedVersionLabel(command, version string) string {
	if command == "chromium" {
		return strings.SplitN(version, ".", 2)[0] + ".x"
	}
	return version
}

func commandVersionErr(command, version, subject, detail string) error {
	return hydrationErr(
		"invalid-command-version:"+command,
		fmt.Errorf("%s expected %s: %s", subject, expectedVersionLabel(command, version), detail),
	)
}

func resolveNodeExecutable() string {
	if _, err := os.Stat(nodeExecutable); err == nil {
		return nodeExecutable
	}
	return "node"
}

func resolveChromiumExecutableOS(ctx context.Context, modulePath string) (string, error) {
	script := `import { pathToFileURL } from "node:url";
const m = await import(pathToFileURL(process.argv[1]).href);
const c = m && (typeof m.default === "object" || typeof m.default === "function") && m.default ? m.default : m;
if (!c || typeof c.executablePath !== "function") { console.error("invalid Chromium module"); process.exit(2); }
const p = await c.executablePath();
if (typeof p !== "string" || !p.startsWith("/")) { console.error("invalid Chromium executable path"); process.exit(2); }
process.stdout.write(p);`
	cmd := exec.CommandContext(ctx, resolveNodeExecutable(), "--input-type=module", "-e", script, modulePath)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", errors.New(msg)
	}
	executable := strings.TrimSpace(stdout.String())
	if !filepath.IsAbs(executable) {
		return "", errors.New("invalid Chromium executable path")
	}
	realExec, err := filepath.EvalSymlinks(executable)
	if err != nil {
		return "", err
	}
	info, err := os.Lstat(realExec)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("Chromium executable is not a file")
	}
	if err := checkAccessExecutable(realExec); err != nil {
		return "", err
	}
	return realExec, nil
}

func validateCommandVersion(ctx context.Context, objectPath, command, version string, resolveChromium func(context.Context, string) (string, error)) error {
	commandPath := filepath.Join(objectPath, commandPaths[command])
	executable := commandPath
	if command == "chromium" {
		resFn := resolveChromium
		if resFn == nil {
			resFn = resolveChromiumExecutableOS
		}
		resolved, err := resFn(ctx, commandPath)
		if err != nil {
			return commandVersionErr(command, version, "chromium executable", fmt.Sprintf("unresolved (%s)", err.Error()))
		}
		executable = resolved
	}

	subject := command + " --version"
	cmd := exec.CommandContext(ctx, executable, "--version")
	cmd.Dir = objectPath
	cmd.Env = append(os.Environ(), "NO_COLOR=1")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	exitLabel := "0"
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exitLabel = fmt.Sprintf("%d", exitErr.ExitCode())
		} else {
			return commandVersionErr(command, version, subject, fmt.Sprintf("failed to start (%s)", err.Error()))
		}
	}
	outStr := stdout.String()
	errStr := stderr.String()
	if exitLabel != "0" || !commandReportsPinnedVersion(command, outStr+"\n"+errStr, version) {
		outQ, _ := json.Marshal(diagnosticOutput(outStr))
		errQ, _ := json.Marshal(diagnosticOutput(errStr))
		return commandVersionErr(
			command,
			version,
			subject,
			fmt.Sprintf("exited %s stdout=%s stderr=%s", exitLabel, string(outQ), string(errQ)),
		)
	}
	return nil
}

func validateCommandVersions(ctx context.Context, objectPath string, descriptor *ToolchainLockDescriptor, resolveChromium func(context.Context, string) (string, error)) error {
	if err := validateCommandFiles(objectPath); err != nil {
		return err
	}
	for _, cmd := range commandsOrder {
		if err := validateCommandVersion(ctx, objectPath, cmd, descriptor.Versions[cmd], resolveChromium); err != nil {
			return err
		}
	}
	return nil
}

func activateNPMCommands(objectPath string, manifest *IsolatedToolGroups) error {
	source := filepath.Join(objectPath, "node_modules", ".bin")
	dest := filepath.Join(objectPath, "bin")
	if err := os.MkdirAll(dest, 0o700); err != nil {
		return err
	}
	for _, cmd := range NPMGroupCommands(manifest) {
		exe := filepath.Join(source, cmd)
		info, err := os.Lstat(exe)
		if err != nil || (!info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0) {
			return hydrationErr("missing-command:"+cmd, nil)
		}
		link := filepath.Join(dest, cmd)
		_ = os.Remove(link)
		rel, err := filepath.Rel(dest, exe)
		if err != nil {
			return err
		}
		if err := os.Symlink(rel, link); err != nil {
			return err
		}
	}
	return nil
}

func validateNPMCommands(objectPath string, manifest *IsolatedToolGroups) error {
	realRoot, err := filepath.EvalSymlinks(objectPath)
	if err != nil {
		return err
	}
	for _, cmd := range NPMGroupCommands(manifest) {
		exe, err := filepath.EvalSymlinks(filepath.Join(objectPath, "bin", cmd))
		if err != nil || !strings.HasPrefix(exe, realRoot+string(filepath.Separator)) {
			return hydrationErr("unsafe-command-path", nil)
		}
		if err := checkAccessExecutable(exe); err != nil {
			return err
		}
	}
	return nil
}

func installedDescriptor(lockSha, groupsSha, bundleSha string) InstalledToolchainLock {
	cmds := make(map[string]string, len(commandPaths))
	for k, v := range commandPaths {
		cmds[k] = v
	}
	return InstalledToolchainLock{
		SchemaVersion: 1,
		LockSha256:    lockSha,
		GroupsSha256:  groupsSha,
		BundleSha256:  bundleSha,
		Commands:      cmds,
	}
}

func validateInstalledObject(ctx context.Context, objectPath string, expected InstalledToolchainLock, descriptor *ToolchainLockDescriptor, manifest *IsolatedToolGroups, resolveChromium func(context.Context, string) (string, error)) bool {
	raw, err := os.ReadFile(filepath.Join(objectPath, installedLockFile))
	if err != nil {
		return false
	}
	var installed InstalledToolchainLock
	if err := json.Unmarshal(raw, &installed); err != nil {
		return false
	}
	expCmds, _ := json.Marshal(commandPaths)
	gotCmds, _ := json.Marshal(installed.Commands)
	if installed.SchemaVersion != expected.SchemaVersion ||
		installed.LockSha256 != expected.LockSha256 ||
		installed.GroupsSha256 != expected.GroupsSha256 ||
		installed.BundleSha256 != expected.BundleSha256 ||
		!bytes.Equal(gotCmds, expCmds) {
		return false
	}
	if err := validateCommandVersions(ctx, objectPath, descriptor, resolveChromium); err != nil {
		return false
	}
	if err := validateNPMCommands(objectPath, manifest); err != nil {
		return false
	}
	return true
}

func activateObject(root, objectPath string) error {
	activePath := filepath.Join(root, "active")
	if info, err := os.Lstat(activePath); err == nil && info.Mode()&os.ModeSymlink == 0 {
		return hydrationErr("invalid-active-path", nil)
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return err
	}
	realObj, err := filepath.EvalSymlinks(objectPath)
	if err != nil {
		return err
	}
	relTarget, err := filepath.Rel(realRoot, realObj)
	if err != nil {
		return err
	}
	uid, err := newUUIDv4()
	if err != nil {
		return err
	}
	tmpLink := filepath.Join(root, fmt.Sprintf(".active.%d.%s.tmp", os.Getpid(), uid))
	if err := os.Symlink(relTarget, tmpLink); err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmpLink) }()
	return os.Rename(tmpLink, activePath)
}

func installWithRegistryFallback(
	ctx context.Context,
	destination, cachePath, fallbackRegistryURL string,
	credsProvider func(context.Context) (fleetbroker.NPMRegistryCredentials, error),
	installFn func(context.Context, string, InstallDependenciesOptions) error,
	logFn func(string),
	nowFn func() time.Time,
) error {
	run := func(kind, registryURL, authToken string) error {
		startedAt := nowFn()
		err := installFn(ctx, destination, InstallDependenciesOptions{
			CachePath:   cachePath,
			RegistryURL: registryURL,
			AuthToken:   authToken,
		})
		durMs := nowFn().Sub(startedAt).Milliseconds()
		if err == nil {
			logFn(fmt.Sprintf("[isolated-toolchain] npm install registry=%s outcome=ready durationMs=%d", kind, durMs))
			return nil
		}
		logFn(fmt.Sprintf("[isolated-toolchain] npm install registry=%s outcome=failed durationMs=%d", kind, durMs))
		return err
	}

	if credsProvider == nil {
		logFn("[isolated-toolchain] npm proxy credentials provider unavailable; waiting for assignment")
		return hydrationErr("npm-proxy-credentials-unavailable", nil)
	}

	candidate, err := credsProvider(ctx)
	if err != nil {
		if isRuntimeRetired(err) {
			return err
		}
		logFn("[isolated-toolchain] npm proxy credentials unavailable; waiting for assignment")
		return hydrationErr("npm-proxy-credentials-unavailable", nil)
	}
	expiresAt, parseErr := time.Parse(time.RFC3339Nano, candidate.ExpiresAt)
	if !capabilityTokenRe.MatchString(candidate.Token) || parseErr != nil || !expiresAt.After(nowFn()) {
		logFn("[isolated-toolchain] npm proxy credentials unavailable; waiting for assignment")
		return hydrationErr("npm-proxy-credentials-unavailable", nil)
	}
	proxyURL, err := validatedRegistryURL(candidate.RegistryURL, true)
	if err != nil {
		logFn("[isolated-toolchain] npm proxy credentials unavailable; waiting for assignment")
		return hydrationErr("npm-proxy-credentials-unavailable", nil)
	}

	if err := run("proxy", proxyURL, candidate.Token); err == nil {
		return nil
	}
	logFn("[isolated-toolchain] npm proxy install failed; falling back to direct npm")
	if err := run("direct", fallbackRegistryURL, ""); err != nil {
		return hydrationErr("npm-install-failed", err)
	}
	return nil
}

func copyFileWithMode(src, dst string, mode os.FileMode) error {
	raw, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, raw, mode)
}

func Hydrate(ctx context.Context, opts HydrateOptions) (StatusArtifact, error) {
	fallbackRaw := opts.FallbackRegistryURL
	if fallbackRaw == "" {
		fallbackRaw = DefaultFallbackRegistry
	}
	fallbackURL, err := validatedRegistryURL(fallbackRaw, false)
	if err != nil {
		return StatusArtifact{}, err
	}
	installFn := opts.InstallDependencies
	if installFn == nil {
		installFn = InstallDependenciesOS
	}
	lockStaleMs := opts.LockStaleMs
	if lockStaleMs == 0 {
		lockStaleMs = defaultLockStaleMs
	}
	logFn := opts.Log
	if logFn == nil {
		logFn = servicelogger.New("builder-toolchain-hydrator").Info
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	if err := os.MkdirAll(opts.Root, 0o700); err != nil {
		return StatusArtifact{}, err
	}
	lock, err := acquireHydrationLock(opts.Root, lockStaleMs, nowFn)
	if err != nil {
		return StatusArtifact{}, err
	}
	defer lock.release()

	persist := func(st string, detail ToolchainDetail) (StatusArtifact, error) {
		status := StatusArtifact{
			SchemaVersion: 1,
			Status:        st,
			UpdatedAt:     nowFn().UTC().Format("2006-01-02T15:04:05.000Z"),
		}
		if err := writeAtomicJSON(opts.Root, detailFile, detail); err != nil {
			return StatusArtifact{}, err
		}
		if err := WriteToolchainStatus(ctx, opts.Root, status, opts.PublishStatus, logFn); err != nil {
			return StatusArtifact{}, err
		}
		return status, nil
	}

	if !lock.acquired {
		return persist("pending", ToolchainDetail{
			SchemaVersion: 1,
			Status:        "pending",
			Attempt:       opts.Attempt,
			ReasonCode:    "hydration-in-progress",
		})
	}

	uid, err := newUUIDv4()
	if err != nil {
		return StatusArtifact{}, err
	}
	stagingPath := filepath.Join(opts.Root, "staging", fmt.Sprintf("%d-%s", os.Getpid(), uid))
	defer func() { _ = os.RemoveAll(stagingPath) }()

	var lockSha, groupsSha, bundleSha, toolchainID string
	persistFail := func(causeErr error) (StatusArtifact, error) {
		if isRuntimeRetired(causeErr) {
			return StatusArtifact{}, causeErr
		}
		var hErr *HydrationError
		reasonCode := "internal-error"
		diagErr := causeErr
		isKnown := errors.As(causeErr, &hErr)
		if isKnown {
			reasonCode = hErr.ReasonCode
			diagErr = hErr.Cause
		}
		failStatus := "failed"
		if reasonCode == "npm-proxy-credentials-unavailable" {
			failStatus = "pending"
		}
		detail := ToolchainDetail{
			SchemaVersion: 1,
			Status:        failStatus,
			ToolchainID:   toolchainID,
			LockSha256:    lockSha,
			GroupsSha256:  groupsSha,
			BundleSha256:  bundleSha,
			Attempt:       opts.Attempt,
			ReasonCode:    reasonCode,
		}
		if diagErr != nil {
			detail.Diagnostic = diagErr.Error()
		}
		if _, pErr := persist(failStatus, detail); pErr != nil {
			return StatusArtifact{}, pErr
		}
		if isKnown {
			return StatusArtifact{}, causeErr
		}
		return StatusArtifact{}, hydrationErr(reasonCode, causeErr)
	}

	pinned, err := readPinnedToolchain(opts)
	if err != nil {
		return persistFail(err)
	}
	lockSha = opts.PackageLockSha256
	groupsSha = opts.GroupsSha256
	bundleSha = pinned.bundleSha256
	toolchainID = "builder-tools-" + bundleSha
	objectPath := filepath.Join(opts.Root, "objects", "sha256-"+bundleSha)
	expectedInstalled := installedDescriptor(lockSha, groupsSha, bundleSha)

	if opts.PreinstalledRoot != "" {
		imageObj, err := filepath.EvalSymlinks(opts.PreinstalledRoot)
		if err != nil || !validateInstalledObject(ctx, imageObj, expectedInstalled, pinned.descriptor, pinned.manifest, opts.ResolveChromium) {
			return persistFail(hydrationErr("invalid-preinstalled-toolchain", nil))
		}
		if err := activateObject(opts.Root, imageObj); err != nil {
			return persistFail(err)
		}
		return persist("ready", ToolchainDetail{
			SchemaVersion: 1,
			Status:        "ready",
			ToolchainID:   toolchainID,
			LockSha256:    lockSha,
			GroupsSha256:  groupsSha,
			BundleSha256:  bundleSha,
			Attempt:       opts.Attempt,
		})
	}

	if validateInstalledObject(ctx, objectPath, expectedInstalled, pinned.descriptor, pinned.manifest, opts.ResolveChromium) {
		if err := activateObject(opts.Root, objectPath); err != nil {
			return persistFail(err)
		}
		return persist("ready", ToolchainDetail{
			SchemaVersion: 1,
			Status:        "ready",
			ToolchainID:   toolchainID,
			LockSha256:    lockSha,
			GroupsSha256:  groupsSha,
			BundleSha256:  bundleSha,
			Attempt:       opts.Attempt,
		})
	}
	_ = os.RemoveAll(objectPath)

	if _, err := persist("downloading", ToolchainDetail{
		SchemaVersion: 1,
		Status:        "downloading",
		ToolchainID:   toolchainID,
		LockSha256:    lockSha,
		GroupsSha256:  groupsSha,
		BundleSha256:  bundleSha,
		Attempt:       opts.Attempt,
	}); err != nil {
		return persistFail(err)
	}
	if err := os.MkdirAll(stagingPath, 0o700); err != nil {
		return persistFail(err)
	}
	if err := copyFileWithMode(opts.PackageJsonPath, filepath.Join(stagingPath, "package.json"), 0o600); err != nil {
		return persistFail(err)
	}
	if err := os.WriteFile(filepath.Join(stagingPath, "package-lock.json"), pinned.lockBytes, 0o600); err != nil {
		return persistFail(err)
	}
	if err := os.WriteFile(filepath.Join(stagingPath, "groups.json"), pinned.groupsBytes, 0o600); err != nil {
		return persistFail(err)
	}
	if pinned.picomatchArchive != "" {
		dest := filepath.Join(stagingPath, pinned.picomatchArchive)
		if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
			return persistFail(err)
		}
		src := filepath.Join(filepath.Dir(opts.PackageLockPath), pinned.picomatchArchive)
		if err := copyFileWithMode(src, dest, 0o600); err != nil {
			return persistFail(hydrationErr("toolchain-package-unavailable", err))
		}
	}

	cachePath := opts.CachePath
	if cachePath == "" {
		cachePath = filepath.Join(opts.Root, "npm-cache")
	}
	if err := installWithRegistryFallback(ctx, stagingPath, cachePath, fallbackURL, opts.RegistryCredentialsProvider, installFn, logFn, nowFn); err != nil {
		return persistFail(err)
	}
	if err := activateNPMCommands(stagingPath, pinned.manifest); err != nil {
		return persistFail(err)
	}

	if _, err := persist("verifying", ToolchainDetail{
		SchemaVersion: 1,
		Status:        "verifying",
		ToolchainID:   toolchainID,
		LockSha256:    lockSha,
		GroupsSha256:  groupsSha,
		BundleSha256:  bundleSha,
		Attempt:       opts.Attempt,
	}); err != nil {
		return persistFail(err)
	}
	if err := validateCommandVersions(ctx, stagingPath, pinned.descriptor, opts.ResolveChromium); err != nil {
		return persistFail(err)
	}
	if err := validateNPMCommands(stagingPath, pinned.manifest); err != nil {
		return persistFail(err)
	}
	lockData, err := json.Marshal(expectedInstalled)
	if err != nil {
		return persistFail(err)
	}
	lockData = append(lockData, '\n')
	if err := os.WriteFile(filepath.Join(stagingPath, installedLockFile), lockData, 0o600); err != nil {
		return persistFail(err)
	}
	if err := os.MkdirAll(filepath.Dir(objectPath), 0o700); err != nil {
		return persistFail(err)
	}
	if _, statErr := os.Lstat(objectPath); statErr == nil {
		if !validateInstalledObject(ctx, objectPath, expectedInstalled, pinned.descriptor, pinned.manifest, opts.ResolveChromium) {
			return persistFail(hydrationErr("invalid-existing-object", nil))
		}
		_ = os.RemoveAll(stagingPath)
	} else {
		if err := os.Rename(stagingPath, objectPath); err != nil {
			return persistFail(err)
		}
	}
	if err := activateObject(opts.Root, objectPath); err != nil {
		return persistFail(err)
	}
	return persist("ready", ToolchainDetail{
		SchemaVersion: 1,
		Status:        "ready",
		ToolchainID:   toolchainID,
		LockSha256:    lockSha,
		GroupsSha256:  groupsSha,
		BundleSha256:  bundleSha,
		Attempt:       opts.Attempt,
	})
}

func SortStrings(s []string) []string {
	out := append([]string(nil), s...)
	sort.Strings(out)
	return out
}
