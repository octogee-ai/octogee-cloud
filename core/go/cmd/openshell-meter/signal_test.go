//go:build darwin || linux

package main

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net"
	"net/http/httptest"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	producer "github.com/octogee-ai/octogee-cloud/core/go/openshellproducer"
)

// Exercise real signal delivery in an isolated child, never the test runner.
func TestShutdownDuringForward(t *testing.T) {
	signal := os.Getenv("OPENSHELL_METER_TEST_SIGNAL")
	if signal == "" {
		names := []string{"interrupt", "term"}
		if runtime.GOOS == "linux" {
			names = append(names, "term-observer")
		}
		for _, name := range names {
			t.Run(name, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestShutdownDuringForward$")
				cmd.Env = append(os.Environ(), "OPENSHELL_METER_TEST_SIGNAL="+name, "GODEBUG=netdns=go")
				cmd.Stdin = strings.NewReader(`[{"version":1,"environment":"test","workerId":"node","bootId":"boot","sequence":1,
    "tenantId":"owner","builderId":"builder","placementId":"lease","epoch":1,
    "attemptId":"a","kind":"allocation_start","unixMs":1000,"monotonicMs":10}]`)
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("shutdown did not unwind: %v %s", err, out)
				}
			})
		}
		return
	}

	// Reuse the standard library's ephemeral TLS fixture. Block the resolver
	// locally before a DNS packet or an outbound connection can be sent.
	srv := httptest.NewTLSServer(nil)
	cert := srv.TLS.Certificates[0]
	srv.Close()
	key, err := x509.MarshalPKCS8PrivateKey(cert.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	cfg := config{WorkerID: "node", BootID: "boot", JournalDir: dir + "/journal", CAFile: dir + "/cert", CertFile: dir + "/cert", KeyFile: dir + "/key", ServerSHA256: strings.Repeat("0", 64)}
	if err := os.Mkdir(cfg.JournalDir, 0700); err != nil {
		t.Fatal(err)
	}
	if signal == "term-observer" {
		raw, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
		if err != nil {
			t.Fatal(err)
		}
		cfg.BootID = strings.TrimSpace(string(raw))
		cfg.Observer = &observerConfig{Socket: dir + "/waiting", UID: 59244}
		if cfg.Observer.UID == uint32(os.Geteuid()) {
			cfg.Observer.UID++
		}
		// A pending batch forces the live observer through its startup drain.
		// The isolated resolver below sends SIGTERM while collection is active.
		journal, err := producer.Open(cfg.JournalDir, cfg.WorkerID, cfg.BootID)
		if err != nil {
			t.Fatal(err)
		}
		rows, err := readBatch(strings.NewReader(first))
		if err != nil {
			t.Fatal(err)
		}
		rows[0].BootID = cfg.BootID
		rows[0].Kind, rows[0].WorkloadID = "workload_start", "work"
		if err := journal.Append(rows); err != nil {
			t.Fatal(err)
		}
		if err := journal.Close(); err != nil {
			t.Fatal(err)
		}
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for path, b := range map[string][]byte{
		dir + "/config": data,
		cfg.CertFile:    pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]}),
		cfg.KeyFile:     pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}),
	} {
		if err := os.WriteFile(path, b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	sig := syscall.SIGINT
	if strings.HasPrefix(signal, "term") {
		sig = syscall.SIGTERM
	}
	release := make(chan struct{})
	defer close(release)
	stop := sync.OnceFunc(func() {
		if err := syscall.Kill(os.Getpid(), sig); err != nil {
			t.Error(err)
		}
	})
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		stop()
		select {
		case <-release:
		case <-ctx.Done():
		}
		return nil, context.Canceled
	}}
	err = run(dir + "/config")
	if cfg.Observer != nil {
		if err != nil {
			t.Fatal("observer termination returned error", err)
		}
	} else if !errors.Is(err, context.Canceled) {
		t.Fatal("lost cancellation", err)
	}
	j, err := producer.Open(cfg.JournalDir, cfg.WorkerID, cfg.BootID)
	if err != nil {
		t.Fatal("journal still locked", err)
	}
	defer j.Close()
	entries, err := os.ReadDir(cfg.JournalDir)
	if err != nil || len(entries) != 3 || entries[0].Name() != ".openshell-meter.reserve" ||
		entries[1].Name() != "ack" || entries[2].Name() != "batch-0000000000000000001" {
		t.Fatal("lost pending input", entries, err)
	}
}
