//go:build darwin || linux

package main

import (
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
