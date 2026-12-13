package main

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

func TestBootRecoveryReport(t *testing.T) {
	sample := GatewayVmBootRecoverySample{
		CurrentPointID: strPtr("image-new-" + strings.Repeat("a", 32)),
		RetainedPoints: 1,
		Ready:          true,
		BundleVersion:  "v1",
		FreeBytes:      3 * 1024 * 1024 * 1024,
	}

	makeFixture := func() (*VmAgentDeps, *logCapture, *[]string, *bool, *error, *GatewayVmBootRecoverySample, *http.Response) {
		logs := &logCapture{}
		points := []string{}
		recSample := sample
		var recErr error
		legacyReady := true
		surgeResp := jsonResponse(200, map[string]any{
			"ready": true, "openclawUp": true, "brokerProfilesSettled": true,
			"dashboardBridgeReady": true, "handoffReleased": true,
			"runtimeStatus": "ready", "prelaunchState": "serving",
		})
		_ = legacyReady
		eng := &fakeDocker{}
		eng.containers = map[string]*fakeContainerEntry{
			"octogee-gateway": {
				Running: true,
				Config: map[string]any{
					"Labels": map[string]string{
						"ai.octogee.bundle-version": "v1",
						"ai.octogee.gateway-id":     "b-x",
					},
				},
			},
		}
		mfs := newMockHomeFs()
		mfs.listDirFn = func(string) ([]string, error) { return points, nil }
		d := &VmAgentDeps{
			GatewayID: "b-x",
			StateRoot: "/srv/octogee",
			Log:       logs.fn(),
			Engine:    eng,
			Fs: newFakeAgentFs(func(string) (GatewayVmDiskSample, error) {
				return GatewayVmDiskSample{SizeBytes: 10 * 1024 * 1024 * 1024, FreeBytes: recSample.FreeBytes}, nil
			}),
			HTTPClient: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
				return surgeResp, nil
			}),
			Home: HomeBundle{
				Fs: mfs,
				Desktop: DesktopControl{
					Recovery: func(context.Context) (GatewayVmBootRecoverySample, error) {
						if recErr != nil {
							return GatewayVmBootRecoverySample{}, recErr
						}
						return recSample, nil
					},
				},
			},
		}
		return d, logs, &points, &legacyReady, &recErr, &recSample, surgeResp
	}

	d, logs, _, _, _, _, _ := makeFixture()
	got := BootRecoveryReport(context.Background(), d)
	if got == nil || !reflect.DeepEqual(*got, sample) {
		t.Fatalf("got = %+v", got)
	}
	if len(logs.entries) != 1 || logs.entries[0].msg != "[vm-agent] boot recovery ready=true retainedPoints=1 freeGiB=3 bundle=v1" {
		t.Fatalf("logs = %+v", logs.entries)
	}
	_ = BootRecoveryReport(context.Background(), d)
	if len(logs.entries) != 1 {
		t.Fatalf("expected deduplicated log, got %+v", logs.entries)
	}

	d2, logs2, _, _, recErr2, recSample2, _ := makeFixture()
	*recErr2 = errors.New("unverified snapshot")
	got2 := BootRecoveryReport(context.Background(), d2)
	if got2 == nil || got2.Ready || got2.RetainedPoints != 1000 {
		t.Fatalf("failed recovery got %+v", got2)
	}
	_ = BootRecoveryReport(context.Background(), d2)
	if len(logs2.matching("unavailable")) != 1 {
		t.Fatalf("expected persistent failure logged once, got %+v", logs2.entries)
	}
	*recErr2 = nil
	recSample2.Ready = false
	recSample2.FreeBytes = 1024 * 1024 * 1024
	_ = BootRecoveryReport(context.Background(), d2)
	if !logs2.contains("boot recovery ready=false retainedPoints=1 freeGiB=1 bundle=v1") {
		t.Fatalf("expected updated log, got %+v", logs2.entries)
	}

	d3, _, points3, _, recErr3, _, _ := makeFixture()
	*recErr3 = &DesktopControlError{Status: 400, Message: "desktop accept-home-recovery: HTTP 400: unknown action"}
	got3 := BootRecoveryReport(context.Background(), d3)
	if got3 == nil || !got3.Ready || got3.RetainedPoints != 0 || got3.CurrentPointID != nil {
		t.Fatalf("legacy ready failed: %+v", got3)
	}
	*points3 = []string{"unverified-old-point"}
	got3b := BootRecoveryReport(context.Background(), d3)
	if got3b == nil || got3b.Ready || got3b.RetainedPoints != 1 {
		t.Fatalf("legacy with point should be unready: %+v", got3b)
	}
	*points3 = []string{}
	d3.HTTPClient = roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return jsonResponse(200, map[string]any{"ready": false}), nil
	})
	got3c := BootRecoveryReport(context.Background(), d3)
	if got3c == nil || got3c.Ready {
		t.Fatalf("legacy not ready should be false: %+v", got3c)
	}
}
