package runtimerestore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func PositiveSchemaVersion(v any) int {
	switch value := v.(type) {
	case int:
		if value >= 1 && int64(value) <= 9007199254740991 {
			return value
		}
	case int32:
		if value >= 1 {
			return int(value)
		}
	case int64:
		if value >= 1 && value <= 9007199254740991 {
			return int(value)
		}
	case float64:
		if value >= 1 && value <= 9007199254740991 && float64(int(value)) == value {
			return int(value)
		}
	case string:
		n, err := strconv.Atoi(value)
		if err == nil && n > 0 && n <= 9007199254740991 && strconv.Itoa(n) == value {
			return n
		}
	}
	return 0
}

// VerifyAgentSchema joins physical and logical metadata so version and owner
// are checked in one consistent read. Only Doctor preflight accepts older data.
func VerifyAgentSchema(ctx context.Context, ops AnchorOps, anchor PostgresAnchor, id string, version int, exact bool) error {
	rows, err := ops.QueryPostgresStore(ctx, anchor, `SELECT physical.store_id, physical.version, owner.role, owner.agent_id, owner.schema_version
FROM $schema.openclaw_schema_meta physical CROSS JOIN $schema.schema_meta owner
WHERE physical.store='agent' AND owner.meta_key='primary'`)
	if err != nil || len(rows) != 1 {
		return fmt.Errorf("metadata unavailable: %s", id)
	}
	r := rows[0]
	n := PositiveSchemaVersion(r["version"])
	if n == 0 || n != PositiveSchemaVersion(r["schema_version"]) || n > version || exact && n != version || r["store_id"] != anchor.StoreID || r["role"] != "agent" || r["agent_id"] != id {
		return fmt.Errorf("PostgreSQL identity/version mismatch: %s", id)
	}
	return nil
}

const (
	defaultOpenClawBin         = "/usr/local/bin/openclaw"
	defaultOpenClawInstallRoot = "/usr/local/lib/node_modules/openclaw"
	maxAgentSchemaBytes        = 1024
	maxBuildInfoBytes          = 64 * 1024
)

func pathExists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func ResolveOpenClawInstallPaths(openclawBin string) (installRoot, runtimeRoot string, err error) {
	usingDefault := strings.TrimSpace(openclawBin) == ""
	if usingDefault {
		openclawBin = defaultOpenClawBin
	}
	resolved, evalErr := filepath.EvalSymlinks(openclawBin)
	if evalErr != nil {
		if usingDefault && errors.Is(evalErr, os.ErrNotExist) {
			return defaultOpenClawInstallRoot, defaultOpenClawInstallRoot, nil
		}
		return "", "", evalErr
	}
	dir := filepath.Dir(resolved)
	if pathExists(filepath.Join(dir, "manifest.json")) || pathExists(filepath.Join(dir, "runtime", "dist")) {
		return dir, filepath.Join(dir, "runtime"), nil
	}
	return dir, dir, nil
}

func readProtectedRegularFile(path string, owner uint32, forbiddenPerm os.FileMode, maxSize int64) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&forbiddenPerm != 0 || info.Size() > maxSize {
		return nil, errors.New("invalid immutable file")
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != owner {
		return nil, errors.New("invalid immutable file owner")
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxSize+1))
	if err != nil || int64(len(raw)) != info.Size() {
		return nil, errors.New("invalid immutable file content")
	}
	return raw, nil
}

func ImageAgentSchemaVersion() (int, error) {
	install, _, err := ResolveOpenClawInstallPaths("")
	if err != nil {
		return 0, errors.New("missing or invalid OpenClaw agent schema descriptor")
	}
	return readImageSchema(install, 0)
}

func readImageSchema(install string, owner uint32) (int, error) {
	invalid := errors.New("missing or invalid OpenClaw agent schema descriptor")
	raw, err := readProtectedRegularFile(filepath.Join(install, "octogee-agent-schema.json"), owner, 0222, maxAgentSchemaBytes)
	if err != nil {
		return 0, invalid
	}
	var desc struct {
		Schema, ReleaseHash string
		TargetVersion       int
	}
	if json.Unmarshal(raw, &desc) != nil || desc.Schema != "octogee.openclaw-agent-schema.v1" || desc.TargetVersion < 1 || int64(desc.TargetVersion) > 9007199254740991 {
		return 0, invalid
	}
	release, err := readProtectedRegularFile(filepath.Join(install, "dist", "build-info.json"), owner, 0022, maxBuildInfoBytes)
	hash := sha256.Sum256(release)
	if err != nil || desc.ReleaseHash != hex.EncodeToString(hash[:]) {
		return 0, invalid
	}
	return desc.TargetVersion, nil
}

func WriteImageAgentSchemaDescriptor(install, openclawBin string, owner uint32) error {
	if openclawBin == "" {
		openclawBin = defaultOpenClawBin
	}
	if install == "" {
		var err error
		install, _, err = ResolveOpenClawInstallPaths(openclawBin)
		if err != nil {
			return err
		}
	}
	probeRootRaw, err := os.MkdirTemp("", "image-schema-probe-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(probeRootRaw) }()
	probeRoot, err := filepath.EvalSymlinks(probeRootRaw)
	if err != nil {
		return err
	}
	releaseBytes, err := readProtectedRegularFile(filepath.Join(install, "dist", "build-info.json"), owner, 0022, maxBuildInfoBytes)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(releaseBytes)
	releaseHash := hex.EncodeToString(sum[:])

	probeFile := filepath.Join(probeRoot, "absent-schema-probe.sqlite")
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, openclawBin, "database", "preflight-agent", probeFile, "--agent-id", "octogee-image-schema-probe", "--json")
	cmd.Dir = probeRoot
	cmd.Env = []string{
		"PATH=/usr/local/bin:/usr/bin:/bin",
		"LANG=C.UTF-8",
		"NO_COLOR=1",
		"OPENCLAW_STATE_DIR=" + probeRoot,
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := cmd.Run()
	exitErr := &exec.ExitError{}
	if runErr == nil || !errors.As(runErr, &exitErr) || exitErr.ExitCode() != 1 {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" && runErr != nil {
			msg = runErr.Error()
		}
		return fmt.Errorf("openclaw preflight-agent probe failed: %s", msg)
	}
	var report map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		return errors.New("invalid OpenClaw agent descriptor")
	}
	foundVal, present := report["foundVersion"]
	targetVersion := PositiveSchemaVersion(report["targetVersion"])
	if report["schema"] != "openclaw.agent-schema-preflight.v1" ||
		report["agentId"] != "octogee-image-schema-probe" ||
		report["databasePath"] != probeFile ||
		report["status"] != "indeterminate" ||
		!present ||
		foundVal != nil ||
		report["requiresWrite"] != false ||
		targetVersion == 0 {
		return errors.New("OpenClaw agent descriptor does not match the installed artifact")
	}

	descriptor := map[string]any{
		"schema":        "octogee.openclaw-agent-schema.v1",
		"releaseHash":   releaseHash,
		"targetVersion": targetVersion,
	}
	encoded, err := json.Marshal(descriptor)
	if err != nil {
		return err
	}
	encoded = append(encoded, '\n')
	outPath := filepath.Join(install, "octogee-agent-schema.json")
	f, err := os.OpenFile(outPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o444)
	if err != nil {
		return err
	}
	_, werr := f.Write(encoded)
	cerr := f.Close()
	if werr != nil {
		return werr
	}
	if cerr != nil {
		return cerr
	}
	verified, err := readImageSchema(install, owner)
	if err != nil || verified != targetVersion {
		return errors.New("OpenClaw image schema descriptor verification failed")
	}
	return nil
}

func RunWriteImageAgentSchemaDescriptor(args []string) int {
	_ = args
	if err := WriteImageAgentSchemaDescriptor("", "", uint32(os.Getuid())); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}
