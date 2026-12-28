package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestRepeatedInitFailureIsReportedWithItsLastLines(t *testing.T) {
	b := bundleFixture()
	b.RenderedAt = 100
	b.Init.Env["OPENCLAW_AGENT_STORE_DSN"] = "postgres://gw:hunter2@db/store"
	h := newAgentHarness(func() (int, any) { return runtimeReplyBody(b, nil) }, newAtomicClock(1_000), nil, nil, nil, "")
	exitCode := 1
	attempt := 0
	output := dockerMultiplexFrame(1, "preparing storage\n")
	output = append(output, dockerMultiplexFrame(2, "token gwto\x1b[1mken\n(node:PID) store postgres://gw:hunter2@db/store\n\x1b[31minstall: cannot open '/octogee/scripts/secret-resolver.mjs' for reading: Permission denied\x1b[0m\n")...)
	h.docker.override = func(_ context.Context, _, reqPath string, _ any, _ map[string]string) (*DockerResponse, bool, error) {
		switch {
		case strings.HasSuffix(reqPath, "fix-perms/wait"):
			return &DockerResponse{Status: 200, Raw: fmt.Appendf(nil, `{"StatusCode":%d}`, exitCode)}, true, nil
		case strings.Contains(reqPath, "fix-perms/logs?"):
			attempt++
			return &DockerResponse{Status: 200, Raw: bytes.ReplaceAll(output, []byte("PID"), fmt.Appendf(nil, "%03d", attempt))}, true, nil
		}
		return nil, false, nil
	}
	state := InitialAgentState()
	converge := func() error {
		t.Helper()
		var err error
		state, err = ConvergeOnce(t.Context(), h.d, state, nil, nil)
		return err
	}
	reported := func() *GatewayVmInitFailure {
		t.Helper()
		var body GatewayVmRuntimeRequest
		calls := h.callsBySuffix(vmRuntimeRoute)
		if err := json.Unmarshal([]byte(calls[len(calls)-1].Body), &body); err != nil || body.Images == nil {
			t.Fatalf("runtime request without images: %v", err)
		}
		return body.Images.InitFailure
	}

	const cause = "install: cannot open '/octogee/scripts/secret-resolver.mjs' for reading: Permission denied"
	for range 3 {
		if err := converge(); err == nil || !strings.Contains(err.Error(), cause) {
			t.Fatalf("init failure lost its cause: %v", err)
		}
	}
	got := reported()
	if got == nil || got.Failures != 2 || got.BundleVersion != b.Version || got.RenderedAt != 100 || !strings.Contains(got.Error, "exited 1") || !strings.HasSuffix(got.Error, cause) {
		t.Fatalf("unexpected report: %+v", got)
	}
	for _, secret := range []string{"gwtoken", "hunter2", "\x1b"} {
		if strings.Contains(got.Error, secret) {
			t.Fatalf("report contains %q: %s", secret, got.Error)
		}
	}

	b.RenderedAt = 200
	for range 2 {
		if converge() == nil {
			t.Fatal("init failure ignored")
		}
	}
	if got = reported(); got == nil || got.Failures != 1 || got.RenderedAt != 200 {
		t.Fatalf("a new bundle kept the old count: %+v", got)
	}
	output = dockerMultiplexFrame(2, "chown: changing ownership of '/home/node': Operation not permitted\n")
	for range 2 {
		if converge() == nil {
			t.Fatal("init failure ignored")
		}
	}
	if got = reported(); got == nil || got.Failures != 1 || !strings.Contains(got.Error, "Operation not permitted") {
		t.Fatalf("a different error kept the old count: %+v", got)
	}

	output = nil
	for _, exitCode = range []int{1, 137, 1, 137} {
		if converge() == nil {
			t.Fatal("init failure ignored")
		}
	}
	if got = reported(); got == nil || got.Failures != 1 {
		t.Fatalf("a different exit code kept the old count: %+v", got)
	}

	exitCode = 0
	for range 2 {
		if err := converge(); err != nil {
			t.Fatal(err)
		}
	}
	if got = reported(); got != nil {
		t.Fatalf("a successful init still reports a failure: %+v", got)
	}
}
