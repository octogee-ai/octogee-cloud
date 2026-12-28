package main

import (
	"context"
	"errors"
	"fmt"
	"time"
)

const metadataBlockContainer = "octogee-metadata-block"

// The boot script of an older VM image blocks the metadata server only for user
// 1000, but the gateway now runs as 999. The rules use the computer's own
// iptables, so they land in the same tables as the boot script's.
const metadataBlockScript = `set -e
for uid in 998 999 1000; do
  iptables -w -C OUTPUT -d 169.254.169.254 -m owner --uid-owner "$uid" -j REJECT 2>/dev/null \
    || iptables -w -I OUTPUT -d 169.254.169.254 -m owner --uid-owner "$uid" -j REJECT
done`

// EnsureMetadataBlock keeps the services away from the VM's identity. The rules
// last until the computer restarts, and so does the agent process.
func EnsureMetadataBlock(ctx context.Context, deps *VmAgentDeps) error {
	if deps.metadataBlocked {
		return nil
	}
	if err := blockMetadata(ctx, deps.Engine); err != nil {
		return fmt.Errorf("block the metadata server: %w", err)
	}
	deps.metadataBlocked = true
	return nil
}

func blockMetadata(ctx context.Context, engine DockerEngine) (err error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	agent, err := InspectContainer(ctx, engine, AgentContainer)
	if err != nil {
		return err
	}
	if agent == nil || agent.Image == "" {
		return fmt.Errorf("%s container not found", AgentContainer)
	}
	if err := RemoveContainer(ctx, engine, metadataBlockContainer); err != nil {
		return err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		err = errors.Join(err, RemoveContainer(cleanup, engine, metadataBlockContainer))
	}()
	config := map[string]any{
		"Image":      agent.Image,
		"User":       "0:0",
		"Entrypoint": []string{"/usr/sbin/chroot", "/host", "/bin/sh", "-c", metadataBlockScript},
		"Env":        []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin"},
		"HostConfig": map[string]any{
			"NetworkMode":    "host",
			"Binds":          []string{"/:/host:ro", "/run:/host/run"},
			"ReadonlyRootfs": true,
			"CapDrop":        []string{"ALL"},
			"CapAdd":         []string{"NET_ADMIN", "NET_RAW", "SYS_CHROOT"},
			"SecurityOpt":    []string{"no-new-privileges"},
			"RestartPolicy":  map[string]string{"Name": "no"},
		},
	}
	if _, err := CreateContainer(ctx, engine, metadataBlockContainer, config); err != nil {
		return err
	}
	if err := StartContainer(ctx, engine, metadataBlockContainer); err != nil {
		return err
	}
	code, err := WaitContainer(ctx, engine, metadataBlockContainer)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("iptables exited with status %d", code)
	}
	return nil
}
