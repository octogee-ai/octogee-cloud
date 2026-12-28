package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

const (
	BundleVersionLabel                       = "ai.octogee.bundle-version"
	ContainerSpecLabel                       = "ai.octogee.container-spec"
	InitSpecLabel                            = "ai.octogee.init-spec"
	NoInitSpec                               = "none"
	GatewayIDLabel                           = "ai.octogee.gateway-id"
	NamespaceLabel                           = "ai.octogee.namespace"
	ContainerNameLabel                       = "ai.octogee.container"
	ContainerRoleLabel                       = "ai.octogee.role"
	UserSlugLabel                            = "ai.octogee.builder-slug"
	HomeRestoreLabel                         = "ai.octogee.home-restore"
	EdgeGID                                  = 998
	GatewayUID                               = 999
	GatewayGID                               = 999
	DesktopUID                               = 1000
	DesktopGID                               = 1000
	SharedVolumeGID                          = 1999
	SharedThreeWayVolumeGID                  = 1998
	GatewayRuntimeUID                        = "999:999"
	DesktopRuntimeUID                        = "1000:1000"
	RuntimeUID                               = DesktopRuntimeUID
	ServiceRestartPolicy                     = "on-failure"
	TokenFile                                = "token"
	CAFile                                   = "ca.crt"
	HostDesktopControlSecretDir              = "/run/octogee-desktop-control"
	GatewayEdgeDesktopControlSecretDir       = "/var/run/secrets/octogee-desktop-control"
	GatewayMirroredDesktopAuthDir            = "/run/octogee/gateway-openclaw-vnc"
	olderPlatformSlugEnv                     = "GATEWAY_BUILDER_SLUG"
	olderPlatformOwnerEnv                    = "GATEWAY_OWNER_UID"
	x11ShmBytes                        int64 = 256 * 1024 * 1024
	shmMountPath                             = "/dev/shm"
)

var LoggedLabels = []string{GatewayIDLabel, NamespaceLabel, ContainerNameLabel, ContainerRoleLabel}

var homeStorageIDRe = regexp.MustCompile(`^\d+$`)

type DockerVolumeOptions struct {
	Subpath string `json:"Subpath,omitempty"`
	NoCopy  bool   `json:"NoCopy,omitempty"`
}

type DockerMount struct {
	Type          string               `json:"Type"`
	Source        string               `json:"Source"`
	Target        string               `json:"Target"`
	ReadOnly      bool                 `json:"ReadOnly"`
	VolumeOptions *DockerVolumeOptions `json:"VolumeOptions,omitempty"`
}

type DockerRestartPolicy struct {
	Name string `json:"Name"`
}

type DockerLogConfig struct {
	Type   string            `json:"Type"`
	Config map[string]string `json:"Config"`
}

type DockerHostConfig struct {
	NetworkMode   string              `json:"NetworkMode,omitempty"`
	PidMode       string              `json:"PidMode,omitempty"`
	Privileged    bool                `json:"Privileged,omitempty"`
	CapDrop       *[]string           `json:"CapDrop,omitempty"`
	GroupAdd      []string            `json:"GroupAdd,omitempty"`
	SecurityOpt   *[]string           `json:"SecurityOpt,omitempty"`
	Binds         *[]string           `json:"Binds,omitempty"`
	Mounts        []DockerMount       `json:"Mounts,omitempty"`
	ShmSize       *int64              `json:"ShmSize,omitempty"`
	ExtraHosts    *[]string           `json:"ExtraHosts,omitempty"`
	RestartPolicy DockerRestartPolicy `json:"RestartPolicy"`
	LogConfig     DockerLogConfig     `json:"LogConfig"`
}

type DockerContainerConfig struct {
	Image           string            `json:"Image"`
	User            string            `json:"User"`
	NetworkDisabled bool              `json:"NetworkDisabled,omitempty"`
	Env             *[]string         `json:"Env,omitempty"`
	Entrypoint      *[]string         `json:"Entrypoint,omitempty"`
	Cmd             *[]string         `json:"Cmd,omitempty"`
	HostConfig      DockerHostConfig  `json:"HostConfig"`
	Labels          map[string]string `json:"Labels,omitempty"`
}

type DockerContainerSpec struct {
	Name   string
	Config DockerContainerConfig
}

type BundlePlan struct {
	Init     *DockerContainerSpec
	Services []DockerContainerSpec
}

type PlanContext struct {
	StateRoot   string
	InstanceID  string
	DesktopAuth bool
}

func homeRestoreVersion(bundle *GatewayVmRuntimeBundle) string {
	if bundle.HomeRestoreCheckpoint == nil {
		return ""
	}
	raw, err := marshalJSONNoEscape(bundle.HomeRestoreCheckpoint)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func renderedEnvValue(bundle *GatewayVmRuntimeBundle, name string) (string, error) {
	seen := make(map[string]bool)
	if bundle.Init != nil {
		if v := bundle.Init.Env[name]; v != "" {
			seen[v] = true
		}
	}
	for i := range bundle.Containers {
		if v := bundle.Containers[i].Env[name]; v != "" {
			seen[v] = true
		}
	}
	if len(seen) > 1 {
		return "", fmt.Errorf("VM bundle contains conflicting user identities in %s", name)
	}
	for v := range seen {
		return v, nil
	}
	return "", nil
}

func BundleUserIdentity(bundle *GatewayVmRuntimeBundle) (*RuntimeUserIdentity, error) {
	if bundle.BuilderIdentity != nil {
		return bundle.BuilderIdentity, nil
	}
	builderSlug, err := renderedEnvValue(bundle, olderPlatformSlugEnv)
	if err != nil {
		return nil, err
	}
	ownerUID, err := renderedEnvValue(bundle, olderPlatformOwnerEnv)
	if err != nil {
		return nil, err
	}
	if builderSlug != "" && ownerUID != "" {
		return &RuntimeUserIdentity{OwnerUID: ownerUID, BuilderSlug: builderSlug}, nil
	}
	return nil, nil
}

func bundleUserSlug(bundle *GatewayVmRuntimeBundle) (string, error) {
	id, err := BundleUserIdentity(bundle)
	if err != nil {
		return "", err
	}
	if id == nil {
		return "", nil
	}
	return id.BuilderSlug, nil
}

func LoggedLabelsFor(bundle *GatewayVmRuntimeBundle) ([]string, error) {
	var out []string
	hasNS := bundle.Namespace != nil && *bundle.Namespace != ""
	for _, label := range LoggedLabels {
		if label == NamespaceLabel && !hasNS {
			continue
		}
		out = append(out, label)
	}
	slug, err := bundleUserSlug(bundle)
	if err != nil {
		return nil, err
	}
	if slug != "" {
		out = append(out, UserSlugLabel)
	}
	return out, nil
}

func ContainerName(name string) string {
	return "octogee-" + name
}

func VolumeHostPath(stateRoot string, volume GatewayVmRuntimeVolume) (string, error) {
	if volume.Kind == "ephemeral" {
		return "", fmt.Errorf("Docker scratch volumes have no agent-local host path")
	}
	if volume.Kind == "emptyDir" {
		return stateRoot + "/volumes/" + volume.Name, nil
	}
	return stateRoot + "/tokens/" + volume.Name, nil
}

func VolumeByName(bundle *GatewayVmRuntimeBundle, name string) (GatewayVmRuntimeVolume, error) {
	for _, vol := range bundle.Volumes {
		if vol.Name == name {
			return vol, nil
		}
	}
	return GatewayVmRuntimeVolume{}, fmt.Errorf("bundle %s: mount references unknown volume %s", bundle.Version, name)
}

func ScratchOwner(bundle *GatewayVmRuntimeBundle, instanceID, volume string) (string, error) {
	if volume != "project-materializations" {
		return instanceID, nil
	}
	ids := make(map[string]bool)
	if bundle.Init != nil {
		if id := bundle.Init.Env["OCTOGEE_HOME_STORAGE_ID"]; id != "" {
			ids[id] = true
		}
	}
	for i := range bundle.Containers {
		if id := bundle.Containers[i].Env["OCTOGEE_HOME_STORAGE_ID"]; id != "" {
			ids[id] = true
		}
	}
	if len(ids) > 1 {
		return "", fmt.Errorf("conflicting home storage identities")
	}
	var id string
	for k := range ids {
		id = k
	}
	if id != "" && !homeStorageIDRe.MatchString(id) {
		return "", fmt.Errorf("invalid home storage identity")
	}
	if id != "" {
		return instanceID + "-home-" + id, nil
	}
	return instanceID, nil
}

func bindsFor(bundle *GatewayVmRuntimeBundle, container *GatewayVmRuntimeContainer, ctx PlanContext) ([]string, error) {
	binds := make([]string, 0, len(container.Mounts))
	for _, mount := range container.Mounts {
		vol, err := VolumeByName(bundle, mount.Volume)
		if err != nil {
			return nil, err
		}
		suffix := ""
		if mount.ReadOnly {
			suffix = ":ro"
		}
		if vol.Kind == "ephemeral" {
			if mount.SubPath != nil && *mount.SubPath != "" {
				continue
			}
			owner, err := ScratchOwner(bundle, ctx.InstanceID, vol.Name)
			if err != nil {
				return nil, err
			}
			scratchName, err := ScratchVolumeName(owner, vol.Name)
			if err != nil {
				return nil, err
			}
			binds = append(binds, scratchName+":"+mount.MountPath+suffix)
			continue
		}
		hostPath, err := VolumeHostPath(ctx.StateRoot, vol)
		if err != nil {
			return nil, err
		}
		if mount.SubPath != nil && *mount.SubPath != "" {
			hostPath = hostPath + "/" + *mount.SubPath
		}
		binds = append(binds, hostPath+":"+mount.MountPath+suffix)
	}
	return binds, nil
}

func volumeSubpathMounts(bundle *GatewayVmRuntimeBundle, container *GatewayVmRuntimeContainer, ctx PlanContext) ([]DockerMount, error) {
	var mounts []DockerMount
	for _, mount := range container.Mounts {
		vol, err := VolumeByName(bundle, mount.Volume)
		if err != nil {
			return nil, err
		}
		if vol.Kind != "ephemeral" || mount.SubPath == nil || *mount.SubPath == "" {
			continue
		}
		if vol.Name != "project-materializations" || *mount.SubPath != "projects" {
			return nil, fmt.Errorf("unsupported Docker volume subPath")
		}
		owner, err := ScratchOwner(bundle, ctx.InstanceID, vol.Name)
		if err != nil {
			return nil, err
		}
		source, err := ScratchVolumeName(owner, vol.Name)
		if err != nil {
			return nil, err
		}
		mounts = append(mounts, DockerMount{
			Type:     "volume",
			Source:   source,
			Target:   mount.MountPath,
			ReadOnly: mount.ReadOnly,
			VolumeOptions: &DockerVolumeOptions{
				Subpath: *mount.SubPath,
				NoCopy:  true,
			},
		})
	}
	return mounts, nil
}

func mountsKubernetesAPI(bundle *GatewayVmRuntimeBundle, container *GatewayVmRuntimeContainer) (bool, error) {
	for _, mount := range container.Mounts {
		vol, err := VolumeByName(bundle, mount.Volume)
		if err != nil {
			return false, err
		}
		if vol.Kind == "kubernetesApi" {
			return true, nil
		}
	}
	return false, nil
}

func EnvFor(bundle *GatewayVmRuntimeBundle, container *GatewayVmRuntimeContainer, ctx PlanContext) ([]string, error) {
	env := make(map[string]string, len(container.Env)+4)
	for k, v := range container.Env {
		env[k] = v
	}
	if _, ok := env["POD_UID"]; ok {
		podUID, err := GatewayVmPodName(bundle.GatewayID, ctx.InstanceID)
		if err != nil {
			return nil, err
		}
		env["POD_UID"] = podUID
	}
	if _, ok := env["GATEWAY_COMPUTER_INSTANCE_ID"]; ok {
		env["GATEWAY_COMPUTER_INSTANCE_ID"] = ctx.InstanceID
	}
	hasK8s, err := mountsKubernetesAPI(bundle, container)
	if err != nil {
		return nil, err
	}
	if hasK8s && bundle.Kubernetes != nil {
		env["KUBERNETES_SERVICE_HOST"] = bundle.Kubernetes.APIHost
		env["KUBERNETES_SERVICE_PORT"] = bundle.Kubernetes.APIPort
		env["KUBERNETES_SERVICE_PORT_HTTPS"] = bundle.Kubernetes.APIPort
	}
	if bundle.OpenShell != nil && container.Name == "gateway" {
		if existing, ok := env["OCTOGEE_SANDBOX_BACKEND"]; ok && existing != "" && existing != OpenShellBackend {
			return nil, fmt.Errorf("conflicting OCTOGEE_SANDBOX_BACKEND %q with openshell runtime bundle config", existing)
		}
		osEnv, err := OpenShellContainerEnv(bundle.OpenShell)
		if err != nil {
			return nil, err
		}
		for k, v := range osEnv {
			env[k] = v
		}
	}
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, len(keys))
	for i, k := range keys {
		out[i] = k + "=" + env[k]
	}
	return out, nil
}

type containerSpecHashInput struct {
	Image           string           `json:"Image"`
	User            string           `json:"User"`
	NetworkDisabled bool             `json:"NetworkDisabled,omitempty"`
	Env             *[]string        `json:"Env,omitempty"`
	Entrypoint      *[]string        `json:"Entrypoint,omitempty"`
	Cmd             *[]string        `json:"Cmd,omitempty"`
	HostConfig      DockerHostConfig `json:"HostConfig"`
	BuilderSlug     string           `json:"builderSlug,omitempty"`
	HomeRestore     string           `json:"homeRestore,omitempty"`
	OpenShellPolicy string           `json:"openshellPolicy,omitempty"`
}

func ContainerSpecVersion(config DockerContainerConfig) string {
	payload := containerSpecHashInput{
		Image:           config.Image,
		User:            config.User,
		NetworkDisabled: config.NetworkDisabled,
		Env:             config.Env,
		Entrypoint:      config.Entrypoint,
		Cmd:             config.Cmd,
		HostConfig:      config.HostConfig,
		BuilderSlug:     config.Labels[UserSlugLabel],
		HomeRestore:     config.Labels[HomeRestoreLabel],
		OpenShellPolicy: config.Labels[OpenShellPolicyLabel],
	}
	raw, _ := marshalJSONNoEscape(payload)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])[:16]
}

func withoutShmMount(container GatewayVmRuntimeContainer) GatewayVmRuntimeContainer {
	filtered := make([]GatewayVmRuntimeMount, 0, len(container.Mounts))
	for _, m := range container.Mounts {
		if m.MountPath != shmMountPath {
			filtered = append(filtered, m)
		}
	}
	container.Mounts = filtered
	return container
}

func containerBinds(
	bundle *GatewayVmRuntimeBundle,
	bound *GatewayVmRuntimeContainer,
	ctx PlanContext,
	desktopService, gatewayService, edgeService, x11Gateway bool,
) ([]string, error) {
	binds, err := bindsFor(bundle, bound, ctx)
	if err != nil {
		return nil, err
	}
	if gatewayService {
		if x11Gateway {
			binds = append(binds, ctx.StateRoot+"/desktop-home:/home/octo")
		} else {
			binds = append(binds, "/home/octo/Documents:/home/octo/Documents")
		}
		if bundle.OpenShell != nil {
			openshellDir, err := OpenShellHostStateDir(ctx.StateRoot)
			if err != nil {
				return nil, err
			}
			binds = append(binds, openshellDir+":"+OpenShellContainerConfigDir+":ro")
			if bundle.OpenShell.Gateway == "openshell" && bundle.OpenShell.GatewayEndpoint == "https://127.0.0.1:17670" {
				binds = append(binds,
					"/var/lib/octogee/openshell/client:/home/node/.config/openshell/gateways/openshell/mtls:ro",
					"/var/lib/octogee/openshell/known_hosts:/home/node/.config/openshell/known_hosts:rw",
				)
			}
		}
	}
	if x11Gateway {
		binds = append(binds, HostDesktopControlSecretDir+":"+HostDesktopControlSecretDir+":ro")
	}
	if edgeService {
		binds = append(binds, edgeDesktopControlSecretDir(ctx.StateRoot)+":"+GatewayEdgeDesktopControlSecretDir+":ro")
	}
	if desktopService {
		binds = append(binds, GatewayDesktopRuntimeDir+":"+GatewayDesktopRuntimeDir, "/tmp/.X11-unix:/tmp/.X11-unix:ro")
	}
	return binds, nil
}

func containerLabels(bundle *GatewayVmRuntimeBundle, container *GatewayVmRuntimeContainer, role string) (map[string]string, error) {
	labels := map[string]string{
		BundleVersionLabel: bundle.Version,
		GatewayIDLabel:     bundle.GatewayID,
		ContainerNameLabel: container.Name,
		ContainerRoleLabel: role,
	}
	if hr := homeRestoreVersion(bundle); hr != "" {
		labels[HomeRestoreLabel] = hr
	}
	if slug, err := bundleUserSlug(bundle); err != nil {
		return nil, err
	} else if slug != "" {
		labels[UserSlugLabel] = slug
	}
	if bundle.Namespace != nil && *bundle.Namespace != "" {
		labels[NamespaceLabel] = *bundle.Namespace
	}
	if role == "service" && container.Name == "gateway" && bundle.OpenShell != nil {
		fp, err := OpenShellContainerMountFingerprint(bundle.OpenShell)
		if err != nil {
			return nil, err
		}
		labels[OpenShellPolicyLabel] = fp
	}
	return labels, nil
}

// The gateway and the edge exchange owner-only files in one home, so both run
// as this user. Separate mounts keep each container's credentials private.
func gatewayRuntimeUID(bundle *GatewayVmRuntimeBundle) int {
	if bundle != nil && bundle.Desktop != nil && *bundle.Desktop == "x11" {
		return DesktopUID
	}
	return GatewayUID
}

func edgeDesktopControlSecretDir(stateRoot string) string {
	return stateRoot + "/tokens/desktop-control-edge"
}

func bundleSharesNonX11Documents(bundle *GatewayVmRuntimeBundle) bool {
	if bundle == nil || (bundle.Desktop != nil && *bundle.Desktop == "x11") {
		return false
	}
	for _, c := range bundle.Containers {
		if c.Name == "gateway" {
			return true
		}
	}
	return false
}

func PlanContainer(bundle *GatewayVmRuntimeBundle, container GatewayVmRuntimeContainer, ctx PlanContext, role string) (DockerContainerSpec, error) {
	desktopService := role == "service" && container.Name == GatewayDesktopNodeContainer
	gatewayService := role == "service" && container.Name == "gateway"
	edgeService := role == "service" && container.Name == "gateway-edge"
	x11Gateway := gatewayService && bundle.Desktop != nil && *bundle.Desktop == "x11"

	bound := container
	if x11Gateway {
		bound = withoutShmMount(container)
	}
	mounts, err := volumeSubpathMounts(bundle, &bound, ctx)
	if err != nil {
		return DockerContainerSpec{}, err
	}
	if gatewayService && ctx.DesktopAuth && !x11Gateway {
		mounts = append(mounts, DockerMount{
			Type:     "bind",
			Source:   GatewayMirroredDesktopAuthDir,
			Target:   GatewayHostDesktopAuthDir,
			ReadOnly: true,
		})
	}
	envSlice, err := EnvFor(bundle, &container, ctx)
	if err != nil {
		return DockerContainerSpec{}, err
	}
	binds, err := containerBinds(bundle, &bound, ctx, desktopService, gatewayService, edgeService, x11Gateway)
	if err != nil {
		return DockerContainerSpec{}, err
	}
	logged, err := LoggedLabelsFor(bundle)
	if err != nil {
		return DockerContainerSpec{}, err
	}
	labels, err := containerLabels(bundle, &container, role)
	if err != nil {
		return DockerContainerSpec{}, err
	}

	capDrop := []string{"ALL"}
	secOpts := []string{"no-new-privileges:true"}
	if x11Gateway {
		secOpts = []string{"no-new-privileges:true", "seccomp=unconfined"}
	}
	var shmSize *int64
	if x11Gateway {
		v := x11ShmBytes
		shmSize = &v
	}
	pidMode := ""
	initX11 := role == "init" && bundle.Desktop != nil && *bundle.Desktop == "x11"
	user := GatewayRuntimeUID
	switch {
	case edgeService:
		user = fmt.Sprintf("%d:%d", gatewayRuntimeUID(bundle), EdgeGID)
	case desktopService, x11Gateway, initX11:
		user = DesktopRuntimeUID
	case gatewayService, role == "init":
		user = GatewayRuntimeUID
	}
	hostAliasesKeys := make([]string, 0, len(bundle.HostAliases))
	for host := range bundle.HostAliases {
		hostAliasesKeys = append(hostAliasesKeys, host)
	}
	sort.Strings(hostAliasesKeys)
	extraHosts := make([]string, len(hostAliasesKeys))
	for i, host := range hostAliasesKeys {
		extraHosts[i] = host + ":" + bundle.HostAliases[host]
	}
	restartName := "no"
	if role == "service" {
		restartName = ServiceRestartPolicy
	}
	groupSet := make(map[int]bool)
	if (gatewayService || desktopService) && bundleSharesNonX11Documents(bundle) {
		groupSet[SharedVolumeGID] = true
	}
	for _, m := range bound.Mounts {
		_, gid, _, _ := volumeOwnerIDs(bundle, m.Volume)
		if gid == SharedVolumeGID || gid == SharedThreeWayVolumeGID {
			groupSet[gid] = true
		}
	}
	var groupAdd []string
	if len(groupSet) > 0 {
		gids := make([]int, 0, len(groupSet))
		for gid := range groupSet {
			gids = append(gids, gid)
		}
		sort.Ints(gids)
		groupAdd = make([]string, len(gids))
		for i, gid := range gids {
			groupAdd[i] = strconv.Itoa(gid)
		}
	}

	config := DockerContainerConfig{
		Image:      container.Image,
		User:       user,
		Env:        &envSlice,
		Entrypoint: container.Command,
		Cmd:        container.Args,
		HostConfig: DockerHostConfig{
			NetworkMode:   "host",
			PidMode:       pidMode,
			CapDrop:       &capDrop,
			GroupAdd:      groupAdd,
			SecurityOpt:   &secOpts,
			Binds:         &binds,
			Mounts:        mounts,
			ShmSize:       shmSize,
			ExtraHosts:    &extraHosts,
			RestartPolicy: DockerRestartPolicy{Name: restartName},
			LogConfig: DockerLogConfig{
				Type:   "gcplogs",
				Config: map[string]string{"labels": strings.Join(logged, ",")},
			},
		},
		Labels: labels,
	}
	config.Labels[ContainerSpecLabel] = ContainerSpecVersion(config)
	return DockerContainerSpec{Name: ContainerName(container.Name), Config: config}, nil
}

func SpecVersion(spec DockerContainerSpec) string {
	return spec.Config.Labels[ContainerSpecLabel]
}

func PlanBundle(bundle *GatewayVmRuntimeBundle, ctx PlanContext) (BundlePlan, error) {
	var initSpecObj *DockerContainerSpec
	if bundle.Init != nil {
		spec, err := PlanContainer(bundle, *bundle.Init, ctx, "init")
		if err != nil {
			return BundlePlan{}, err
		}
		initSpecObj = &spec
	}
	initSpec := NoInitSpec
	if initSpecObj != nil {
		initSpec = SpecVersion(*initSpecObj)
	} else if hr := homeRestoreVersion(bundle); hr != "" {
		initSpec = hr
	}
	services := make([]DockerContainerSpec, len(bundle.Containers))
	for i, container := range bundle.Containers {
		svc, err := PlanContainer(bundle, container, ctx, "service")
		if err != nil {
			return BundlePlan{}, err
		}
		svc.Config.Labels[InitSpecLabel] = initSpec
		services[i] = svc
	}
	return BundlePlan{Init: initSpecObj, Services: services}, nil
}

func PlanInitSpec(plan BundlePlan) string {
	if len(plan.Services) == 0 {
		return NoInitSpec
	}
	if v := plan.Services[0].Config.Labels[InitSpecLabel]; v != "" {
		return v
	}
	return NoInitSpec
}

func ImagesToPull(bundle *GatewayVmRuntimeBundle) []string {
	seen := make(map[string]bool)
	var refs []string
	add := func(ref string) {
		if !seen[ref] {
			seen[ref] = true
			refs = append(refs, ref)
		}
	}
	if bundle.Init != nil {
		add(bundle.Init.Image)
	}
	for _, c := range bundle.Containers {
		add(c.Image)
	}
	if bundle.OpenShell != nil && isPullableOpenShellImage(bundle.OpenShell.Image) {
		add(bundle.OpenShell.Image)
	}
	return refs
}

func RunningVersion(inspection *ContainerInspection) string {
	if inspection == nil || inspection.Config == nil {
		return ""
	}
	return inspection.Config.Labels[BundleVersionLabel]
}

func RunningSpec(inspection *ContainerInspection) string {
	if inspection == nil || inspection.Config == nil {
		return ""
	}
	return inspection.Config.Labels[ContainerSpecLabel]
}

func RunningInitSpec(inspection *ContainerInspection) string {
	if inspection == nil || inspection.Config == nil {
		return ""
	}
	return inspection.Config.Labels[InitSpecLabel]
}
