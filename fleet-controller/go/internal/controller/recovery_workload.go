package controller

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/octogee-ai/octogee-cloud/core/go/sourcerecovery"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"time"
)

type recoveryMap = map[string]any

//go:embed recovery/discover.cjs
var discoveryDriver string

//go:embed recovery/management.cjs
var managementDriver string

var bootIdentity = regexp.MustCompile("^[A-Za-z0-9_-]{1,128}$")

type recoveryWorkload struct {
	pod, rs, dep kube.K8sObject
}

func (w recoveryWorkload) identity() recoveryMap {
	return recoveryMap{"deploymentName": w.dep.Metadata.Name, "deploymentUid": w.dep.Metadata.UID, "replicaSetName": w.rs.Metadata.Name, "replicaSetUid": w.rs.Metadata.UID}
}

func controllingOwner(obj kube.K8sObject, kind string) (kube.OwnerReference, error) {
	for _, owner := range obj.Metadata.OwnerReferences {
		if owner.Controller != nil && *owner.Controller && owner.Kind == kind && owner.UID != "" && owner.Name != "" {
			return owner, nil
		}
	}
	return kube.OwnerReference{}, sourcerecovery.ErrConflict
}

func (r *sourceRepair) namespace(ctx context.Context) (string, error) {
	if ns := strings.TrimSpace(r.ns); ns != "" {
		return ns, nil
	}
	if ns := strings.TrimSpace(r.pod.Namespace); ns != "" {
		r.ns = ns
		return ns, nil
	}
	if r.d == nil {
		return "", sourcerecovery.ErrConflict
	}
	ns, err := r.d.resolveGatewayNamespaceForMove(ctx, r.gw)
	if err != nil {
		return "", err
	}
	if ns == "" {
		ns = r.d.gatewayNS()
	}
	r.ns = ns
	return ns, nil
}

func (r *sourceRepair) workload(ctx context.Context) (w recoveryWorkload, err error) {
	var items []kube.K8sObject
	ns := strings.TrimSpace(r.ns)
	if ns != "" {
		list, listErr := r.d.k8s.ListResources(ctx, "v1", "Pod", ns, "app=octogee-gateway,gateway-id="+r.gw)
		if listErr != nil {
			return w, listErr
		}
		items = list.Items
	} else {
		items, ns, err = r.d.gatewayPodsAcrossNamespaces(ctx, r.gw)
		if err != nil {
			return
		}
		if len(items) == 1 {
			r.ns = ns
		}
	}
	if len(items) != 1 {
		return w, sourcerecovery.ErrConflict
	}
	w.pod = items[0]
	meta := w.pod.Metadata
	if meta.Labels["gateway-id"] != r.gw || meta.UID == "" || meta.Namespace != ns || meta.DeletionTimestamp != "" || meta.Name == "" || meta.ResourceVersion == "" {
		return w, sourcerecovery.ErrConflict
	}
	load := func(kind, name string, out *kube.K8sObject) error {
		path, e := kube.ResourcePath("apps/v1", kind, ns, name)
		if e != nil {
			return e
		}
		found, e := r.d.k8s.Get(ctx, path, out)
		if e != nil {
			return e
		}
		m := out.Metadata
		if !found || m.UID == "" || m.Name != name || m.Namespace != ns || m.DeletionTimestamp != "" || m.ResourceVersion == "" || number(out.Spec["replicas"]) != 1 {
			return sourcerecovery.ErrConflict
		}
		return nil
	}
	owner, err := controllingOwner(w.pod, "ReplicaSet")
	if err != nil {
		return
	}
	if err = load("ReplicaSet", owner.Name, &w.rs); err != nil {
		return
	}
	if owner.UID != w.rs.Metadata.UID {
		return w, sourcerecovery.ErrConflict
	}
	dep, err := controllingOwner(w.rs, "Deployment")
	if err != nil {
		return
	}
	if err = load("Deployment", "octogee-gateway-"+r.gw, &w.dep); err != nil {
		return
	}
	strategy := nestedMap(w.dep.Spec, "strategy")
	roll := nestedMap(strategy, "rollingUpdate")
	if dep.UID != w.dep.Metadata.UID || dep.Name != w.dep.Metadata.Name || strategy["type"] != "RollingUpdate" || number(roll["maxSurge"]) != 1 || !sourcerecovery.Same(roll["maxUnavailable"], 0) {
		return w, sourcerecovery.ErrConflict
	}
	return w, nil
}

func installedRecoveryPodImages(gw string, pod kube.K8sObject, expected recoveryMap) (string, error) {
	meta := pod.Metadata
	if meta.UID == "" || meta.Name == "" || meta.Labels["gateway-id"] != gw || meta.DeletionTimestamp != "" || pod.Status["phase"] != "Running" {
		return "", sourcerecovery.ErrConflict
	}
	specImages, _, err := recoveryContainers(pod, false)
	if err != nil {
		return "", err
	}
	rows, _ := pod.Status["containerStatuses"].([]any)
	statusImages := recoveryMap{}
	for _, v := range rows {
		c, _ := v.(recoveryMap)
		name := textField(c, "name")
		if name != "gateway" && name != "gateway-edge" {
			continue
		}
		if statusImages[name] != nil {
			return "", sourcerecovery.ErrConflict
		}
		imageID := textField(c, "imageID")
		if imageID == "" {
			return "", sourcerecovery.ErrConflict
		}
		statusImages[name] = imageID
	}
	for _, name := range []string{"gateway", "gateway-edge"} {
		want := textField(expected, name)
		spec := textField(specImages, name)
		got := textField(statusImages, name)
		if want == "" || spec != want || surge.ImmutableImage(spec) == "" || surge.ImmutableImage(spec) != surge.ImmutableImage(got) {
			return "", sourcerecovery.ErrConflict
		}
	}
	return textField(statusImages, "gateway"), nil
}

func waitingForRecoveryImages(gw string, pod kube.K8sObject, original, expected recoveryMap) bool {
	meta := pod.Metadata
	if meta.UID == "" || meta.Name == "" || meta.Labels["gateway-id"] != gw || meta.DeletionTimestamp != "" || pod.Status["phase"] != "Running" {
		return false
	}
	specImages, _, err := recoveryContainers(pod, false)
	if err != nil {
		return false
	}
	for _, name := range []string{"gateway", "gateway-edge"} {
		want := textField(expected, name)
		if want == "" || textField(specImages, name) != want || surge.ImmutableImage(want) == "" {
			return false
		}
	}
	rows, _ := pod.Status["containerStatuses"].([]any)
	seen := recoveryMap{}
	for _, v := range rows {
		c, _ := v.(recoveryMap)
		name := textField(c, "name")
		if name != "gateway" && name != "gateway-edge" {
			continue
		}
		if seen[name] != nil {
			return false
		}
		seen[name] = true
		imageID := textField(c, "imageID")
		if imageID == "" {
			continue
		}
		got := surge.ImmutableImage(imageID)
		want := surge.ImmutableImage(textField(expected, name))
		orig := surge.ImmutableImage(textField(original, name))
		if got == "" || (got != want && (orig == "" || got != orig)) {
			return false
		}
	}
	return true
}

func recoveryContainers(obj kube.K8sObject, template bool) (recoveryMap, []any, error) {
	spec := obj.Spec
	if template {
		spec = nestedMap(nestedMap(spec, "template"), "spec")
	}
	rows, _ := spec["containers"].([]any)
	images := recoveryMap{}
	for _, v := range rows {
		c, _ := v.(recoveryMap)
		name := textField(c, "name")
		image := textField(c, "image")
		if (name != "gateway" && name != "gateway-edge") || image == "" || images[name] != nil {
			return nil, nil, sourcerecovery.ErrConflict
		}
		images[name] = image
	}
	if len(images) != 2 {
		return nil, nil, sourcerecovery.ErrConflict
	}
	return images, rows, nil
}

func recoveryPatch(obj kube.K8sObject, template bool, original, images recoveryMap) ([]recoveryMap, error) {
	current, rows, e := recoveryContainers(obj, template)
	if e != nil {
		return nil, e
	}
	var patch []recoveryMap
	prefix := "/spec/containers"
	if template {
		prefix = "/spec/template/spec/containers"
	}
	for i, v := range rows {
		name := textField(v.(recoveryMap), "name")
		next, ok := images[name].(string)
		if !ok || next == "" || current[name] != original[name] && current[name] != next {
			return nil, sourcerecovery.ErrConflict
		}
		if current[name] != next {
			path := fmt.Sprintf("%s/%d/image", prefix, i)
			patch = append(patch, recoveryMap{"op": "test", "path": path, "value": current[name]}, recoveryMap{"op": "replace", "path": path, "value": next})
		}
	}
	return patch, nil
}

func (r *sourceRepair) patch(ctx context.Context, kind string, obj kube.K8sObject, changes []recoveryMap) error {
	if err := r.check(ctx); err != nil {
		return err
	}
	if err := r.patchObject(ctx, kind, obj, changes); err != nil {
		return err
	}
	return r.check(ctx)
}
func (r *sourceRepair) patchObject(ctx context.Context, kind string, obj kube.K8sObject, changes []recoveryMap) error {
	tests := []recoveryMap{{"op": "test", "path": "/metadata/uid", "value": obj.Metadata.UID}, {"op": "test", "path": "/metadata/resourceVersion", "value": obj.Metadata.ResourceVersion}}
	data, err := json.Marshal(append(tests, changes...))
	if err != nil {
		return err
	}
	ns := valueOr(r.ns, valueOr(obj.Metadata.Namespace, r.d.gatewayNS()))
	_, _, err = r.run.Run(ctx, "kubectl", "-n", ns, "patch", kind, obj.Metadata.Name, "--type=json", "-p", string(data), "-o", "name")
	if err != nil {
		return errors.New("Shared workload patch not acknowledged")
	}
	return nil
}

func (r *sourceRepair) pin(ctx context.Context, w recoveryWorkload, original recoveryMap) (bool, error) {
	var changes [3][]recoveryMap
	items := []kube.K8sObject{w.rs, w.dep, w.pod}
	for i, obj := range items {
		p, e := recoveryPatch(obj, i < 2, original, r.images)
		if e != nil {
			return false, e
		}
		changes[i] = p
	}
	if w.dep.Spec["paused"] != true {
		return false, r.patch(ctx, "deployment", w.dep, []recoveryMap{{"op": "add", "path": "/spec/paused", "value": true}})
	}
	for i, kind := range []string{"replicaset", "deployment", "pod"} {
		if len(changes[i]) > 0 {
			return false, r.patch(ctx, kind, items[i], changes[i])
		}
	}
	return true, nil
}

func (r *sourceRepair) probe(ctx context.Context, health bool) (recoveryMap, error) {
	ctx, cancel := context.WithTimeout(ctx, 50*time.Second)
	defer cancel()
	script := managementDriver
	if !health {
		data, e := json.Marshal(recoveryMap{"podUid": r.pod.UID, "stores": r.input["postgresAgentStores"]})
		if e != nil {
			return nil, e
		}
		script = discoveryDriver + "\nprocess.stdout.write(JSON.stringify(module.exports(" + string(data) + ")));\n"
	}
	ns, e := r.namespace(ctx)
	if e != nil {
		return nil, e
	}
	cmd := exec.CommandContext(ctx, "kubectl", "-n", ns, "exec", r.pod.Name, "-c", "gateway", "-i", "--", "node", "--input-type=commonjs", "-", r.op.ID)
	cmd.Stdin = strings.NewReader(script)
	data, e := cmd.Output()
	if e != nil {
		return nil, errors.New("shared source probe unavailable")
	}
	var proof recoveryMap
	if json.Unmarshal(data, &proof) != nil || number(proof["version"]) != 1 {
		return nil, sourcerecovery.ErrConflict
	}
	if health {
		if len(proof) != 4 || proof["attemptId"] != r.op.ID || proof["health"] != true || !bootIdentity.MatchString(textField(proof, "bootId")) {
			return nil, sourcerecovery.ErrConflict
		}
	} else {
		var ids []string
		for _, s := range r.authority.Stores {
			ids = append(ids, textField(s, "agentId"))
		}
		if len(proof) != 3 || proof["podUid"] != r.pod.UID {
			return nil, sourcerecovery.ErrConflict
		}
		if proof["refusal"] == "unexpected-agent-directory" {
			return nil, errUnregisteredAgent
		}
		if !sourcerecovery.Same(proof["agentIds"], ids) {
			ids = append(ids, "octogee-unmatched-route")
			slices.Sort(ids)
			if !sourcerecovery.Same(proof["agentIds"], ids) {
				return nil, sourcerecovery.ErrConflict
			}
		}
	}
	return proof, nil
}
