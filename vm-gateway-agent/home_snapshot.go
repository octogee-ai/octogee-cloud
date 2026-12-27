package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	HomeSnapshotContainer = "octogee-home-snapshot"
	HomeSnapshotTimeout   = 35 * time.Second
	snapshotRoot          = "/octogee-home"
	snapshotPath          = snapshotRoot + "/.home-checkpoint/snapshot"
)

type SnapshotDeps struct {
	Engine          DockerEngine
	StateRoot       string
	Fs              HomeFs
	Shell           HomeShell
	SnapshotTimeout time.Duration
	SkipSync        bool
}

func withSnapshotDeadline(ctx context.Context, timeout time.Duration, fn func(context.Context) error) error {
	subCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- fn(subCtx)
	}()
	select {
	case err := <-done:
		return err
	case <-subCtx.Done():
		if errors.Is(subCtx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("home snapshot helper timed out after %dms", timeout.Milliseconds())
		}
		return subCtx.Err()
	}
}

func runBtrfs(ctx context.Context, deps SnapshotDeps, args []string) error {
	var agent *ContainerInspection
	if err := withSnapshotDeadline(ctx, 5*time.Second, func(c context.Context) error {
		var err error
		agent, err = InspectContainer(c, deps.Engine, AgentContainer)
		return err
	}); err != nil {
		return err
	}
	if agent == nil || !strings.HasPrefix(agent.Image, "sha256:") {
		return errors.New("home snapshot requires the running VM agent's immutable image ID")
	}
	if err := withSnapshotDeadline(ctx, 5*time.Second, func(c context.Context) error {
		return RemoveContainer(c, deps.Engine, HomeSnapshotContainer)
	}); err != nil {
		return err
	}

	waitTimeout := deps.SnapshotTimeout
	if waitTimeout <= 0 {
		waitTimeout = HomeSnapshotTimeout
	}

	var errs []error
	op := func() error {
		if err := withSnapshotDeadline(ctx, 5*time.Second, func(c context.Context) error {
			_, err := CreateContainer(c, deps.Engine, HomeSnapshotContainer, map[string]any{
				"Image":           agent.Image,
				"User":            "0:0",
				"NetworkDisabled": true,
				"Entrypoint":      []string{"/usr/bin/timeout", "--signal=KILL", "30s", "btrfs"},
				"Env":             []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin"},
				"Cmd":             args,
				"HostConfig": map[string]any{
					"Binds":          []string{deps.StateRoot + ":" + snapshotRoot + ":rw"},
					"NetworkMode":    "none",
					"ReadonlyRootfs": true,
					"CapDrop":        []string{"ALL"},
					"CapAdd":         []string{"SYS_ADMIN"},
					"SecurityOpt":    []string{"no-new-privileges"},
					"PidsLimit":      16,
				},
			})
			return err
		}); err != nil {
			return err
		}
		if err := withSnapshotDeadline(ctx, 5*time.Second, func(c context.Context) error {
			return StartContainer(c, deps.Engine, HomeSnapshotContainer)
		}); err != nil {
			return err
		}
		var code int
		if err := withSnapshotDeadline(ctx, waitTimeout, func(c context.Context) error {
			var err error
			code, err = WaitContainer(c, deps.Engine, HomeSnapshotContainer)
			return err
		}); err != nil {
			return err
		}
		if code != 0 {
			return fmt.Errorf("home snapshot btrfs %s exited %d", args[1], code)
		}
		return nil
	}

	if err := op(); err != nil {
		errs = append(errs, err)
	}
	if rmErr := withSnapshotDeadline(ctx, 5*time.Second, func(c context.Context) error {
		return RemoveContainer(c, deps.Engine, HomeSnapshotContainer)
	}); rmErr != nil {
		errs = append(errs, rmErr)
	}
	if len(errs) > 0 {
		msgs := make([]string, len(errs))
		for i, e := range errs {
			msgs[i] = e.Error()
		}
		return fmt.Errorf("home snapshot helper failed: %s: %w", strings.Join(msgs, "; "), errors.Join(errs...))
	}
	return nil
}

func CaptureHomeSnapshot(ctx context.Context, deps SnapshotDeps) error {
	if err := deps.Fs.Mkdir(deps.StateRoot+"/.home-checkpoint", 0o700); err != nil {
		return err
	}
	if !deps.SkipSync {
		syncRes, err := deps.Shell.Run("sync", "-f", deps.StateRoot)
		if err != nil {
			return err
		}
		if syncRes.Code != 0 {
			return fmt.Errorf("home snapshot sync failed: %s", syncRes.Stderr)
		}
	}
	return runBtrfs(ctx, deps, []string{"subvolume", "snapshot", "-r", snapshotRoot, snapshotPath})
}

func DiscardHomeSnapshot(ctx context.Context, deps SnapshotDeps) error {
	ok, err := deps.Fs.Exists(deps.StateRoot + "/.home-checkpoint/snapshot")
	if err != nil {
		return err
	}
	if ok {
		return runBtrfs(ctx, deps, []string{"subvolume", "delete", snapshotPath})
	}
	return nil
}
