package main

import (
	"context"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestNoServiceStartsBeforeTheMetadataServerIsBlocked(t *testing.T) {
	b := homeBundleFixture()
	h := newAgentHarness(func() (int, any) { return runtimeReplyBody(b, nil) }, newAtomicClock(1_000), nil, nil, nil, "")
	exitCode := 1
	var started []string
	h.docker.override = func(_ context.Context, method, reqPath string, _ any, _ map[string]string) (*DockerResponse, bool, error) {
		if name, ok := strings.CutSuffix(strings.TrimPrefix(reqPath, "/containers/"), "/start"); ok && method == http.MethodPost {
			started = append(started, name)
		}
		if strings.HasSuffix(reqPath, metadataBlockContainer+"/wait") {
			return &DockerResponse{Status: 200, Body: map[string]any{"StatusCode": exitCode}}, true, nil
		}
		return nil, false, nil
	}
	if _, err := ConvergeOnce(t.Context(), h.d, InitialAgentState(), nil, nil); err == nil {
		t.Fatal("the agent carried on without the metadata block")
	}
	if !slices.Equal(started, []string{metadataBlockContainer}) {
		t.Fatalf("containers started without the metadata block: %v", started)
	}

	exitCode, started = 0, nil
	state, err := ConvergeOnce(t.Context(), h.d, InitialAgentState(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(started) < 2 || started[0] != metadataBlockContainer || !slices.Contains(started, "octogee-gateway") {
		t.Fatalf("started %v, want the metadata block first and then the gateway", started)
	}
	if _, left := h.docker.containers[metadataBlockContainer]; left {
		t.Fatal("the helper container was left behind")
	}

	started = nil
	if _, err := ConvergeOnce(t.Context(), h.d, state, nil, nil); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(started, metadataBlockContainer) {
		t.Fatal("a running agent must not repeat the block on every check")
	}
}

func TestTheMetadataBlockAddsOnlyMissingRules(t *testing.T) {
	bin, calls := t.TempDir(), filepath.Join(t.TempDir(), "rules")
	iptables := `#!/bin/sh
case "$*" in
*"-C OUTPUT"*"--uid-owner 1000 "*) exit 0 ;;
*"-C OUTPUT"*) exit 1 ;;
esac
echo "$*" >> "` + calls + `"
`
	if err := os.WriteFile(filepath.Join(bin, "iptables"), []byte(iptables), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/sh", "-c", metadataBlockScript)
	cmd.Env = []string{"PATH=" + bin}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	got, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	want := "-w -I OUTPUT -d 169.254.169.254 -m owner --uid-owner 998 -j REJECT\n" +
		"-w -I OUTPUT -d 169.254.169.254 -m owner --uid-owner 999 -j REJECT\n"
	if string(got) != want {
		t.Fatalf("added rules:\n%s\nwant:\n%s", got, want)
	}
}
