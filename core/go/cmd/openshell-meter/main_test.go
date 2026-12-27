//go:build darwin || linux

package main

import (
	"context"
	"encoding/json"
	"errors"
	producer "github.com/octogee-ai/octogee-cloud/core/go/openshellproducer"
	"os"
	"strings"
	"testing"
)

func TestTrustedBatchInput(t *testing.T) {
	for _, invalid := range []string{"null", "[]", "[{\"prompt\":\"no\"}]", "[{}] []", "[{}", "[{}" + strings.Repeat(",{}", 256) + "]", strings.Repeat(" ", 512<<10) + "[{}]"} {
		if _, err := readBatch(strings.NewReader(invalid)); err == nil {
			t.Fatalf("accepted malformed batch (%d bytes)", len(invalid))
		}
	}
	for n, body := range []string{"", "[{\"workerId\":\"node\"}]"} {
		rows, err := readBatch(strings.NewReader(body))
		if err != nil || len(rows) != n || n == 1 && rows[0].WorkerID != "node" {
			t.Fatal(rows, err)
		}
	}
}

const first = `[{"version":1,"environment":"test","workerId":"node","bootId":"boot","sequence":1,
 "tenantId":"owner","builderId":"builder","placementId":"lease","epoch":1,
 "attemptId":"a","kind":"allocation_start","unixMs":1000,"monotonicMs":10}]`

func TestTerminationAfterInput(t *testing.T) {
	cfg := config{WorkerID: "node", BootID: "boot", JournalDir: t.TempDir()}
	if err := os.Chmod(cfg.JournalDir, 0700); err != nil {
		t.Fatal(err)
	}
	rows, err := readBatch(strings.NewReader(first))
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(t.Context())
	stop()
	if err := cfg.collect(ctx, rows); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	j, err := producer.Open(cfg.JournalDir, "node", "boot")
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	// A fresh handle must already have sequence one without resubmission.
	rows[0].Sequence++
	if err := j.Append(rows); err != nil {
		t.Fatal(err)
	}
}

func TestCorrectInitialMeterIdentity(t *testing.T) {
	dir := t.TempDir()
	cfg := config{WorkerID: "wrong", BootID: "bad", JournalDir: dir + "/journal", CAFile: dir + "/offline", CertFile: dir + "/cert", KeyFile: dir + "/key"}
	if err := os.Mkdir(cfg.JournalDir, 0700); err != nil {
		t.Fatal(err)
	}

	try := func(input string) {
		raw, _ := json.Marshal(cfg)
		if err := os.WriteFile(dir+"/config", raw, 0600); err != nil {
			t.Fatal(err)
		}
		if runInput(dir+"/config", strings.NewReader(input)) == nil {
			t.Fatal("missing CA must prevent delivery")
		}
	}
	for _, input := range []string{"", first} {
		try(input)
		if files, err := os.ReadDir(cfg.JournalDir); err != nil || len(files) > 0 {
			t.Fatal("premature binding", files, err)
		}
	}
	cfg.WorkerID, cfg.BootID = "node", "boot"
	try(first)
	if j, err := producer.Open(cfg.JournalDir, "wrong", "bad"); err == nil {
		j.Close()
		t.Fatal("valid offline batch did not bind identity")
	}
	j, err := producer.Open(cfg.JournalDir, "node", "boot")
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
}

func testObserver(t *testing.T, socket string) *observerConfig {
	t.Helper()
	for uid := uint32(59244); uid <= 59246; uid++ {
		if uid != uint32(os.Geteuid()) && producer.ValidPeerUID(uid) {
			return &observerConfig{Socket: socket, UID: uid}
		}
	}
	t.Fatal("no distinct test peer available, check kernel overflow UID access")
	return nil
}

func TestObserverNeverAcceptsBatchInput(t *testing.T) {
	dir := t.TempDir()
	c := config{WorkerID: "node", BootID: "boot", JournalDir: dir + "/queue", CAFile: dir + "/missing", CertFile: dir + "/cert", KeyFile: dir + "/key", Observer: testObserver(t, "/"+strings.Repeat("é", 53))}
	if err := os.Mkdir(c.JournalDir, 0700); err != nil {
		t.Fatal(err)
	}
	runObserver := func() error {
		t.Helper()
		raw, err := json.Marshal(c)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(dir+"/config", raw, 0600); err != nil {
			t.Fatal(err)
		}
		r := strings.NewReader(first)
		err = runInput(dir+"/config", r)
		if r.Len() != len(first) {
			t.Fatal("consumed stdin in live mode", err)
		}
		return err
	}
	if err := runObserver(); !errors.Is(err, errReadCA) {
		t.Fatal("expected missing CA", err)
	}
	valid := c.Observer.Socket
	// The sidecar may only talk to the co-located controller. A missing
	// or non-pod address must not fall back to the cluster DNS route.
	c.Observer.Sidecar = true
	c.Observer.Readiness = true
	t.Setenv("POD_IP", "10.117.1.5")
	t.Setenv("POD_NODE", "assigned")
	for _, expected := range []string{"", "other", "assigned"} {
		t.Setenv("EXPECTED_NODE", expected)
		err := runObserver()
		if expected == "assigned" && !errors.Is(err, errReadCA) || expected != "assigned" && err != invalid {
			t.Fatalf("sidecar node %q: %v", expected, err)
		}
	}
	for _, ip := range []string{"", "localhost", "127.0.0.1", "8.8.8.8", "10.0.0.1:9443", "::1"} {
		t.Setenv("POD_IP", ip)
		if err := runObserver(); err != invalid {
			t.Fatalf("accepted invalid pod address %q: %v", ip, err)
		}
	}
	c.Observer.Sidecar = false
	c.Observer.Readiness = false
	for _, path := range []string{valid + "x", "/run/o\x00.sock", "/", "/run/", "/run/../s"} {
		c.Observer.Socket = path
		if err := runObserver(); err != invalid {
			t.Fatalf("invalid socket reached sender for %q: %v", path, err)
		}
	}
	c.Observer.Socket = valid
	c.Observer.UID = uint32(os.Geteuid())
	if err := runObserver(); err != invalid {
		t.Fatal("expected same UID rejection", err)
	}
	c.Observer.UID = 59243
	if err := runObserver(); err != invalid {
		t.Fatal("expected gateway UID rejection", err)
	}
	files, err := os.ReadDir(c.JournalDir)
	if err != nil || len(files) != 0 {
		t.Fatal(files, err)
	}
}
