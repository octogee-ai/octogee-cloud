package openclawboot

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const doctorOutputLimit = 2 << 20
const doctorMetadataLimit = 32 << 10

type doctorDiagnostics struct {
	dir      string
	identity string
	phases   []doctorObject
	sealed   bool
	log      func(string)
}

func safeDirectory(dir string, home bool) error {
	st, err := os.Lstat(dir)
	real, realErr := filepath.EvalSymlinks(dir)
	if err != nil || realErr != nil || real != dir || !st.IsDir() || int(st.Sys().(*syscall.Stat_t).Uid) != os.Getuid() || st.Mode().Perm()&0022 != 0 || !home && st.Mode().Perm() != 0700 {
		return errors.New("source Doctor diagnostics directory is unsafe")
	}
	return nil
}

func resolveParents(name string) (string, error) {
	name, err := filepath.Abs(name)
	if err != nil {
		return "", err
	}
	var missing string
	for {
		resolved, err := filepath.EvalSymlinks(name)
		if err == nil {
			return filepath.Join(resolved, missing), nil
		}
		if !errors.Is(err, os.ErrNotExist) || filepath.Dir(name) == name {
			return "", err
		}
		missing = filepath.Join(filepath.Base(name), missing)
		name = filepath.Dir(name)
	}
}
func validateEvidence(root string) error {
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	var size int64
	limits := map[string]int64{"stdout.bin": doctorOutputLimit, "stderr.bin": doctorOutputLimit, "metadata.pending": doctorMetadataLimit, "metadata.json": doctorMetadataLimit}
	for _, entry := range entries {
		name := entry.Name()
		dir := filepath.Join(root, name)
		if len(name) != 6 || !strings.HasPrefix(name, "slot-") || name[5] < '0' || name[5] > '7' || safeDirectory(dir, false) != nil {
			return errors.New("unknown source Doctor evidence slot")
		}
		files, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, file := range files {
			limit, ok := limits[file.Name()]
			info, err := file.Info()
			if err != nil || !ok || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Size() > limit {
				return errors.New("unsafe Doctor evidence")
			}
			stat := info.Sys().(*syscall.Stat_t)
			if stat.Nlink != 1 || int(stat.Uid) != os.Getuid() {
				return errors.New("unsafe Doctor evidence ownership")
			}
			size += info.Size()
		}
	}
	if size > 33<<20 {
		return errors.New("source Doctor evidence capacity exceeded")
	}
	return nil
}
func privateWrite(path string, b []byte) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return err
	}
	defer file.Close()
	st, err := file.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm() != 0600 || st.Sys().(*syscall.Stat_t).Nlink != 1 || int(st.Sys().(*syscall.Stat_t).Uid) != os.Getuid() {
		return errors.New("unsafe Doctor evidence file")
	}
	if _, err = file.Write(b); err != nil {
		return err
	}
	return file.Sync()
}
func syncDir(path string) error {
	dir, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}
func newDiagnostics(home string, excluded []string, requestID, release string, log func(string)) (*doctorDiagnostics, error) {
	home, err := filepath.Abs(home)
	if err != nil || safeDirectory(home, true) != nil {
		return nil, errors.New("source Doctor diagnostics HOME is unsafe")
	}
	root := filepath.Join(home, ".octogee-source-doctor-diagnostics")
	for _, path := range excluded {
		if strings.HasPrefix(path, "~/") {
			path = filepath.Join(home, path[2:])
		}
		real, err := resolveParents(path)
		if err != nil || root == real || strings.HasPrefix(root+"/", real+"/") || strings.HasPrefix(real+"/", root+"/") || real == "/" {
			return nil, errors.New("source Doctor diagnostics overlaps exported state")
		}
	}
	if err := os.Mkdir(root, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	if err := safeDirectory(root, false); err != nil {
		return nil, err
	}
	if err := validateEvidence(root); err != nil {
		return nil, err
	}
	raw, err := json.Marshal([]string{requestID, release})
	if err != nil {
		return nil, err
	}
	for slot := range 8 {
		dir := filepath.Join(root, fmt.Sprintf("slot-%d", slot))
		if err := os.Mkdir(dir, 0700); errors.Is(err, os.ErrExist) {
			continue
		} else if err != nil {
			return nil, err
		}
		if err := safeDirectory(dir, false); err != nil {
			return nil, err
		}
		d := &doctorDiagnostics{dir: dir, identity: fmt.Sprintf("%x", sha256.Sum256(raw)), log: log, phases: []doctorObject{}}
		if err := d.metadata("running"); err != nil {
			return nil, err
		}
		return d, syncDir(root)
	}
	return nil, errors.New("source Doctor diagnostics full; collect retained evidence before retrying")
}
func (d *doctorDiagnostics) metadata(status string) error {
	b, err := json.Marshal(doctorObject{"version": 1, "identity": d.identity, "status": status, "sealed": d.sealed, "phases": d.phases})
	if err != nil || len(b) > doctorMetadataLimit {
		return errors.New("invalid Doctor evidence metadata")
	}
	tmp := filepath.Join(d.dir, "metadata.pending")
	if err := privateWrite(tmp, b); err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(d.dir, "metadata.json")); err != nil {
		return err
	}
	return syncDir(d.dir)
}
func (d *doctorDiagnostics) seal(out doctorOutput) error {
	if d.sealed {
		return nil
	}
	for name, raw := range map[string][]byte{"stdout.bin": out.stdout, "stderr.bin": out.stderr} {
		if len(raw) > doctorOutputLimit {
			return errors.New("source Doctor output limit exceeded")
		}
		if err := privateWrite(filepath.Join(d.dir, name), raw); err != nil {
			return err
		}
	}
	d.sealed = true
	return d.metadata("running")
}
func (d *doctorDiagnostics) phase(name string, run func() error) error {
	start := time.Now()
	err := run()
	elapsed := time.Since(start).Milliseconds()
	status := "passed"
	if err != nil {
		status = "failed"
	}
	d.phases = append(d.phases, doctorObject{"phase": name, "elapsedMs": elapsed, "status": status})
	d.log(fmt.Sprintf("[openclaw-boot] source Doctor phase=%s status=%s elapsedMs=%d", name, status, elapsed))
	return err
}
