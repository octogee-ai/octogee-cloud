//go:build darwin || linux

package main

import (
	"encoding/json"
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

func TestCorrectInitialMeterIdentity(t *testing.T) {
	dir := t.TempDir()
	cfg := config{WorkerID: "wrong", BootID: "bad", JournalDir: dir + "/journal", CAFile: dir + "/offline", CertFile: dir + "/cert", KeyFile: dir + "/key"}
	if err := os.Mkdir(cfg.JournalDir, 0700); err != nil {
		t.Fatal(err)
	}
	const first = `[{"version":1,"environment":"test","workerId":"node","bootId":"boot","sequence":1,
 "tenantId":"owner","builderId":"builder","placementId":"lease","epoch":1,
 "attemptId":"a","kind":"allocation_start","unixMs":1000,"monotonicMs":10}]`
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
