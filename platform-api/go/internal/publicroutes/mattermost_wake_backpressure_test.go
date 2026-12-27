package publicroutes

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

type blockedWakeStore struct {
	*sleepWakeProxyFakeStore
	started chan int64
	release chan struct{}
}

func (s *blockedWakeStore) RecordMattermostWake(ctx context.Context, gatewayID string, observedAt time.Time) (int64, error) {
	s.started <- observedAt.UnixMilli()
	select {
	case <-s.release:
		return observedAt.UnixMilli(), nil
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

func TestMattermostWakeBackpressure(t *testing.T) {
	const body = `{"channel_id":"dm","message":"hello"}`
	for _, n := range []int{1, 65} {
		name := "chunked"
		if n > 1 {
			name = "burst"
		}
		t.Run(name, func(t *testing.T) {
			base := newFakePublicStore()
			base.users["owner"] = &platformstate.PlatformUserRecord{UID: "owner", Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: "isolated"}}
			base.workspaces["alice"] = &platformstate.WorkspaceRecord{Slug: "alice", OwnerUID: "owner"}
			store := &blockedWakeStore{sleepWakeProxyFakeStore: &sleepWakeProxyFakeStore{fakePublicStore: base, channelsByMMID: map[string]*platformstate.WorkspaceChannel{"dm": {Scope: platformstate.WorkspaceChannelScope{WorkspaceSlug: "alice"}}}}, started: make(chan int64, n), release: make(chan struct{})}
			client := &http.Client{Transport: sleepWakeRoundTripFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 201, ContentLength: -1, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
			proxy := NewMattermostRestProxyHandler(MattermostProxyDeps{Store: store, SleepWakeStore: store, MMInternalURL: "http://mattermost", HTTPClient: client})
			server := httptest.NewServer(proxy)
			defer server.Close()
			release := sync.OnceFunc(func() { close(store.release) })
			defer release()
			complete := make(chan bool, n)
			for range n {
				go func() {
					res, err := server.Client().Post(server.URL+"/api/v4/posts", "application/json", strings.NewReader("{}"))
					if err != nil {
						complete <- false
						return
					}
					defer res.Body.Close()
					data, err := io.ReadAll(res.Body)
					complete <- err == nil && string(data) == body && res.StatusCode == 201
				}()
			}
			deadline := time.After(2 * time.Second)
			if n > 1 {
				for range 64 {
					select {
					case <-store.started:
					case <-deadline:
						t.Fatal("wake requests did not reach the store")
					}
				}
				select {
				case <-store.started:
					t.Fatal("wake writes exceeded 64 concurrent calls")
				case <-time.After(100 * time.Millisecond):
				}
			} else {
				select {
				case <-store.started:
				case <-deadline:
					t.Fatal("wake did not reach the store")
				}
			}
			for range n {
				select {
				case ok := <-complete:
					if !ok {
						t.Fatal("lost upstream response")
					}
				case <-deadline:
					t.Fatal("client did not reach EOF while wake persistence was blocked")
				}
			}
			completedAt := time.Now().UnixMilli()
			release()
			if n > 1 {
				select {
				case at := <-store.started:
					if at <= 0 || at > completedAt {
						t.Fatalf("queued event timestamp %d after responses completed at %d", at, completedAt)
					}
				case <-deadline:
					t.Fatal("queued wake never reached persistence after capacity returned")
				}
			}
		})
	}
}
