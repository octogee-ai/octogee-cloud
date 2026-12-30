package prestopflush

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/homearchive"
)

type checkpointRoundTripFunc func(*http.Request) (*http.Response, error)

func (f checkpointRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestPreStopHomeCheckpointStreamsTarZstWhenConfigured(t *testing.T) {
	homeDir := t.TempDir()
	openclawDir := filepath.Join(homeDir, ".openclaw")
	if err := os.MkdirAll(openclawDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(homeDir, "checkpoint.txt"), []byte("saved-on-prestop"), 0o600); err != nil {
		t.Fatal(err)
	}

	var uploaded []byte
	client := &http.Client{
		Transport: checkpointRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Method != http.MethodPut {
				return &http.Response{StatusCode: http.StatusMethodNotAllowed, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(""))}, nil
			}
			b, err := io.ReadAll(r.Body)
			_ = r.Body.Close()
			if err != nil {
				return nil, err
			}
			uploaded = b
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(""))}, nil
		}),
	}

	lookup := func(k string) string {
		switch k {
		case "HOME":
			return homeDir
		case "OPENCLAW_DIR":
			return openclawDir
		case "OCTOGEE_HOME_CHECKPOINT_PUT_URL":
			return "https://storage.googleapis.com/bucket/prestop.tar.zst"
		}
		return ""
	}

	archiveFn := buildBestEffortHomeCheckpoint(lookup, openclawDir, client, func(string) {})
	if archiveFn == nil {
		t.Fatal("expected non-nil archiveFn when OCTOGEE_HOME_CHECKPOINT_PUT_URL is set")
	}

	res := RunGatewayPreStopFlush(context.Background(), GatewayPreStopFlushDeps{
		GatewayID:    "gw-1",
		GatewayClass: "isolated",
		ArchiveHome:  archiveFn,
	})
	if !res.OK {
		t.Fatalf("expected OK=true, got %+v", res)
	}
	if len(uploaded) == 0 {
		t.Fatal("expected tar.zst archive uploaded")
	}
	dst := t.TempDir()
	if err := homearchive.ExtractHomeArchive(context.Background(), bytes.NewReader(uploaded), dst); err != nil {
		t.Fatalf("extract checkpoint archive: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dst, "checkpoint.txt"))
	if err != nil || string(got) != "saved-on-prestop" {
		t.Fatalf("restored checkpoint.txt = %q, err=%v", string(got), err)
	}
}

func TestPreStopHomeCheckpointIsBestEffortOnFailure(t *testing.T) {
	res := RunGatewayPreStopFlush(context.Background(), GatewayPreStopFlushDeps{
		GatewayID:    "gw-1",
		GatewayClass: "isolated",
		FlushFiles:   func(context.Context) error { return nil },
		ArchiveHome:  func(context.Context) error { return errors.New("gcs timeout") },
	})
	if !res.OK {
		t.Fatalf("best-effort home-archive failure must not fail overall prestop flush: %+v", res)
	}
	foundStep := false
	for _, st := range res.Steps {
		if st.Name == "home-archive" {
			foundStep = true
			if st.Status != "failed" || !strings.Contains(st.Error, "gcs timeout") {
				t.Fatalf("unexpected home-archive step: %+v", st)
			}
		}
	}
	if !foundStep {
		t.Fatalf("expected home-archive step recorded in %+v", res.Steps)
	}
}
