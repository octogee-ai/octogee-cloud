package provisioner

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"slices"
	"syscall"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
	"golang.org/x/sys/unix"
)

const birthAttr = "user.octogee.project-store-birth"

func birthTag(st os.FileInfo, generation, payload string) []byte {
	mac := hmac.New(sha256.New, []byte(generation))
	fmt.Fprintf(mac, "%d/%s", st.Sys().(*syscall.Stat_t).Ino, payload)
	return mac.Sum(nil)
}

// Ordinary reports only read a sealed receipt. They cannot legitimize
// an identity copied into an unregistered store.
func (l *LifecycleService) projectStoreBirths(ctx context.Context, root string, snap *BrokerUserSnapshot, verified, recorded []fleetbroker.AgentAnchor) (map[string]string, error) {
	var proofs map[string]string
	var batch []projectStoreCheck
	defer func() {
		for _, check := range batch {
			check.file.Close()
		}
	}()
	err := l.visitProjectBirths(root, snap, func(_ int, id, store, generation string) error {
		for _, a := range verified {
			if id != a.AgentID || slices.Contains(recorded, a) {
				continue
			}
			f, err := os.OpenFile(store, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
			if err != nil {
				return err
			}
			check := projectStoreCheck{file: f, path: store}
			if err := unix.Fstat(int(f.Fd()), &check.stat); err != nil {
				f.Close()
				return err
			}
			batch = append(batch, check)
			st, err := f.Stat()
			if err != nil || !st.Mode().IsRegular() {
				return errRefuseStage
			}
			tag, err := l.readBirthReceipt(f)
			if err != nil {
				return err
			}
			bound := birthTag(st, generation, a.Schema+"/"+a.StoreID)
			if !hmac.Equal(tag, bound) {
				if l.Log != nil {
					l.Log("[native-mount] missing or stale project birth receipt; withholding first registration")
				}
				return nil
			}
			// In-place writes can leave both the inode and seal intact.
			local, err := l.mountAnchorOps.ReadPostgresAgentAnchor(ctx, store)
			if err != nil {
				return err
			}
			if local == nil || local.StoreID != a.StoreID || local.Schema != a.Schema {
				return errRefuseStage
			}
			tag, err = l.readBirthReceipt(f)
			if err != nil || !hmac.Equal(tag, bound) {
				return errRefuseStage
			}
			if live, err := os.Lstat(store); err != nil || !os.SameFile(st, live) {
				return errRefuseStage
			}
			if proofs == nil {
				proofs = map[string]string{}
			}
			proofs[a.StoreID] = generation
			break
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, check := range batch {
		if !check.unchanged() {
			return nil, errRefuseStage
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return proofs, nil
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
		if err := visit(i, id, store, p.StoreGeneration); err != nil {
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
		if errors.Is(err, unix.ERANGE) || errors.Is(err, unix.ENODATA) || errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.ENOSYS) ||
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

func projectMountRead(snap *BrokerUserSnapshot) fleetbroker.ReadAgentAnchorsInput {
	req := fleetbroker.ReadAgentAnchorsInput{UID: snap.UID, Slug: snap.Slug}
	for _, p := range snap.ProjectAgents {
		if p.Active() {
			req.ConfiguredAgentIDs = append(req.ConfiguredAgentIDs, "octogee-"+snap.Slug+"-proj-"+p.ProjectID+"-coach")
		}
	}
	return req
}

// A matching UUID alone cannot authorize credentials from an older project.
func checkProjectGenerations(snap *BrokerUserSnapshot, registered fleetbroker.AgentAnchorsResponse) error {
	for _, p := range snap.ProjectAgents {
		if !p.Active() {
			continue
		}
		id := "octogee-" + snap.Slug + "-proj-" + p.ProjectID + "-coach"
		if slices.Contains(registered.RemovedProjectAgentIDs, id) || slices.Contains(registered.ArchivedAgentIDs, id) || slices.Contains(registered.InactiveProjectAgentIDs, id) {
			return errRefuseStage
		}
		current, present := registered.ProjectStoreGenerations[id]
		// A legacy broker has no generations and must not admit a challenged project.
		if current != p.StoreGeneration || (!present && registered.ProjectStoreGenerations != nil) {
			return errRefuseStage
		}
	}
	return nil
}

// Omit untrusted stores from both account bindings and agent activation.
// Leave their bytes intact for operator recovery. The broker snapshot stays
// unchanged so the next reconciliation can retry the missing project.
func (l *LifecycleService) projectMountSnapshot(ctx context.Context, snap *BrokerUserSnapshot, prepare bool) (*BrokerUserSnapshot, error) {
	request := projectMountRead(snap)
	if len(request.ConfiguredAgentIDs) == 0 {
		return snap, nil
	}
	// An offline configuration projection has no assigned tenant. Mounts
	// validated by the broker must always recheck their active agents.
	if !prepare && snap.UID == "" && l.Broker == nil && !slices.ContainsFunc(snap.ProjectAgents, func(p BrokerProjectAgent) bool { return p.StoreGeneration != "" }) {
		return snap, nil
	}
	if l.Broker == nil || l.Broker.Base == nil {
		return nil, errRefuseStage
	}
	registered, err := l.Broker.Base.ReadAgentAnchors(ctx, request)
	if err != nil {
		return nil, err
	}
	if registered.Anchors == nil || registered.Migration != nil {
		return nil, errRefuseStage
	}
	if !l.Isolated && (registered.Assignment == nil || registered.Assignment.UID != snap.UID || registered.Assignment.State != "serving" || registered.Assignment.RestorePending) {
		return nil, errRefuseStage
	}
	if err := checkProjectGenerations(snap, registered); err != nil {
		return nil, err
	}
	return l.projectRoster(ctx, snap, registered, prepare)
}

func (l *LifecycleService) projectRoster(ctx context.Context, snap *BrokerUserSnapshot, registered fleetbroker.AgentAnchorsResponse, prepare bool) (*BrokerUserSnapshot, error) {
	anchors := registered.Anchors
	root := runtimerestore.OpenClawStateRoot(l.LookupEnv)
	out := *snap
	out.ProjectAgents = slices.Clone(snap.ProjectAgents)
	var final []projectStoreCheck
	defer func() {
		for _, check := range final {
			check.file.Close()
		}
	}()
	err := l.visitProjectBirths(root, snap, func(i int, id, path, generation string) error {
		var recorded *fleetbroker.AgentAnchor
		if index := slices.IndexFunc(anchors, func(a fleetbroker.AgentAnchor) bool { return a.AgentID == id }); index >= 0 {
			recorded = &anchors[index]
		} else if prepare {
			var drift error
			err := l.stageProjectBirth(ctx, path, id, generation, func() error {
				drift = l.projectGenerationCurrent(ctx, snap, id, registered)
				return drift
			})
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if drift != nil && err != nil {
				return drift
			}
			if err != nil {
				out.ProjectAgents[i].Enabled = false
				if l.Log != nil {
					if errors.Is(err, errUnsealedProject) {
						l.Log("[native-mount] interrupted project store needs operator recovery for " + id)
					} else {
						l.Log("[native-mount] project store initialization failed for " + id)
					}
				}
				return nil
			}
		}
		allowed, err := l.projectFileMatches(ctx, id, path, generation, recorded, prepare, &final)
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
	if err != nil {
		return nil, err
	}
	// Pin every descriptor until all local readers have finished.
	for _, check := range final {
		if err := check.verify(); err != nil {
			return nil, err
		}
	}
	// Recheck authority after all blocking reads, even for
	// legacy stores that did not require a local birth receipt.
	if l.Isolated && !prepare && l.Broker != nil {
		latest, err := l.Broker.Base.ReadAgentAnchors(ctx, projectMountRead(snap))
		if err != nil {
			return nil, err
		}
		if latest.Anchors == nil || latest.Migration != nil || checkProjectGenerations(snap, latest) != nil {
			return nil, errRefuseStage
		}
		for _, id := range projectMountRead(snap).ConfiguredAgentIDs {
			match := func(a fleetbroker.AgentAnchor) bool { return a.AgentID == id }
			i, j := slices.IndexFunc(anchors, match), slices.IndexFunc(latest.Anchors, match)
			if (i < 0) != (j < 0) || (i >= 0 && anchors[i] != latest.Anchors[j]) {
				return nil, errRefuseStage
			}
		}
	}
	for _, check := range final {
		if !check.unchanged() {
			return nil, errRefuseStage
		}
	}
	return &out, ctx.Err()
}

type projectStoreCheck struct {
	path   string
	stat   unix.Stat_t
	file   *os.File
	verify func() error
}

func (c projectStoreCheck) unchanged() bool {
	var live unix.Stat_t
	return unix.Lstat(c.path, &live) == nil && c.stat.Dev == live.Dev && c.stat.Ino == live.Ino &&
		c.stat.Ctim == live.Ctim && c.stat.Mtim == live.Mtim && c.stat.Size == live.Size
}

func (l *LifecycleService) projectFileMatches(ctx context.Context, id, path, generation string, recorded *fleetbroker.AgentAnchor, prepare bool, final *[]projectStoreCheck) (bool, error) {
	// Preparation may quarantine a broken local store. Cancellation and
	// PostgreSQL failures still abort the mount, as does any final mismatch.
	invalid := func(err error) (bool, error) {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if prepare && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			return false, nil
		}
		return false, err
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		// Shared registration lands and verifies known stores before creation.
		return prepare && !l.Isolated && recorded != nil, ctx.Err()
	}
	if err != nil {
		return invalid(err)
	}
	retained := false
	defer func() {
		if !retained {
			f.Close()
		}
	}()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return invalid(errRefuseStage)
	}
	read := func() (fleetbroker.AgentAnchor, error) {
		var a fleetbroker.AgentAnchor
		if recorded == nil {
			tag, err := l.readBirthReceipt(f)
			if err != nil {
				return a, err
			}
			if tag == nil {
				return a, errRefuseStage
			}
		}
		local, err := l.mountAnchorOps.ReadPostgresAgentAnchor(ctx, path)
		if err != nil {
			return a, err
		}
		if local == nil {
			return a, errRefuseStage
		}
		a = fleetbroker.AgentAnchor{AgentID: id, StoreID: local.StoreID, Schema: local.Schema}
		if recorded == nil {
			tag, err := l.readBirthReceipt(f)
			if err != nil {
				return a, err
			}
			if !hmac.Equal(tag, birthTag(st, generation, a.Schema+"/"+a.StoreID)) {
				return a, errRefuseStage
			}
		}
		current, err := os.Lstat(path)
		if err != nil || !os.SameFile(st, current) || (recorded != nil && a != *recorded) {
			return a, errRefuseStage
		}
		return a, ctx.Err()
	}
	check := projectStoreCheck{file: f, path: path}
	if err := unix.Fstat(int(f.Fd()), &check.stat); err != nil {
		return invalid(err)
	}
	a, err := read()
	if err != nil {
		return invalid(err)
	}
	if l.Isolated {
		if err := runtimerestore.VerifyAgentAnchorInPostgres(ctx, l.mountAnchorOps, a); err != nil {
			return false, err
		}
		verify := func() error {
			if err := runtimerestore.AssertUserStorePath(runtimerestore.OpenClawStateRoot(l.LookupEnv), path); err != nil {
				return err
			}
			if current, err := os.Lstat(path); err != nil || !os.SameFile(st, current) {
				return errRefuseStage
			}
			after, err := read()
			if err != nil {
				return err
			}
			if after != a {
				return errRefuseStage
			}
			return ctx.Err()
		}
		if prepare {
			if err := verify(); err != nil {
				return invalid(err)
			}
		} else {
			check.verify = verify
			*final = append(*final, check)
			retained = true
		}
	}
	return true, ctx.Err()
}
