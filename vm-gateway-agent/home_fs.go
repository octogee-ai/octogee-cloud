package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

type ShellResult struct {
	Code   int
	Stdout string
	Stderr string
}

type HomeShell interface {
	Run(command string, args ...string) (ShellResult, error)
}

type HomeArchiveStreamer interface {
	StreamCommandToFileAndHash(command string, args []string, destPath string) (int64, string, error)
}

type osHomeShell struct{}

var DefaultHomeShell HomeShell = osHomeShell{}

func (osHomeShell) Run(command string, args ...string) (ShellResult, error) {
	cmd := exec.Command(command, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil {
		return ShellResult{Code: 0, Stdout: stdout.String(), Stderr: stderr.String()}, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return ShellResult{
			Code:   exitErr.ExitCode(),
			Stdout: stdout.String(),
			Stderr: err.Error() + "\n" + stderr.String(),
		}, nil
	}
	return ShellResult{
		Code:   127,
		Stdout: stdout.String(),
		Stderr: err.Error() + "\n" + stderr.String(),
	}, nil
}

func (osHomeShell) StreamCommandToFileAndHash(command string, args []string, destPath string) (int64, string, error) {
	out, err := os.OpenFile(destPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return 0, "", err
	}
	cmd := exec.Command(command, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = out.Close()
		return 0, "", err
	}
	if err := cmd.Start(); err != nil {
		_ = out.Close()
		return 0, "", err
	}
	h := sha256.New()
	size, copyErr := io.Copy(io.MultiWriter(out, h), stdout)
	waitErr := cmd.Wait()
	closeErr := out.Close()
	if copyErr != nil {
		if errors.Is(copyErr, syscall.ENOSPC) {
			return 0, "", fmt.Errorf("%s write failed: No space left on device: %w", command, copyErr)
		}
		return 0, "", copyErr
	}
	if waitErr != nil {
		firstArg := ""
		if len(args) > 0 {
			firstArg = args[0]
		}
		code := 127
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			code = exitErr.ExitCode()
		}
		detail := lastText(strings.TrimSpace(waitErr.Error()+"\n"+stderr.String()), 300)
		return 0, "", fmt.Errorf("%s %s exited %d: %s", command, firstArg, code, detail)
	}
	if closeErr != nil {
		return 0, "", closeErr
	}
	return size, hex.EncodeToString(h.Sum(nil)), nil
}

type HomeFsStreamSaver interface {
	SaveResponseWithHash(resp *http.Response, path string) (int64, string, error)
}

type HomeFs interface {
	ListDir(path string) ([]string, error)
	FreeBytes(path string) (int64, error)
	Exists(path string) (bool, error)
	FileSize(path string) (int64, error)
	SHA256(path string) (string, error)
	Mkdtemp(prefix string) (string, error)
	Rm(path string) error
	Touch(path string, atMs int64) error
	UploadBody(path string) (io.ReadCloser, int64, error)
	SaveResponse(resp *http.Response, path string) error
	Mkdir(path string, mode os.FileMode) error
	ReplaceDirectory(source, target string) error
	RetainToolStorage(source, target string) error
	ReplaceDirectoryContents(source, target string, preserved, metadataPreserved []string) error
}

type osHomeFs struct {
	stateRoot string
	renameFn  func(oldpath, newpath string) error
	statfsFn  func(path string, buf *syscall.Statfs_t) error
	copyDirFn func(source, stage string) error
}

func CreateHomeFs(stateRoot string) HomeFs {
	return &osHomeFs{
		stateRoot: stateRoot,
		renameFn:  os.Rename,
		statfsFn:  syscall.Statfs,
		copyDirFn: func(source, stage string) error {
			res, err := DefaultHomeShell.Run("cp", "-a", "--", source, stage)
			if err != nil {
				return err
			}
			if res.Code != 0 {
				return fmt.Errorf("cp -a exited %d: %s", res.Code, strings.TrimSpace(res.Stderr))
			}
			return nil
		},
	}
}

func pathExists(path string) (bool, error) {
	_, err := os.Stat(path)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, err
}

func (f *osHomeFs) Exists(path string) (bool, error) {
	return pathExists(path)
}

func (f *osHomeFs) ListDir(path string) ([]string, error) {
	ok, err := f.Exists(path)
	if err != nil || !ok {
		return []string{}, err
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return nil, err
	}
	names := make([]string, len(entries))
	for i, e := range entries {
		names[i] = e.Name()
	}
	return names, nil
}

func (f *osHomeFs) FreeBytes(path string) (int64, error) {
	var st syscall.Statfs_t
	if err := f.statfsFn(path, &st); err != nil {
		return 0, err
	}
	return int64(st.Bavail) * int64(st.Bsize), nil
}

func (f *osHomeFs) FileSize(path string) (int64, error) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	return info.Size(), nil
}

func (f *osHomeFs) SHA256(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	h := sha256.New()
	if _, err := io.Copy(h, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (f *osHomeFs) Mkdtemp(prefix string) (string, error) {
	root := f.stateRoot + "/tmp"
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", err
	}
	return os.MkdirTemp(root, prefix+"*")
}

func (f *osHomeFs) Rm(path string) error {
	return os.RemoveAll(path)
}

func (f *osHomeFs) Touch(path string, atMs int64) error {
	ok, err := f.Exists(path)
	if err != nil {
		return err
	}
	if !ok {
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			return err
		}
	}
	t := time.UnixMilli(atMs)
	return os.Chtimes(path, t, t)
}

func (f *osHomeFs) UploadBody(path string) (io.ReadCloser, int64, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, 0, err
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, 0, err
	}
	return file, info.Size(), nil
}

func (f *osHomeFs) SaveResponse(resp *http.Response, path string) error {
	_, _, err := f.SaveResponseWithHash(resp, path)
	return err
}

func (f *osHomeFs) SaveResponseWithHash(resp *http.Response, path string) (int64, string, error) {
	if resp.Body == nil {
		return 0, "", errors.New("home checkpoint download has no body")
	}
	out, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return 0, "", err
	}
	h := sha256.New()
	n, copyErr := io.Copy(out, io.TeeReader(resp.Body, h))
	closeErr := out.Close()
	if copyErr != nil {
		return 0, "", copyErr
	}
	if closeErr != nil {
		return 0, "", closeErr
	}
	return n, hex.EncodeToString(h.Sum(nil)), nil
}

func (f *osHomeFs) Mkdir(path string, mode os.FileMode) error {
	if mode == 0 {
		mode = 0o755
	}
	return os.MkdirAll(path, mode)
}

func (f *osHomeFs) restoreBackup(backup, target string) error {
	_, err := os.Lstat(target)
	if err == nil {
		return fmt.Errorf("home restore target was recreated: %s", target)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return f.renameFn(backup, target)
}

func (f *osHomeFs) ReplaceDirectory(source, target string) error {
	parent := filepath.Dir(target)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return err
	}
	temporary, err := os.MkdirTemp(parent, HomeReplaceStagingPrefix+"*")
	if err != nil {
		return err
	}
	stage := temporary + "/stage"
	backup := temporary + "/backup"
	backedUp := false
	installed := false
	defer func() {
		if !backedUp || installed {
			_ = os.RemoveAll(temporary)
		}
	}()

	run := func() error {
		if err := f.renameFn(source, stage); err != nil {
			if !errors.Is(err, syscall.EXDEV) {
				return err
			}
			if err := f.copyDirFn(source, stage); err != nil {
				return err
			}
		}
		ok, err := f.Exists(target)
		if err != nil {
			return err
		}
		if ok {
			if err := f.renameFn(target, backup); err != nil {
				return err
			}
			backedUp = true
		}
		if err := f.renameFn(stage, target); err != nil {
			return err
		}
		installed = true
		return nil
	}

	if err := run(); err != nil {
		if backedUp {
			if rbErr := f.restoreBackup(backup, target); rbErr != nil {
				return fmt.Errorf("home restore failed; backup retained at %s: %w", backup, errors.Join(err, rbErr))
			}
			backedUp = false
		}
		return err
	}
	return nil
}

func restorationDirectory(path string) (os.FileInfo, error) {
	meta, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	if !meta.IsDir() {
		return nil, fmt.Errorf("home restore path is not a directory: %s", path)
	}
	return meta, nil
}

type dirOwner struct {
	uid int
	gid int
}

func restoreDirectoryMetadata(target string, metadata, existing os.FileInfo, owner *dirOwner, preserved, metadataPreserved []string) error {
	allMetadataNested := true
	for _, p := range metadataPreserved {
		if !strings.Contains(p, "/") {
			allMetadataNested = false
			break
		}
	}
	if metadata != nil && allMetadataNested {
		uid, gid, mode, atime, mtime := fileStatMeta(metadata)
		if err := os.Chown(target, uid, gid); err != nil {
			return err
		}
		if err := os.Chmod(target, mode); err != nil {
			return err
		}
		return os.Chtimes(target, atime, mtime)
	}
	hasDirectPreserved := false
	for _, p := range preserved {
		if !strings.Contains(p, "/") {
			hasDirectPreserved = true
			break
		}
	}
	if existing == nil && hasDirectPreserved {
		if owner == nil {
			return fmt.Errorf("protected home directory has no user ownership: %s", target)
		}
		if err := os.Chown(target, owner.uid, owner.gid); err != nil {
			return err
		}
		return os.Chmod(target, 0o700)
	}
	return nil
}

func (f *osHomeFs) replaceContents(source, target string, preserved, metadataPreserved []string, homeOwner *dirOwner) error {
	metadata, err := restorationDirectory(source)
	if err != nil {
		return err
	}
	existing, err := restorationDirectory(target)
	if err != nil {
		return err
	}
	owner := homeOwner
	if owner == nil {
		if existing != nil {
			uid, gid, _, _, _ := fileStatMeta(existing)
			owner = &dirOwner{uid: uid, gid: gid}
		} else if metadata != nil {
			uid, gid, _, _, _ := fileStatMeta(metadata)
			owner = &dirOwner{uid: uid, gid: gid}
		}
	}
	var entries []string
	entrySet := make(map[string]bool)
	if metadata != nil {
		dirEntries, err := os.ReadDir(source)
		if err != nil {
			return err
		}
		for _, e := range dirEntries {
			entries = append(entries, e.Name())
			entrySet[e.Name()] = true
		}
	}
	preservedSet := make(map[string]bool, len(preserved))
	protectedSet := make(map[string]bool, len(preserved))
	var protectedEntries []string
	for _, p := range preserved {
		preservedSet[p] = true
		top := strings.SplitN(p, "/", 2)[0]
		if !protectedSet[top] {
			protectedSet[top] = true
			protectedEntries = append(protectedEntries, top)
		}
	}
	if err := os.MkdirAll(target, 0o755); err != nil {
		return err
	}
	targetEntries, err := os.ReadDir(target)
	if err != nil {
		return err
	}
	for _, e := range targetEntries {
		name := e.Name()
		if !entrySet[name] && !protectedSet[name] {
			if err := os.RemoveAll(target + "/" + name); err != nil {
				return err
			}
		}
	}
	seenUnion := make(map[string]bool, len(entries)+len(protectedEntries))
	var union []string
	for _, name := range entries {
		if !seenUnion[name] {
			seenUnion[name] = true
			union = append(union, name)
		}
	}
	for _, name := range protectedEntries {
		if !seenUnion[name] {
			seenUnion[name] = true
			union = append(union, name)
		}
	}
	for _, entry := range union {
		if preservedSet[entry] {
			continue
		}
		prefix := entry + "/"
		var nested []string
		for _, p := range preserved {
			if strings.HasPrefix(p, prefix) {
				nested = append(nested, p[len(prefix):])
			}
		}
		if len(nested) > 0 {
			var nestedMeta []string
			for _, p := range metadataPreserved {
				if strings.HasPrefix(p, prefix) {
					nestedMeta = append(nestedMeta, p[len(prefix):])
				}
			}
			if err := f.replaceContents(source+"/"+entry, target+"/"+entry, nested, nestedMeta, owner); err != nil {
				return err
			}
		} else {
			if err := f.ReplaceDirectory(source+"/"+entry, target+"/"+entry); err != nil {
				return err
			}
		}
	}
	return restoreDirectoryMetadata(target, metadata, existing, owner, preserved, metadataPreserved)
}

func (f *osHomeFs) ReplaceDirectoryContents(source, target string, preserved, metadataPreserved []string) error {
	return f.replaceContents(source, target, preserved, metadataPreserved, nil)
}

func toolRetentionParents(home string) error {
	owner, err := os.Lstat(home)
	if err != nil {
		return err
	}
	if !owner.IsDir() {
		return errors.New("archived native home is not a real directory")
	}
	uid, gid, _, _, _ := fileStatMeta(owner)
	for _, parent := range []string{home + "/.config", home + "/.config/octogee"} {
		info, err := os.Lstat(parent)
		if err == nil {
			if !info.IsDir() {
				return errors.New("archived native tool parent is not a real directory")
			}
			continue
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := os.Mkdir(parent, 0o700); err != nil {
			return err
		}
		if err := os.Chown(parent, uid, gid); err != nil {
			return err
		}
	}
	return nil
}

func randomUUIDv4() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func (f *osHomeFs) RetainToolStorage(source, target string) error {
	const suffix = "/.local/share/mise"
	if !strings.HasSuffix(source, suffix) {
		return errors.New("native tool retention path is invalid")
	}
	home := source[:len(source)-len(suffix)]
	if target != home+"/.config/octogee/mise-retained" {
		return errors.New("native tool retention path is invalid")
	}
	for _, parent := range []string{home, home + "/.local", home + "/.local/share"} {
		dir, err := restorationDirectory(parent)
		if err != nil {
			return err
		}
		if dir == nil {
			return nil
		}
	}
	meta, err := os.Lstat(source)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if meta.Mode()&os.ModeSymlink != 0 {
		return nil
	}
	if !meta.IsDir() {
		return errors.New("archived native tools are not a directory")
	}
	if err := toolRetentionParents(home); err != nil {
		return err
	}
	existing, err := os.Lstat(target)
	if err == nil {
		if !existing.IsDir() {
			return errors.New("retained native tools are not a real directory")
		}
		if err := f.renameFn(target, target+"-before-restore-"+randomUUIDv4()); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return f.renameFn(source, target)
}
