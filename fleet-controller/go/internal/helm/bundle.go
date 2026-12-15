package helm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

type RuntimeBundleInput struct {
	Options                                                          UpsertInstanceOpts
	OwnerUID, BuilderSlug, LeaseID                                   string
	Generation                                                       int
	HomeStorageID, BridgeIP, Desktop, ServiceAccountEmail, ProjectID string
	APIHost, APIPort, CACert                                         string
	Previous                                                         map[string]any
	Serving                                                          bool
	ReadSecret                                                       func(context.Context, string, string) (string, error)
	RenderedAt                                                       int64
}

type vmEnv struct {
	Name      string
	Value     *string
	ValueFrom struct {
		Secret *struct{ Name, Key string } `yaml:"secretKeyRef"`
		Field  *struct {
			Path string `yaml:"fieldPath"`
		} `yaml:"fieldRef"`
	} `yaml:"valueFrom"`
}
type vmContainer struct {
	Name, Image   string
	Command, Args []string
	Env           []vmEnv
	Mounts        []struct {
		Name     string
		Path     string  `yaml:"mountPath"`
		ReadOnly bool    `yaml:"readOnly"`
		SubPath  *string `yaml:"subPath"`
	} `yaml:"volumeMounts"`
}
type vmPod struct {
	Inits      []vmContainer `yaml:"initContainers"`
	Containers []vmContainer
	Volumes    []struct {
		Name      string
		Empty     map[string]any `yaml:"emptyDir"`
		Projected struct {
			Sources []struct {
				Token *struct{ Audience string } `yaml:"serviceAccountToken"`
			}
		}
	}
}

func decodeGatewayDeployment(rendered string) (vmPod, error) {
	dec := yaml.NewDecoder(strings.NewReader(rendered))
	var found *vmPod
	for {
		var manifest struct {
			Kind string
			Spec struct{ Template struct{ Spec vmPod } }
		}
		if err := dec.Decode(&manifest); err == io.EOF {
			break
		} else if err != nil {
			return vmPod{}, errors.New("invalid VM chart")
		}
		if manifest.Kind != "Deployment" {
			continue
		}
		if found != nil {
			return vmPod{}, errors.New("ambiguous VM deployment")
		}
		found = &manifest.Spec.Template.Spec
	}
	if found == nil || len(found.Containers) != 2 || len(found.Inits) > 1 {
		return vmPod{}, errors.New("invalid gateway container roster")
	}
	return *found, nil
}

var runtimeSlug = regexp.MustCompile("^[a-z0-9]+(-[a-z0-9]+)*$")
var storageNumber = regexp.MustCompile("^[0-9]+$")

const bootFingerprintEnv = "OCTOGEE_VM_BOOT_FINGERPRINT"
const desktopDir = "/run/octogee/desktop-node-identity"
const desktopPath = desktopDir + "/identity.json"

func (in RuntimeBundleInput) environment(ctx context.Context, c vmContainer) (map[string]string, error) {
	env := map[string]string{}
	for _, v := range c.Env {
		if v.Name == "" {
			return nil, errors.New("unnamed VM environment variable")
		}
		if v.Value != nil {
			env[v.Name] = *v.Value
			continue
		}
		if ref := v.ValueFrom.Secret; ref != nil {
			allowed := ref.Name == "gateway-auth-token-"+in.Options.GatewayID && (ref.Key == "token" || ref.Key == "agent-store-dsn") ||
				(ref.Name == "octogee-fleet-controller" || ref.Name == "agent-control-router" || ref.Name == "byot-sync-internal") && ref.Key == "public-key"
			if !allowed || in.ReadSecret == nil {
				return nil, fmt.Errorf("VM environment reference refused for %s", v.Name)
			}
			value, err := in.ReadSecret(ctx, ref.Name, ref.Key)
			if err != nil || value == "" {
				return nil, fmt.Errorf("VM environment reference unavailable for %s", v.Name)
			}
			env[v.Name] = value
			continue
		}
		if f := v.ValueFrom.Field; f != nil {
			switch f.Path {
			case "metadata.namespace":
				env[v.Name] = in.Options.Namespace
				continue
			case "metadata.uid":
				env[v.Name] = ""
				continue
			}
		}
		return nil, fmt.Errorf("unsupported VM environment source for %s", v.Name)
	}
	switch c.Name {
	case "gateway", "gateway-edge":
		env["GATEWAY_RUNTIME_KIND"] = "gce-vm"
		env["GATEWAY_COMPUTER_DESKTOP"] = in.Desktop
	}
	if c.Name == "gateway-edge" {
		env["GATEWAY_COMPUTER_CONTROL_URL"] = "http://127.0.0.1:7777"
		env["GATEWAY_COMPUTER_VNC_URL"] = "ws://127.0.0.1:6080"
		env["OCTOGEE_DESKTOP_NODE_IDENTITY_PATH"] = desktopPath
		env["GATEWAY_COMPUTER_SERVICE_ACCOUNT_EMAIL"] = in.ServiceAccountEmail
		env["GATEWAY_COMPUTER_PROJECT_ID"] = in.ProjectID
		env["GATEWAY_COMPUTER_INSTANCE_ID"] = ""
	}
	if in.HomeStorageID != "" {
		env["OCTOGEE_HOME_STORAGE_ID"] = in.HomeStorageID
	}
	return env, nil
}
func vmMount(name, path string, readOnly bool, subPath any) map[string]any {
	return map[string]any{"volume": name, "mountPath": path, "readOnly": readOnly, "subPath": subPath}
}
func keepPinned(container, old map[string]any) {
	current, _ := container["image"].(string)
	prior, _ := old["image"].(string)
	if current == prior || container["name"] != old["name"] {
		return
	}
	image, tag := splitVMImage(current)
	existing, previous := splitVMImage(prior)
	if image == "" || image != existing {
		return
	}
	env, _ := container["env"].(map[string]string)
	before, _ := old["env"].(map[string]any)
	if env["GATEWAY_IMAGE_TAG"] == tag && before["GATEWAY_IMAGE_TAG"] == previous {
		env["GATEWAY_IMAGE_TAG"] = previous
	}
	container["image"] = prior
}
func splitVMImage(image string) (string, string) {
	ref, digest, ok := strings.Cut(image, "@")
	pos := strings.LastIndex(ref, ":")
	if !ok || pos <= strings.LastIndex(ref, "/") || pos <= 0 || !immutableTagDigestRe.MatchString(image[pos+1:]) {
		return "", ""
	}
	return ref[:pos] + "@" + digest, image[pos+1:]
}
func RenderRuntimeBundle(ctx context.Context, in RuntimeBundleInput, rendered string) (map[string]any, error) {
	o := in.Options
	if o.GatewayID == "" || o.Namespace == "" || in.OwnerUID == "" || !runtimeSlug.MatchString(in.BuilderSlug) || in.LeaseID == "" || in.Generation < 1 ||
		in.APIHost == "" || in.APIPort == "" || in.CACert == "" || in.BridgeIP == "" || in.ServiceAccountEmail == "" || in.ProjectID == "" || in.RenderedAt <= 0 ||
		in.Desktop != "omarchy" && in.Desktop != "x11" || in.HomeStorageID != "" && !storageNumber.MatchString(in.HomeStorageID) || !immutableTagDigestRe.MatchString(o.ImageTag) || !immutableTagDigestRe.MatchString(o.GatewayEdgeImageTag) {
		return nil, errors.New("invalid VM deployment identity")
	}
	pod, err := decodeGatewayDeployment(rendered)
	if err != nil {
		return nil, err
	}
	volumes := []map[string]any{}
	names := map[string]bool{}
	for _, v := range pod.Volumes {
		if v.Name == "" || names[v.Name] {
			return nil, errors.New("ambiguous gateway volume")
		}
		names[v.Name] = true
		item := map[string]any{"name": v.Name}
		if v.Empty != nil {
			item["kind"] = "emptyDir"
			if v.Name == "builder-cache" || v.Name == "project-materializations" {
				item["kind"] = "ephemeral"
			}
		} else {
			for _, source := range v.Projected.Sources {
				if source.Token == nil {
					continue
				}
				if source.Token.Audience == "" {
					item["kind"] = "kubernetesApi"
				} else {
					item["kind"] = "identityToken"
					item["audience"] = source.Token.Audience
				}
				break
			}
		}
		if item["kind"] == nil {
			return nil, fmt.Errorf("unsupported VM volume %s", v.Name)
		}
		volumes = append(volumes, item)
	}
	previous := map[string]map[string]any{}
	if in.Previous != nil {
		identity, _ := in.Previous["builderIdentity"].(map[string]any)
		if in.Previous["gatewayId"] != o.GatewayID || identity["ownerUid"] != in.OwnerUID || identity["builderSlug"] != in.BuilderSlug || in.Previous["homeRestoreCheckpoint"] != nil {
			return nil, errors.New("prior VM bundle is under different ownership or recovery")
		}
		rows, _ := in.Previous["containers"].([]any)
		for _, v := range append(rows[:len(rows):len(rows)], in.Previous["init"]) {
			item, _ := v.(map[string]any)
			name, _ := item["name"].(string)
			previous[name] = item
		}
	}
	gateway := o.ImageRepository + ":" + o.ImageTag
	edge := o.GatewayEdgeImageRepository + ":" + o.GatewayEdgeImageTag
	render := func(c vmContainer, isInit bool) (map[string]any, error) {
		want := gateway
		if c.Name == "gateway-edge" && !isInit {
			want = edge
		}
		if c.Image != want || c.Name == "" {
			return nil, errors.New("unexpected VM container image")
		}
		env, err := in.environment(ctx, c)
		if err != nil {
			return nil, err
		}
		mounts := []map[string]any{}
		var projects map[string]any
		for _, m := range c.Mounts {
			if !names[m.Name] {
				return nil, errors.New("VM mount has no matching volume")
			}
			mounts = append(mounts, vmMount(m.Name, m.Path, m.ReadOnly, m.SubPath))
			if !isInit && m.Name == "project-materializations" && m.Path == "/work/materialized" && m.SubPath != nil && *m.SubPath == "projects" {
				projects = vmMount(m.Name, "/home/node/.openclaw/customers/"+in.BuilderSlug+"/projects", m.ReadOnly, "projects")
			}
		}
		if c.Name == "gateway-edge" && in.Desktop == "omarchy" {
			mounts = append(mounts, vmMount("desktop-node-identity", desktopDir, true, nil))
		}
		if projects != nil {
			mounts = append(mounts, projects)
		}
		item := map[string]any{"name": c.Name, "image": c.Image, "env": env, "command": c.Command, "args": c.Args, "mounts": mounts}
		keepPinned(item, previous[c.Name])
		return item, nil
	}
	var init map[string]any
	if len(pod.Inits) == 1 {
		init, err = render(pod.Inits[0], true)
		if err != nil {
			return nil, err
		}
	}
	containers := []map[string]any{}
	required := map[string]bool{"gateway": true, "gateway-edge": true}
	var gatewayEnv map[string]string
	for _, c := range pod.Containers {
		if !required[c.Name] {
			return nil, errors.New("unexpected VM container")
		}
		delete(required, c.Name)
		item, err := render(c, false)
		if err != nil {
			return nil, err
		}
		if c.Name == "gateway" {
			gatewayEnv = item["env"].(map[string]string)
			if _, ok := gatewayEnv[bootFingerprintEnv]; ok {
				return nil, errors.New("reserved VM boot fingerprint")
			}
		}
		containers = append(containers, item)
	}
	if in.Desktop == "omarchy" {
		token := gatewayEnv["OPENCLAW_GATEWAY_TOKEN"]
		if token == "" || names["desktop-node-state"] || names["desktop-node-identity"] {
			return nil, errors.New("invalid desktop runtime")
		}
		for _, name := range []string{"desktop-node-state", "desktop-node-identity"} {
			volumes = append(volumes, map[string]any{"name": name, "kind": "emptyDir"})
		}
		env := map[string]string{"OPENCLAW_GATEWAY_PASSWORD": token, "OCTOGEE_DESKTOP_NODE_NAME": "octogee-desktop", "OCTOGEE_DESKTOP_NODE_IDENTITY_PATH": desktopPath, "XDG_RUNTIME_DIR": "/run/user/1000"}
		if in.HomeStorageID != "" {
			env["OCTOGEE_HOME_STORAGE_ID"] = in.HomeStorageID
		}
		node := map[string]any{"name": "desktop-node", "image": gateway, "command": []string{"/usr/local/bin/octogee-desktop-node"}, "args": nil, "env": env, "mounts": []map[string]any{vmMount("desktop-node-state", "/home/node/.openclaw", false, nil), vmMount("desktop-node-identity", desktopDir, false, nil)}}
		keepPinned(node, previous["desktop-node"])
		containers = append(containers, node)
	}
	aliases := map[string]string{}
	for _, svc := range []string{"octogee-api", "mattermost", "octogee-gitea-http", "octogee-gitea-ssh", "llm-broker", "octogee-npm-cache-proxy"} {
		aliases[svc+"."+o.Namespace+".svc.cluster.local"] = in.BridgeIP
	}
	bundle := map[string]any{"gatewayId": o.GatewayID, "namespace": o.Namespace, "imageRepository": o.ImageRepository, "imageTag": o.ImageTag, "desktop": in.Desktop,
		"builderIdentity": map[string]any{"ownerUid": in.OwnerUID, "builderSlug": in.BuilderSlug, "leaseId": in.LeaseID, "generation": in.Generation},
		"init":            init, "containers": containers, "volumes": volumes, "hostAliases": aliases, "kubernetes": map[string]string{"apiHost": in.APIHost, "apiPort": in.APIPort, "caCert": in.CACert}}
	// The VM agent hashes each service spec independently. Its recovery
	// probe reads the bundle label on the gateway, which would otherwise
	// stay stale on reallocation or an edge-only prewarm. Bind just the
	// gateway to the pinned boot inputs, before adding version or time.
	var stamp string
	if in.Serving {
		// Keep an active gateway (including legacy guests with no stamp)
		// running through unrelated service updates.
		before, _ := previous["gateway"]["env"].(map[string]any)
		stamp, _ = before[bootFingerprintEnv].(string)
	} else {
		stamp = CanonicalFingerprint(bundle)
	}
	if stamp != "" {
		gatewayEnv[bootFingerprintEnv] = stamp
	}
	raw, err := json.Marshal(bundle)
	if err != nil {
		return nil, err
	}
	var normalized map[string]any
	if err = json.Unmarshal(raw, &normalized); err != nil {
		return nil, err
	}
	normalized["version"] = CanonicalFingerprint(normalized)[:16]
	normalized["renderedAt"] = in.RenderedAt
	return normalized, nil
}
