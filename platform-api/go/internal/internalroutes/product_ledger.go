package internalroutes

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
	"net/http"
	"regexp"
	"strings"
)

var jobIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

func validGatewayID(id string) bool { return len(id) <= 32 && validUsernameRe.MatchString(id) }
func coachWorkspace(id string) string {
	m := coachAgentIDRe.FindStringSubmatch(id)
	if m == nil || len(m[1]) < 2 || len(m[1]) > 24 {
		return ""
	}
	for _, part := range strings.Split(m[1], "-") {
		if part == "proj" {
			return ""
		}
	}
	return m[1]
}
func assignedOwner(u *platformstate.PlatformUserRecord, gw, slug string) bool {
	return u != nil && u.Slug != nil && *u.Slug == slug && u.Gateway != nil && u.Gateway.GatewayID == gw && (u.AccountLifecycle == nil || u.AccountLifecycle.Status == "" || u.AccountLifecycle.Status == "active")
}
func activeOwner(ws *platformstate.WorkspaceRecord, uid string) bool {
	return ws != nil && ws.OwnerUID == uid && ws.OwnerActive != nil && *ws.OwnerActive
}
func scheduleID(gw, agent, job string) string {
	return fmt.Sprintf("owner-schedule:%x", sha256.Sum256([]byte(gw+"\x00"+agent+"\x00"+job)))
}
func approvalHash(id string) string { return fmt.Sprintf("vm-approval:%x", sha256.Sum256([]byte(id))) }
func denied(field, reason string) map[string]any {
	return map[string]any{field: false, "reason": reason}
}
func optionalField(b map[string]any, key string, re *regexp.Regexp) bool {
	_, exists := b[key]
	return !exists || re.MatchString(bodyString(b, key))
}
func registerProductLedger(mux *http.ServeMux, d PlatformStateAPIDeps) {
	mux.HandleFunc("DELETE /schedules/{gatewayId}/{agentId}/{jobId}", func(w http.ResponseWriter, r *http.Request) {
		gw, agent, job := r.PathValue("gatewayId"), r.PathValue("agentId"), r.PathValue("jobId")
		if !validGatewayID(gw) || agent == "" || !jobIDRe.MatchString(job) {
			server.WriteError(w, 400, "invalid_schedule_revocation_input")
			return
		}
		err := d.Store.DeleteGatewayTicket(r.Context(), scheduleID(gw, agent, job))
		var missing *platformstate.MissingRecordError
		if err != nil && !errors.As(err, &missing) {
			server.WriteError(w, 503, "store_unavailable")
			return
		}
		w.WriteHeader(204)
	})
	for _, path := range []string{"/schedules/register", "/schedules/verify", "/approvals/vm", "/approvals/verify-vm-reviewer"} {
		mux.HandleFunc("POST "+path, func(w http.ResponseWriter, r *http.Request) {
			b, err := server.ReadJSONMap(r)
			if err != nil {
				server.WriteError(w, 400, "invalid_request")
				return
			}
			var result map[string]any
			var status int
			if strings.HasPrefix(path, "/schedules/") {
				status, result, err = d.schedule(r.Context(), b, path == "/schedules/register")
			} else {
				status, result, err = d.approval(r.Context(), b, path == "/approvals/vm")
			}
			if err != nil {
				server.WriteError(w, 503, "store_unavailable")
				return
			}
			server.WriteJSON(w, status, result)
		})
	}
}
func (d PlatformStateAPIDeps) schedule(ctx context.Context, b map[string]any, register bool) (int, map[string]any, error) {
	gw, agent, uid, job := bodyString(b, "gatewayId"), bodyString(b, "agentId"), bodyString(b, "ownerUid"), bodyString(b, "jobId")
	account, route, routeID := bodyString(b, "accountId"), bodyString(b, "routeKind"), bodyString(b, "routeId")
	requester := bodyString(b, "requesterSenderId")
	flag, input := "authorized", "invalid_schedule_verification_input"
	if register {
		flag, input = "registered", "invalid_schedule_registration_input"
	}
	if !validGatewayID(gw) || agent == "" || !isSafeUID(uid) || account == "" || route != "user" && route != "channel" || !mmID.MatchString(routeID) || !optionalField(b, "jobId", jobIDRe) || job == "" && (register || requester == "") || !optionalField(b, "requesterSenderId", mmID) {
		return 400, map[string]any{"error": input}, nil
	}
	deny := func(reason string) (int, map[string]any, error) { return 200, denied(flag, reason), nil }
	slug := coachWorkspace(agent)
	if slug == "" {
		return deny("non_coach_agent")
	}
	if account != slug+"-coach" {
		return deny("account_mismatch")
	}
	ws, err := d.Store.GetWorkspace(ctx, slug)
	if err != nil {
		return 0, nil, err
	}
	if !activeOwner(ws, uid) {
		return deny("workspace_not_owned")
	}
	owner, err := d.Store.GetUser(ctx, uid)
	if err != nil {
		return 0, nil, err
	}
	if !assignedOwner(owner, gw, slug) {
		return deny("owner_not_assigned")
	}
	if owner.MattermostUserID == nil || !mmID.MatchString(*owner.MattermostUserID) {
		return deny("owner_mattermost_missing")
	}
	mm := *owner.MattermostUserID
	dm, err := d.Store.GetWorkspaceChannel(ctx, platformstate.WorkspaceChannelScope{WorkspaceSlug: slug}, "coach-dm")
	if err != nil {
		return 0, nil, err
	}
	var channel any
	if dm != nil && dm.ArchivedAt == nil && dm.MattermostChannelID != nil && mmID.MatchString(*dm.MattermostChannelID) {
		channel = *dm.MattermostChannelID
	}
	if route == "user" && routeID != mm || route == "channel" && routeID != channel {
		return deny("route_not_owner_scoped")
	}
	now, id := d.millis(), scheduleID(gw, agent, job)
	grant := map[string]any{"purpose": "owner-automation-schedule", "agentId": agent, "jobId": job, "accountId": account, "routeKind": route, "routeId": routeID, "creatorMattermostUserId": mm}
	out := map[string]any{flag: true, "gatewayId": gw, "agentId": agent, "ownerUid": uid}
	if register {
		grant["registeredAt"], grant["version"] = now, 1
		err := d.Store.PutScheduleTicket(ctx, platformstate.GatewayTicket{UID: uid, GatewayID: gw, TicketID: id, ExpiresAt: now + 3650*86400000, Grant: grant})
		out["jobId"] = job
		return 200, out, err
	}
	if requester != "" && requester != mm {
		return deny("requester_not_owner")
	}
	if job != "" {
		ticket, err := d.Store.GetGatewayTicket(ctx, id)
		if err != nil {
			return 0, nil, err
		}
		if ticket == nil || ticket.ExpiresAt <= now {
			return deny("schedule_not_registered")
		}
		if ticket.GatewayID != gw || ticket.UID != uid {
			return deny("schedule_ledger_mismatch")
		}
		for key, value := range grant {
			if ticket.Grant[key] != value {
				return deny("schedule_ledger_mismatch")
			}
		}
	}
	out["slug"], out["ownerMattermostUserId"], out["coachChannelId"] = slug, mm, channel
	return 200, out, nil
}

func liveVM(ctx context.Context, s PlatformStateAPIStore, req VerifyVmApprovalInput) (map[string]any, error) {
	deny := func(reason string) (map[string]any, error) { return denied("authorized", reason), nil }
	slug := coachWorkspace(req.AgentID)
	if slug == "" {
		return deny("non_coach_agent")
	}
	if req.ExpectedAgentAccountID != slug+"-coach" {
		return deny("account_mismatch")
	}
	uid, gw := req.ExpectedOwnerUID, req.GatewayID
	root, err := s.GetGatewayRoot(ctx, gw)
	if err != nil {
		return nil, err
	}
	if root == nil || root.DesiredStatus != "running" || root.OwnerUID == nil || *root.OwnerUID != uid {
		return deny("vm_owner_mismatch")
	}
	ws, err := s.GetWorkspace(ctx, slug)
	if err != nil {
		return nil, err
	}
	if !activeOwner(ws, uid) {
		return deny("vm_owner_mismatch")
	}
	u, err := s.GetUser(ctx, uid)
	if err != nil {
		return nil, err
	}
	if !assignedOwner(u, gw, slug) {
		return deny("vm_owner_mismatch")
	}
	fleet, err := s.GetFleetRegistry(ctx, gw)
	if err != nil {
		return nil, err
	}
	instance := resolveRunningRuntimeInstanceID(fleet, req.PodUID)
	if instance == "" || instance != req.ExpectedComputerInstanceID {
		return deny("vm_instance_changed")
	}
	var mm any
	if u.MattermostUserID != nil && mmID.MatchString(*u.MattermostUserID) {
		mm = *u.MattermostUserID
	}
	if mm != nonEmpty(req.ExpectedOwnerMMUserID) {
		return deny("vm_owner_mismatch")
	}
	return map[string]any{"authorized": true, "gatewayId": gw, "ownerUid": uid, "computerInstanceId": instance, "agentAccountId": req.ExpectedAgentAccountID, "ownerMattermostUserId": mm}, nil
}
func (d PlatformStateAPIDeps) approval(ctx context.Context, b map[string]any, record bool) (int, map[string]any, error) {
	input, flag := "invalid_vm_reviewer_verification_input", "authorized"
	if record {
		input, flag = "invalid_vm_approval_record_input", "recorded"
	}
	invalid := func() (int, map[string]any, error) { return 400, map[string]any{"error": input}, nil }
	deny := func(reason string) (int, map[string]any, error) { return 200, denied(flag, reason), nil }
	req := VerifyVmApprovalInput{GatewayID: bodyString(b, "gatewayId"), AgentID: bodyString(b, "agentId"), ExpectedOwnerUID: bodyString(b, "expectedOwnerUid"), ExpectedAgentAccountID: bodyString(b, "expectedAgentAccountId"), ExpectedComputerInstanceID: bodyString(b, "expectedComputerInstanceId"), ExpectedOwnerMMUserID: bodyString(b, "expectedOwnerMattermostUserId"), PodUID: bodyString(b, "podUid"), ToolName: bodyString(b, "toolName"), ApprovalID: bodyString(b, "approvalId")}
	mm, exists := b["expectedOwnerMattermostUserId"]
	reviewer, ok := b["reviewer"].(map[string]any)
	if !validGatewayID(req.GatewayID) || req.AgentID == "" || !isSafeUID(req.ExpectedOwnerUID) || req.ExpectedAgentAccountID == "" || !validComputerInstRe.MatchString(req.ExpectedComputerInstanceID) || !optionalField(b, "podUid", uuidRe) || !exists || mm != nil && !mmID.MatchString(req.ExpectedOwnerMMUserID) || !ok {
		return invalid()
	}
	if _, exists := reviewer["userId"]; exists && bodyString(reviewer, "userId") == "" {
		return invalid()
	}
	if raw, exists := reviewer["channel"]; exists {
		channel, ok := raw.(map[string]any)
		if !ok {
			return invalid()
		}
		for _, key := range []string{"channel", "senderId", "accountId"} {
			if raw, exists := channel[key]; exists {
				if _, ok := raw.(string); !ok {
					return invalid()
				}
			}
		}
	}
	ttl := int64(300000)
	if record {
		if _, exists := b["approvalId"]; !exists {
			req.ApprovalID = randomPlatformID("approval-")
		}
		if raw, exists := b["ttlMs"]; exists {
			ttl = agentNumber(raw)
		}
		if ttl < 1000 || ttl > 900000 || !validApprovalIDRe.MatchString(req.ApprovalID) || req.ToolName != "computer" && req.ToolName != "browser" && req.ToolName != "nodes" || !optionalField(b, "requesterSenderId", validApprovalRequester) || !optionalField(b, "paramsHash", validParamsHashRe) {
			return invalid()
		}
	}
	result, err := liveVM(ctx, d.Store, req)
	if err != nil {
		return 0, nil, err
	}
	if result["authorized"] != true {
		return deny(bodyString(result, "reason"))
	}
	if user, exists := reviewer["userId"]; exists {
		if user != req.ExpectedOwnerUID {
			return deny("reviewer_not_owner")
		}
	} else if channel, ok := reviewer["channel"].(map[string]any); ok {
		if channel["channel"] != "mattermost" || channel["accountId"] != req.ExpectedAgentAccountID || req.ExpectedOwnerMMUserID == "" || channel["senderId"] != req.ExpectedOwnerMMUserID {
			return deny("reviewer_not_owner")
		}
	} else {
		return deny("reviewer_missing")
	}
	if !record {
		return 200, result, nil
	}
	grant := approvalFacts(req)
	grant["version"] = 1
	for _, key := range []string{"requesterSenderId", "paramsHash"} {
		if value, exists := b[key]; exists {
			grant[key] = value
		}
	}
	now := d.millis()
	t := platformstate.ControlTicket{TicketHash: approvalHash(req.ApprovalID), UID: req.ExpectedOwnerUID, GatewayID: req.GatewayID, CreatedAt: now, ExpiresAt: now + ttl, Grant: grant}
	err = d.Store.CreateControlTicket(ctx, t)
	var existsErr *platformstate.AlreadyExistsError
	var duplicate *platformstate.DuplicateRecordError
	if errors.As(err, &existsErr) || errors.As(err, &duplicate) {
		return 409, denied(flag, "approval_already_exists"), nil
	}
	return 201, map[string]any{"recorded": true, "approvalId": req.ApprovalID, "gatewayId": t.GatewayID, "ownerUid": t.UID, "computerInstanceId": req.ExpectedComputerInstanceID, "expiresAt": t.ExpiresAt}, err
}
func approvalFacts(req VerifyVmApprovalInput) map[string]any {
	return map[string]any{"purpose": "vm-computer-approval", "agentId": req.AgentID, "toolName": req.ToolName, "computerInstanceId": req.ExpectedComputerInstanceID, "agentAccountId": req.ExpectedAgentAccountID, "approvedByOwnerUid": req.ExpectedOwnerUID}
}
func consumeApproval(ctx context.Context, s PlatformStateAPIStore, req VerifyVmApprovalInput) (map[string]any, error) {
	deny := func(reason string) (map[string]any, error) { return denied("authorized", reason), nil }
	result, err := liveVM(ctx, s, req)
	if err != nil || result["authorized"] != true {
		return result, err
	}
	id := approvalHash(req.ApprovalID)
	ticket, err := s.GetControlTicket(ctx, id)
	if err != nil {
		return nil, err
	}
	if ticket == nil {
		return deny("approval_not_found")
	}
	if ticket.RedeemedAt != nil {
		return deny("approval_already_used")
	}
	if ticket.ExpiresAt <= req.NowMs {
		return deny("approval_expired")
	}
	grant := ticket.Grant
	if ticket.GatewayID != req.GatewayID || ticket.UID != req.ExpectedOwnerUID {
		return deny("approval_scope_mismatch")
	}
	for k, v := range approvalFacts(req) {
		if grant[k] != v {
			return deny("approval_scope_mismatch")
		}
	}
	for k, v := range map[string]string{"requesterSenderId": req.RequesterSenderID, "paramsHash": req.ParamsHash} {
		if raw, exists := grant[k]; exists && raw != v {
			return deny("approval_scope_mismatch")
		}
	}
	err = s.MarkControlTicketRedeemed(ctx, id, req.NowMs)
	var conflict *platformstate.FenceMismatchError
	if errors.As(err, &conflict) {
		return deny("approval_already_used")
	}
	return result, err
}
