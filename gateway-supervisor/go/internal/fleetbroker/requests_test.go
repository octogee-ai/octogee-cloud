package fleetbroker

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Every call names its route, sends exactly these fields and turns the reply
// into exactly this result.
func TestClientRequestsAndReplies(t *testing.T) {
	epoch := int64(3)
	anchor := AgentAnchor{AgentID: "coach", StoreID: "s1", Schema: "sch1"}
	signed := BlobSignedURL{URL: "https://signed.test/x", Method: "GET", GCSPath: "a/b", ExpiresAt: "later"}
	const signedJSON = `{"url":"https://signed.test/x","method":"GET","gcsPath":"a/b","expiresAt":"later"}`
	const identityJSON = `"gatewayId":"gw-alice","state":"claimed","ownerUid":"uid-alice","builderSlug":"alice","leaseId":"l1","generation":2,"bootMode":"prelaunch"`
	const usersRow = `"uid":"u1","slug":"alice","contextTemplateKey":"default","planInputs":{"a":1}`
	user := AssignedUserSnapshot{UID: "u1", Slug: "alice", ContextTemplateKey: "default", PlanInputs: map[string]any{"a": 1.0}}
	named := user
	named.Persona = map[string]any{"tone": "warm"}
	ok := func(err error) (any, error) { return nil, err }

	type call func(*Client) (any, error)
	for _, tc := range []struct {
		name       string
		call       call
		path       string
		body       string
		credential bool
		status     int
		reply      string
		want       any
		wantErr    string
	}{
		{name: "identity", path: "/internal/fleet/builder-identity", credential: true,
			call: func(c *Client) (any, error) {
				id, err := c.BuilderIdentity(t.Context(), BuilderIdentityOptions{})
				return identityResult(id), err
			},
			body: `{"gatewayId":"gw-alice"}`, reply: `{"identity":{` + identityJSON + `}}`, want: "uid-alice alice prelaunch "},
		{name: "identity after a move", path: "/internal/fleet/builder-identity", credential: true,
			call: func(c *Client) (any, error) {
				id, err := c.BuilderIdentity(t.Context(), BuilderIdentityOptions{NativeBoot: true, DurableRebuildHeld: true, CompletedTargetMigrationID: "mig-builder-activate-gw-alice-g1", RolledBackTargetMigrationID: "mig-2"})
				return identityResult(id), err
			},
			body:  `{"gatewayId":"gw-alice","nativeBoot":true,"durableRebuildHeld":true,"completedTargetMigrationId":"mig-builder-activate-gw-alice-g1","rolledBackTargetMigrationId":"mig-2"}`,
			reply: `{"identity":{` + identityJSON + `,"retiredTargetMigrationId":"mig-builder-activate-gw-alice-g1"}}`,
			want:  "uid-alice alice prelaunch mig-builder-activate-gw-alice-g1"},
		{name: "identity at a native boot", path: "/internal/fleet/builder-identity", credential: true,
			call: func(c *Client) (any, error) {
				id, err := c.BuilderIdentity(t.Context(), BuilderIdentityOptions{NativeBoot: true})
				return identityResult(id), err
			},
			body: `{"gatewayId":"gw-alice","nativeBoot":true}`, reply: `{"identity":{` + identityJSON + `}}`, want: "uid-alice alice prelaunch "},
		{name: "identity after a move that was not rolled back", path: "/internal/fleet/builder-identity", credential: true,
			call: func(c *Client) (any, error) {
				id, err := c.BuilderIdentity(t.Context(), BuilderIdentityOptions{NativeBoot: true, DurableRebuildHeld: true, CompletedTargetMigrationID: "mig-builder-activate-gw-alice-g1"})
				return identityResult(id), err
			},
			body:  `{"gatewayId":"gw-alice","nativeBoot":true,"durableRebuildHeld":true,"completedTargetMigrationId":"mig-builder-activate-gw-alice-g1"}`,
			reply: `{"identity":{` + identityJSON + `}}`, want: "uid-alice alice prelaunch "},
		{name: "identity of another gateway", path: "/internal/fleet/builder-identity", credential: true,
			call: func(c *Client) (any, error) {
				id, err := c.BuilderIdentity(t.Context(), BuilderIdentityOptions{})
				return identityResult(id), err
			},
			body: `{"gatewayId":"gw-alice"}`, reply: `{"identity":{` + strings.Replace(identityJSON, "gw-alice", "gw-bob", 1) + `}}`,
			wantErr: "malformed user identity for gw-alice"},
		{name: "assignment roster", path: "/internal/fleet/assignment-roster", credential: true,
			call: func(c *Client) (any, error) { return c.AssignmentRoster(t.Context()) },
			body: `{"gatewayId":"gw-alice","revisionId":"rev-1"}`, reply: `{"assignments":[{"uid":"u1","state":"serving","epoch":0},{"uid":"u2","state":"migrating","epoch":7,"restorePending":true}]}`,
			want: []AssignmentRosterEntry{{UID: "u1", State: "serving"}, {UID: "u2", State: "migrating", Epoch: 7, RestorePending: true}}},
		{name: "a gateway without a revision", path: "/internal/fleet/assignment-roster", credential: true,
			call: func(c *Client) (any, error) {
				return NewClient("gw-alice", "", ClientOptions{LookupEnv: c.lookupEnv, HTTPClient: c.httpClient}).AssignmentRoster(t.Context())
			},
			body: `{"gatewayId":"gw-alice","revisionId":"gw-alice"}`, reply: `{"assignments":[]}`, want: []AssignmentRosterEntry{}},
		{name: "package registry sign-in", path: "/internal/fleet/npm-registry-credentials", credential: true,
			call: func(c *Client) (any, error) { return c.NPMRegistryCredentials(t.Context(), "alice") },
			body: `{"gatewayId":"gw-alice","slug":"alice"}`, reply: `{"registryUrl":"https://npm.test","token":"t","expiresAt":"later"}`,
			want: NPMRegistryCredentials{RegistryURL: "https://npm.test", Token: "t", ExpiresAt: "later"}},
		{name: "package registry refusal hides the reply", path: "/internal/fleet/npm-registry-credentials", credential: true,
			call: func(c *Client) (any, error) {
				_, err := c.NPMRegistryCredentials(t.Context(), "alice")
				if err == nil || !strings.HasSuffix(err.Error(), "→ 403") {
					t.Errorf("error = %v, want only the status", err)
				}
				return []bool{IsRetiredVMBindingDenial(err), IsGatewayBindingMismatch(err), IsNotFound(err)}, nil
			},
			body: `{"gatewayId":"gw-alice","slug":"alice"}`, status: 403, reply: `{"error":"forbidden: ` + RetiredVMBindingDenialReason + `"}`,
			want: []bool{true, false, false}},
		{name: "another gateway's binding", path: "/internal/fleet/set-toolchain-status",
			call: func(c *Client) (any, error) {
				err := c.SetToolchainStatus(t.Context(), "u1", "ready")
				return []bool{IsRetiredVMBindingDenial(err), IsGatewayBindingMismatch(err), IsNotFound(err)}, nil
			},
			body: `{"gatewayId":"gw-alice","uid":"u1","status":"ready"}`, status: 403, reply: `{"error":"forbidden: ` + GatewayBindingMismatchReason + `"}`,
			want: []bool{false, true, false}},
		{name: "a refusal reason with another status", path: "/internal/fleet/set-toolchain-status",
			call: func(c *Client) (any, error) {
				err := c.SetToolchainStatus(t.Context(), "u1", "ready")
				return []bool{IsRetiredVMBindingDenial(err), IsGatewayBindingMismatch(err), IsNotFound(err)}, nil
			},
			body: `{"gatewayId":"gw-alice","uid":"u1","status":"ready"}`, status: 404, reply: `{"error":"forbidden: ` + GatewayBindingMismatchReason + `"}`,
			want: []bool{false, false, true}},
		{name: "uid", path: "/internal/fleet/uid-for-slug",
			call: func(c *Client) (any, error) { return c.UIDForSlug(t.Context(), "alice") },
			body: `{"gatewayId":"gw-alice","slug":"alice"}`, reply: `{"uid":"u1"}`, want: "u1"},
		{name: "uid of nobody", path: "/internal/fleet/uid-for-slug",
			call: func(c *Client) (any, error) { return c.UIDForSlug(t.Context(), "nobody") },
			body: `{"gatewayId":"gw-alice","slug":"nobody"}`, status: 404, want: ""},
		{name: "uid missing from the reply", path: "/internal/fleet/uid-for-slug",
			call: func(c *Client) (any, error) { return c.UIDForSlug(t.Context(), "alice") },
			body: `{"gatewayId":"gw-alice","slug":"alice"}`, reply: `{}`, wantErr: "missing slug owner"},
		{name: "toolchain status", path: "/internal/fleet/set-toolchain-status",
			call: func(c *Client) (any, error) { return ok(c.SetToolchainStatus(t.Context(), "u1", "ready")) },
			body: `{"gatewayId":"gw-alice","uid":"u1","status":"ready"}`, status: 204},
		{name: "assigned users", path: "/internal/fleet/assigned-users", credential: true,
			call: func(c *Client) (any, error) { return c.AssignedUsers(t.Context(), false) },
			body: `{"gatewayId":"gw-alice","revisionId":"rev-1","completeOnly":false}`, reply: `{"users":[{` + usersRow + `,"persona":null},{` + usersRow + `,"persona":{"tone":"warm"}}]}`,
			want: []AssignedUserSnapshot{user, named}},
		{name: "complete users only", path: "/internal/fleet/assigned-users", credential: true,
			call: func(c *Client) (any, error) { return c.AssignedUsers(t.Context(), true) },
			body: `{"gatewayId":"gw-alice","revisionId":"rev-1","completeOnly":true}`, reply: `{"users":[]}`, want: []AssignedUserSnapshot{}},
		{name: "user without a persona field", path: "/internal/fleet/assigned-users", credential: true,
			call: func(c *Client) (any, error) { return c.AssignedUsers(t.Context(), true) },
			body: `{"gatewayId":"gw-alice","revisionId":"rev-1","completeOnly":true}`, reply: `{"users":[{` + usersRow + `}]}`, wantErr: "carries no persona"},
		{name: "slugs", path: "/internal/fleet/assigned-users", credential: true,
			call: func(c *Client) (any, error) { return c.ProvisionedUserSlugs(t.Context()) },
			body: `{"gatewayId":"gw-alice","revisionId":"rev-1","completeOnly":true}`, reply: `{"users":[{"slug":"alice"},{"slug":"bob"}]}`, want: []string{"alice", "bob"}},
		{name: "slug missing", path: "/internal/fleet/assigned-users", credential: true,
			call: func(c *Client) (any, error) { return c.ProvisionedUserSlugs(t.Context()) },
			body: `{"gatewayId":"gw-alice","revisionId":"rev-1","completeOnly":true}`, reply: `{"users":[{"slug":"alice"},{}]}`, wantErr: "carries no slug"},
		{name: "boot claim", path: "/internal/fleet/openclaw-boot/claim", credential: true,
			call: func(c *Client) (any, error) {
				return c.ClaimOpenClawBoot(t.Context(), OpenClawBootClaimInput{ReleaseKey: "rel-1", OpenClawBuild: "build-1"})
			},
			body:  `{"gatewayId":"gw-alice","revisionId":"rev-1","releaseKey":"rel-1","openclawBuild":"build-1"}`,
			reply: `{"action":"doctor","sourceDoctor":{"requestId":"req-1","agentIds":["coach"],"postgresAgentStores":[{"agentId":"coach","storeId":"s1","schema":"sch1"}],"schedulerStateRecovery":true}}`,
			want: OpenClawBootClaim{Action: "doctor", SourceDoctor: &SourceDoctorRequest{RequestID: "req-1", AgentIDs: []string{"coach"},
				HasPostgresAgentStores: true, PostgresAgentStores: []PostgresAgentStoreAnchor{{AgentID: "coach", StoreID: "s1", Schema: "sch1"}},
				HasSchedulerRecovery: true, SchedulerStateRecovery: true}}},
		{name: "boot claim with nothing to repair", path: "/internal/fleet/openclaw-boot/claim", credential: true,
			call: func(c *Client) (any, error) {
				return c.ClaimOpenClawBoot(t.Context(), OpenClawBootClaimInput{ReleaseKey: "rel-1"})
			},
			body: `{"gatewayId":"gw-alice","revisionId":"rev-1","releaseKey":"rel-1"}`, reply: `{"action":"start"}`, want: OpenClawBootClaim{Action: "start"}},
		{name: "boot claim with a malformed agent", path: "/internal/fleet/openclaw-boot/claim", credential: true,
			call: func(c *Client) (any, error) {
				return c.ClaimOpenClawBoot(t.Context(), OpenClawBootClaimInput{ReleaseKey: "rel-1"})
			},
			body: `{"gatewayId":"gw-alice","revisionId":"rev-1","releaseKey":"rel-1"}`, reply: `{"action":"doctor","sourceDoctor":{"requestId":"req-1","agentIds":[7]}}`, wantErr: "invalid source Doctor request"},
		{name: "repair still wanted", path: "/internal/fleet/openclaw-boot/doctor-current", credential: true,
			call: func(c *Client) (any, error) {
				return ok(c.AssertOpenClawDoctor(t.Context(), OpenClawDoctorAssertInput{ReleaseKey: "rel-1", RequestID: "req-1"}))
			},
			body: `{"gatewayId":"gw-alice","revisionId":"rev-1","releaseKey":"rel-1","requestId":"req-1"}`, status: 204},
		{name: "repair done", path: "/internal/fleet/openclaw-boot/doctor-complete", credential: true,
			call: func(c *Client) (any, error) {
				return ok(c.CompleteOpenClawDoctor(t.Context(), OpenClawDoctorCompleteInput{ReleaseKey: "rel-1", RequestID: "req-1", VerifiedAgentIDs: []string{"coach"}}))
			},
			body: `{"gatewayId":"gw-alice","revisionId":"rev-1","releaseKey":"rel-1","requestId":"req-1","verifiedAgentIds":["coach"]}`, status: 204},
		{name: "boot healthy", path: "/internal/fleet/openclaw-boot/healthy", credential: true,
			call: func(c *Client) (any, error) {
				return ok(c.CompleteOpenClawBoot(t.Context(), OpenClawBootClaimInput{ReleaseKey: "rel-1", OpenClawBuild: "build-1"}))
			},
			body: `{"gatewayId":"gw-alice","revisionId":"rev-1","releaseKey":"rel-1","openclawBuild":"build-1"}`, status: 204},
		{name: "workspace manifest", path: "/internal/fleet/blob/manifest/read-url",
			call: func(c *Client) (any, error) { return c.WorkspaceManifestReadURL(t.Context(), "alice", "") },
			body: `{"gatewayId":"gw-alice","slug":"alice"}`, reply: signedJSON, want: signed},
		{name: "project manifest", path: "/internal/fleet/blob/materialization/manifest/read-url", credential: true,
			call: func(c *Client) (any, error) { return c.WorkspaceManifestReadURL(t.Context(), "alice", "app") },
			body: `{"gatewayId":"gw-alice","slug":"alice","projectSlug":"app"}`, reply: signedJSON, want: signed},
		{name: "manifest write", path: "/internal/fleet/blob/manifest/write-url",
			call: func(c *Client) (any, error) { return c.WorkspaceManifestWriteURL(t.Context(), "alice", "17", 42) },
			body: `{"gatewayId":"gw-alice","slug":"alice","ifGenerationMatch":"17","size":42}`, reply: signedJSON, want: signed},
		{name: "first manifest write", path: "/internal/fleet/blob/manifest/write-url",
			call: func(c *Client) (any, error) { return c.WorkspaceManifestWriteURL(t.Context(), "alice", "0", 42) },
			body: `{"gatewayId":"gw-alice","slug":"alice","ifGenerationMatch":"0","size":42}`, reply: signedJSON, want: signed},
		{name: "project file", path: "/internal/fleet/blob/materialization/read-url", credential: true,
			call: func(c *Client) (any, error) {
				return c.BlobMaterializationReadURL(t.Context(), BlobMaterializationReadInput{Slug: "alice", Path: "a.png", Size: 3})
			},
			body: `{"gatewayId":"gw-alice","slug":"alice","path":"a.png","size":3}`, reply: `{"download":` + signedJSON + `,"generation":"17","size":3,"md5Hash":"m=="}`,
			want: BlobMaterialization{Download: signed, Generation: "17", Size: 3, MD5Hash: "m=="}},
		{name: "workspace file", path: "/internal/fleet/blob/materialization/read-url", credential: true,
			call: func(c *Client) (any, error) {
				return c.BlobMaterializationReadURL(t.Context(), BlobMaterializationReadInput{Slug: "alice", Path: "a.png", Size: 3, SHA256: "abc", Workspace: true})
			},
			body: `{"gatewayId":"gw-alice","slug":"alice","path":"a.png","size":3,"sha256":"abc","workspace":true}`, reply: `{"generation":"17"}`,
			want: BlobMaterialization{Generation: "17"}},
		{name: "download", path: "/internal/fleet/blob/download-url",
			call: func(c *Client) (any, error) { return c.BlobDownloadURL(t.Context(), "alice", "a.bin") },
			body: `{"gatewayId":"gw-alice","slug":"alice","path":"a.bin"}`, reply: signedJSON, want: signed},
		{name: "upload", path: "/internal/fleet/blob/upload-url",
			call: func(c *Client) (any, error) { return c.BlobUploadURL(t.Context(), "alice", "a.bin", "text/plain", 5) },
			body: `{"gatewayId":"gw-alice","slug":"alice","path":"a.bin","mimeType":"text/plain","size":5}`, reply: signedJSON, want: signed},
		{name: "configured user", path: "/internal/fleet/configured-builder-bootstrap", credential: true,
			call:  func(c *Client) (any, error) { return c.ConfiguredUserBootstrap(t.Context(), "alice") },
			body:  `{"gatewayId":"gw-alice","revisionId":"rev-1","slug":"alice"}`,
			reply: `{"bootstrap":{"uid":"u1","slug":"alice","agentId":"coach","accountId":"acc","coachToken":"mm-1","projectCredentials":[{"projectId":"p1","agentId":"a1","accountId":"acc1","token":"tok1"}],"desk":{"builderName":"Alice"}}}`,
			want: ConfiguredUserBootstrap{UID: "u1", Slug: "alice", AgentID: "coach", AccountID: "acc", CoachToken: "mm-1",
				ProjectCredentials: []ConfiguredUserProjectCredential{{ProjectID: "p1", AgentID: "a1", AccountID: "acc1", Token: "tok1"}}, Desk: map[string]any{"builderName": "Alice"}}},
		{name: "chat account", path: "/internal/fleet/provision-mattermost", credential: true,
			call: func(c *Client) (any, error) { return c.ProvisionMattermost(t.Context(), "u1") },
			body: `{"gatewayId":"gw-alice","uid":"u1"}`, reply: `{"mmUpdate":{"mattermostUserId":"mm1"}}`, want: map[string]any{"mattermostUserId": "mm1"}},
		{name: "chat fields", path: "/internal/fleet/set-mattermost-fields",
			call: func(c *Client) (any, error) {
				return ok(c.SetMattermostFields(t.Context(), "u1", map[string]any{"mattermostUserId": "mm1"}))
			},
			body: `{"gatewayId":"gw-alice","uid":"u1","mmUpdate":{"mattermostUserId":"mm1"}}`, status: 204},
		{name: "agents", path: "/internal/fleet/set-agent-ids",
			call: func(c *Client) (any, error) { return ok(c.EnsureAgentIds(t.Context(), "u1", []string{"coach"})) },
			body: `{"gatewayId":"gw-alice","uid":"u1","agentIds":["coach"]}`, status: 204},
		{name: "store locations", path: "/internal/fleet/agent-anchors/read", credential: true,
			call: func(c *Client) (any, error) {
				return c.ReadAgentAnchors(t.Context(), ReadAgentAnchorsInput{Slug: "alice"})
			},
			body: `{"gatewayId":"gw-alice","revisionId":"rev-1","slug":"alice"}`, reply: `{"anchors":[{"agentId":"coach","storeId":"s1","schema":"sch1"}]}`,
			want: AgentAnchorsResponse{Anchors: []AgentAnchor{anchor}}},
		{name: "store locations during a move", path: "/internal/fleet/agent-anchors/read", credential: true,
			call: func(c *Client) (any, error) {
				return c.ReadAgentAnchors(t.Context(), ReadAgentAnchorsInput{Slug: "alice", UID: "u1", MigrationID: "m1", ConfiguredAgentIDs: []string{"coach"},
					FreshRuntimeStoreRestore: &FreshRuntimeStoreRestore{MigrationID: "m1", AssignmentEpoch: 3, AttemptID: "try-1"}})
			},
			body:  `{"gatewayId":"gw-alice","revisionId":"rev-1","slug":"alice","uid":"u1","migrationId":"m1","configuredAgentIds":["coach"],"freshRuntimeStoreRestore":{"migrationId":"m1","assignmentEpoch":3,"attemptId":"try-1"}}`,
			reply: `{"anchors":[],"migration":{"migrationId":"m1","claimStartedAt":9,"sourceGatewayId":"gw-old","sourceEpoch":2}}`,
			want:  AgentAnchorsResponse{Anchors: []AgentAnchor{}, Migration: &AgentAnchorMigration{MigrationID: "m1", ClaimStartedAt: 9, SourceGatewayID: "gw-old", SourceEpoch: 2}}},
		{name: "report stores", path: "/internal/fleet/agent-anchors/report", credential: true,
			call: func(c *Client) (any, error) {
				return ok(c.ReportAgentAnchors(t.Context(), ReportAgentAnchorsInput{Slug: "alice", Anchors: []AgentAnchor{anchor}, ConfiguredAgentIDs: []string{"coach"}}))
			},
			body: `{"gatewayId":"gw-alice","revisionId":"rev-1","slug":"alice","anchors":[{"agentId":"coach","storeId":"s1","schema":"sch1"}],"configuredAgentIds":["coach"]}`, status: 204},
		{name: "report stores during a move", path: "/internal/fleet/agent-anchors/report", credential: true,
			call: func(c *Client) (any, error) {
				return ok(c.ReportAgentAnchors(t.Context(), ReportAgentAnchorsInput{Slug: "alice", UID: "u1", Anchors: []AgentAnchor{}, ConfiguredAgentIDs: []string{},
					Migration:       &AgentAnchorMigration{MigrationID: "m1", ClaimStartedAt: 9, SourceGatewayID: "gw-old", SourceEpoch: 2},
					AssignmentEpoch: &epoch, AssignmentState: "migrating", SupportsRemovedProjectAgentIDs: true, ProjectStoreBirths: map[string]string{"p1": "b1"},
					FreshRuntimeStoreRestore: &FreshRuntimeStoreRestore{MigrationID: "m1", AssignmentEpoch: 3, AttemptID: "try-1"},
					State:                    &GatewayStateAnchor{StoreID: "s2", Schema: "sch2"}, Auxiliary: []AuxiliaryAnchor{{Family: "memory", StoreID: "s3", Schema: "sch3"}}}))
			},
			body: `{"gatewayId":"gw-alice","revisionId":"rev-1","slug":"alice","uid":"u1","anchors":[],"configuredAgentIds":[],` +
				`"migration":{"migrationId":"m1","claimStartedAt":9,"sourceGatewayId":"gw-old","sourceEpoch":2},"assignmentEpoch":3,"assignmentState":"migrating",` +
				`"supportsRemovedProjectAgentIds":true,"projectStoreBirths":{"p1":"b1"},"freshRuntimeStoreRestore":{"migrationId":"m1","assignmentEpoch":3,"attemptId":"try-1"},` +
				`"state":{"storeId":"s2","schema":"sch2"},"auxiliary":[{"family":"memory","storeId":"s3","schema":"sch3"}]}`, status: 204},
		{name: "flush started", path: "/internal/fleet/prestop-flush",
			call: func(c *Client) (any, error) {
				return ok(c.RecordPreStopFlush(t.Context(), PreStopFlushEvent{GatewayClass: "isolated", Phase: "started", Reason: "prestop"}, 0))
			},
			body: `{"gatewayId":"gw-alice","gatewayClass":"isolated","phase":"started","reason":"prestop"}`, status: 204},
		{name: "flush finished", path: "/internal/fleet/prestop-flush",
			call: func(c *Client) (any, error) {
				return ok(c.RecordPreStopFlush(t.Context(), PreStopFlushEvent{GatewayClass: "isolated", Phase: "completed", Reason: "prestop",
					Result: &PreStopFlushResult{DurationMs: 12, Steps: []PreStopFlushStep{{Name: "git", Status: "failed", Error: "no remote", DurationMs: 5}}}}, 0))
			},
			body: `{"gatewayId":"gw-alice","gatewayClass":"isolated","phase":"completed","reason":"prestop","result":{"ok":false,"durationMs":12,"steps":[{"name":"git","status":"failed","error":"no remote","durationMs":5}]}}`, status: 204},
		{name: "release a key", path: "/internal/fleet/git-key/release",
			call: func(c *Client) (any, error) { return c.ReleaseGitKey(t.Context(), "alice", "ssh-ed25519 AAA") },
			body: `{"slug":"alice","publicKey":"ssh-ed25519 AAA"}`, status: 204, want: "released"},
		{name: "release the key of nobody", path: "/internal/fleet/git-key/release",
			call: func(c *Client) (any, error) { return c.ReleaseGitKey(t.Context(), "nobody", "ssh-ed25519 AAA") },
			body: `{"slug":"nobody","publicKey":"ssh-ed25519 AAA"}`, status: 404, reply: `{"error":"not_found"}`, want: "unknown-user"},
		{name: "release a key without a git service", path: "/internal/fleet/git-key/release",
			call: func(c *Client) (any, error) { return c.ReleaseGitKey(t.Context(), "alice", "ssh-ed25519 AAA") },
			body: `{"slug":"alice","publicKey":"ssh-ed25519 AAA"}`, status: 409, reply: `{"error":"provisioning_service_not_configured"}`, want: "not-configured"},
		{name: "release a key on a missing route", path: "/internal/fleet/git-key/release",
			call: func(c *Client) (any, error) { return c.ReleaseGitKey(t.Context(), "alice", "ssh-ed25519 AAA") },
			body: `{"slug":"alice","publicKey":"ssh-ed25519 AAA"}`, status: 404, reply: `no route`, wantErr: "404 no route"},
		{name: "save a model sign-in", path: "/internal/byok/byosub-cred-syncback",
			call: func(c *Client) (any, error) { return c.PushByosubCred(t.Context(), "coach", "openai", "{}") },
			body: `{"agentId":"coach","provider":"openai","credential":"{}"}`, reply: `{"changed":true,"destroyed":2}`, want: ByosubPushResult{Changed: true, Destroyed: 2}},
		{name: "save a model sign-in, half a reply", path: "/internal/byok/byosub-cred-syncback",
			call: func(c *Client) (any, error) { return c.PushByosubCred(t.Context(), "coach", "openai", "{}") },
			body: `{"agentId":"coach","provider":"openai","credential":"{}"}`, reply: `{"changed":true}`, wantErr: "malformed broker response"},
		{name: "model sign-in expired", path: "/api/model-credentials/subscription/auth-state",
			call: func(c *Client) (any, error) {
				return ok(c.SignalSubscriptionNeedsReauth(t.Context(), "gw-alice", "coach", "anthropic", 12345))
			},
			body: `{"gatewayId":"gw-alice","agentId":"coach","provider":"anthropic","observedAt":12345,"state":"needs_reauth"}`, status: 204},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := newRequestClient(t, func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodPost || r.URL.String() != "http://broker.test"+tc.path {
					t.Errorf("%s %s, want POST %s", r.Method, r.URL, tc.path)
				}
				credential := ""
				if tc.credential {
					credential = "cred-tok"
				}
				if got := r.Header.Get(GatewayCredentialTokenHeader); got != credential || r.Header.Get(K8sSATokenHeader) != "sa-tok" || r.Header.Get("Content-Type") != "application/json" {
					t.Errorf("headers = %v, want gateway credential %q", r.Header, credential)
				}
				raw, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
				}
				var got, want any
				if err := json.Unmarshal(raw, &got); err != nil {
					t.Error(err)
				}
				if err := json.Unmarshal([]byte(tc.body), &want); err != nil {
					t.Error(err)
				}
				if !reflect.DeepEqual(got, want) {
					t.Errorf("sent %s\nwant %s", raw, tc.body)
				}
				return reply(max(tc.status, 200), tc.reply), nil
			})
			got, err := tc.call(client)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %+v, %v\nwant %+v", got, err, tc.want)
			}
		})
	}
}

// The roster decides who this gateway serves, so a damaged one is refused whole.
func TestAssignmentRosterRefusesDamagedReplies(t *testing.T) {
	for _, body := range []string{
		`no json`, `{}`, `{"assignments":null}`, `{"assignments":[null]}`,
		`{"assignments":[{"state":"serving","epoch":0}]}`,
		`{"assignments":[{"uid":"","state":"serving","epoch":0}]}`,
		`{"assignments":[{"uid":"u1","state":"serving","epoch":0},{"uid":"u1","state":"serving","epoch":0}]}`,
		`{"assignments":[{"uid":"u1","state":"gone","epoch":0}]}`,
		`{"assignments":[{"uid":"u1","state":"serving"}]}`,
		`{"assignments":[{"uid":"u1","state":"serving","epoch":-1}]}`,
		`{"assignments":[{"uid":"u1","state":"serving","epoch":0.5}]}`,
		`{"assignments":[{"uid":"u1","state":"serving","epoch":9007199254740992}]}`,
		`{"assignments":[{"uid":"u1","state":"serving","epoch":0,"restorePending":false}]}`,
	} {
		client := newRequestClient(t, func(*http.Request) (*http.Response, error) { return reply(200, body), nil })
		if roster, err := client.AssignmentRoster(t.Context()); err == nil || roster != nil {
			t.Errorf("%s gave %+v, %v; want an error", body, roster, err)
		}
	}
}

func TestClientSendsNothingWithoutItsGatewayCredential(t *testing.T) {
	client := NewClient("gw-alice", "", ClientOptions{
		LookupEnv: func(string) string { return filepath.Join(t.TempDir(), "absent") },
		HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			t.Errorf("sent %s", r.URL)
			return nil, errors.New("unexpected request")
		})},
	})
	for name, call := range map[string]func() error{
		"identity": func() error {
			_, err := client.BuilderIdentity(t.Context(), BuilderIdentityOptions{})
			return err
		},
		"roster": func() error { _, err := client.AssignmentRoster(t.Context()); return err },
		"users":  func() error { _, err := client.AssignedUsers(t.Context(), true); return err },
		"slugs":  func() error { _, err := client.ProvisionedUserSlugs(t.Context()); return err },
		"claim": func() error {
			_, err := client.ClaimOpenClawBoot(t.Context(), OpenClawBootClaimInput{})
			return err
		},
		"bootstrap": func() error { _, err := client.ConfiguredUserBootstrap(t.Context(), "alice"); return err },
		"report":    func() error { return client.ReportAgentAnchors(t.Context(), ReportAgentAnchorsInput{}) },
		"needs reauth": func() error {
			return client.SignalSubscriptionNeedsReauth(t.Context(), "gw-alice", "coach", "openai", 1)
		},
	} {
		if err := call(); err == nil || !strings.Contains(err.Error(), "token unavailable") {
			t.Errorf("%s: error = %v, want a missing token", name, err)
		}
	}
}

// A computer outside the cluster has no service-account token, and the calls
// that do not need the gateway credential still go out.
func TestClientLeavesOutAServiceAccountTokenItDoesNotHave(t *testing.T) {
	for name, tokenPath := range map[string]string{"no path": "", "no file": filepath.Join(t.TempDir(), "absent")} {
		sent := 0
		client := NewClient("gw-alice", "rev-1", ClientOptions{
			LookupEnv: func(k string) string {
				return map[string]string{"FLEET_BROKER_URL": "http://broker.test", "OCTOGEE_API_SA_TOKEN_PATH": tokenPath}[k]
			},
			HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				sent++
				if got := r.Header.Values(K8sSATokenHeader); len(got) != 0 {
					t.Errorf("%s: sent the token header %q", name, got)
				}
				return reply(http.StatusNoContent, ""), nil
			})},
		})
		if err := client.SetToolchainStatus(t.Context(), "u1", "ready"); err != nil || sent != 1 {
			t.Errorf("%s: %v after %d requests", name, err, sent)
		}
	}
}

func TestOtherErrorsAreNotBrokerRefusals(t *testing.T) {
	for _, err := range []error{nil, errors.New("forbidden: " + GatewayBindingMismatchReason)} {
		if IsRetiredVMBindingDenial(err) || IsGatewayBindingMismatch(err) || IsNotFound(err) {
			t.Errorf("%v was taken for a refusal", err)
		}
	}
}

func identityResult(id *identity.UserIdentity) string {
	if id == nil {
		return ""
	}
	return id.OwnerUID + " " + id.BuilderSlug + " " + string(id.BootMode) + " " + id.RetiredTargetMigrationID
}

func reply(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}
}

func newRequestClient(t *testing.T, serve roundTripFunc) *Client {
	t.Helper()
	dir := t.TempDir()
	env := map[string]string{"FLEET_BROKER_URL": "http://broker.test"}
	for name, token := range map[string]string{"OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH": "cred-tok", "OCTOGEE_API_SA_TOKEN_PATH": "sa-tok"} {
		env[name] = filepath.Join(dir, token)
		if err := os.WriteFile(env[name], []byte(token+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return NewClient("gw-alice", "rev-1", ClientOptions{
		LookupEnv: func(k string) string { return env[k] }, HTTPClient: &http.Client{Transport: serve},
	})
}
