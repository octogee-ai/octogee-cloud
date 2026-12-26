package migration

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
)

func TestCompareRuntimeDetectsAotLayerDiffs(t *testing.T) {
	blobs := map[string][]byte{}
	put := func(v any) map[string]any {
		data, ok := v.([]byte)
		if !ok {
			data, _ = json.Marshal(v)
		}
		hash := fmt.Sprintf("sha256:%x", sha256.Sum256(data))
		blobs[hash] = data
		return map[string]any{"digest": hash, "size": len(data)}
	}
	layer := func(name, content string) (map[string]any, string) {
		var raw, compressed bytes.Buffer
		tw := tar.NewWriter(&raw)
		if err := tw.WriteHeader(&tar.Header{Name: name, Size: int64(len(content)), Mode: 0o644}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		gz := gzip.NewWriter(&compressed)
		if _, err := gz.Write(raw.Bytes()); err != nil {
			t.Fatal(err)
		}
		if err := gz.Close(); err != nil {
			t.Fatal(err)
		}
		return put(compressed.Bytes()), fmt.Sprintf("sha256:%x", sha256.Sum256(raw.Bytes()))
	}
	common, base := layer("usr/local/bin/openclaw", "same")
	build := func(name, content string) string {
		suffix, diff := layer(name, content)
		cfg := put(map[string]any{
			"config":       map[string]any{"Env": []any{"PATH=/usr/local/bin:/usr/bin:/bin"}, "Entrypoint": []string{"/entrypoint"}},
			"os":           "linux",
			"architecture": "amd64",
			"rootfs":       map[string]any{"type": "layers", "diff_ids": []string{base, diff}},
		})
		manifest := put(map[string]any{"schemaVersion": 2, "layers": []any{common, suffix}, "config": cfg})
		return manifest["digest"].(string)
	}
	read := func(_ context.Context, kind, digest string, _ int64) ([]byte, error) {
		b, ok := blobs[digest]
		if !ok {
			return nil, fmt.Errorf("missing %s %s", kind, digest)
		}
		return b, nil
	}

	src := build("opt/openclaw-aot/openclaw", "elf-v1")
	dstSame := build("app/docs/readme.txt", "changed")
	dstAotBin := build("opt/openclaw-aot/openclaw", "elf-v2")
	dstAotRuntime := build("opt/openclaw-aot/runtime/dist/index.js", "js-v2")
	dstAotWhiteout := build("opt/openclaw-aot/.wh.openclaw", "")

	if err := CompareRuntime(t.Context(), read, read, src, dstSame); !errors.Is(err, ErrRuntimeDifferent) {
		t.Fatalf("expected ErrRuntimeDifferent when src has opt/openclaw-aot/openclaw and dst does not, got %v", err)
	}
	srcNeutral := build("app/docs/readme.txt", "old")
	if err := CompareRuntime(t.Context(), read, read, srcNeutral, dstSame); err != nil {
		t.Fatalf("expected identical runtime for non-runtime diff, got %v", err)
	}
	for name, dst := range map[string]string{
		"aot binary":  dstAotBin,
		"aot runtime": dstAotRuntime,
	} {
		if err := CompareRuntime(t.Context(), read, read, src, dst); !errors.Is(err, ErrRuntimeDifferent) {
			t.Fatalf("%s: expected ErrRuntimeDifferent, got %v", name, err)
		}
	}
	if err := CompareRuntime(t.Context(), read, read, src, dstAotWhiteout); !errors.Is(err, ErrRuntimeBudget) {
		t.Fatalf("aot whiteout: expected ErrRuntimeBudget, got %v", err)
	}
}
