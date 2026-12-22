package heldnativeoffline

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const metadataURL = "http://169.254.169.254/computeMetadata/v1/instance/id"

var (
	deviceNameRe    = regexp.MustCompile(`^/dev/disk/by-id/google-[a-z0-9-]+$`)
	deviceIDRe      = regexp.MustCompile(`^\d+:\d+$`)
	gcpInstanceIDRe = regexp.MustCompile(`^[1-9]\d*$`)
)

type MountIdentity struct {
	Target   string `json:"target"`
	Source   string `json:"source"`
	Options  string `json:"options"`
	MajMin   string `json:"maj:min"`
	Children []any  `json:"children"`
}

func ReadEligibleOfflineMount(raw []byte, expectedTarget string) (MountIdentity, error) {
	var parsed struct {
		Filesystems []MountIdentity `json:"filesystems"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil || len(parsed.Filesystems) != 1 {
		return MountIdentity{}, errors.New("Held Native clone mount is ambiguous")
	}
	mount := parsed.Filesystems[0]
	if mount.Target != expectedTarget ||
		!strings.HasPrefix(mount.Source, "/dev/") ||
		mount.Options == "" ||
		!deviceIDRe.MatchString(mount.MajMin) ||
		len(mount.Children) > 0 {
		return MountIdentity{}, errors.New("Held Native clone mount is not the exact enrolled volume")
	}
	flags := make(map[string]bool)
	for _, f := range strings.Split(mount.Options, ",") {
		flags[f] = true
	}
	if !flags["ro"] || !flags["nosuid"] || !flags["nodev"] || !flags["noexec"] || (!flags["norecovery"] && !flags["noload"]) {
		return MountIdentity{}, errors.New("Held Native clone is not mounted read-only without journal replay")
	}
	return mount, nil
}

func AssertOfflineListenSockets(contents string) error {
	lines := strings.Split(strings.TrimSpace(contents), "\n")
	if len(lines) <= 1 {
		return nil
	}
	for _, line := range lines[1:] {
		fields := strings.Fields(strings.TrimSpace(line))
		if len(fields) < 4 {
			continue
		}
		state := fields[3]
		if state != "0A" {
			continue
		}
		local := fields[1]
		parts := strings.SplitN(local, ":", 2)
		addr := parts[0]
		port := ""
		if len(parts) == 2 {
			port = parts[1]
		}
		loopbackDNS := port == "0035" && ((len(addr) == 8 && strings.HasSuffix(addr, "7F")) || addr == "00000000000000000000000001000000")
		if port != "0016" && !loopbackDNS {
			return errors.New("Held Native maintenance has an unexpected TCP listener")
		}
	}
	return nil
}

var heldNativeMetadataClient = &http.Client{
	Timeout: 3 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return errors.New("redirect disallowed")
	},
}

func readInstanceID(ctx context.Context) (string, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, metadataURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("metadata-flavor", "Google")
	resp, err := heldNativeMetadataClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || resp.Header.Get("metadata-flavor") != "Google" {
		return "", errors.New("Held Native maintenance could not identify its GCE instance")
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(string(body))
	if !gcpInstanceIDRe.MatchString(id) {
		return "", errors.New("Held Native maintenance instance identity is malformed")
	}
	return id, nil
}

type LinuxWitness interface {
	AssertReadOnlyOriginal(ctx context.Context) error
	AssertIsolatedRuntime(ctx context.Context) error
}

type osLinuxWitness struct {
	cloneRoot   string
	cloneDevice string
	instanceID  string
	bootID      string
}

func CreateOfflineLinuxWitness(cloneRoot, cloneDevice, instanceID, bootID string) (LinuxWitness, error) {
	if !deviceNameRe.MatchString(cloneDevice) {
		return nil, errors.New("Invalid enrolled Held Native clone device")
	}
	return &osLinuxWitness{
		cloneRoot:   cloneRoot,
		cloneDevice: cloneDevice,
		instanceID:  instanceID,
		bootID:      bootID,
	}, nil
}

func (w *osLinuxWitness) AssertReadOnlyOriginal(ctx context.Context) error {
	runCtx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
	defer cancel()
	cmd := exec.CommandContext(runCtx, "/usr/bin/findmnt", "--json", "--submounts", "--mountpoint", w.cloneRoot, "--output", "TARGET,SOURCE,OPTIONS,MAJ:MIN")
	out, err := cmd.Output()
	if err != nil {
		return err
	}
	mount, err := ReadEligibleOfflineMount(out, w.cloneRoot)
	if err != nil {
		return err
	}
	source, err := filepath.EvalSymlinks(mount.Source)
	if err != nil {
		return err
	}
	configured, err := filepath.EvalSymlinks(w.cloneDevice)
	if err != nil {
		return err
	}
	roRaw, err := os.ReadFile("/sys/dev/block/" + mount.MajMin + "/ro")
	if err != nil {
		return err
	}
	info, err := os.Stat(source)
	if err != nil {
		return err
	}
	isBlock := info.Mode()&os.ModeDevice != 0 && info.Mode()&os.ModeCharDevice == 0
	if source != configured || !isBlock || strings.TrimSpace(string(roRaw)) != "1" {
		return errors.New("Held Native clone block device no longer matches the read-only enrollment")
	}
	return nil
}

func (w *osLinuxWitness) AssertIsolatedRuntime(ctx context.Context) error {
	bootRaw, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return err
	}
	instanceID, err := readInstanceID(ctx)
	if err != nil {
		return err
	}
	tcpRaw, err := os.ReadFile("/proc/net/tcp")
	if err != nil {
		return err
	}
	tcp6Raw, err := os.ReadFile("/proc/net/tcp6")
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(bootRaw)) != w.bootID || instanceID != w.instanceID {
		return errors.New("Held Native maintenance VM or kernel boot differs from enrollment")
	}
	if err := AssertOfflineListenSockets(string(tcpRaw)); err != nil {
		return err
	}
	return AssertOfflineListenSockets(string(tcp6Raw))
}
