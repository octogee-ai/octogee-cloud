// Apply host limits before the pinned OpenShell driver creates Docker containers.
// The sole client is the trusted driver. This socket is as privileged as Docker.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	slice                        = "octosandboxes.slice"
	docker                       = "/run/docker.sock"
	maxCreate                    = 4 << 20
	maxShmSize             int64 = 64 << 20
	defaultMaxContainers         = 16
	defaultMaxWSContainers       = 4
	defaultSliceCPUMax           = "200000 100000"
	defaultSliceMemoryMax        = "4294967296"
	defaultSliceSwapMax          = "0"
	defaultSlicePidsMax          = "4096"
)

type object map[string]json.RawMessage

type quotaConfig struct {
	layerMiB               int
	supervisorPinFile      string
	maxContainers          int
	maxWorkspaceContainers int
	maxWorkerSandboxes     int
	maxWorkspaceSandboxes  int
	stateDir               string
	free                   func(string) (storage, error)
}

func defaultQuotaConfig() quotaConfig {
	return quotaConfig{
		maxContainers:          defaultMaxContainers,
		maxWorkspaceContainers: defaultMaxWSContainers,
		maxWorkerSandboxes:     defaultMaxWorkerSandboxes,
		maxWorkspaceSandboxes:  defaultMaxWorkspaceSandboxes,
		stateDir:               "/var/lib/octo-openshell-quota",
		free:                   freeStorage,
	}
}

func envIntOrDefault(key string, fallback int) (int, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback, nil
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v < 1 {
		return 0, fmt.Errorf("invalid %s: must be a positive integer", key)
	}
	return v, nil
}

func loadQuotaConfig() (quotaConfig, error) {
	maxTotal, err := envIntOrDefault("OCTO_OPENSHELL_MAX_CONTAINERS", defaultMaxContainers)
	if err != nil {
		return quotaConfig{}, err
	}
	maxWS, err := envIntOrDefault("OCTO_OPENSHELL_MAX_WORKSPACE_CONTAINERS", defaultMaxWSContainers)
	if err != nil {
		return quotaConfig{}, err
	}
	maxRetainedTotal := defaultMaxWorkerSandboxes
	if strings.TrimSpace(os.Getenv("OCTO_OPENSHELL_MAX_CONTAINERS")) != "" {
		maxRetainedTotal = maxTotal
	}
	maxRetainedWS := defaultMaxWorkspaceSandboxes
	if strings.TrimSpace(os.Getenv("OCTO_OPENSHELL_MAX_WORKSPACE_CONTAINERS")) != "" {
		maxRetainedWS = maxWS
	}
	cfg := defaultQuotaConfig()
	// Leave the existing storage policy in place until a fresh host has
	// qualified the driver's size enforcement. An invalid setting fails closed.
	if raw, set := os.LookupEnv("OCTO_OPENSHELL_LAYER_MIB"); set {
		n, err := strconv.ParseUint(raw, 10, 32)
		if err != nil || n == 0 || n > 1<<20 {
			return quotaConfig{}, errors.New("invalid OCTO_OPENSHELL_LAYER_MIB")
		}
		cfg.layerMiB = int(n)
	}
	// RuntimeDirectory exists only after the gateway starts. Read the pin at admission.
	cfg.supervisorPinFile = "/run/octogee-openshell/supervisor-id"
	cfg.maxContainers = maxTotal
	cfg.maxWorkspaceContainers = maxWS
	cfg.maxWorkerSandboxes = maxRetainedTotal
	cfg.maxWorkspaceSandboxes = maxRetainedWS
	return cfg, nil
}

func envOrDefault(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func sliceExpectationsFromEnv() map[string]string {
	return map[string]string{
		"cpu.max":         envOrDefault("OCTO_OPENSHELL_SLICE_CPU_MAX", defaultSliceCPUMax),
		"memory.max":      envOrDefault("OCTO_OPENSHELL_SLICE_MEMORY_MAX", defaultSliceMemoryMax),
		"memory.swap.max": envOrDefault("OCTO_OPENSHELL_SLICE_SWAP_MAX", defaultSliceSwapMax),
		"pids.max":        envOrDefault("OCTO_OPENSHELL_SLICE_PIDS_MAX", defaultSlicePidsMax),
	}
}

var (
	version            = regexp.MustCompile("^/v[0-9]+[.][0-9]+/")
	driverNameRe       = regexp.MustCompile(`^/?openshell-(octogee|ocw-[a-f0-9]{15})--`)
	workspaceStrictRe  = regexp.MustCompile(`^ocw-[a-f0-9]{15}$`)
	workspaceTokenRe   = regexp.MustCompile(`(?:^|[^a-z0-9])(ocw-[a-f0-9]{15})(?:[^a-z0-9]|$)`)
	containerRefRe     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	canonicalHostField = []string{
		"NanoCpus",
		"Memory",
		"MemorySwap",
		"PidsLimit",
		"CgroupParent",
		"CpuQuota",
		"CpuPeriod",
		"Privileged",
		"NetworkMode", "CapDrop", "ReadonlyRootfs",
		"PidMode",
		"IpcMode",
		"UtsMode",
		"UsernsMode",
		"Binds",
		"Mounts",
		"VolumesFrom",
		"Devices",
		"DeviceRequests",
		"CapAdd",
		"SecurityOpt",
		"ShmSize",
		"StorageOpt",
	}
	canonicalMountField = []string{"Type", "Source", "ReadOnly", "VolumeOptions", "BindOptions", "TmpfsOptions"}
	forbiddenCapAdd     = map[string]bool{
		"ALL":           true,
		"SYS_MODULE":    true,
		"SYS_RAWIO":     true,
		"SYS_BOOT":      true,
		"SYS_TIME":      true,
		"BPF":           true,
		"PERFMON":       true,
		"MAC_ADMIN":     true,
		"MAC_OVERRIDE":  true,
		"SYSLOG":        true,
		"WAKE_ALARM":    true,
		"BLOCK_SUSPEND": true,
	}
	forbiddenBindPaths = []string{
		"/run/docker.sock",
		"/var/run/docker.sock",
		"/run/octo-openshell-quota",
		"/var/lib/octo-openshell-quota",
		"/var/lib/octogee/openshell/tls",
		"/var/lib/octogee/openshell/client",
		"/root",
		"/home",
		"/srv/octogee",
		"/etc/octogee-registry-credentials",
		"/etc/shadow",
		"/etc/gshadow",
		"/etc/sudoers",
		"/etc/sudoers.d",
		"/etc/ssh",
		"/proc",
		"/sys",
	}
	allowedDevBinds = map[string]bool{
		"/dev/null":    true,
		"/dev/urandom": true,
		"/dev/random":  true,
		"/dev/net/tun": true,
	}
	allowedReadOnlyEtcBinds = []string{
		"/etc/resolv.conf",
		"/etc/hosts",
		"/etc/localtime",
		"/etc/ssl/certs",
		"/etc/ca-certificates",
	}
)

// decodeStrictObject parses a JSON object while rejecting duplicate keys
// (exact or case-insensitive collision on checked canonical field names).
func decodeStrictObject(data []byte, canonicalFields []string) (object, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return nil, errors.New("expected JSON object")
	}
	out := object{}
	seenExact := map[string]bool{}
	seenCanonical := map[string]string{}
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil, errors.New("expected JSON object key")
		}
		if seenExact[key] {
			return nil, fmt.Errorf("duplicate JSON field %q", key)
		}
		seenExact[key] = true
		for _, field := range canonicalFields {
			if strings.EqualFold(key, field) {
				if key != field {
					return nil, fmt.Errorf("ambiguous %s", field)
				}
				if prev, exists := seenCanonical[strings.ToLower(field)]; exists && prev != key {
					return nil, fmt.Errorf("ambiguous %s", field)
				}
				seenCanonical[strings.ToLower(field)] = key
			}
		}
		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return nil, err
		}
		out[key] = val
	}
	endTok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if endDelim, ok := endTok.(json.Delim); !ok || endDelim != '}' {
		return nil, errors.New("expected closing brace")
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("trailing data after JSON object")
	}
	return out, nil
}

func isNullOrAbsent(h object, key string) (json.RawMessage, bool) {
	raw, ok := h[key]
	if !ok {
		return nil, true
	}
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, true
	}
	return raw, false
}

func limit(h object, key string, ceiling int64) error {
	var v int64
	if raw, empty := isNullOrAbsent(h, key); !empty {
		if json.Unmarshal(raw, &v) != nil || v < 0 || v > ceiling {
			return fmt.Errorf("invalid or excessive %s", key)
		}
	}
	if v == 0 {
		v = ceiling
	}
	h[key] = json.RawMessage(strconv.FormatInt(v, 10))
	return nil
}

func pathsOverlap(a, b string) bool {
	if a == b || a == "/" || b == "/" {
		return true
	}
	return strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

func checkBindSource(src string, readOnly bool) error {
	if src == "" {
		return errors.New("empty bind mount source")
	}
	if !strings.HasPrefix(src, "/") {
		// Named Docker volume (must not attempt relative traversal).
		if strings.HasPrefix(src, ".") || strings.Contains(src, "..") || strings.Contains(src, "/") {
			return fmt.Errorf("invalid volume source %q", src)
		}
		return nil
	}
	cleaned := path.Clean(src)
	for _, forbidden := range forbiddenBindPaths {
		if pathsOverlap(cleaned, forbidden) {
			return fmt.Errorf("forbidden bind mount source %q", src)
		}
	}
	if pathsOverlap(cleaned, "/dev") {
		if !allowedDevBinds[cleaned] {
			return fmt.Errorf("forbidden /dev bind mount source %q", src)
		}
		return nil
	}
	if pathsOverlap(cleaned, "/etc") {
		if !readOnly {
			return fmt.Errorf("writable /etc bind mount source %q forbidden", src)
		}
		for _, allowed := range allowedReadOnlyEtcBinds {
			if cleaned == allowed || strings.HasPrefix(cleaned, allowed+"/") {
				return nil
			}
		}
		return fmt.Errorf("forbidden /etc bind mount source %q", src)
	}
	return nil
}

func validateBinds(raw json.RawMessage) error {
	var binds []string
	if err := json.Unmarshal(raw, &binds); err != nil {
		return errors.New("invalid HostConfig.Binds")
	}
	for _, bind := range binds {
		parts := strings.SplitN(bind, ":", 3)
		if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
			return fmt.Errorf("invalid bind specification %q", bind)
		}
		readOnly := false
		if len(parts) == 3 {
			for _, opt := range strings.Split(parts[2], ",") {
				if strings.TrimSpace(opt) == "ro" {
					readOnly = true
				}
			}
		}
		if err := checkBindSource(parts[0], readOnly); err != nil {
			return err
		}
	}
	return nil
}

func validateMounts(raw json.RawMessage) error {
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return errors.New("invalid HostConfig.Mounts")
	}
	for _, item := range items {
		m, err := decodeStrictObject(item, canonicalMountField)
		if err != nil || m == nil {
			return errors.New("invalid HostConfig.Mounts entry")
		}
		var mountType, source string
		var readOnly bool
		if rawType, empty := isNullOrAbsent(m, "Type"); !empty {
			if err := json.Unmarshal(rawType, &mountType); err != nil {
				return errors.New("invalid mount Type")
			}
		}
		normType := strings.ToLower(strings.TrimSpace(mountType))
		switch normType {
		case "", "volume":
			if rawVolOpts, empty := isNullOrAbsent(m, "VolumeOptions"); !empty {
				volOpts, err := decodeStrictObject(rawVolOpts, []string{"DriverConfig"})
				if err != nil {
					return errors.New("invalid mount VolumeOptions")
				}
				if _, dcEmpty := isNullOrAbsent(volOpts, "DriverConfig"); !dcEmpty {
					return errors.New("volume mount DriverConfig forbidden")
				}
			}
			continue
		case "tmpfs":
			continue
		case "bind":
		default:
			return fmt.Errorf("unsupported mount Type %q", mountType)
		}
		if rawSrc, empty := isNullOrAbsent(m, "Source"); !empty {
			if err := json.Unmarshal(rawSrc, &source); err != nil {
				return errors.New("invalid mount Source")
			}
		} else {
			return errors.New("bind mount missing Source")
		}
		if rawRO, empty := isNullOrAbsent(m, "ReadOnly"); !empty {
			if err := json.Unmarshal(rawRO, &readOnly); err != nil {
				return errors.New("invalid mount ReadOnly")
			}
		}
		if err := checkBindSource(source, readOnly); err != nil {
			return err
		}
	}
	return nil
}

func validateHostConfigSecurity(host object) ([]string, error) {
	if raw, empty := isNullOrAbsent(host, "Privileged"); !empty {
		var privileged bool
		if err := json.Unmarshal(raw, &privileged); err != nil {
			return nil, errors.New("invalid HostConfig.Privileged")
		}
		if privileged {
			return nil, errors.New("privileged containers forbidden")
		}
	}
	for _, field := range []string{"VolumesFrom", "Devices", "DeviceRequests"} {
		if raw, empty := isNullOrAbsent(host, field); !empty {
			var list []json.RawMessage
			if err := json.Unmarshal(raw, &list); err != nil {
				return nil, fmt.Errorf("invalid HostConfig.%s", field)
			}
			if len(list) > 0 {
				return nil, fmt.Errorf("HostConfig.%s forbidden", field)
			}
		}
	}

	var sharedRefs []string
	seenRefs := map[string]bool{}
	for _, field := range []string{"NetworkMode", "PidMode", "IpcMode", "UtsMode", "UsernsMode"} {
		raw, empty := isNullOrAbsent(host, field)
		if empty {
			continue
		}
		var mode string
		if err := json.Unmarshal(raw, &mode); err != nil {
			return nil, fmt.Errorf("invalid HostConfig.%s", field)
		}
		trimmed := strings.TrimSpace(mode)
		lower := strings.ToLower(trimmed)
		if lower == "host" || strings.HasPrefix(lower, "host:") {
			return nil, fmt.Errorf("host namespace %s forbidden", field)
		}
		if strings.HasPrefix(lower, "container:") {
			ref := strings.TrimSpace(trimmed[len("container:"):])
			if !containerRefRe.MatchString(ref) {
				return nil, fmt.Errorf("invalid container reference in HostConfig.%s", field)
			}
			if !seenRefs[ref] {
				seenRefs[ref] = true
				sharedRefs = append(sharedRefs, ref)
			}
		}
	}

	if raw, empty := isNullOrAbsent(host, "CapAdd"); !empty {
		var caps []string
		if err := json.Unmarshal(raw, &caps); err != nil {
			return nil, errors.New("invalid HostConfig.CapAdd")
		}
		for _, c := range caps {
			norm := strings.ToUpper(strings.TrimSpace(c))
			norm = strings.TrimPrefix(norm, "CAP_")
			if norm == "" || forbiddenCapAdd[norm] {
				return nil, fmt.Errorf("forbidden capability %q in HostConfig.CapAdd", c)
			}
		}
	}

	if raw, empty := isNullOrAbsent(host, "SecurityOpt"); !empty {
		var opts []string
		if err := json.Unmarshal(raw, &opts); err != nil {
			return nil, errors.New("invalid HostConfig.SecurityOpt")
		}
		for _, opt := range opts {
			norm := strings.ToLower(strings.TrimSpace(opt))
			switch norm {
			case "no-new-privileges", "no-new-privileges=true", "no-new-privileges:true":
			default:
				return nil, fmt.Errorf("forbidden HostConfig.SecurityOpt entry %q", opt)
			}
		}
	}

	if raw, empty := isNullOrAbsent(host, "Binds"); !empty {
		if err := validateBinds(raw); err != nil {
			return nil, err
		}
	}
	if raw, empty := isNullOrAbsent(host, "Mounts"); !empty {
		if err := validateMounts(raw); err != nil {
			return nil, err
		}
	}
	return sharedRefs, nil
}

type createAdmission struct {
	body       []byte
	sharedRefs []string
	workspace  string
	workload   pending
}

func extractWorkspaceToken(s string) string {
	if name := driverNameRe.FindStringSubmatch(s); name != nil {
		return name[1]
	}
	m := workspaceTokenRe.FindStringSubmatch(s)
	if m == nil {
		return ""
	}
	return m[1]
}

func extractWorkspaceFromLabels(labels map[string]string) string {
	if ws := labels[workspaceKey]; ws == "octogee" || workspaceStrictRe.MatchString(ws) {
		return ws
	}
	if len(labels) == 0 {
		return ""
	}
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if ws := extractWorkspaceToken(labels[k]); ws != "" {
			return ws
		}
	}
	for _, k := range keys {
		if ws := extractWorkspaceToken(k); ws != "" {
			return ws
		}
	}
	return ""
}

func extractCreateWorkspace(req object, containerName string, labels map[string]string) string {
	if ws := extractWorkspaceToken(containerName); ws != "" {
		return ws
	}
	if ws := extractWorkspaceFromLabels(labels); ws != "" {
		return ws
	}
	if rawCfg, empty := isNullOrAbsent(req, "Config"); !empty {
		var cfg struct {
			Labels map[string]string `json:"Labels"`
		}
		if json.Unmarshal(rawCfg, &cfg) == nil {
			if ws := extractWorkspaceFromLabels(cfg.Labels); ws != "" {
				return ws
			}
		}
	}
	return ""
}

func (cfg quotaConfig) boundedCreateWithAdmission(data []byte, containerName string, supervisorPin string) (createAdmission, error) {
	req, err := decodeStrictObject(data, []string{"HostConfig", "Labels", "Image", "User", "Entrypoint", "NetworkingConfig"})
	if err != nil || req == nil {
		if err != nil && strings.HasPrefix(err.Error(), "ambiguous ") {
			return createAdmission{}, err
		}
		if err != nil && strings.HasPrefix(err.Error(), "duplicate ") {
			return createAdmission{}, err
		}
		return createAdmission{}, errors.New("invalid create")
	}
	var host object
	if raw, empty := isNullOrAbsent(req, "HostConfig"); !empty {
		host, err = decodeStrictObject(raw, canonicalHostField)
		if err != nil {
			if strings.HasPrefix(err.Error(), "ambiguous ") || strings.HasPrefix(err.Error(), "duplicate ") {
				return createAdmission{}, err
			}
			return createAdmission{}, errors.New("invalid HostConfig")
		}
	}
	if host == nil {
		host = object{}
	}
	// Only the operator can set storage options. Apply the cap to helpers
	// and supervisors too. Never retry a refused create without its cap.
	if raw, empty := isNullOrAbsent(host, "StorageOpt"); !empty {
		if options, err := decodeStrictObject(raw, nil); err != nil || len(options) != 0 {
			return createAdmission{}, errors.New("caller storage options forbidden")
		}
	}
	if cfg.layerMiB > 0 {
		host["StorageOpt"], _ = json.Marshal(map[string]string{"size": strconv.Itoa(cfg.layerMiB) + "M"})
	}
	sharedRefs, err := validateHostConfigSecurity(host)
	if err != nil {
		return createAdmission{}, err
	}
	// The driver uses NanoCpus exclusively. Docker rejects a simultaneous
	// period or quota, so fail early on conflicting CPU controls.
	for key, ceiling := range map[string]int64{
		"CpuQuota": 0, "CpuPeriod": 0,
		"Memory": 1 << 30, "NanoCpus": 1_000_000_000, "PidsLimit": 2048,
		"ShmSize": maxShmSize,
	} {
		if err := limit(host, key, ceiling); err != nil {
			return createAdmission{}, err
		}
	}
	// On Docker, memory+swap equal to memory turns swap off.
	host["MemorySwap"] = host["Memory"]
	host["CgroupParent"], _ = json.Marshal(slice)
	var labels map[string]string
	if raw, empty := isNullOrAbsent(req, "Labels"); !empty {
		if _, err := decodeStrictObject(raw, nil); err != nil || json.Unmarshal(raw, &labels) != nil {
			return createAdmission{}, errors.New("invalid create labels")
		}
	}
	item, err := driverIdentity(labels, containerName)
	if err != nil {
		return createAdmission{}, err
	}
	if supervisorPin != "" {
		if err := routeSupervisor(req, host, labels, supervisorPin); err != nil {
			return createAdmission{}, err
		}
	}
	raw, err := json.Marshal(host)
	if err != nil {
		return createAdmission{}, err
	}
	req["HostConfig"] = raw
	out, err := json.Marshal(req)
	if err != nil {
		return createAdmission{}, err
	}
	ws := extractCreateWorkspace(req, containerName, labels)
	if item.Workspace != "" {
		ws = item.Workspace
	}
	return createAdmission{
		body:       out,
		sharedRefs: sharedRefs,
		workspace:  ws,
		workload:   item,
	}, nil
}

func boundedCreate(data []byte) ([]byte, error) {
	adm, err := defaultQuotaConfig().boundedCreateWithAdmission(data, "", "")
	if err != nil {
		return nil, err
	}
	return adm.body, nil
}

func checkSlice(dir fs.FS) error {
	for file, want := range sliceExpectationsFromEnv() {
		b, err := fs.ReadFile(dir, file)
		if err != nil || strings.TrimSpace(string(b)) != want {
			return fmt.Errorf("unexpected slice %s", file)
		}
	}
	return nil
}

func (cfg quotaConfig) checkEngine(t http.RoundTripper) error {
	client := http.Client{Transport: t, Timeout: 8 * time.Second}
	res, err := client.Get("http://docker/info")
	if err != nil {
		return err
	}
	defer res.Body.Close()
	var info struct {
		Driver                                         string
		DriverStatus                                   [][2]string
		CgroupDriver, CgroupVersion                    string
		MemoryLimit, SwapLimit, CpuCfsQuota, PidsLimit bool
	}
	if res.StatusCode != 200 || json.NewDecoder(res.Body).Decode(&info) != nil ||
		info.CgroupDriver != "systemd" || info.CgroupVersion != "2" ||
		!info.MemoryLimit || !info.SwapLimit || !info.CpuCfsQuota || !info.PidsLimit {
		return errors.New("required Docker cgroup controls unavailable")
	}
	if cfg.layerMiB > 0 {
		if info.Driver != "btrfs" {
			return errors.New("writable layer limit requires Docker btrfs")
		}
		for _, pair := range info.DriverStatus {
			if strings.EqualFold(pair[0], "driver-type") {
				return errors.New("snapshotter layer limit unqualified")
			}
		}
	}
	return nil
}

type dockerSummary struct {
	ID     string            `json:"Id"`
	Names  []string          `json:"Names"`
	State  string            `json:"State"`
	Labels map[string]string `json:"Labels"`
}

type dockerInspection struct {
	ID     string   `json:"Id"`
	Name   string   `json:"Name"`
	Names  []string `json:"Names"`
	Config *struct {
		Labels map[string]string `json:"Labels"`
	} `json:"Config"`
	HostConfig *struct {
		CgroupParent string `json:"CgroupParent"`
	} `json:"HostConfig"`
}

func dockerListContainers(t http.RoundTripper, all bool) ([]dockerSummary, error) {
	client := http.Client{Transport: t, Timeout: 8 * time.Second}
	query := "all=false"
	if all {
		query = "all=true"
	}
	res, err := client.Get("http://docker/containers/json?" + query)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("list containers returned HTTP %d", res.StatusCode)
	}
	const maxList = 4 << 20
	b, err := io.ReadAll(io.LimitReader(res.Body, maxList+1))
	var list []dockerSummary
	if err != nil || len(b) > maxList || json.Unmarshal(b, &list) != nil || list == nil {
		return nil, errors.New("incomplete Docker inventory")
	}
	return list, nil
}

func dockerInspectContainer(t http.RoundTripper, ref string) (*dockerInspection, error) {
	if !containerRefRe.MatchString(ref) {
		return nil, fmt.Errorf("invalid container ref %q", ref)
	}
	client := http.Client{Transport: t, Timeout: 8 * time.Second}
	res, err := client.Get("http://docker/containers/" + url.PathEscape(ref) + "/json")
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("inspect %s returned HTTP %d", ref, res.StatusCode)
	}
	var insp dockerInspection
	if err := json.NewDecoder(res.Body).Decode(&insp); err != nil {
		return nil, err
	}
	return &insp, nil
}

func dockerDeleteContainer(t http.RoundTripper, id string) error {
	if !containerRefRe.MatchString(id) {
		return fmt.Errorf("invalid container id %q", id)
	}
	client := http.Client{Transport: t, Timeout: 15 * time.Second}
	req, err := http.NewRequest(http.MethodDelete, "http://docker/containers/"+url.PathEscape(id)+"?force=true&v=true", nil)
	if err != nil {
		return err
	}
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNotFound || (res.StatusCode >= 200 && res.StatusCode < 300) {
		return nil
	}
	return fmt.Errorf("delete %s returned HTTP %d", id, res.StatusCode)
}

// Use the same single owner for active admission and scoped purge. A template
// label mentioning another workspace must not transfer ownership of a helper.
func containerWorkspace(s dockerSummary, insp *dockerInspection) string {
	names := append([]string{insp.Name}, s.Names...)
	names = append(names, insp.Names...)
	if insp.Config != nil && insp.Config.Labels[workspaceKey] != "" {
		return insp.Config.Labels[workspaceKey]
	}
	if ws := s.Labels[workspaceKey]; ws != "" {
		return ws
	}
	for _, name := range names {
		if match := driverNameRe.FindStringSubmatch(name); match != nil {
			return match[1]
		}
	}
	// Retain the legacy fallback for older, unstructured containers.
	if ws := extractWorkspaceFromLabels(s.Labels); ws != "" {
		return ws
	}
	if insp.Config != nil {
		if ws := extractWorkspaceFromLabels(insp.Config.Labels); ws != "" {
			return ws
		}
	}
	for _, name := range names {
		if ws := extractWorkspaceToken(name); ws != "" {
			return ws
		}
	}
	return ""
}

func verifySharedNamespaceRefs(t http.RoundTripper, refs []string) error {
	for _, ref := range refs {
		insp, err := dockerInspectContainer(t, ref)
		if err != nil {
			return fmt.Errorf("verify shared container %s: %w", ref, err)
		}
		if insp == nil || insp.HostConfig == nil || insp.HostConfig.CgroupParent != slice {
			return fmt.Errorf("shared container %s is not in %s", ref, slice)
		}
	}
	return nil
}

func checkQuotas(t http.RoundTripper, cfg quotaConfig, adm createAdmission) (status int, err error) {
	workspace := adm.workspace
	workload := adm.workload.Workspace != ""
	if workload {
		if status, err := checkStorage(cfg.free); err != nil {
			return status, err
		}
	}
	list, err := dockerListContainers(t, true)
	if err != nil {
		return http.StatusServiceUnavailable, err
	}
	totalActive, wsActive, retained, wsRetained := 0, 0, 0, 0
	for _, s := range list {
		if s.ID == "" || s.State == "" {
			return http.StatusServiceUnavailable, errors.New("incomplete Docker inventory entry")
		}
		// Retained workload layers occupy storage even after exit and across
		// daemon or proxy restarts. Only Docker removal returns a slot.
		if workload {
			item, err := driverIdentity(s.Labels, s.Names...)
			if err != nil {
				return http.StatusServiceUnavailable, err
			}
			if item.Workspace != "" {
				retained++
				if item.Workspace == workspace {
					wsRetained++
				}
			}
		}
		state := strings.ToLower(strings.TrimSpace(s.State))
		if state == "exited" || state == "dead" {
			continue
		}
		insp, err := dockerInspectContainer(t, s.ID)
		if err != nil {
			return http.StatusServiceUnavailable, err
		}
		if insp == nil { // Concurrent removal.
			continue
		}
		if insp.HostConfig == nil {
			return http.StatusServiceUnavailable, errors.New("incomplete Docker inspection")
		}
		if insp.HostConfig.CgroupParent != slice {
			continue
		}
		totalActive++
		if workspace != "" && containerWorkspace(s, insp) == workspace {
			wsActive++
		}
	}
	if workload {
		maxRetained := cfg.maxWorkerSandboxes
		if maxRetained <= 0 {
			maxRetained = defaultMaxWorkerSandboxes
		}
		maxWSRetained := cfg.maxWorkspaceSandboxes
		if maxWSRetained <= 0 {
			maxWSRetained = defaultMaxWorkspaceSandboxes
		}
		if retained >= maxRetained {
			return http.StatusTooManyRequests, fmt.Errorf("retained sandbox limit reached (%d/%d)", retained, maxRetained)
		}
		if wsRetained >= maxWSRetained {
			return http.StatusTooManyRequests, fmt.Errorf("workspace %s retained sandbox limit reached (%d/%d)", workspace, wsRetained, maxWSRetained)
		}
	}
	if totalActive >= cfg.maxContainers {
		return http.StatusTooManyRequests, fmt.Errorf("active sandbox limit reached (%d/%d)", totalActive, cfg.maxContainers)
	}
	if workspace != "" && wsActive >= cfg.maxWorkspaceContainers {
		return http.StatusTooManyRequests, fmt.Errorf("workspace %s sandbox limit reached (%d/%d)", workspace, wsActive, cfg.maxWorkspaceContainers)
	}
	return 0, nil
}

func purgeContainers(t http.RoundTripper, workspace string) (int, error) {
	if workspace != "" && !workspaceStrictRe.MatchString(workspace) {
		return 0, fmt.Errorf("invalid workspace %q (expected ^ocw-[a-f0-9]{15}$)", workspace)
	}
	list, err := dockerListContainers(t, true)
	if err != nil {
		return 0, err
	}
	removed := 0
	var errs []error
	for _, s := range list {
		ref := s.ID
		if ref == "" && len(s.Names) > 0 {
			ref = strings.TrimPrefix(s.Names[0], "/")
		}
		if ref == "" {
			continue
		}
		insp, err := dockerInspectContainer(t, ref)
		if err != nil {
			errs = append(errs, fmt.Errorf("inspect %s: %w", ref, err))
			continue
		}
		if insp == nil || insp.HostConfig == nil || insp.HostConfig.CgroupParent != slice {
			continue
		}
		if workspace != "" && containerWorkspace(s, insp) != workspace {
			continue
		}
		target := insp.ID
		if target == "" {
			target = ref
		}
		if err := dockerDeleteContainer(t, target); err != nil {
			errs = append(errs, err)
			continue
		}
		removed++
	}
	if err := errors.Join(errs...); err != nil {
		return removed, err
	}
	return removed, nil
}

func normalizeDockerPath(rawPath string) string {
	if rawPath == "" {
		return "/"
	}
	cleaned := path.Clean(rawPath)
	if !strings.HasPrefix(cleaned, "/") {
		cleaned = "/" + cleaned
	}
	return version.ReplaceAllString(cleaned, "/")
}

func newHandler(next http.Handler, check func() error, transport http.RoundTripper, cfg quotaConfig) http.Handler {
	var createMu sync.Mutex
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		normPath := normalizeDockerPath(r.URL.Path)
		if strings.HasPrefix(normPath, "/networks/") && strings.HasSuffix(normPath, "/connect") {
			http.Error(w, "network attachment disabled", http.StatusForbidden)
			return
		}
		if strings.HasPrefix(normPath, "/containers/") && strings.HasSuffix(normPath, "/update") {
			http.Error(w, "container updates disabled", http.StatusForbidden)
			return
		}
		if normPath == "/containers/create" {
			if r.Method != http.MethodPost || r.Header.Get("Content-Encoding") != "" {
				http.Error(w, "unsupported create", http.StatusBadRequest)
				return
			}
			// Serialize before buffering multi-MiB create requests. Bound slow reads
			// without setting a deadline on Docker event streams or cleanup.
			createMu.Lock()
			defer createMu.Unlock()
			if r.Context().Err() != nil {
				return
			}
			rc := http.NewResponseController(w)
			_ = rc.SetReadDeadline(time.Now().Add(15 * time.Second))
			b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxCreate))
			r.Body.Close()
			_ = rc.SetReadDeadline(time.Time{})
			if err != nil {
				http.Error(w, "invalid create body", http.StatusBadRequest)
				return
			}
			var pin string
			if cfg.supervisorPinFile != "" {
				raw, err := os.ReadFile(cfg.supervisorPinFile)
				pin = strings.TrimSpace(string(raw))
				if err != nil || !imageIDPattern.MatchString(pin) {
					http.Error(w, "supervisor pin unavailable", http.StatusServiceUnavailable)
					return
				}
			}
			adm, err := cfg.boundedCreateWithAdmission(b, r.URL.Query().Get("name"), pin)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if err := check(); err != nil {
				log.Print(err)
				http.Error(w, "quota controls unavailable", http.StatusServiceUnavailable)
				return
			}
			if transport != nil {
				if len(adm.sharedRefs) > 0 {
					if err := verifySharedNamespaceRefs(transport, adm.sharedRefs); err != nil {
						http.Error(w, err.Error(), http.StatusBadRequest)
						return
					}
				}
				if status, err := checkQuotas(transport, cfg, adm); err != nil {
					http.Error(w, err.Error(), status)
					return
				}
			}
			if adm.workload.Workspace != "" {
				if r.Context().Err() != nil {
					return
				}
				marker, err := beginCreate(cfg.stateDir, adm.workload)
				if err != nil {
					reservationLog.Print(err)
					http.Error(w, "workload reservation unavailable", http.StatusServiceUnavailable)
					return
				}
				// Once issued, keep watching Docker even after a driver disconnect.
				// Only a definitive response can release the durable reservation.
				ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 120*time.Second)
				defer cancel()
				r = r.WithContext(ctx)
				reply := &createReply{ResponseWriter: w}
				defer reply.finish(marker)
				w = reply
			}
			r.Body = io.NopCloser(bytes.NewReader(adm.body))
			r.ContentLength = int64(len(adm.body))
			r.Header.Del("Content-Length")
			r.TransferEncoding = nil
			next.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func handler(next http.Handler, check func() error) http.Handler {
	return newHandler(next, check, nil, defaultQuotaConfig())
}

func main() {
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "unix", docker)
	}, IdleConnTimeout: 60 * time.Second}

	// Eviction subcommands must work even if slice cgroup checks or daemon info fail.
	if len(os.Args) >= 2 {
		switch os.Args[1] {
		case "purge-workspace":
			if len(os.Args) != 3 {
				log.Fatal("usage: octo-openshell-quota purge-workspace <ocw-[a-f0-9]{15}>")
			}
			removed, err := purgeContainers(transport, os.Args[2])
			if err != nil {
				log.Fatal(err)
			}
			if cleared, err := reconcileReservation(transport, defaultQuotaConfig().stateDir, os.Args[2]); err != nil && !errors.Is(err, os.ErrNotExist) {
				log.Fatal(err)
			} else if cleared {
				log.Printf("cleared orphaned reservation for workspace %s", os.Args[2])
			}
			log.Printf("purged %d sandbox container(s) for workspace %s", removed, os.Args[2])
			return
		case "purge-all":
			if len(os.Args) != 2 {
				log.Fatal("usage: octo-openshell-quota purge-all")
			}
			removed, err := purgeContainers(transport, "")
			if err != nil {
				log.Fatal(err)
			}
			if cleared, err := reconcileReservation(transport, defaultQuotaConfig().stateDir, ""); err != nil && !errors.Is(err, os.ErrNotExist) {
				log.Fatal(err)
			} else if cleared {
				log.Printf("cleared orphaned reservation")
			}
			log.Printf("purged %d sandbox container(s) in %s", removed, slice)
			return
		}
	}

	cfg, err := loadQuotaConfig()
	if err != nil {
		log.Fatal(err)
	}
	check := func() error {
		if err := checkSlice(os.DirFS("/sys/fs/cgroup/" + slice)); err != nil {
			return err
		}
		return cfg.checkEngine(transport)
	}
	if err := check(); err != nil {
		log.Fatal(err)
	}
	checkOnly := len(os.Args) == 2 && os.Args[1] == "check"
	if !checkOnly {
		if cleared, err := reconcileReservation(transport, cfg.stateDir, ""); err != nil {
			reservationLog.Printf("startup reconciliation kept pending reservation: %v", err)
		} else if cleared {
			log.Printf("cleared orphaned reservation against live Docker inventory")
		}
	}
	if err := checkReservation(cfg.stateDir); err != nil {
		reservationLog.Print(err)
		// Report degraded admission to the CLI, but keep serving cleanup and helpers.
		if checkOnly {
			os.Exit(1)
		}
	}
	if checkOnly {
		return
	}

	if os.Getenv("LISTEN_PID") != strconv.Itoa(os.Getpid()) || os.Getenv("LISTEN_FDS") != "1" {
		log.Fatal("requires systemd socket activation")
	}
	fd := os.NewFile(3, "driver")
	ln, err := net.FileListener(fd)
	if err != nil {
		log.Fatal(err)
	}
	fd.Close()
	if ln.Addr().Network() != "unix" {
		log.Fatal("requires a Unix socket")
	}
	proxy := &httputil.ReverseProxy{Transport: transport, Rewrite: func(pr *httputil.ProxyRequest) {
		pr.Out.URL.Scheme = "http"
		pr.Out.URL.Host = "docker"
		pr.Out.Host = "docker"
	}}
	server := &http.Server{
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		Handler:           newHandler(proxy, check, transport, cfg),
	}
	log.Fatal(server.Serve(ln))
}
