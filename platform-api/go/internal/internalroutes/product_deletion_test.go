package internalroutes

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

type deletionMockStore struct {
	*mockPlatformStore
	result          deletionResult
	scheduleErr     error
	connectors      []map[string]any
	listedSecretIDs []string
	listSecretsErr  error
	deleteErrByID   map[string]error
	deletedIDs      []string
}

func (s *deletionMockStore) ScheduleDeletion(context.Context, string, map[string]any, int64) (deletionResult, error) {
	return s.result, s.scheduleErr
}

func (s *deletionMockStore) ListUserConnectors(_ context.Context, uid, id string) ([]map[string]any, error) {
	var out []map[string]any
	for _, row := range s.connectors {
		if row["uid"] == uid && (id == "" || row["connectorId"] == id) {
			out = append(out, row)
		}
	}
	return out, nil
}

func (s *deletionMockStore) DeleteUserSecret(ctx context.Context, uid, sid string) error {
	s.deletedIDs = append(s.deletedIDs, sid)
	if err, ok := s.deleteErrByID[sid]; ok {
		return err
	}
	return s.mockPlatformStore.DeleteUserSecret(ctx, uid, sid)
}

type deletionSecretListerMockStore struct {
	*deletionMockStore
}

func (s *deletionSecretListerMockStore) ListConnectorSecretIDs(context.Context, string) ([]string, error) {
	if s.listSecretsErr != nil {
		return nil, s.listSecretsErr
	}
	return s.listedSecretIDs, nil
}

func TestScheduleSelfDeletionDeletesConnectorTokensImmediately(t *testing.T) {
	t.Run("revokes before deleting connector secrets and preserves non-connector secrets", func(t *testing.T) {
		base := &mockPlatformStore{
			secrets: map[string]*platformstate.UserSecret{
				"u1:google":                       {Kind: "connector", SecretID: "google"},
				"u1:github":                       {Kind: "connector", SecretID: "github"},
				"u1:orphan-oauth":                 {Kind: "connector", SecretID: "orphan-oauth"},
				"u1:mattermost":                   {Kind: "builder-mattermost", SecretID: "mattermost"},
				"u1:coachMattermost":              {Kind: "coach-mattermost", SecretID: "coachMattermost"},
				"u1:projectAgentMattermost-proj1": {Kind: "project-agent-mattermost", SecretID: "projectAgentMattermost-proj1"},
			},
		}
		store := &deletionSecretListerMockStore{
			deletionMockStore: &deletionMockStore{
				mockPlatformStore: base,
				result:            deletionResult{code: 200, id: "del-1", eraseAfter: 9000},
				listedSecretIDs:   []string{"google", "github", "orphan-oauth", "mattermost"},
			},
		}
		var sawGoogleDuringRevoke bool
		h := NewPlatformStateAPIHandler(PlatformStateAPIDeps{
			Store: store,
			Now:   func() time.Time { return time.UnixMilli(1000) },
			RevokeConnectorGrants: func(ctx context.Context, uid string) error {
				sec, err := store.GetUserSecret(ctx, uid, "google")
				sawGoogleDuringRevoke = err == nil && sec != nil
				return nil
			},
		})
		res := productCall(h, http.MethodPost, "/users/u1/self-deletion", `{}`)
		if res.Code != http.StatusOK {
			t.Fatalf("status = %d body=%s", res.Code, res.Body.String())
		}
		if !sawGoogleDuringRevoke {
			t.Fatal("expected google token to remain available during provider revocation")
		}
		for _, id := range []string{"google", "github", "orphan-oauth"} {
			if base.secrets["u1:"+id] != nil {
				t.Fatalf("expected connector secret %q to be deleted immediately", id)
			}
		}
		for _, id := range []string{"mattermost", "coachMattermost", "projectAgentMattermost-proj1"} {
			if base.secrets["u1:"+id] == nil {
				t.Fatalf("expected non-connector secret %q to be preserved", id)
			}
		}
	})

	t.Run("deletes connector tokens even when revocation fails and falls back to ListUserConnectors", func(t *testing.T) {
		base := &mockPlatformStore{
			secrets: map[string]*platformstate.UserSecret{
				"u1:google":     {Kind: "connector", SecretID: "google"},
				"u1:github":     {Kind: "connector", SecretID: "github"},
				"u1:mattermost": {Kind: "builder-mattermost", SecretID: "mattermost"},
			},
		}
		store := &deletionMockStore{
			mockPlatformStore: base,
			result:            deletionResult{code: 200, id: "del-2", eraseAfter: 9000},
			connectors: []map[string]any{
				{"uid": "u1", "connectorId": "github"},
			},
			deleteErrByID: map[string]error{
				"missing-one": &platformstate.MissingRecordError{},
			},
		}
		revokeCalled := false
		h := NewPlatformStateAPIHandler(PlatformStateAPIDeps{
			Store: store,
			Now:   func() time.Time { return time.UnixMilli(1000) },
			RevokeConnectorGrants: func(context.Context, string) error {
				revokeCalled = true
				return errors.New("provider timeout")
			},
		})
		res := productCall(h, http.MethodPost, "/users/u1/self-deletion", `{}`)
		if res.Code != http.StatusOK {
			t.Fatalf("status = %d body=%s", res.Code, res.Body.String())
		}
		if !revokeCalled {
			t.Fatal("expected RevokeConnectorGrants to be called")
		}
		if base.secrets["u1:google"] != nil || base.secrets["u1:github"] != nil {
			t.Fatalf("expected google and github tokens deleted even after revoke error; remaining=%+v", base.secrets)
		}
		if base.secrets["u1:mattermost"] == nil {
			t.Fatal("expected non-connector secret mattermost to be preserved")
		}
	})

	t.Run("continues deleting remaining connector tokens when one delete fails", func(t *testing.T) {
		base := &mockPlatformStore{
			secrets: map[string]*platformstate.UserSecret{
				"u1:google": {Kind: "connector", SecretID: "google"},
				"u1:github": {Kind: "connector", SecretID: "github"},
			},
		}
		store := &deletionSecretListerMockStore{
			deletionMockStore: &deletionMockStore{
				mockPlatformStore: base,
				result:            deletionResult{code: 200, id: "del-3", eraseAfter: 9000},
				listedSecretIDs:   []string{"github", "google"},
				deleteErrByID: map[string]error{
					"github": errors.New("transient error"),
				},
			},
		}
		h := NewPlatformStateAPIHandler(PlatformStateAPIDeps{
			Store: store,
			Now:   func() time.Time { return time.UnixMilli(1000) },
		})
		res := productCall(h, http.MethodPost, "/users/u1/self-deletion", `{}`)
		if res.Code != http.StatusOK {
			t.Fatalf("status = %d body=%s", res.Code, res.Body.String())
		}
		if base.secrets["u1:google"] != nil {
			t.Fatal("expected google secret to be deleted even when github delete errored")
		}
	})

	t.Run("does not revoke or delete tokens when ScheduleDeletion rejects", func(t *testing.T) {
		base := &mockPlatformStore{
			secrets: map[string]*platformstate.UserSecret{
				"u1:google": {Kind: "connector", SecretID: "google"},
			},
		}
		store := &deletionMockStore{
			mockPlatformStore: base,
			result:            deletionResult{code: 409, reason: "workspace_busy"},
		}
		revokeCalled := false
		h := NewPlatformStateAPIHandler(PlatformStateAPIDeps{
			Store: store,
			RevokeConnectorGrants: func(context.Context, string) error {
				revokeCalled = true
				return nil
			},
		})
		res := productCall(h, http.MethodPost, "/users/u1/self-deletion", `{}`)
		if res.Code != http.StatusConflict {
			t.Fatalf("status = %d body=%s", res.Code, res.Body.String())
		}
		if revokeCalled || len(store.deletedIDs) != 0 || base.secrets["u1:google"] == nil {
			t.Fatalf("expected no revoke or delete on 409; revoke=%v deleted=%v", revokeCalled, store.deletedIDs)
		}
	})
}
