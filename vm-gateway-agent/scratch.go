package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path"
	"regexp"
	"strings"
	"sync"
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

type ScratchPermissionCache struct {
	mu    sync.Mutex
	ready map[string]string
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
		if beforeCreate != nil {
			if err := beforeCreate(); err != nil {
				return "", false, err
			}
		}
		created, err := engine.Request(ctx, http.MethodPost, "/volumes/create", map[string]any{
			"Name":   name,
			"Driver": "local",
			"Labels": labels,
		}, nil)
		if err != nil {
			return "", false, err
		}
		if err := assertScratchResponse(created.Status, "create Docker scratch volume"); err != nil {
			return "", false, err
		}
		createdNew = true
		inspected, err = engine.Request(ctx, http.MethodGet, "/volumes/"+name, nil, nil)
		if err != nil {
			return "", false, err
		}
	}
	if err := assertScratchResponse(inspected.Status, "inspect Docker scratch volume"); err != nil {
		return "", false, err
	}
	vol, err := decodeDockerBody[scratchVolume](inspected)
	if err != nil {
		return "", false, err
	}
	expectedMount := fmt.Sprintf("%s/volumes/%s/_data", root, name)
	if vol.Driver != "local" || vol.Mountpoint != expectedMount || len(vol.Options) != 0 {
		return "", false, errors.New("scratch volume has unverified owner or backing storage")
	}
	for k, v := range labels {
		if vol.Labels[k] != v {
			return "", false, errors.New("scratch volume has unverified owner or backing storage")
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
	Engine       DockerEngine
	Image        string
	VMID         string
	StateRoot    string
	Names        []string
	VolumeOwners map[string]ScratchOwnerPerm
	BeforeCreate func() error
	ReadyCache   *ScratchPermissionCache
}

func PrepareScratchVolumes(ctx context.Context, input PrepareScratchInput) error {
	if len(input.Names) == 0 {
		return nil
	}
	root, err := scratchRoot(ctx, input.Engine, input.StateRoot)
	if err != nil {
		return err
	}
	names := make([]string, len(input.Names))
	for i, name := range input.Names {
		full, err := ScratchVolumeName(input.VMID, name)
		if err != nil {
			return err
		}
		names[i] = full
	}
	verified := make(map[string]string, len(names))
	anyCreated := false
	for i, name := range names {
		mountpoint, created, err := prepareVolume(ctx, input.Engine, name, input.VMID, root, input.BeforeCreate)
		if err != nil {
			return err
		}
		cacheVal := mountpoint
		if perm, ok := input.VolumeOwners[input.Names[i]]; ok {
			mode := perm.Mode
			if mode == 0 {
				mode = 0o755
			}
			cacheVal = fmt.Sprintf("%s#%d:%d:%04o", mountpoint, perm.UID, perm.GID, mode)
		}
		verified[input.VMID+":"+name] = cacheVal
		if created {
			anyCreated = true
		}
	}
	if !anyCreated && input.ReadyCache.HasAll(verified) {
		return nil
	}

	sum := sha256.Sum256([]byte(input.VMID))
	helper := "octogee-scratch-permissions-" + hex.EncodeToString(sum[:])[:16]
	if err := RemoveContainer(ctx, input.Engine, helper); err != nil {
		return err
	}
	chownCmds := make([]string, len(names))
	binds := make([]string, len(names))
	for i, name := range names {
		uid, gid := 1000, 1000
		mode := os.FileMode(0o755)
		if perm, ok := input.VolumeOwners[input.Names[i]]; ok {
			uid, gid = perm.UID, perm.GID
			if perm.Mode != 0 {
				mode = perm.Mode
			}
		}
		cmd := fmt.Sprintf("find /scratch-%d -xdev ! -type l -exec chown -h %d:%d {} + && chmod %04o /scratch-%d", i, uid, gid, mode, i)
		if mode&0o070 == 0o070 {
			cmd += fmt.Sprintf(" && find /scratch-%d -xdev -type d -exec chmod g+rwX {} + && find /scratch-%d -xdev -type f -exec chmod g+r {} +", i, i)
		}
		chownCmds[i] = cmd
		binds[i] = fmt.Sprintf("%s:/scratch-%d", name, i)
	}
	config := map[string]any{
		"Image":           input.Image,
		"User":            "0:0",
		"NetworkDisabled": true,
		"Entrypoint":      []string{"sh", "-ec", strings.Join(chownCmds, "; ")},
		"HostConfig": map[string]any{
			"Binds":          binds,
			"ReadonlyRootfs": true,
			"CapDrop":        []string{"ALL"},
			"CapAdd":         []string{"CHOWN", "FOWNER", "DAC_READ_SEARCH"},
			"SecurityOpt":    []string{"no-new-privileges"},
			"RestartPolicy":  map[string]string{"Name": "no"},
		},
	}
	var opErr error
	defer func() {
		if rmErr := RemoveContainer(ctx, input.Engine, helper); rmErr != nil && opErr == nil {
			opErr = rmErr
		}
	}()
	if _, err := CreateContainer(ctx, input.Engine, helper, config); err != nil {
		opErr = err
		return opErr
	}
	if err := StartContainer(ctx, input.Engine, helper); err != nil {
		opErr = err
		return opErr
	}
	code, err := WaitContainer(ctx, input.Engine, helper)
	if err != nil {
		opErr = err
		return opErr
	}
	if code != 0 {
		opErr = errors.New("Docker scratch permissions did not converge")
		return opErr
	}
	input.ReadyCache.Record(verified)
	return opErr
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
