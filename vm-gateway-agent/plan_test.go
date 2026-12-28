package main

import (
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func TestPlanBundle(t *testing.T) {
	ctx := PlanContext{StateRoot: "/srv/octogee", InstanceID: "4242", DesktopAuth: true}

	t.Run("new project working set after home migration", func(t *testing.T) {
		b := bundleFixture()
		b.Volumes = append(b.Volumes, GatewayVmRuntimeVolume{Name: "project-materializations", Kind: "ephemeral"})
		b.Containers[0].Mounts = append(b.Containers[0].Mounts, GatewayVmRuntimeMount{Volume: "project-materializations", MountPath: "/work/materialized"})
		findBind := func() string {
			p, err := PlanBundle(b, ctx)
			if err != nil {
				t.Fatal(err)
			}
			for _, bind := range *p.Services[0].Config.HostConfig.Binds {
				if strings.HasSuffix(bind, ":/work/materialized") {
					return bind
				}
			}
			return ""
		}
		orig := findBind()
		b.Containers[0].Env["OCTOGEE_HOME_STORAGE_ID"] = "100"
		first := findBind()
		b.Containers[0].Env["OCTOGEE_HOME_STORAGE_ID"] = "200"
		second := findBind()
		if orig == first || first == second {
			t.Fatalf("expected distinct scratch bindings: %q %q %q", orig, first, second)
		}
	})

	t.Run("maps pod contract onto host-network containers", func(t *testing.T) {
		plan, err := PlanBundle(bundleFixture(), ctx)
		if err != nil {
			t.Fatal(err)
		}
		if plan.Init == nil || plan.Init.Name != "octogee-fix-perms" {
			t.Fatalf("unexpected init: %+v", plan.Init)
		}
		if plan.Init.Config.User != "999:999" || plan.Init.Config.HostConfig.RestartPolicy.Name != "no" {
			t.Fatalf("unexpected init config: %+v", plan.Init.Config)
		}
		gw := plan.Services[0]
		if gw.Name != "octogee-gateway" || gw.Config.User != "999:999" || gw.Config.Entrypoint != nil {
			t.Fatalf("unexpected gateway: %+v", gw)
		}
		wantBinds := []string{
			"/srv/octogee/volumes/data:/home/node",
			"/srv/octogee/volumes/secret-resolver/secret-resolver.mjs:/octogee/scripts/secret-resolver.mjs:ro",
			"/srv/octogee/tokens/gateway-broker-sa-token:/var/run/secrets/octogee-gateway-broker:ro",
			"/home/octo/Documents:/home/octo/Documents",
			"/srv/octogee/gateway-openclaw-vnc:/run/octogee-desktop-vnc:ro",
		}
		if !reflect.DeepEqual(*gw.Config.HostConfig.Binds, wantBinds) {
			t.Fatalf("binds = %v, want %v", *gw.Config.HostConfig.Binds, wantBinds)
		}
		if !reflect.DeepEqual(*gw.Config.HostConfig.ExtraHosts, []string{"octogee-api.shared-demo.svc.cluster.local:10.128.9.9"}) {
			t.Fatalf("extraHosts = %v", *gw.Config.HostConfig.ExtraHosts)
		}
		specRe := regexp.MustCompile(`^[0-9a-f]{16}$`)
		if !specRe.MatchString(gw.Config.Labels[ContainerSpecLabel]) || !specRe.MatchString(gw.Config.Labels[InitSpecLabel]) {
			t.Fatalf("bad spec labels: %v", gw.Config.Labels)
		}
		edge := plan.Services[1]
		if edge.Name != "octogee-gateway-edge" || edge.Config.User != "999:998" {
			t.Fatalf("unexpected gateway-edge: %+v", edge)
		}
		hasK8s := false
		for _, e := range *edge.Config.Env {
			if e == "KUBERNETES_SERVICE_HOST=10.128.0.2" {
				hasK8s = true
			}
		}
		if !hasK8s || edge.Config.HostConfig.RestartPolicy.Name != "on-failure" {
			t.Fatalf("unexpected edge: %+v", edge)
		}
		edgeBinds := strings.Join(*edge.Config.HostConfig.Binds, ",")
		if !strings.Contains(edgeBinds, "/srv/octogee/edge-desktop-control:/var/run/secrets/octogee-desktop-control:ro") {
			t.Fatalf("edge missing desktop control secret bind: %s", edgeBinds)
		}
	})

	t.Run("subPath mounts and validation", func(t *testing.T) {
		b := bundleFixture()
		b.Volumes = append(b.Volumes, GatewayVmRuntimeVolume{Name: "project-materializations", Kind: "ephemeral"})
		sub := "projects"
		b.Containers[0].Mounts = append(b.Containers[0].Mounts,
			GatewayVmRuntimeMount{Volume: "project-materializations", MountPath: "/work/materialized", SubPath: &sub},
			GatewayVmRuntimeMount{Volume: "project-materializations", MountPath: "/home/node/.openclaw/customers/alice/projects", SubPath: &sub},
		)
		plan, err := PlanBundle(b, ctx)
		if err != nil {
			t.Fatal(err)
		}
		var volMounts []DockerMount
		for _, m := range plan.Services[0].Config.HostConfig.Mounts {
			if m.Type == "volume" {
				volMounts = append(volMounts, m)
			}
		}
		if len(volMounts) != 2 || volMounts[0].VolumeOptions.Subpath != "projects" || !volMounts[0].VolumeOptions.NoCopy {
			t.Fatalf("unexpected volMounts: %+v", volMounts)
		}
		badSub := "../home"
		b.Containers[0].Mounts[len(b.Containers[0].Mounts)-1].SubPath = &badSub
		if _, err := PlanBundle(b, ctx); err == nil || !strings.Contains(err.Error(), "subPath") {
			t.Fatalf("expected subPath error, got %v", err)
		}
	})

	t.Run("user identity logging and conflicts", func(t *testing.T) {
		b := homeBundleFixture()
		plan, err := PlanBundle(b, ctx)
		if err != nil {
			t.Fatal(err)
		}
		if plan.Init.Config.Labels[UserSlugLabel] != "bob" || !strings.Contains(plan.Services[0].Config.HostConfig.LogConfig.Config["labels"], UserSlugLabel) {
			t.Fatal("expected user slug label")
		}
		b2 := bundleFixture()
		b2.BuilderIdentity = &RuntimeUserIdentity{OwnerUID: "uid-alice", BuilderSlug: "alice"}
		plan2, _ := PlanBundle(b2, ctx)
		if SpecVersion(plan.Services[1]) == SpecVersion(plan2.Services[1]) {
			t.Fatal("sidecar spec should change when user identity changes")
		}

		older := bundleFixture()
		for i := range older.Containers {
			older.Containers[i].Env["GATEWAY_BUILDER_SLUG"] = "alice"
			older.Containers[i].Env["GATEWAY_OWNER_UID"] = "uid-alice"
		}
		olderPlan, err := PlanBundle(older, ctx)
		if err != nil || olderPlan.Services[0].Config.Labels[UserSlugLabel] != "alice" {
			t.Fatalf("older platform env identity failed: %v", err)
		}
		older.Containers[1].Env["GATEWAY_BUILDER_SLUG"] = "bob"
		if _, err := PlanBundle(older, ctx); err == nil || !strings.Contains(err.Error(), "conflicting") {
			t.Fatalf("expected conflicting error, got %v", err)
		}
	})

	t.Run("x11 vs omarchy desktop", func(t *testing.T) {
		withShm := func(desktop *string) BundlePlan {
			b := bundleFixture()
			b.Desktop = desktop
			b.Volumes = append(b.Volumes, GatewayVmRuntimeVolume{Name: "desktop-shm", Kind: "emptyDir"})
			b.Containers[0].Mounts = append(b.Containers[0].Mounts, GatewayVmRuntimeMount{Volume: "desktop-shm", MountPath: "/dev/shm"})
			p, err := PlanBundle(b, ctx)
			if err != nil {
				t.Fatal(err)
			}
			return p
		}
		x11 := withShm(strPtr("x11"))
		if x11.Services[0].Config.User != "1000:1000" || x11.Init.Config.User != "1000:1000" || x11.Services[1].Config.User != "1000:998" {
			t.Fatalf("expected x11 gateway/init 1000:1000 and edge 1000:998, got gw=%s init=%s edge=%s", x11.Services[0].Config.User, x11.Init.Config.User, x11.Services[1].Config.User)
		}
		gw := x11.Services[0].Config.HostConfig
		if gw.ShmSize == nil || *gw.ShmSize != 256*1024*1024 {
			t.Fatalf("expected 256MiB ShmSize, got %v", gw.ShmSize)
		}
		if !reflect.DeepEqual(*gw.SecurityOpt, []string{"no-new-privileges:true", "seccomp=unconfined"}) {
			t.Fatalf("unexpected x11 secopt: %v", *gw.SecurityOpt)
		}
		bindsStr := strings.Join(*gw.Binds, ",")
		if !strings.Contains(bindsStr, "/srv/octogee/desktop-home:/home/octo") || strings.Contains(bindsStr, ":/dev/shm") {
			t.Fatalf("unexpected x11 binds: %s", bindsStr)
		}
		om := withShm(strPtr("omarchy")).Services[0].Config.HostConfig
		if om.ShmSize != nil || !strings.Contains(strings.Join(*om.Binds, ","), "/srv/octogee/volumes/desktop-shm:/dev/shm") {
			t.Fatalf("unexpected omarchy hostconfig: %+v", om)
		}
	})

	t.Run("desktop-node and desktop auth", func(t *testing.T) {
		b := bundleFixture()
		cmd := []string{"/usr/local/bin/octogee-desktop-node"}
		b.Containers = append(b.Containers, GatewayVmRuntimeContainer{
			Name:    "desktop-node",
			Image:   b.Containers[0].Image,
			Env:     map[string]string{"XDG_RUNTIME_DIR": "/run/user/1000"},
			Command: &cmd,
			Mounts:  []GatewayVmRuntimeMount{{Volume: "desktop-node-state", MountPath: "/home/node/.openclaw"}},
		})
		b.Volumes = append(b.Volumes, GatewayVmRuntimeVolume{Name: "desktop-node-state", Kind: "emptyDir"})
		p, err := PlanBundle(b, ctx)
		if err != nil {
			t.Fatal(err)
		}
		if p.Services[2].Name != "octogee-desktop-node" || p.Services[2].Config.User != "1000:1000" || p.Services[2].Config.HostConfig.PidMode != "" {
			t.Fatalf("unexpected desktop-node (must run as 1000:1000 without host PidMode): %+v", p.Services[2])
		}
		// Non-X11 gateway and desktop-node both join SharedVolumeGID (1999) for shared Documents; gateway-edge does not.
		if !reflect.DeepEqual(p.Services[0].Config.HostConfig.GroupAdd, []string{"1999"}) {
			t.Fatalf("gateway GroupAdd = %v, want [1999]", p.Services[0].Config.HostConfig.GroupAdd)
		}
		if !reflect.DeepEqual(p.Services[2].Config.HostConfig.GroupAdd, []string{"1999"}) {
			t.Fatalf("desktop-node GroupAdd = %v, want [1999]", p.Services[2].Config.HostConfig.GroupAdd)
		}
		if len(p.Services[1].Config.HostConfig.GroupAdd) != 0 {
			t.Fatalf("expected gateway-edge GroupAdd empty without 3-way shared volume, got %v", p.Services[1].Config.HostConfig.GroupAdd)
		}
		// X11 bundles keep Documents single-owner 1000:1000 and omit SharedVolumeGID from GroupAdd.
		bX11 := bundleFixture()
		bX11.Desktop = strPtr("x11")
		bX11.Containers = append(bX11.Containers, GatewayVmRuntimeContainer{
			Name:    GatewayDesktopNodeContainer,
			Image:   bX11.Containers[0].Image,
			Env:     map[string]string{},
			Command: &cmd,
		})
		pX11, err := PlanBundle(bX11, ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, svc := range pX11.Services {
			if len(svc.Config.HostConfig.GroupAdd) != 0 {
				t.Fatalf("x11 %s GroupAdd = %v, want empty", svc.Name, svc.Config.HostConfig.GroupAdd)
			}
		}
		// Sharing a volume across all three distinct non-X11 identities attaches
		// SharedThreeWayVolumeGID (1998) to all three participants, while keeping
		// SharedVolumeGID (1999, Documents) exclusively on gateway and desktop-node.
		bShared := bundleFixture()
		bShared.Volumes = append(bShared.Volumes, GatewayVmRuntimeVolume{Name: "tri-shared", Kind: "emptyDir"})
		bShared.Containers[0].Mounts = append(bShared.Containers[0].Mounts, GatewayVmRuntimeMount{Volume: "tri-shared", MountPath: "/tri"})
		bShared.Containers[1].Mounts = append(bShared.Containers[1].Mounts, GatewayVmRuntimeMount{Volume: "tri-shared", MountPath: "/tri"})
		bShared.Containers = append(bShared.Containers, GatewayVmRuntimeContainer{
			Name:    GatewayDesktopNodeContainer,
			Image:   bShared.Containers[0].Image,
			Env:     map[string]string{},
			Command: &cmd,
			Mounts:  []GatewayVmRuntimeMount{{Volume: "tri-shared", MountPath: "/tri"}},
		})
		pShared, err := PlanBundle(bShared, ctx)
		if err != nil {
			t.Fatal(err)
		}
		wantGroups := map[string][]string{
			"octogee-gateway":      {"1998", "1999"},
			"octogee-gateway-edge": {"1998"},
			"octogee-desktop-node": {"1998", "1999"},
		}
		for _, svc := range pShared.Services {
			if !reflect.DeepEqual(svc.Config.HostConfig.GroupAdd, wantGroups[svc.Name]) {
				t.Fatalf("%s GroupAdd = %v, want %v", svc.Name, svc.Config.HostConfig.GroupAdd, wantGroups[svc.Name])
			}
		}
		if p.Services[0].Config.HostConfig.PidMode != "" {
			t.Fatalf("unexpected gateway pidMode: %+v", p.Services[0].Config.HostConfig)
		}
		mountsAuth := func(spec DockerContainerSpec) bool {
			return slices.ContainsFunc(*spec.Config.HostConfig.Binds, func(bind string) bool { return strings.Contains(bind, ":"+GatewayHostDesktopAuthDir+":") })
		}
		if !mountsAuth(p.Services[0]) {
			t.Fatalf("gateway has no desktop auth: %v", *p.Services[0].Config.HostConfig.Binds)
		}
		noAuth, err := PlanBundle(bundleFixture(), PlanContext{StateRoot: ctx.StateRoot, InstanceID: ctx.InstanceID, DesktopAuth: false})
		if err != nil || mountsAuth(noAuth.Services[0]) {
			t.Fatalf("expected no desktop auth mount when desktopAuth=false")
		}
		if SpecVersion(noAuth.Services[0]) == SpecVersion(p.Services[0]) {
			t.Fatal("spec should differ when desktopAuth changes")
		}
	})

	t.Run("imagesToPull, running helpers, and spec invariance across bundle version", func(t *testing.T) {
		imgs := ImagesToPull(bundleFixture())
		if !reflect.DeepEqual(imgs, []string{
			"us-central1-docker.pkg.dev/octogee/octogee/gateway:main.abc",
			"us-central1-docker.pkg.dev/octogee/octogee/gateway-edge:main.abc",
		}) {
			t.Fatalf("imgs = %v", imgs)
		}
		p1, _ := PlanBundle(bundleFixture(), ctx)
		b2 := bundleFixture()
		b2.Version = "v2"
		p2, _ := PlanBundle(b2, ctx)
		if SpecVersion(p1.Services[0]) != SpecVersion(p2.Services[0]) {
			t.Fatal("container spec should not depend on bundle version")
		}
		noInit := bundleFixture()
		noInit.Init = nil
		pNoInit, _ := PlanBundle(noInit, ctx)
		if PlanInitSpec(pNoInit) != "none" {
			t.Fatalf("expected none, got %s", PlanInitSpec(pNoInit))
		}
	})
}
