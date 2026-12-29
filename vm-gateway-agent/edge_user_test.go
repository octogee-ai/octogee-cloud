package main

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
)

// builderWithEdgeFolders adds what the edge alone uses and a token it reads.
func builderWithEdgeFolders() *GatewayVmRuntimeBundle {
	b := builderWithDesktop("omarchy")
	b.Volumes = append(b.Volumes,
		GatewayVmRuntimeVolume{Name: "tmp", Kind: "emptyDir"},
		GatewayVmRuntimeVolume{Name: "octogee-api-sa-token", Kind: "identityToken", Audience: "octogee-api"},
	)
	b.Containers[1].Mounts = append(b.Containers[1].Mounts,
		GatewayVmRuntimeMount{Volume: "tmp", MountPath: "/tmp"},
		GatewayVmRuntimeMount{Volume: "octogee-api-sa-token", MountPath: "/var/run/secrets/octogee-api", ReadOnly: true},
	)
	return b
}

type startedContainer struct {
	user    string
	sources []string
	env     []string
	spec    string
}

func (h *agentTestHarness) started(t *testing.T, name string) startedContainer {
	t.Helper()
	h.docker.mu.Lock()
	defer h.docker.mu.Unlock()
	c := h.docker.containers[ContainerName(name)]
	if c == nil || !c.Running {
		t.Fatalf("%s is not running", name)
	}
	out := startedContainer{user: fmt.Sprint(c.Config["User"])}
	host, _ := c.Config["HostConfig"].(map[string]any)
	binds, _ := host["Binds"].([]any)
	for _, bind := range binds {
		source, _, _ := strings.Cut(fmt.Sprint(bind), ":")
		out.sources = append(out.sources, source)
	}
	mounts, _ := host["Mounts"].([]any)
	for _, mount := range mounts {
		out.sources = append(out.sources, fmt.Sprint(mount.(map[string]any)["Source"]))
	}
	env, _ := c.Config["Env"].([]any)
	for _, entry := range env {
		out.env = append(out.env, fmt.Sprint(entry))
	}
	labels, _ := c.Config["Labels"].(map[string]any)
	out.spec = fmt.Sprint(labels[ContainerSpecLabel])
	return out
}

// viewLog records the runs of the helper that mounts the views, with their
// arguments, and the order in which the helper ran and the edge was created.
type viewLog struct {
	runs   [][]string
	events []string
}

// viewHelper makes the fake Docker answer the helper that mounts the views.
// Each run reports the next exit code, and the last one from then on.
func (h *agentTestHarness) viewHelper(exits ...int) *viewLog {
	log := &viewLog{}
	var entrypoint []string
	h.docker.override = func(_ context.Context, method, path string, body any, _ map[string]string) (*DockerResponse, bool, error) {
		switch {
		case method == http.MethodPost && path == "/containers/create?name="+EdgeViewContainer:
			entrypoint = body.(map[string]any)["Entrypoint"].([]string)
		case method == http.MethodPost && path == "/containers/create?name="+ContainerName(EdgeContainer):
			log.events = append(log.events, "edge")
		case method == http.MethodPost && path == "/containers/"+EdgeViewContainer+"/wait":
			log.runs = append(log.runs, entrypoint)
			log.events = append(log.events, "helper")
			code := exits[min(len(log.runs), len(exits))-1]
			return &DockerResponse{Status: 200, Body: map[string]any{"StatusCode": code}}, true, nil
		case method == http.MethodGet && strings.HasPrefix(path, "/containers/"+EdgeViewContainer+"/logs"):
			return &DockerResponse{Status: 200, Raw: dockerMultiplexFrame(2, "mount: unknown filesystem option\n")}, true, nil
		}
		return nil, false, nil
	}
	return log
}

func TestTheEdgeReachesSharedFoldersOnlyThroughItsView(t *testing.T) {
	b := builderWithEdgeFolders()
	h := newAgentHarness(func() (int, any) { return runtimeReplyBody(b, nil) }, newAtomicClock(1_000), nil, nil, nil, "")
	helper := h.viewHelper(0)
	if _, err := ConvergeOnce(t.Context(), h.d, InitialAgentState(), nil, nil); err != nil {
		t.Fatal(err)
	}
	root := h.d.StateRoot
	edge := h.started(t, EdgeContainer)
	own := root + "/volumes/tmp"
	for _, source := range edge.sources {
		if source != own && source != HostSudoGrantSocketDir && !strings.HasPrefix(source, EdgeViewRoot+"/") {
			t.Errorf("the edge mounts %s directly; as its own user it could not use the person's files there", source)
		}
	}
	if !slices.Contains(edge.sources, HostSudoGrantSocketDir) {
		t.Errorf("the edge cannot reach the sudo grant socket: %v", edge.sources)
	}
	if owner := lastOwner(h.afs, own); owner != EdgeRuntimeUID {
		t.Errorf("the edge's own folder belongs to %q; the desktop's user could read what the edge keeps there", owner)
	}
	for _, shared := range []string{root + "/volumes/data", root + "/tokens/octogee-api-sa-token"} {
		if owner := lastOwner(h.afs, shared); owner != "1000:1000" {
			t.Errorf("%s belongs to %q; the files stay with the person's user and the edge sees them through its view", shared, owner)
		}
	}
	if !slices.Contains(edge.env, "HOME=/home/node") {
		t.Errorf("the edge has no home: its image does not know the edge's user: %v", edge.env)
	}
	if !slices.Equal(helper.events, []string{"helper", "helper", "edge"}) {
		t.Fatalf("want one check of this computer, then the views, then the edge: %v", helper.events)
	}
	views := helper.runs[1]
	for _, want := range []string{
		"data=" + root + "/volumes/data",
		"octogee-api-sa-token=" + root + "/tokens/octogee-api-sa-token",
		"desktop-control=" + HostDesktopControlSecretDir,
	} {
		if !slices.Contains(views, want) {
			t.Errorf("no view %s in %v", want, views)
		}
	}
	if slices.ContainsFunc(views, func(arg string) bool { return strings.HasSuffix(arg, "="+own) }) {
		t.Errorf("the edge's own folder got a view, which would hand its files to the person's user: %v", views)
	}
}

func TestOnlyTheEdgeChangesWhenItGetsItsOwnUser(t *testing.T) {
	b := builderWithEdgeFolders()
	h := newAgentHarness(func() (int, any) { return runtimeReplyBody(b, nil) }, newAtomicClock(1_000), nil, nil, nil, "")
	h.viewHelper(edgeViewUnsupportedExit)
	state, err := ConvergeOnce(t.Context(), h.d, InitialAgentState(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	services := []string{"gateway", EdgeContainer, GatewayDesktopNodeContainer}
	before := map[string]startedContainer{}
	for _, name := range services {
		before[name] = h.started(t, name)
	}
	if before[EdgeContainer].user != RuntimeUID {
		t.Fatalf("the edge runs as %s on a computer that cannot make its view", before[EdgeContainer].user)
	}

	h.d.edgeUser = nil
	h.viewHelper(0)
	creates := func() int {
		return len(slices.DeleteFunc(slices.Clone(h.docker.log), func(call string) bool { return call != "POST /containers/create" }))
	}
	h.docker.log = nil
	if state, err = ConvergeOnce(t.Context(), h.d, state, nil, nil); err != nil {
		t.Fatal(err)
	}
	for _, name := range services {
		after := h.started(t, name)
		if name == EdgeContainer {
			if after.user != EdgeRuntimeUID {
				t.Errorf("the edge runs as %s, want its own user", after.user)
			}
			continue
		}
		if after.spec != before[name].spec || after.user != RuntimeUID {
			t.Errorf("%s changed with the edge's user: %+v, was %+v", name, after, before[name])
		}
	}
	if got := creates(); got != 3 {
		t.Errorf("%d containers were created, want only the edge and its two helpers: %v", got, h.docker.log)
	}

	h.viewHelper(edgeViewUnsupportedExit)
	h.d.edgeUser = nil
	if _, err = ConvergeOnce(t.Context(), h.d, state, nil, nil); err != nil {
		t.Fatal(err)
	}
	if back := h.started(t, EdgeContainer); back.spec != before[EdgeContainer].spec {
		t.Errorf("the way back gave the edge %+v, was %+v", back, before[EdgeContainer])
	}
	if owner := lastOwner(h.afs, h.d.StateRoot+"/volumes/tmp"); owner != "1000:1000" {
		t.Errorf("the edge's folder belongs to %q after the way back; the edge could not write to it", owner)
	}
}

func TestAComputerThatCannotMakeTheViewKeepsWorking(t *testing.T) {
	b := builderWithEdgeFolders()
	h := newAgentHarness(func() (int, any) { return runtimeReplyBody(b, nil) }, newAtomicClock(1_000), nil, nil, nil, "")
	helper := h.viewHelper(edgeViewUnsupportedExit)
	state, err := ConvergeOnce(t.Context(), h.d, InitialAgentState(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	oneUser, err := PlanBundle(b, PlanContext{StateRoot: h.d.StateRoot, InstanceID: "4242", DesktopAuth: true})
	if err != nil {
		t.Fatal(err)
	}
	if edge := h.started(t, EdgeContainer); edge.user != RuntimeUID || edge.spec != SpecVersion(oneUser.Services[1]) {
		t.Errorf("the edge started as %+v, want it unchanged from one user", edge)
	}
	if !h.errs.contains("credentials stay readable from the desktop") {
		t.Error("nothing told the operator that this computer's edge is not protected")
	}
	if _, err := ConvergeOnce(t.Context(), h.d, state, nil, nil); err != nil {
		t.Fatal(err)
	}
	if len(helper.runs) != 1 {
		t.Errorf("the check ran %d times; it starts a privileged container, so once per agent run is enough", len(helper.runs))
	}
}

func TestViewsThatFailAtStartFallBackToOneUser(t *testing.T) {
	b := builderWithEdgeFolders()
	h := newAgentHarness(func() (int, any) { return runtimeReplyBody(b, nil) }, newAtomicClock(1_000), nil, nil, nil, "")
	h.viewHelper(0, edgeViewUnsupportedExit)
	state, err := ConvergeOnce(t.Context(), h.d, InitialAgentState(), nil, nil)
	if err == nil {
		t.Fatal("the edge started without its views")
	}
	if c := h.docker.containers[ContainerName(EdgeContainer)]; c != nil && c.Running {
		t.Fatalf("the edge runs with nothing behind its mounts: %+v", c.Config)
	}
	if _, err := ConvergeOnce(t.Context(), h.d, state, nil, nil); err != nil {
		t.Fatal(err)
	}
	if edge := h.started(t, EdgeContainer); edge.user != RuntimeUID {
		t.Errorf("the edge runs as %s after its views failed", edge.user)
	}
}

func TestTheEdgesViewCoversScratchFoldersAndTheirSubfolders(t *testing.T) {
	b := builderWithEdgeFolders()
	projects := "projects"
	b.Volumes = append(b.Volumes,
		GatewayVmRuntimeVolume{Name: "builder-cache", Kind: "ephemeral"},
		GatewayVmRuntimeVolume{Name: "project-materializations", Kind: "ephemeral"},
	)
	for i := range 2 {
		b.Containers[i].Mounts = append(b.Containers[i].Mounts,
			GatewayVmRuntimeMount{Volume: "builder-cache", MountPath: "/home/node/.cache"},
			GatewayVmRuntimeMount{Volume: "project-materializations", MountPath: "/home/node/projects", SubPath: &projects},
		)
	}
	plan, err := PlanBundle(b, PlanContext{StateRoot: "/srv/octogee", InstanceID: "4242", DesktopAuth: true, EdgeUser: true})
	if err != nil {
		t.Fatal(err)
	}
	edge := plan.Services[1]
	for target, source := range map[string]string{
		"/home/node/.cache":   EdgeViewRoot + "/builder-cache",
		"/home/node/projects": EdgeViewRoot + "/project-materializations.projects",
	} {
		want := DockerMount{Type: "bind", Source: source, Target: target}
		if !slices.ContainsFunc(edge.Config.HostConfig.Mounts, func(m DockerMount) bool { return m == want }) {
			t.Errorf("edge mounts = %+v, want %+v", edge.Config.HostConfig.Mounts, want)
		}
	}
	for _, name := range []string{"builder-cache", "project-materializations"} {
		owner, err := ScratchOwner(b, "4242", name)
		if err != nil {
			t.Fatal(err)
		}
		volume, err := ScratchVolumeName(owner, name)
		if err != nil {
			t.Fatal(err)
		}
		if want := (EdgeView{Name: name, Source: volume, Volume: true}); !slices.Contains(edge.Views, want) {
			t.Errorf("views = %+v, want %+v", edge.Views, want)
		}
	}
	// Docker follows a link in a bind's source on the host, so the folder is not
	// reached by a path through the volume's view.
	pinned := slices.IndexFunc(edge.Views, func(v EdgeView) bool { return v.Sub == "projects" })
	if pinned < 0 || edge.Views[pinned].Name != "project-materializations.projects" || edge.Views[pinned].Parent != "project-materializations" {
		t.Errorf("views = %+v, want the projects folder pinned inside its volume's view", edge.Views)
	}
	if gateway := plan.Services[0]; len(gateway.Views) != 0 || gateway.Config.User != RuntimeUID {
		t.Errorf("the gateway got views or another user: %+v", gateway)
	}
	outside := "../tokens"
	b.Containers[1].Mounts[len(b.Containers[1].Mounts)-1].SubPath = &outside
	if _, err := PlanBundle(b, PlanContext{StateRoot: "/srv/octogee", InstanceID: "4242", DesktopAuth: true, EdgeUser: true}); err == nil {
		t.Error("the edge was planned with a folder outside its volume")
	}
}

func TestAHelperThatFailsForAnotherReasonIsTriedAgain(t *testing.T) {
	b := builderWithEdgeFolders()
	h := newAgentHarness(func() (int, any) { return runtimeReplyBody(b, nil) }, newAtomicClock(1_000), nil, nil, nil, "")
	h.viewHelper(1, 0)
	state, err := ConvergeOnce(t.Context(), h.d, InitialAgentState(), nil, nil)
	if err == nil {
		t.Fatal("a helper that failed, say on a full disk, was taken for a computer that cannot map IDs")
	}
	if c := h.docker.containers[ContainerName(EdgeContainer)]; c != nil && c.Running {
		t.Fatalf("the edge started as %v after a failure that says nothing about this computer", c.Config["User"])
	}
	if _, err := ConvergeOnce(t.Context(), h.d, state, nil, nil); err != nil {
		t.Fatal(err)
	}
	if edge := h.started(t, EdgeContainer); edge.user != EdgeRuntimeUID {
		t.Errorf("the edge runs as %s; one failed try left its credentials readable from the desktop", edge.user)
	}
}

func TestEdgeGroupIsNoGroupOfTheImage(t *testing.T) {
	if EdgeGID <= 60000 || EdgeGID >= 61184 {
		t.Errorf("the edge's group is %d; a VM image hands out 0 to 60000 and from 61184, and on one image 998 was wheel with the desktop's user in it", EdgeGID)
	}
}
