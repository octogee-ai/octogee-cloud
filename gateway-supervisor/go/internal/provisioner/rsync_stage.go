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

func (m *MigrationHTTPState) seedFinalStage(scope transferScope, stage string) bool {
	root, rels := m.finalStageBasis(scope)
	if len(rels) == 0 {
		return false
	}
	buf := make([]byte, 128*1024)
	for _, rel := range rels {
		srcRoot := filepath.Join(root, rel)
		if err := runtimerestore.AssertUserStorePath(root, srcRoot); err != nil {
			return false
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
			return copyStageBasisFile(path, dstPath, buf)
		})
		if err != nil {
			return false
		}
	}
	return true
}

func copyStageBasisFile(src, dst string, buf []byte) error {
	in, err := os.OpenFile(src, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return errRefuseStage
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, info.Mode().Perm())
	if err != nil {
		return err
	}
	_, copyErr := io.CopyBuffer(out, in, buf)
	closeErr := out.Close()
	if err := errors.Join(copyErr, closeErr); err != nil {
		_ = os.Remove(dst)
		return err
	}
	_ = os.Chtimes(dst, info.ModTime(), info.ModTime())
	return nil
}
