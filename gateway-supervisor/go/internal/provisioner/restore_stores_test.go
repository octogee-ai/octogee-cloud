package provisioner

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
)

type batchedArchiveFixture struct {
	runtimerestore.AnchorOps
	archives          map[string][]byte
	queryWithValCalls atomic.Int32
}

func (f *batchedArchiveFixture) TransferTranscripts(context.Context, fleetbroker.AgentAnchor, fleetbroker.AgentAnchor) error {
	return nil
}

func (f *batchedArchiveFixture) QueryPostgresStore(_ context.Context, _ runtimerestore.PostgresAnchor, _ string) ([]map[string]any, error) {
	rows := make([]map[string]any, 0, len(f.archives))
	for name, data := range f.archives {
		rows = append(rows, map[string]any{
			"archive_name":   name,
			"archive_sha256": fmt.Sprintf("%x", sha256.Sum256(data)),
		})
	}
	return rows, nil
}

func (f *batchedArchiveFixture) QueryWithValues(_ context.Context, _ runtimerestore.PostgresAnchor, query string, values ...string) ([]map[string]any, error) {
	f.queryWithValCalls.Add(1)
	if !strings.Contains(query, "WHERE archive_name IN") {
		return nil, fmt.Errorf("expected batched IN query, got %s", query)
	}
	out := make([]map[string]any, 0, len(values))
	for _, name := range values {
		data, ok := f.archives[name]
		if !ok {
			continue
		}
		out = append(out, map[string]any{
			"archive_name": name,
			"data":         base64.StdEncoding.EncodeToString(data),
		})
	}
	return out, nil
}

type nativeBatchArchiveFixture struct {
	batchedArchiveFixture
	nativeBatchCalls atomic.Int32
}

func (f *nativeBatchArchiveFixture) FetchSessionTranscriptArchives(_ context.Context, _ runtimerestore.PostgresAnchor, names []string) (map[string][]byte, error) {
	f.nativeBatchCalls.Add(1)
	out := make(map[string][]byte, len(names))
	for _, name := range names {
		if data, ok := f.archives[name]; ok {
			out[name] = data
		}
	}
	return out, nil
}

func TestPublishArchivesBatchesBlobQueries(t *testing.T) {
	archives := map[string][]byte{
		"s1.jsonl.reset.2026-12-13":   []byte("archive-one"),
		"s2.jsonl.reset.2026-12-13":   []byte("archive-two"),
		"s3.jsonl.deleted.2026-12-13": []byte("archive-three"),
		"s4.jsonl.reset.2026-12-14":   []byte("archive-four"),
		"s5.jsonl.deleted.2026-12-14": []byte("archive-five"),
	}
	dst := fleetbroker.AgentAnchor{
		AgentID: freshCoach,
		StoreID: "22222222-2222-4222-8222-222222222222",
		Schema:  "new_agent",
	}

	t.Run("QueryWithValuesBatch", func(t *testing.T) {
		root := t.TempDir()
		fix := &batchedArchiveFixture{archives: archives}
		s := freshStores{root: root, ops: fix}
		if err := s.publishArchives(context.Background(), dst); err != nil {
			t.Fatalf("publishArchives failed: %v", err)
		}
		if got := fix.queryWithValCalls.Load(); got != 1 {
			t.Fatalf("expected 1 batched QueryWithValues call for %d archives, got %d", len(archives), got)
		}
		for name, want := range archives {
			got, err := os.ReadFile(filepath.Join(root, "agents", dst.AgentID, "sessions", name))
			if err != nil || string(got) != string(want) {
				t.Fatalf("archive %s mismatch: got=%q err=%v", name, got, err)
			}
		}
	})

	t.Run("NativeBatchReader", func(t *testing.T) {
		root := t.TempDir()
		fix := &nativeBatchArchiveFixture{batchedArchiveFixture: batchedArchiveFixture{archives: archives}}
		s := freshStores{root: root, ops: fix}
		if err := s.publishArchives(context.Background(), dst); err != nil {
			t.Fatalf("publishArchives native batch failed: %v", err)
		}
		if got := fix.nativeBatchCalls.Load(); got != 1 {
			t.Fatalf("expected 1 FetchSessionTranscriptArchives call, got %d", got)
		}
		if got := fix.queryWithValCalls.Load(); got != 0 {
			t.Fatalf("expected 0 fallback QueryWithValues calls, got %d", got)
		}
	})
}
