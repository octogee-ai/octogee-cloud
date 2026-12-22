package platformstate

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestPlatformErasureScope(t *testing.T) {
	uid, slug, erase := "u1", "alice", "erase"
	valid := UserDeletionJob{
		UID: &uid, Slug: &slug, Status: "hibernating", DeletionID: "d1", Revision: "1",
		ErasureOperationID: &erase, CleanupContext: map[string]any{"uid": uid, "slug": slug},
	}
	if _, err := platformErasureArgs(valid); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*UserDeletionJob){
		"missing job":          func(j *UserDeletionJob) { j.DeletionID = "" },
		"missing user":         func(j *UserDeletionJob) { j.UID = nil },
		"missing revision":     func(j *UserDeletionJob) { j.Revision = "" },
		"not suspended":        func(j *UserDeletionJob) { j.Status = "suspending" },
		"missing operation":    func(j *UserDeletionJob) { j.ErasureOperationID = nil },
		"duplicate operations": func(j *UserDeletionJob) { j.SuspensionOperationID = &erase },
		"wrong uid":            func(j *UserDeletionJob) { j.CleanupContext = map[string]any{"uid": "u2", "slug": slug} },
		"wrong slug":           func(j *UserDeletionJob) { j.Slug = nil },
		"missing context":      func(j *UserDeletionJob) { j.CleanupContext = nil },
	} {
		t.Run(name, func(t *testing.T) {
			j := valid
			change(&j)
			if _, err := platformErasureArgs(j); err == nil {
				t.Fatal("accepted unsafe erasure scope")
			}
		})
	}
	valid.Slug = nil
	valid.CleanupContext["slug"] = ""
	if _, err := platformErasureArgs(valid); err != nil {
		t.Fatal(err)
	}
}

func TestPostgresEraseUserPlatformData(t *testing.T) {
	ctx := t.Context()
	db, cleanup := openTestPool(t, fmt.Sprintf("platform_erase_%d", time.Now().UnixNano()))
	defer cleanup()
	exec := func(sql string) {
		t.Helper()
		if _, err := db.Pool().Exec(ctx, Qualify(sql, db.schemaIdent)); err != nil {
			t.Fatal(err)
		}
	}
	count := func(table, where string, want int) {
		t.Helper()
		var n int
		if err := db.Pool().QueryRow(ctx, Qualify("SELECT count(*) FROM $schema."+table+" WHERE "+where, db.schemaIdent)).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != want {
			t.Errorf("%s where %s: got %d, want %d", table, where, n, want)
		}
	}
	// u10 is intentionally a prefix collision. Both users share a gateway,
	// a workspace and a project. Only u1's personal workspace is removed.
	exec(`
		INSERT INTO $schema.users(uid,slug,lifecycle_status,lifecycle_deletion_id)
		VALUES ('u1','alice','deletion_scheduled','d1'),('u10','bob','active',null);
		INSERT INTO $schema.user_deletion_jobs(deletion_id,version,uid,slug,status,requested_by,requested_at,erase_after,erasure_operation_id,suspension_operation_id,cleanup_context)
		VALUES ('d1',1,'u1','alice','hibernating','operator',1,2,'erase','suspend','{"uid":"u1","slug":"alice"}');
		INSERT INTO $schema.operations(id,kind,created_at,status,input,created_by,input_uid) VALUES
 ('erase','erase-user',1,'running','{"uid":"u1"}','operator','u1'),
 ('suspend','suspend-user',1,'succeeded','{"uid":"u1"}','operator','u1'),
 ('by-field','migrate-user',1,'succeeded','{}','operator','u1'),
 ('by-input','migrate-user',1,'succeeded','{"uid":"u1"}','operator',null),
 ('by-creator','migrate-user',1,'succeeded','{}','u1',null),
 ('other','migrate-user',1,'succeeded','{"uid":"u10"}','u10','u10');
		INSERT INTO $schema.gateway_recovery_receipts(id,kind,status,created_by,created_at,input,gateway_id,input_uid)
		SELECT 'builder-recover-'||id,'recover-unreachable-disposable','succeeded','operator',1,input,'shared-test',coalesce(input_uid,'u10')
		FROM $schema.operations WHERE id IN ('by-field','by-input','other');
		INSERT INTO $schema.gateways(gateway_id,created_at,created_by,updated_at,updated_by,latest_release,desired_release,desired_status,config_schema_version,gateway_class,image_profile,owner_uid)
		VALUES ('shared-test',1,'operator',1,'operator',0,0,'running',1,'shared','standard',null),
 ('isolated-test',1,'operator',1,'operator',0,0,'running',1,'isolated','isolated','u1');
		INSERT INTO $schema.gateway_assignments(gateway_id,uid,slug,source,state,epoch,created_at,updated_at)
		SELECT 'shared-test',uid,slug,'repair','serving',1,1,1 FROM $schema.users;
		INSERT INTO $schema.workspaces(slug,id,owner_uid) SELECT slug,slug,uid FROM $schema.users;
		INSERT INTO $schema.workspace_projects(workspace_slug,project_slug,owner_uid) VALUES ('bob','sample','u10');
		INSERT INTO $schema.workspace_members(workspace_slug,uid,role) SELECT 'bob',uid,'member' FROM $schema.users;
		INSERT INTO $schema.workspace_project_members(workspace_slug,project_slug,uid,role) SELECT 'bob','sample',uid,'member' FROM $schema.users;
		INSERT INTO $schema.user_agent_identities(uid) SELECT uid FROM $schema.users;
		INSERT INTO $schema.retired_project_stores(uid,store_id) SELECT uid,'11111111-aaaa-bbbb-cccc-dddddddddddd' FROM $schema.users;
		INSERT INTO $schema.project_store_births(uid,agent_id) SELECT uid,'octogee-'||slug||'-proj-app-coach' FROM $schema.users;
		INSERT INTO $schema.user_secrets(uid,secret_id,detail) SELECT uid,'connector','{}' FROM $schema.users;
		INSERT INTO $schema.chat_artifact_jobs(artifact_id,owner_uid,workspace_slug,workspace_owner_uid,status,attempt,job,created_at,updated_at)
		SELECT uid,uid,'bob','u10','queued',0,'{}','1','1' FROM $schema.users;
		INSERT INTO $schema.model_broker_tokens(token_hash,gateway_id,owner_uid,provider,purpose,secret_name,created_at,rail_policy,revoked,revoked_at)
		SELECT repeat(md5(uid),2),'shared-test',uid,'openai','model','example',1,'{}',true,2 FROM $schema.users;
		INSERT INTO $schema.model_broker_gateway_tokens(pointer_key,gateway_id,owner_uid,provider,secret_name,token_hash,updated_at)
		SELECT uid,'shared-test',uid,'openai','example',repeat(md5(uid),2),1 FROM $schema.users;
		INSERT INTO $schema.gateway_tickets(ticket_id,uid,gateway_id,expires_at,access_grant) SELECT uid,uid,'shared-test',2,'{}' FROM $schema.users;
		INSERT INTO $schema.gateway_ticket_mint_log SELECT uid,uid,'model',1,2 FROM $schema.users;
		INSERT INTO $schema.control_tickets(ticket_hash,gateway_id,uid,created_at,expires_at,access_grant) SELECT uid,'shared-test',uid,1,2,'{}' FROM $schema.users;
		INSERT INTO $schema.control_sessions(session_hash,gateway_id,uid,expires_at,access_grant) SELECT uid,'shared-test',uid,2,'{}' FROM $schema.users;
		INSERT INTO $schema.gateway_access_audit VALUES ('a',1,'shared-test','u1','test','{}'),('b',1,'shared-test',null,'test','{"actorUid":"u1"}'),('c',1,'shared-test',null,'test','{"ownerUid":"u1"}'),('d',1,'shared-test','u10','test','{}');
		INSERT INTO $schema.model_broker_usage_events VALUES ('a','u1',1,2,'{}'),('b','shared',1,2,'{"ownerUid":"u1"}'),('c','u10',1,2,'{}');
		INSERT INTO $schema.model_broker_spend_periods SELECT uid,'window',1,1,0,0,0 FROM $schema.users;
		INSERT INTO $schema.model_broker_rate_windows SELECT uid,1,1 FROM $schema.users;
		INSERT INTO $schema.model_broker_rate_windows SELECT uid||':model',1,1 FROM $schema.users;
		INSERT INTO $schema.schedule_transfers(uid,migration_id,slug,source_gateway_id,target_gateway_id,records,skipped,snapshot_at)
		SELECT uid,'mig-'||CASE WHEN uid='u1' THEN 'by-field' ELSE 'other' END,slug,'shared-test','isolated-test','[]','[]',10 FROM $schema.users;
		INSERT INTO $schema.migration_transfer_tasks(id,kind,migration_id,slug,mode,source_gateway_id,target_gateway_id,status,attempt,attempt_id,created_at,updated_at,started_at)
		VALUES
 ('mig-by-field__keys','transfer','mig-by-field','alice','keys','shared-test','isolated-test','succeeded',1,'a1',10,11,10),
 ('mig-by-input__pre','transfer','mig-by-input','old-alice','pre','shared-test','isolated-test','failed',1,'a2',10,11,10),
 ('mig-already-gone__final','transfer','mig-already-gone','alice','final','shared-test','isolated-test','succeeded',1,'a3',10,11,10),
 ('mig-by-creator__pre','transfer','mig-by-creator','alice','pre','shared-test','isolated-test','running',1,'a4',10,11,10),
 ('mig-other__keys','transfer','mig-other','bob','keys','shared-test','isolated-test','succeeded',1,'a5',10,11,10);
 `)
	load := func() UserDeletionJob {
		t.Helper()
		job, err := db.Jobs.GetDeletion(ctx, "d1")
		if err != nil || job == nil {
			t.Fatalf("load: %v", err)
		}
		return *job
	}
	job := load()
	if err := db.EraseUserPlatformData(ctx, job); err == nil || !strings.Contains(err.Error(), "gateways") {
		t.Fatalf("expected gateway refusal, got %v", err)
	}
	count("users", "true", 2)
	count("operations", "true", 6)
	count("model_broker_tokens", "true", 2)
	exec(`DELETE FROM $schema.gateways WHERE gateway_id='isolated-test';
		UPDATE $schema.user_deletion_jobs SET erase_after=9223372036854775807;`)
	if err := db.EraseUserPlatformData(ctx, load()); err == nil {
		t.Fatal("ignored retention deadline")
	}
	exec(`UPDATE $schema.user_deletion_jobs SET erase_after=2;`)
	if err := db.EraseUserPlatformData(ctx, job); err == nil {
		t.Fatal("accepted stale revision")
	}
	count("users", "true", 2)
	job = load()
	exec(`UPDATE $schema.users SET lifecycle_deletion_id='other' WHERE uid='u1';`)
	if err := db.EraseUserPlatformData(ctx, job); err == nil {
		t.Fatal("ignored changed user lifecycle")
	}
	exec(`UPDATE $schema.users SET lifecycle_deletion_id='d1' WHERE uid='u1';`)
	for range 2 {
		if err := db.EraseUserPlatformData(ctx, job); err != nil {
			t.Fatal(err)
		}
	}
	count("operations", "id IN ('erase','suspend','other')", 3)
	count("operations", "true", 3)
	count("gateway_recovery_receipts", "id='builder-recover-other'", 1)
	count("schedule_transfers", "uid='u10'", 1)
	count("schedule_transfers", "true", 1)
	count("migration_transfer_tasks", "id IN ('mig-by-creator__pre','mig-other__keys')", 2)
	count("migration_transfer_tasks", "true", 2)
	count("model_broker_rate_windows", "owner_key IN ('u10','u10:model')", 2)
	count("model_broker_rate_windows", "true", 2)
	for _, table := range []string{
		"users", "user_secrets", "user_agent_identities", "gateway_assignments", "retired_project_stores", "project_store_births",
		"workspace_members", "workspace_project_members", "gateway_tickets",
		"gateway_ticket_mint_log", "control_tickets", "control_sessions", "gateway_access_audit",
	} {
		count(table, "uid='u10'", 1)
		count(table, "true", 1)
	}
	for _, table := range []string{"workspaces", "model_broker_tokens", "model_broker_gateway_tokens", "chat_artifact_jobs"} {
		count(table, "owner_uid='u10'", 1)
		count(table, "true", 1)
	}
	for _, table := range []string{"model_broker_usage_events", "model_broker_spend_periods"} {
		count(table, "owner_key='u10'", 1)
		count(table, "true", 1)
	}
	count("gateway_recovery_receipts", "true", 1)
	count("user_deletion_jobs", "status='hibernating'", 1)

	t.Run("unclaimed signup", func(t *testing.T) {
		exec(`
		INSERT INTO $schema.users(uid,lifecycle_status,lifecycle_deletion_id)
		VALUES ('no-slug','deletion_scheduled','d2');
		INSERT INTO $schema.user_deletion_jobs(deletion_id,version,uid,status,requested_by,requested_at,erase_after,erasure_operation_id,suspension_operation_id,cleanup_context)
		VALUES ('d2',1,'no-slug','hibernating','operator',1,2,'erase2','suspend2','{"uid":"no-slug","slug":""}');`)
		signup, err := db.Jobs.GetDeletion(ctx, "d2")
		if err != nil || signup == nil || signup.Slug != nil {
			t.Fatalf("expected signup without slug: %v", err)
		}
		if err := db.EraseUserPlatformData(ctx, *signup); err != nil {
			t.Fatal(err)
		}
		count("users", "uid='no-slug'", 0)
		count("workspaces", "slug='bob'", 1)
	})

	t.Run("refuses when another user owns slug", func(t *testing.T) {
		exec(`
		INSERT INTO $schema.users(uid,slug,lifecycle_status) VALUES ('u-new','reused','active');
		INSERT INTO $schema.user_deletion_jobs(deletion_id,version,uid,slug,status,requested_by,requested_at,erase_after,erasure_operation_id,suspension_operation_id,cleanup_context)
		VALUES ('d-reused',1,'u-old','reused','hibernating','operator',1,2,'erase-reused','suspend-reused','{"uid":"u-old","slug":"reused"}');
		INSERT INTO $schema.migration_transfer_tasks(id,kind,migration_id,slug,mode,source_gateway_id,target_gateway_id,status,attempt,attempt_id,created_at,updated_at,started_at)
		VALUES ('mig-new-owner__keys','transfer','mig-new-owner','reused','keys','shared-test','isolated-new','succeeded',1,'a-new',20,21,20);`)
		reusedJob, err := db.Jobs.GetDeletion(ctx, "d-reused")
		if err != nil || reusedJob == nil {
			t.Fatalf("load reused job: %v", err)
		}
		if err := db.EraseUserPlatformData(ctx, *reusedJob); err == nil {
			t.Fatal("erased data while another user owns the slug")
		}
		count("users", "uid='u-new' AND slug='reused'", 1)
		count("migration_transfer_tasks", "id='mig-new-owner__keys'", 1)
	})
}
