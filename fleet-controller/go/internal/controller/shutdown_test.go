package controller

import (
	"context"
	"errors"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/leader"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/loops"
)

func TestShutdownWaitsForLeaderWriter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr := &mockKubeTransport{}
		rt := &Runtime{doneCh: make(chan struct{})}
		runner := loops.NewBackgroundLoopRunner(nil)
		finish := make(chan struct{})
		var writing bool
		if err := runner.Register(loops.BackgroundLoopSpec{Name: "writer", Interval: time.Second, Tick: func(ctx context.Context) error {
			writing = true
			<-ctx.Done()
			<-finish
			writing = false
			return nil
		}}); err != nil {
			t.Fatal(err)
		}
		rt.elector = leader.NewElector(leader.ElectorDeps{
			Client: kube.NewClient("test", tr), Identity: "pod-a", RetryPeriod: time.Minute,
			OnStartedLeading: func(ctx context.Context) {
				if err := runner.Start(ctx); err != nil {
					t.Error(err)
				}
				rt.loopRunner = runner
			},
			OnStoppedLeading: rt.stopLeaderLoops,
		})
		rt.elector.Start(t.Context())
		time.Sleep(time.Second)
		synctest.Wait()
		if !writing {
			t.Fatal("expected an active writer")
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if err := rt.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("waiting for busy writer: %v", err)
		}
		done := make(chan error, 2)
		for range 2 {
			go func() { done <- rt.Shutdown(t.Context()) }()
		}
		synctest.Wait()
		if !writing || len(done) != 0 || tr.lease.Spec.HolderIdentity != "pod-a" {
			t.Error("shutdown completed before writer exit")
		}
		select {
		case <-rt.doneCh:
			t.Error("Wait unblocked before writer exit")
		default:
		}
		close(finish)
		for range 2 {
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		}
		rt.Wait()
		if writing || tr.lease.Spec.HolderIdentity != "" {
			t.Error("expected drained writer and released lease")
		}
	})
}

type shutdownListener struct{ accepted bool }

func (l *shutdownListener) Accept() (net.Conn, error) {
	l.accepted = true
	return nil, errors.New("accepted after shutdown")
}
func (l *shutdownListener) Close() error   { return nil }
func (l *shutdownListener) Addr() net.Addr { return &net.TCPAddr{} }

func TestShutdownBeforeAdminServe(t *testing.T) {
	s := adminapi.NewServer(adminapi.ServerDeps{})
	if err := s.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	l := &shutdownListener{}
	if err := s.Serve(l); err != nil || l.accepted {
		t.Fatalf("delayed Serve must not accept after shutdown: %v", err)
	}
}
