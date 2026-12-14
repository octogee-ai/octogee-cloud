package workspace

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

var renameCheckout = os.Rename

func quarantineCheckout(source, target string) error {
	err := renameCheckout(source, target)
	if err == nil || !errors.Is(err, syscall.EXDEV) {
		return err
	}
	if err := os.Mkdir(target, 0o700); err != nil {
		return err
	}
	if err := copyCheckoutTree(source, target); err != nil {
		if cleanupErr := os.RemoveAll(target); cleanupErr != nil {
			return errors.Join(err, cleanupErr)
		}
		return err
	}
	return os.RemoveAll(source)
}

func copyCheckoutTree(source, target string) error {
	return filepath.WalkDir(source, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(source, path)
		if err != nil || rel == "." {
			return err
		}
		dest := filepath.Join(target, rel)
		info, err := entry.Info()
		if err != nil {
			return err
		}
		switch mode := info.Mode(); {
		case mode.IsDir():
			return os.Mkdir(dest, mode.Perm())
		case mode&fs.ModeSymlink != 0:
			link, err := os.Readlink(path)
			if err != nil {
				return err
			}
			return os.Symlink(link, dest)
		case mode.IsRegular():
			return copyCheckoutFile(path, dest, info)
		default:
			return fmt.Errorf("checkout quarantine cannot copy %s", rel)
		}
	})
}

func copyCheckoutFile(source, target string, info fs.FileInfo) error {
	in, err := os.OpenFile(source, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, info.Mode().Perm())
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	if err := errors.Join(copyErr, out.Close()); err != nil {
		return err
	}
	if err := os.Chmod(target, info.Mode().Perm()); err != nil {
		return err
	}
	return os.Chtimes(target, info.ModTime(), info.ModTime())
}
