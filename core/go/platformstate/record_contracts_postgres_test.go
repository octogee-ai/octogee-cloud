package platformstate

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/octogee-ai/octogee-cloud/core/go/secretstore"
)

func TestPostgresRecordContracts(t *testing.T) {
	t.Parallel()
	db, cleanup := openTestPool(t, "go_record_contracts")
	defer cleanup()
	for name, check := range map[string]func(*testing.T, *Store){
		"admission":          testAdmission,
		"store cells":        testStoreCellNeverChanges,
		"user fences":        testUserFences,
		"chat accounts":      testChatAccounts,
		"gateway lookups":    testGatewayLookups,
		"release appends":    testReleaseAppends,
		"transfer claims":    testTransferClaims,
		"access grants":      testAccessGrants,
		"user secrets":       testUserSecrets,
		"workspace records":  testWorkspaceRecords,
		"machine name claim": testMachineNameClaim,
		"subscription owner": testSubscriptionOwner,
		"batch snapshots":    testBatchSnapshots,
		"transactions":       testTransactionOutcomes,
	} {
		t.Run(name, func(t *testing.T) { check(t, db) })
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func wantFence(t *testing.T, err error, fence string) {
	t.Helper()
	var mismatch *FenceMismatchError
	if !errors.As(err, &mismatch) || mismatch.Fence != fence {
		t.Fatalf("got %v, want a %s fence mismatch", err, fence)
	}
}

func wantMissing(t *testing.T, err error, aggregate string) {
	t.Helper()
	var missing *MissingRecordError
	if !errors.As(err, &missing) || missing.Record.Aggregate != aggregate {
		t.Fatalf("got %v, want a missing %s", err, aggregate)
	}
}

func wantDuplicate(t *testing.T, err error, holders ...string) {
	t.Helper()
	var duplicate *DuplicateRecordError
	if !errors.As(err, &duplicate) || !slices.Equal(duplicate.KeysFound, holders) {
		t.Fatalf("got %v, want a value held by %v", err, holders)
	}
}

func seedUser(t *testing.T, db *Store, uid string) {
	t.Helper()
	must(t, db.Users.Create(t.Context(), NewUserRecord{UID: uid, CreatedAt: 1}))
}

func seedGateway(t *testing.T, db *Store, id string, fields map[string]any) {
	t.Helper()
	root := map[string]any{
		"gatewayId": id, "createdAt": 1, "createdBy": "ci", "updatedAt": 1, "updatedBy": "ci", "latestRelease": 0, "desiredRelease": 0,
		"desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "isolated", "imageProfile": "isolated",
	}
	for k, v := range fields {
		root[k] = v
	}
	must(t, db.Gateways.CreateRoot(t.Context(), root))
}

func readUser(t *testing.T, db *Store, uid string) *PlatformUserRecord {
	t.Helper()
	user, err := db.Users.Get(t.Context(), uid)
	if err != nil || user == nil {
		t.Fatalf("user %s: %+v, %v", uid, user, err)
	}
	return user
}

func testAdmission(t *testing.T, db *Store) {
	ctx := t.Context()
	shard, other := "agent_store_01", "agent_store_02"
	admit := func(uid, slug string, shard *string) error {
		return db.Users.Admit(ctx, uid, AdmitUserInput{Slug: slug, Persona: map[string]any{"name": slug}, CreatedAt: 50, ProvisioningStartedAt: 60, AgentStoreShardID: shard})
	}
	must(t, db.Users.Create(ctx, NewUserRecord{UID: "admit-known", CreatedAt: 1, AgentStoreShardID: &shard}))
	wantFence(t, admit("admit-known", "known", &other), "present")
	must(t, admit("admit-known", "known", nil))
	must(t, admit("admit-new", "new", &shard))
	for uid, created := range map[string]int64{"admit-known": 1, "admit-new": 50} {
		user := readUser(t, db, uid)
		if !user.Admitted || user.Provisioning.Status != "in_progress" || user.CreatedAt == nil || *user.CreatedAt != created || *user.AgentStoreShardID != shard {
			t.Errorf("%s admitted as %+v", uid, user)
		}
	}
	wantFence(t, admit("admit-known", "known", nil), "absent")

	seedUser(t, db, "admit-named")
	must(t, db.Users.Patch(ctx, "admit-named", map[string]any{"slug": "chosen"}, nil))
	wantFence(t, admit("admit-named", "different", nil), "present")
	if user := readUser(t, db, "admit-named"); user.Admitted || user.Provisioning.Status != "" {
		t.Errorf("refused admission changed %+v", user)
	}
	wantDuplicate(t, admit("admit-thief", "new", nil), "admit-thief")
}

func testStoreCellNeverChanges(t *testing.T, db *Store) {
	ctx := t.Context()
	cell := func(id any) map[string]any { return map[string]any{"agentStoreShardId": id} }
	seedUser(t, db, "celled")
	seedGateway(t, db, "celled-gw", nil)
	for record, patch := range map[string]func(map[string]any) error{
		"user":    func(fields map[string]any) error { return db.Users.Patch(ctx, "celled", fields, nil) },
		"gateway": func(fields map[string]any) error { return db.Gateways.PatchRoot(ctx, "celled-gw", fields, nil) },
	} {
		t.Run(record, func(t *testing.T) {
			if err := patch(cell("cell-two")); err == nil {
				t.Fatal("stored an invalid cell")
			}
			must(t, patch(cell("agent_store_02")))
			must(t, patch(cell("agent_store_02")))
			wantFence(t, patch(cell("agent_store_03")), "present")
			if err := patch(cell(nil)); err == nil {
				t.Fatal("cleared the cell")
			}
		})
	}
	root, err := db.Gateways.GetRoot(ctx, "celled-gw")
	if user := readUser(t, db, "celled"); err != nil || *user.AgentStoreShardID != "agent_store_02" || *root.AgentStoreShardID != "agent_store_02" {
		t.Fatalf("refused patch moved a store cell: %v", err)
	}
}

func testUserFences(t *testing.T, db *Store) {
	ctx := t.Context()
	const uid = "fenced"
	seedUser(t, db, uid)
	seedGateway(t, db, "fence-gw", nil)
	stale := readUser(t, db, uid).Revision
	must(t, db.Users.Patch(ctx, uid, map[string]any{"role": "admin"}, &UserFence{Revision: stale, HasGatewayID: true, ProvisioningStatus: "absent"}))

	patch := map[string]any{"displayName": "changed"}
	elsewhere := "elsewhere"
	wantFence(t, db.Users.Patch(ctx, uid, patch, &UserFence{Revision: stale}), "revision")
	wantFence(t, db.Users.Patch(ctx, uid, patch, &UserFence{HasGatewayID: true, GatewayID: &elsewhere}), "gatewayId")
	wantFence(t, db.Users.Patch(ctx, uid, patch, &UserFence{ProvisioningStatus: "in_progress"}), "status")
	wantMissing(t, db.Users.Patch(ctx, "nobody", patch, &UserFence{Revision: stale}), "builder")
	wantMissing(t, db.Users.Patch(ctx, "nobody", patch, nil), "builder")
	if user := readUser(t, db, uid); user.DisplayName != nil {
		t.Errorf("refused patch wrote %q", *user.DisplayName)
	}

	mirror := map[string]any{"gatewayId": "fence-gw", "gatewayAssignedAt": 2}
	if err := db.Users.SetGatewayMirror(ctx, uid, mirror, nil); err == nil {
		t.Error("pointed a user at a gateway that never assigned them")
	}
	must(t, db.Gateways.CreateAssignment(ctx, GatewayAssignment{GatewayID: "fence-gw", UID: uid, Slug: uid, Source: "onboarding", State: "serving", Epoch: 1, CreatedAt: 1, UpdatedAt: 1}))
	must(t, db.Users.SetGatewayMirror(ctx, uid, mirror, &UserFence{HasGatewayID: true}))
	if err := db.Gateways.DeleteAssignment(ctx, "fence-gw", uid, nil); err == nil {
		t.Error("removed the assignment a user still points at")
	}
	must(t, db.Users.SetGatewayMirror(ctx, uid, Clear, nil))

	lease := func(id string, generation int) map[string]any {
		return map[string]any{"leaseId": id, "generation": generation, "status": "active"}
	}
	first, one, two := "lease-1", 1, 2
	must(t, db.Users.SetActivationLease(ctx, uid, lease(first, 1), ActivationLeaseFence{HasLeaseID: true, HasGeneration: true}))
	for _, lost := range []ActivationLeaseFence{
		{HasLeaseID: true},
		{HasLeaseID: true, LeaseID: &elsewhere},
		{HasLeaseID: true, LeaseID: &first, HasGeneration: true, Generation: &two},
		{HasLeaseID: true, LeaseID: &first, Statuses: []string{"failed"}},
	} {
		wantFence(t, db.Users.SetActivationLease(ctx, uid, Clear, lost), "leaseId")
	}
	must(t, db.Users.SetActivationLease(ctx, uid, Clear, ActivationLeaseFence{HasLeaseID: true, LeaseID: &first, HasGeneration: true, Generation: &one, Statuses: []string{"active"}}))
	wantMissing(t, db.Users.SetActivationLease(ctx, "nobody", Clear, ActivationLeaseFence{HasLeaseID: true}), "builder")
}

func testChatAccounts(t *testing.T, db *Store) {
	ctx := t.Context()
	seedUser(t, db, "chat-a")
	seedUser(t, db, "chat-b")
	link := func(uid string, id any, also map[string]any) error {
		patch := map[string]any{"mattermostUserId": id}
		for k, v := range also {
			patch[k] = v
		}
		return db.Users.Patch(ctx, uid, patch, nil)
	}
	owner := func(id string) string {
		user, err := db.Users.FindByMattermostUserID(ctx, id)
		must(t, err)
		if user == nil {
			return ""
		}
		return user.UID
	}
	must(t, link("chat-a", "account-1", nil))
	before := readUser(t, db, "chat-a").Revision
	must(t, link("chat-a", "account-2", nil))
	if after := readUser(t, db, "chat-a").Revision; after == before {
		t.Error("moving a user to another account kept their revision")
	}
	if owner("account-1") != "" || owner("account-2") != "chat-a" {
		t.Errorf("accounts held by %q and %q", owner("account-1"), owner("account-2"))
	}
	wantDuplicate(t, link("chat-b", "account-2", map[string]any{"displayName": "thief"}), "chat-a")
	if user := readUser(t, db, "chat-b"); user.DisplayName != nil || user.MattermostUserID != nil {
		t.Errorf("a refused account left part of its patch: %+v", user)
	}
	must(t, link("chat-a", Clear, nil))
	must(t, link("chat-b", "account-2", nil))
	if owner("account-2") != "chat-b" {
		t.Error("a released account could not be reused")
	}
}

func testGatewayLookups(t *testing.T, db *Store) {
	ctx := t.Context()
	seedGateway(t, db, "look-a", map[string]any{"serviceAccountName": "sa-one"})
	seedGateway(t, db, "look-b", map[string]any{"serviceAccountName": "sa-two"})
	seedGateway(t, db, "look-c", map[string]any{"serviceAccountName": "sa-two"})
	if root, err := db.Gateways.FindRootByServiceAccountName(ctx, "sa-one"); err != nil || root == nil || root.GatewayID != "look-a" {
		t.Errorf("sa-one resolved to %+v, %v", root, err)
	}
	if root, err := db.Gateways.FindRootByServiceAccountName(ctx, "sa-none"); err != nil || root != nil {
		t.Errorf("unknown account resolved to %+v, %v", root, err)
	}
	_, err := db.Gateways.FindRootByServiceAccountName(ctx, "sa-two")
	wantDuplicate(t, err, "look-b", "look-c")

	seedUser(t, db, "look-1")
	seedUser(t, db, "look-2")
	assign := func(gateway, uid, slug string) error {
		return db.Gateways.CreateAssignment(ctx, GatewayAssignment{GatewayID: gateway, UID: uid, Slug: slug, Source: "onboarding", State: "serving", Epoch: 3, CreatedAt: 1, UpdatedAt: 1})
	}
	must(t, assign("look-a", "look-1", "mira"))
	wantDuplicate(t, assign("look-a", "look-2", "mira"), "look-a/look-2")
	must(t, assign("look-b", "look-2", "mira"))
	wantMissing(t, assign("look-gone", "look-1", "mira"), "gateway")
	for gateway, uid := range map[string]string{"look-a": "look-1", "look-b": "look-2", "look-c": ""} {
		found, err := db.Gateways.FindAssignmentBySlug(ctx, gateway, "mira")
		must(t, err)
		if (found == nil) != (uid == "") || found != nil && found.UID != uid {
			t.Errorf("mira on %s is %+v, want %q", gateway, found, uid)
		}
	}
	stable := func(gateway, slug string, want bool) {
		t.Helper()
		a, err := db.Gateways.StableAssignment(ctx, gateway, "look-1", slug)
		must(t, err)
		if (a != nil) != want || a != nil && a.Epoch != 3 {
			t.Errorf("stable assignment for %s/%s = %+v, want present %t", gateway, slug, a, want)
		}
	}
	stable("look-a", "mira", true)
	stable("look-b", "mira", false)
	stable("look-a", "other", false)
	must(t, assign("look-c", "look-1", "other"))
	stable("look-a", "mira", false)
	must(t, db.Gateways.DeleteAssignment(ctx, "look-c", "look-1", nil))
	for _, patch := range []map[string]any{
		{"state": "quiescing"},
		{"state": "serving", "sharedSurgeForwardRecovery": map[string]any{"phase": "source-flushed"}},
	} {
		must(t, db.Gateways.PatchAssignment(ctx, "look-a", "look-1", patch, nil))
		stable("look-a", "mira", false)
	}
	older := 2
	wantFence(t, db.Gateways.PatchAssignment(ctx, "look-a", "look-1", map[string]any{"state": "draining"}, &GatewayAssignmentFence{Epoch: &older}), "epoch")
	wantFence(t, db.Gateways.DeleteAssignment(ctx, "look-a", "look-1", &GatewayAssignmentFence{States: []string{"draining"}}), "status")
	must(t, db.Gateways.DeleteRoot(ctx, "look-a", nil))
	if found, err := db.Gateways.GetAssignment(ctx, "look-a", "look-1"); err != nil || found != nil {
		t.Errorf("deleted gateway kept %+v, %v", found, err)
	}
}

func testReleaseAppends(t *testing.T, db *Store) {
	ctx := t.Context()
	seedGateway(t, db, "release", nil)
	appendRelease := func(id string, latest int) error {
		_, err := db.Gateways.AppendRelease(ctx, AppendGatewayReleaseInput{GatewayID: id, ExpectedLatestRelease: latest, CreatedAt: 2, CreatedBy: "ci", PayloadHash: "hash", Payload: map[string]any{}, UpdatedBy: "ci"})
		return err
	}
	var wg sync.WaitGroup
	results := make([]error, 4)
	for i := range results {
		wg.Go(func() { results[i] = appendRelease("release", 0) })
	}
	wg.Wait()
	won := 0
	for _, err := range results {
		if err == nil {
			won++
			continue
		}
		wantFence(t, err, "latestRelease")
	}
	root, err := db.Gateways.GetRoot(ctx, "release")
	must(t, err)
	releases, err := db.Gateways.ListReleases(ctx, "release", true, 0)
	must(t, err)
	if won != 1 || root.LatestRelease != 1 || root.DesiredRelease != 0 || len(releases) != 1 {
		t.Errorf("%d appends won; root %+v with %d releases", won, root, len(releases))
	}
	wantMissing(t, appendRelease("release-gone", 0), "gateway")
	if err := db.Gateways.CreateInitialRelease(ctx, GatewayRelease{GatewayID: "release", Release: 2, CreatedAt: 1, CreatedBy: "ci", PayloadHash: "hash", Payload: map[string]any{}}); err == nil {
		t.Error("stored a release beyond the root's latest")
	}
}

func testTransferClaims(t *testing.T, db *Store) {
	ctx := t.Context()
	id := MigrationTransferTaskID("mig/1", "final")
	owner, expires, restarts := "worker-1", int64(500), 0
	task := MigrationTransferTask{
		ID: id, Kind: "transfer", MigrationID: "mig/1", Slug: "mira", Mode: "final", SourceGatewayID: "a", TargetGatewayID: "b",
		Status: "running", Attempt: 1, AttemptID: "attempt-1", LeaseOwner: &owner, LeasePod: &MigrationTransferLeasePod{Name: "pod", UID: "pod-uid"},
		LeaseExpiresAt: &expires, LeaseRestartCount: &restarts, CreatedAt: 1, UpdatedAt: 1, StartedAt: 1,
	}
	must(t, db.MigrationTasks.Claim(ctx, task, "", true))
	other := "unrelated"
	checkBusy := func(gateway, slug *string, want bool) {
		t.Helper()
		busy, err := db.MigrationTasks.InFlight(ctx, gateway, slug)
		must(t, err)
		if busy != want {
			t.Fatalf("in-flight transfer = %t, want %t", busy, want)
		}
	}
	checkBusy(&task.SourceGatewayID, nil, true)
	checkBusy(&task.TargetGatewayID, &other, true)
	checkBusy(&other, &task.Slug, true)
	checkBusy(&other, &other, false)
	stored, err := db.MigrationTasks.Get(ctx, id)
	must(t, err)
	revision := stored.Revision
	task.Revision = revision
	if !reflect.DeepEqual(*stored, task) {
		t.Errorf("claimed %+v\nstored  %+v", task, *stored)
	}
	wantFence(t, db.MigrationTasks.Claim(ctx, task, "", true), "absent")

	retry := task
	retry.Attempt, retry.AttemptID = 2, "attempt-2"
	must(t, db.MigrationTasks.Claim(ctx, retry, revision, false))
	wantFence(t, db.MigrationTasks.Claim(ctx, retry, revision, false), "revision")

	finish := func(attempt int, attemptID, owner string, failure *string) error {
		return db.MigrationTasks.Finish(ctx, id, MigrationTransferClaim{Attempt: attempt, AttemptID: attemptID, LeaseOwner: owner}, 900, failure)
	}
	wantFence(t, finish(1, "attempt-1", owner, nil), "attemptId")
	wantFence(t, finish(2, "attempt-2", "worker-2", nil), "attemptId")
	failure := "disk full"
	must(t, finish(2, "attempt-2", owner, &failure))
	checkBusy(&task.TargetGatewayID, &task.Slug, false)
	wantFence(t, finish(2, "attempt-2", owner, nil), "status")
	wantMissing(t, db.MigrationTasks.Finish(ctx, "gone", MigrationTransferClaim{}, 900, nil), "migration-transfer-task")
	stored, err = db.MigrationTasks.Get(ctx, id)
	must(t, err)
	if stored.Status != "failed" || *stored.Error != failure || *stored.CompletedAt != 900 || stored.LeaseOwner != nil || stored.LeasePod != nil || stored.LeaseExpiresAt != nil || stored.LeaseRestartCount != nil {
		t.Errorf("finished as %+v", stored)
	}
	task.ID = "chosen-by-hand"
	if err := db.MigrationTasks.Claim(ctx, task, "", true); err == nil {
		t.Error("claimed a task under an id its migration does not derive")
	}
}

func testAccessGrants(t *testing.T, db *Store) {
	ctx := t.Context()
	must(t, db.Access.CreateControlTicket(ctx, ControlTicket{TicketHash: "ticket", GatewayID: "gw", UID: "u", CreatedAt: 1, ExpiresAt: 100, Grant: map[string]any{"scope": "ui"}}))
	var wg sync.WaitGroup
	results := make([]error, 4)
	for i := range results {
		wg.Go(func() { results[i] = db.Access.MarkControlTicketRedeemed(ctx, "ticket", int64(i+10)) })
	}
	wg.Wait()
	won := 0
	for _, err := range results {
		if err == nil {
			won++
			continue
		}
		wantFence(t, err, "absent")
	}
	if won != 1 {
		t.Errorf("ticket redeemed %d times", won)
	}

	must(t, db.Access.CreateGatewayTicket(ctx, GatewayTicket{TicketID: "gw-ticket", UID: "u", GatewayID: "gw", ExpiresAt: 100, Grant: map[string]any{"purpose": "chat"}}))
	wantFence(t, db.Access.DeleteGatewayTicket(ctx, "gw-ticket", "1"), "revision")
	ticket, err := db.Access.GetGatewayTicket(ctx, "gw-ticket")
	must(t, err)
	must(t, db.Access.DeleteGatewayTicket(ctx, "gw-ticket", ticket.Revision))

	for _, expires := range []int64{100, 200} {
		must(t, db.Access.PutControlSession(ctx, ControlSession{SessionHash: "session", GatewayID: "gw", UID: "u", ExpiresAt: expires, Grant: map[string]any{}}))
	}
	if session, err := db.Access.GetControlSession(ctx, "session"); err != nil || session == nil || session.ExpiresAt != 200 {
		t.Errorf("renewed session %+v, %v", session, err)
	}
	for range 2 {
		must(t, db.Access.DeleteControlSession(ctx, "session"))
	}
	if session, err := db.Access.GetControlSession(ctx, "session"); err != nil || session != nil {
		t.Errorf("deleted session %+v, %v", session, err)
	}

	uid := "u"
	ids := map[string]bool{}
	for _, denial := range []struct {
		at  int64
		uid *string
	}{{60_000, &uid}, {60_001, &uid}, {60_000, nil}, {120_000, &uid}} {
		id, err := db.Access.RecordAccessDenial(ctx, denial.at, "denied-gw", denial.uid, "not-owner", map[string]any{})
		must(t, err)
		ids[id] = true
	}
	var rows int
	must(t, db.pool.QueryRow(ctx, Qualify("SELECT count(*) FROM $schema.gateway_access_audit WHERE gateway_id = 'denied-gw'", db.schema)).Scan(&rows))
	if rows != 3 || len(ids) != 3 {
		t.Errorf("four denials in two minutes left %d rows under %d ids", rows, len(ids))
	}
}

func testUserSecrets(t *testing.T, db *Store) {
	ctx := t.Context()
	seedUser(t, db, "secret-a")
	seedUser(t, db, "secret-b")
	sql := func(statement string, args ...any) {
		t.Helper()
		_, err := db.pool.Exec(ctx, Qualify(statement, db.schema), args...)
		must(t, err)
	}
	const token = "token-plaintext"
	must(t, db.Secrets.Put(ctx, "secret-a", UserSecret{SecretID: "mattermost", PersonalToken: token}))
	access := "sealed"
	must(t, db.Secrets.Put(ctx, "secret-a", UserSecret{Kind: "connector", SecretID: "google", EncryptedAccessToken: &access, Detail: map[string]any{"scope": "mail"}}))
	if err := db.Secrets.Put(ctx, "secret-a", UserSecret{Kind: "connector", SecretID: "mattermost", PersonalToken: token}); err == nil {
		t.Error("stored a secret under another kind's id")
	}
	wantMissing(t, db.Secrets.Put(ctx, "nobody", UserSecret{SecretID: "mattermost", PersonalToken: token}), "builder")

	secrets, err := db.Secrets.List(ctx, "secret-a", "")
	must(t, err)
	if len(secrets) != 2 || secrets[0].Detail["scope"] != "mail" || *secrets[0].EncryptedAccessToken != access || secrets[1].PersonalToken != token {
		t.Errorf("listed %+v", secrets)
	}
	if secrets, err = db.Secrets.List(ctx, "secret-a", "connector"); err != nil || len(secrets) != 1 || secrets[0].SecretID != "google" {
		t.Errorf("listed connectors %+v, %v", secrets, err)
	}

	var stored string
	var plaintext *string
	must(t, db.pool.QueryRow(ctx, Qualify("SELECT encrypted_personal_token, personal_token FROM $schema.user_secrets WHERE uid = 'secret-a' AND secret_id = 'mattermost'", db.schema)).Scan(&stored, &plaintext))
	if plaintext != nil || stored == "" || strings.Contains(stored, token) {
		t.Error("the token is stored in the clear")
	}
	sql("INSERT INTO $schema.user_secrets (uid, secret_id, encrypted_personal_token) VALUES ('secret-b', 'mattermost', $1)", stored)
	if moved, err := db.Secrets.Get(ctx, "secret-b", "mattermost"); err == nil {
		t.Errorf("opened another user's ciphertext: %+v", moved)
	}

	unsealed := NewStore(StoreOptions{Pool: db.pool, Schema: db.schema})
	if err := unsealed.Secrets.Put(ctx, "secret-b", UserSecret{SecretID: "mattermost", PersonalToken: token}); err == nil {
		t.Error("stored a token without encryption")
	}
	if _, err := unsealed.Secrets.Get(ctx, "secret-a", "mattermost"); err == nil {
		t.Error("read a sealed token without encryption")
	}
	const oldKey, newKey = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=", "HxwdHBsaGRgXFhUUExIREA8ODQwLCgkIBwYFBAMCAQA="
	rotated, err := secretstore.NewRootKeyEncryptor(newKey, oldKey)
	must(t, err)
	if secret, err := NewStore(StoreOptions{Pool: db.pool, Schema: db.schema, Encryptor: rotated}).Secrets.Get(ctx, "secret-a", "mattermost"); err != nil || secret.PersonalToken != token {
		t.Errorf("token sealed under the previous key: %+v, %v", secret, err)
	}
}

func testWorkspaceRecords(t *testing.T, db *Store) {
	ctx := t.Context()
	for _, uid := range []string{"ws-owner", "ws-member"} {
		seedUser(t, db, uid)
	}
	must(t, db.Workspaces.Put(ctx, map[string]any{"slug": "orbit", "id": "ws-orbit", "ownerUid": "ws-owner", "mattermostTeamId": "team-1", "ownerActive": true}))
	must(t, db.Workspaces.Put(ctx, map[string]any{"slug": "orbit", "id": "ws-orbit", "ownerUid": "ws-owner", "mattermostTeamId": nil, "giteaOrgName": "org"}))
	must(t, db.Workspaces.PutProject(ctx, map[string]any{"workspaceSlug": "orbit", "projectSlug": "app", "ownerUid": "ws-owner", "name": "App", "agent": map[string]any{"id": "coach", "look": map[string]any{"hat": "red"}}}))
	must(t, db.Workspaces.PutProject(ctx, map[string]any{"workspaceSlug": "orbit", "projectSlug": "app", "ownerUid": "ws-owner", "name": nil, "agent": map[string]any{"look": map[string]any{"coat": "blue"}}}))
	workspace, err := db.Workspaces.Get(ctx, "orbit")
	must(t, err)
	project, err := db.Workspaces.GetProject(ctx, "orbit", "app")
	must(t, err)
	if workspace.MattermostTeamID == nil || *workspace.MattermostTeamID != "team-1" || !*workspace.OwnerActive || *workspace.GiteaOrgName != "org" {
		t.Errorf("a put with an absent team changed it: %+v", workspace)
	}
	if want := (map[string]any{"id": "coach", "look": map[string]any{"hat": "red", "coat": "blue"}}); *project.Name != "App" || !reflect.DeepEqual(project.Agent, want) {
		t.Errorf("merged project %+v", project)
	}
	wantFence(t, db.Workspaces.PatchProject(ctx, "orbit", "app", map[string]any{"name": "Late"}, "1"), "revision")
	wantMissing(t, db.Workspaces.PutProject(ctx, map[string]any{"workspaceSlug": "gone", "projectSlug": "app", "ownerUid": "ws-owner"}), "workspace")

	must(t, db.Workspaces.PutMember(ctx, map[string]any{"workspaceSlug": "orbit", "uid": "ws-member", "role": "member", "joinedAt": 5}))
	must(t, db.Workspaces.PutProjectMember(ctx, map[string]any{"workspaceSlug": "orbit", "projectSlug": "app", "uid": "ws-member", "role": "member", "joinedAt": 5}))
	scope := WorkspaceChannelScope{WorkspaceSlug: "orbit"}
	must(t, db.Workspaces.PutChannel(ctx, scope, map[string]any{"channelId": "general", "kind": "general", "mattermostChannelId": "chat-general"}))
	if slugs, err := db.Workspaces.ProjectMembershipWorkspaces(ctx, "ws-member"); err != nil || !slices.Equal(slugs, []string{"orbit"}) {
		t.Errorf("project memberships in %v, %v", slugs, err)
	}
	if err := db.Workspaces.LockRepositorySelection(ctx, "orbit"); err == nil {
		t.Error("locked repository names outside a transaction")
	}
	must(t, db.Transaction(ctx, TransactionOptions{Label: "transfer"}, func(tx *Store) error {
		if err := tx.Workspaces.LockRepositorySelection(ctx, "orbit"); err != nil {
			return err
		}
		err := db.Transaction(ctx, TransactionOptions{Label: "rename", LockTimeout: "100ms"}, func(other *Store) error {
			return other.Workspaces.PatchProject(ctx, "orbit", "app", map[string]any{"giteaRepoName": "moved"}, "")
		})
		if SQLState(err) != sqlStateLockNotAvailable {
			return fmt.Errorf("renamed a repository during its transfer: %w", err)
		}
		return nil
	}))

	must(t, db.Workspaces.Put(ctx, map[string]any{"slug": "orbit-two", "id": "ws-two", "ownerUid": "ws-owner"}))
	if err := db.Workspaces.Patch(ctx, "orbit-two", map[string]any{"mattermostTeamId": "team-1"}, ""); err == nil {
		_, err = db.Workspaces.FindByMattermostTeamID(ctx, "team-1")
		wantDuplicate(t, err, "orbit", "orbit-two")
	} else {
		wantDuplicate(t, err, "orbit-two")
	}
	must(t, db.Workspaces.Delete(ctx, "orbit"))
	members, err := db.Workspaces.MembersForUID(ctx, "ws-member")
	must(t, err)
	projects, err := db.Workspaces.ListProjects(ctx, "orbit")
	must(t, err)
	channels, err := db.Workspaces.ListChannels(ctx, scope)
	must(t, err)
	shared, err := db.Workspaces.ProjectMembershipWorkspaces(ctx, "ws-member")
	must(t, err)
	if len(members)+len(projects)+len(channels)+len(shared) != 0 {
		t.Errorf("deleted workspace kept %v %v %v %v", members, projects, channels, shared)
	}
}

func testMachineNameClaim(t *testing.T, db *Store) {
	ctx := t.Context()
	claim := func(name string, fn func(context.Context, *Store) error) error {
		return db.WithVMClaim(ctx, "project", "zone", name, fn)
	}
	idle := func(context.Context, *Store) error { return nil }
	must(t, claim("vm-1", func(context.Context, *Store) error {
		if err := claim("vm-1", idle); !errors.Is(err, ErrVMClaimed) {
			return fmt.Errorf("a second operation claimed the machine: %w", err)
		}
		return claim("vm-2", idle)
	}))
	calls := 0
	boom := errors.New("cloud request failed")
	if err := claim("vm-1", func(context.Context, *Store) error { calls++; return boom }); !errors.Is(err, boom) || calls != 1 {
		t.Errorf("a failed cloud request ran %d times: %v", calls, err)
	}
	must(t, claim("vm-1", idle))
	if err := claim("", idle); err == nil {
		t.Error("claimed a machine without a name")
	}
}

func testSubscriptionOwner(t *testing.T, db *Store) {
	ctx := t.Context()
	idle := func() error { return nil }
	entered, release := make(chan struct{}), make(chan struct{})
	first, waiting := make(chan error, 1), make(chan error, 1)
	var released atomic.Bool
	go func() {
		first <- db.WithSubscriptionOwner(ctx, "sub-a", false, func() error {
			close(entered)
			<-release
			released.Store(true)
			return nil
		})
	}()
	select {
	case <-entered:
	case err := <-first:
		t.Fatalf("the first change did not start: %v", err)
	}
	refused := db.WithSubscriptionOwner(ctx, "sub-a", false, idle)
	other := db.WithSubscriptionOwner(ctx, "sub-b", false, idle)
	go func() {
		waiting <- db.WithSubscriptionOwner(ctx, "sub-a", true, func() error {
			if !released.Load() {
				return errors.New("two changes for one owner overlapped")
			}
			return nil
		})
	}()
	close(release)
	must(t, <-first)
	must(t, <-waiting)
	if !errors.Is(refused, ErrSubscriptionBusy) || other != nil {
		t.Errorf("a second change for the owner = %v, another owner = %v", refused, other)
	}
	boom := errors.New("provider refused")
	if err := db.WithSubscriptionOwner(ctx, "sub-a", false, func() error { return boom }); !errors.Is(err, boom) {
		t.Errorf("a failed change = %v", err)
	}
	must(t, db.WithSubscriptionOwner(ctx, "sub-a", false, idle))
}

func testBatchSnapshots(t *testing.T, db *Store) {
	ctx := t.Context()
	uids := []string{"batch-a", "batch-b", "batch-none"}
	for _, uid := range uids {
		seedUser(t, db, uid)
	}
	for _, uid := range uids[:2] {
		must(t, db.Secrets.Put(ctx, uid, UserSecret{SecretID: DefaultAgentMattermostSecretID, PersonalToken: "coach " + uid}))
		must(t, db.Secrets.Put(ctx, uid, UserSecret{Kind: "project-agent-mattermost", SecretID: ProjectAgentSecretPrefix + "app", PersonalToken: "agent " + uid}))
		must(t, db.Secrets.Put(ctx, uid, UserSecret{Kind: "connector", SecretID: "google"}))
		must(t, db.Secrets.PutModelCredential(ctx, ModelCredentialRecord{UID: uid, Active: true, Provider: "openai", Mode: "api_key", Status: "active", ReasonCode: "ok", SecretName: "key-" + uid, AddedAt: 1}))
		must(t, db.Users.PinSubscriptionModel(ctx, uid, []string{"coach"}, "model-"+uid, false, 1))
		must(t, db.Workspaces.Put(ctx, map[string]any{"slug": uid, "id": "ws-" + uid, "ownerUid": uid}))
		must(t, db.Workspaces.PutChannel(ctx, WorkspaceChannelScope{WorkspaceSlug: uid}, map[string]any{"channelId": "general", "kind": "general", "mattermostChannelId": "chat-" + uid}))
	}
	coaches, agents, err := db.Secrets.ListSnapshotSecretsMany(ctx, uids)
	must(t, err)
	credentials, err := db.Secrets.GetManyModelCredentials(ctx, uids)
	must(t, err)
	models, err := db.Users.SnapshotAgentModelsMany(ctx, uids)
	must(t, err)
	channels, err := db.Workspaces.SnapshotChannelsMany(ctx, uids)
	must(t, err)
	if len(coaches) != 2 || len(agents) != 2 || len(credentials) != 2 || len(models) != 2 || len(channels) != 2 {
		t.Fatalf("snapshots of %d coaches, %d agent lists, %d credentials, %d models, %d channel lists", len(coaches), len(agents), len(credentials), len(models), len(channels))
	}
	for _, uid := range uids[:2] {
		if coaches[uid].PersonalToken != "coach "+uid || len(agents[uid]) != 1 || agents[uid][0].PersonalToken != "agent "+uid {
			t.Errorf("%s got secrets %+v, %+v", uid, coaches[uid], agents[uid])
		}
		one, err := db.Secrets.GetModelCredential(ctx, uid)
		must(t, err)
		if !reflect.DeepEqual(credentials[uid], one) || one.SecretName != "key-"+uid {
			t.Errorf("%s got credential %+v, alone %+v", uid, credentials[uid], one)
		}
		if want := (map[string]any{"coach": map[string]any{"primary": "model-" + uid, "fallbacks": []any{}}}); !reflect.DeepEqual(models[uid], want) {
			t.Errorf("%s got models %+v", uid, models[uid])
		}
		if len(channels[uid]) != 1 || *channels[uid][0].MattermostChannelID != "chat-"+uid {
			t.Errorf("%s got channels %+v", uid, channels[uid])
		}
	}
}

func testTransactionOutcomes(t *testing.T, db *Store) {
	ctx := t.Context()
	for _, uid := range []string{"tx-a", "tx-b"} {
		seedUser(t, db, uid)
	}
	t.Run("a refused fence keeps nothing and is not retried", func(t *testing.T) {
		attempts := 0
		err := db.Transaction(ctx, TransactionOptions{Label: "refused"}, func(tx *Store) error {
			attempts++
			if err := tx.Users.Patch(ctx, "tx-a", map[string]any{"displayName": "partial"}, nil); err != nil {
				return err
			}
			return tx.Users.Patch(ctx, "tx-b", map[string]any{"displayName": "partial"}, &UserFence{Revision: "1"})
		})
		wantFence(t, err, "revision")
		if user := readUser(t, db, "tx-a"); attempts != 1 || user.DisplayName != nil {
			t.Errorf("%d attempts left %+v", attempts, user)
		}
	})
	t.Run("a read-only transaction refuses writes", func(t *testing.T) {
		err := db.Transaction(ctx, TransactionOptions{Label: "read", ReadOnly: true}, func(tx *Store) error {
			if _, err := tx.Users.Get(ctx, "tx-a"); err != nil {
				return err
			}
			return tx.Users.Patch(ctx, "tx-a", map[string]any{"displayName": "written"}, nil)
		})
		var unsupported *UnsupportedOperationError
		if !errors.As(err, &unsupported) {
			t.Errorf("got %v", err)
		}
	})
	skew := func(attempts int) []error {
		var ready sync.WaitGroup
		ready.Add(2)
		results := make([]error, 2)
		var wg sync.WaitGroup
		for i, pair := range [][2]string{{"tx-a", "tx-b"}, {"tx-b", "tx-a"}} {
			wg.Go(func() {
				first := true
				results[i] = db.Transaction(ctx, TransactionOptions{Label: "skew", MaxAttempts: attempts}, func(tx *Store) error {
					other, err := tx.Users.Get(ctx, pair[1])
					if first {
						first = false
						ready.Done()
						ready.Wait()
					}
					if err != nil || other.Role != nil {
						return err
					}
					return tx.Users.Patch(ctx, pair[0], map[string]any{"role": "admin"}, nil)
				})
			})
		}
		wg.Wait()
		return results
	}
	admins := func() (n int) {
		for _, uid := range []string{"tx-a", "tx-b"} {
			if readUser(t, db, uid).Role != nil {
				n++
				must(t, db.Users.Patch(ctx, uid, map[string]any{"role": Clear}, nil))
			}
		}
		return n
	}
	t.Run("write skew converges on one winner", func(t *testing.T) {
		if err := errors.Join(skew(0)...); err != nil || admins() != 1 {
			t.Errorf("both transactions decided on the same state: %v", err)
		}
	})
	t.Run("contention that outlasts the attempts is reported as busy", func(t *testing.T) {
		err := errors.Join(skew(1)...)
		var exhausted *ContentionExhaustedError
		if !errors.As(err, &exhausted) || exhausted.Attempts != 1 || !IsBusy(err) || admins() != 1 {
			t.Errorf("got %v", err)
		}
	})
	t.Run("a connection lost at commit is not run again", func(t *testing.T) {
		for _, statement := range []string{
			`CREATE FUNCTION $schema.lose_commit() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'connection lost' USING ERRCODE = '08007'; END $$`,
			`CREATE CONSTRAINT TRIGGER lose_commit AFTER UPDATE ON $schema.users DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION $schema.lose_commit()`,
		} {
			_, err := db.pool.Exec(ctx, Qualify(statement, db.schema))
			must(t, err)
		}
		defer func() {
			_, err := db.pool.Exec(ctx, Qualify("DROP FUNCTION $schema.lose_commit() CASCADE", db.schema))
			must(t, err)
		}()
		attempts := 0
		err := db.Transaction(ctx, TransactionOptions{Label: "lost commit"}, func(tx *Store) error {
			attempts++
			return tx.Users.Patch(ctx, "tx-a", map[string]any{"displayName": "unknown"}, nil)
		})
		if attempts != 1 || SQLState(err) != "08007" || !IsConnectionLoss(err) {
			t.Errorf("%d attempts ended with %v", attempts, err)
		}
	})
}

func TestPostgresWatchResynchronizes(t *testing.T) {
	db, cleanup := openTestPool(t, "go_watch_resync")
	defer cleanup()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	seedGateway(t, db, "watched", nil)
	seedGateway(t, db, "ignored", nil)
	watch := func(resume string) *WatchSubscription {
		t.Helper()
		sub, err := db.Watch(ctx, WatchRequest{Aggregate: "gateways", Filter: map[string]any{"gatewayId": "watched"}, ResumeFrom: resume}, WatchOptions{PollInterval: 50 * time.Millisecond, InitialRetry: 20 * time.Millisecond})
		must(t, err)
		return sub
	}
	next := func(sub *WatchSubscription, want string) WatchEvent {
		t.Helper()
		select {
		case event := <-sub.Events:
			got := string(event.Kind)
			if event.Reason != "" {
				got += " " + event.Reason
			}
			for _, change := range event.Changes {
				got += fmt.Sprintf(" %s %s", change.Type, change.Key)
			}
			if got != want {
				t.Fatalf("got %q, want %q", got, want)
			}
			return event
		case <-ctx.Done():
			t.Fatalf("no event while waiting for %q", want)
			return WatchEvent{}
		}
	}
	touch := func(id string) {
		t.Helper()
		must(t, db.Gateways.PatchRoot(ctx, id, map[string]any{"updatedBy": MintOperationID()}, nil))
	}
	sql := func(statement string, args ...any) {
		t.Helper()
		_, err := db.pool.Exec(ctx, Qualify(statement, db.schema), args...)
		must(t, err)
	}

	live := watch("")
	defer live.Close()
	first := next(live, "snapshot")
	if len(first.Records) != 1 {
		t.Fatalf("snapshot holds %d gateways", len(first.Records))
	}
	touch("ignored")
	touch("watched")
	next(live, "changes modified watched")

	resumed := watch(first.Cursor)
	next(resumed, "snapshot")
	resumed.Close()
	for resume, reason := range map[string]string{"not-a-cursor": "cursor-expired", "9999999999999999999": "backend-restart"} {
		sub := watch(resume)
		next(sub, "resync "+reason)
		next(sub, "snapshot")
		sub.Close()
	}

	sql("ALTER TABLE $schema.gateways RENAME TO gateways_away")
	sql("INSERT INTO $schema.change_log (aggregate, record_key, filter_keys, txid, committed_at) SELECT 'gateways', 'watched', '{}', pg_current_xact_id(), 1")
	select {
	case err := <-live.Errors:
		var failure *BackendFailureError
		if !errors.As(err, &failure) {
			t.Fatalf("got %v", err)
		}
	case <-ctx.Done():
		t.Fatal("no failure reported")
	}
	sql("ALTER TABLE $schema.gateways_away RENAME TO gateways")
	next(live, "resync backend-restart")
	cursor := next(live, "snapshot").Cursor

	sql(`INSERT INTO $schema.change_log_retention (id, purged_through) VALUES (true, pg_current_xact_id())
		ON CONFLICT (id) DO UPDATE SET purged_through = EXCLUDED.purged_through`)
	next(live, "resync cursor-expired")
	next(live, "snapshot")
	expired := watch(cursor)
	defer expired.Close()
	next(expired, "resync cursor-expired")
	next(expired, "snapshot")
}

func TestPostgresExpirySweep(t *testing.T) {
	db, cleanup := openTestPool(t, "go_expiry_sweep")
	defer cleanup()
	ctx := t.Context()
	seedUser(t, db, "sweep")
	exec := func(statement string, args ...any) {
		t.Helper()
		_, err := db.pool.Exec(ctx, Qualify(statement, db.schema), args...)
		must(t, err)
	}
	const now = 2 * ChangeLogRetentionMs
	for i, expiry := range []int64{now - 3, now - 2, now - 1, now} {
		for _, insert := range []string{
			"INSERT INTO $schema.gateway_tickets (ticket_id, uid, gateway_id, expires_at, access_grant) VALUES ($1, 'sweep', 'g', $2, '{}')",
			"INSERT INTO $schema.control_sessions (session_hash, gateway_id, uid, expires_at, access_grant) VALUES ($1, 'g', 'sweep', $2, '{}')",
			"INSERT INTO $schema.connect_flows (flow_id, uid, connector_id, kind, requested_scopes, created_at, expire_at) VALUES ($1, 'sweep', 'google', 'device', '[]', 1, $2)",
			"INSERT INTO $schema.subscription_flows (flow_id, uid, gateway_id, agent_id, provider, created_at, expire_at) VALUES ($1, 'sweep', 'g', 'coach', 'openai', 1, $2)",
			"INSERT INTO $schema.model_broker_usage_events (event_id, owner_key, created_at, expires_at, event) VALUES ($1, 'sweep', 1, $2, '{}')",
		} {
			exec(insert, fmt.Sprintf("row-%d", i), expiry)
		}
	}
	left := func(statement string) []string {
		t.Helper()
		rows, err := db.pool.Query(ctx, Qualify(statement, db.schema))
		must(t, err)
		out, err := pgx.CollectRows(rows, pgx.RowTo[string])
		must(t, err)
		return out
	}
	sweep := func(limit int, want ExpirySweepResult) {
		t.Helper()
		got, err := db.SweepExpired(ctx, now, limit)
		must(t, err)
		if got != want {
			t.Fatalf("swept %+v, want %+v", got, want)
		}
	}

	// Other packages use the same database. Their transactions can hold back
	// the snapshot horizon even though they never touch this schema.
	waitForHorizon := func() {
		t.Helper()
		wait, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		query := Qualify("SELECT max(txid) < pg_snapshot_xmin(pg_current_snapshot()) FROM $schema.change_log", db.schema)
		for {
			var ready bool
			must(t, db.pool.QueryRow(wait, query).Scan(&ready))
			if ready {
				return
			}
			select {
			case <-wait.Done():
				t.Fatal("PostgreSQL snapshot horizon did not advance past the change log entries")
			case <-time.After(10 * time.Millisecond):
			}
		}
	}

	exec("DELETE FROM $schema.change_log")
	entry := "INSERT INTO $schema.change_log (aggregate, record_key, filter_keys, committed_at) VALUES ('users', $1, '{}', $2)"
	exec(entry, "old", int64(1))
	exec(entry, "recent", now-ChangeLogRetentionMs)
	waitForHorizon()
	open, err := db.pool.Begin(ctx)
	must(t, err)
	defer func() { _ = open.Rollback(context.Background()) }()
	_, err = open.Exec(ctx, "SELECT pg_current_xact_id()")
	must(t, err)
	exec(entry, "after an open transaction", int64(1))

	sweep(2, ExpirySweepResult{AccessGrants: 2, ModelBrokerUsageEvents: 2, SubscriptionFlows: 2, ConnectFlows: 2})
	if rows := left("SELECT ticket_id FROM $schema.gateway_tickets ORDER BY 1"); !slices.Equal(rows, []string{"row-2", "row-3"}) {
		t.Errorf("the earliest tickets did not go first: %v", rows)
	}
	if rows := left("SELECT record_key FROM $schema.change_log ORDER BY seq"); !slices.Equal(rows, []string{"recent", "after an open transaction"}) {
		t.Errorf("change log keeps %v", rows)
	}
	watermark := left("SELECT purged_through::text FROM $schema.change_log_retention")
	must(t, open.Rollback(ctx))
	waitForHorizon()

	sweep(10, ExpirySweepResult{AccessGrants: 4, ModelBrokerUsageEvents: 1, SubscriptionFlows: 1, ConnectFlows: 1})
	sweep(10, ExpirySweepResult{})
	for _, table := range []string{"gateway_tickets", "control_sessions", "connect_flows", "subscription_flows", "model_broker_usage_events"} {
		if n := left("SELECT count(*)::text FROM $schema." + table); n[0] != "1" {
			t.Errorf("%s keeps %s live rows, want 1", table, n[0])
		}
	}
	if rows := left("SELECT record_key FROM $schema.change_log ORDER BY seq"); !slices.Equal(rows, []string{"recent"}) {
		t.Errorf("change log keeps %v once the transaction ended", rows)
	}
	if moved := left("SELECT purged_through::text FROM $schema.change_log_retention"); len(watermark) != 1 || len(moved) != 1 || moved[0] == watermark[0] {
		t.Errorf("purge watermark went from %v to %v", watermark, moved)
	}
}
