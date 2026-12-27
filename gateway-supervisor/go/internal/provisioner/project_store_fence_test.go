package provisioner

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
)

type fenceOps struct {
	*countingSharedMountOps
	onQuery func()
	onRead  func(string)
}

func (o fenceOps) ReadPostgresAgentAnchor(ctx context.Context, file string) (*runtimerestore.PostgresAnchor, error) {
	if o.onRead != nil {
		o.onRead(file)
	}
	return o.countingSharedMountOps.ReadPostgresAgentAnchor(ctx, file)
}
func (o fenceOps) QueryPostgresStore(ctx context.Context, a runtimerestore.PostgresAnchor, sql string) ([]map[string]any, error) {
	if o.onQuery != nil {
		o.onQuery()
	}
	return o.countingSharedMountOps.QueryPostgresStore(ctx, a, sql)
}
func TestProjectStoreFences(t *testing.T) {
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	must(err)
	first := fleetbroker.AgentAnchor{AgentID: "octogee-alice-proj-p1-coach", Schema: "alice_proj_p1", StoreID: "11111111-1111-4111-8111-111111111111"}
	second := fleetbroker.AgentAnchor{AgentID: "octogee-alice-proj-p2-coach", Schema: "alice_proj_p2", StoreID: "22222222-2222-4222-8222-222222222222"}
	file := runtimerestore.AgentStorePath(root, first.AgentID)
	other := runtimerestore.AgentStorePath(root, second.AgentID)
	ops := &countingSharedMountOps{anchors: map[string]runtimerestore.PostgresAnchor{}}
	write := func(path string, a fleetbroker.AgentAnchor) {
		must(os.MkdirAll(filepath.Dir(path), 0700))
		ops.anchors[path] = runtimerestore.PostgresAnchor{Schema: a.Schema, StoreID: a.StoreID}
		must(ops.WriteAnchorTempFile(ctx, path, ops.anchors[path]))
	}
	t.Run("rotation", func(t *testing.T) {
		dest := runtimerestore.AgentStorePath(filepath.Join(root, "rotate"), first.AgentID)
		l := &LifecycleService{mountAnchorOps: ops, birthInit: func(_ context.Context, dir, id string) error {
			write(filepath.Join(dir, filepath.Base(dest)), first)
			return nil
		}}
		stale := errors.New("generation changed")
		calls := 0
		err := l.stageProjectBirth(ctx, dest, first.AgentID, "prior", func() error {
			calls++
			if calls > 1 {
				return stale
			}
			return nil
		})
		if !errors.Is(err, stale) || !untouchedProjectStore(dest) {
			t.Fatal("stale publication blocked replacement project", err)
		}
		must(l.stageProjectBirth(ctx, dest, first.AgentID, "replacement", ctx.Err))
		if untouchedProjectStore(dest) {
			t.Fatal("replacement unavailable")
		}
	})
	t.Run("directory", func(t *testing.T) {
		dest := runtimerestore.AgentStorePath(filepath.Join(root, "swap"), first.AgentID)
		var candidate string
		l := &LifecycleService{mountAnchorOps: ops, birthInit: func(_ context.Context, dir, id string) error {
			must(os.Rename(dir, dir+"-old"))
			candidate = filepath.Join(dir, filepath.Base(dest))
			write(candidate, first)
			return context.DeadlineExceeded
		}}
		if err := l.stageProjectBirth(ctx, dest, first.AgentID, "current", ctx.Err); err == nil || !untouchedProjectStore(dest) {
			t.Fatal("published substituted candidate")
		}
		f, err := os.Open(candidate)
		must(err)
		defer f.Close()
		tag, err := l.readBirthReceipt(f)
		must(err)
		if tag != nil {
			t.Fatal("sealed replacement directory after failed initialization")
		}
	})
	write(file, first)
	write(other, second)
	token := "fixture"
	snap := &BrokerUserSnapshot{Slug: "alice", UID: "u1", ProjectAgents: []BrokerProjectAgent{{ProjectID: "p1", Enabled: true, Token: &token, StoreGeneration: "current"}, {ProjectID: "p2", Enabled: true, Token: &token, StoreGeneration: "other"}}}
	state := fleetbroker.AgentAnchorsResponse{Anchors: []fleetbroker.AgentAnchor{first, second}, ProjectStoreGenerations: map[string]string{first.AgentID: "current", second.AgentID: "other"}}
	tokenFile := filepath.Join(root, "token")
	must(os.WriteFile(tokenFile, []byte(token), 0600))
	env := map[string]string{"OPENCLAW_STATE_DIR": root, "GATEWAY_ID": "gw", "GATEWAY_CLASS": "isolated", "FLEET_BROKER_URL": "http://broker.local", "OCTOGEE_API_SA_TOKEN_PATH": tokenFile, "OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH": tokenFile}
	lookup := func(k string) string { return env[k] }
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/internal/fleet/agent-anchors/read" {
			t.Fatal("unexpected broker call")
		}
		body, err := json.Marshal(state)
		must(err)
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
	})}
	l := &LifecycleService{Isolated: true, LookupEnv: lookup, Broker: NewProvisionerBroker("gw", "rev", lookup, client), mountAnchorOps: ops}
	_, err = l.projectMountSnapshot(ctx, snap, false)
	must(err)
	t.Run("removed", func(t *testing.T) {
		defer func() { state.RemovedProjectAgentIDs = nil }()
		l.mountAnchorOps = fenceOps{countingSharedMountOps: ops, onQuery: func() { state.RemovedProjectAgentIDs = []string{first.AgentID} }}
		if _, err := l.projectMountSnapshot(ctx, snap, false); len(state.RemovedProjectAgentIDs) == 0 || err == nil {
			t.Fatal("deletion during ownership check accepted")
		}
	})
	for _, mode := range []string{"replacement", "rewrite"} {
		t.Run(mode, func(t *testing.T) {
			write(file, first)
			count := 0
			l.mountAnchorOps = fenceOps{countingSharedMountOps: ops, onRead: func(path string) {
				if path != other {
					return
				}
				count++
				if count != 2 {
					return
				}
				if mode == "replacement" {
					must(os.Rename(file, file+".prev"))
				}
				must(os.WriteFile(file, []byte("substituted"), 0600))
			}}
			if _, err := l.projectMountSnapshot(ctx, snap, false); count != 2 || err == nil {
				t.Fatal("earlier store changed while reading final anchor", err)
			}
		})
	}
}
