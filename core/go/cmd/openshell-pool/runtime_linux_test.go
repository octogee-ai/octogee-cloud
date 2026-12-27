package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	producer "github.com/octogee-ai/octogee-cloud/core/go/openshellproducer"
)

func TestRestartRejectsStaleMeter(t *testing.T) {
	if !producer.ValidPeerUID(uint32(os.Geteuid())) {
		t.Skip("requires an unprivileged observer")
	}
	raw, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	requireOK(t, err)
	cfg := producer.LifecycleConfig{Enabled: true, WorkerID: "west", BootID: strings.TrimSpace(string(raw)), MeterUID: 65532, JournalDir: t.TempDir(), Socket: filepath.Join(t.TempDir(), "meter")}
	if os.Geteuid() == 65532 {
		cfg.MeterUID = 59244
	}
	evidence, ready := t.TempDir(), t.TempDir()
	for _, dir := range []string{evidence, cfg.JournalDir, filepath.Dir(cfg.Socket)} {
		requireOK(t, os.Chmod(dir, 0700))
	}
	// Hold the sidecar's directory lock across a same-boot owner restart.
	// No peer has authenticated to the replacement listener.
	lock, err := os.Open(ready)
	requireOK(t, err)
	defer lock.Close()
	stopped := errors.New("stopped")
	for generation := range 2 {
		err := producer.RunOwner(t.Context(), cfg, evidence, &auditInventory{}, func(live context.Context, _ *producer.Owner) error {
			if generation == 0 {
				if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
					return err
				}
				return stopped
			}
			if !producer.IntakeReady(ready) {
				return errors.New("lost the previous sidecar lock")
			}
			wait, cancel := context.WithTimeout(live, 100*time.Millisecond)
			defer cancel()
			if waitForMeter(wait, ready) == nil {
				return errors.New("replacement trusted a stale meter lock")
			}
			return stopped
		})
		if !errors.Is(err, stopped) {
			t.Fatal(err)
		}
	}
}

func TestDispatchRequiresMeter(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if waitForMeter(ctx, dir) == nil {
		t.Fatal("accepted absent meter")
	}
	reader, err := os.Open(dir)
	requireOK(t, err)
	defer reader.Close()
	requireOK(t, syscall.Flock(int(reader.Fd()), syscall.LOCK_EX))
	unowned, stop := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer stop()
	if waitForMeter(unowned, dir) == nil {
		t.Fatal("accepted a lock outside the live owner")
	}
	if waitForMeter(ctx, dir) == nil {
		t.Fatal("accepted ready meter after shutdown")
	}
}

type auditInventory struct{ producer.PlacementHistory }
