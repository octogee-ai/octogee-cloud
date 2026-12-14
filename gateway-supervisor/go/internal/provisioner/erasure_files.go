package provisioner

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

func vanishedHandle(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.ESRCH)
}

func readOnlyDatabaseHandle(path string) bool {
	body, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	for line := range strings.SplitSeq(string(body), "\n") {
		if flags, ok := strings.CutPrefix(line, "flags:"); ok {
			mode, err := strconv.ParseUint(strings.TrimSpace(flags), 8, 64)
			return err == nil && mode&3 == 0
		}
	}
	return false
}

// A successful detach must drain Native writers before the agent tree is
// removed. A read-only SQLite connection can retain its WAL and SHM handles.
func (e sharedUnmount) checkWriters(proc, root string) error {
	if len(e.Agents) == 0 {
		return nil
	}
	processes, err := os.ReadDir(proc)
	if err != nil {
		return err
	}
	dirs := make(map[string]bool, len(e.Agents))
	for _, id := range e.Agents {
		dirs[id] = true
	}
	prefix := filepath.Join(root, "agents") + string(filepath.Separator)
	for _, p := range processes {
		if _, err := strconv.Atoi(p.Name()); err != nil || !p.IsDir() {
			continue
		}
		base := filepath.Join(proc, p.Name())
		fds, err := os.ReadDir(filepath.Join(base, "fd"))
		if vanishedHandle(err) {
			continue
		}
		if err != nil {
			return err
		}
		readers := map[string]bool{}
		var sidecars []string
		for _, fd := range fds {
			path := filepath.Join(base, "fd", fd.Name())
			target, err := os.Readlink(path)
			if vanishedHandle(err) {
				continue
			}
			if err != nil {
				return err
			}
			rel, ok := strings.CutPrefix(target, prefix)
			id, _, inside := strings.Cut(rel, string(filepath.Separator))
			if !ok || !inside || !dirs[id] {
				continue
			}
			if strings.HasSuffix(target, " (deleted)") {
				if st, err := os.Stat(path); err == nil && st.Mode().IsRegular() {
					if sys, ok := st.Sys().(*syscall.Stat_t); ok && sys.Nlink == 0 {
						continue
					}
				}
				return errUnconfirmed
			}
			db := strings.TrimSuffix(strings.TrimSuffix(target, "-wal"), "-shm")
			if !strings.HasSuffix(db, ".sqlite") {
				return errUnconfirmed
			}
			if db != target {
				sidecars = append(sidecars, db)
				continue
			}
			if !readOnlyDatabaseHandle(filepath.Join(base, "fdinfo", fd.Name())) {
				return errUnconfirmed
			}
			readers[db] = true
		}
		for _, db := range sidecars {
			if !readers[db] {
				return errUnconfirmed
			}
		}
	}
	return nil
}
