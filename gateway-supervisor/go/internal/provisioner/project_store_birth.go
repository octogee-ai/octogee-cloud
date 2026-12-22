package provisioner

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"syscall"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
	"golang.org/x/sys/unix"
)

const birthAttr = "user.octogee.project-store-birth"

// The pinned agent engine initializes PostgreSQL in a transaction on its
// open SQLite file. Reserve only an empty inode, never a database identity:
// a pre-populated engine anchor would require an existing PostgreSQL schema.
// A creator already in progress owns another inode and cannot inherit this tag.
func (l *LifecycleService) reserveProjectBirth(ctx context.Context, store, generation string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		if _, err := os.Lstat(store + suffix); err == nil {
			return nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Dir(store), 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(store), ".octogee-birth-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if err := unix.Fsetxattr(int(f.Fd()), birthAttr, birthTag(st, generation, ""), unix.XATTR_CREATE); err != nil {
		// Preserve legacy coach availability on mounts without user xattrs.
		// No untagged inode can prove a project binding.
		if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EPERM) {
			if l.Log != nil {
				l.Log("[native-mount] project birth attribute unavailable; new project store cannot be registered")
			}
			return nil
		}
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := os.Link(f.Name(), store); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	return nil
}

func birthTag(st os.FileInfo, generation, payload string) []byte {
	mac := hmac.New(sha256.New, []byte(generation))
	fmt.Fprintf(mac, "%d/%s", st.Sys().(*syscall.Stat_t).Ino, payload)
	return mac.Sum(nil)
}

// A retry must reuse the same inode and generation. After PostgreSQL
// verification, seal it to one UUID and schema before the first report.
func (l *LifecycleService) projectStoreBirths(ctx context.Context, root string, snap *BrokerUserSnapshot, verified, recorded []fleetbroker.AgentAnchor) (map[string]string, error) {
	var proofs map[string]string
	err := l.visitProjectBirths(root, snap, func(_ int, id, store, generation string) error {
		for _, a := range verified {
			if id != a.AgentID || slices.Contains(recorded, a) {
				continue
			}
			f, err := os.OpenFile(store, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
			if err != nil {
				return err
			}
			defer f.Close()
			st, err := f.Stat()
			if err != nil || !st.Mode().IsRegular() {
				return errRefuseStage
			}
			tag, err := l.readBirthReceipt(f)
			if err != nil {
				return err
			}
			if tag == nil {
				if l.Log != nil {
					l.Log("[native-mount] missing project birth receipt; withholding first registration")
				}
				return nil
			}
			bound := birthTag(st, generation, a.Schema+"/"+a.StoreID)
			if hmac.Equal(tag, birthTag(st, generation, "")) {
				// Recheck after opening the tagged inode, including a rename
				// between the original PostgreSQL check and this report.
				local, err := l.mountAnchorOps.ReadPostgresAgentAnchor(ctx, store)
				if err != nil {
					return err
				}
				current, err := os.Lstat(store)
				if err != nil || !os.SameFile(st, current) || local == nil || local.StoreID != a.StoreID || local.Schema != a.Schema {
					return errRefuseStage
				}
				if err := unix.Fsetxattr(int(f.Fd()), birthAttr, bound, unix.XATTR_REPLACE); err != nil {
					return err
				}
				if err := f.Sync(); err != nil {
					return err
				}
			} else if !hmac.Equal(tag, bound) {
				if l.Log != nil {
					l.Log("[native-mount] stale project birth receipt; withholding first registration")
				}
				return nil
			}
			if proofs == nil {
				proofs = map[string]string{}
			}
			proofs[a.StoreID] = generation
			break
		}
		return nil
	})
	return proofs, err
}

func (l *LifecycleService) visitProjectBirths(root string, snap *BrokerUserSnapshot, visit func(i int, id, store, generation string) error) error {
	for i, p := range snap.ProjectAgents {
		if p.StoreGeneration == "" || !p.Active() {
			continue
		}
		if !identity.IsValidUsername(snap.Slug) || !identity.IsValidProjectID(p.ProjectID) {
			return errRefuseStage
		}
		id := "octogee-" + snap.Slug + "-proj-" + p.ProjectID + "-coach"
		store := runtimerestore.AgentStorePath(root, id)
		if err := runtimerestore.AssertUserStorePath(root, store); err != nil {
			return err
		}
		l.projectBirthMu.Lock()
		err := visit(i, id, store, p.StoreGeneration)
		l.projectBirthMu.Unlock()
		if err != nil {
			return err
		}
	}
	return nil
}

func (l *LifecycleService) readBirthReceipt(file *os.File) ([]byte, error) {
	read := l.readBirthAttr
	if read == nil {
		read = unix.Fgetxattr
	}
	var tag [sha256.Size]byte
	n, err := read(int(file.Fd()), birthAttr, tag[:])
	if err != nil {
		var errno syscall.Errno
		if errors.Is(err, unix.ENODATA) || errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.ENOSYS) ||
			errors.As(err, &errno) && unix.ErrnoName(errno) == "ENOATTR" {
			return nil, nil
		}
		return nil, err
	}
	if n != len(tag) {
		return nil, nil
	}
	return tag[:], nil
}

// Omit untrusted stores from both account bindings and agent activation.
// Leave their bytes intact for operator recovery. The broker snapshot stays
// unchanged so the next reconciliation can retry the missing project.
func (l *LifecycleService) projectMountSnapshot(ctx context.Context, snap *BrokerUserSnapshot, prepare bool) (*BrokerUserSnapshot, error) {
	if !slices.ContainsFunc(snap.ProjectAgents, func(p BrokerProjectAgent) bool { return p.Active() && p.StoreGeneration != "" }) {
		return snap, nil
	}
	registered, err := l.Broker.Base.ReadAgentAnchors(ctx, fleetbroker.ReadAgentAnchorsInput{UID: snap.UID, Slug: snap.Slug})
	if err != nil {
		return nil, err
	}
	if registered.Anchors == nil || registered.Migration != nil {
		return nil, errRefuseStage
	}
	if !l.Isolated && (registered.Assignment == nil || registered.Assignment.UID != snap.UID || registered.Assignment.State != "serving" || registered.Assignment.RestorePending) {
		return nil, errRefuseStage
	}
	return l.projectRoster(ctx, snap, registered.Anchors, prepare)
}

func (l *LifecycleService) projectRoster(ctx context.Context, snap *BrokerUserSnapshot, anchors []fleetbroker.AgentAnchor, prepare bool) (*BrokerUserSnapshot, error) {
	root := runtimerestore.OpenClawStateRoot(l.LookupEnv)
	out := *snap
	out.ProjectAgents = slices.Clone(snap.ProjectAgents)
	err := l.visitProjectBirths(root, snap, func(i int, id, path, generation string) error {
		var recorded *fleetbroker.AgentAnchor
		if index := slices.IndexFunc(anchors, func(a fleetbroker.AgentAnchor) bool { return a.AgentID == id }); index >= 0 {
			recorded = &anchors[index]
		} else if prepare {
			if err := l.reserveProjectBirth(ctx, path, generation); err != nil {
				return err
			}
		}
		allowed, err := l.projectFileMatches(ctx, id, path, generation, recorded, prepare)
		if err != nil {
			return err
		}
		if !allowed {
			if !prepare {
				return errRefuseStage
			}
			out.ProjectAgents[i].Enabled = false
			if l.Log != nil {
				l.Log("[native-mount] unverified project store excluded from activation")
			}
		}
		return nil
	})
	return &out, err
}

func (l *LifecycleService) projectFileMatches(ctx context.Context, id, path, generation string, recorded *fleetbroker.AgentAnchor, prepare bool) (bool, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		// Shared registration lands and verifies known stores before creation.
		return prepare && !l.Isolated && recorded != nil, nil
	}
	if err != nil {
		return false, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return false, errRefuseStage
	}
	var tag []byte
	if recorded == nil {
		tag, err = l.readBirthReceipt(f)
		if err != nil || tag == nil {
			return false, err
		}
		if hmac.Equal(tag, birthTag(st, generation, "")) {
			return true, nil
		}
	}
	local, err := l.mountAnchorOps.ReadPostgresAgentAnchor(ctx, path)
	if err != nil {
		return false, err
	}
	current, err := os.Lstat(path)
	if err != nil || !os.SameFile(st, current) || local == nil {
		return false, nil
	}
	a := fleetbroker.AgentAnchor{AgentID: id, StoreID: local.StoreID, Schema: local.Schema}
	if recorded != nil && a != *recorded || recorded == nil && !hmac.Equal(tag, birthTag(st, generation, a.Schema+"/"+a.StoreID)) {
		return false, nil
	}
	if l.Isolated {
		return true, runtimerestore.VerifyAgentAnchorInPostgres(ctx, l.mountAnchorOps, a)
	}
	return true, nil
}
