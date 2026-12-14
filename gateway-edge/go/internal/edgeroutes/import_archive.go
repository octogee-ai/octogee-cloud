package edgeroutes

import (
	"archive/zip"
	"bytes"
	"context"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"
)

var (
	importObjectPath = regexp.MustCompile(`^objects/(?:[0-9a-f]{2}/[0-9a-f]{38}|pack/pack-[0-9a-f]{40}\.(?:pack|idx))$`)
	importRefPath    = regexp.MustCompile(`^refs/(heads|tags|remotes|notes)/[A-Za-z0-9][A-Za-z0-9._/-]{0,249}$`)
)

func localImportRef(ref string) (string, bool) {
	match := importRefPath.FindStringSubmatch(ref)
	if match == nil || strings.Contains(ref, "..") || strings.Contains(ref, "//") || strings.HasSuffix(ref, "/") || strings.HasSuffix(ref, ".") || strings.HasSuffix(ref, ".lock") {
		return "", false
	}
	return match[1], true
}

func localImportGitPath(name string) bool {
	if name == "HEAD" || name == "packed-refs" || importObjectPath.MatchString(name) {
		return true
	}
	kind, ok := localImportRef(name)
	return ok && (kind == "heads" || kind == "tags")
}

func cleanImportRefs(data []byte) ([]byte, error) {
	bad := importFailure("unsafe_archive_entry")
	if !utf8.Valid(data) {
		return nil, bad
	}
	var out []string
	tag := false
	for _, line := range strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n") {
		switch {
		case line == "" || strings.HasPrefix(line, "#"):
		case strings.HasPrefix(line, "^"):
			if !tag || !gitSHARe.MatchString(line[1:]) {
				return nil, bad
			}
			tag = false
		default:
			sha, ref, found := strings.Cut(line, " ")
			kind, ok := localImportRef(ref)
			if !found || !ok || !gitSHARe.MatchString(sha) {
				return nil, bad
			}
			tag = kind == "tags"
			if kind == "remotes" || kind == "notes" {
				continue
			}
		}
		out = append(out, line)
	}
	return []byte(strings.Join(out, "\n")), nil
}

func readImportEntries(ctx context.Context, archive []byte) (map[string][]byte, error) {
	if len(archive) > maxImportArchiveBytes {
		return nil, importFailure("archive_too_large")
	}
	zr, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		return nil, importFailure("invalid_archive")
	}
	entries := map[string][]byte{}
	count, total := 0, uint64(0)
	for _, file := range zr.File {
		if err = ctx.Err(); err != nil {
			return nil, err
		}
		if file.FileInfo().IsDir() {
			continue
		}
		count++
		if count > maxImportEntries || file.UncompressedSize64 > maxImportEntryBytes || total+file.UncompressedSize64 > maxImportUnpackedBytes {
			return nil, importFailure("archive_too_large")
		}
		total += file.UncompressedSize64
		name := file.Name
		if _, dup := entries[name]; dup || !file.Mode().IsRegular() || !fs.ValidPath(name) || !utf8.ValidString(name) || strings.ContainsAny(name, "\\\x00") {
			return nil, importFailure("unsafe_archive_entry")
		}
		switch name {
		case "manifest.json", "portable-agent.json", "config-inventory.json", "doctor-candidate.json":
		default:
			if path, ok := strings.CutPrefix(name, "workspace/"); ok {
				if !allowedImportWorkspacePath(path) {
					continue
				}
			} else if path, ok := strings.CutPrefix(name, "git/"); !ok || !localImportGitPath(path) {
				return nil, importFailure("unsafe_archive_entry")
			}
		}
		reader, err := file.Open()
		if err != nil {
			return nil, importFailure("invalid_archive")
		}
		data, err := io.ReadAll(io.LimitReader(reader, int64(file.UncompressedSize64)+1))
		closeErr := reader.Close()
		if err != nil || closeErr != nil || uint64(len(data)) != file.UncompressedSize64 {
			return nil, importFailure("invalid_archive")
		}
		entries[name] = data
	}
	return entries, nil
}

func writeImportFile(root *os.Root, name string, data []byte, mode fs.FileMode) error {
	if err := root.MkdirAll(filepath.Dir(name), 0700); err != nil {
		return err
	}
	f, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	return closeErr
}

func restoreLocalSource(ctx context.Context, archive []byte) (dir, head string, manifest, artifacts map[string]any, cleanup func(), err error) {
	entries, err := readImportEntries(ctx, archive)
	if err != nil {
		return
	}
	manifest, artifacts, err = parseLocalImportMetadata(entries)
	if err != nil {
		return
	}
	dir, err = os.MkdirTemp("", "octogee-agent-import-local-")
	if err != nil {
		return
	}
	cleanup = func() { _ = os.RemoveAll(dir) }
	defer func() {
		if err != nil {
			cleanup()
		}
	}()
	root, err := os.OpenRoot(dir)
	if err != nil {
		return
	}
	defer root.Close()
	g := importGit{dir: dir, fixedTime: true}
	head, err = g.restoreArchive(ctx, root, entries, manifest["hadGit"] == true)
	return
}

func (g importGit) restoreArchive(ctx context.Context, root *os.Root, entries map[string][]byte, hadGit bool) (string, error) {
	hasGit := false
	for key, data := range entries {
		name, git := strings.CutPrefix(key, "git/")
		if !git {
			continue
		}
		hasGit = true
		if name == "packed-refs" {
			var err error
			data, err = cleanImportRefs(data)
			if err != nil {
				return "", err
			}
		}
		if err := writeImportFile(root, ".git/"+name, data, 0600); err != nil {
			return "", importFailure("unsafe_archive_entry")
		}
	}
	if hasGit != hadGit {
		return "", importFailure("invalid_archive_metadata")
	}
	var executable map[string]bool
	message := "Import local agent workspace"
	if !hasGit {
		if _, err := g.git(ctx, "init", "--quiet", "--initial-branch", "main"); err != nil {
			return "", err
		}
	} else {
		message = "Capture imported local workspace changes"
		if err := root.MkdirAll(".git/refs/heads", 0700); err != nil {
			return "", err
		}
		head, err := g.head(ctx)
		if err != nil {
			return "", importFailure("git_source_invalid")
		}
		head, err = sanitizeImportHistory(ctx, g.dir, head)
		if err != nil {
			return "", err
		}
		if _, err = g.git(ctx, "fsck", "--strict", "--no-dangling"); err != nil {
			return "", err
		}
		if _, _, _, executable, err = g.tracked(ctx, head); err != nil {
			return "", err
		}
		if err = clearImportStage(root); err != nil {
			return "", err
		}
	}
	for key, data := range entries {
		name, ok := strings.CutPrefix(key, "workspace/")
		if !ok {
			continue
		}
		mode := fs.FileMode(0600)
		if executable[name] {
			mode = 0700
		}
		if err := writeImportFile(root, name, data, mode); err != nil {
			return "", importFailure("unsafe_archive_entry")
		}
	}
	if _, err := g.git(ctx, "add", "--all", "--force", "--", "."); err != nil {
		return "", err
	}
	status, err := g.git(ctx, "status", "--porcelain", "--untracked-files=all")
	if err != nil {
		return "", err
	}
	if status != "" {
		if _, err = g.git(ctx, "commit", "--quiet", "-m", message); err != nil {
			return "", err
		}
	}
	return g.head(ctx)
}

// Used only on newly created private staging directories.
func clearImportStage(root *os.Root) error {
	paths, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return err
	}
	for _, path := range paths {
		if path.Name() != ".git" {
			if err = root.RemoveAll(path.Name()); err != nil {
				return err
			}
		}
	}
	return nil
}
