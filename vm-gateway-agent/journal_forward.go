package main

import (
	"context"
	"fmt"
	"strings"
)

const (
	JournalForwardContainer  = "octo-journal-forward"
	JournalForwardRole       = "host-journal"
	JournalForwardCursorFile = "/run/octo-journal-forward.cursor"
	journalForwardStopWait   = 5
)

var JournalForwardedUnits = []string{
	"octo-desktop-lifecycle.service",
	"octo-desktop.service",
	"octo-gateway-agent.service",
	"octo-grow-root.service",
	"octo-home-disk.service",
	"octo-home-migrate.service",
	"octo-limine-enroll.service",
	"octo-metadata-ssh-keys.service",
	"octo-openshell-gateway.service",
	"octo-openshell-quota.service",
	"octo-openshell-relay.service",
	"octo-seatd.service",
	"octo-stepup-grant.service",
}

var unitsWithoutLifecycleLines = map[string]bool{
	"octo-metadata-ssh-keys.service": true,
}

var kernelWarningsAndWorse = []string{"PRIORITY=0", "PRIORITY=1", "PRIORITY=2", "PRIORITY=3", "PRIORITY=4"}

func journalMatches() []string {
	var out []string
	for _, unit := range JournalForwardedUnits {
		out = append(out, "_SYSTEMD_UNIT="+unit)
	}
	out = append(out, "+")
	for _, unit := range JournalForwardedUnits {
		if !unitsWithoutLifecycleLines[unit] {
			out = append(out, "UNIT="+unit)
		}
	}
	out = append(out, "+")
	out = append(out, "_TRANSPORT=kernel")
	out = append(out, kernelWarningsAndWorse...)
	return out
}

func PlanJournalForward(gatewayID, image, namespace, builderSlug string) DockerContainerSpec {
	namespace = strings.TrimSpace(namespace)
	builderSlug = strings.TrimSpace(builderSlug)
	labels := map[string]string{
		GatewayIDLabel:     gatewayID,
		ContainerNameLabel: "journal-forward",
		ContainerRoleLabel: JournalForwardRole,
	}
	labelKeys := []string{GatewayIDLabel}
	if namespace != "" {
		labels[NamespaceLabel] = namespace
		labelKeys = append(labelKeys, NamespaceLabel)
	}
	labelKeys = append(labelKeys, ContainerNameLabel, ContainerRoleLabel)
	if builderSlug != "" {
		labels[UserSlugLabel] = builderSlug
		labelKeys = append(labelKeys, UserSlugLabel)
	}
	entrypoint := append([]string{
		"/usr/bin/nsenter", "--target", "1", "--mount", "--",
		"/usr/bin/journalctl", "--follow", "--boot", "--lines=all",
		"--cursor-file=" + JournalForwardCursorFile,
		"--output=short-iso-precise", "--no-pager",
	}, journalMatches()...)

	config := DockerContainerConfig{
		Image:           image,
		User:            "0:0",
		NetworkDisabled: true,
		Entrypoint:      &entrypoint,
		HostConfig: DockerHostConfig{
			PidMode:       "host",
			Privileged:    true,
			RestartPolicy: DockerRestartPolicy{Name: "no"},
			LogConfig: DockerLogConfig{
				Type:   "gcplogs",
				Config: map[string]string{"labels": strings.Join(labelKeys, ",")},
			},
		},
		Labels: labels,
	}
	config.Labels[ContainerSpecLabel] = ContainerSpecVersion(config)
	return DockerContainerSpec{Name: JournalForwardContainer, Config: config}
}

func EnsureJournalForward(ctx context.Context, engine DockerEngine, spec DockerContainerSpec, log LogFn) error {
	current, err := InspectContainer(ctx, engine, spec.Name)
	if err != nil {
		return err
	}
	if current != nil && current.State != nil && current.State.Running && RunningSpec(current) == SpecVersion(spec) {
		return nil
	}
	if current != nil && current.State != nil && current.State.Running {
		// Stop gracefully so journalctl flushes --cursor-file before removal.
		if err := StopContainer(ctx, engine, spec.Name, journalForwardStopWait); err != nil {
			return err
		}
	}
	if err := RemoveContainer(ctx, engine, spec.Name); err != nil {
		return err
	}
	if _, err := CreateContainer(ctx, engine, spec.Name, spec.Config); err != nil {
		return err
	}
	if err := StartContainer(ctx, engine, spec.Name); err != nil {
		return err
	}
	log(fmt.Sprintf("[vm-agent] forwarding the host journal to Cloud Logging through %s", spec.Name))
	return nil
}
