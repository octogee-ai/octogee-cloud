package openclawboot

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
)

type stubBootClient struct {
	claimFn    func() (fleetbroker.OpenClawBootClaim, error)
	completeFn func(fleetbroker.OpenClawBootClaimInput) error
	doctorFn   func(fleetbroker.OpenClawDoctorCompleteInput) error
	assertFn   func(fleetbroker.OpenClawDoctorAssertInput) error
}

func (s *stubBootClient) ClaimOpenClawBoot(context.Context, fleetbroker.OpenClawBootClaimInput) (fleetbroker.OpenClawBootClaim, error) {
	return s.claimFn()
}

func (s *stubBootClient) CompleteOpenClawBoot(_ context.Context, in fleetbroker.OpenClawBootClaimInput) error {
	if s.completeFn != nil {
		return s.completeFn(in)
	}
	return nil
}

func (s *stubBootClient) CompleteOpenClawDoctor(_ context.Context, in fleetbroker.OpenClawDoctorCompleteInput) error {
	if s.doctorFn != nil {
		return s.doctorFn(in)
	}
	return nil
}

func (s *stubBootClient) AssertOpenClawDoctor(_ context.Context, in fleetbroker.OpenClawDoctorAssertInput) error {
	if s.assertFn != nil {
		return s.assertFn(in)
	}
	return nil
}

func TestReadInstalledOpenClawBuild(t *testing.T) {
	dir := t.TempDir()
	distDir := filepath.Join(dir, "dist")
	if err := os.MkdirAll(distDir, 0o755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "openclaw.mjs")
	if err := os.WriteFile(target, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "openclaw-bin")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	commit := strings.Repeat("a", 40)
	if err := os.WriteFile(filepath.Join(distDir, "build-info.json"), []byte(`{"commit":"`+commit+`"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := ReadInstalledOpenClawBuild(link)
	if err != nil || got != commit {
		t.Fatalf("got=%q err=%v", got, err)
	}

	if err := os.WriteFile(filepath.Join(distDir, "build-info.json"), []byte(`{"commit":"bad"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadInstalledOpenClawBuild(link); err == nil || !strings.Contains(err.Error(), "has no source commit in dist/build-info.json") {
		t.Fatalf("expected invalid commit error, got %v", err)
	}
}

func TestRunPhaseStartWaitDoctorAndHealthy(t *testing.T) {
	build := strings.Repeat("b", 40)
	env := map[string]string{
		"GATEWAY_ID":        "shared-1",
		"BUILD_SHA":         "sha-123",
		"GATEWAY_IMAGE_TAG": "old-tag",
	}

	var gotClaim bool
	var gotHealthy fleetbroker.OpenClawBootClaimInput
	client := &stubBootClient{
		claimFn: func() (fleetbroker.OpenClawBootClaim, error) {
			gotClaim = true
			return fleetbroker.OpenClawBootClaim{Action: "start"}, nil
		},
		completeFn: func(in fleetbroker.OpenClawBootClaimInput) error {
			gotHealthy = in
			return nil
		},
	}

	var stderr bytes.Buffer
	code := RunWithIO(context.Background(), []string{"before-start"}, Options{
		LookupEnv:              func(k string) string { return env[k] },
		Client:                 client,
		InstalledOpenClawBuild: func() (string, error) { return build, nil },
	}, &stderr)
	if code != 0 || !gotClaim {
		t.Fatalf("before-start failed: code=%d stderr=%q", code, stderr.String())
	}

	code = RunWithIO(context.Background(), []string{"healthy"}, Options{
		LookupEnv:              func(k string) string { return env[k] },
		Client:                 client,
		InstalledOpenClawBuild: func() (string, error) { return build, nil },
	}, &stderr)
	if code != 0 || gotHealthy.ReleaseKey != "sha-123" || gotHealthy.OpenClawBuild != build {
		t.Fatalf("healthy failed: code=%d got=%+v", code, gotHealthy)
	}

	var logs []string
	notFoundClient := &stubBootClient{
		claimFn: func() (fleetbroker.OpenClawBootClaim, error) {
			return fleetbroker.OpenClawBootClaim{}, &fleetbroker.HTTPError{
				Status:  http.StatusNotFound,
				Message: "fleet-broker POST /internal/fleet/openclaw-boot/claim → 404",
			}
		},
		completeFn: func(fleetbroker.OpenClawBootClaimInput) error {
			return &fleetbroker.HTTPError{
				Status:  http.StatusNotFound,
				Message: "fleet-broker POST /internal/fleet/openclaw-boot/healthy → 404",
			}
		},
	}
	if err := RunPhase(context.Background(), "before-start", true, Options{
		LookupEnv:              func(k string) string { return env[k] },
		Client:                 notFoundClient,
		InstalledOpenClawBuild: func() (string, error) { return build, nil },
		Log:                    func(m string) { logs = append(logs, m) },
	}); err != nil {
		t.Fatalf("404 claim fallback failed: %v", err)
	}
	if err := RunPhase(context.Background(), "healthy", true, Options{
		LookupEnv:              func(k string) string { return env[k] },
		Client:                 notFoundClient,
		InstalledOpenClawBuild: func() (string, error) { return build, nil },
		Log:                    func(m string) { logs = append(logs, m) },
	}); err != nil {
		t.Fatalf("404 healthy fallback failed: %v", err)
	}
	if len(logs) != 2 {
		t.Fatalf("expected 2 fallback logs, got %v", logs)
	}

	sd := &fleetbroker.SourceDoctorRequest{
		RequestID:              "req-1",
		AgentIDs:               []string{"octogee-alice-coach"},
		HasPostgresAgentStores: true,
		PostgresAgentStores:    []fleetbroker.PostgresAgentStoreAnchor{{AgentID: "octogee-alice-coach", StoreID: "s1", Schema: "sch1"}},
	}
	calls := 0
	var order []string
	waitClient := &stubBootClient{
		claimFn: func() (fleetbroker.OpenClawBootClaim, error) {
			calls++
			if calls == 1 {
				return fleetbroker.OpenClawBootClaim{Action: "wait", SourceDoctor: sd}, nil
			}
			return fleetbroker.OpenClawBootClaim{Action: "doctor", SourceDoctor: sd}, nil
		},
		assertFn: func(fleetbroker.OpenClawDoctorAssertInput) error {
			order = append(order, "assert")
			return nil
		},
		doctorFn: func(in fleetbroker.OpenClawDoctorCompleteInput) error {
			order = append(order, "complete:"+in.RequestID)
			return nil
		},
	}
	now := time.Unix(1000, 0)
	if err := RunPhase(context.Background(), "before-start", true, Options{
		LookupEnv:              func(k string) string { return env[k] },
		Client:                 waitClient,
		InstalledOpenClawBuild: func() (string, error) { return build, nil },
		Log:                    func(string) {},
		Now:                    func() time.Time { return now },
		Wait: func(_ context.Context, d time.Duration) error {
			order = append(order, "wait")
			now = now.Add(d)
			return nil
		},
		RepairSourceDoctor: func(_ context.Context, _ fleetbroker.SourceDoctorRequest, _ string, assertCurrent func() error) error {
			if err := assertCurrent(); err != nil {
				return err
			}
			order = append(order, "doctor")
			return nil
		},
	}); err != nil {
		t.Fatalf("wait->doctor failed: %v", err)
	}
	if strings.Join(order, ",") != "wait,assert,doctor,complete:req-1" {
		t.Fatalf("order=%v", order)
	}

	now = time.Unix(1000, 0)
	timeoutClient := &stubBootClient{
		claimFn: func() (fleetbroker.OpenClawBootClaim, error) {
			return fleetbroker.OpenClawBootClaim{Action: "wait", SourceDoctor: sd}, nil
		},
	}
	err := RunPhase(context.Background(), "before-start", true, Options{
		LookupEnv:              func(k string) string { return env[k] },
		Client:                 timeoutClient,
		InstalledOpenClawBuild: func() (string, error) { return build, nil },
		Log:                    func(string) {},
		Now:                    func() time.Time { return now },
		Wait: func(_ context.Context, d time.Duration) error {
			now = now.Add(d)
			return nil
		},
	})
	if err == nil || !strings.Contains(err.Error(), "image proof wait timed out") {
		t.Fatalf("expected timeout error, got %v", err)
	}

	badClaim := &stubBootClient{
		claimFn: func() (fleetbroker.OpenClawBootClaim, error) {
			return fleetbroker.OpenClawBootClaim{Action: "doctor"}, nil
		},
	}
	err = RunPhase(context.Background(), "before-start", true, Options{
		LookupEnv:              func(k string) string { return env[k] },
		Client:                 badClaim,
		InstalledOpenClawBuild: func() (string, error) { return build, nil },
		Log:                    func(string) {},
	})
	if err == nil || err.Error() != "OpenClaw boot claim requested Doctor without a source request" {
		t.Fatalf("expected missing source request error, got %v", err)
	}

	stderr.Reset()
	code = RunWithIO(context.Background(), nil, Options{Log: func(string) {}}, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "[openclaw-boot] invalid OpenClaw boot phase: undefined") {
		t.Fatalf("missing phase: code=%d stderr=%q", code, stderr.String())
	}

	var nilErrClient = &stubBootClient{
		claimFn: func() (fleetbroker.OpenClawBootClaim, error) {
			return fleetbroker.OpenClawBootClaim{}, errors.New("unexpected")
		},
	}
	if err := RunPhase(context.Background(), "before-start", true, Options{
		LookupEnv:              func(k string) string { return env[k] },
		Client:                 nilErrClient,
		InstalledOpenClawBuild: func() (string, error) { return build, nil },
		Log:                    func(string) {},
	}); err == nil {
		t.Fatal("expected error")
	}
}
