package leader

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

// Pause after the apiserver commits a write but before the client receives
// its resourceVersion. The release must never use the previous version.
type pausedLeaseTransport struct {
	*fakeLeaseTransport
	method string
	resume chan struct{}
	once   sync.Once
}

func (p *pausedLeaseTransport) Request(ctx context.Context, r kube.HTTPRequest) (*kube.HTTPResponse, error) {
	resp, err := p.fakeLeaseTransport.Request(ctx, r)
	if r.Method == p.method {
		p.once.Do(func() { <-p.resume })
	}
	return resp, err
}

func TestStopDuringLeaseWrite(t *testing.T) {
	for _, tc := range []struct {
		name, method string
		prior        *Lease
		renew        bool
	}{
		{"create", http.MethodPost, nil, false},
		{"takeover", http.MethodPut, &Lease{Metadata: LeaseMetadata{ResourceVersion: "4"}, Spec: LeaseSpec{HolderIdentity: "pod-b", RenewTime: "1999-01-01T00:00:00Z"}}, false},
		{"renew", http.MethodPut, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tr := &pausedLeaseTransport{fakeLeaseTransport: &fakeLeaseTransport{lease: tc.prior}, method: tc.method, resume: make(chan struct{})}
				starts := 0
				e := NewElector(ElectorDeps{Client: kube.NewClient("test", tr), Identity: "pod-a", OnStartedLeading: func(context.Context) { starts++ }})
				if tc.renew {
					e.RunOnce(t.Context())
				}
				e.Start(t.Context())
				synctest.Wait()
				if tr.lease == nil || tr.lease.Spec.HolderIdentity != "pod-a" {
					t.Fatal("claim not committed")
				}
				version := tr.lease.Metadata.ResourceVersion
				stopped := make(chan error, 1)
				go func() { stopped <- e.Stop(t.Context()) }()
				synctest.Wait()
				if e.Status().IsLeader || len(stopped) != 0 {
					t.Error("Stop must revoke leadership and wait for the write")
				}
				close(tr.resume)
				if err := <-stopped; err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				if tr.lease.Spec.HolderIdentity != "" || tr.lease.Metadata.ResourceVersion != version+"1" {
					t.Errorf("lease was not conditionally released once: %+v", tr.lease)
				}
				if !tc.renew && starts != 0 {
					t.Fatal("started writers after shutdown")
				}
			})
		})
	}
}

func TestStopDrainsLeaderAndJoinsRelease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr := &pausedLeaseTransport{fakeLeaseTransport: &fakeLeaseTransport{}, method: http.MethodPut, resume: make(chan struct{})}
		finishStartup, finishWriter := make(chan struct{}), make(chan struct{})
		var canceled, registered, draining bool
		e := NewElector(ElectorDeps{Client: kube.NewClient("test", tr), Identity: "pod-a",
			OnStartedLeading: func(ctx context.Context) {
				<-ctx.Done()
				canceled = true
				<-finishStartup
				registered = true
			},
			OnStoppedLeading: func() {
				draining = true
				<-finishWriter
			},
		})
		e.Start(t.Context())
		synctest.Wait()
		results := make(chan error, 2)
		go func() { results <- e.Stop(t.Context()) }()
		synctest.Wait()
		if !canceled || draining {
			t.Error("shutdown must cancel and join startup before draining its writers")
		}
		close(finishStartup)
		synctest.Wait()
		if !registered || !draining || tr.lease.Spec.HolderIdentity != "pod-a" {
			t.Error("released before writers stopped")
		}
		close(finishWriter)
		synctest.Wait()
		go func() { results <- e.Stop(t.Context()) }()
		synctest.Wait()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if err := e.Stop(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("concurrent waiter deadline: %v", err)
		}
		if len(results) != 0 {
			t.Error("Stop returned before release was acknowledged")
		}
		close(tr.resume)
		for range 2 {
			if err := <-results; err != nil {
				t.Fatal(err)
			}
		}
		if tr.lease.Metadata.ResourceVersion != "11" {
			t.Error("expected one release")
		}
	})
}

func TestStopWithoutStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr := &fakeLeaseTransport{}
		e := NewElector(ElectorDeps{Client: kube.NewClient("test", tr), Identity: "pod-a"})
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if err := e.Stop(ctx); err != nil {
			t.Fatal(err)
		}
		e.Start(ctx)
		e.RunOnce(ctx)
		if err := e.Stop(ctx); err != nil || len(tr.requests) != 0 {
			t.Fatalf("expected inert shutdown, got %v %v", err, tr.requests)
		}
	})
}

func TestStopReportsReleaseConflict(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr := &fakeLeaseTransport{}
		e := NewElector(ElectorDeps{Client: kube.NewClient("test", tr), Identity: "pod-a"})
		e.Start(t.Context())
		synctest.Wait()
		tr.lease.Metadata.ResourceVersion = "99"
		tr.lease.Spec.HolderIdentity = "pod-b"
		for range 2 {
			if err := e.Stop(t.Context()); !kube.IsConflictError(err) {
				t.Fatalf("lost release conflict: %v", err)
			}
		}
		if tr.lease.Spec.HolderIdentity != "pod-b" || len(tr.requests) != 3 {
			t.Fatalf("must preserve new holder and avoid unconditional retries: %v", tr.requests)
		}
	})
}

// Runtime cancellation can arrive before Stop, while HTTP handlers are
// still draining. A late claim must not launch any writers in that interval.
func TestCanceledClaimDoesNotStartWriters(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr := &pausedLeaseTransport{fakeLeaseTransport: &fakeLeaseTransport{}, method: http.MethodPost, resume: make(chan struct{})}
		var started bool
		e := NewElector(ElectorDeps{Client: kube.NewClient("test", tr), Identity: "pod-a", OnStartedLeading: func(context.Context) { started = true }})
		ctx, cancel := context.WithCancel(t.Context())
		e.Start(ctx)
		synctest.Wait()
		cancel()
		close(tr.resume)
		synctest.Wait()
		if started {
			t.Error("started writers after runtime cancellation")
		}
		if err := e.Stop(t.Context()); err != nil || tr.lease.Spec.HolderIdentity != "" {
			t.Errorf("late lease release: %v", err)
		}
	})
}

func TestObservedIdentityDoesNotConferRelease(t *testing.T) {
	tr := &fakeLeaseTransport{lease: &Lease{Metadata: LeaseMetadata{ResourceVersion: "4"}, Spec: LeaseSpec{HolderIdentity: "pod-a"}}, forceConflict: true}
	e := NewElector(ElectorDeps{Client: kube.NewClient("test", tr), Identity: "pod-a"})
	e.RunOnce(t.Context())
	tr.forceConflict = false
	if err := e.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	if tr.lease.Spec.HolderIdentity != "pod-a" || len(tr.requests) != 2 {
		t.Error("released observed lease despite failed claim")
	}
}
