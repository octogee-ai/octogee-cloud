package workspace

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

const (
	MaxDeletePaths                     = 50
	ErrBadDeletePaths     GitErrorCode = "BAD_DELETE_PATHS"
	ErrDeleteProtected    GitErrorCode = "DELETE_PROTECTED"
	ErrDeletePathNotFound GitErrorCode = "DELETE_PATH_NOT_FOUND"
	ErrDeleteNotSaved     GitErrorCode = "DELETE_NOT_SAVED"
	ErrDeleteUnsafePath   GitErrorCode = "DELETE_UNSAFE_PATH"
)

var errDeleteNotSaved = errors.New("content is not saved")

type DeletedPath struct {
	Path  string `json:"path"`
	Files int    `json:"files"`
}

// ParseDeletePaths accepts exact relative paths. A trailing slash may mark a folder.
func ParseDeletePaths(value any) ([]string, bool) {
	if value == nil {
		return nil, true
	}
	list, ok := value.([]any)
	if !ok || len(list) > MaxDeletePaths {
		return nil, false
	}
	var paths []string
	for _, item := range list {
		name, ok := item.(string)
		if !ok {
			return nil, false
		}
		name = strings.TrimSuffix(name, "/")
		if name == "." || !IsSafeRelativePath(name) || path.Clean(name) != name || !filepath.IsLocal(name) {
			return nil, false
		}
		for _, part := range strings.Split(name, "/") {
			if strings.EqualFold(part, ".git") {
				return nil, false
			}
		}
		if !slices.Contains(paths, name) {
			paths = append(paths, name)
		}
	}
	return paths, true
}

func within(name, folder string) bool {
	return name == folder || strings.HasPrefix(name, folder+"/")
}

func deleteProtected(dir string, repo CheckoutRepository, name string) bool {
	if within(name, path.Dir(ManifestObjectSuffix)) || slices.Contains(githubProjectMetaPaths, name) {
		return true
	}
	if repo.Kind == "workspace" && name == bootstrapFile {
		return true
	}
	return slices.ContainsFunc(WorkspaceExcludedPaths(dir), func(excluded string) bool { return within(name, excluded) })
}

// DeleteSavedPaths removes files from the checkout for the caller to commit.
// It checks every path before removing anything, and only removes content that
// HEAD can restore. Call it under the workspace mutation lease. Files removed
// by an earlier attempt that was not committed count as deleted. An error that
// comes with paths means the delete had started, so files may be gone.
// assetPrefix is empty for checkouts without a manifest of binary files.
func DeleteSavedPaths(ctx context.Context, runner GitRunner, dir string, repo CheckoutRepository, assetPrefix string, paths []string) ([]DeletedPath, *GitError) {
	if len(paths) == 0 {
		return nil, nil
	}
	if runner == nil {
		runner = DefaultGitRunner
	}
	refuse := func(code GitErrorCode, name string) *GitError {
		return &GitError{Code: code, Cwd: dir, Paths: []string{name}}
	}
	internal := func(err error) *GitError {
		return &GitError{Code: ErrInternal, Cwd: dir, Message: err.Error()}
	}
	specs := make([]string, 0, len(paths))
	for _, name := range paths {
		if deleteProtected(dir, repo, name) {
			return nil, refuse(ErrDeleteProtected, name)
		}
		specs = append(specs, ":(literal)"+name)
	}
	requested := func(name string) bool {
		return slices.ContainsFunc(paths, func(folder string) bool { return within(name, folder) })
	}

	head, gerr := GitHeadCommit(ctx, runner, dir)
	if gerr != nil {
		return nil, gerr
	}
	files := map[string]bool{}
	tree, gerr := runner(ctx, dir, append([]string{"ls-tree", "-r", "-z", "--name-only", head, "--"}, specs...), "", DefaultGitTimeout)
	if gerr != nil {
		return nil, gerr
	}
	for _, name := range strings.Split(tree, "\x00") {
		if name == "" {
			continue
		}
		if deleteProtected(dir, repo, name) {
			return nil, refuse(ErrDeleteProtected, name)
		}
		files[name] = true
	}
	savedAssets, before := map[string]bool{}, map[string]os.FileInfo{}
	if assetPrefix != "" {
		assets, unsaved, err := savedProjectAssets(ctx, runner, dir, assetPrefix, head, requested)
		if err != nil {
			return nil, internal(err)
		}
		if unsaved != "" {
			return nil, refuse(ErrDeleteNotSaved, unsaved)
		}
		for name, info := range assets {
			files[name], savedAssets[name] = true, true
			if info != nil {
				before[name] = info
			}
		}
	}

	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, internal(err)
	}
	defer root.Close()
	for name := range files {
		if savedAssets[name] {
			continue
		}
		_ = withCheckoutParent(root, name, func(parent *os.Root, base string) error {
			info, err := parent.Lstat(base)
			if err == nil {
				before[name] = info
			}
			return err
		})
	}

	status := append([]string{"status", "--porcelain=v1", "-z", "-uall", "--no-renames", "--"}, specs...)
	changes, gerr := runner(ctx, dir, append(status, excludedPathspecs(dir)...), "", DefaultGitTimeout)
	if gerr != nil {
		return nil, gerr
	}
	dropped := map[string]bool{}
	for _, entry := range ParsePorcelain(changes) {
		if entry.Change == "deleted" {
			dropped[entry.Path] = true
		} else if !(entry.Change == "untracked" && savedAssets[entry.Path]) {
			return nil, refuse(ErrDeleteNotSaved, entry.Path)
		}
	}
	// Status does not compare files marked assume-unchanged (a lowercase tag) or skip-worktree (S).
	tracked, gerr := runner(ctx, dir, append([]string{"ls-files", "-v", "-z", "--"}, specs...), "", DefaultGitTimeout)
	if gerr != nil {
		return nil, gerr
	}
	for _, line := range strings.Split(tracked, "\x00") {
		if tag, name, ok := strings.Cut(line, " "); ok && (tag == "S" || tag != strings.ToUpper(tag)) {
			return nil, refuse(ErrDeleteNotSaved, name)
		}
	}

	deleted := make([]DeletedPath, 0, len(paths))
	for _, folder := range paths {
		count := 0
		for name := range files {
			if within(name, folder) {
				count++
			}
		}
		if count == 0 {
			return nil, refuse(ErrDeletePathNotFound, folder)
		}
		deleted = append(deleted, DeletedPath{Path: folder, Files: count})
	}

	for name := range files {
		if err := withCheckoutParent(root, name, func(parent *os.Root, base string) error {
			info, err := parent.Lstat(base)
			if err == nil && info.IsDir() {
				return errUnsafeProjectAgentPath
			}
			if err == nil && (dropped[name] || !sameFileState(before[name], info)) {
				return errDeleteNotSaved
			}
			return err
		}); errors.Is(err, errDeleteNotSaved) {
			return nil, refuse(ErrDeleteNotSaved, name)
		} else if err != nil {
			return nil, refuse(ErrDeleteUnsafePath, name)
		}
	}
	remove := func(parent *os.Root, base string) error { return parent.Remove(base) }
	folders := map[string]bool{}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		if err := withCheckoutParent(root, name, remove); err != nil {
			return deleted, internal(err)
		}
		for folder := path.Dir(name); folder != "." && requested(folder); folder = path.Dir(folder) {
			folders[folder] = true
		}
	}
	// Git does not track folders. Leave one in place when it still holds ignored files.
	for _, folder := range slices.Backward(slices.Sorted(maps.Keys(folders))) {
		_ = withCheckoutParent(root, folder, func(parent *os.Root, base string) error {
			if info, err := parent.Lstat(base); err != nil || !info.IsDir() {
				return err
			}
			return parent.Remove(base)
		})
	}
	return deleted, nil
}

// sameFileState tells whether a file was left alone since before was read.
func sameFileState(before, now os.FileInfo) bool {
	return before != nil && os.SameFile(before, now) && before.Size() == now.Size() && before.ModTime().Equal(now.ModTime())
}

// withCheckoutParent refuses symlinks in every folder above name. A file that
// is already gone is not an error.
func withCheckoutParent(root *os.Root, name string, use func(*os.Root, string) error) error {
	parts := strings.Split(name, "/")
	parent, err := projectAgentDirectory(root, parts[:len(parts)-1], false)
	if err == nil {
		defer parent.Close()
		err = use(parent, parts[len(parts)-1])
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// savedProjectAssets lists the requested binary files that the manifest at head
// can restore, with the state of each file on disk when it was compared.
// unsaved names one that head cannot restore.
func savedProjectAssets(ctx context.Context, runner GitRunner, dir, prefix, head string, requested func(string) bool) (assets map[string]os.FileInfo, unsaved string, err error) {
	raw, ok, err := ReadWorkspaceManifestAtCommit(ctx, runner, dir, head)
	if err != nil || !ok {
		return nil, "", err
	}
	saved, err := ParseManifest(prefix+"/"+ManifestObjectSuffix, raw)
	if err != nil {
		return nil, "", err
	}
	current, _, err := ReadProjectAssetManifest(dir, prefix)
	if err != nil {
		return nil, "", err
	}
	local, err := ReadMaterializedProjectAssets(dir, prefix)
	if err != nil {
		return nil, "", err
	}
	assets = map[string]os.FileInfo{}
	for name, entry := range saved {
		if !requested(name) {
			continue
		}
		digest, info, err := checkoutFileSHA256(dir, name)
		present := !os.IsNotExist(err)
		if present && err != nil {
			return nil, name, nil
		}
		listed, isListed := current[name]
		switch {
		case !isListed && !present:
		case entry.SHA256 == "" || !sameAsset(listed, entry) || !sameAsset(local[name], entry) || present && digest != entry.SHA256:
			return nil, name, nil
		}
		assets[name] = info
	}
	return assets, "", nil
}

func checkoutFileSHA256(dir, name string) (string, os.FileInfo, error) {
	f, _, info, err := openConfinedRegularFile(dir, name)
	if err != nil {
		return "", nil, err
	}
	defer f.Close()
	sum := sha256.New()
	if _, err := io.Copy(sum, f); err != nil {
		return "", nil, err
	}
	return hex.EncodeToString(sum.Sum(nil)), info, nil
}
