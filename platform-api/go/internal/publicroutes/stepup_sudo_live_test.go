package publicroutes

import (
	"bufio"
	"bytes"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
)

// Runs the VM image's sudo, PAM stack and grant service in a container against
// this package's step-up handler. STEPUP_SUDO_IMAGE names the Arch Linux image.
func TestLiveStepUpGrantAuthorizesSudo(t *testing.T) {
	image := os.Getenv("STEPUP_SUDO_IMAGE")
	if image == "" {
		t.Skip("set STEPUP_SUDO_IMAGE to an Arch Linux image to run the VM image's sudo against this handler")
	}
	imageDir, err := filepath.Abs("../../../../desktop/image")
	if err != nil {
		t.Fatal(err)
	}

	store := newFakePublicStore()
	store.users["u-owner"] = &platformstate.PlatformUserRecord{UID: "u-owner", Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: "gw-1"}}
	store.users["u-other"] = &platformstate.PlatformUserRecord{UID: "u-other", Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: "gw-2"}}
	signedIn := func(uid string, ago time.Duration) (middleware.AuthUser, error) {
		authTime := time.Now().Add(-ago).Unix()
		return middleware.AuthUser{UID: uid, AuthTime: &authTime}, nil
	}
	mux := http.NewServeMux()
	mountPrefixed(mux, "/api/auth/step-up", NewStepUpAuthHandler(StepUpAuthDeps{
		Store: store,
		VerifyToken: func(_ context.Context, token string) (middleware.AuthUser, error) {
			switch token {
			case "fresh-user":
				return signedIn("u-owner", time.Minute)
			case "stale-user":
				return signedIn("u-owner", 6*time.Minute)
			case "other-user":
				return signedIn("u-other", time.Minute)
			}
			return middleware.AuthUser{}, middleware.ErrIdentityService
		},
	}))
	listener, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	api := &httptest.Server{Listener: listener, Config: &http.Server{Handler: mux}}
	api.Start()
	defer api.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", "run", "--rm",
		"--add-host=host.docker.internal:host-gateway",
		"-v", imageDir+":/src:ro",
		"-e", "API_PORT="+strconv.Itoa(listener.Addr().(*net.TCPAddr).Port),
		"-e", "FRESH_USER_TOKEN=fresh-user",
		"-e", "STALE_USER_TOKEN=stale-user",
		"-e", "OTHER_USER_TOKEN=other-user",
		"-e", "USER_UID=u-owner",
		"-e", "GATEWAY_ID=gw-1",
		image, "bash", "/src/test_stepup_sudo.sh")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("container run failed: %v\nstdout:\n%s\nstderr:\n%s", err, out, stderr.String())
	}
	observed := map[string]string{}
	scanner := bufio.NewScanner(bytes.NewReader(out))
	for scanner.Scan() {
		if step, result, ok := strings.Cut(scanner.Text(), "\t"); ok {
			observed[step] = result
		}
	}

	for _, want := range []struct{ step, result string }{
		{"before", "refused"},
		{"refusal-message", "1"},
		{"stale-sign-in", "sign_in_not_recent"},
		{"after-stale-sign-in", "refused"},
		{"other-user", "not_authorized"},
		{"after-other-user", "refused"},
		{"fresh-sign-in", "granted"},
		{"after-fresh-sign-in", "allowed"},
		{"sudo-runs-as", "0"},
		{"polkit-check", "allowed"},
		{"status", "granted"},
		{"grant-file", "root:600"},
		{"token-in-grant-file", "0"},
		{"octo-reads-grant", "refused"},
		{"octo-writes-grant", "refused"},
		{"after-grant-ends", "refused"},
		{"polkit-check-after-grant-ends", "refused"},
		{"second-sign-in", "granted"},
		{"after-second-sign-in", "allowed"},
		{"after-vm-changes-user", "refused"},
		{"passwordless", "allowed"},
	} {
		if got, seen := observed[want.step]; !seen || got != want.result {
			t.Errorf("%s: got %q (reported: %v), want %q", want.step, got, seen, want.result)
		}
	}
	if t.Failed() {
		t.Logf("container output:\n%s\n%s", out, stderr.String())
	}
}
