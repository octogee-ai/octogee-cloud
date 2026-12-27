package provisioner

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"golang.org/x/sys/unix"
)

// Only the publishing supervisor can distinguish a concurrent registration
// of its exact candidate from a previously registered project store.
type registeredProject struct{ anchor fleetbroker.AgentAnchor }

func (*registeredProject) Error() string { return "project store already registered" }

const publishAttr = "user.octogee.project-store-publishing"

// Persist intent on the locked parent before the rename. Store no credentials
// or generation value. A stale intent must not apply to another inode or seal.
func publicationMark(st unix.Stat_t, generationHash, seal []byte) []byte {
	h := sha256.New()
	h.Write(generationHash)
	h.Write(seal)
	fmt.Fprintf(h, "/%d/%d/%d/%d/%d", st.Dev, st.Ino, st.Size, st.Mtim.Sec, st.Mtim.Nsec)
	return h.Sum(append([]byte(nil), generationHash...))
}

func clearPublication(base *os.File) error {
	if err := unix.Fremovexattr(int(base.Fd()), publishAttr); err != nil {
		return err
	}
	return base.Sync()
}

// Resume only an interrupted rename. Never move a foreign or modified store.
// Keep the old generation's candidate private for independent recovery.
func (l *LifecycleService) recoverPublication(base *os.File, store, generation string, current func() error) error {
	var mark [2 * sha256.Size]byte
	n, err := unix.Fgetxattr(int(base.Fd()), publishAttr, mark[:])
	if err != nil {
		var errno syscall.Errno
		if errors.Is(err, unix.ENODATA) || errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.ENOSYS) || errors.As(err, &errno) && unix.ErrnoName(errno) == "ENOATTR" {
			return nil
		}
		return err
	}
	if n != len(mark) {
		return errRefuseStage
	}
	file, err := os.OpenFile(store, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		// A crash can leave intent on either side of a rename. Flush the
		// empty destination before retiring the marker. Keep any candidate.
		if err := current(); err != nil {
			return err
		}
		if !untouchedProjectStore(store) {
			return errRefuseStage
		}
		if err := base.Sync(); err != nil {
			return err
		}
		return clearPublication(base)
	}
	if err != nil {
		return err
	}
	defer file.Close()
	check := projectStoreCheck{file: file, path: store}
	if err := unix.Fstat(int(file.Fd()), &check.stat); err != nil || check.stat.Mode&unix.S_IFMT != unix.S_IFREG || check.stat.Nlink != 1 {
		return errRefuseStage
	}
	seal, err := l.readBirthReceipt(file)
	old := mark[:sha256.Size]
	if err != nil || seal == nil || !bytes.Equal(mark[:], publicationMark(check.stat, old, seal)) {
		return errRefuseStage
	}
	if err := current(); err != nil {
		return err
	}
	if !check.unchanged() || !noProjectSidecars(store) {
		return errRefuseStage
	}
	now := sha256.Sum256([]byte(generation))
	if !bytes.Equal(old, now[:]) {
		dir, err := os.MkdirTemp(base.Name(), ".octogee-interrupted-")
		if err != nil {
			return err
		}
		target, err := os.OpenFile(dir, os.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
		if err != nil {
			return err
		}
		defer target.Close()
		if !check.unchanged() {
			return errRefuseStage
		}
		if err := publishNewStore(int(base.Fd()), int(target.Fd()), filepath.Base(store)); err != nil {
			return err
		}
		if err := errors.Join(target.Sync(), base.Sync()); err != nil {
			return err
		}
	}
	return clearPublication(base)
}
