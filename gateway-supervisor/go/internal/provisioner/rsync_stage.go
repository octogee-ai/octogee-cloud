package provisioner

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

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
		cmd := rsyncCommand(ctx, "-a", "--no-owner", "--no-group", "--no-devices", "--no-specials", "--relative", "--recursive", "--from0", "--files-from=-", "--exclude=/*/*/.system/.mounted", "--exclude=/*/*/.system/.migrating-in",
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
