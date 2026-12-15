package internalroutes

import (
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

const adminReturnBody = `{"status":"active","reason":"admin-return","leaseId":"lease","generation":19,"expectedLeaseId":"lease","expectedGeneration":19,"expectedStatuses":["active"],"metadata":{"returnRequestedAt":1234,"returnRequestedBy":"admin"}}`

func TestAdminReturnIntent(t *testing.T) {
	for _, tc := range []struct {
		name, from, to string
		code           int
	}{
		{"request", "", "", 200},
		{"legacy Product", `"status":"active"`, `"status":"returning"`, 200},
		{"wrong expected status", `["active"]`, `["parked"]`, 409},
		{"mismatched fence", `"expectedGeneration":19`, `"expectedGeneration":20`, 400},
		{"no actor", `"admin"`, `""`, 400},
		{"no time", `1234`, `null`, 400},
		{"metadata injection", `"admin"`, `"admin","targetGatewayId":"other"`, 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			meta := map[string]any{"eventKey": "event"}
			original := platformstate.UserActivationLease{"status": "active", "leaseId": "lease", "generation": 19, "metadata": meta, "reason": "chat", "lastActiveAt": 500, "targetGatewayId": "vm"}
			user := &platformstate.PlatformUserRecord{UID: "u1", ActivationLease: original}
			store := &mockPlatformStore{users: map[string]*platformstate.PlatformUserRecord{"u1": user}}
			h := NewPlatformStateAPIHandler(PlatformStateAPIDeps{Store: store})
			const path = "/users/u1/activation-lease"
			rec := productCall(h, "POST", path, strings.Replace(adminReturnBody, tc.from, tc.to, 1))
			if rec.Code != tc.code {
				t.Fatalf("%d %s", rec.Code, rec.Body)
			}
			if rec.Code != 200 {
				if !reflect.DeepEqual(user.ActivationLease, original) {
					t.Fatal(user.ActivationLease)
				}
				return
			}
			want := platformstate.UserActivationLease{"status": "active", "leaseId": "lease", "generation": 19, "metadata": meta, "reason": "chat", "lastActiveAt": 500, "targetGatewayId": "vm", "returnRequestedAt": int64(1234), "returnRequestedBy": "admin"}
			if !reflect.DeepEqual(user.ActivationLease, want) {
				t.Fatal(user.ActivationLease)
			}
			rec = productCall(h, "POST", path, strings.Replace(adminReturnBody, "1234", "2222", 1))
			if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"adopted":true`) || !reflect.DeepEqual(user.ActivationLease, want) {
				t.Fatal(rec.Body)
			}
			for key, val := range map[string]any{"status": "returning", "generation": 20, "leaseId": "different"} {
				prior := user.ActivationLease[key]
				user.ActivationLease[key] = val
				if rec := productCall(h, "POST", path, adminReturnBody); rec.Code != 409 {
					t.Fatalf("%s: %d %s", key, rec.Code, rec.Body)
				}
				user.ActivationLease[key] = prior
			}
		})
	}
}

func TestAdminTerminateIntent(t *testing.T) {
	const now = int64(1800000000000)
	const body = `{"status":"failed","reason":"admin-terminate","leaseId":"lease","generation":19,"expectedLeaseId":"lease","expectedGeneration":19,"expectedStatuses":["failed"],"metadata":{"operatorTerminateRequestedAt":1234,"operatorTerminateRequestedBy":"admin"}}`
	for _, tc := range []struct {
		name                  string
		status                string
		age                   int64
		shared, owner, legacy bool
		want                  int
	}{
		{"failed", "failed", 0, true, true, false, 200},
		{"stale activation", "activating", 600001, true, true, false, 200},
		{"recent activation", "activating", 600000, true, true, false, 409},
		{"still on isolated", "failed", 0, false, true, false, 409},
		{"wrong claim", "failed", 0, true, false, false, 409},
		{"legacy Product", "failed", 0, true, true, true, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			uid := "u1"
			lease := platformstate.UserActivationLease{"leaseId": "lease", "generation": 19, "status": tc.status, "activatingAt": now - tc.age, "requestedAt": now - 900000, "targetGatewayId": "vm"}
			u := &platformstate.PlatformUserRecord{UID: uid, Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: "shared"}, ActivationLease: lease}
			alloc := &platformstate.IsolatedGatewayAllocation{Kind: "disposable-builder", ClaimedByUID: uid, LeaseID: "lease", Generation: 19}
			if !tc.owner {
				alloc.ClaimedByUID = "other"
			}
			if !tc.shared {
				u.Gateway.GatewayID = "vm"
			}
			store := &mockPlatformStore{users: map[string]*platformstate.PlatformUserRecord{uid: u}, gateways: map[string]*platformstate.GatewayRoot{
				"shared": {GatewayID: "shared", GatewayClass: "shared", DesiredStatus: "running"},
				"vm":     {GatewayID: "vm", GatewayClass: "isolated", OwnerUID: &uid, Allocation: alloc},
			}}
			h := NewPlatformStateAPIHandler(PlatformStateAPIDeps{Store: store, Now: func() time.Time { return time.UnixMilli(now) }})
			req := strings.ReplaceAll(body, "failed", tc.status)
			if tc.legacy {
				req = strings.NewReplacer(`"expectedStatuses":["failed"],`, "", "failed", "returning", "operatorTerminateRequested", "terminationRequested").Replace(body)
			}
			rec := productCall(h, "POST", "/users/u1/activation-lease", req)
			if rec.Code != tc.want {
				t.Fatalf("%d %s", rec.Code, rec.Body)
			}
			if rec.Code == 200 {
				l := u.ActivationLease
				if l["status"] != "returning" || l["operatorTerminateRequestedAt"] != int64(1234) || l["returnRequestedBy"] != "admin" || l["returnRequestedAt"] != int64(1234) || l["operatorTerminateRequestedBy"] != "admin" {
					t.Fatal(l)
				}
			} else if !reflect.DeepEqual(u.ActivationLease, lease) {
				t.Fatal(u.ActivationLease)
			}
		})
	}
}

func TestAdminTerminationPreservesReturn(t *testing.T) {
	uid := "u-lease"
	store := &mockPlatformStore{
		users: map[string]*platformstate.PlatformUserRecord{uid: {
			UID: uid, Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: "shared-a"},
		}},
		gateways: map[string]*platformstate.GatewayRoot{
			"shared-a": {GatewayID: "shared-a", GatewayClass: "shared", DesiredStatus: "running"},
			"vm-a": {GatewayID: "vm-a", GatewayClass: "isolated", OwnerUID: &uid, Allocation: &platformstate.IsolatedGatewayAllocation{
				Kind: "disposable-builder", ClaimedByUID: uid, LeaseID: "lease", Generation: 19,
			}},
		},
	}
	checkTerminationAfterReturn(t, NewPlatformStateAPIHandler(PlatformStateAPIDeps{Store: store}))
}

// Exercise identical Product requests against the in-memory and PostgreSQL stores.
func checkTerminationAfterReturn(t *testing.T, h http.Handler) {
	t.Helper()
	const path = "/users/u-lease/activation-lease"
	call := func(body, fragment string) {
		t.Helper()
		rec := productCall(h, "POST", path, body)
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), fragment) {
			t.Fatalf("expected %s, got %d %s", fragment, rec.Code, rec.Body)
		}
	}
	call(`{"leaseId":"lease","generation":19,"status":"active","targetGatewayId":"vm-a","metadata":{"observedAt":1000}}`, `"requestedAt":1000`)
	call(adminReturnBody, `"adopted":false`)
	const terminate = `{"status":"active","reason":"admin-terminate","leaseId":"lease","generation":19,"expectedLeaseId":"lease","expectedGeneration":19,"expectedStatuses":["active"],"metadata":{"operatorTerminateRequestedAt":2000,"operatorTerminateRequestedBy":"second"}}`
	call(terminate, `"adopted":false`)
	retry := strings.NewReplacer("active", "returning", "2000", "3000", "second", "third").Replace(terminate)
	call(retry, `"adopted":true`)
	rec := productCall(h, "GET", "/users/u-lease", "")
	for _, field := range []string{`"status":"returning"`, `"returnRequestedAt":1234`, `"returnRequestedBy":"admin"`, `"operatorTerminateRequestedAt":2000`, `"operatorTerminateRequestedBy":"second"`} {
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), field) {
			t.Fatalf("missing %s after termination retry: %d %s", field, rec.Code, rec.Body)
		}
	}
}
