package main

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
)

func TestJournalForwardPlanAndEnsure(t *testing.T) {
	unitDir := filepath.Join("..", "desktop", "image", "rootfs", "etc", "systemd", "system")
	entries, err := os.ReadDir(unitDir)
	if err == nil {
		var installed []string
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), "octo-") && strings.HasSuffix(e.Name(), ".service") {
				installed = append(installed, e.Name())
			}
		}
		sort.Strings(installed)
		want := append([]string(nil), JournalForwardedUnits...)
		sort.Strings(want)
		if !reflect.DeepEqual(want, installed) {
			t.Fatalf("JournalForwardedUnits = %v, installed = %v", want, installed)
		}
	}

	spec := PlanJournalForward("gw-1", "sha256:agent")
	if spec.Config.Image != "sha256:agent" || !spec.Config.NetworkDisabled {
		t.Fatalf("unexpected spec config: %+v", spec.Config)
	}
	if spec.Config.HostConfig.PidMode != "host" || !spec.Config.HostConfig.Privileged || spec.Config.HostConfig.LogConfig.Type != "gcplogs" {
		t.Fatalf("unexpected host config: %+v", spec.Config.HostConfig)
	}
	if spec.Config.Labels[GatewayIDLabel] != "gw-1" {
		t.Fatalf("missing gateway label")
	}
	cmd := *spec.Config.Entrypoint
	if !reflect.DeepEqual(cmd[:6], []string{"/usr/bin/nsenter", "--target", "1", "--mount", "--", "/usr/bin/journalctl"}) {
		t.Fatalf("unexpected entrypoint prefix: %v", cmd[:6])
	}
	noPagerIdx := -1
	lastPlus := -1
	plusCount := 0
	hasUnit := map[string]bool{}
	for i, arg := range cmd {
		if arg == "--no-pager" {
			noPagerIdx = i
		}
		if arg == "+" {
			plusCount++
			lastPlus = i
		}
		hasUnit[arg] = true
	}
	if plusCount != 2 || noPagerIdx < 0 {
		t.Fatalf("unexpected matches: %v", cmd)
	}
	if !hasUnit["_SYSTEMD_UNIT=octo-gateway-agent.service"] || !hasUnit["UNIT=octo-gateway-agent.service"] {
		t.Fatal("missing agent unit matches")
	}
	if !hasUnit["_SYSTEMD_UNIT=octo-openshell-relay.service"] || !hasUnit["UNIT=octo-openshell-relay.service"] {
		t.Fatal("missing relay service or lifecycle matches")
	}
	if !hasUnit["_SYSTEMD_UNIT=octo-metadata-ssh-keys.service"] || hasUnit["UNIT=octo-metadata-ssh-keys.service"] {
		t.Fatal("ssh-keys unit should not have lifecycle UNIT= match")
	}
	if !reflect.DeepEqual(cmd[lastPlus+1:], []string{"_TRANSPORT=kernel", "PRIORITY=0", "PRIORITY=1", "PRIORITY=2", "PRIORITY=3", "PRIORITY=4"}) {
		t.Fatalf("unexpected kernel tail: %v", cmd[lastPlus+1:])
	}

	docker := newFakeDocker()
	logs := &logCapture{}
	if err := EnsureJournalForward(context.Background(), docker, spec, logs.fn()); err != nil {
		t.Fatal(err)
	}
	if !docker.containers[spec.Name].Running {
		t.Fatal("forwarder not running")
	}
	if !logs.contains(spec.Name) {
		t.Fatal("expected start log")
	}

	docker.log = nil
	if err := EnsureJournalForward(context.Background(), docker, spec, logs.fn()); err != nil {
		t.Fatal(err)
	}
	if len(docker.log) != 1 {
		t.Fatalf("expected only inspect on steady forwarder, got %v", docker.log)
	}

	docker.containers[spec.Name].Running = false
	if err := EnsureJournalForward(context.Background(), docker, spec, logs.fn()); err != nil {
		t.Fatal(err)
	}
	if !docker.containers[spec.Name].Running {
		t.Fatal("stopped forwarder was not restarted")
	}

	if err := EnsureJournalForward(context.Background(), docker, PlanJournalForward("gw-1", "sha256:newer"), logs.fn()); err != nil {
		t.Fatal(err)
	}
	if docker.containers[spec.Name].Config["Image"] != "sha256:newer" {
		t.Fatalf("expected replaced image, got %v", docker.containers[spec.Name].Config["Image"])
	}
}
