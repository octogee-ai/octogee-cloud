package workspacelease

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfiglease"
)

const LockName = "octogee.workspace-mutation.lock"

var segmentRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)

var (
	ErrMetadataMissing      = errors.New("workspace git metadata is missing")
	ErrMetadataNotDirectory = errors.New("workspace git metadata is not a directory")
)

type Lease struct {
	inner *sysconfiglease.SyncLease
}

func (l *Lease) Release() error {
	return l.inner.Release()
}

func ProjectLockDir(dir, customersRoot string) (string, bool, error) {
	parts, ok := checkoutParts(dir, customersRoot)
	if !ok || len(parts) != 3 {
		return "", false, nil
	}
	lockDir := filepath.Join(filepath.Dir(filepath.Clean(customersRoot)), "git-source-switch-locks", parts[0], parts[2]+".git")
	if err := os.MkdirAll(lockDir, 0o700); err != nil {
		return "", false, err
	}
	return lockDir, true, nil
}

func LockDir(dir, customersRoot string) (string, error) {
	if lockDir, ok, err := ProjectLockDir(dir, customersRoot); err != nil || ok {
		return lockDir, err
	}
	gitDir := filepath.Join(dir, ".git")
	if parts, ok := checkoutParts(dir, customersRoot); ok && len(parts) == 1 {
		gitDir = filepath.Join(filepath.Dir(filepath.Clean(customersRoot)), "git-metadata", parts[0], "workspace.git")
	}
	info, err := os.Stat(gitDir)
	if errors.Is(err, os.ErrNotExist) {
		return "", ErrMetadataMissing
	}
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", ErrMetadataNotDirectory
	}
	return gitDir, nil
}

func Acquire(dir, customersRoot string) (*Lease, error) {
	lockDir, err := LockDir(dir, customersRoot)
	if err != nil {
		return nil, err
	}
	return AcquireAt(lockDir)
}

func AcquireAt(lockDir string) (*Lease, error) {
	inner, err := sysconfiglease.AcquireSyncLease(sysconfiglease.SyncLeaseOptions{OpenClawDir: lockDir, LockName: LockName})
	if err != nil || inner == nil {
		return nil, err
	}
	return &Lease{inner: inner}, nil
}

func checkoutParts(dir, customersRoot string) ([]string, bool) {
	rel, err := filepath.Rel(filepath.Clean(customersRoot), filepath.Clean(dir))
	if err != nil || rel == "." || filepath.IsAbs(rel) {
		return nil, false
	}
	parts := strings.Split(rel, string(filepath.Separator))
	switch {
	case len(parts) == 1 && segmentRe.MatchString(parts[0]):
		return parts, true
	case len(parts) == 3 && parts[1] == "projects" && segmentRe.MatchString(parts[0]) && segmentRe.MatchString(parts[2]):
		return parts, true
	}
	return nil, false
}
