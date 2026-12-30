package sleepdriver

import (
	"context"
	"errors"
	"testing"
)

func TestNoopDriverContract(t *testing.T) {
	var drv SandboxSleepDriver = NewNoopDriver()

	if drv.Name() != NoopDriverName {
		t.Fatalf("Name() = %q, want %q", drv.Name(), NoopDriverName)
	}
	if !IsNoop(drv) {
		t.Fatal("IsNoop(NewNoopDriver()) = false, want true")
	}
	if !IsNoop(nil) {
		t.Fatal("IsNoop(nil) = false, want true")
	}

	target := GatewaySleepTarget{
		GatewayID:  "gw-starter-1",
		Namespace:  "default",
		SleepEpoch: 1,
		WakeMode:   "snapshot",
	}

	if _, err := drv.Freeze(context.Background(), target); !errors.Is(err, ErrSleepUnsupported) {
		t.Fatalf("Freeze() err = %v, want ErrSleepUnsupported", err)
	}
	if _, err := drv.Restore(context.Background(), target, SnapshotRef{Driver: NoopDriverName}); !errors.Is(err, ErrSleepUnsupported) {
		t.Fatalf("Restore() err = %v, want ErrSleepUnsupported", err)
	}
	if err := drv.DeleteSnapshot(context.Background(), target, SnapshotRef{Driver: NoopDriverName, ID: "snap-1"}); err != nil {
		t.Fatalf("DeleteSnapshot() err = %v, want nil", err)
	}
}

func TestNewFromConfigSelection(t *testing.T) {
	// Default (unset) and explicit "noop" stay strictly noop even with nil K8s client.
	for _, raw := range []string{"", "noop", "NOOP"} {
		cfg := ConfigFromLookup(func(k string) string {
			if k == "SLEEP_DRIVER" {
				return raw
			}
			return ""
		})
		drv, err := NewFromConfig(cfg, nil, nil)
		if err != nil {
			t.Fatalf("NewFromConfig(%q) err = %v", raw, err)
		}
		if !IsNoop(drv) {
			t.Fatalf("NewFromConfig(%q) = %q, want noop", raw, drv.Name())
		}
	}

	// Non-noop drivers require a Kubernetes client and propagate storage config / idle ms.
	if _, err := NewFromConfig(EnvConfig{DriverName: GKEPodSnapshotDriverName}, nil, nil); err == nil {
		t.Fatal("expected error for gke-pod-snapshot without K8s client")
	}
	if _, err := NewFromConfig(EnvConfig{DriverName: K8sCheckpointDriverName}, nil, nil); err == nil {
		t.Fatal("expected error for k8s-checkpoint without K8s client")
	}
	if _, err := NewFromConfig(EnvConfig{DriverName: "bogus"}, nil, nil); err == nil {
		t.Fatal("expected error for unsupported SLEEP_DRIVER")
	}

	k8sClient := newTestKubeClient(t, "http://127.0.0.1:1", "prod")
	envMap := map[string]string{
		"SLEEP_DRIVER":                  "gke-pod-snapshot",
		"SLEEP_IDLE_MS":                 "600000",
		"SLEEP_SNAPSHOT_STORAGE_CONFIG": "octogee-gateway-snapshots",
	}
	gkeCfg := ConfigFromLookup(func(k string) string { return envMap[k] })
	if gkeCfg.IdleMs != 600000 || gkeCfg.SnapshotStorageConfig != "octogee-gateway-snapshots" {
		t.Fatalf("unexpected ConfigFromLookup: %+v", gkeCfg)
	}
	gkeDrv, err := NewFromConfig(gkeCfg, k8sClient, k8sClient.Transport)
	if err != nil {
		t.Fatalf("NewFromConfig(gke-pod-snapshot) err = %v", err)
	}
	if gkeDrv.Name() != GKEPodSnapshotDriverName {
		t.Fatalf("gkeDrv.Name() = %q, want %q", gkeDrv.Name(), GKEPodSnapshotDriverName)
	}
	if typed, ok := gkeDrv.(*GKEPodSnapshotDriver); !ok || typed.StorageConfigName() != "octogee-gateway-snapshots" {
		t.Fatalf("expected StorageConfigName=octogee-gateway-snapshots, got %T", gkeDrv)
	}

	ckptDrv, err := NewFromConfig(EnvConfig{DriverName: K8sCheckpointDriverName}, k8sClient, k8sClient.Transport)
	if err != nil {
		t.Fatalf("NewFromConfig(k8s-checkpoint) err = %v", err)
	}
	if ckptDrv.Name() != K8sCheckpointDriverName {
		t.Fatalf("ckptDrv.Name() = %q, want %q", ckptDrv.Name(), K8sCheckpointDriverName)
	}

	warmCfg := ConfigFromLookup(func(k string) string {
		switch k {
		case "SLEEP_DRIVER":
			return "warm-pool-gcs"
		case "WARM_POOL_HOME_GCS_BUCKET":
			return "octogee-warm-homes"
		default:
			return ""
		}
	})
	if warmCfg.DriverName != WarmPoolGCSDriverName || warmCfg.WarmPoolHomeGCSBucket != "octogee-warm-homes" {
		t.Fatalf("unexpected warm ConfigFromLookup: %+v", warmCfg)
	}
	warmDrv, err := NewFromConfig(warmCfg, k8sClient, k8sClient.Transport)
	if err != nil {
		t.Fatalf("NewFromConfig(warm-pool-gcs) err = %v", err)
	}
	if warmDrv.Name() != WarmPoolGCSDriverName {
		t.Fatalf("warmDrv.Name() = %q, want %q", warmDrv.Name(), WarmPoolGCSDriverName)
	}
	if _, err := NewFromConfig(EnvConfig{DriverName: WarmPoolGCSDriverName}, nil, nil); err == nil {
		t.Fatal("expected error for warm-pool-gcs without K8s client")
	}
}
