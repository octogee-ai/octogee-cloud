package provisioner

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/workspacelease"
)

var (
	errWorkspaceMutationLeaseBusy = errors.New("workspace mutation lease is held")
	errUnsafeContextFileTarget    = errors.New("unsafe context file target")

	// Personal workspace files must never be deleted by platform policy.
	userOwnedContextFiles = map[string]bool{
		"SOUL.md":     true,
		"USER.md":     true,
		"MEMORY.md":   true,
		"IDENTITY.md": true,
		"BRIEF.md":    true,
	}

	// Only explicitly allowlisted transient platform context files may be removed.
	removableContextFiles = map[string]bool{
		"BOOTSTRAP.md": true,
	}
)

func (l *LifecycleService) applyContextFilePolicy(snap *BrokerUserSnapshot) error {
	if snap == nil {
		return nil
	}
	_, err := applyContextFilePolicy(l.CustomersDir, snap.Slug, snap.ContextFilePolicy, l.Log)
	if errors.Is(err, errUnsafeContextFileTarget) {
		if l.Log != nil {
			l.Log(fmt.Sprintf("[context-files] %s: skipping unsafe workspace removal target (non-fatal): %v", snap.Slug, err))
		}
		return nil
	}
	return err
}

func parseContextFilePolicyRemovedFiles(raw any) ([]string, error) {
	if raw == nil {
		return nil, nil
	}
	policy, ok := raw.(map[string]any)
	if !ok {
		return nil, errors.New("invalid contextFilePolicy: expected object")
	}
	rawFiles, exists := policy["removedFiles"]
	if !exists || rawFiles == nil {
		return nil, nil
	}

	var candidates []string
	switch v := rawFiles.(type) {
	case []any:
		candidates = make([]string, 0, len(v))
		for _, item := range v {
			name, ok := item.(string)
			if !ok {
				return nil, errors.New("invalid contextFilePolicy.removedFiles entry: expected string")
			}
			candidates = append(candidates, name)
		}
	case []string:
		candidates = v
	default:
		return nil, errors.New("invalid contextFilePolicy.removedFiles: expected array")
	}

	out := make([]string, 0, len(candidates))
	seen := make(map[string]bool, len(candidates))
	for _, name := range candidates {
		if err := validateRemovableContextFile(name); err != nil {
			return nil, err
		}
		if !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	return out, nil
}

func validateRemovableContextFile(name string) error {
	if name == "" || name == "." || name == ".." ||
		strings.ContainsAny(name, `/\`+"\x00") ||
		filepath.Base(name) != name ||
		filepath.Clean(name) != name {
		return fmt.Errorf("invalid context filename %q", name)
	}
	for owned := range userOwnedContextFiles {
		if strings.EqualFold(name, owned) {
			return fmt.Errorf("refusing to remove user-owned context file %q", name)
		}
	}
	if !removableContextFiles[name] {
		return fmt.Errorf("refusing to remove non-allowlisted context file %q", name)
	}
	return nil
}

func applyContextFilePolicy(customersDir, slug string, rawPolicy any, logFn func(string)) ([]string, error) {
	removedFiles, err := parseContextFilePolicyRemovedFiles(rawPolicy)
	if err != nil {
		return nil, fmt.Errorf("[context-files] %s: %w", slug, err)
	}
	if len(removedFiles) == 0 {
		return nil, nil
	}
	if !identity.IsValidUsername(slug) {
		return nil, fmt.Errorf("[context-files] invalid workspace slug %q", slug)
	}
	if customersDir == "" {
		return nil, fmt.Errorf("[context-files] %s: customers directory is empty", slug)
	}

	cleanCustomers := filepath.Clean(customersDir)
	baseInfo, err := os.Lstat(cleanCustomers)
	if err != nil {
		return nil, fmt.Errorf("[context-files] %s: stat customers directory: %w", slug, err)
	}
	if baseInfo.Mode()&os.ModeSymlink != 0 || !baseInfo.IsDir() {
		return nil, fmt.Errorf("[context-files] %s: refusing symlink or non-directory customers root", slug)
	}

	customerDir := filepath.Join(cleanCustomers, slug)
	dirInfo, err := os.Lstat(customerDir)
	if err != nil {
		return nil, fmt.Errorf("[context-files] %s: stat customer directory: %w", slug, err)
	}
	if dirInfo.Mode()&os.ModeSymlink != 0 || !dirInfo.IsDir() {
		return nil, fmt.Errorf("[context-files] %s: refusing symlink or non-directory %s", slug, customerDir)
	}

	lease, err := workspacelease.Acquire(customerDir, cleanCustomers)
	if err != nil {
		return nil, fmt.Errorf("[context-files] %s: acquire workspace mutation lease: %w", slug, err)
	}
	if lease == nil {
		return nil, fmt.Errorf("[context-files] %s: %w", slug, errWorkspaceMutationLeaseBusy)
	}
	defer func() { _ = lease.Release() }()

	customersRoot, err := os.OpenRoot(cleanCustomers)
	if err != nil {
		return nil, fmt.Errorf("[context-files] %s: open customers root: %w", slug, err)
	}
	defer customersRoot.Close()

	beforeDir, err := customersRoot.Lstat(slug)
	if err != nil {
		return nil, fmt.Errorf("[context-files] %s: stat customer directory: %w", slug, err)
	}
	if beforeDir.Mode()&os.ModeSymlink != 0 || !beforeDir.IsDir() {
		return nil, fmt.Errorf("[context-files] %s: refusing symlink or non-directory %s", slug, customerDir)
	}
	dir, err := customersRoot.OpenRoot(slug)
	if err != nil {
		return nil, fmt.Errorf("[context-files] %s: open customer directory: %w", slug, err)
	}
	defer dir.Close()

	afterDir, err := dir.Stat(".")
	if err != nil || !os.SameFile(beforeDir, afterDir) {
		return nil, fmt.Errorf("[context-files] %s: customer directory changed during open", slug)
	}

	var removed []string
	var unsafeErrs []error
	for _, name := range removedFiles {
		didRemove, err := removeConfinedRegularFile(dir, name)
		if err != nil {
			if errors.Is(err, errUnsafeContextFileTarget) {
				unsafeErrs = append(unsafeErrs, err)
				continue
			}
			return removed, fmt.Errorf("[context-files] %s: %w", slug, err)
		}
		if didRemove {
			removed = append(removed, name)
		}
	}
	if len(removed) > 0 && logFn != nil {
		logFn(fmt.Sprintf("[context-files] %s: removed %s", slug, strings.Join(removed, ", ")))
	}
	if len(unsafeErrs) > 0 {
		return removed, fmt.Errorf("[context-files] %s: %w", slug, errors.Join(unsafeErrs...))
	}
	return removed, nil
}

func removeConfinedRegularFile(dir *os.Root, name string) (bool, error) {
	lstat, err := dir.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := assertRemovableRegularFile(name, lstat); err != nil {
		return false, err
	}

	f, err := dir.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return false, fmt.Errorf("%w: refusing symlink %q", errUnsafeContextFileTarget, name)
		}
		return false, err
	}
	defer f.Close()

	fstat, err := f.Stat()
	if err != nil {
		return false, err
	}
	if err := assertRemovableRegularFile(name, fstat); err != nil {
		return false, err
	}
	if !os.SameFile(lstat, fstat) {
		return false, fmt.Errorf("file %q changed during verification", name)
	}

	again, err := dir.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := assertRemovableRegularFile(name, again); err != nil {
		return false, err
	}
	if !os.SameFile(fstat, again) {
		return false, fmt.Errorf("file %q changed before unlink", name)
	}

	if err := dir.Remove(name); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func assertRemovableRegularFile(name string, info os.FileInfo) error {
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: refusing symlink %q", errUnsafeContextFileTarget, name)
	}
	if info.IsDir() {
		return fmt.Errorf("%w: refusing directory %q", errUnsafeContextFileTarget, name)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%w: refusing non-regular file %q", errUnsafeContextFileTarget, name)
	}
	nlink, ok := fileNlink(info)
	if !ok || nlink != 1 {
		return fmt.Errorf("%w: refusing hardlinked file %q (nlink=%d)", errUnsafeContextFileTarget, name, nlink)
	}
	return nil
}

func fileNlink(info os.FileInfo) (uint64, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return 0, false
	}
	return uint64(st.Nlink), true
}
