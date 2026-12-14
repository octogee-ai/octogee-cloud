package projects

import (
	"context"
	"errors"
	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestProjectPullRequestRequiresIdentity(t *testing.T) {
	h := NewProjectsHandler(ProjectsDeps{Store: newFakeProjectsStore(), VerifyToken: testVerifier(nil)})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/alice/demo/github-pull-request", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status %d", rec.Code)
	}
}

type checkoutFixture struct{ *fakeProjectsStore }

func (f checkoutFixture) PatchWorkspaceProject(_ context.Context, wid, pid string, patch map[string]any, rev string) error {
	p := f.projects[wid+":"+pid]
	if p.Revision != rev {
		return errCheckoutChanged
	}
	p.Revision += "1"
	p.RepoSource = patch["repoSource"].(map[string]any)
	if enabled, ok := patch["checkoutEnabled"].(bool); ok {
		p.CheckoutEnabled = &enabled
	}
	return nil
}
func TestPrivateCheckoutRetry(t *testing.T) {
	source := map[string]any{"provider": "github", "owner": "acme", "repo": "demo"}
	f := checkoutFixture{newFakeProjectsStore()}
	p := &platformstate.WorkspaceProject{OwnerUID: "u1", RepoSource: source, Revision: "r"}
	f.projects["alice:demo"] = p
	f.tokens["u1:github"] = "fixture"
	base := strings.Repeat("b", 40)
	client := NewGithubClient(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		var body string
		switch r.URL.Path {
		case "/repos/acme/demo":
			body = `{"id":42,"default_branch":"main"}`
		case "/repos/acme/demo/commits/main":
			body = `{"sha":"` + base + `"}`
		default:
			t.Fatalf("unexpected call %s", r.URL.Path)
		}
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})})
	attempts := 0
	var reserved string
	deps := ProjectsDeps{Store: f, Github: client, SeedCheckout: func(ctx context.Context, in hosts.GithubCheckpointExport, token string, current func() error) error {
		attempts++
		if token != "fixture" || in.BaseCommit != base || in.Workspace != "alice" || !workingID.MatchString(in.CheckoutID) {
			t.Fatal("wrong reservation")
		}
		if attempts == 1 {
			reserved = in.CheckoutID
			return errors.New("interrupted")
		}
		if reserved != in.CheckoutID {
			t.Fatal("retry lost reservation")
		}
		if attempts == 2 {
			p.OwnerUID = "other"
		}
		return current()
	}}
	run := func() error { return enableGithubProjectCheckout(t.Context(), deps, "alice", "demo", "u1", source) }
	if run() == nil || p.RepoSource["workingCopy"].(map[string]any)["ready"] != false {
		t.Fatal("premature checkout")
	}
	if !errors.Is(run(), errCheckoutChanged) {
		t.Fatal("owner changed")
	}
	p.OwnerUID = "u1"
	if err := run(); err != nil {
		t.Fatal(err)
	}
	if err := run(); err != nil || attempts != 3 || p.RepoSource["workingCopy"].(map[string]any)["ready"] != true {
		t.Fatal("checkout replay", err)
	}
}
