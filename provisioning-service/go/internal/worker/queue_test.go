package worker

import (
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/hosts"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/store"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/types"
)

func TestBackoffDurationBounds(t *testing.T) {
	min := BackoffDuration(1, func() float64 { return 0.0 })
	max := BackoffDuration(1, func() float64 { return 1.0 })
	if min != 4*time.Second || max != 6*time.Second {
		t.Fatalf("unexpected attempt 1 backoff bounds: min=%v max=%v", min, max)
	}
	capped := BackoffDuration(20, func() float64 { return 0.5 })
	if capped != 10*time.Minute {
		t.Fatalf("expected 10m cap, got %v", capped)
	}
}

func TestStaleKeysAndKeyMatching(t *testing.T) {
	keyA := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA gw-a"
	keyB := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB gw-a"
	keyAComment := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA gw-other-comment"

	row := store.GitKeyRow{
		Holder:              "gw-1/pod-a",
		PublicKey:           keyAComment,
		RegisteredPublicKey: &keyA,
	}
	if stale := staleKeys(row); len(stale) != 0 {
		t.Fatalf("expected no stale keys when public key identity matches, got %v", stale)
	}

	rowChanged := store.GitKeyRow{
		Holder:              "gw-1/pod-a",
		PublicKey:           keyB,
		RegisteredPublicKey: &keyA,
	}
	if stale := staleKeys(rowChanged); len(stale) != 1 || stale[0] != keyA {
		t.Fatalf("expected keyA stale on rotation, got %v", stale)
	}

	now := time.Now()
	rowDeleted := store.GitKeyRow{
		Holder:              "gw-1/pod-a",
		PublicKey:           keyB,
		RegisteredPublicKey: &keyA,
		DeletionRequestedAt: &now,
	}
	if stale := staleKeys(rowDeleted); len(stale) != 2 {
		t.Fatalf("expected both registered and current keys stale on delete, got %v", stale)
	}

	otherHolder := "gw-2/pod-b"
	present := []hosts.AuthorizedGitKey{
		{PublicKey: keyA, Holder: &otherHolder},
	}
	if holdsKey(present, row) {
		t.Fatalf("expected holdsKey false when held by another holder")
	}
	if !heldElsewhere(present, row) {
		t.Fatalf("expected heldElsewhere true when held by another holder")
	}
	if r := hostMismatch(present, row); r != "GitKeyHeldElsewhere" {
		t.Fatalf("expected GitKeyHeldElsewhere, got %s", r)
	}
}

func TestObservedMismatchPreservesHeldElsewhere(t *testing.T) {
	row := store.GitKeyRow{
		Holder: "gw-1/pod-a",
		Conditions: []types.ProvisioningCondition{
			{Type: "Registered", Status: "False", Reason: "GitKeyHeldElsewhere"},
		},
	}
	ref := observedMismatch(row, "GitKeyNotOnHost")
	if ref.reason != "GitKeyHeldElsewhere" || !ref.repeated {
		t.Fatalf("expected kept GitKeyHeldElsewhere repeated=true, got reason=%s repeated=%v", ref.reason, ref.repeated)
	}
}

func TestReadyConditionUpdatePrecedence(t *testing.T) {
	cFail := failureInfo{reason: "ChatUserFailed", message: "boom", kind: hosts.HostErrorTransient}
	gFail := failureInfo{reason: "GitOwnerFailed", message: "git boom", kind: hosts.HostErrorTransient}
	credFail := failureInfo{reason: "UserChatTokenFailed", message: "tok boom", kind: hosts.HostErrorTransient}

	if u := readyConditionUpdate(chatResult{chat: &cFail}, gitResult{git: &gFail}); u.Reason != "ChatNotReady" {
		t.Fatalf("expected ChatNotReady, got %s", u.Reason)
	}
	if u := readyConditionUpdate(chatResult{}, gitResult{git: &gFail}); u.Reason != "GitNotReady" {
		t.Fatalf("expected GitNotReady, got %s", u.Reason)
	}
	if u := readyConditionUpdate(chatResult{credentials: &credFail}, gitResult{}); u.Reason != "CredentialsNotIssued" {
		t.Fatalf("expected CredentialsNotIssued, got %s", u.Reason)
	}
	if u := readyConditionUpdate(chatResult{}, gitResult{}); u.Status != "True" || u.Reason != "Converged" {
		t.Fatalf("expected Ready Converged, got %+v", u)
	}
}
