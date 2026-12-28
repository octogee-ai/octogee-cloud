package adminapi

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

const (
	drainSource = "shared-draining"
	drainTarget = "shared-replacement"
)

type sharedDrainFixture struct{ *placementFixture }

func newSharedDrainFixture(t *testing.T) sharedDrainFixture {
	t.Helper()
	f := sharedDrainFixture{&placementFixture{t: t, db: postgresAdminFixture(t), now: 9_000_000}}
	f.root(drainSource, placementRow{"desiredStatus": "draining"})
	f.runtime(drainSource, f.ready(), nil)
	f.root(drainTarget, nil)
	f.runtime(drainTarget, f.ready(), nil)
	f.targetStatus("ready")
	f.check(f.db.ControllerState.PutSharedPoolScaler(t.Context(), platformstate.SharedPoolScalerState{
		SchemaVersion: 1, ActionSequence: 1,
		Replacements: []map[string]any{{"sourceGatewayId": drainSource, "targetGatewayId": drainTarget}},
	}, true, nil))
	return f
}

func (f sharedDrainFixture) targetStatus(status string) {
	f.t.Helper()
	f.check(f.db.FleetRegistry.Patch(f.t.Context(), drainTarget, placementRow{"kubernetes": placementRow{"status": status, "readyPods": 1, "totalPods": 1, "observedAt": f.now - 1000}}, nil))
}

func (f sharedDrainFixture) settled(uid, slug string) {
	f.t.Helper()
	f.user(uid, slug, drainSource, placementRow{"openclaw": placementRow{"status": "complete"}, "provisioning": placementRow{"status": "complete"}})
}

func (f sharedDrainFixture) move(uid string) PlacementMove {
	f.t.Helper()
	a, err := f.db.Gateways.GetAssignment(f.t.Context(), drainSource, uid)
	f.check(err)
	return SharedDrainMove(*a, drainTarget, 5)
}

func (f sharedDrainFixture) failedMove(uid string) string {
	f.t.Helper()
	return f.priorMove(uid, nil, nil)
}

func (f sharedDrainFixture) priorMove(uid string, change, input placementRow) string {
	f.t.Helper()
	m := f.move(uid)
	row := placementRow{
		"kind": "migrate-user", "status": "failed", "origin": "automatic", "createdBy": placementActor, "createdAt": 2000,
		"startedAt": 2100, "completedAt": 2200, "rolledBack": true, "gatewayId": drainTarget, "inputUid": uid,
		"input": placementRow{"uid": uid, "userSlug": m.Slug, "fromGatewayId": drainSource, "toGatewayId": drainTarget, "source": placementSource, "durableRebuild": true},
	}
	maps.Copy(row, change)
	maps.Copy(row["input"].(placementRow), input)
	f.operation(m.ID, row)
	return m.ID
}

func (f sharedDrainFixture) arrive(uid string) {
	f.t.Helper()
	ctx := f.t.Context()
	a, err := f.db.Gateways.GetAssignment(ctx, drainSource, uid)
	f.check(err)
	f.assignment(drainTarget, uid, a.Slug, "serving", a.Epoch+1)
	f.mirror(uid, drainTarget)
	f.check(f.db.Transaction(ctx, platformstate.TransactionOptions{Label: "fixture.arrive"}, func(tx *platformstate.Store) error {
		return tx.Gateways.DeleteAssignment(ctx, drainSource, uid, nil)
	}))
}

func (f sharedDrainFixture) enqueue(uid string) (int, placementRow) {
	f.t.Helper()
	return f.request(uid, placementSource, true)
}

func (f sharedDrainFixture) request(uid, source string, drain bool) (int, placementRow) {
	f.t.Helper()
	m := f.move(uid)
	fields := placementRow{
		"slug": m.Slug, "fromGatewayId": m.From, "toGatewayId": m.To, "source": source, "operationId": m.ID,
		"expectedTargetUsersAtMost": 5,
	}
	if drain {
		fields["sharedDrain"] = placementRow{"pairedTargetGatewayId": drainTarget}
	}
	body, err := json.Marshal(fields)
	f.check(err)
	server := NewServer(ServerDeps{Store: f.db, Now: func() time.Time { return time.UnixMilli(f.now) },
		Identity: IdentityProviderFunc{Fn: func(context.Context, string) (VerifiedIdentity, error) {
			return VerifiedIdentity{OwnerID: "operator", Operator: true, OperatorOnly: true}, nil
		}},
	})
	defer server.Shutdown(f.t.Context())
	req := httptest.NewRequest("POST", "/api/admin/users/"+uid+"/placement-migrations", strings.NewReader(string(body)))
	req.Header.Set("Authorization", "Bearer operator")
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	server.Handler().ServeHTTP(w, req)
	var out placementRow
	f.check(json.Unmarshal(w.Body.Bytes(), &out))
	return w.Code, out
}

// pass offers every user of the draining gateway once, as the placement client
// does: it goes on after a refusal that holds one user and ends at any other.
func (f sharedDrainFixture) pass() (moved []string, held map[string]string) {
	f.t.Helper()
	held = map[string]string{}
	rows, err := f.db.Gateways.ListAssignments(f.t.Context(), drainSource, 0)
	f.check(err)
	for _, a := range rows {
		status, reply := f.enqueue(a.UID)
		reason := asString(reply["reasonCode"])
		switch {
		case status == 200:
			moved = append(moved, a.UID)
		case status == 409 && (reason == "user-held" || reason == "migration-terminal"):
			held[a.UID] = reason
		default:
			f.t.Logf("pass ended at %s: %d %v", a.UID, status, reply)
			return moved, held
		}
	}
	return moved, held
}

func TestPostgresSharedDrainPassesHeldUsers(t *testing.T) {
	ctx := t.Context()
	f := newSharedDrainFixture(t)
	f.settled("held-1", "ada")
	f.settled("held-2", "ben")
	f.settled("movable", "cleo")
	parent := f.failedMove("held-1")
	f.check(f.db.Users.SetFence(ctx, "held-2", "pendingNativeSchedulerRetirement", placementRow{"uid": "held-2"}, "absent"))

	moved, held := f.pass()
	if len(moved) != 1 || moved[0] != "movable" || held["held-1"] != "migration-terminal" || held["held-2"] != "user-held" {
		t.Fatalf("moved %v, held %v", moved, held)
	}
	op, err := f.db.Journal.GetOperation(ctx, parent)
	f.check(err)
	if op.Status != "failed" {
		t.Fatalf("the pass re-armed the failed move: %s", op.Status)
	}

	f.check(f.db.Journal.PatchOperation(ctx, f.move("movable").ID, placementRow{"status": "succeeded", "completedAt": f.now}, nil))
	f.arrive("movable")
	retire := func() error {
		root, err := f.db.Gateways.GetRoot(ctx, drainSource)
		f.check(err)
		return f.db.Transaction(ctx, platformstate.TransactionOptions{Label: "fixture.retire"}, func(tx *platformstate.Store) error {
			return ClaimRetirement(ctx, tx, root, "retire-drained", "fixture", f.now, map[string]any{})
		})
	}
	var refusal retirementRefusal
	if err := retire(); !errors.As(err, &refusal) || !strings.Contains(err.Error(), "still has assigned users") {
		t.Fatalf("retired a gateway that still serves held users: %v", err)
	}
	f.arrive("held-1")
	f.arrive("held-2")
	f.check(retire())
}

func TestPostgresSharedDrainRefusalScope(t *testing.T) {
	const uid = "first"
	patch := func(f sharedDrainFixture, row placementRow) {
		f.check(f.db.Users.Patch(f.t.Context(), uid, row, nil))
	}
	for _, tc := range []struct {
		name, reason string
		arrange      func(sharedDrainFixture)
	}{
		{"operator manages the user", "user-held", func(f sharedDrainFixture) {
			patch(f, placementRow{"openclaw": placementRow{"status": "complete", "managedBy": "operator"}})
		}},
		{"account is suspended", "user-held", func(f sharedDrainFixture) {
			patch(f, placementRow{"accountLifecycle": placementRow{"status": "suspended"}})
		}},
		{"runtime reset is not acknowledged", "user-held", func(f sharedDrainFixture) {
			f.check(f.db.Users.SetFence(f.t.Context(), uid, "runtimeReset", placementRow{"operationId": "reset", "status": "pending", "generation": 1}, "absent"))
		}},
		{"user setup failed", "user-held", func(f sharedDrainFixture) {
			patch(f, placementRow{"openclaw": placementRow{"status": "failed"}})
		}},
		{"stray second assignment", "user-held", func(f sharedDrainFixture) {
			f.root("shared-third", nil)
			f.assignment("shared-third", uid, "ada", "serving", 1)
		}},
		{"user record names another gateway", "user-held", func(f sharedDrainFixture) {
			f.assignment(drainTarget, uid, "ada", "serving", 1)
			f.mirror(uid, drainTarget)
		}},
		{"user belongs to another store cell", "user-held", func(f sharedDrainFixture) {
			patch(f, placementRow{"agentStoreShardId": "agent_store_02"})
		}},
		{"Builder wake is queued on a parked lease", "user-held", func(f sharedDrainFixture) {
			f.lease(uid, placementRow{"status": "parked", "leaseId": "lease", "generation": 1, "pendingDemand": placementRow{"requestedAt": 1}})
		}},
		{"earlier move was superseded", "user-held", func(f sharedDrainFixture) {
			f.priorMove(uid, placementRow{"status": "running", "supersededBy": "later"}, nil)
		}},
		{"operation id holds another user's failed move", "assignment-changed", func(f sharedDrainFixture) {
			f.settled("second", "ben")
			f.priorMove(uid, placementRow{"inputUid": "second"}, placementRow{"uid": "second", "userSlug": "ben"})
		}},
		{"operation id holds a failed operation of another kind", "assignment-changed", func(f sharedDrainFixture) {
			f.priorMove(uid, placementRow{"kind": "prewarm-gateway"}, nil)
		}},
		{"operation id holds a running operator move", "assignment-changed", func(f sharedDrainFixture) {
			f.priorMove(uid, placementRow{"status": "running", "origin": "operator", "createdBy": "operator"}, nil)
		}},
		{"operation id holds a move from another gateway", "assignment-changed", func(f sharedDrainFixture) {
			f.priorMove(uid, nil, placementRow{"fromGatewayId": "shared-third"})
		}},
		{"another operation of the user is running", "assignment-changed", func(f sharedDrainFixture) {
			f.operation("other", placementRow{"kind": "prewarm-gateway", "status": "running", "inputUid": uid, "createdAt": 1})
		}},
		{"replacement is not ready", "gateway-not-ready", func(f sharedDrainFixture) { f.targetStatus("pending") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSharedDrainFixture(t)
			f.settled(uid, "ada")
			tc.arrange(f)
			if status, reply := f.enqueue(uid); status != 409 || reply["reasonCode"] != tc.reason || asString(reply["reason"]) == "" {
				t.Fatalf("got %d %v, want 409 %s", status, reply, tc.reason)
			}
		})
	}
}

func TestPostgresHeldUserCodesBelongToTheirRequest(t *testing.T) {
	const uid = "first"
	patch := func(f sharedDrainFixture, row placementRow) {
		f.check(f.db.Users.Patch(f.t.Context(), uid, row, nil))
	}
	for _, tc := range []struct {
		name                    string
		drain, placement, lease string
		arrange                 func(f sharedDrainFixture, source string)
	}{
		{"operator manages the user", "user-held", "user-held", "assignment-changed", func(f sharedDrainFixture, _ string) {
			patch(f, placementRow{"openclaw": placementRow{"status": "complete", "managedBy": "operator"}})
		}},
		{"earlier move failed", "migration-terminal", "migration-terminal", "assignment-changed", func(f sharedDrainFixture, source string) {
			f.priorMove(uid, nil, placementRow{"source": source})
		}},
		{"account is suspended", "user-held", "account-not-interactive", "account-not-interactive", func(f sharedDrainFixture, _ string) {
			patch(f, placementRow{"accountLifecycle": placementRow{"status": "suspended"}})
		}},
		{"user setup is not complete", "user-held", "user-held", "assignment-changed", func(f sharedDrainFixture, _ string) {
			patch(f, placementRow{"openclaw": placementRow{"status": "provisioning"}})
		}},
	} {
		for _, request := range []struct {
			name, source, reason string
			drain                bool
		}{
			{"drain", placementSource, tc.drain, true},
			{"placement", placementSource, tc.placement, false},
			{"lease", leaseSource, tc.lease, false},
		} {
			t.Run(tc.name+"/"+request.name, func(t *testing.T) {
				f := newSharedDrainFixture(t)
				f.settled(uid, "ada")
				tc.arrange(f, request.source)
				status, reply := f.request(uid, request.source, request.drain)
				if status != 409 || reply["reasonCode"] != request.reason {
					t.Fatalf("got %d %v, want 409 %s", status, reply, request.reason)
				}
				// The placement client retries a lease move on this exact text.
				if tc.name == "user setup is not complete" && request.source == leaseSource && reply["reason"] != "migration endpoints not settled" {
					t.Fatalf("lost the text of the timed retry: %v", reply)
				}
			})
		}
	}
}

func TestPostgresASupersededDrainTellsTheClientToStopThatDrain(t *testing.T) {
	setReplacements := func(f sharedDrainFixture, rows []map[string]any) {
		state, err := f.db.ControllerState.GetSharedPoolScaler(f.t.Context())
		f.check(err)
		next := *state
		next.ActionSequence++
		next.Replacements = rows
		f.check(f.db.ControllerState.PutSharedPoolScaler(f.t.Context(), next, false, nil))
	}
	for name, change := range map[string]func(sharedDrainFixture){
		"the source serves again": func(f sharedDrainFixture) {
			f.check(f.db.Gateways.PatchRoot(f.t.Context(), drainSource, placementRow{"desiredStatus": "running"}, nil))
		},
		"the source is restarting": func(f sharedDrainFixture) {
			f.check(f.db.Gateways.PatchRoot(f.t.Context(), drainSource, placementRow{"runtimeRestartFence": placementRow{"operationId": "restart-1"}}, nil))
		},
		"the target stopped": func(f sharedDrainFixture) {
			f.check(f.db.Gateways.PatchRoot(f.t.Context(), drainTarget, placementRow{"desiredStatus": "draining"}, nil))
		},
		"the pairing ended": func(f sharedDrainFixture) { setReplacements(f, nil) },
		"the source has another replacement": func(f sharedDrainFixture) {
			setReplacements(f, []map[string]any{{"sourceGatewayId": drainSource, "targetGatewayId": "shared-other"}})
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSharedDrainFixture(t)
			f.settled("uid-lin", "lin")
			change(f)
			status, reply := f.enqueue("uid-lin")
			if status != 409 || reply["code"] != "precondition-failed" || reply["reasonCode"] != "shared-drain-superseded" {
				t.Fatalf("%d %v", status, reply)
			}
			op, err := f.db.Journal.GetOperation(t.Context(), f.move("uid-lin").ID)
			f.check(err)
			if op != nil {
				t.Fatalf("queued %+v", op)
			}
		})
	}
}
