package runtimerestore

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestImageSchemaDescriptor(t *testing.T) {
	check := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	root := t.TempDir()
	check(os.Mkdir(filepath.Join(root, "dist"), 0700))
	info := []byte("fixture")
	check(os.WriteFile(filepath.Join(root, "dist", "build-info.json"), info, 0600))
	valid := fmt.Sprintf(`{"schema":"octogee.openclaw-agent-schema.v1","targetVersion":16,"releaseHash":"%x"}`, sha256.Sum256(info))
	uid := uint32(os.Getuid())
	for _, tc := range []struct {
		name, raw string
		mode      os.FileMode
		owner     uint32
		want      int
	}{
		{"match", valid, 0444, uid, 16},
		{"release", strings.Replace(valid, "releaseHash", "other", 1), 0444, uid, 0},
		{"owner", valid, 0444, uid + 1, 0},
		{"writable", valid, 0644, uid, 0},
		{"version", strings.Replace(valid, ":16,", ":0,", 1), 0444, uid, 0},
		{"oversize", valid + strings.Repeat(" ", 1024), 0444, uid, 0},
		{"symlink", valid, 0444, uid, 0},
	} {
		file := filepath.Join(root, "octogee-agent-schema.json")
		if tc.name == "symlink" {
			check(os.WriteFile(file+".real", []byte(tc.raw), tc.mode))
			check(os.Symlink(file+".real", file))
		} else {
			check(os.WriteFile(file, []byte(tc.raw), tc.mode))
		}
		got, err := readImageSchema(root, tc.owner)
		if got != tc.want || (err == nil) != (tc.want != 0) {
			t.Errorf("%s got %d, %v", tc.name, got, err)
		}
		check(os.Remove(file))
	}
}

type schemaRows struct {
	AnchorOps
	row map[string]any
}

func (o schemaRows) QueryPostgresStore(_ context.Context, _ PostgresAnchor, _ string) ([]map[string]any, error) {
	return []map[string]any{o.row}, nil
}

func TestAgentSchemaPreflight(t *testing.T) {
	a := PostgresAnchor{StoreID: "fixture"}
	const id = "octogee-alice-coach"
	row := map[string]any{"store_id": a.StoreID, "role": "agent", "agent_id": id, "schema_version": "16", "version": float64(16)}
	for _, tc := range []struct {
		key         string
		value       any
		version     int
		exact, want bool
	}{
		{"version", float64(16), 16, true, true}, {"version", float64(16), 17, false, true},
		{"version", float64(16), 17, true, false}, {"version", float64(16), 15, false, false},
		{"role", "state", 16, true, false}, {"agent_id", "other", 16, true, false},
		{"schema_version", "016", 16, true, false}, {"version", 15.5, 16, true, false}, {"store_id", "other", 16, true, false},
	} {
		before := row[tc.key]
		row[tc.key] = tc.value
		err := VerifyAgentSchema(t.Context(), schemaRows{row: row}, a, id, tc.version, tc.exact)
		if (err == nil) != tc.want {
			t.Errorf("%+v returned %v", tc, err)
		}
		row[tc.key] = before
	}
}
