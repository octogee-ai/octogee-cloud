package provisioner

import (
	"context"
	"encoding/json"
	"errors"
	"golang.org/x/sys/unix"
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
	onQuery   func()
	onRead    func(string)
	afterRead func(string)
}

func (o fenceOps) ReadPostgresAgentAnchor(ctx context.Context, file string) (*runtimerestore.PostgresAnchor, error) {
	if o.onRead != nil {
		o.onRead(file)
	}
	a, err := o.countingSharedMountOps.ReadPostgresAgentAnchor(ctx, file)
	if o.afterRead != nil {
		o.afterRead(file)
	}
	return a, err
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
	t.Run("inactive", func(t *testing.T) {
		defer func() { state.InactiveProjectAgentIDs = nil }()
		l.mountAnchorOps = fenceOps{countingSharedMountOps: ops, onQuery: func() { state.InactiveProjectAgentIDs = []string{first.AgentID} }}
		if _, err := l.projectMountSnapshot(ctx, snap, false); err == nil {
			t.Fatal("inactive project still admitted")
		}
	})
	t.Run("final-read", func(t *testing.T) {
		defer func() { state.ProjectStoreGenerations[first.AgentID] = "current" }()
		count := 0
		l.mountAnchorOps = fenceOps{countingSharedMountOps: ops, afterRead: func(path string) {
			if path == other {
				count++
				if count == 2 {
					state.ProjectStoreGenerations[first.AgentID] = "new"
				}
			}
		}}
		if _, err := l.projectMountSnapshot(ctx, snap, false); count != 2 || err == nil {
			t.Fatal("changed generation accepted after final read", err)
		}
	})
	for _, test := range []string{"proof-write", "proof-batch"} {
		t.Run(test, func(t *testing.T) {
			seal := func(path string, a fleetbroker.AgentAnchor, gen string) {
				write(path, a)
				st, err := os.Stat(path)
				must(err)
				must(unix.Setxattr(path, birthAttr, birthTag(st, gen, a.Schema+"/"+a.StoreID), 0))
			}
			seal(file, first, "current")
			seal(other, second, "other")
			l.mountAnchorOps = ops
			if proofs, err := l.projectStoreBirths(ctx, root, snap, state.Anchors, nil); err != nil || len(proofs) != 2 {
				t.Fatal("missing control proofs", err)
			}
			l.mountAnchorOps = fenceOps{countingSharedMountOps: ops, afterRead: func(path string) {
				if test == "proof-write" && path == file {
					must(os.WriteFile(file, []byte("replaced"), 0600))
				}
				if test == "proof-batch" && path == other {
					must(os.Rename(file, file+".displaced"))
					write(file, first)
				}
			}}
			if proofs, err := l.projectStoreBirths(ctx, root, snap, state.Anchors, nil); err == nil || len(proofs) != 0 {
				t.Fatal("returned stale registration proof", err)
			}
		})
	}
	t.Run("same-registration", func(t *testing.T) {
		dest := runtimerestore.AgentStorePath(filepath.Join(root, "race"), first.AgentID)
		before := state
		before.Anchors = []fleetbroker.AgentAnchor{second}
		l.mountAnchorOps = ops
		l.birthInit = func(_ context.Context, dir, id string) error {
			write(filepath.Join(dir, filepath.Base(dest)), first)
			return nil
		}
		err := l.stageProjectBirth(ctx, dest, first.AgentID, "current", func() error {
			if untouchedProjectStore(dest) {
				return nil
			}
			return l.projectGenerationCurrent(ctx, snap, first.AgentID, before)
		})
		if err != nil || untouchedProjectStore(dest) {
			t.Fatal("lost concurrently registered store", err)
		}
	})
	t.Run("restart", func(t *testing.T) {
		dest := runtimerestore.AgentStorePath(filepath.Join(root, "restart"), first.AgentID)
		starts := 0
		fresh := func() *LifecycleService {
			return &LifecycleService{mountAnchorOps: ops, birthInit: func(_ context.Context, dir, id string) error {
				starts++
				write(filepath.Join(dir, filepath.Base(dest)), first)
				return nil
			}}
		}
		// Unwind immediately after the rename without running post-rename validation.
		func() {
			defer func() {
				if recover() != "interrupted" {
					t.Fatal("did not reach publication")
				}
			}()
			_ = fresh().stageProjectBirth(ctx, dest, first.AgentID, "prior", func() error {
				if !untouchedProjectStore(dest) {
					panic("interrupted")
				}
				return nil
			})
		}()
		must(fresh().stageProjectBirth(ctx, dest, first.AgentID, "current", ctx.Err))
		if starts != 2 || untouchedProjectStore(dest) {
			t.Fatal("stale publication blocked replacement after restart")
		}
	})
	t.Run("empty-after-interruption", func(t *testing.T) {
		dest := runtimerestore.AgentStorePath(filepath.Join(root, "interruption"), first.AgentID)
		l := &LifecycleService{mountAnchorOps: ops, birthInit: func(_ context.Context, dir, id string) error {
			write(filepath.Join(dir, filepath.Base(dest)), first)
			return nil
		}}
		err := l.stageProjectBirth(ctx, dest, first.AgentID, "prior", func() error {
			if untouchedProjectStore(dest) {
				return nil
			}
			must(os.Rename(dest, dest+".preserved"))
			return errRefuseStage
		})
		if err == nil || !untouchedProjectStore(dest) {
			t.Fatal("interruption missed")
		}
		parent := filepath.Dir(dest)
		pending := func() bool {
			var buf [64]byte
			n, err := unix.Getxattr(parent, publishAttr, buf[:])
			return err == nil && n == len(buf)
		}
		if !pending() {
			t.Fatal("no interrupted intent")
		}
		must(os.WriteFile(dest+"-wal", []byte("pending"), 0600))
		if err := l.stageProjectBirth(ctx, dest, first.AgentID, "next", ctx.Err); err == nil || !pending() {
			t.Fatal("cleared despite journal")
		}
		must(os.Remove(dest + "-wal"))
		init := l.birthInit
		l.birthInit = func(context.Context, string, string) error { return context.DeadlineExceeded }
		if err := l.stageProjectBirth(ctx, dest, first.AgentID, "next", ctx.Err); !errors.Is(err, context.DeadlineExceeded) || pending() {
			t.Fatal("prior intent survived into the next initialization", err)
		}
		l.birthInit = init
		must(l.stageProjectBirth(ctx, dest, first.AgentID, "next", ctx.Err))
		if pending() || untouchedProjectStore(dest) {
			t.Fatal("did not recover")
		}
		_, err = os.Stat(dest + ".preserved")
		must(err)
	})
	t.Run("resume-detached", func(t *testing.T) {
		c := transferClaim{}
		c.roster.Anchors = []fleetbroker.AgentAnchor{{AgentID: "octogee-alice-coach"}, first}
		custody := transferCustody{snapshot: &BrokerUserSnapshot{Slug: "alice", UID: "u1"}}
		custody.retainUnmounted(&c.roster)
		if _, err := c.activeRoster(map[string]string{"octogee-alice-coach": "home"}); err != nil || len(c.roster.Anchors) != 2 {
			t.Fatal("detached store blocked resume", err)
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

type stoppingSource struct {
	GatewayRPCClient
	stopped string
}

func (r *stoppingSource) AgentsDetach(_ context.Context, id string) error {
	r.stopped = id
	return errRefuseStage
}

func TestDetachUnservedSource(t *testing.T) {
	plan, root, sources := anchorTransferFixture(t)
	const project = "octogee-alice-proj-p1-coach"
	old := plan.Anchors[0].AgentID
	plan.Anchors[0].AgentID = project
	if err := os.Rename(filepath.Join(root, "agents", old), filepath.Join(root, "agents", project)); err != nil {
		t.Fatal(err)
	}
	sources[0].Path = filepath.Join("agents", project)
	rpc := &stoppingSource{}
	l := NewLifecycleService("src", "shared", root, false, "", nil, rpc, NewRuntimeTracker(), func(string) string { return "" }, func(string) {})
	m := &MigrationHTTPState{GatewayID: "src", OpenClawDir: root, Lifecycle: l, Runtime: l.Runtime, RPC: rpc}
	claim := transferClaim{roster: fleetbroker.AgentAnchorsResponse{Anchors: plan.Anchors, InactiveProjectAgentIDs: []string{project}}}
	err := m.stageSourceFiles(t.Context(), claim, t.TempDir(), sources, plan, nil)
	if rpc.stopped != project || !errors.Is(err, errRefuseStage) {
		t.Fatal("transfer did not require source detachment", rpc.stopped, err)
	}
}
