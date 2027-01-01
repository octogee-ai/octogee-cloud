package provisioner

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
	"golang.org/x/sys/unix"
)

var errUnsealedProject = errors.New("interrupted project store requires independent recovery")

func extractPostgresDSNLoginUser(rawDSN string) (string, error) {
	trimmed := strings.TrimSpace(rawDSN)
	if trimmed == "" {
		return "", errors.New("unable to determine gateway login role for project schema authorization")
	}
	if parsed, err := url.Parse(trimmed); err == nil && (parsed.Scheme == "postgres" || parsed.Scheme == "postgresql") {
		if parsed.User != nil && parsed.User.Username() != "" {
			return parsed.User.Username(), nil
		}
		if u := strings.TrimSpace(parsed.Query().Get("user")); u != "" {
			return u, nil
		}
		return "", errors.New("unable to determine gateway login role for project schema authorization")
	}
	normalized, err := runtimerestore.NormalizePostgresDSN(trimmed)
	if err != nil || !strings.Contains(normalized, "user=") {
		return "", errors.New("unable to determine gateway login role for project schema authorization")
	}
	cfg, err := pgx.ParseConfig(normalized)
	if err != nil || strings.TrimSpace(cfg.User) == "" {
		return "", errors.New("unable to determine gateway login role for project schema authorization")
	}
	return strings.TrimSpace(cfg.User), nil
}

func (l *LifecycleService) precreateAuthorizedProjectSchema(ctx context.Context, dir, clientDSN, adminDSN string) error {
	loginUser, err := extractPostgresDSNLoginUser(clientDSN)
	if err != nil {
		return err
	}

	openAdmin := l.openSchemaAdmin
	if openAdmin == nil {
		openAdmin = func(ctx context.Context, dsn string) (runtimerestore.SchemaAdminDB, func(context.Context) error, error) {
			conn, err := runtimerestore.OpenSchemaAdminConn(ctx, dsn)
			if err != nil {
				return nil, nil, err
			}
			return conn, conn.Close, nil
		}
	}
	adminCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	adminDB, closeFn, err := openAdmin(adminCtx, adminDSN)
	if err != nil {
		return err
	}
	if closeFn != nil {
		defer func() { _ = closeFn(context.Background()) }()
	}

	ownerRole, err := runtimerestore.ResolveLoginOwnerRole(adminCtx, adminDB, loginUser)
	if err != nil {
		return err
	}
	if overrideOwner := strings.TrimSpace(l.LookupEnv("OPENCLAW_AGENT_STORE_OWNER_ROLE")); overrideOwner != "" && overrideOwner != ownerRole {
		return fmt.Errorf("OPENCLAW_AGENT_STORE_OWNER_ROLE %q does not match client login owner role %q", overrideOwner, ownerRole)
	}

	ops := l.mountAnchorOps
	if ops == nil {
		ops = runtimerestore.NodeAnchorOps{LookupEnv: l.LookupEnv}
	}
	anchorFile := filepath.Join(dir, "openclaw-agent.sqlite")
	anchor, err := ops.ReadPostgresAgentAnchor(ctx, anchorFile)
	if err != nil {
		return err
	}
	if anchor == nil {
		minted := runtimerestore.NewAgentPostgresAnchor()
		if _, err := runtimerestore.PublishAnchor(ctx, ops, anchorFile, minted, ""); err != nil {
			return err
		}
		anchor, err = ops.ReadPostgresAgentAnchor(ctx, anchorFile)
		if err != nil || anchor == nil {
			return errRefuseStage
		}
	}

	return runtimerestore.EnsureAuthorizedSchema(adminCtx, adminDB, anchor.Schema, ownerRole)
}

// Only the agent database may use the deployment's PostgreSQL connection.
// Private state also prevents agents add from dispatching to the serving daemon.
func (l *LifecycleService) initializeProjectStore(ctx context.Context, dir, id string, lock *os.File) error {
	dsn := l.LookupEnv("OPENCLAW_AGENT_STORE_DSN")
	if dsn == "" {
		return errRefuseStage
	}
	if adminDSN := strings.TrimSpace(l.LookupEnv("OPENCLAW_AGENT_STORE_ADMIN_DSN")); adminDSN != "" {
		if err := l.precreateAuthorizedProjectSchema(ctx, dir, dsn, adminDSN); err != nil {
			return err
		}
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
	cmd := exec.CommandContext(ctx, bin, "agents", "add", id, "--non-interactive", "--agent-dir", childStagePath(dir), "--workspace", filepath.Join(private, "workspace"), "--json")
	cmd.Dir = private
	// Keep the directory locked if the supervisor exits before the CLI.
	cmd.ExtraFiles = []*os.File{lock}
	cmd.Env = []string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=" + private, "OPENCLAW_HOME=" + private, "OPENCLAW_CONFIG_PATH=" + config, "OPENCLAW_STATE_DIR=" + private, "OPENCLAW_AGENT_STORE_DSN=" + dsn, "OPENCLAW_NO_RESPAWN=1"}
	return cmd.Run()
}

func untouchedProjectStore(path string) bool {
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		return false
	}
	return noProjectSidecars(path)
}

func noProjectSidecars(path string) bool {
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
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
	if err := ctx.Err(); err != nil {
		return err
	}
	parent := filepath.Dir(store)
	if err := os.MkdirAll(parent, 0700); err != nil {
		return err
	}
	// Serialize publication across generations, including rollback. Neither
	// the directory nor the candidate may be reopened through a new parent.
	base, err := os.OpenFile(parent, os.O_RDONLY|syscall.O_NOFOLLOW|unix.O_DIRECTORY, 0)
	if err != nil {
		return err
	}
	defer base.Close()
	if err := unix.Flock(int(base.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return err
	}
	parentInfo, err := base.Stat()
	if err != nil {
		return err
	}
	if err := l.recoverPublication(base, store, generation, current); err != nil {
		return err
	}
	if !untouchedProjectStore(store) {
		return nil
	}
	stage := filepath.Join(parent, fmt.Sprintf(".octogee-birth-%x", sha256.Sum256([]byte(generation))))
	path := filepath.Join(stage, filepath.Base(store))
	if err := os.Mkdir(stage, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	if err := runtimerestore.AssertUserStorePath(parent, path); err != nil {
		return err
	}
	lock, err := os.OpenFile(stage, os.O_RDONLY|syscall.O_NOFOLLOW|unix.O_DIRECTORY, 0)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return err
	}
	info, err := lock.Stat()
	if err != nil || info.Mode().Perm() != 0700 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return errRefuseStage
	}
	currentDirs := func() bool {
		p, err := os.Lstat(parent)
		if err != nil || !os.SameFile(parentInfo, p) {
			return false
		}
		d, err := os.Lstat(stage)
		return err == nil && os.SameFile(info, d)
	}
	if !currentDirs() || !untouchedProjectStore(store) {
		return errRefuseStage
	}
	// Only an empty, exclusively locked directory is safe to reinitialize.
	// Never mint a new identity over a partial database or its sidecars.
	files, err := lock.ReadDir(2)
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	fresh := len(files) == 0
	if !fresh && (len(files) != 1 || files[0].Name() != filepath.Base(store)) {
		return errUnsealedProject
	}
	var initErr error
	if fresh {
		// Remove an empty directory on an early failure. Never recursively
		// erase an interrupted store or copy it over a concurrent writer.
		defer func() {
			if currentDirs() {
				_ = unix.Rmdir(stage)
			}
		}()
		if err := unix.Fsetxattr(int(lock.Fd()), birthAttr, []byte{1}, 0); err != nil {
			if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EPERM) {
				if l.Log != nil {
					l.Log("[native-mount] project birth attribute unavailable; new project store cannot be registered")
				}
				return nil
			}
			return err
		}
		if l.birthInit == nil {
			initErr = l.initializeProjectStore(ctx, stage, id, lock)
		} else {
			initErr = l.birthInit(ctx, stage, id)
		}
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
	if !currentDirs() {
		return errRefuseStage
	}
	name := filepath.Base(store)
	fd, err := unix.Openat(int(lock.Fd()), name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if !fresh && errors.Is(err, os.ErrNotExist) {
		return errUnsealedProject
	}
	if err != nil {
		return err
	}
	file := os.NewFile(uintptr(fd), path)
	defer file.Close()
	st, err := file.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return errRefuseStage
	}
	check := projectStoreCheck{file: file, path: path}
	if err := unix.Fstat(fd, &check.stat); err != nil || check.stat.Nlink != 1 {
		return errRefuseStage
	}
	var tag []byte
	if !fresh {
		tag, err = l.readBirthReceipt(file)
		if err != nil {
			return err
		}
		if tag == nil {
			return errUnsealedProject
		}
	}
	if st.Size() == 0 {
		return errRefuseStage
	}
	if !noProjectSidecars(path) {
		return errRefuseStage
	}
	// Once initialization has committed a local anchor, finish sealing it
	// even if the mount was canceled. Only this private recovery step gets
	// a detached budget. A restart must still verify PostgreSQL ownership.
	sealCtx := ctx
	if fresh {
		var cancel context.CancelFunc
		sealCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
	}
	local, err := l.mountAnchorOps.ReadPostgresAgentAnchor(sealCtx, path)
	for attempt := 0; fresh && err != nil && attempt < 2; attempt++ {
		select {
		case <-sealCtx.Done():
			return sealCtx.Err()
		case <-time.After((25 * time.Millisecond) << attempt):
		}
		local, err = l.mountAnchorOps.ReadPostgresAgentAnchor(sealCtx, path)
	}
	if err := sealCtx.Err(); err != nil {
		return err
	}
	if err != nil || local == nil {
		return errRefuseStage
	}
	a := fleetbroker.AgentAnchor{AgentID: id, Schema: local.Schema, StoreID: local.StoreID}
	if !runtimerestore.IsAgentAnchorValid(a) {
		return errRefuseStage
	}
	if !currentDirs() || !check.unchanged() {
		return errRefuseStage
	}
	bound := birthTag(st, generation, a.Schema+"/"+a.StoreID)
	if fresh {
		if err := unix.Fsetxattr(int(file.Fd()), birthAttr, bound, unix.XATTR_CREATE); err != nil {
			return err
		}
		if err := unix.Fstat(fd, &check.stat); err != nil {
			return err
		}
	} else if !hmac.Equal(tag, bound) {
		return errUnsealedProject
	}
	// A receipt can survive a failed sync. Retry the durability barrier
	// for every recovered candidate before considering publication.
	if err := file.Sync(); err != nil {
		return err
	}
	if err := errors.Join(lock.Sync(), base.Sync()); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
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
	if !currentDirs() || !check.unchanged() || !untouchedProjectStore(store) {
		return errRefuseStage
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	gen := sha256.Sum256([]byte(generation))
	mark := publicationMark(check.stat, gen[:], bound)
	if err := unix.Fsetxattr(int(base.Fd()), publishAttr, mark, 0); err != nil {
		return err
	}
	if err := base.Sync(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !currentDirs() || !check.unchanged() || !noProjectSidecars(path) || !untouchedProjectStore(store) {
		return errRefuseStage
	}
	if err := publishNewStore(int(lock.Fd()), int(base.Fd()), name); err != nil {
		return errors.Join(err, clearPublication(base))
	}
	// Close the gap between the broker read and rename. Return only our
	// own, unchanged file to the locked stage, never overwrite a contender.
	check.path = store
	if err := unix.Fstat(fd, &check.stat); err != nil {
		return err
	}
	err = current()
	var registered *registeredProject
	if errors.As(err, &registered) && registered.anchor == a {
		err = nil
	}
	if err != nil {
		if !currentDirs() || !check.unchanged() || !noProjectSidecars(store) {
			return errors.Join(err, errRefuseStage)
		}
		rollback := publishNewStore(int(base.Fd()), int(lock.Fd()), name)
		return errors.Join(err, rollback, lock.Sync(), base.Sync())
	}
	if !currentDirs() || !check.unchanged() {
		return errRefuseStage
	}
	if err := errors.Join(lock.Sync(), base.Sync()); err != nil {
		return err
	}
	if err := clearPublication(base); err != nil {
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
	if fresh.Anchors == nil || fresh.Migration != nil {
		return errRefuseStage
	}
	if !l.Isolated && (previous.Assignment == nil || fresh.Assignment == nil || fresh.Assignment.UID != snap.UID || fresh.Assignment.State != "serving" || fresh.Assignment.RestorePending || fresh.Assignment.Epoch != previous.Assignment.Epoch) {
		return errRefuseStage
	}
	if err := checkProjectGenerations(snap, fresh); err != nil {
		return err
	}
	if i := slices.IndexFunc(fresh.Anchors, func(a fleetbroker.AgentAnchor) bool { return a.AgentID == id }); i >= 0 {
		return &registeredProject{fresh.Anchors[i]}
	}
	return nil
}
