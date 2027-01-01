package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
)

const (
	scratchMigrateContainerPath = "/.octogee-migrate-scratch"
	// The helper runs from the agent's own image, which installs the agent here.
	scratchMigrateImageBinary = "/usr/local/bin/octogee-vm-gateway-agent"
	maxScratchMigrationPasses = 3
	// Linux UIDs and GIDs are unsigned 32-bit integers, and 0xffffffff (-1) is
	// reserved by chown(2)/fchown(2) to mean "leave unchanged".
	maxScratchID uint64 = math.MaxUint32 - 1
)

var (
	scratchNameRe   = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)
	scratchVolumeRe = regexp.MustCompile(`^octogee-scratch-[a-f0-9]{16}-([a-z][a-z0-9-]{0,62})$`)
)

func ScratchVolumeName(vmID, name string) (string, error) {
	if vmID == "" {
		return "", errors.New("missing VM scratch identity")
	}
	if !scratchNameRe.MatchString(name) {
		return "", errors.New("invalid scratch volume name")
	}
	sum := sha256.Sum256([]byte(vmID))
	return fmt.Sprintf("octogee-scratch-%s-%s", hex.EncodeToString(sum[:])[:16], name), nil
}

func assertScratchResponse(status int, what string) error {
	if status < 200 || status >= 300 {
		return &DockerEngineError{Status: status, Message: fmt.Sprintf("%s: HTTP %d", what, status)}
	}
	return nil
}

func scratchRoot(ctx context.Context, engine DockerEngine, stateRoot string) (string, error) {
	resp, err := engine.Request(ctx, http.MethodGet, "/info", nil, nil)
	if err != nil {
		return "", err
	}
	if err := assertScratchResponse(resp.Status, "inspect Docker scratch storage"); err != nil {
		return "", err
	}
	info, err := decodeDockerBody[struct {
		DockerRootDir string `json:"DockerRootDir"`
	}](resp)
	if err != nil {
		return "", err
	}
	root := info.DockerRootDir
	if !strings.HasPrefix(root, "/") ||
		root == stateRoot ||
		strings.HasPrefix(root, stateRoot+"/") ||
		root == "/home" ||
		strings.HasPrefix(root, "/home/") ||
		path.Clean(root) != root {
		return "", errors.New("Docker scratch storage must be on platform storage outside retained home")
	}
	return root, nil
}

type scratchVolume struct {
	Name       string            `json:"Name"`
	Driver     string            `json:"Driver"`
	Mountpoint string            `json:"Mountpoint"`
	Labels     map[string]string `json:"Labels"`
	Options    map[string]string `json:"Options"`
}

type vmLock struct {
	held    bool
	waiters []chan struct{}
}

type ScratchPermissionCache struct {
	mu         sync.Mutex
	ready      map[string]string
	locks      map[string]*vmLock
	onLockWait func(vmID string)
}

func (c *ScratchPermissionCache) unlockVM(vmID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	lk := c.locks[vmID]
	if lk == nil {
		return
	}
	if len(lk.waiters) > 0 {
		next := lk.waiters[0]
		lk.waiters = lk.waiters[1:]
		close(next)
		return
	}
	lk.held = false
	delete(c.locks, vmID)
}

type scratchVolumeState struct {
	gen              uint64
	recursiveTouched bool
}

type scratchVolumeCoordinator struct {
	mu      sync.Mutex
	locks   map[string]*vmLock
	volumes map[string]*scratchVolumeState
}

var globalScratchCoord = &scratchVolumeCoordinator{}

func (c *scratchVolumeCoordinator) unlockKey(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	lk := c.locks[key]
	if lk == nil {
		return
	}
	if len(lk.waiters) > 0 {
		next := lk.waiters[0]
		lk.waiters = lk.waiters[1:]
		close(next)
		return
	}
	lk.held = false
	delete(c.locks, key)
}

func (c *scratchVolumeCoordinator) lockKey(ctx context.Context, key string) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.mu.Lock()
	if c.locks == nil {
		c.locks = make(map[string]*vmLock)
	}
	lk, ok := c.locks[key]
	if !ok {
		lk = &vmLock{}
		c.locks[key] = lk
	}
	if !lk.held {
		lk.held = true
		c.mu.Unlock()
		var once sync.Once
		return func() { once.Do(func() { c.unlockKey(key) }) }, nil
	}
	waitCh := make(chan struct{})
	lk.waiters = append(lk.waiters, waitCh)
	c.mu.Unlock()

	select {
	case <-waitCh:
		var once sync.Once
		return func() { once.Do(func() { c.unlockKey(key) }) }, nil
	case <-ctx.Done():
		c.mu.Lock()
		removed := false
		for i, ch := range lk.waiters {
			if ch == waitCh {
				lk.waiters = append(lk.waiters[:i], lk.waiters[i+1:]...)
				removed = true
				break
			}
		}
		c.mu.Unlock()
		if !removed {
			c.unlockKey(key)
		}
		return nil, ctx.Err()
	}
}

func (c *scratchVolumeCoordinator) lockKeys(ctx context.Context, keys []string) (func(), error) {
	unique := make([]string, 0, len(keys))
	seen := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		if _, ok := seen[k]; ok {
			continue
		}
		seen[k] = struct{}{}
		unique = append(unique, k)
	}
	sort.Strings(unique)
	unlocks := make([]func(), 0, len(unique))
	for _, k := range unique {
		unlock, err := c.lockKey(ctx, k)
		if err != nil {
			for i := len(unlocks) - 1; i >= 0; i-- {
				unlocks[i]()
			}
			return nil, err
		}
		unlocks = append(unlocks, unlock)
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			for i := len(unlocks) - 1; i >= 0; i-- {
				unlocks[i]()
			}
		})
	}, nil
}

func (c *scratchVolumeCoordinator) stateLocked(key string) *scratchVolumeState {
	if c.volumes == nil {
		c.volumes = make(map[string]*scratchVolumeState)
	}
	st, ok := c.volumes[key]
	if !ok {
		st = &scratchVolumeState{}
		c.volumes[key] = st
	}
	return st
}

func (c *scratchVolumeCoordinator) generation(key string) uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.volumes == nil {
		return 0
	}
	if st, ok := c.volumes[key]; ok {
		return st.gen
	}
	return 0
}

func (c *scratchVolumeCoordinator) bumpGen(key string) uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	st := c.stateLocked(key)
	st.gen++
	return st.gen
}

func (c *scratchVolumeCoordinator) setRecursiveTouched(key string, touched bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	st := c.stateLocked(key)
	st.recursiveTouched = touched
}

func (c *scratchVolumeCoordinator) isRecursiveTouched(key string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.volumes == nil {
		return false
	}
	if st, ok := c.volumes[key]; ok {
		return st.recursiveTouched
	}
	return false
}

func scratchRecursiveMarkerPath(stateRoot, fullVolName string) string {
	if stateRoot == "" || !filepath.IsAbs(stateRoot) {
		return ""
	}
	return filepath.Join(stateRoot, ".octogee-scratch-state", fullVolName)
}

func stateRootDirExists(stateRoot string) bool {
	if stateRoot == "" || !filepath.IsAbs(stateRoot) {
		return false
	}
	info, err := os.Stat(stateRoot)
	return err == nil && info.IsDir()
}

func writeScratchRecursiveMarker(stateRoot, fullVolName string) error {
	if !stateRootDirExists(stateRoot) {
		return nil
	}
	marker := scratchRecursiveMarkerPath(stateRoot, fullVolName)
	if err := os.MkdirAll(filepath.Dir(marker), 0o700); err != nil {
		return err
	}
	return os.WriteFile(marker, []byte("recursive\n"), 0o600)
}

func removeScratchRecursiveMarker(stateRoot, fullVolName string) {
	if !stateRootDirExists(stateRoot) {
		return
	}
	_ = os.Remove(scratchRecursiveMarkerPath(stateRoot, fullVolName))
}

func hasScratchRecursiveMarker(stateRoot, fullVolName string) bool {
	if !stateRootDirExists(stateRoot) {
		return false
	}
	_, err := os.Lstat(scratchRecursiveMarkerPath(stateRoot, fullVolName))
	return err == nil
}

func liveMountpointMatches(mountpoint string, hasOwner bool, perm ScratchOwnerPerm) bool {
	info, err := os.Lstat(mountpoint)
	if err != nil {
		// Mountpoint not visible on this host (e.g. unit tests or remote Docker daemon).
		return true
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return true
	}
	uid, gid := 1000, 1000
	mode := os.FileMode(0o755)
	if hasOwner {
		uid, gid = perm.UID, perm.GID
		mode = perm.Mode
		if mode.Perm() == 0 {
			mode |= 0o755
		}
	}
	wantMode := sharedDirRootMode(mode)
	curMode := uint32(st.Mode) & 0o7777
	if runtime.GOOS != "linux" {
		wantMode &^= syscall.S_ISGID
		curMode &^= syscall.S_ISGID
	}
	return int(st.Uid) == uid && int(st.Gid) == gid && curMode == wantMode
}

func scratchRootOwnerNeedsReconcile(uid, gid int, curMode uint32) bool {
	if runtime.GOOS == "linux" && curMode&syscall.S_ISGID != 0 {
		return true
	}
	// Fresh Docker volumes start at 0:0 and legacy undeclared preparation sets
	// root to 1000:1000 without setgid. Any other live root owner indicates a
	// prior declared-owner migration and requires recursive reconciliation.
	return !((uid == 0 && gid == 0) || (uid == 1000 && gid == 1000))
}

func liveMountpointNeedsReconcile(mountpoint string) bool {
	info, err := os.Lstat(mountpoint)
	if err != nil {
		// Mountpoint not visible on this host (e.g. unit tests or remote Docker daemon).
		return false
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	return scratchRootOwnerNeedsReconcile(int(st.Uid), int(st.Gid), uint32(st.Mode)&0o7777)
}

func (c *ScratchPermissionCache) waiterCount(vmID string) int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	lk := c.locks[vmID]
	if lk == nil {
		return 0
	}
	return len(lk.waiters)
}

func (c *ScratchPermissionCache) lockVM(ctx context.Context, vmID string) (func(), error) {
	if c == nil {
		return func() {}, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.mu.Lock()
	if c.locks == nil {
		c.locks = make(map[string]*vmLock)
	}
	lk, ok := c.locks[vmID]
	if !ok {
		lk = &vmLock{}
		c.locks[vmID] = lk
	}
	if !lk.held {
		lk.held = true
		c.mu.Unlock()
		var once sync.Once
		return func() { once.Do(func() { c.unlockVM(vmID) }) }, nil
	}
	waitCh := make(chan struct{})
	lk.waiters = append(lk.waiters, waitCh)
	onWait := c.onLockWait
	c.mu.Unlock()

	if onWait != nil {
		onWait(vmID)
	}
	select {
	case <-waitCh:
		var once sync.Once
		return func() { once.Do(func() { c.unlockVM(vmID) }) }, nil
	case <-ctx.Done():
		c.mu.Lock()
		removed := false
		for i, ch := range lk.waiters {
			if ch == waitCh {
				lk.waiters = append(lk.waiters[:i], lk.waiters[i+1:]...)
				removed = true
				break
			}
		}
		c.mu.Unlock()
		if !removed {
			// Ownership was handed to us concurrently with cancellation; pass it on.
			c.unlockVM(vmID)
		}
		return nil, ctx.Err()
	}
}

func (c *ScratchPermissionCache) HasAll(entries map[string]string) bool {
	if c == nil || len(entries) == 0 {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, v := range entries {
		if c.ready[k] != v {
			return false
		}
	}
	return true
}

func (c *ScratchPermissionCache) Record(entries map[string]string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ready == nil {
		c.ready = make(map[string]string, len(entries))
	}
	for k, v := range entries {
		c.ready[k] = v
	}
}

func (c *ScratchPermissionCache) Delete(entries map[string]string) {
	if c == nil || len(entries) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for k := range entries {
		delete(c.ready, k)
	}
}

func prepareVolume(ctx context.Context, engine DockerEngine, name, vmID, root string, beforeCreate func() error) (string, bool, error) {
	labels := map[string]string{
		"ai.octogee.computer-id": vmID,
		"ai.octogee.storage":     "ephemeral",
	}
	inspected, err := engine.Request(ctx, http.MethodGet, "/volumes/"+name, nil, nil)
	if err != nil {
		return "", false, err
	}
	createdNew := false
	if inspected.Status == http.StatusNotFound {
		createdNew = true
		if beforeCreate != nil {
			if err := beforeCreate(); err != nil {
				return "", createdNew, err
			}
		}
		created, err := engine.Request(ctx, http.MethodPost, "/volumes/create", map[string]any{
			"Name":   name,
			"Driver": "local",
			"Labels": labels,
		}, nil)
		if err != nil {
			return "", createdNew, err
		}
		if err := assertScratchResponse(created.Status, "create Docker scratch volume"); err != nil {
			return "", createdNew, err
		}
		inspected, err = engine.Request(ctx, http.MethodGet, "/volumes/"+name, nil, nil)
		if err != nil {
			return "", createdNew, err
		}
	}
	if err := assertScratchResponse(inspected.Status, "inspect Docker scratch volume"); err != nil {
		return "", createdNew, err
	}
	vol, err := decodeDockerBody[scratchVolume](inspected)
	if err != nil {
		return "", createdNew, err
	}
	expectedMount := fmt.Sprintf("%s/volumes/%s/_data", root, name)
	if vol.Driver != "local" || vol.Mountpoint != expectedMount || len(vol.Options) != 0 {
		return "", createdNew, errors.New("scratch volume has unverified owner or backing storage")
	}
	for k, v := range labels {
		if vol.Labels[k] != v {
			return "", createdNew, errors.New("scratch volume has unverified owner or backing storage")
		}
	}
	return vol.Mountpoint, createdNew, nil
}

type ScratchOwnerPerm struct {
	UID  int
	GID  int
	Mode os.FileMode
}

type PrepareScratchInput struct {
	Engine                  DockerEngine
	Image                   string
	VMID                    string
	StateRoot               string
	Names                   []string
	VolumeOwners            map[string]ScratchOwnerPerm
	MigrationBinaryHostPath string
	BeforeCreate            func() error
	BeforeMigrate           func(ctx context.Context) error
	ReadyCache              *ScratchPermissionCache
	Log                     LogFn
}

// resolveScratchMigrateHostBinary returns the Docker host path to bind-mount as
// the helper's migration binary, or "" when the helper uses its image's own.
// The agent runs in a container, so only a configured path can name a host file.
func resolveScratchMigrateHostBinary(configured string) (string, error) {
	p := strings.TrimSpace(configured)
	if p == "" {
		return "", nil
	}
	if !filepath.IsAbs(p) || strings.Contains(p, ":") {
		return "", fmt.Errorf("invalid scratch migration binary path %q: must be an absolute path without ':'", p)
	}
	return filepath.Clean(p), nil
}

func PrepareScratchVolumes(ctx context.Context, input PrepareScratchInput) error {
	if len(input.Names) == 0 {
		return nil
	}
	hasDeclaredOwner := false
	for _, name := range input.Names {
		if perm, ok := input.VolumeOwners[name]; ok {
			hasDeclaredOwner = true
			if !validScratchID(perm.UID) {
				return fmt.Errorf("invalid uid %d for scratch volume %q: must be in [0, %d]", perm.UID, name, maxScratchID)
			}
			if !validScratchID(perm.GID) {
				return fmt.Errorf("invalid gid %d for scratch volume %q: must be in [0, %d]", perm.GID, name, maxScratchID)
			}
		}
	}
	names := make([]string, len(input.Names))
	for i, name := range input.Names {
		full, err := ScratchVolumeName(input.VMID, name)
		if err != nil {
			return err
		}
		names[i] = full
	}
	if strings.TrimSpace(input.MigrationBinaryHostPath) != "" {
		if _, err := resolveScratchMigrateHostBinary(input.MigrationBinaryHostPath); err != nil {
			return err
		}
	}
	if input.ReadyCache != nil {
		unlock, err := input.ReadyCache.lockVM(ctx, input.VMID)
		if err != nil {
			return err
		}
		defer unlock()
	}
	unlockGlobal, err := globalScratchCoord.lockKeys(ctx, names)
	if err != nil {
		return err
	}
	defer unlockGlobal()

	root, err := scratchRoot(ctx, input.Engine, input.StateRoot)
	if err != nil {
		return err
	}
	mountpoints := make([]string, len(names))
	volNeedsReconcile := make([]bool, len(names))
	verified := make(map[string]string, len(names))
	anyCreated := false
	anyNeedReconcile := false
	liveMismatch := false
	buildCacheVal := func(i int, mp string, gen uint64) string {
		if perm, ok := input.VolumeOwners[input.Names[i]]; ok {
			mode := perm.Mode
			if mode.Perm() == 0 {
				mode |= 0o755
			}
			return fmt.Sprintf("%s#%d:%d:%04o@g%d", mp, perm.UID, perm.GID, scratchPosixMode(mode), gen)
		}
		return fmt.Sprintf("%s@g%d", mp, gen)
	}
	for i, name := range names {
		cacheKey := input.VMID + ":" + name
		expectedMount := fmt.Sprintf("%s/volumes/%s/_data", root, name)
		mountpoint, created, err := prepareVolume(ctx, input.Engine, name, input.VMID, root, input.BeforeCreate)
		if created {
			anyCreated = true
			input.ReadyCache.Delete(map[string]string{cacheKey: ""})
			globalScratchCoord.bumpGen(expectedMount)
			globalScratchCoord.setRecursiveTouched(expectedMount, false)
			removeScratchRecursiveMarker(input.StateRoot, name)
		}
		if err != nil {
			return err
		}
		mountpoints[i] = mountpoint
		perm, hasOwner := input.VolumeOwners[input.Names[i]]
		if !hasOwner && !created {
			if globalScratchCoord.isRecursiveTouched(mountpoint) ||
				hasScratchRecursiveMarker(input.StateRoot, name) ||
				liveMountpointNeedsReconcile(mountpoint) {
				volNeedsReconcile[i] = true
				anyNeedReconcile = true
			}
		}
		if !created && !volNeedsReconcile[i] && !liveMountpointMatches(mountpoint, hasOwner, perm) {
			liveMismatch = true
		}
		verified[cacheKey] = buildCacheVal(i, mountpoint, globalScratchCoord.generation(mountpoint))
	}
	if !anyCreated && !anyNeedReconcile && !liveMismatch && input.ReadyCache.HasAll(verified) {
		return nil
	}

	useMigrateBinary := hasDeclaredOwner || anyNeedReconcile || strings.TrimSpace(input.MigrationBinaryHostPath) != ""
	var migrateHostBin string
	if useMigrateBinary {
		migrateHostBin, err = resolveScratchMigrateHostBinary(input.MigrationBinaryHostPath)
		if err != nil {
			return err
		}
	}

	input.ReadyCache.Delete(verified)
	for i, name := range names {
		globalScratchCoord.bumpGen(mountpoints[i])
		if _, hasOwner := input.VolumeOwners[input.Names[i]]; hasOwner || volNeedsReconcile[i] {
			globalScratchCoord.setRecursiveTouched(mountpoints[i], true)
			if err := writeScratchRecursiveMarker(input.StateRoot, name); err != nil {
				return err
			}
		}
	}
	if input.BeforeMigrate != nil {
		if err := input.BeforeMigrate(ctx); err != nil {
			return err
		}
	}

	sum := sha256.Sum256([]byte(input.VMID))
	helper := "octogee-scratch-permissions-" + hex.EncodeToString(sum[:])[:16]
	if err := RemoveContainer(ctx, input.Engine, helper); err != nil {
		return err
	}
	var entrypoint []string
	var binds []string
	var capAdd []string
	if !useMigrateBinary {
		// Legacy root-only preparation works on any POSIX workload image lacking vm-gateway-agent.
		entrypoint = make([]string, 0, len(names)+4)
		entrypoint = append(
			entrypoint,
			"sh", "-euc",
			`for dir in "$@"; do chown 1000:1000 "$dir" || exit 1; chmod 0755 "$dir" || exit 1; done`,
			"octogee-scratch-permissions",
		)
		binds = make([]string, len(names))
		for i, name := range names {
			target := fmt.Sprintf("/scratch-%d", i)
			entrypoint = append(entrypoint, target)
			binds[i] = fmt.Sprintf("%s:%s", name, target)
		}
		capAdd = []string{"CHOWN", "FOWNER"}
	} else {
		entrypoint = make([]string, 0, len(names)+2)
		migrateBinary := scratchMigrateImageBinary
		if migrateHostBin != "" {
			migrateBinary = scratchMigrateContainerPath
		}
		entrypoint = append(entrypoint, migrateBinary, "--migrate-scratch")
		binds = make([]string, 0, len(names)+1)
		for i, name := range names {
			uid, gid := 1000, 1000
			mode := os.FileMode(0o755)
			perm, hasOwner := input.VolumeOwners[input.Names[i]]
			if hasOwner {
				uid, gid = perm.UID, perm.GID
				mode = perm.Mode
				if mode.Perm() == 0 {
					mode |= 0o755
				}
			}
			target := fmt.Sprintf("/scratch-%d", i)
			spec := fmt.Sprintf("%s:%d:%d:%04o", target, uid, gid, scratchPosixMode(mode))
			if !hasOwner && !volNeedsReconcile[i] {
				spec += ":root"
			}
			entrypoint = append(entrypoint, spec)
			binds = append(binds, fmt.Sprintf("%s:%s", name, target))
		}
		if migrateHostBin != "" {
			binds = append(binds, fmt.Sprintf("%s:%s:ro", migrateHostBin, scratchMigrateContainerPath))
		}
		capAdd = []string{"CHOWN", "FOWNER", "DAC_READ_SEARCH", "FSETID"}
	}
	config := map[string]any{
		"Image":           input.Image,
		"User":            "0:0",
		"NetworkDisabled": true,
		"Entrypoint":      entrypoint,
		"HostConfig": map[string]any{
			"Binds":          binds,
			"ReadonlyRootfs": true,
			"CapDrop":        []string{"ALL"},
			"CapAdd":         capAdd,
			"SecurityOpt":    []string{"no-new-privileges"},
			"RestartPolicy":  map[string]string{"Name": "no"},
		},
	}
	// A helper that stays behind does not make the volumes unusable. The next
	// preparation removes it before it creates another one.
	defer func() {
		if err := RemoveContainer(ctx, input.Engine, helper); err != nil && input.Log != nil {
			input.Log(fmt.Sprintf("[vm-agent] scratch permission helper %s was not removed: %s", helper, err.Error()))
		}
	}()
	if _, err := CreateContainer(ctx, input.Engine, helper, config); err != nil {
		return err
	}
	if err := StartContainer(ctx, input.Engine, helper); err != nil {
		return err
	}
	code, err := WaitContainer(ctx, input.Engine, helper)
	if err != nil {
		return err
	}
	if code != 0 {
		return errors.New("Docker scratch permissions did not converge")
	}
	postVerified := make(map[string]string, len(names))
	for i, name := range names {
		if _, hasOwner := input.VolumeOwners[input.Names[i]]; !hasOwner && volNeedsReconcile[i] {
			globalScratchCoord.setRecursiveTouched(mountpoints[i], false)
			removeScratchRecursiveMarker(input.StateRoot, name)
		}
		postVerified[input.VMID+":"+name] = buildCacheVal(i, mountpoints[i], globalScratchCoord.generation(mountpoints[i]))
	}
	input.ReadyCache.Record(postVerified)
	return nil
}

type scratchMigrationSpec struct {
	target    string
	uid       int
	gid       int
	mode      os.FileMode
	recursive bool
}

func scratchPosixMode(mode os.FileMode) uint32 {
	posix := uint32(mode.Perm())
	if mode&os.ModeSetgid != 0 {
		posix |= syscall.S_ISGID
	}
	if mode&os.ModeSticky != 0 {
		posix |= syscall.S_ISVTX
	}
	return posix
}

func validScratchID(id int) bool {
	return id >= 0 && uint64(int64(id)) <= maxScratchID
}

func parseScratchID(raw string) (int, error) {
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id < 0 || uint64(id) > maxScratchID || id > math.MaxInt {
		return 0, fmt.Errorf("invalid id %q", raw)
	}
	return int(id), nil
}

func parseScratchMigrationSpec(spec string) (scratchMigrationSpec, error) {
	recursive := true
	raw := spec
	if strings.HasSuffix(raw, ":root") {
		recursive = false
		raw = strings.TrimSuffix(raw, ":root")
	}
	iMode := strings.LastIndexByte(raw, ':')
	if iMode <= 0 {
		return scratchMigrationSpec{}, fmt.Errorf("invalid scratch migration spec %q", spec)
	}
	rest := raw[:iMode]
	iGID := strings.LastIndexByte(rest, ':')
	if iGID <= 0 {
		return scratchMigrationSpec{}, fmt.Errorf("invalid scratch migration spec %q", spec)
	}
	rest = rest[:iGID]
	iUID := strings.LastIndexByte(rest, ':')
	if iUID <= 0 {
		return scratchMigrationSpec{}, fmt.Errorf("invalid scratch migration spec %q", spec)
	}
	target := rest[:iUID]
	if err := validateScratchMigrationRootPath(target); err != nil {
		return scratchMigrationSpec{}, err
	}
	uid, err := parseScratchID(rest[iUID+1:])
	if err != nil {
		return scratchMigrationSpec{}, fmt.Errorf("invalid uid in scratch migration spec %q", spec)
	}
	gid, err := parseScratchID(raw[iGID+1 : iMode])
	if err != nil {
		return scratchMigrationSpec{}, fmt.Errorf("invalid gid in scratch migration spec %q", spec)
	}
	parsedMode, err := strconv.ParseUint(raw[iMode+1:], 8, 32)
	if err != nil || parsedMode&0o777 == 0 || parsedMode&^0o3777 != 0 {
		return scratchMigrationSpec{}, fmt.Errorf("invalid mode in scratch migration spec %q", spec)
	}
	mode := os.FileMode(parsedMode & 0o777)
	if parsedMode&0o2000 != 0 {
		mode |= os.ModeSetgid
	}
	if parsedMode&0o1000 != 0 {
		mode |= os.ModeSticky
	}
	return scratchMigrationSpec{
		target:    target,
		uid:       uid,
		gid:       gid,
		mode:      mode,
		recursive: recursive,
	}, nil
}

func RunScratchMigrationCLI(args []string) error {
	if len(args) == 0 {
		return errors.New("at least one scratch migration target is required")
	}
	specs := make([]scratchMigrationSpec, len(args))
	for i, rawSpec := range args {
		spec, err := parseScratchMigrationSpec(rawSpec)
		if err != nil {
			return err
		}
		specs[i] = spec
	}
	for _, spec := range specs {
		err := migrateScratchDirWithHooks(spec.target, spec.uid, spec.gid, spec.mode, scratchMigrateHooks{
			verifySetgid: runtime.GOOS == "linux",
			rootOnly:     !spec.recursive,
		})
		if err != nil {
			return fmt.Errorf("%s: %w", spec.target, err)
		}
	}
	return nil
}

type scratchMigrateHooks struct {
	afterLstat       func(relPath string)
	afterOpen        func(relPath string)
	beforeMutate     func(relPath string)
	afterVerifyEntry func(relPath string)
	afterRecheckDir  func(relDir string)
	fchmod           func(fd int, mode uint32) error
	fchown           func(fd, uid, gid int) error
	ownerOf          func(st *syscall.Stat_t) (uid, gid int)
	verifySetgid     bool
	rootOnly         bool
}

var (
	statCtimeField = findStatTimeField("Ctim", "Ctimespec")
	statMtimeField = findStatTimeField("Mtim", "Mtimespec")
)

func findStatTimeField(names ...string) []int {
	t := reflect.TypeOf(syscall.Stat_t{})
	for _, name := range names {
		if f, ok := t.FieldByName(name); ok {
			return f.Index
		}
	}
	return nil
}

func statTimePair(st *syscall.Stat_t, field []int) (sec, nsec int64, ok bool) {
	if len(field) == 0 {
		return 0, 0, false
	}
	v := reflect.ValueOf(st).Elem().FieldByIndex(field)
	secVal := v.FieldByName("Sec")
	if !secVal.IsValid() || !secVal.CanInt() {
		return 0, 0, false
	}
	sec = secVal.Int()
	if nsecVal := v.FieldByName("Nsec"); nsecVal.IsValid() && nsecVal.CanInt() {
		nsec = nsecVal.Int()
	}
	return sec, nsec, true
}

type dirMutationSnapshot struct {
	dev       uint64
	ino       uint64
	nlink     uint64
	size      int64
	ctimeSec  int64
	ctimeNsec int64
	hasCtime  bool
	mtimeSec  int64
	mtimeNsec int64
	hasMtime  bool
}

func dirSnapshot(st *syscall.Stat_t) dirMutationSnapshot {
	snap := dirMutationSnapshot{
		dev:   uint64(st.Dev),
		ino:   uint64(st.Ino),
		nlink: uint64(st.Nlink),
		size:  st.Size,
	}
	snap.ctimeSec, snap.ctimeNsec, snap.hasCtime = statTimePair(st, statCtimeField)
	snap.mtimeSec, snap.mtimeNsec, snap.hasMtime = statTimePair(st, statMtimeField)
	return snap
}

type migratedEntryIdentity struct {
	valid     bool
	dev       uint64
	ino       uint64
	fileType  uint32
	mode      uint32
	uid       uint32
	gid       uint32
	ctimeSec  int64
	ctimeNsec int64
	hasCtime  bool
}

func statIdentity(st *syscall.Stat_t) migratedEntryIdentity {
	id := migratedEntryIdentity{
		valid:    true,
		dev:      uint64(st.Dev),
		ino:      uint64(st.Ino),
		fileType: uint32(st.Mode) & syscall.S_IFMT,
		mode:     uint32(st.Mode) & 0o7777,
		uid:      st.Uid,
		gid:      st.Gid,
	}
	id.ctimeSec, id.ctimeNsec, id.hasCtime = statTimePair(st, statCtimeField)
	return id
}

func MigrateScratchDir(rootPath string, uid, gid int, rootMode os.FileMode) error {
	return migrateScratchDirWithHooks(rootPath, uid, gid, rootMode, scratchMigrateHooks{
		// Linux requires S_ISGID on directories for group inheritance and silently
		// clears it on fchmod when CAP_FSETID is missing for a non-member GID.
		// macOS inherits parent GID natively and strips S_ISGID under Seatbelt.
		verifySetgid: runtime.GOOS == "linux",
	})
}

func sharedDirRootMode(rootMode os.FileMode) uint32 {
	perm := uint32(rootMode.Perm())
	if rootMode&0o070 == 0o070 || rootMode&os.ModeSetgid != 0 {
		perm |= syscall.S_ISGID
	}
	if rootMode&os.ModeSticky != 0 {
		perm |= syscall.S_ISVTX
	}
	return perm
}

func sharedEntryMode(isDir bool, cur uint32) uint32 {
	if isDir {
		return cur | 0o2070
	}
	mode := cur | 0o040
	if cur&0o200 != 0 {
		mode |= 0o020
	}
	if cur&0o100 != 0 {
		mode |= 0o010
	}
	return mode
}

func desiredEntryMode(rootMode os.FileMode, isDir bool, cur uint32) uint32 {
	if rootMode&0o070 == 0o070 {
		return sharedEntryMode(isDir, cur)
	}
	if rootMode&0o020 == 0 {
		strip := uint32(0o020) | (^uint32(rootMode.Perm()) & 0o007)
		return cur &^ strip
	}
	return cur
}

func entryModeCompliant(rootMode os.FileMode, isDir bool, cur uint32, verifySetgid bool) bool {
	want := desiredEntryMode(rootMode, isDir, cur)
	if isDir && !verifySetgid {
		return (cur &^ syscall.S_ISGID) == (want &^ syscall.S_ISGID)
	}
	return cur == want
}

type inodeKey struct {
	dev uint64
	ino uint64
}

func fchmodEntry(fd int, isDir bool, want uint32, label string, hooks scratchMigrateHooks) error {
	fchmod := hooks.fchmod
	if fchmod == nil {
		fchmod = syscall.Fchmod
	}
	if err := fchmod(fd, want); err != nil {
		return err
	}
	checkSetgid := isDir && want&syscall.S_ISGID != 0 && hooks.verifySetgid
	checkSticky := isDir && want&syscall.S_ISVTX != 0
	if checkSetgid || checkSticky {
		var st syscall.Stat_t
		if err := syscall.Fstat(fd, &st); err != nil {
			return err
		}
		if checkSetgid && uint32(st.Mode)&syscall.S_ISGID == 0 {
			return fmt.Errorf("scratch migration could not preserve setgid bit on %q (want %04o, got %04o)", label, want, uint32(st.Mode)&0o7777)
		}
		if checkSticky && uint32(st.Mode)&syscall.S_ISVTX == 0 {
			return fmt.Errorf("scratch migration could not preserve sticky bit on %q (want %04o, got %04o)", label, want, uint32(st.Mode)&0o7777)
		}
	}
	return nil
}

func entryOwner(st *syscall.Stat_t, hooks scratchMigrateHooks) (int, int) {
	if hooks.ownerOf != nil {
		return hooks.ownerOf(st)
	}
	return int(st.Uid), int(st.Gid)
}

func fchownEntry(fd, uid, gid int, hooks scratchMigrateHooks) error {
	if hooks.fchown != nil {
		return hooks.fchown(fd, uid, gid)
	}
	return syscall.Fchown(fd, uid, gid)
}

var errDirectoryChanged = errors.New("directory changed during traversal")

func isDirChangeErr(err error) bool {
	return errors.Is(err, os.ErrNotExist) ||
		errors.Is(err, syscall.ENOTDIR) ||
		errors.Is(err, syscall.ELOOP) ||
		errors.Is(err, errDirectoryChanged)
}

func validateScratchMigrationRootPath(rootPath string) error {
	if rootPath == "" || !filepath.IsAbs(rootPath) || rootPath == "/" || filepath.Clean(rootPath) != rootPath {
		return fmt.Errorf("scratch migration root must be a canonical non-root absolute path: %q", rootPath)
	}
	return nil
}

func verifyRootPathIdentity(rootPath string, wantDev, wantIno uint64) error {
	linfo, err := os.Lstat(rootPath)
	if err != nil {
		return fmt.Errorf("scratch migration root %q changed during migration: %w", rootPath, err)
	}
	if linfo.Mode()&os.ModeSymlink != 0 || !linfo.IsDir() {
		return fmt.Errorf("scratch migration root %q was replaced during migration", rootPath)
	}
	lst, ok := linfo.Sys().(*syscall.Stat_t)
	if !ok || uint64(lst.Dev) != wantDev || uint64(lst.Ino) != wantIno {
		return fmt.Errorf("scratch migration root %q was replaced during migration", rootPath)
	}
	reopened, err := os.OpenFile(rootPath, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("scratch migration root %q changed during migration: %w", rootPath, err)
	}
	defer reopened.Close()
	var st syscall.Stat_t
	if err := syscall.Fstat(int(reopened.Fd()), &st); err != nil {
		return fmt.Errorf("scratch migration root %q changed during migration: %w", rootPath, err)
	}
	if uint32(st.Mode)&syscall.S_IFMT != syscall.S_IFDIR || uint64(st.Dev) != wantDev || uint64(st.Ino) != wantIno {
		return fmt.Errorf("scratch migration root %q was replaced during migration", rootPath)
	}
	return nil
}

type scratchTreeLink struct {
	relPath   string
	parentDir string
	baseName  string
	parentDev uint64
	parentIno uint64
}

func openNoFollowSubdir(treeRoot *os.Root, relDir string) (*os.Root, *os.File, syscall.Stat_t, bool, error) {
	cur := treeRoot
	owned := false
	if relDir != "" {
		for _, seg := range strings.Split(relDir, "/") {
			info, err := cur.Lstat(seg)
			if err != nil {
				if owned {
					_ = cur.Close()
				}
				return nil, nil, syscall.Stat_t{}, false, err
			}
			if !info.IsDir() {
				if owned {
					_ = cur.Close()
				}
				return nil, nil, syscall.Stat_t{}, false, syscall.ENOTDIR
			}
			st, ok := info.Sys().(*syscall.Stat_t)
			if !ok {
				if owned {
					_ = cur.Close()
				}
				return nil, nil, syscall.Stat_t{}, false, errors.New("missing stat info for directory")
			}
			next, err := cur.OpenRoot(seg)
			if err != nil {
				if owned {
					_ = cur.Close()
				}
				return nil, nil, syscall.Stat_t{}, false, err
			}
			if _, err := dirRootIdentity(next, uint64(st.Dev), uint64(st.Ino)); err != nil {
				_ = next.Close()
				if owned {
					_ = cur.Close()
				}
				return nil, nil, syscall.Stat_t{}, false, err
			}
			if owned {
				_ = cur.Close()
			}
			cur = next
			owned = true
		}
	}
	dirFile, err := cur.OpenFile(".", os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		if owned {
			_ = cur.Close()
		}
		return nil, nil, syscall.Stat_t{}, false, err
	}
	var st syscall.Stat_t
	if err := syscall.Fstat(int(dirFile.Fd()), &st); err != nil {
		_ = dirFile.Close()
		if owned {
			_ = cur.Close()
		}
		return nil, nil, syscall.Stat_t{}, false, err
	}
	return cur, dirFile, st, owned, nil
}

func verifyInTreeHardLinks(
	treeRoot *os.Root,
	fileFd int,
	relPath string,
	st *syscall.Stat_t,
	inTreeLinks map[inodeKey][]scratchTreeLink,
	extraNlinks ...uint64,
) error {
	maxNlink := uint64(st.Nlink)
	for _, n := range extraNlinks {
		if n > maxNlink {
			maxNlink = n
		}
	}
	if maxNlink <= 1 {
		return nil
	}
	key := inodeKey{dev: uint64(st.Dev), ino: uint64(st.Ino)}
	links := inTreeLinks[key]
	if uint64(len(links)) < maxNlink {
		return fmt.Errorf(
			"refusing to migrate hard-linked file %q with links outside scratch root (in-tree links=%d, total nlink=%d)",
			relPath, len(links), maxNlink,
		)
	}

	type parentLinkGroup struct {
		parentDir string
		parentDev uint64
		parentIno uint64
		baseNames []string
		before    dirMutationSnapshot
		verified  bool
	}
	groupIndex := make(map[string]int, len(links))
	groups := make([]parentLinkGroup, 0, len(links))
	seenPaths := make(map[string]struct{}, len(links))
	for _, link := range links {
		if _, dup := seenPaths[link.relPath]; dup {
			continue
		}
		seenPaths[link.relPath] = struct{}{}
		idx, ok := groupIndex[link.parentDir]
		if !ok {
			idx = len(groups)
			groupIndex[link.parentDir] = idx
			groups = append(groups, parentLinkGroup{
				parentDir: link.parentDir,
				parentDev: link.parentDev,
				parentIno: link.parentIno,
			})
		}
		groups[idx].baseNames = append(groups[idx].baseNames, link.baseName)
	}

	// Pass 1: open/verify/close each parent directory one at a time so simultaneous
	// open FDs stay O(1) even when links span hundreds of distinct subdirectories.
	verifiedCount := uint64(0)
	for i := range groups {
		g := &groups[i]
		matched, before, err := func() (uint64, dirMutationSnapshot, error) {
			pRoot, pFile, pSt, owned, err := openNoFollowSubdir(treeRoot, g.parentDir)
			if err != nil {
				if isDirChangeErr(err) {
					return 0, dirMutationSnapshot{}, nil
				}
				return 0, dirMutationSnapshot{}, err
			}
			defer func() {
				_ = pFile.Close()
				if owned {
					_ = pRoot.Close()
				}
			}()
			if uint64(pSt.Dev) != g.parentDev || uint64(pSt.Ino) != g.parentIno {
				return 0, dirMutationSnapshot{}, nil
			}
			snap := dirSnapshot(&pSt)
			var count uint64
			for _, baseName := range g.baseNames {
				info, err := pRoot.Lstat(baseName)
				if err != nil {
					if errors.Is(err, os.ErrNotExist) {
						continue
					}
					return 0, dirMutationSnapshot{}, err
				}
				if !info.Mode().IsRegular() {
					continue
				}
				lst, ok := info.Sys().(*syscall.Stat_t)
				if !ok || uint64(lst.Dev) != key.dev || uint64(lst.Ino) != key.ino {
					continue
				}
				count++
			}
			return count, snap, nil
		}()
		if err != nil {
			return err
		}
		if matched > 0 {
			g.before = before
			g.verified = true
			verifiedCount += matched
		}
	}

	if err := syscall.Fstat(fileFd, st); err != nil {
		return err
	}
	if uint64(st.Nlink) > maxNlink {
		maxNlink = uint64(st.Nlink)
	}
	if verifiedCount < maxNlink {
		return fmt.Errorf(
			"refusing to migrate hard-linked file %q with links outside scratch root (in-tree links=%d, total nlink=%d)",
			relPath, verifiedCount, maxNlink,
		)
	}

	// Pass 2: re-verify each parent directory snapshot one at a time to ensure no
	// link was moved/relinked between Pass 1 and the final Fstat(fileFd).
	for i := range groups {
		g := &groups[i]
		if !g.verified {
			continue
		}
		err := func() error {
			pRoot, pFile, pSt, owned, err := openNoFollowSubdir(treeRoot, g.parentDir)
			if err != nil {
				if isDirChangeErr(err) {
					return fmt.Errorf("refusing to migrate hard-linked file %q: parent directory %q changed during verification", relPath, g.parentDir)
				}
				return err
			}
			defer func() {
				_ = pFile.Close()
				if owned {
					_ = pRoot.Close()
				}
			}()
			if uint64(pSt.Dev) != g.parentDev || uint64(pSt.Ino) != g.parentIno || dirSnapshot(&pSt) != g.before {
				return fmt.Errorf("refusing to migrate hard-linked file %q: parent directory %q changed during verification", relPath, g.parentDir)
			}
			return nil
		}()
		if err != nil {
			return err
		}
	}
	return nil
}

func migrateScratchDirWithHook(rootPath string, uid, gid int, rootMode os.FileMode, afterLstat func(relPath string)) error {
	return migrateScratchDirWithHooks(rootPath, uid, gid, rootMode, scratchMigrateHooks{
		afterLstat:   afterLstat,
		verifySetgid: runtime.GOOS == "linux",
	})
}

func migrateScratchDirWithHooks(rootPath string, uid, gid int, rootMode os.FileMode, hooks scratchMigrateHooks) (retErr error) {
	if err := validateScratchMigrationRootPath(rootPath); err != nil {
		return err
	}
	if !validScratchID(uid) {
		return fmt.Errorf("invalid scratch migration uid %d: must be in [0, %d]", uid, maxScratchID)
	}
	if !validScratchID(gid) {
		return fmt.Errorf("invalid scratch migration gid %d: must be in [0, %d]", gid, maxScratchID)
	}
	if rootMode.Perm() == 0 {
		rootMode |= 0o755
	}
	preInfo, err := os.Lstat(rootPath)
	if err != nil {
		return err
	}
	if preInfo.Mode()&os.ModeSymlink != 0 || !preInfo.IsDir() {
		return fmt.Errorf("scratch migration root is not a real directory: %q", rootPath)
	}
	preSt, ok := preInfo.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("missing stat info for scratch migration root: %q", rootPath)
	}

	rootFile, err := os.OpenFile(rootPath, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer rootFile.Close()

	var rootSt syscall.Stat_t
	if err := syscall.Fstat(int(rootFile.Fd()), &rootSt); err != nil {
		return err
	}
	if uint32(rootSt.Mode)&syscall.S_IFMT != syscall.S_IFDIR {
		return fmt.Errorf("scratch migration root is not a directory: %s", rootPath)
	}
	if uint64(rootSt.Dev) != uint64(preSt.Dev) || uint64(rootSt.Ino) != uint64(preSt.Ino) {
		return fmt.Errorf("scratch migration root %q changed during open", rootPath)
	}
	if err := syscall.Flock(int(rootFile.Fd()), syscall.LOCK_EX); err != nil {
		return fmt.Errorf("lock scratch migration root %q: %w", rootPath, err)
	}
	defer func() {
		_ = syscall.Flock(int(rootFile.Fd()), syscall.LOCK_UN)
	}()

	rootDev := uint64(rootSt.Dev)
	origRootMode := uint32(rootSt.Mode) & 0o7777
	origRootUID, origRootGID := entryOwner(&rootSt, hooks)
	lockedDownRoot := false
	chownedRoot := false
	committedRoot := false
	defer func() {
		if retErr == nil || committedRoot {
			return
		}
		if chownedRoot {
			if err := fchownEntry(int(rootFile.Fd()), origRootUID, origRootGID, hooks); err != nil {
				return
			}
		}
		if lockedDownRoot {
			_ = syscall.Fchmod(int(rootFile.Fd()), origRootMode)
		}
	}()
	if !hooks.rootOnly && origRootMode != 0o0700 {
		if err := syscall.Fchmod(int(rootFile.Fd()), 0o0700); err != nil {
			return err
		}
		lockedDownRoot = true
	}

	if !hooks.rootOnly {
		root, err := os.OpenRoot(rootPath)
		if err != nil {
			return err
		}
		defer root.Close()

		if _, err := dirRootIdentity(root, rootDev, uint64(rootSt.Ino)); err != nil {
			return err
		}

		for pass := 0; pass < maxScratchMigrationPasses; pass++ {
			inTreeLinks, err := countScratchTreeLinks(root, rootDev)
			if err != nil {
				return err
			}
			migrated := make(map[string]migratedEntryIdentity)
			if err := migrateScratchChildren(root, root, "", rootDev, uint64(rootSt.Ino), rootDev, uid, gid, rootMode, inTreeLinks, migrated, hooks); err != nil {
				return err
			}
			if _, err := dirRootIdentity(root, rootDev, uint64(rootSt.Ino)); err != nil {
				return err
			}
			dirty, err := verifyScratchTree(root, rootDev, uid, gid, rootMode, migrated, hooks)
			if err != nil {
				return err
			}
			if !dirty {
				break
			}
			if pass == maxScratchMigrationPasses-1 {
				return fmt.Errorf("scratch directory %q changed concurrently during migration (subtree verification failed after %d passes)", rootPath, maxScratchMigrationPasses)
			}
		}
	}
	if err := verifyRootPathIdentity(rootPath, rootDev, uint64(rootSt.Ino)); err != nil {
		return err
	}
	if err := fchownEntry(int(rootFile.Fd()), uid, gid, hooks); err != nil {
		return err
	}
	chownedRoot = true
	if err := fchmodEntry(int(rootFile.Fd()), true, sharedDirRootMode(rootMode), rootPath, hooks); err != nil {
		return err
	}
	committedRoot = true
	return verifyRootPathIdentity(rootPath, rootDev, uint64(rootSt.Ino))
}

func countScratchTreeLinks(root *os.Root, rootDev uint64) (map[inodeKey][]scratchTreeLink, error) {
	links := make(map[inodeKey][]scratchTreeLink)
	if err := countScratchDirLinks(root, "", rootDev, links); err != nil {
		return nil, err
	}
	return links, nil
}

func countScratchDirLinks(dirRoot *os.Root, relDir string, rootDev uint64, links map[inodeKey][]scratchTreeLink) error {
	dirFile, err := dirRoot.OpenFile(".", os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	var parentSt syscall.Stat_t
	if err := syscall.Fstat(int(dirFile.Fd()), &parentSt); err != nil {
		_ = dirFile.Close()
		return err
	}
	names, err := dirFile.Readdirnames(-1)
	closeErr := dirFile.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	parentDev, parentIno := uint64(parentSt.Dev), uint64(parentSt.Ino)
	for _, name := range names {
		relPath := name
		if relDir != "" {
			relPath = relDir + "/" + name
		}
		info, err := dirRoot.Lstat(name)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return err
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			continue
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok || uint64(st.Dev) != rootDev {
			continue
		}
		if info.Mode().IsRegular() {
			if uint64(st.Nlink) > 1 {
				key := inodeKey{dev: uint64(st.Dev), ino: uint64(st.Ino)}
				links[key] = append(links[key], scratchTreeLink{
					relPath:   relPath,
					parentDir: relDir,
					baseName:  name,
					parentDev: parentDev,
					parentIno: parentIno,
				})
			}
			continue
		}
		childRoot, err := dirRoot.OpenRoot(name)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.ELOOP) {
				continue
			}
			return err
		}
		if _, err := dirRootIdentity(childRoot, uint64(st.Dev), uint64(st.Ino)); err != nil {
			_ = childRoot.Close()
			if isDirChangeErr(err) {
				continue
			}
			return err
		}
		walkErr := countScratchDirLinks(childRoot, relPath, rootDev, links)
		closeErr := childRoot.Close()
		if walkErr != nil {
			return walkErr
		}
		if closeErr != nil {
			return closeErr
		}
	}
	return nil
}

type verifiedDirRecord struct {
	relDir string
	snap   dirMutationSnapshot
	names  []string
}

func verifyScratchTree(
	root *os.Root,
	rootDev uint64,
	uid, gid int,
	rootMode os.FileMode,
	migrated map[string]migratedEntryIdentity,
	hooks scratchMigrateHooks,
) (bool, error) {
	observedLinks := make(map[inodeKey]uint64)
	expectedLinks := make(map[inodeKey]uint64)
	var visitedDirs []verifiedDirRecord
	dirty, err := verifyScratchDir(root, "", rootDev, uid, gid, rootMode, migrated, observedLinks, expectedLinks, &visitedDirs, hooks)
	if err != nil || dirty {
		return dirty, err
	}
	for key, want := range expectedLinks {
		if observedLinks[key] < want {
			return false, fmt.Errorf(
				"refusing to converge scratch tree with external hard link (dev=%d ino=%d in-tree=%d total=%d)",
				key.dev, key.ino, observedLinks[key], want,
			)
		}
	}
	// Whole-tree post-walk recheck: re-open every visited directory one at a time and
	// confirm its (dev, ino, mtime/ctime), sorted entry list, and entries still match,
	// catching nested creations/mutations inside earlier subdirectories while later
	// siblings were being verified.
	return recheckVerifiedDirs(root, rootDev, uid, gid, rootMode, migrated, visitedDirs, hooks)
}

func recheckOneVerifiedDir(
	root *os.Root,
	rec verifiedDirRecord,
	rootDev uint64,
	uid, gid int,
	rootMode os.FileMode,
	migrated map[string]migratedEntryIdentity,
	hooks scratchMigrateHooks,
) (bool, error) {
	pRoot, pFile, pSt, owned, err := openNoFollowSubdir(root, rec.relDir)
	if err != nil {
		if isDirChangeErr(err) {
			return true, nil
		}
		return false, err
	}
	defer func() {
		_ = pFile.Close()
		if owned {
			_ = pRoot.Close()
		}
	}()
	if dirSnapshot(&pSt) != rec.snap {
		return true, nil
	}
	curNames, err := pFile.Readdirnames(-1)
	if err != nil {
		return false, err
	}
	if len(curNames) != len(rec.names) {
		return true, nil
	}
	sort.Strings(curNames)
	for i := range curNames {
		if curNames[i] != rec.names[i] {
			return true, nil
		}
	}
	for _, name := range curNames {
		relPath := name
		if rec.relDir != "" {
			relPath = rec.relDir + "/" + name
		}
		info, err := pRoot.Lstat(name)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return true, nil
			}
			return false, err
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return true, nil
		}
		prev, seen := migrated[relPath]
		if !seen || statIdentity(st) != prev {
			return true, nil
		}
		if (!info.IsDir() && !info.Mode().IsRegular()) || uint64(st.Dev) != rootDev {
			continue
		}
		curUID, curGID := entryOwner(st, hooks)
		if curUID != uid || curGID != gid {
			return true, nil
		}
		if !entryModeCompliant(rootMode, info.IsDir(), uint32(st.Mode)&0o7777, hooks.verifySetgid) {
			return true, nil
		}
	}
	return false, nil
}

func recheckVerifiedDirs(
	root *os.Root,
	rootDev uint64,
	uid, gid int,
	rootMode os.FileMode,
	migrated map[string]migratedEntryIdentity,
	visitedDirs []verifiedDirRecord,
	hooks scratchMigrateHooks,
) (bool, error) {
	for _, rec := range visitedDirs {
		dirty, err := recheckOneVerifiedDir(root, rec, rootDev, uid, gid, rootMode, migrated, hooks)
		if err != nil || dirty {
			return dirty, err
		}
		if hooks.afterRecheckDir != nil {
			hooks.afterRecheckDir(rec.relDir)
		}
	}
	// Second stabilization scan catches in-place metadata mutations (such as chmod/chown,
	// which update a file's ctime/mode without modifying its parent directory's mtime/ctime)
	// in an earlier directory while a later sibling directory was being rechecked.
	for _, rec := range visitedDirs {
		dirty, err := recheckOneVerifiedDir(root, rec, rootDev, uid, gid, rootMode, migrated, hooks)
		if err != nil || dirty {
			return dirty, err
		}
	}
	return false, nil
}

func verifyScratchDir(
	dirRoot *os.Root,
	relDir string,
	rootDev uint64,
	uid, gid int,
	rootMode os.FileMode,
	migrated map[string]migratedEntryIdentity,
	observedLinks map[inodeKey]uint64,
	expectedLinks map[inodeKey]uint64,
	visitedDirs *[]verifiedDirRecord,
	hooks scratchMigrateHooks,
) (bool, error) {
	dirFile, err := dirRoot.OpenFile(".", os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return false, err
	}
	defer dirFile.Close()

	var beforeSt syscall.Stat_t
	if err := syscall.Fstat(int(dirFile.Fd()), &beforeSt); err != nil {
		return false, err
	}
	beforeSnap := dirSnapshot(&beforeSt)

	names, err := dirFile.Readdirnames(-1)
	if err != nil {
		return false, err
	}
	seenNames := make(map[string]struct{}, len(names))
	for _, name := range names {
		seenNames[name] = struct{}{}
		relPath := name
		if relDir != "" {
			relPath = relDir + "/" + name
		}
		info, err := dirRoot.Lstat(name)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return true, nil
			}
			return false, err
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return true, nil
		}
		prev, seen := migrated[relPath]
		if !seen || statIdentity(st) != prev {
			return true, nil
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			if hooks.afterVerifyEntry != nil {
				hooks.afterVerifyEntry(relPath)
			}
			continue
		}
		if uint64(st.Dev) != rootDev {
			if hooks.afterVerifyEntry != nil {
				hooks.afterVerifyEntry(relPath)
			}
			continue
		}
		curUID, curGID := entryOwner(st, hooks)
		if curUID != uid || curGID != gid {
			return true, nil
		}
		cur := uint32(st.Mode) & 0o7777
		if !entryModeCompliant(rootMode, info.IsDir(), cur, hooks.verifySetgid) {
			return true, nil
		}
		if info.Mode().IsRegular() && uint64(st.Nlink) > 1 {
			key := inodeKey{dev: uint64(st.Dev), ino: uint64(st.Ino)}
			observedLinks[key]++
			if uint64(st.Nlink) > expectedLinks[key] {
				expectedLinks[key] = uint64(st.Nlink)
			}
		}
		if info.IsDir() {
			childRoot, err := dirRoot.OpenRoot(name)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.ELOOP) {
					return true, nil
				}
				return false, err
			}
			if _, err := dirRootIdentity(childRoot, uint64(st.Dev), uint64(st.Ino)); err != nil {
				_ = childRoot.Close()
				if isDirChangeErr(err) {
					return true, nil
				}
				return false, err
			}
			dirty, err := verifyScratchDir(childRoot, relPath, rootDev, uid, gid, rootMode, migrated, observedLinks, expectedLinks, visitedDirs, hooks)
			closeErr := childRoot.Close()
			if err != nil || dirty {
				return dirty, err
			}
			if closeErr != nil {
				return false, closeErr
			}
		}
		if hooks.afterVerifyEntry != nil {
			hooks.afterVerifyEntry(relPath)
		}
	}

	var afterSt syscall.Stat_t
	if err := syscall.Fstat(int(dirFile.Fd()), &afterSt); err != nil {
		return false, err
	}
	if dirSnapshot(&afterSt) != beforeSnap {
		return true, nil
	}
	afterNames, err := readRootDirNames(dirRoot)
	if err != nil {
		return false, err
	}
	if len(afterNames) != len(seenNames) {
		return true, nil
	}
	for _, name := range afterNames {
		if _, ok := seenNames[name]; !ok {
			return true, nil
		}
	}
	sort.Strings(afterNames)
	*visitedDirs = append(*visitedDirs, verifiedDirRecord{
		relDir: relDir,
		snap:   beforeSnap,
		names:  afterNames,
	})
	return false, nil
}

func dirRootIdentity(dirRoot *os.Root, wantDev, wantIno uint64) (migratedEntryIdentity, error) {
	f, err := dirRoot.OpenFile(".", os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return migratedEntryIdentity{}, err
	}
	defer f.Close()
	var st syscall.Stat_t
	if err := syscall.Fstat(int(f.Fd()), &st); err != nil {
		return migratedEntryIdentity{}, err
	}
	if uint32(st.Mode)&syscall.S_IFMT != syscall.S_IFDIR || uint64(st.Dev) != wantDev || uint64(st.Ino) != wantIno {
		return migratedEntryIdentity{}, errDirectoryChanged
	}
	return statIdentity(&st), nil
}

func readRootDirNames(dirRoot *os.Root) ([]string, error) {
	dirFile, err := dirRoot.OpenFile(".", os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	names, err := dirFile.Readdirnames(-1)
	closeErr := dirFile.Close()
	if err != nil {
		return nil, err
	}
	if closeErr != nil {
		return nil, closeErr
	}
	return names, nil
}

func verifyParentInTree(treeRoot *os.Root, relDir string, parentDev, parentIno uint64) (bool, error) {
	pRoot, pFile, pSt, owned, err := openNoFollowSubdir(treeRoot, relDir)
	if err != nil {
		if isDirChangeErr(err) {
			return false, nil
		}
		return false, err
	}
	_ = pFile.Close()
	if owned {
		_ = pRoot.Close()
	}
	return uint64(pSt.Dev) == parentDev && uint64(pSt.Ino) == parentIno, nil
}

func verifyEntryInTree(
	treeRoot *os.Root,
	relDir, baseName string,
	parentDev, parentIno uint64,
	fileDev, fileIno uint64,
	isDir bool,
) (parentInTree bool, entryMatches bool, err error) {
	pRoot, pFile, pSt, owned, err := openNoFollowSubdir(treeRoot, relDir)
	if err != nil {
		if isDirChangeErr(err) {
			return false, false, nil
		}
		return false, false, err
	}
	defer func() {
		_ = pFile.Close()
		if owned {
			_ = pRoot.Close()
		}
	}()
	if uint64(pSt.Dev) != parentDev || uint64(pSt.Ino) != parentIno {
		return false, false, nil
	}
	info, err := pRoot.Lstat(baseName)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return true, false, nil
		}
		return true, false, err
	}
	if info.IsDir() != isDir || (!isDir && !info.Mode().IsRegular()) {
		return true, false, nil
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || uint64(st.Dev) != fileDev || uint64(st.Ino) != fileIno {
		return true, false, nil
	}
	return true, true, nil
}

func migrateScratchChildren(
	treeRoot *os.Root,
	dirRoot *os.Root,
	relDir string,
	parentDev, parentIno uint64,
	rootDev uint64,
	uid, gid int,
	rootMode os.FileMode,
	inTreeLinks map[inodeKey][]scratchTreeLink,
	migrated map[string]migratedEntryIdentity,
	hooks scratchMigrateHooks,
) error {
	completed := make(map[string]migratedEntryIdentity)
	for pass := 0; pass <= maxScratchMigrationPasses; pass++ {
		names, err := readRootDirNames(dirRoot)
		if err != nil {
			return err
		}
		var pending []string
		for _, name := range names {
			prev, ok := completed[name]
			if !ok {
				pending = append(pending, name)
				continue
			}
			info, err := dirRoot.Lstat(name)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					delete(completed, name)
					continue
				}
				return err
			}
			curSt, ok := info.Sys().(*syscall.Stat_t)
			if !ok || statIdentity(curSt) != prev {
				delete(completed, name)
				pending = append(pending, name)
			}
		}
		if len(pending) == 0 {
			return nil
		}
		if pass == maxScratchMigrationPasses {
			loc := relDir
			if loc == "" {
				loc = "."
			}
			return fmt.Errorf("scratch directory %q changed concurrently during migration (%d pending entries after %d passes)", loc, len(pending), maxScratchMigrationPasses)
		}
		for _, name := range pending {
			relPath := name
			if relDir != "" {
				relPath = relDir + "/" + name
			}
			id, changed, err := migrateScratchEntry(treeRoot, dirRoot, relDir, parentDev, parentIno, name, relPath, rootDev, uid, gid, rootMode, inTreeLinks, migrated, hooks)
			if err != nil {
				return err
			}
			if !changed && id.valid {
				completed[name] = id
				migrated[relPath] = id
			} else {
				delete(completed, name)
				delete(migrated, relPath)
			}
		}
	}
	return nil
}

func migrateScratchEntry(
	treeRoot *os.Root,
	dirRoot *os.Root,
	relDir string,
	parentDev, parentIno uint64,
	name, relPath string,
	rootDev uint64,
	uid, gid int,
	rootMode os.FileMode,
	inTreeLinks map[inodeKey][]scratchTreeLink,
	migrated map[string]migratedEntryIdentity,
	hooks scratchMigrateHooks,
) (migratedEntryIdentity, bool, error) {
	info, err := dirRoot.Lstat(name)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return migratedEntryIdentity{}, true, nil
		}
		return migratedEntryIdentity{}, false, err
	}
	if !info.IsDir() && !info.Mode().IsRegular() {
		if st, ok := info.Sys().(*syscall.Stat_t); ok {
			return statIdentity(st), false, nil
		}
		return migratedEntryIdentity{}, true, nil
	}
	if hooks.afterLstat != nil {
		hooks.afterLstat(relPath)
	}

	openFlags := os.O_RDONLY | syscall.O_NONBLOCK | syscall.O_NOFOLLOW | syscall.O_CLOEXEC
	if info.IsDir() {
		openFlags |= syscall.O_DIRECTORY
	}
	f, err := dirRoot.OpenFile(name, openFlags, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return migratedEntryIdentity{}, true, nil
		}
		if postInfo, lerr := dirRoot.Lstat(name); lerr == nil {
			if !postInfo.IsDir() && !postInfo.Mode().IsRegular() {
				if postSt, ok := postInfo.Sys().(*syscall.Stat_t); ok {
					return statIdentity(postSt), false, nil
				}
				return migratedEntryIdentity{}, true, nil
			}
			if errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENOTDIR) {
				return migratedEntryIdentity{}, true, nil
			}
		} else if errors.Is(lerr, os.ErrNotExist) {
			return migratedEntryIdentity{}, true, nil
		}
		return migratedEntryIdentity{}, false, err
	}

	var st syscall.Stat_t
	if err := syscall.Fstat(int(f.Fd()), &st); err != nil {
		_ = f.Close()
		return migratedEntryIdentity{}, false, err
	}
	if uint64(st.Dev) != rootDev {
		id := statIdentity(&st)
		_ = f.Close()
		return id, false, nil
	}
	fileType := uint32(st.Mode) & syscall.S_IFMT
	if fileType != syscall.S_IFDIR && fileType != syscall.S_IFREG {
		id := statIdentity(&st)
		_ = f.Close()
		return id, false, nil
	}
	if hooks.afterOpen != nil {
		hooks.afterOpen(relPath)
	}
	postInfo, err := dirRoot.Lstat(name)
	if err != nil {
		_ = f.Close()
		if errors.Is(err, os.ErrNotExist) {
			return migratedEntryIdentity{}, true, nil
		}
		return migratedEntryIdentity{}, false, err
	}
	if !postInfo.IsDir() && !postInfo.Mode().IsRegular() {
		_ = f.Close()
		if postSt, ok := postInfo.Sys().(*syscall.Stat_t); ok {
			return statIdentity(postSt), false, nil
		}
		return migratedEntryIdentity{}, true, nil
	}
	postSt, ok := postInfo.Sys().(*syscall.Stat_t)
	if !ok ||
		postInfo.IsDir() != (fileType == syscall.S_IFDIR) ||
		uint64(postSt.Dev) != uint64(st.Dev) ||
		uint64(postSt.Ino) != uint64(st.Ino) {
		_ = f.Close()
		return migratedEntryIdentity{}, true, nil
	}

	prevNlink := uint64(st.Nlink)
	if err := syscall.Fstat(int(f.Fd()), &st); err != nil {
		_ = f.Close()
		return migratedEntryIdentity{}, false, err
	}
	isDir := fileType == syscall.S_IFDIR
	curUID, curGID := entryOwner(&st, hooks)
	needChown := curUID != uid || curGID != gid
	cur := uint32(st.Mode) & 0o7777
	want := desiredEntryMode(rootMode, isDir, cur)
	needChmod := want != cur
	if !isDir && (needChown || needChmod) {
		if err := verifyInTreeHardLinks(treeRoot, int(f.Fd()), relPath, &st, inTreeLinks, prevNlink, uint64(postSt.Nlink)); err != nil {
			_ = f.Close()
			return migratedEntryIdentity{}, false, err
		}
		curUID, curGID = entryOwner(&st, hooks)
		needChown = curUID != uid || curGID != gid
		cur = uint32(st.Mode) & 0o7777
		want = desiredEntryMode(rootMode, isDir, cur)
		needChmod = want != cur
	}

	if needChown || needChmod {
		if hooks.beforeMutate != nil {
			hooks.beforeMutate(relPath)
		}
		parentInTree, entryMatches, err := verifyEntryInTree(treeRoot, relDir, name, parentDev, parentIno, uint64(st.Dev), uint64(st.Ino), isDir)
		if err != nil {
			_ = f.Close()
			return migratedEntryIdentity{}, false, err
		}
		if !parentInTree {
			_ = f.Close()
			return migratedEntryIdentity{}, false, fmt.Errorf("scratch parent directory %q moved outside migration root before mutating %q", relDir, relPath)
		}
		if !entryMatches {
			_ = f.Close()
			return migratedEntryIdentity{}, true, nil
		}
	}

	mutated := false
	if needChown {
		if err := fchownEntry(int(f.Fd()), uid, gid, hooks); err != nil {
			_ = f.Close()
			return migratedEntryIdentity{}, false, err
		}
		mutated = true
		if err := syscall.Fstat(int(f.Fd()), &st); err != nil {
			_ = f.Close()
			return migratedEntryIdentity{}, false, err
		}
		if !isDir {
			if err := verifyInTreeHardLinks(treeRoot, int(f.Fd()), relPath, &st, inTreeLinks); err != nil {
				_ = f.Close()
				return migratedEntryIdentity{}, false, err
			}
		}
		cur = uint32(st.Mode) & 0o7777
		want = desiredEntryMode(rootMode, isDir, cur)
		needChmod = want != cur
	}
	if needChmod {
		if err := fchmodEntry(int(f.Fd()), isDir, want, relPath, hooks); err != nil {
			_ = f.Close()
			return migratedEntryIdentity{}, false, err
		}
		mutated = true
		if err := syscall.Fstat(int(f.Fd()), &st); err != nil {
			_ = f.Close()
			return migratedEntryIdentity{}, false, err
		}
	}
	if mutated {
		parentInTree, err := verifyParentInTree(treeRoot, relDir, parentDev, parentIno)
		if err != nil {
			_ = f.Close()
			return migratedEntryIdentity{}, false, err
		}
		if !parentInTree {
			_ = f.Close()
			return migratedEntryIdentity{}, false, fmt.Errorf("scratch parent directory %q moved outside migration root during mutation of %q", relDir, relPath)
		}
	}

	if !isDir {
		id := statIdentity(&st)
		return id, false, f.Close()
	}

	childRoot, err := dirRoot.OpenRoot(name)
	closeErr := f.Close()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return migratedEntryIdentity{}, true, nil
		}
		if linfo, lerr := dirRoot.Lstat(name); lerr == nil && !linfo.IsDir() {
			if linfo.Mode().IsRegular() {
				return migratedEntryIdentity{}, true, nil
			}
			if lst, ok := linfo.Sys().(*syscall.Stat_t); ok {
				return statIdentity(lst), false, nil
			}
			return migratedEntryIdentity{}, true, nil
		} else if errors.Is(lerr, os.ErrNotExist) {
			return migratedEntryIdentity{}, true, nil
		}
		return migratedEntryIdentity{}, false, err
	}
	defer childRoot.Close()
	if closeErr != nil {
		return migratedEntryIdentity{}, false, closeErr
	}
	if _, err := dirRootIdentity(childRoot, uint64(st.Dev), uint64(st.Ino)); err != nil {
		return migratedEntryIdentity{}, true, nil
	}
	if err := migrateScratchChildren(treeRoot, childRoot, relPath, uint64(st.Dev), uint64(st.Ino), rootDev, uid, gid, rootMode, inTreeLinks, migrated, hooks); err != nil {
		return migratedEntryIdentity{}, false, err
	}
	dirID, err := dirRootIdentity(childRoot, uint64(st.Dev), uint64(st.Ino))
	if err != nil {
		return migratedEntryIdentity{}, true, nil
	}
	return dirID, false, nil
}

type containerMount struct {
	Type   string `json:"Type"`
	Name   string `json:"Name"`
	Source string `json:"Source"`
}

func verifiedScratch(volume scratchVolume, root string) string {
	owner := volume.Labels["ai.octogee.computer-id"]
	match := scratchVolumeRe.FindStringSubmatch(volume.Name)
	if owner == "" || match == nil {
		return ""
	}
	expectedName, err := ScratchVolumeName(owner, match[1])
	if err != nil || volume.Name != expectedName {
		return ""
	}
	expectedMount := fmt.Sprintf("%s/volumes/%s/_data", root, volume.Name)
	if volume.Labels["ai.octogee.storage"] != "ephemeral" ||
		volume.Driver != "local" ||
		volume.Mountpoint != expectedMount ||
		len(volume.Options) != 0 {
		return ""
	}
	return owner
}

func relatedPath(left, right string) bool {
	if left == right {
		return true
	}
	rightPrefix := right + "/"
	if right == "/" {
		rightPrefix = "/"
	}
	leftPrefix := left + "/"
	if left == "/" {
		leftPrefix = "/"
	}
	return strings.HasPrefix(left, rightPrefix) || strings.HasPrefix(right, leftPrefix)
}

func scratchConsumers(ctx context.Context, engine DockerEngine) ([]containerMount, error) {
	resp, err := engine.Request(ctx, http.MethodGet, "/containers/json?all=true", nil, nil)
	if err != nil {
		return nil, err
	}
	if err := assertScratchResponse(resp.Status, "list Docker scratch consumers"); err != nil {
		return nil, err
	}
	containers, err := decodeDockerBody[[]struct {
		Mounts []containerMount `json:"Mounts"`
	}](resp)
	if err != nil || containers == nil {
		return nil, errors.New("cannot verify complete container mounts for scratch inspection")
	}
	var mounts []containerMount
	for _, c := range containers {
		if c.Mounts == nil {
			return nil, errors.New("cannot verify complete container mounts for scratch inspection")
		}
		for _, m := range c.Mounts {
			switch m.Type {
			case "bind", "volume", "tmpfs":
			default:
				return nil, errors.New("cannot verify complete container mounts for scratch inspection")
			}
			if m.Type == "volume" && m.Name == "" {
				return nil, errors.New("cannot verify complete container mounts for scratch inspection")
			}
			if m.Type != "tmpfs" && (!strings.HasPrefix(m.Source, "/") || path.Clean(m.Source) != m.Source) {
				return nil, errors.New("cannot verify complete container mounts for scratch inspection")
			}
			mounts = append(mounts, m)
		}
	}
	return mounts, nil
}

type InspectScratchInput struct {
	Engine    DockerEngine
	VMID      string
	StateRoot string
	Log       LogFn
}

func InspectInactiveScratchVolumes(ctx context.Context, input InspectScratchInput) ([]string, error) {
	root, err := scratchRoot(ctx, input.Engine, input.StateRoot)
	if err != nil {
		return nil, err
	}
	filtersRaw, _ := json.Marshal(map[string][]string{"label": {"ai.octogee.storage=ephemeral"}})
	resp, err := input.Engine.Request(ctx, http.MethodGet, "/volumes?filters="+encodeURIComponent(string(filtersRaw)), nil, nil)
	if err != nil {
		return nil, err
	}
	if err := assertScratchResponse(resp.Status, "list disposable Docker scratch"); err != nil {
		return nil, err
	}
	inventory, err := decodeDockerBody[struct {
		Volumes []scratchVolume `json:"Volumes"`
	}](resp)
	if err != nil {
		return nil, errors.New("invalid Docker scratch inventory")
	}
	type obsoleteEntry struct {
		volume scratchVolume
		owner  string
	}
	var obsolete []obsoleteEntry
	for _, vol := range inventory.Volumes {
		owner := verifiedScratch(vol, root)
		if owner == "" {
			name := vol.Name
			if name == "" {
				name = "unknown"
			}
			input.Log(fmt.Sprintf("[vm-agent] retaining unverified scratch %s", name))
			continue
		}
		if owner != input.VMID {
			obsolete = append(obsolete, obsoleteEntry{volume: vol, owner: owner})
		}
	}
	if len(obsolete) == 0 {
		return []string{}, nil
	}
	mounts, err := scratchConsumers(ctx, input.Engine)
	if err != nil {
		return nil, err
	}
	retained := []string{}
	for _, entry := range obsolete {
		inUse := false
		for _, m := range mounts {
			if m.Name == entry.volume.Name || (m.Source != "" && relatedPath(m.Source, entry.volume.Mountpoint)) {
				inUse = true
				break
			}
		}
		if inUse {
			continue
		}
		inspected, err := input.Engine.Request(ctx, http.MethodGet, "/volumes/"+encodeURIComponent(entry.volume.Name), nil, nil)
		if err != nil {
			return nil, err
		}
		if inspected.Status == http.StatusNotFound {
			continue
		}
		if err := assertScratchResponse(inspected.Status, "recheck disposable Docker scratch"); err != nil {
			return nil, err
		}
		rechecked, err := decodeDockerBody[scratchVolume](inspected)
		if err != nil {
			return nil, err
		}
		if rechecked.Name != entry.volume.Name || verifiedScratch(rechecked, root) != entry.owner {
			input.Log(fmt.Sprintf("[vm-agent] retaining unverified scratch %s", entry.volume.Name))
			continue
		}
		input.Log(fmt.Sprintf("[vm-agent] retaining inactive scratch %s: exclusive writer custody unavailable", entry.volume.Name))
		retained = append(retained, entry.volume.Name)
	}
	return retained, nil
}
