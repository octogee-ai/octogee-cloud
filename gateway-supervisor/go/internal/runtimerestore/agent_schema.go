package runtimerestore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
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

func ImageAgentSchemaVersion() (int, error) {
	return readImageSchema("/usr/local/lib/node_modules/openclaw", 0)
}

func readImageSchema(install string, owner uint32) (int, error) {
	invalid := errors.New("missing or invalid OpenClaw agent schema descriptor")
	f, err := os.OpenFile(filepath.Join(install, "octogee-agent-schema.json"), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return 0, invalid
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0222 != 0 || info.Size() > 1024 {
		return 0, invalid
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != owner {
		return 0, invalid
	}
	var desc struct {
		Schema, ReleaseHash string
		TargetVersion       int
	}
	raw, err := io.ReadAll(io.LimitReader(f, 1025))
	if err != nil || int64(len(raw)) != info.Size() || json.Unmarshal(raw, &desc) != nil || desc.Schema != "octogee.openclaw-agent-schema.v1" || desc.TargetVersion < 1 || int64(desc.TargetVersion) > 9007199254740991 {
		return 0, invalid
	}
	release, err := os.ReadFile(filepath.Join(install, "dist", "build-info.json"))
	hash := sha256.Sum256(release)
	if err != nil || desc.ReleaseHash != hex.EncodeToString(hash[:]) {
		return 0, invalid
	}
	return desc.TargetVersion, nil
}
