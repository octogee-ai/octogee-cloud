package edgeroutes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/workspace"
)

// Prepare a disposable checkout at the approved source commit. Only the
// imported commit and its objects enter the target before publication.
func (o importRepositoryOptions) stage(ctx context.Context) (string, error) {
	scratch, err := os.MkdirTemp("", "octogee-import-stage-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(scratch)
	if _, err = (importGit{dir: scratch}).git(ctx, "clone", "--quiet", "--no-hardlinks", "--no-checkout", "--no-tags", "--", o.SourceDir, "source"); err != nil {
		return "", err
	}
	stage := importGit{dir: filepath.Join(scratch, "source")}
	if _, err = stage.git(ctx, "read-tree", "--reset", "-u", o.SourceHead); err != nil {
		return "", err
	}
	if err = o.prepare(ctx, stage.dir); err != nil {
		return "", err
	}
	if _, err = stage.git(ctx, "add", "-A", "--", "."); err != nil {
		return "", err
	}
	tree, err := stage.git(ctx, "write-tree")
	if err != nil {
		return "", err
	}
	if _, err = stage.git(ctx, "fetch", "--quiet", "--no-tags", "--", o.TargetDir, o.DestinationHead); err != nil {
		return "", err
	}
	commit, err := stage.commit(ctx, tree, "Import agent workspace ("+o.ImportID+")", o.DestinationHead, o.SourceHead)
	if err != nil {
		return "", err
	}
	_, err = (importGit{dir: o.TargetDir}).git(ctx, "fetch", "--quiet", "--no-tags", "--", stage.dir, commit)
	return commit, err
}

func (o importRepositoryOptions) prepare(ctx context.Context, stageDir string) error {
	stage, err := os.OpenRoot(stageDir)
	if err != nil {
		return err
	}
	defer stage.Close()
	target, err := os.OpenRoot(o.TargetDir)
	if err != nil {
		return err
	}
	defer target.Close()
	for _, name := range []string{".files", "projects"} {
		if err = preserveImportPath(ctx, target, stage, name, true); err != nil {
			return err
		}
	}
	preserved := []string{"openclaw-workspace-state.json"}
	if o.WorkspacePolicy["preserveConvergedContextFiles"] == true {
		preserved = append(preserved, "AGENTS.md", "TOOLS.md")
	}
	for _, name := range preserved {
		if err = preserveImportPath(ctx, target, stage, name, false); err != nil {
			return err
		}
	}
	if err = mergeImportIgnore(stage, target); err != nil {
		return err
	}
	return o.normalizeBinaries(ctx, stage)
}

func readImportFile(root *os.Root, name string) ([]byte, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, importFailure("unsafe_platform_path")
	}
	if info.Size() > maxImportObjectBytes {
		return nil, importFailure("binary_too_large")
	}
	file, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxImportObjectBytes+1))
	if len(data) > maxImportObjectBytes {
		return nil, importFailure("binary_too_large")
	}
	return data, err
}

func preserveImportPath(ctx context.Context, target, stage *os.Root, name string, directory bool) error {
	if err := stage.RemoveAll(name); err != nil {
		return err
	}
	info, err := target.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.IsDir() != directory {
		return importFailure("unsafe_platform_path")
	}
	return fs.WalkDir(target.FS(), name, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err = ctx.Err(); err != nil {
			return err
		}
		if strings.EqualFold(entry.Name(), ".git") {
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if entry.IsDir() {
			return stage.MkdirAll(path, 0700)
		}
		data, err := readImportFile(target, path)
		if err != nil {
			return err
		}
		mode := fs.FileMode(0600)
		if stat, err := entry.Info(); err != nil {
			return err
		} else if stat.Mode()&0111 != 0 {
			mode = 0700
		}
		return writeImportFile(stage, path, data, mode)
	})
}

func mergeImportIgnore(stage, target *os.Root) error {
	const name = ".gitignore"
	var lines []string
	seen := map[string]bool{}
	for _, root := range []*os.Root{stage, target} {
		data, err := readImportFile(root, name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		for line := range strings.SplitSeq(string(data), "\n") {
			line = strings.TrimRight(line, " \r\t")
			if line != "" && !seen[line] {
				lines = append(lines, line)
				seen[line] = true
			}
		}
	}
	if len(lines) == 0 {
		return nil
	}
	return stage.WriteFile(name, []byte(strings.Join(lines, "\n")+"\n"), 0600)
}

func importTextFile(name string, data []byte) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".gitignore", ".md", ".mdx", ".txt", ".json", ".ts", ".tsx", ".js", ".jsx", ".html", ".css", ".yml", ".yaml", ".toml", ".env", ".sh", ".py", ".astro", ".xml", ".csv", ".sql", ".graphql", ".gql", ".svelte", ".vue":
		return true
	}
	return !bytes.Contains(data, []byte{0}) && utf8.Valid(data)
}

func (o importRepositoryOptions) normalizeBinaries(ctx context.Context, stage *os.Root) error {
	const path = workspace.ManifestObjectSuffix
	manifest := map[string]any{}
	data, err := readImportFile(stage, path)
	if err == nil {
		if json.Unmarshal(data, &manifest) != nil || manifest == nil {
			return importFailure("invalid_platform_manifest")
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	err = fs.WalkDir(stage.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err = ctx.Err(); err != nil {
			return err
		}
		if entry.IsDir() {
			switch name {
			case ".git", ".files", "projects":
				return fs.SkipDir
			}
			return nil
		}
		data, err := readImportFile(stage, name)
		if err != nil {
			return err
		}
		delete(manifest, name)
		if importTextFile(name, data) {
			return nil
		}
		if o.StoreBlob == nil {
			return importFailure("blob_store_unavailable")
		}
		m, err := o.StoreBlob(ctx, name, data, workspace.MimeTypeForPath(name))
		if err != nil {
			return err
		}
		if m == nil {
			return importFailure("blob_store_unavailable")
		}
		manifest[name] = m
		return stage.Remove(name)
	})
	if err != nil {
		return err
	}
	if len(manifest) == 0 {
		if err := stage.Remove(path); !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	out, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	// A published workspace must also be readable on the next gateway.
	if _, err := workspace.ParseManifest("customers/"+o.Slug+"/"+path, string(out)); err != nil {
		return importFailure("invalid_platform_manifest")
	}
	if err = stage.MkdirAll(".files", 0700); err != nil {
		return err
	}
	return stage.WriteFile(path, append(out, '\n'), 0600)
}
