package sysconfig

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfiglease"
)

var errRestoreConfig = errors.New("acknowledged durable system config or held checkout changed")

func regularHeldFile(name string) ([]byte, error) {
	f, err := os.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Nlink != 1 {
		return nil, errRestoreConfig
	}
	return io.ReadAll(f)
}

func heldBaseline(root, slug string) ([]byte, error) {
	ok, err := sysconfiglease.IsSystemConfigRuntimeProjection(root, slug)
	if err != nil || !ok {
		return nil, errRestoreConfig
	}
	checkout := SystemConfigDir(root)
	if st, err := os.Lstat(checkout); err != nil || !st.IsDir() {
		return nil, errRestoreConfig
	}
	entries, err := os.ReadDir(checkout)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		name := entry.Name()
		if name == ".git" && entry.IsDir() {
			continue
		}
		if !entry.Type().IsRegular() || !isRegularHeldConfigFileName(name) && name != SystemConfigMetadataFilename && name != SystemConfigGitignoreFilename {
			return nil, errRestoreConfig
		}
	}
	contents, err := regularHeldFile(SystemConfigPath(root))
	if err != nil || AssertHeldRestoreConfigContents(string(contents), slug) != nil {
		return nil, errRestoreConfig
	}
	return contents, nil
}

func retainHeldMetadata(src, checkout, revision string, install bool) error {
	for _, name := range []string{SystemConfigMetadataFilename, SystemConfigGitignoreFilename} {
		expected, present := DefaultReadSystemConfigCommitBlob(src, revision, name)
		path := filepath.Join(checkout, name)
		if install && present {
			f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
			if err == nil {
				_, err = f.Write(expected)
				if err = errors.Join(err, f.Close()); err != nil {
					return err
				}
			} else if !errors.Is(err, os.ErrExist) {
				return err
			}
		}
		data, err := regularHeldFile(path)
		if !present && errors.Is(err, os.ErrNotExist) {
			continue
		}
		if !present || err != nil || !bytes.Equal(data, expected) {
			return errRestoreConfig
		}
	}
	return nil
}

// Retain only repository metadata in the isolated runtime checkout. The
// committed source config must never replace the held target's live policy.
func ReadRestorePreferences(slug, revision string, isolated bool, opts AuditOptions) (map[string]any, error) {
	head, err := ReadDurableSystemConfigHeadForSlug(slug, opts)
	if err != nil || !gitSHARe.MatchString(revision) || head != revision {
		return nil, errRestoreConfig
	}
	root := opts.OpenClawDir
	checkout := SystemConfigDir(root)
	var original []byte
	if isolated {
		original, err = heldBaseline(root, slug)
		if err != nil {
			return nil, err
		}
	}
	lookup := resolveEnvLookup(opts.LookupEnv)
	run := systemConfigGitRunner(slug, opts.Broker, lookup, nil, opts.GitExec)
	source := checkout
	_, statErr := os.Lstat(filepath.Join(checkout, ".git"))
	if !isolated || errors.Is(statErr, os.ErrNotExist) {
		staging, err := os.MkdirTemp(root, ".held-system-config-")
		if err != nil {
			return nil, err
		}
		defer os.RemoveAll(staging)
		source = filepath.Join(staging, "checkout")
		ok, err := cloneOrReuseSystemConfigRepo(slug, source, DefaultSystemConfigTemplatePath(lookup), opts.Broker, lookup, run, func(string) {})
		if err != nil || !ok {
			return nil, errRestoreConfig
		}
	}
	if head, ok := run(source, []string{"rev-parse", "HEAD"}, ""); !ok || head != revision {
		return nil, errRestoreConfig
	}
	raw, ok := DefaultReadSystemConfigCommitBlob(source, revision, OpenClawConfigFilename)
	desired := readTrackedConfigObject(string(raw))
	if !ok || desired == nil {
		return nil, errRestoreConfig
	}
	if head, err := ReadDurableSystemConfigHeadForSlug(slug, opts); err != nil || head != revision {
		return nil, errRestoreConfig
	}
	if isolated {
		current, err := heldBaseline(root, slug)
		if err != nil || !bytes.Equal(original, current) {
			return nil, errRestoreConfig
		}
		if err := retainHeldMetadata(source, checkout, revision, source != checkout); err != nil {
			return nil, err
		}
		if source != checkout {
			dest := filepath.Join(checkout, ".git")
			if _, err := os.Lstat(dest); !errors.Is(err, os.ErrNotExist) {
				return nil, errRestoreConfig
			}
			if err := os.Rename(filepath.Join(source, ".git"), dest); err != nil {
				return nil, err
			}
		}
	}
	return desired, nil
}

func RestorePreferencePatch(ctx context.Context, dir string, desired, baseline map[string]any, ids []string, isolated bool, lookup func(string) string) (map[string]any, []ConfigProjectionOmission, error) {
	fields, err := fieldsToProject(desired, baseline, ids, isolated)
	if err != nil {
		return nil, nil, err
	}
	if len(fields) == 0 {
		return map[string]any{}, []ConfigProjectionOmission{}, nil
	}
	omissions, err := PreflightDurableConfig(ctx, dir, desired, baseline, ids, isolated, lookup)
	if err != nil {
		return nil, nil, err
	}
	patch, err := preferencePatch(desired, baseline, ids, isolated, omissions)
	return patch, omissions, err
}
func preferencePatch(desired, baseline map[string]any, ids []string, isolated bool, omissions []ConfigProjectionOmission) (map[string]any, error) {
	fields, err := fieldsToProject(desired, baseline, ids, isolated)
	if err != nil {
		return nil, err
	}
	skipped := map[string]bool{}
	for _, o := range omissions {
		skipped[o.Path] = true
	}
	patch := map[string]any{}
	for _, field := range fields {
		if skipped[field.reportPath] {
			continue
		}
		if len(field.path) < 2 || field.path[1] == "list" {
			return nil, errRestoreConfig
		}
		writeField(patch, field.path, field.value, true)
	}
	return patch, nil
}
func VerifyRestoredPreferences(desired, applied map[string]any, ids []string, isolated bool, omissions []ConfigProjectionOmission) error {
	patch, err := preferencePatch(desired, applied, ids, isolated, omissions)
	if err != nil || len(patch) != 0 {
		return errRestoreConfig
	}
	return nil
}
