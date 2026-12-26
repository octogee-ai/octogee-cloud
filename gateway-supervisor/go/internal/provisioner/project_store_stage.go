package provisioner

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
	"golang.org/x/sys/unix"
)

// Only the agent database may use the deployment's PostgreSQL connection.
// Private state also prevents agents add from dispatching to the serving daemon.
func (l *LifecycleService) initializeProjectStore(ctx context.Context, dir, id string) error {
	dsn := l.LookupEnv("OPENCLAW_AGENT_STORE_DSN")
	if dsn == "" {
		return errRefuseStage
	}
	private, err := os.MkdirTemp("", "octogee-agent-bootstrap-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(private)
	config := filepath.Join(private, "openclaw.json")
	const json = `{"database":{"engine":"sqlite","families":{"agent":{"engine":"postgres"}},"postgres":{"connection":{"source":"env","provider":"default","id":"OPENCLAW_AGENT_STORE_DSN"},"schemaPrefix":"octogee"}},"agents":{"defaults":{"skipBootstrap":true}},"plugins":{"enabled":false}}`
	if err := os.WriteFile(config, []byte(json), 0600); err != nil {
		return err
	}
	bin := l.LookupEnv("OPENCLAW_BIN")
	if bin == "" {
		bin = "/usr/local/bin/openclaw"
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "agents", "add", id, "--non-interactive", "--agent-dir", dir, "--workspace", filepath.Join(private, "workspace"), "--json")
	cmd.Dir = private
	cmd.Env = []string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=" + private, "OPENCLAW_HOME=" + private, "OPENCLAW_CONFIG_PATH=" + config, "OPENCLAW_STATE_DIR=" + private, "OPENCLAW_AGENT_STORE_DSN=" + dsn, "OPENCLAW_NO_RESPAWN=1"}
	return cmd.Run()
}

func untouchedProjectStore(path string) bool {
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		if _, err := os.Lstat(path + suffix); !errors.Is(err, os.ErrNotExist) {
			return false
		}
	}
	return true
}

// Never expose a blank reservation. The native engine chooses the UUID, and
// the supervisor seals that exact identity while the store is still private.
// Keep interrupted outputs for recovery. Only a sealed result may resume
// without allocating a second PostgreSQL schema for the same generation.
func (l *LifecycleService) stageProjectBirth(ctx context.Context, store, id, generation string, current func() error) error {
	if !untouchedProjectStore(store) {
		return nil
	}
	parent := filepath.Dir(store)
	if err := os.MkdirAll(parent, 0700); err != nil {
		return err
	}
	stage := filepath.Join(parent, fmt.Sprintf(".octogee-birth-%x", sha256.Sum256([]byte(generation))))
	path := filepath.Join(stage, filepath.Base(store))
	err := os.Mkdir(stage, 0700)
	fresh := err == nil
	if !fresh && !errors.Is(err, os.ErrExist) {
		return err
	}
	if err := runtimerestore.AssertUserStorePath(parent, path); err != nil {
		return err
	}
	var initErr error
	if fresh {
		// Remove an empty directory on an early failure. Never recursively
		// erase an interrupted store or copy it over a concurrent writer.
		defer unix.Rmdir(stage)
		if err := unix.Setxattr(stage, birthAttr, []byte{1}, unix.XATTR_CREATE); err != nil {
			if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EPERM) {
				if l.Log != nil {
					l.Log("[native-mount] project birth attribute unavailable; new project store cannot be registered")
				}
				return nil
			}
			return err
		}
		initialize := l.birthInit
		if initialize == nil {
			initialize = l.initializeProjectStore
		}
		initErr = initialize(ctx, stage, id)
		if initErr != nil {
			// The CLI can fail after SQLite commits the anchor. Keep a sealed
			// candidate for re-verification, but never publish on a failed call.
			if st, err := os.Lstat(path); err != nil || !st.Mode().IsRegular() || st.Size() == 0 {
				return initErr
			}
		}
	}
	if err := runtimerestore.AssertUserStorePath(parent, path); err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if !fresh && errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer file.Close()
	st, err := file.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return errRefuseStage
	}
	var tag []byte
	if !fresh {
		tag, err = l.readBirthReceipt(file)
		if err != nil || tag == nil {
			return err
		}
	}
	if st.Size() == 0 {
		return errRefuseStage
	}
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if _, err := os.Lstat(path + suffix); !errors.Is(err, os.ErrNotExist) {
			return errRefuseStage
		}
	}
	local, err := l.mountAnchorOps.ReadPostgresAgentAnchor(ctx, path)
	if err != nil || local == nil {
		return errRefuseStage
	}
	a := fleetbroker.AgentAnchor{AgentID: id, Schema: local.Schema, StoreID: local.StoreID}
	if !runtimerestore.IsAgentAnchorValid(a) {
		return errRefuseStage
	}
	bound := birthTag(st, generation, a.Schema+"/"+a.StoreID)
	if fresh {
		if err := unix.Fsetxattr(int(file.Fd()), birthAttr, bound, unix.XATTR_CREATE); err != nil {
			return err
		}
		if err := file.Sync(); err != nil {
			return err
		}
	} else if !hmac.Equal(tag, bound) {
		return nil
	}
	// Both fresh and resumed candidates must match the engine's canonical
	// PostgreSQL owner before publication. A transient read can now retry.
	if err := runtimerestore.VerifyAgentAnchorInPostgres(ctx, l.mountAnchorOps, a); err != nil {
		return err
	}
	if initErr != nil {
		return initErr
	}
	if err := current(); err != nil {
		return err
	}
	live, err := os.Lstat(path)
	if err != nil || !os.SameFile(st, live) || !untouchedProjectStore(store) {
		return errRefuseStage
	}
	if err := publishNewStore(path, store); err != nil {
		return err
	}
	if !fresh {
		_ = unix.Rmdir(stage)
	}
	return nil
}

func (l *LifecycleService) projectGenerationCurrent(ctx context.Context, snap *BrokerUserSnapshot, id string, previous fleetbroker.AgentAnchorsResponse) error {
	fresh, err := l.Broker.Base.ReadAgentAnchors(ctx, projectMountRead(snap))
	if err != nil {
		return err
	}
	if fresh.Anchors == nil || fresh.Migration != nil || slices.ContainsFunc(fresh.Anchors, func(a fleetbroker.AgentAnchor) bool { return a.AgentID == id }) {
		return errRefuseStage
	}
	if !l.Isolated && (previous.Assignment == nil || fresh.Assignment == nil || fresh.Assignment.UID != snap.UID || fresh.Assignment.State != "serving" || fresh.Assignment.RestorePending || fresh.Assignment.Epoch != previous.Assignment.Epoch) {
		return errRefuseStage
	}
	return checkProjectGenerations(snap, fresh)
}
