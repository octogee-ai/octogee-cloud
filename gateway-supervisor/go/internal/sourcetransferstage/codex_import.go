package sourcetransferstage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
)

// PreparePortableCodex only operates in a private landing tree. Existing live
// families are never overwritten. Failure of one optional store is isolated,
// while cancellation or loss of the handoff authority aborts the transfer.
func (h PostgresHandoff) PreparePortableCodex(ctx context.Context, stage, landing string, log func(string)) error {
	if _, err := h.roster(); err != nil {
		return err
	}
	if err := h.Current(ctx); err != nil {
		return err
	}
	work, cancel := context.WithTimeout(ctx, codexBudget)
	defer cancel()
	left := int64(codexMaxTotalBytes)
	count := 0
	for _, a := range h.Anchors {
		home := filepath.Join("agents", a.AgentID, "agent", "codex-home")
		dir := filepath.Join(stage, home, codexSnapshotsDir)
		if err := runtimerestore.AssertUserStorePath(stage, dir); err != nil {
			return err
		}
		files, err := os.ReadDir(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		for _, f := range files {
			name, ok := strings.CutSuffix(f.Name(), ".backup")
			if !ok {
				continue
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if count >= codexMaxStores || left <= 0 || work.Err() != nil {
				if log != nil {
					log("[codex-store-snapshot] optional restore budget exhausted")
				}
				return h.Current(ctx)
			}
			count++
			rel := filepath.Join(home, name)
			if !isCodexDatabase(filepath.ToSlash(rel)) {
				continue
			}
			n, err := preparePortableDatabase(work, stage, landing, rel, min(left, codexMaxBytes))
			left -= n
			if err != nil && log != nil {
				log(fmt.Sprintf("[codex-store-snapshot] omitted optional database %s", rel))
			}
		}
	}
	return h.Current(ctx)
}

func preparePortableDatabase(ctx context.Context, stage, landing, rel string, limit int64) (int64, error) {
	file := filepath.Join(stage, filepath.Dir(rel), codexSnapshotsDir, filepath.Base(rel)+".backup")
	manifest, info, err := handoffFile(stage, file+".json", 1024)
	if err != nil {
		return 0, err
	}
	defer manifest.Close()
	data, err := io.ReadAll(io.LimitReader(manifest, info.Size()+1))
	var expected codexArtifact
	if err != nil || int64(len(data)) != info.Size() || json.Unmarshal(data, &expected) != nil || expected.Size <= 0 || expected.Size > limit {
		return 0, errHandoff
	}
	dst := filepath.Join(landing, rel)
	if err := runtimerestore.AssertUserStorePath(landing, dst); err != nil {
		return 0, err
	}
	for _, ext := range []string{"", "-wal", "-journal", "-shm"} {
		if _, err := os.Lstat(dst + ext); !errors.Is(err, os.ErrNotExist) {
			return 0, errHandoff
		}
	}
	parent := filepath.Dir(dst)
	if err := os.MkdirAll(parent, 0700); err != nil {
		return 0, err
	}
	tmp, err := os.MkdirTemp(parent, ".codex-import-")
	if err != nil {
		return 0, err
	}
	defer os.RemoveAll(tmp)
	tmpFile := filepath.Join(tmp, filepath.Base(dst))
	actual, err := copyArtifact(stage, file, landing, tmpFile, limit)
	if err != nil || actual != expected {
		return actual.Size, errHandoff
	}
	verified, err := defaultExportCodexSnapshot(ctx, tmpFile, "", limit)
	if err != nil || verified != expected {
		return actual.Size, errHandoff
	}
	if err := ctx.Err(); err != nil {
		return actual.Size, err
	}
	return actual.Size, os.Link(tmpFile, dst)
}
