// Local integration fixture only. Invoked twice against the same disposable database.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
	service "github.com/octogee-ai/octogee-cloud/core/go/openshellservice"
	usage "github.com/octogee-ai/octogee-cloud/core/go/openshellusage"
	worker "github.com/octogee-ai/octogee-cloud/core/go/openshellworker"
)

func check(err error) {
	if err != nil {
		panic(err)
	}
}

func main() {
	root, err := os.Getwd()
	check(err)
	if len(os.Args) != 2 || (os.Args[1] != "keep" && os.Args[1] != "release") {
		panic("invalid stage")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 75*time.Second)
	defer cancel()
	db, err := pgxpool.New(ctx, "postgresql://openshell_pool_app@/openshell_pool_test?host="+root+"/socket&port=54830&sslmode=disable")
	check(err)
	defer db.Close()
	var marker struct{ ID string }
	data, err := os.ReadFile("marker")
	check(err)
	check(json.Unmarshal(data, &marker))
	route := worker.Config{Realm: "test-alpha", Binary: filepath.Join(root, "openshell"), Gateway: "openshell", Endpoint: "https://127.0.0.1:36547", ClientTLSDir: filepath.Join(root, "xdg"), AdminSubject: "openshell-pool-alpha", AdminRole: "operator", IdentityProvider: "mtls", SentinelName: "inventory-marker", SentinelID: marker.ID}
	s, err := service.NewWithAllocationMeter(ctx, db, map[string]worker.Config{"alpha": route}, true)
	check(err)
	cap := pool.Resources{MilliCPU: 2000, MemoryMiB: 4096, Tasks: 2048, Slots: 4, DiskMiB: 2048, Inodes: 20000}
	cmd := func(c pool.Command) pool.Placement {
		r, err := s.Command(ctx, c)
		check(err)
		fmt.Println("ok", c.Op)
		if r.Placement != nil {
			return *r.Placement
		}
		return pool.Placement{}
	}
	cmd(pool.Command{Op: "configure", Resources: cap})
	cmd(pool.Command{Op: "register", Resources: cap, Region: "test", WorkerID: "alpha", Realm: "test-alpha"})
	cap = pool.Resources{MilliCPU: 500, MemoryMiB: 1024, Tasks: 512, Slots: 1, DiskMiB: 512, Inodes: 5000}
	id := "lifecycle"
	c := pool.Command{Op: "reserve", PlacementID: id, TenantID: "owner", BuilderID: "builder", AgentID: "fixture-" + id, GatewayID: "shared-a", Epoch: 1, Region: "test", Resources: cap}
	p := cmd(c)
	if os.Args[1] == "release" && p.Phase != "active" {
		panic("lost active placement on restart")
	}
	if p.Phase == "reserved" {
		check(s.Reconcile(ctx, id))
		p = cmd(c)
	}
	fmt.Println("phase", p.Phase, "workspace", p.WorkspaceName)
	b := pool.Command{WorkerID: p.WorkerID, Realm: p.Realm, Epoch: p.Epoch, PlacementID: id, ExpiresAt: p.ExpiresAt}
	if p.Phase != "active" {
		panic("lease did not activate")
	}
	b.Op = "renew"
	renewed := cmd(b)
	status, err := s.Inspect(ctx, id)
	check(err)
	active := status.Placement
	if active.Phase != "active" || !active.ExpiresAt.After(p.ExpiresAt) ||
		!active.ExpiresAt.Equal(renewed.ExpiresAt) || active.WorkspaceID != p.WorkspaceID ||
		active.WorkspaceName != p.WorkspaceName || active.Epoch != p.Epoch ||
		active.WorkerID != p.WorkerID || active.Realm != p.Realm || active.GatewayID != p.GatewayID {
		panic("renewal did not extend the persisted placement")
	}
	b.ExpiresAt = active.ExpiresAt
	check(s.Reconcile(ctx, id))
	// Exercise the actual workspace CLI and the controller's metered
	// placement guard. Preflight alone is never a session.
	authority, err := s.PlacementAuthority(active.WorkerID, active.Realm)
	check(err)
	lease, err := authority.Admit(ctx, id, active.Epoch)
	check(err)
	check(authority.CheckWorkspace(ctx, lease))
	after, err := authority.Admit(ctx, id, active.Epoch)
	check(err)
	if lease != active || after != active {
		panic("provider preflight changed the active lease")
	}
	report := func() usage.Report {
		now := time.Now()
		out, err := s.Report(ctx, usage.Query{Environment: "test", TenantID: c.TenantID, BuilderID: c.BuilderID,
			FromMS: now.Add(-time.Hour).UnixMilli(), ToMS: now.Add(time.Second).UnixMilli()})
		check(err)
		if out.BuilderMS != 0 || out.SessionMS != 0 || out.RunningMS != 0 {
			panic("empty workspace counted as active usage")
		}
		return out
	}
	if open := report(); open.Pending != 1 || open.AllocatedMS != 0 {
		panic("unpaired allocation must remain pending across restart")
	}
	if os.Args[1] == "keep" {
		subject := worker.MemberSubject(worker.Target{Realm: active.Realm, Workspace: active.WorkspaceName,
			Subject: active.GatewayID, PlacementID: id, Generation: active.Epoch})
		expected, err := json.Marshal(map[string]string{"uid": active.WorkspaceID, "name": active.WorkspaceName, "subject": subject})
		check(err)
		check(os.WriteFile("expected.json", expected, 0600))
		return
	}
	b.Op = "release"
	cmd(b)
	if err := authority.CheckWorkspace(ctx, lease); err == nil {
		panic("admitted a withdrawn workspace")
	}
	check(s.Reconcile(ctx, id))
	st, err := s.Inspect(ctx, id)
	check(err)
	if st.RemovedAt == nil {
		panic("not removed")
	}
	if closed := report(); closed.Pending != 0 || closed.AllocatedMS <= 0 {
		panic("confirmed workspace removal did not close its allocation")
	}
	fmt.Println("provider removal observed; independent verification still required")
}
