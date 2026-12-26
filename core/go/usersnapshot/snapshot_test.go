package usersnapshot

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sync/atomic"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func TestModelDials(t *testing.T) {
	const (
		house    = "platform-openai/gpt-6-luna"
		primary  = "platform-openai/gpt-6.1-terra"
		fallback = "platform-openrouter/z-ai/glm-5.2"
		custom   = "platform-meta/muse-ember-1.0"
	)
	for _, tc := range []struct {
		name           string
		dials          map[string]any
		house, primary string
		fallbacks      []string
	}{
		{"absent", nil, house, primary, []string{fallback}},
		{"null", map[string]any{"freeTierModelRef": nil, "builderAgentModelRef": nil, "builderAgentFallbackModelRef": nil}, house, primary, []string{}},
		{"stale primary", map[string]any{"builderAgentModelRef": "platform-openai/retired", "builderAgentFallbackModelRef": custom}, house, primary, []string{custom}},
		{"stale fallback", map[string]any{"builderAgentModelRef": custom, "builderAgentFallbackModelRef": "platform-openai/retired"}, house, custom, []string{fallback}},
		{"invalid", map[string]any{"freeTierModelRef": "retired", "builderAgentModelRef": true, "builderAgentFallbackModelRef": 1}, house, primary, []string{fallback}},
		{"custom", map[string]any{"freeTierModelRef": primary, "builderAgentModelRef": custom, "builderAgentFallbackModelRef": house}, primary, custom, []string{house}},
		{"duplicate", map[string]any{"builderAgentModelRef": custom, "builderAgentFallbackModelRef": custom}, house, custom, []string{}},
		{"default duplicates primary", map[string]any{"builderAgentModelRef": fallback}, house, fallback, []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gotHouse, gotBuilder := ModelDials(tc.dials)
			want := map[string]any{"primary": tc.primary, "fallbacks": tc.fallbacks}
			if gotHouse != tc.house || !reflect.DeepEqual(gotBuilder, want) {
				t.Fatalf("got %q %#v, want %q %#v", gotHouse, gotBuilder, tc.house, want)
			}
		})
	}
}

type countingBatchReader struct {
	data         BatchData
	batchCalls   atomic.Int32
	perUserCalls atomic.Int32
}

func (r *countingBatchReader) ListWorkspaceProjects(_ context.Context, slug string) ([]platformstate.WorkspaceProject, error) {
	r.perUserCalls.Add(1)
	return r.data.Projects[slug], nil
}

func (r *countingBatchReader) SnapshotChannels(_ context.Context, slug string) ([]platformstate.WorkspaceChannel, error) {
	r.perUserCalls.Add(1)
	return r.data.Channels[slug], nil
}

func (r *countingBatchReader) ProjectAgents(_ context.Context, uid string) ([]platformstate.UserSecret, error) {
	r.perUserCalls.Add(1)
	return r.data.ProjectAgents[uid], nil
}

func (r *countingBatchReader) GetUserSecret(_ context.Context, uid, secretID string) (*platformstate.UserSecret, error) {
	r.perUserCalls.Add(1)
	if secretID == platformstate.DefaultAgentMattermostSecretID {
		return r.data.Coaches[uid], nil
	}
	return nil, nil
}

func (r *countingBatchReader) SnapshotModels(_ context.Context, uid string) (map[string]any, error) {
	r.perUserCalls.Add(1)
	if m := r.data.Models[uid]; m != nil {
		return m, nil
	}
	return map[string]any{}, nil
}

func (r *countingBatchReader) GetAssignment(context.Context, string, string) (*platformstate.GatewayAssignment, error) {
	return nil, nil
}

func (r *countingBatchReader) LoadSnapshotBatchData(_ context.Context, _, _ []string) (BatchData, error) {
	r.batchCalls.Add(1)
	return r.data, nil
}

func TestBatchBuildManyUsesBatchedReaderInConstantQueries(t *testing.T) {
	const userCount = 40
	data := BatchData{
		Projects:      map[string][]platformstate.WorkspaceProject{},
		Channels:      map[string][]platformstate.WorkspaceChannel{},
		Coaches:       map[string]*platformstate.UserSecret{},
		ProjectAgents: map[string][]platformstate.UserSecret{},
		Models:        map[string]map[string]any{},
	}
	accounts := map[string]platformstate.UserAccountRecord{}
	users := make([]platformstate.PlatformUserRecord, userCount)
	for i := 0; i < userCount; i++ {
		uid := fmt.Sprintf("u-%02d", i)
		slug := fmt.Sprintf("user%02d", i)
		repo := fmt.Sprintf("repo-%02d", i)
		chID := fmt.Sprintf("ch-%02d", i)
		mmUID := fmt.Sprintf("mm-%02d", i)
		projSlug := "proj1"
		users[i] = platformstate.PlatformUserRecord{
			UID:      uid,
			Slug:     &slug,
			Gateway:  &platformstate.IsolatedGatewayMirror{GatewayID: "shared-1"},
			OpenClaw: platformstate.UserOpenClawState{Status: "complete"},
			Agents:   platformstate.UserAgentRoster{AgentIDs: []string{"octogee-" + slug + "-coach"}},
		}
		accounts[uid] = platformstate.UserAccountRecord{UID: uid, Name: "Name " + slug, Email: slug + "@example.com"}
		data.Projects[slug] = []platformstate.WorkspaceProject{{
			WorkspaceSlug: slug,
			ProjectSlug:   projSlug,
			OwnerUID:      uid,
			GiteaRepoName: &repo,
			Agent:         map[string]any{"status": "ready"},
		}}
		data.Channels[slug] = []platformstate.WorkspaceChannel{{
			Scope:               platformstate.WorkspaceChannelScope{WorkspaceSlug: slug, ProjectSlug: &projSlug},
			ChannelID:           "c1",
			MattermostChannelID: &chID,
		}}
		data.Coaches[uid] = &platformstate.UserSecret{
			Kind:             "coach-mattermost",
			SecretID:         platformstate.DefaultAgentMattermostSecretID,
			PersonalToken:    "tok-" + uid,
			MattermostUserID: &mmUID,
		}
		data.ProjectAgents[uid] = []platformstate.UserSecret{{
			Kind:             "project-agent-mattermost",
			SecretID:         platformstate.ProjectAgentSecretPrefix + projSlug,
			ProjectID:        &projSlug,
			PersonalToken:    "ptok-" + uid,
			MattermostUserID: &mmUID,
		}}
		if i%2 == 0 {
			data.Models[uid] = map[string]any{
				"byot":        map[string]any{"provider": "openai", "model": "gpt-5"},
				"agentModels": map[string]any{"octogee-" + slug + "-coach": map[string]any{"primary": "openai/gpt-5", "fallbacks": []any{}}},
			}
		}
	}

	batch := Batch{
		Root:     &platformstate.GatewayRoot{GatewayID: "shared-1", GatewayClass: "shared"},
		Accounts: accounts,
	}
	reader := &countingBatchReader{data: data}
	got, err := batch.BuildMany(t.Context(), reader, users)
	if err != nil {
		t.Fatalf("BuildMany: %v", err)
	}
	if reader.batchCalls.Load() != 1 {
		t.Fatalf("expected 1 batched load call, got %d", reader.batchCalls.Load())
	}
	if reader.perUserCalls.Load() != 0 {
		t.Fatalf("expected 0 per-user calls, got %d", reader.perUserCalls.Load())
	}

	want := make([]map[string]any, len(users))
	for i, u := range users {
		rec, err := batch.Build(t.Context(), reader, u)
		if err != nil {
			t.Fatalf("Build[%d]: %v", i, err)
		}
		want[i] = rec
	}
	gotJSON, _ := json.Marshal(got)
	wantJSON, _ := json.Marshal(want)
	if string(gotJSON) != string(wantJSON) {
		t.Fatalf("BuildMany JSON differs from per-user Build:\ngot:  %s\nwant: %s", gotJSON, wantJSON)
	}
}

func TestAgentGenerationIsOnlyVisibleToEnabledOwner(t *testing.T) {
	archived, id := "archived", "sample"
	project := platformstate.WorkspaceProject{OwnerUID: "u1", ProjectSlug: id, Agent: map[string]any{"status": "ready"}, StoreGeneration: "current"}
	check := func(owner string, want any) {
		t.Helper()
		rows, _ := Agents([]platformstate.WorkspaceProject{project}, []platformstate.UserSecret{{ProjectID: &id, PersonalToken: "token"}}, owner)
		if len(rows) != 1 || rows[0]["storeGeneration"] != want {
			t.Fatalf("generation for owner %q, expected %v", owner, want)
		}
	}
	check("u1", "current")
	check("u2", nil)
	project.Status = &archived
	check("u1", nil)
}

func TestAgentsAcceptsPartialIdentityAndQuarantinesMalformed(t *testing.T) {
	strPtr := func(s string) *string { return &s }
	projects := []platformstate.WorkspaceProject{
		{
			WorkspaceSlug:   "northpole17x",
			ProjectSlug:     "dispatch",
			OwnerUID:        "u1",
			StoreGeneration: "first",
			Agent: map[string]any{
				"status":       "ready",
				"activationId": "act-dispatch",
				"identity": map[string]any{
					"name":    "Octo",
					"persona": "Warm dispatch helper",
				},
			},
		},
		{
			WorkspaceSlug:   "northpole17x",
			ProjectSlug:     "avataronly",
			OwnerUID:        "u2",
			StoreGeneration: "foreign",
			Agent: map[string]any{
				"status":       "ready",
				"activationId": "act-avatar",
				"identity":     map[string]any{},
			},
		},
		{
			WorkspaceSlug: "northpole17x",
			ProjectSlug:   "broken",
			OwnerUID:      "u1",
			Agent: map[string]any{
				"status":       "ready",
				"activationId": "act-broken",
				"identity": map[string]any{
					"name":  "Octo",
					"emoji": 42,
				},
			},
		},
		{
			WorkspaceSlug:   "northpole17x",
			ProjectSlug:     "blankname",
			Status:          strPtr("archived"),
			StoreGeneration: "disabled",
			OwnerUID:        "u1",
			Agent: map[string]any{
				"status":       "ready",
				"activationId": "act-blank",
				"identity": map[string]any{
					"name": "   ",
				},
			},
		},
	}
	creds := []platformstate.UserSecret{
		{Kind: "project-agent-mattermost", SecretID: platformstate.ProjectAgentSecretPrefix + "dispatch", ProjectID: strPtr("dispatch"), MattermostUserID: strPtr("mm-d"), PersonalToken: "tok-d"},
		{Kind: "project-agent-mattermost", SecretID: platformstate.ProjectAgentSecretPrefix + "avataronly", ProjectID: strPtr("avataronly"), MattermostUserID: strPtr("mm-a"), PersonalToken: "tok-a"},
		{Kind: "project-agent-mattermost", SecretID: platformstate.ProjectAgentSecretPrefix + "broken", ProjectID: strPtr("broken"), MattermostUserID: strPtr("mm-b"), PersonalToken: "tok-b"},
		{Kind: "project-agent-mattermost", SecretID: platformstate.ProjectAgentSecretPrefix + "blankname", ProjectID: strPtr("blankname"), MattermostUserID: strPtr("mm-n"), PersonalToken: "tok-n"},
	}

	rows, _ := Agents(projects, creds, "u1")
	byProject := map[string]map[string]any{}
	for _, row := range rows {
		byProject[row["projectId"].(string)] = row
	}

	dispatch := byProject["dispatch"]
	if dispatch["storeGeneration"] != "first" || byProject["avataronly"]["storeGeneration"] != nil || byProject["blankname"]["storeGeneration"] != nil || byProject["blankname"]["enabled"] != false {
		t.Fatal("missing or mis-scoped generation")
	}
	if dispatch["status"] != "ready" || dispatch["activationId"] != "act-dispatch" {
		t.Fatalf("dispatch without emoji should remain ready, got status=%v activationId=%v", dispatch["status"], dispatch["activationId"])
	}
	wantIdentity := map[string]any{"name": "Octo", "emoji": "", "persona": "Warm dispatch helper"}
	if !reflect.DeepEqual(dispatch["identity"], wantIdentity) {
		t.Fatalf("dispatch identity = %#v, want %#v", dispatch["identity"], wantIdentity)
	}

	avatarOnly := byProject["avataronly"]
	if avatarOnly["status"] != "ready" || avatarOnly["activationId"] != "act-avatar" {
		t.Fatalf("avatar-only empty identity should remain ready, got status=%v activationId=%v", avatarOnly["status"], avatarOnly["activationId"])
	}
	if _, exists := avatarOnly["identity"]; exists {
		t.Fatalf("empty identity should be omitted, got %#v", avatarOnly["identity"])
	}

	for _, bad := range []string{"broken", "blankname"} {
		row := byProject[bad]
		if row["status"] != "error" || row["activationId"] != nil {
			t.Fatalf("%s should be quarantined, got status=%v activationId=%v", bad, row["status"], row["activationId"])
		}
	}
}
