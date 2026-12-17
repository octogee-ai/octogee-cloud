package provisioner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
)

var errRefuseStage = errors.New("unsupported or unsafe staged import")

var errSharedAccountAllowlist = fmt.Errorf("%w: Mattermost account has no valid user allowlist", errRefuseStage)

// A pre-copy must never expose agent databases or announce mount completion.
// Leave existing user directories and live agent stores untouched.
func checkedImportRoots(s *rsyncImportSession) ([]string, error) {
	parents := []string{"git-metadata", "customers"}
	if s.mode == "keys" {
		parents = []string{"customer-keys"}
	} else if s.mode != "pre" {
		return nil, errRefuseStage
	}
	present := map[string]bool{}
	err := filepath.WalkDir(s.stage, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && !d.Type().IsRegular() {
			return errRefuseStage
		}
		if path == s.stage {
			return nil
		}
		rel, err := filepath.Rel(s.stage, path)
		if err != nil {
			return err
		}
		parts := strings.Split(rel, string(filepath.Separator))
		if parts[0] == "agents" && s.mode == "pre" {
			if len(parts) == 1 && d.IsDir() {
				return nil
			}
			if len(parts) == 2 && d.IsDir() && sysconfig.AgentIDBelongsToConfigOwner(parts[1], s.slug) {
				return filepath.SkipDir
			}
			return errRefuseStage
		}
		if !slices.Contains(parents, parts[0]) || len(parts) <= 2 && !d.IsDir() {
			return errRefuseStage
		}
		if len(parts) == 1 {
			return nil
		}
		if parts[1] != s.slug {
			return errRefuseStage
		}
		if len(parts) == 2 {
			present[parts[0]] = true
			return nil
		}
		if strings.HasPrefix(d.Name(), "openclaw-agent.sqlite") {
			return errRefuseStage
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !present[parents[len(parents)-1]] {
		return nil, errRefuseStage
	}
	return slices.DeleteFunc(parents, func(p string) bool { return !present[p] }), nil
}

func (m *MigrationHTTPState) installReceived(ctx context.Context, s *rsyncImportSession) (result error) {
	phase := "precopy-roots"
	defer func() { m.syncFailure(phase, result) }()
	parents, err := checkedImportRoots(s)
	if err != nil {
		return err
	}
	phase = "precopy-retained"
	if retained, err := m.retainCheckout(ctx, s, &phase); err != nil || retained {
		return err
	}
	phase = "precopy-copy"
	scratch, err := os.MkdirTemp(m.OpenClawDir, ".transfer-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(scratch)
	var paths []string
	for _, parent := range parents {
		root := filepath.Join(m.OpenClawDir, parent)
		if err := os.Mkdir(root, 0700); err != nil && !os.IsExist(err) {
			return err
		}
		if fi, err := os.Lstat(root); err != nil || !fi.IsDir() {
			return errRefuseStage
		}
		phase = "precopy-existing"
		rel := filepath.Join(parent, s.slug)
		if _, err := os.Lstat(filepath.Join(m.OpenClawDir, rel)); !os.IsNotExist(err) {
			return errRefuseStage
		}
		phase = "precopy-copy"
		paths = append(paths, rel)
		dst := filepath.Join(scratch, rel)
		if err := os.MkdirAll(dst, 0700); err != nil {
			return err
		}
		// Do not carry a source's proof of readiness over to the target.
		cmd := rsyncCommand(ctx, "-a", "--whole-file", "--no-owner", "--no-group", "--no-devices", "--no-specials", "--relative", "--recursive", "--from0", "--files-from=-", "--exclude=/*/*/.system/.mounted", "--exclude=/*/*/.system/.migrating-in",
			"--exclude=/*/*/.mounted", "--exclude=/*/*/.migrating-in.json", "--", "./", scratch+"/")
		cmd.Dir = s.stage
		cmd.Stdin = strings.NewReader(filepath.ToSlash(rel) + "\x00")
		if err := cmd.Run(); err != nil {
			return err
		}
	}
	if s.mode == "pre" {
		if err := WriteMigratingInPin(filepath.Join(scratch, "customers"), s.slug, time.Now().UnixMilli()); err != nil {
			return err
		}
	}
	if !m.untouchedTarget(ctx, s.slug) {
		return errRefuseStage
	}
	if !m.sessionCurrent(ctx, s) {
		return errRefuseStage
	}
	phase = "precopy-proof"
	var proof preCopyProof
	if s.mode == "pre" {
		proof, err = m.preCopyReceipt(ctx, scratch, s.transferScope)
		if err != nil {
			return err
		}
		file, err := publicationFile(m.OpenClawDir, s.slug, "pre.json")
		if err != nil {
			return err
		}
		if err := writeReceipt(file, proof); err != nil {
			return err
		}
	}
	phase = "precopy-authority"
	if err := m.noteIncoming(ctx, s, scratch, paths, &proof); err != nil {
		return err
	}
	if !m.untouchedTarget(ctx, s.slug) || !m.sessionCurrent(ctx, s) {
		return errRefuseStage
	}
	if s.mode == "keys" && m.Lifecycle.Gitea != nil {
		m.Lifecycle.Gitea.ClearCachedHTTPToken(s.slug)
	}
	phase = "precopy-install"
	for i, rel := range paths {
		if err := os.Rename(filepath.Join(scratch, rel), filepath.Join(m.OpenClawDir, rel)); err != nil {
			// Roll back just-published metadata if the workspace could not be installed.
			for _, prev := range paths[:i] {
				err = errors.Join(err, os.Rename(filepath.Join(m.OpenClawDir, prev), filepath.Join(scratch, prev)))
			}
			return err
		}
	}
	return nil
}

type seededFile struct {
	src, dst string
	dev, ino uint64
	mode     fs.FileMode
	mtime    time.Time
}

func isStageRuntimeMarker(rel string) bool {
	switch filepath.ToSlash(rel) {
	case MountedMarkerFile, MigratingInPinFile, ".mounted", ".migrating-in.json":
		return true
	}
	return false
}

func (m *MigrationHTTPState) finalStageBasis(scope transferScope) (string, []string) {
	if m.OpenClawDir == "" || m.GatewayID == "" || m.LookupEnv == nil {
		return "", nil
	}
	pod := m.LookupEnv("POD_UID")
	if pod == "" {
		return "", nil
	}
	root, err := filepath.EvalSymlinks(m.OpenClawDir)
	if err != nil {
		return "", nil
	}
	if file, err := publicationFile(root, scope.slug, "pre.json"); err == nil {
		var proof preCopyProof
		if readReceipt(file, &proof) == nil && proof.Migration == scope.migration && proof.Gateway == m.GatewayID && proof.Pod == pod && proof.Slug == scope.slug && proof.Workspace != "" {
			rels := []string{filepath.Join("customers", scope.slug)}
			if proof.Git != "" {
				rels = append(rels, filepath.Join("git-metadata", scope.slug))
			}
			return root, rels
		}
	}
	if file, err := publicationFile(root, scope.slug, "incoming.json"); err == nil {
		var in incomingReceipt
		if readReceipt(file, &in) == nil && in.Retained != nil && in.Migration == scope.migration && in.Gateway == m.GatewayID && in.Pod == pod && in.Slug == scope.slug {
			var rels []string
			if in.Retained.Workspace.Key.Inode != 0 {
				if key, err := dirKey(root, filepath.Join(root, "customers", scope.slug)); err == nil && key == in.Retained.Workspace.Key {
					rels = append(rels, filepath.Join("customers", scope.slug))
				}
			}
			if in.Retained.Git.Key.Inode != 0 {
				if key, err := dirKey(root, filepath.Join(root, "git-metadata", scope.slug)); err == nil && key == in.Retained.Git.Key {
					rels = append(rels, filepath.Join("git-metadata", scope.slug))
				}
			}
			if len(rels) > 0 {
				return root, rels
			}
		}
	}
	return "", nil
}

func (m *MigrationHTTPState) seedFinalStage(scope transferScope) (string, []seededFile, bool) {
	root, rels := m.finalStageBasis(scope)
	if len(rels) == 0 {
		return "", nil, false
	}
	stage, err := os.MkdirTemp(root, ".migration-stage-")
	if err != nil {
		return "", nil, false
	}
	var seeded []seededFile
	for _, rel := range rels {
		srcRoot := filepath.Join(root, rel)
		if err := runtimerestore.AssertUserStorePath(root, srcRoot); err != nil {
			_ = os.RemoveAll(stage)
			return "", nil, false
		}
		dstRoot := filepath.Join(stage, rel)
		isCustomer := strings.HasPrefix(filepath.ToSlash(rel), "customers/")
		err := filepath.WalkDir(srcRoot, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			sub, err := filepath.Rel(srcRoot, path)
			if err != nil {
				return err
			}
			if isCustomer && isStageRuntimeMarker(sub) {
				return nil
			}
			if !d.IsDir() && !d.Type().IsRegular() {
				return errRefuseStage
			}
			dstPath := filepath.Join(dstRoot, sub)
			if d.IsDir() {
				return os.MkdirAll(dstPath, 0700)
			}
			info, err := os.Lstat(path)
			if err != nil || !info.Mode().IsRegular() {
				return errRefuseStage
			}
			stat, ok := info.Sys().(*syscall.Stat_t)
			if !ok || stat.Ino == 0 {
				return errRefuseStage
			}
			if err := os.Link(path, dstPath); err != nil {
				return err
			}
			seeded = append(seeded, seededFile{
				src:   path,
				dst:   dstPath,
				dev:   uint64(stat.Dev),
				ino:   stat.Ino,
				mode:  info.Mode().Perm(),
				mtime: info.ModTime(),
			})
			return nil
		})
		if err != nil {
			_ = os.RemoveAll(stage)
			return "", nil, false
		}
	}
	return stage, seeded, true
}

func (s *rsyncImportSession) detachMutatedSeedLinks() error {
	if len(s.seeded) == 0 {
		return nil
	}
	buf := make([]byte, 128*1024)
	for _, f := range s.seeded {
		dstInfo, err := os.Lstat(f.dst)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return err
		}
		if !dstInfo.Mode().IsRegular() {
			continue
		}
		stat, ok := dstInfo.Sys().(*syscall.Stat_t)
		if !ok || uint64(stat.Dev) != f.dev || stat.Ino != f.ino {
			continue
		}
		if dstInfo.Mode().Perm() == f.mode && dstInfo.ModTime().Equal(f.mtime) {
			continue
		}
		if err := copySeededFile(f.dst, dstInfo.Mode().Perm(), dstInfo.ModTime(), buf); err != nil {
			return err
		}
		restoreSeedSource(f)
	}
	s.seeded = nil
	return nil
}

func copySeededFile(dst string, mode fs.FileMode, mtime time.Time, buf []byte) error {
	in, err := os.OpenFile(dst, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".seed-break-")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	_, copyErr := io.CopyBuffer(tmp, in, buf)
	closeErr := tmp.Close()
	if err := errors.Join(copyErr, closeErr); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Chmod(tmpPath, mode); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	_ = os.Chtimes(tmpPath, mtime, mtime)
	if err := os.Rename(tmpPath, dst); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

func restoreSeedSource(f seededFile) {
	info, err := os.Lstat(f.src)
	if err != nil || !info.Mode().IsRegular() {
		return
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || uint64(stat.Dev) != f.dev || stat.Ino != f.ino {
		return
	}
	if info.Mode().Perm() != f.mode || !info.ModTime().Equal(f.mtime) {
		_ = os.Chtimes(f.src, f.mtime, f.mtime)
		_ = os.Chmod(f.src, f.mode)
	}
}

func (s *rsyncImportSession) restoreMutatedSeedLinks() {
	for _, f := range s.seeded {
		restoreSeedSource(f)
	}
	s.seeded = nil
}
