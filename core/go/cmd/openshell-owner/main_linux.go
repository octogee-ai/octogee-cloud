// openshell-owner replays a retained, same-boot confirmation log for the
// private TEST collector. Live runtimes link RunOwner in-process instead.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	producer "github.com/octogee-ai/octogee-cloud/core/go/openshellproducer"
)

var invalid = errors.New("invalid TEST recovery configuration")

// Require exactly the immutable JSON emitted by the private chart.
// Comparing the canonical object also rejects duplicate or aliased keys.
func decode(raw []byte) (producer.LifecycleConfig, error) {
	var c producer.LifecycleConfig
	if len(raw) > 4096 || json.Unmarshal(raw, &c) != nil {
		return c, invalid
	}
	expected, err := json.Marshal(map[string]any{
		"Enabled": true, "WorkerID": c.WorkerID, "BootID": c.BootID,
		"Socket": "/run/observer/events.sock", "JournalDir": "/state/journal", "MeterUID": 65532,
	})
	if err != nil || !bytes.Equal(bytes.TrimSpace(raw), expected) {
		return c, invalid
	}
	return c, nil
}

func run(ctx context.Context) error {
	if len(os.Args) != 2 || os.Args[1] != "replay" || os.Geteuid() != 59244 || os.Getegid() != 65532 {
		return invalid
	}
	f, err := os.Open("/etc/config/owner.json")
	if err != nil {
		return invalid
	}
	raw, err := io.ReadAll(io.LimitReader(f, 4097))
	f.Close()
	if err != nil {
		return invalid
	}
	cfg, err := decode(raw)
	if err != nil {
		return err
	}
	log, err := producer.OpenOwner(ctx, cfg, "/state/evidence", nil)
	if err != nil {
		return err
	}
	defer log.Close()
	return producer.RunLifecycle(ctx, cfg, log)
}

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx)
	cancel()
	if err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintln(os.Stderr, "OpenShell TEST owner replay unavailable")
		os.Exit(1)
	}
}
