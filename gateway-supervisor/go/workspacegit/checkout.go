package workspacegit

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"syscall"
)

var gitPointerRe = regexp.MustCompile(`^gitdir: [^\n]+\n?$`)

// ProjectGitfileIdentity identifies a linked checkout even when a replacement
// worktree has identical Git pointer contents.
func ProjectGitfileIdentity(root string) (string, bool, error) {
	loc := filepath.Join(root, ".git")
	f, err := os.OpenFile(loc, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", false, nil
		}
		return "", false, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", false, err
	}
	if info.IsDir() {
		return "", false, nil
	}
	if !info.Mode().IsRegular() || info.Size() > 8192 {
		return "", false, errors.New("invalid project Git pointer identity")
	}
	btimeNs, err := fileBirthtimeNs(f)
	if err != nil || btimeNs <= 0 {
		return "", false, errors.New("invalid project Git pointer identity")
	}
	raw, err := io.ReadAll(io.LimitReader(f, 8193))
	if err != nil {
		return "", false, err
	}
	pointer := string(raw)
	if !gitPointerRe.MatchString(pointer) {
		return "", false, errors.New("invalid project Git pointer")
	}
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%d:", btimeNs)
	_, _ = io.WriteString(h, pointer)
	return hex.EncodeToString(h.Sum(nil)), true, nil
}
