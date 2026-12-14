package edgeroutes

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/workspace"
)

func importTestWorkspace(t *testing.T) (root, target string) {
	t.Helper()
	root = t.TempDir()
	target = filepath.Join(root, "alice")
	if err := os.MkdirAll(target, 0700); err != nil {
		t.Fatal(err)
	}
	gitForImportTest(t, target, "init", "--quiet", "--initial-branch", "main")
	importTestCommit(t, target, map[string]string{"README.md": "original\n"})
	return
}

// Serve only the durable boundary. Source inspection, staging, local Git,
// config writes and recovery all go through the normal edge implementation.
type importTestBroker struct {
	record, identity                                        importObject
	failIdentity, failCleanup, stagingDeleted, blobsDeleted bool
}

func testImportBlob(data []byte, mime string) importObject {
	sha := strings.TrimPrefix(sha256Prefixed(data), "sha256:")
	return importObject{"type": "blob", "sha256": sha, "gcsPath": "customers/alice/.objects/" + sha, "size": len(data), "mimeType": mime, "uploadedAt": importNow()}
}

func (b *importTestBroker) serve(t *testing.T, w http.ResponseWriter, r *http.Request, lane string) {
	t.Helper()
	decode := func() importObject {
		var m importObject
		if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
			t.Error(err)
		}
		return m
	}
	switch r.Method + " " + lane {
	case "PUT records":
		b.record = decode()
	case "GET records":
		_ = json.NewEncoder(w).Encode(b.record)
		return
	case "GET identity":
		_ = json.NewEncoder(w).Encode(b.identity)
		return
	case "PATCH identity":
		if b.record["previousIdentity"] == nil || !validImportCommit(b.record["importCommit"]) {
			t.Error("identity changed before recovery checkpoint")
		}
		if b.failIdentity {
			http.Error(w, "interrupted", 503)
			return
		}
		b.identity, _ = importMergePatch(b.identity, decode())
	case "PUT identity":
		b.identity = decode()
	case "DELETE staging":
		b.stagingDeleted = true
	case "PUT blobs":
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		entry := testImportBlob(body, r.Header.Get("x-agent-import-mime"))
		if r.URL.Query().Get("path") == "mismatch.bin" {
			entry["gcsPath"] = "customers/alice/agent-imports/staging/mismatch.bin"
		}
		_ = json.NewEncoder(w).Encode(entry)
		return
	case "DELETE blobs":
		if b.failCleanup {
			http.Error(w, "interrupted", 503)
			return
		}
		b.blobsDeleted = true
	default:
		t.Error("unexpected call", r.Method, lane)
	}
	w.WriteHeader(204)
}

func (b *importTestBroker) exercise(t *testing.T, rt *defaultAgentImportRuntime, target, id, hash string, policy importObject) {
	t.Helper()
	ctx := t.Context()
	const coach = "octogee-alice-coach"
	agent := importObject{"name": "coach", "skipBootstrap": true}
	rt.invokeConfig = func(ctx context.Context, method string, args importObject) (json.RawMessage, error) {
		switch method {
		case "config.get":
			return json.Marshal(importObject{"hash": "base", "config": importObject{"agents": importObject{"entries": importObject{coach: agent}}}})
		case "config.patch":
			var body struct {
				Agents struct{ Entries map[string]importObject }
			}
			if err := json.Unmarshal([]byte(args["raw"].(string)), &body); err != nil {
				return nil, err
			}
			if b.record["previousRuntime"] == nil {
				return nil, errors.New("config patch before checkpoint")
			}
			agent, _ = importMergePatch(agent, body.Agents.Entries[coach])
		case "health":
		default:
			return nil, errors.New("unexpected method")
		}
		return nil, nil
	}
	original := importObject{"name": "Before", "persona": nil, "emoji": "x"}
	b.identity = original
	head := func() string { return gitForImportTest(t, target, "rev-parse", "HEAD") }
	check := func(status, contents string) {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(target, "README.md"))
		if err != nil || string(data) != contents || b.record["status"] != status {
			t.Fatalf("expected %s and %q, got %v and %q: %v", status, contents, b.record["status"], data, err)
		}
	}
	initial := head()
	j := importJournal{rt: rt, id: id, slug: "alice"}
	if _, err := j.storeBlob(ctx, "mismatch.bin", []byte("abc"), "application/octet-stream"); err == nil {
		t.Fatal("accepted a staging path in a durable workspace")
	}

	_, err := rt.Apply(ctx, id, "u2", hash, policy)
	wantImportError(t, err, "forbidden")
	_, err = rt.Apply(ctx, id, "u1", "other", policy)
	wantImportError(t, err, "approval_mismatch")
	_, err = rt.Apply(ctx, id, "u1", hash, importObject{"preserveConvergedContextFiles": false})
	wantImportError(t, err, "workspace_policy_changed")
	check("previewed", "original\n")
	done, err := beginImportMutation("u1")
	if err != nil {
		t.Fatal(err)
	}
	_, err = rt.Abandon(ctx, id, "u1")
	done()
	wantImportError(t, err, "workspace_busy")
	b.failIdentity = true
	if _, err = rt.Apply(ctx, id, "u1", hash, policy); err == nil {
		t.Fatal("lost identity write returned success")
	}
	check("failed", "imported\n")
	imported := head()
	manifest, err := workspace.ParseManifest("customers/alice/"+workspace.ManifestObjectSuffix, gitForImportTest(t, target, "show", "HEAD:"+workspace.ManifestObjectSuffix))
	if err != nil || manifest["pic.bin"].Size != 2 || manifest["pic.bin"].SHA256 == "" {
		t.Fatal("unreadable published blob", err)
	}

	if b.stagingDeleted || imported == initial || b.record["importCommit"] != imported {
		t.Fatal("workspace receipt not recoverable", b.record["error"])
	}
	_, err = rt.Abandon(ctx, id, "u1")
	wantImportError(t, err, "invalid_import_state")
	b.failIdentity = false
	for range 2 {
		if _, err = rt.Apply(ctx, id, "u1", hash, policy); err != nil {
			t.Fatal(err)
		}
		check("complete", "imported\n")
		if head() != imported || !b.stagingDeleted || b.identity["name"] != "Demo" || agent["skipBootstrap"] != false || agent["timeoutSeconds"] != float64(10) {
			t.Fatal("incomplete or repeated apply", b.identity, agent)
		}
	}
	stamp := b.record["completedAt"]
	b.record["completedAt"] = time.Now().Add(-8 * 24 * time.Hour).Format(time.RFC3339Nano)
	_, err = rt.Rollback(ctx, id, "u1")
	wantImportError(t, err, "rollback_window_closed")
	b.record["completedAt"] = stamp
	b.failCleanup = true
	if _, err = rt.Rollback(ctx, id, "u1"); err == nil {
		t.Fatal("lost cleanup returned success")
	}
	check("rollback_failed", "original\n")
	restored := head()
	if restored == imported || b.record["rollbackCommit"] != restored || b.blobsDeleted {
		t.Fatal("missing rollback checkpoint")
	}
	b.failCleanup = false
	for range 2 {
		if _, err = rt.Rollback(ctx, id, "u1"); err != nil {
			t.Fatal(err)
		}
		check("rolled_back", "original\n")
		if head() != restored || !b.blobsDeleted || !reflect.DeepEqual(b.identity, original) || !reflect.DeepEqual(agent, importObject{"name": "coach", "skipBootstrap": true}) {
			t.Fatal("incomplete or repeated rollback", agent, b.identity)
		}
	}
	if out := gitForImportTest(t, target, "status", "--porcelain"); strings.TrimSpace(out) != "" {
		t.Fatal("dirty rollback", out)
	}
}
