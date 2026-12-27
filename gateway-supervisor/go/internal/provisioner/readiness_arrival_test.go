package provisioner

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

var errReloadUnavailable = &OpenclawWireError{Code: "rpc-error", ServerCode: "UNAVAILABLE", Message: "secrets.reload failed"}

type arrivalRPC struct {
	GatewayRPCClient
	refused   []string
	asked     []string
	reloads   int
	written   string
	applied   string
	reloading func(attempt int) error
}

func (r *arrivalRPC) BrokerProfilesMaterialize(_ context.Context, ids []string) error {
	r.asked = append(r.asked, ids...)
	if slices.ContainsFunc(ids, func(id string) bool { return slices.Contains(r.refused, id) }) {
		return &OpenclawWireError{Code: "rpc-error", ServerCode: "UNAVAILABLE", Message: "broker profile agent is not rostered"}
	}
	return nil
}

func (r *arrivalRPC) ConfigGet(context.Context) (ConfigGetResult, error) {
	return ConfigGetResult{ConfigRevisionHash: r.written, AppliedConfigHash: r.applied}, nil
}

func (r *arrivalRPC) SecretsReload(context.Context) (SecretsReloadResult, error) {
	r.reloads++
	if r.reloading != nil {
		if err := r.reloading(r.reloads); err != nil {
			return SecretsReloadResult{}, err
		}
	}
	return SecretsReloadResult{OK: true}, nil
}

type arrivalGateway struct {
	rpc     *arrivalRPC
	runtime *RuntimeTracker
	sweeper *BrokerProfileSweeper
	users   []string
	listErr error
	settled bool
	handler http.Handler
}

func newArrivalGateway(t *testing.T) *arrivalGateway {
	t.Helper()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "openclaw.json"), []byte(`{"agents":{"entries":{"octogee-alice-coach":{},"octogee-bob-coach":{}}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	lookup := func(string) string { return "" }
	g := &arrivalGateway{rpc: &arrivalRPC{written: "one", applied: "one"}, runtime: NewRuntimeTracker()}
	g.runtime.SetStatus("ready")
	g.sweeper = NewBrokerProfileSweeper(root, g.rpc, lookup, func(context.Context) ([]string, error) { return g.users, g.listErr }, g.runtime.Arriving, nil)
	g.handler = NewHTTPHandler(ServerOptions{GatewayID: "gw", Runtime: g.runtime, LookupEnv: lookup, OpenClawDir: root,
		ProbeHealthz:    func(context.Context) bool { return true },
		BrokerSettledFn: func() bool { return g.settled }})
	return g
}

func (g *arrivalGateway) sweep(t *testing.T) {
	t.Helper()
	g.settled = g.sweeper.SweepOnce(t.Context()).Settled
}

func (g *arrivalGateway) wantReady(t *testing.T, want bool, when string) {
	t.Helper()
	w := httptest.NewRecorder()
	g.handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/surge-ready", nil))
	if got := w.Code == http.StatusOK; got != want {
		t.Errorf("%s: ready = %v, want %v: %s", when, got, want, w.Body)
	}
}

func TestGatewayStaysReadyWhileAUserArrives(t *testing.T) {
	for name, set := range map[string]func(*arrivalGateway){
		"no users":                   func(g *arrivalGateway) {},
		"another user":               func(g *arrivalGateway) { g.users = []string{"bob"}; g.runtime.MarkMounted("bob") },
		"already on the user list":   func(g *arrivalGateway) { g.users = []string{"alice"} },
		"user list cannot be loaded": func(g *arrivalGateway) { g.listErr = errors.New("unavailable") },
	} {
		t.Run(name, func(t *testing.T) {
			g := newArrivalGateway(t)
			set(g)
			g.rpc.refused = []string{"octogee-alice-coach"}
			g.runtime.BeginSlugProvisioning("alice")
			g.sweep(t)
			g.wantReady(t, true, "while an agent is being created")
			if slices.Contains(g.rpc.asked, "octogee-alice-coach") {
				t.Error("the sweep wrote profiles for an unfinished mount")
			}
		})
	}
}

func TestGatewayWithoutUsersReloadsNothingForAnArrivingUser(t *testing.T) {
	g := newArrivalGateway(t)
	g.runtime.BeginSlugProvisioning("alice")
	g.rpc.reloading = func(int) error { return errReloadUnavailable }
	g.sweep(t)
	g.wantReady(t, true, "while the user arrives")
	if g.rpc.reloads != 0 {
		t.Errorf("%d reloads competed with the arriving user's configuration writes", g.rpc.reloads)
	}
}

func TestGatewayWithoutUsersIgnoresAgentsOfAnInterruptedMove(t *testing.T) {
	g := newArrivalGateway(t)
	g.rpc.refused = []string{"octogee-alice-coach"}
	g.runtime.BeginSlugProvisioning("alice")
	g.runtime.FinishSlugProvisioning("alice")
	g.sweep(t)
	g.wantReady(t, true, "between two attempts")
}

func TestMountedUserWithoutAProfileMakesTheGatewayUnready(t *testing.T) {
	for name, listErr := range map[string]error{"listed": nil, "user list cannot be loaded": errors.New("unavailable")} {
		t.Run(name, func(t *testing.T) {
			g := newArrivalGateway(t)
			g.users, g.listErr = []string{"bob"}, listErr
			g.runtime.MarkMounted("bob")
			g.runtime.BeginSlugProvisioning("alice")
			g.sweep(t)
			g.wantReady(t, true, "with every profile")
			g.rpc.refused = []string{"octogee-bob-coach"}
			g.sweep(t)
			g.wantReady(t, false, "while another user's provisioning never ends")
			g.runtime.BeginSlugProvisioning("bob")
			g.sweep(t)
			g.wantReady(t, false, "while the mounted user is provisioned again")
		})
	}
}

func TestUserCountsForReadinessOnceMounted(t *testing.T) {
	g := newArrivalGateway(t)
	g.users = []string{"alice"}
	g.runtime.BeginSlugProvisioning("alice")
	g.sweep(t)
	g.runtime.MarkMounted("alice")
	g.runtime.FinishSlugProvisioning("alice")
	g.wantReady(t, true, "before the next sweep")
	g.sweep(t)
	g.wantReady(t, true, "after the next sweep")
	if !slices.Contains(g.rpc.asked, "octogee-alice-coach") {
		t.Error("the first sweep after the mount did not check the user's profiles")
	}
	g.rpc.refused = []string{"octogee-alice-coach"}
	g.sweep(t)
	g.wantReady(t, false, "without the mounted user's profile")
}

func TestSupersededSecretsReloadKeepsTheGatewayReady(t *testing.T) {
	for name, write := range map[string]struct {
		before  bool
		applied string
	}{
		"written during the reload":        {false, "two"},
		"only applied during the reload":   {true, "two"},
		"not yet applied after the reload": {true, "one"},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				g := newArrivalGateway(t)
				g.users = []string{"bob"}
				g.runtime.MarkMounted("bob")
				g.runtime.BeginSlugProvisioning("alice")
				g.rpc.reloading = func(attempt int) error {
					if attempt == 1 && write.before {
						g.rpc.written = "two"
					}
					if attempt != 2 {
						return nil
					}
					g.rpc.written, g.rpc.applied = "two", write.applied
					return errReloadUnavailable
				}
				ctx, stop := context.WithCancel(t.Context())
				done := make(chan struct{})
				go func() {
					defer close(done)
					g.sweeper.run(ctx, false, nil, func(settled bool) { g.settled = settled })
				}()
				synctest.Wait()
				g.wantReady(t, true, "after the first reload")
				time.Sleep(BrokerProfileRetryInterval)
				synctest.Wait()
				if g.rpc.reloads != 2 {
					t.Fatalf("%d reloads, want 2", g.rpc.reloads)
				}
				g.wantReady(t, true, "after a superseded reload")
				time.Sleep(BrokerProfileReloadRetryInterval)
				synctest.Wait()
				if g.rpc.reloads != 3 {
					t.Errorf("a superseded reload was not retried within %s", BrokerProfileReloadRetryInterval)
				}
				g.wantReady(t, true, "after the retry")
				stop()
				<-done
			})
		})
	}
}

func TestFailingSecretsReloadMakesTheGatewayUnready(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newArrivalGateway(t)
		g.users = []string{"bob"}
		g.runtime.MarkMounted("bob")
		g.sweep(t)
		g.wantReady(t, true, "after the first reload")

		g.rpc.reloading = func(int) error { return errReloadUnavailable }
		g.sweep(t)
		g.wantReady(t, false, "when no configuration write explains the failure")
		g.rpc.reloading = nil
		g.sweep(t)
		g.wantReady(t, true, "after it recovers")

		g.rpc.reloading = func(int) error {
			g.rpc.written, g.rpc.applied = "two", "two"
			return &OpenclawWireError{Code: "connect-failed", Message: "connection lost"}
		}
		g.sweep(t)
		g.wantReady(t, false, "when OpenClaw did not answer during a configuration write")
		g.rpc.reloading = nil
		g.sweep(t)
		g.wantReady(t, true, "after it answers again")

		g.rpc.reloading = func(int) error { g.rpc.written += "+"; g.rpc.applied = g.rpc.written; return errReloadUnavailable }
		g.sweep(t)
		time.Sleep(BrokerProfileSupersededLimit - time.Second)
		g.sweep(t)
		g.wantReady(t, true, "inside the limit")
		time.Sleep(time.Second)
		g.sweep(t)
		g.wantReady(t, false, "at the limit")
	})
}

func TestFailingReloadWithoutAnAppliedRevisionMakesTheGatewayUnready(t *testing.T) {
	g := newArrivalGateway(t)
	g.users = []string{"bob"}
	g.sweep(t)
	g.rpc.applied = ""
	g.rpc.reloading = func(int) error { return errReloadUnavailable }
	g.sweep(t)
	g.wantReady(t, false, "when OpenClaw reports no applied configuration")
}

func TestStartingGatewayWaitsForASupersededReload(t *testing.T) {
	g := newArrivalGateway(t)
	g.users = []string{"bob"}
	g.rpc.reloading = func(int) error {
		g.rpc.written += "+"
		g.rpc.applied = g.rpc.written
		return errReloadUnavailable
	}
	g.sweep(t)
	g.wantReady(t, false, "before the first complete sweep")
}
