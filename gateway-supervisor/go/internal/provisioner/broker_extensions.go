package provisioner

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/jstext"
)

type ChannelBinding struct {
	Scope     string `json:"scope,omitempty"`
	Kind      string `json:"kind,omitempty"`
	ChannelID string `json:"channelId"`
	ProjectID string `json:"projectId,omitempty"`
}

type BrokerProjectRepoSource struct {
	Provider    string `json:"provider,omitempty"`
	Owner       string `json:"owner,omitempty"`
	Repo        string `json:"repo,omitempty"`
	WorkingCopy *struct {
		Ready bool `json:"ready"`
	} `json:"workingCopy,omitempty"`
}

type BrokerProjectRestore struct {
	ProjectSlug       string                   `json:"projectSlug"`
	GiteaRepoName     string                   `json:"giteaRepoName"`
	GiteaRepoID       *int64                   `json:"giteaRepoId,omitempty"`
	ProvisioningState string                   `json:"provisioningState,omitempty"`
	CheckoutEnabled   *bool                    `json:"checkoutEnabled,omitempty"`
	RepoSource        *BrokerProjectRepoSource `json:"repoSource,omitempty"`
}

type BrokerProjectAgentIdentity struct {
	Name    string `json:"name"`
	Emoji   string `json:"emoji"`
	Persona string `json:"persona"`
}

type BrokerProjectAgent struct {
	StoreGeneration string                      `json:"storeGeneration,omitempty"`
	ProjectID       string                      `json:"projectId"`
	Enabled         bool                        `json:"enabled"`
	MMUserID        *string                     `json:"mmUserId"`
	Token           *string                     `json:"token"`
	Status          *string                     `json:"status,omitempty"`
	ActivationID    *string                     `json:"activationId,omitempty"`
	Identity        *BrokerProjectAgentIdentity `json:"identity,omitempty"`
	DeliveryPending bool                        `json:"deliveryPending,omitempty"`
	GithubBacked    bool                        `json:"githubBacked,omitempty"`
}

func (p BrokerProjectAgent) Active() bool {
	return p.Enabled && (p.Status == nil || *p.Status != "error") && p.Token != nil && *p.Token != ""
}

type RestoreAuthority struct {
	FromGatewayID              string `json:"fromGatewayId"`
	OperationID                string `json:"operationId"`
	AttemptID                  string `json:"attemptId"`
	ClaimStartedAt             int64  `json:"claimStartedAt"`
	DispatchedAt               int64  `json:"dispatchedAt"`
	DispatchClaimStartedAt     int64  `json:"dispatchClaimStartedAt"`
	UID                        string `json:"uid"`
	Slug                       string `json:"slug"`
	GatewayID                  string `json:"gatewayId"`
	MigrationID                string `json:"migrationId"`
	AssignmentEpoch            int64  `json:"assignmentEpoch"`
	Phase                      string `json:"phase"`
	FreshRuntimeStores         bool   `json:"freshRuntimeStores,omitempty"`
	ExpectedSystemConfigCommit string `json:"expectedSystemConfigCommit,omitempty"`
}

type RuntimeResetMarker struct {
	UID             string `json:"uid"`
	Slug            string `json:"slug"`
	TargetGatewayID string `json:"targetGatewayId"`
	OperationID     string `json:"operationId"`
	Generation      int64  `json:"generation"`
}

type BrokerUserSnapshot struct {
	UID                   string                 `json:"uid"`
	Slug                  string                 `json:"slug"`
	ContextTemplateKey    string                 `json:"contextTemplateKey"`
	PlanInputs            map[string]any         `json:"planInputs"`
	ResolvedPolicy        any                    `json:"resolvedPolicy,omitempty"`
	ContextFilePolicy     any                    `json:"contextFilePolicy,omitempty"`
	GatewayID             string                 `json:"gatewayId"`
	Status                string                 `json:"status"`
	AgentIDs              []string               `json:"agentIds"`
	RepoURL               string                 `json:"repoUrl"`
	MattermostUserID      *string                `json:"mattermostUserId"`
	CustomerMMUserID      *string                `json:"customerMmUserId"`
	CoachMMUserID         *string                `json:"coachMmUserId,omitempty"`
	CoachToken            string                 `json:"coachToken,omitempty"`
	CoachIdentity         map[string]any         `json:"coachIdentity,omitempty"`
	Channels              []ChannelBinding       `json:"channels"`
	OwnerName             string                 `json:"ownerName"`
	Persona               map[string]any         `json:"persona"`
	TimeZone              *string                `json:"timeZone,omitempty"`
	ProjectCheckoutScope  string                 `json:"projectCheckoutScope,omitempty"`
	Projects              []BrokerProjectRestore `json:"projects,omitempty"`
	ProjectAgents         []BrokerProjectAgent   `json:"projectAgents,omitempty"`
	ArchivedProjectIDs    []string               `json:"archivedProjectIds,omitempty"`
	BYOTActive            bool                   `json:"byotActive,omitempty"`
	FreeTierModelRef      string                 `json:"freeTierModelRef,omitempty"`
	BuilderAgentDefault   map[string]any         `json:"builderAgentDefault,omitempty"`
	ProvisionedBy         string                 `json:"provisionedBy,omitempty"`
	GitKeyHolder          string                 `json:"gitKeyHolder,omitempty"`
	SystemConfig          map[string]any         `json:"systemConfig,omitempty"`
	RuntimeMutationFenced *bool                  `json:"runtimeMutationFenced,omitempty"`
	RestoreAuthority      *RestoreAuthority      `json:"restoreAuthority,omitempty"`
	RuntimeReset          *RuntimeResetMarker    `json:"runtimeReset,omitempty"`

	RestoreWorkspaceCommits map[string]string `json:"restoreWorkspaceCommits,omitempty"`
}

type ServiceProvisioningAnswer struct {
	Ready        bool
	Refused      bool
	Reason       string
	RetryAfterMs int64
}

type ProvisionerBroker struct {
	GatewayID  string
	RevisionID string
	Base       *fleetbroker.Client
	LookupEnv  func(string) string
	HTTPClient *http.Client
}

func NewProvisionerBroker(gatewayID, revisionID string, lookup func(string) string, httpClient *http.Client) *ProvisionerBroker {
	if lookup == nil {
		lookup = os.Getenv
	}
	if revisionID == "" {
		revisionID = gatewayID
	}
	return &ProvisionerBroker{
		GatewayID:  gatewayID,
		RevisionID: revisionID,
		Base:       fleetbroker.NewClient(gatewayID, revisionID, fleetbroker.ClientOptions{LookupEnv: lookup, HTTPClient: httpClient}),
		LookupEnv:  lookup,
		HTTPClient: httpClient,
	}
}

func (b *ProvisionerBroker) doJSON(ctx context.Context, routePath string, body any, withGatewayCreds bool) ([]byte, int, http.Header, error) {
	headers := map[string]string{"Content-Type": "application/json"}
	if withGatewayCreds {
		cred, err := fleetbroker.GatewayCredentialHeaders(b.LookupEnv)
		if err != nil {
			return nil, 0, nil, err
		}
		for k, v := range cred {
			headers[k] = v
		}
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, 0, nil, err
	}
	resp, err := fleetbroker.InternalFetch(ctx, fleetbroker.FetchOptions{
		Method:     http.MethodPost,
		URL:        fleetbroker.BaseURL(b.LookupEnv) + routePath,
		Headers:    headers,
		Body:       payload,
		LookupEnv:  b.LookupEnv,
		HTTPClient: b.HTTPClient,
	})
	if err != nil {
		return nil, 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		return nil, resp.StatusCode, resp.Header, readErr
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet := jstext.Truncate(string(raw), 300)
		return raw, resp.StatusCode, resp.Header, &fleetbroker.HTTPError{
			Status:  resp.StatusCode,
			Message: fmt.Sprintf("fleet-broker POST %s -> %d %s", routePath, resp.StatusCode, snippet),
		}
	}
	return raw, resp.StatusCode, resp.Header, nil
}

func decodeBrokerUserSnapshot(raw map[string]any) (*BrokerUserSnapshot, error) {
	if raw == nil {
		return nil, nil
	}
	if _, ok := raw["planInputs"].(map[string]any); !ok {
		return nil, errors.New("fleet-broker user snapshot carries no planInputs")
	}
	if ctk, ok := raw["contextTemplateKey"].(string); !ok || ctk == "" {
		return nil, errors.New("fleet-broker user snapshot carries no contextTemplateKey")
	}
	pVal, hasPersona := raw["persona"]
	if !hasPersona {
		return nil, errors.New("fleet-broker user snapshot carries no persona")
	}
	if pVal != nil {
		if _, ok := pVal.(map[string]any); !ok {
			return nil, errors.New("fleet-broker user snapshot carries invalid persona")
		}
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	var out BrokerUserSnapshot
	if err := json.Unmarshal(encoded, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (b *ProvisionerBroker) AssignedFullUsers(ctx context.Context, completeOnly bool) ([]*BrokerUserSnapshot, error) {
	raw, _, _, err := b.doJSON(ctx, "/internal/fleet/assigned-users", map[string]any{
		"gatewayId":    b.GatewayID,
		"revisionId":   b.RevisionID,
		"completeOnly": completeOnly,
	}, true)
	if err != nil {
		return nil, err
	}
	var doc struct {
		Users []map[string]any `json:"users"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil || doc.Users == nil {
		return nil, errors.New("fleet-broker invalid assigned-user roster")
	}
	out := make([]*BrokerUserSnapshot, 0, len(doc.Users))
	for _, row := range doc.Users {
		snap, err := decodeBrokerUserSnapshot(row)
		if err != nil {
			return nil, err
		}
		out = append(out, snap)
	}
	return out, nil
}

func (b *ProvisionerBroker) UserSnapshot(ctx context.Context, uid string) (*BrokerUserSnapshot, error) {
	raw, status, _, err := b.doJSON(ctx, "/internal/fleet/user-snapshot", map[string]any{
		"gatewayId": b.GatewayID,
		"uid":       uid,
	}, true)
	if err != nil {
		if status == http.StatusNotFound || status == http.StatusForbidden {
			return nil, nil
		}
		return nil, err
	}
	var doc struct {
		User map[string]any `json:"user"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	return decodeBrokerUserSnapshot(doc.User)
}

var errWorkspaceWatchRefused = errors.New("assignment watch refused workspace access")

func (b *ProvisionerBroker) WatchAssignments(ctx context.Context, wake func(), workspaceWake func(), logFn func(string)) func() {
	if logFn == nil {
		logFn = func(string) {}
	}
	watchCtx, cancel := context.WithCancel(ctx)
	go func() {
		workspace := workspaceWake
		for watchCtx.Err() == nil {
			err := b.consumeAssignmentWatch(watchCtx, wake, workspace)
			workspace = workspaceWake
			if errors.Is(err, errWorkspaceWatchRefused) {
				workspace = nil
			}
			if err != nil && watchCtx.Err() == nil {
				logFn(fmt.Sprintf("[fleet] assignment watch failed: %v", err))
			} else if watchCtx.Err() == nil {
				logFn("[fleet] assignment watch ended; reconnecting")
			}
			t := time.NewTimer(1 * time.Second)
			select {
			case <-watchCtx.Done():
				t.Stop()
				return
			case <-t.C:
			}
		}
	}()
	return cancel
}

func (b *ProvisionerBroker) consumeAssignmentWatch(ctx context.Context, wake func(), workspaceWake func()) error {
	headers, err := fleetbroker.GatewayCredentialHeaders(b.LookupEnv)
	if err != nil {
		return err
	}
	headers["Content-Type"] = "application/json"
	body := map[string]any{
		"gatewayId":  b.GatewayID,
		"revisionId": b.RevisionID,
	}
	if workspaceWake != nil {
		body["workspaceAccess"] = true
	}
	bodyBytes, _ := json.Marshal(body)
	resp, err := fleetbroker.InternalFetch(ctx, fleetbroker.FetchOptions{
		Method:     http.MethodPost,
		URL:        fleetbroker.BaseURL(b.LookupEnv) + "/internal/fleet/assignment-watch",
		Headers:    headers,
		Body:       bodyBytes,
		Timeout:    -1,
		LookupEnv:  b.LookupEnv,
		HTTPClient: b.HTTPClient,
	})
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusForbidden && workspaceWake != nil {
		return errWorkspaceWatchRefused
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("assignment watch returned %d", resp.StatusCode)
	}
	return consumeAssignmentStream(resp.Body, wake, workspaceWake)
}

func consumeAssignmentStream(r io.Reader, wake func(), workspaceWake func()) error {
	reader := bufio.NewReader(r)
	var pending strings.Builder
	for {
		chunk, err := reader.ReadString('\n')
		if len(chunk) > 0 {
			pending.WriteString(chunk)
			if pending.Len() > 4096 {
				return errors.New("assignment watch frame exceeded limit")
			}
			text := pending.String()
			for {
				idx := strings.Index(text, "\n\n")
				if idx < 0 {
					break
				}
				frame := text[:idx]
				text = text[idx+2:]
				if frame == "data: changed" {
					wake()
				} else if frame == "data: workspace" && workspaceWake != nil {
					workspaceWake()
				}
			}
			pending.Reset()
			pending.WriteString(text)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

func (b *ProvisionerBroker) ReconcileProjectAgentMembership(ctx context.Context, uid string) error {
	_, _, _, err := b.doJSON(ctx, "/internal/fleet/reconcile-project-coach-membership", map[string]any{
		"gatewayId": b.GatewayID,
		"uid":       uid,
	}, false)
	return err
}

func (b *ProvisionerBroker) SetProvisioningStatus(ctx context.Context, uid, status string) error {
	_, _, _, err := b.doJSON(ctx, "/internal/fleet/set-provisioning-status", map[string]any{
		"gatewayId": b.GatewayID,
		"uid":       uid,
		"status":    status,
	}, false)
	return err
}

func (b *ProvisionerBroker) SetRepoURL(ctx context.Context, uid, repoURL string) error {
	_, _, _, err := b.doJSON(ctx, "/internal/fleet/set-repo-url", map[string]any{
		"gatewayId": b.GatewayID,
		"uid":       uid,
		"repoUrl":   repoURL,
	}, false)
	return err
}

func (b *ProvisionerBroker) SetMounted(ctx context.Context, uid string, mounted bool) error {
	_, _, _, err := b.doJSON(ctx, "/internal/fleet/mounted", map[string]any{
		"gatewayId": b.GatewayID,
		"uid":       uid,
		"mounted":   mounted,
	}, false)
	return err
}

func (b *ProvisionerBroker) ReportProjectAgentReadiness(ctx context.Context, uid string, projects any) error {
	_, _, _, err := b.doJSON(ctx, "/internal/fleet/project-agent-readiness", map[string]any{
		"gatewayId": b.GatewayID,
		"uid":       uid,
		"projects":  projects,
	}, false)
	return err
}

func (b *ProvisionerBroker) AcknowledgeRuntimeReset(ctx context.Context, uid, operationID string, generation int64) error {
	_, _, _, err := b.doJSON(ctx, "/internal/fleet/runtime-reset-ack", map[string]any{
		"gatewayId":   b.GatewayID,
		"uid":         uid,
		"operationId": operationID,
		"generation":  generation,
	}, true)
	return err
}

func (b *ProvisionerBroker) RecordReconcileError(ctx context.Context, slug, message string) error {
	_, _, _, err := b.doJSON(ctx, "/internal/fleet/reconcile-error", map[string]any{
		"gatewayId": b.GatewayID,
		"slug":      slug,
		"message":   message,
	}, false)
	return err
}

func (b *ProvisionerBroker) ClearReconcileError(ctx context.Context, slug string) error {
	_, _, _, err := b.doJSON(ctx, "/internal/fleet/clear-reconcile-error", map[string]any{
		"gatewayId": b.GatewayID,
		"slug":      slug,
	}, false)
	return err
}

func (b *ProvisionerBroker) ReportProvisioned(ctx context.Context, uid string, first bool) error {
	_, _, _, err := b.doJSON(ctx, "/internal/fleet/provisioned", map[string]any{
		"gatewayId": b.GatewayID,
		"uid":       uid,
		"first":     first,
	}, false)
	return err
}

func (b *ProvisionerBroker) RecordUsageEvent(ctx context.Context, agentID string, usage UsageData) error {
	_, _, _, err := b.doJSON(ctx, "/internal/fleet/usage-event", map[string]any{
		"gatewayId": b.GatewayID,
		"agentId":   agentID,
		"usage":     usage,
	}, false)
	return err
}

func (b *ProvisionerBroker) ClaimEphemeralWriter(ctx context.Context) error {
	_, _, _, err := b.doJSON(ctx, "/internal/fleet/ephemeral-writer/claim", map[string]any{
		"gatewayId": b.GatewayID,
	}, true)
	return err
}

func (b *ProvisionerBroker) RecordScheduleCheckpoint(ctx context.Context, uid string, assignmentEpoch, observedAt int64, snapshot any) error {
	_, _, _, err := b.doJSON(ctx, "/internal/fleet/schedule-checkpoint", map[string]any{
		"gatewayId":       b.GatewayID,
		"uid":             uid,
		"assignmentEpoch": assignmentEpoch,
		"observedAt":      observedAt,
		"snapshot":        snapshot,
	}, true)
	return err
}

func (b *ProvisionerBroker) RecordedSchedules(ctx context.Context, uid string, assignmentEpoch int64) (map[string]any, error) {
	raw, _, _, err := b.doJSON(ctx, "/internal/fleet/schedule-restore", map[string]any{
		"gatewayId":       b.GatewayID,
		"uid":             uid,
		"assignmentEpoch": assignmentEpoch,
	}, true)
	if err != nil {
		return nil, err
	}
	var doc struct {
		Snapshot map[string]any `json:"snapshot"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil || doc.Snapshot == nil {
		return nil, errors.New("fleet broker returned no recorded schedules")
	}
	return doc.Snapshot, nil
}

func (b *ProvisionerBroker) RecordSystemConfigStatus(ctx context.Context, status map[string]any) error {
	_, _, _, err := b.doJSON(ctx, "/internal/fleet/system-config-status", map[string]any{
		"gatewayId":  b.GatewayID,
		"revisionId": b.RevisionID,
		"status":     status,
	}, false)
	return err
}

func (b *ProvisionerBroker) serviceProvisioningAnswer(ctx context.Context, routePath string, body any) (ServiceProvisioningAnswer, error) {
	raw, status, hdrs, err := b.doJSON(ctx, routePath, body, false)
	if err == nil {
		return ServiceProvisioningAnswer{Ready: true}, nil
	}
	if status != http.StatusServiceUnavailable && status != http.StatusUnprocessableEntity {
		return ServiceProvisioningAnswer{}, err
	}
	var parsed struct {
		Error  string `json:"error"`
		Reason string `json:"reason"`
	}
	_ = json.Unmarshal(raw, &parsed)
	reason := parsed.Reason
	if reason == "" {
		reason = fmt.Sprintf("fleet-broker POST %s answered %d without a reason", routePath, status)
	}
	if status == http.StatusUnprocessableEntity {
		if parsed.Error != "provisioning_refused" {
			return ServiceProvisioningAnswer{}, err
		}
		return ServiceProvisioningAnswer{Ready: false, Refused: true, Reason: reason}, nil
	}
	retryMs := int64(5_000)
	if ra := strings.TrimSpace(hdrs.Get("Retry-After")); ra != "" {
		if secs, convErr := strconv.ParseFloat(ra, 64); convErr == nil && secs > 0 {
			retryMs = int64(secs * 1000)
		}
	}
	return ServiceProvisioningAnswer{Ready: false, Reason: reason, RetryAfterMs: retryMs}, nil
}

func (b *ProvisionerBroker) ProvisioningReadiness(ctx context.Context, uid string) (ServiceProvisioningAnswer, error) {
	return b.serviceProvisioningAnswer(ctx, "/internal/fleet/provisioning-readiness", map[string]any{
		"gatewayId": b.GatewayID,
		"uid":       uid,
	})
}

func (b *ProvisionerBroker) RegisterGitKey(ctx context.Context, uid, publicKey string) (ServiceProvisioningAnswer, error) {
	return b.serviceProvisioningAnswer(ctx, "/internal/fleet/git-key", map[string]any{
		"uid":       uid,
		"publicKey": publicKey,
	})
}

func (b *ProvisionerBroker) ReadMigrationTargetImportPermit(ctx context.Context, slug string) (string, error) {
	raw, status, _, err := b.doJSON(ctx, "/internal/fleet/migration/target-import-permit", map[string]any{
		"gatewayId": b.GatewayID,
		"slug":      slug,
	}, true)
	if err == nil && (status == http.StatusNoContent || (status >= 200 && status < 300)) {
		return "permitted", nil
	}
	if status == http.StatusConflict {
		var parsed struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &parsed) == nil && parsed.Error == "held_native_return_target_excluded" {
			return "held", nil
		}
	}
	return "", fmt.Errorf("migration target import permit unavailable (%d)", status)
}

func (b *ProvisionerBroker) ConfigPreflight(ctx context.Context, scopeKey string, input map[string]any) (map[string]any, error) {
	raw, _, _, err := b.doJSON(ctx, "/internal/fleet/user-snapshot", map[string]any{
		"gatewayId": b.GatewayID,
		scopeKey:    input,
	}, true)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}
