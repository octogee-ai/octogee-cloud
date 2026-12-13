package main

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestDesktopControlActionsAndTimeouts(t *testing.T) {
	var mu sync.Mutex
	var requests []string
	client, _ := newPipeHTTPClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, r.Method+" "+r.URL.Path)
		mu.Unlock()
		if r.URL.Path == "/stop" {
			w.WriteHeader(500)
			_, _ = w.Write([]byte("systemctl failed"))
			return
		}
		_, _ = w.Write([]byte("{}"))
	}))

	ctrl := createDesktopControlWithClient(client)
	if err := ctrl.Run(context.Background(), "freeze"); err != nil {
		t.Fatal(err)
	}
	if err := ctrl.Run(context.Background(), "thaw"); err != nil {
		t.Fatal(err)
	}
	if err := ctrl.Run(context.Background(), "stop"); err == nil || !strings.Contains(err.Error(), "systemctl failed") {
		t.Fatalf("expected systemctl failed, got %v", err)
	}
	if !reflect.DeepEqual(requests, []string{"POST /freeze", "POST /thaw", "POST /stop"}) {
		t.Fatalf("unexpected requests: %v", requests)
	}

	if DesktopActionTimeout("start") != 23*time.Minute {
		t.Fatalf("start timeout = %s", DesktopActionTimeout("start"))
	}
	if DesktopActionTimeout("reconcile-tools") != 21*time.Minute {
		t.Fatalf("reconcile-tools timeout = %s", DesktopActionTimeout("reconcile-tools"))
	}
	if DesktopActionTimeout("freeze") != 60*time.Second {
		t.Fatalf("freeze timeout = %s", DesktopActionTimeout("freeze"))
	}
}

func TestDesktopControlRecoveryAndTools(t *testing.T) {
	sample := GatewayVmBootRecoverySample{
		CurrentPointID: strPtr("image-new-" + strings.Repeat("a", 32)),
		RetainedPoints: 1,
		Ready:          true,
		BundleVersion:  "v1",
		FreeBytes:      3 * 1024 * 1024 * 1024,
	}
	var recoveryBody any = sample
	var toolsBody any = map[string]any{"rebuildable": true}

	client, _ := newPipeHTTPClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/accept-home-recovery" {
			_ = json.NewEncoder(w).Encode(recoveryBody)
			return
		}
		if r.URL.Path == "/record-tools" {
			_ = json.NewEncoder(w).Encode(toolsBody)
			return
		}
		w.WriteHeader(404)
	}))

	ctrl := createDesktopControlWithClient(client)
	gotSample, err := ctrl.Recovery(context.Background())
	if err != nil || !reflect.DeepEqual(gotSample, sample) {
		t.Fatalf("Recovery = %+v, %v", gotSample, err)
	}
	badSample := sample
	badSample.RetainedPoints = -1
	recoveryBody = badSample
	if _, err := ctrl.Recovery(context.Background()); err == nil || !strings.Contains(err.Error(), "malformed") {
		t.Fatalf("expected malformed error, got %v", err)
	}

	gotTools, err := ctrl.Tools(context.Background())
	if err != nil || !gotTools.Rebuildable {
		t.Fatalf("Tools = %+v, %v", gotTools, err)
	}
	toolsBody = map[string]any{"rebuildable": "yes"}
	if _, err := ctrl.Tools(context.Background()); err == nil || !strings.Contains(err.Error(), "malformed") {
		t.Fatalf("expected malformed tools error, got %v", err)
	}
}
