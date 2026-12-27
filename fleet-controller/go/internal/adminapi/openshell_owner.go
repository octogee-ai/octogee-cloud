package adminapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/vmhealth"
)

const (
	openShellSessionDefaultTTLSeconds int64 = 8 * 3600
	openShellSessionMaxTTLSeconds     int64 = 24 * 3600
)

var openShellDigestImageRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]*@sha256:[a-f0-9]{64}$`)

type ownerOpenShellGateway struct {
	root       platformstate.GatewayRoot
	registry   *platformstate.FleetRegistryRecord
	cfg        *helm.OpenShellConfig
	requested  bool
	enabled    bool
	ready      bool
	supported  bool
	approvalMd string
}

type openShellRuleInput struct {
	Host     string   `json:"host"`
	Port     int      `json:"port"`
	Protocol string   `json:"protocol,omitempty"`
	Methods  []string `json:"methods"`
	Path     string   `json:"path"`
	Binaries []string `json:"binaries"`
}

func effectiveOpenShellApprovalMode(cfg *helm.OpenShellConfig) string {
	if cfg != nil && cfg.ApprovalMode == helm.OpenShellApprovalModeAlwaysAllow {
		return helm.OpenShellApprovalModeAlwaysAllow
	}
	return helm.OpenShellApprovalModeRestricted
}

func decodeStoredOpenShell(vmSpec map[string]any) (*helm.OpenShellConfig, error) {
	if vmSpec == nil {
		return nil, nil
	}
	raw, exists := vmSpec["openshell"]
	if !exists || raw == nil {
		return nil, nil
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	return helm.DecodeOpenShellConfigJSON(b)
}

func activeApprovedRules(cfg *helm.OpenShellConfig, nowMs int64) []helm.OpenShellApprovedRule {
	if cfg == nil || len(cfg.ApprovedRules) == 0 {
		return []helm.OpenShellApprovedRule{}
	}
	out := make([]helm.OpenShellApprovedRule, 0, len(cfg.ApprovedRules))
	for _, r := range cfg.ApprovedRules {
		if r.Scope == "session" && r.ExpiresAtMs > 0 && r.ExpiresAtMs <= nowMs {
			continue
		}
		out = append(out, r)
	}
	return out
}

func cloneVMSpec(vmSpec map[string]any) map[string]any {
	out := make(map[string]any, len(vmSpec)+1)
	for k, v := range vmSpec {
		out[k] = v
	}
	return out
}

func stripApprovedPolicies(policy *helm.OpenShellPolicyConfig) *helm.OpenShellPolicyConfig {
	if policy == nil {
		return nil
	}
	var baseline []helm.OpenShellNetworkPolicy
	for _, np := range policy.NetworkPolicies {
		if strings.HasPrefix(np.Key, "approved_") {
			continue
		}
		baseline = append(baseline, np)
	}
	if policy.LandlockMode == "" && len(policy.ReadOnlyPaths) == 0 && len(policy.ReadWritePaths) == 0 && len(baseline) == 0 {
		return nil
	}
	return &helm.OpenShellPolicyConfig{
		LandlockMode:    policy.LandlockMode,
		ReadOnlyPaths:   append([]string(nil), policy.ReadOnlyPaths...),
		ReadWritePaths:  append([]string(nil), policy.ReadWritePaths...),
		NetworkPolicies: baseline,
	}
}

func encodeOpenShellToMap(cfg *helm.OpenShellConfig) (map[string]any, error) {
	b, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func resolveOwnerIsolatedGateway(ctx context.Context, deps *ServerDeps, tx *platformstate.Store, uid string, targetGatewayID string, nowMs int64) (ownerOpenShellGateway, error) {
	assignments, err := tx.Gateways.ListAssignmentsForUID(ctx, uid)
	if err != nil {
		return ownerOpenShellGateway{}, err
	}
	for _, as := range assignments {
		if as.State != "serving" {
			continue
		}
		if targetGatewayID != "" && as.GatewayID != targetGatewayID {
			continue
		}
		root, err := tx.Gateways.GetRoot(ctx, as.GatewayID)
		if err != nil {
			return ownerOpenShellGateway{}, err
		}
		if root == nil || root.GatewayClass != "isolated" {
			continue
		}
		if root.OwnerUID == nil || *root.OwnerUID != uid {
			continue
		}
		rt, err := tx.FleetRegistry.Get(ctx, root.GatewayID)
		if err != nil {
			return ownerOpenShellGateway{}, err
		}
		if rt == nil {
			continue
		}
		cfg, err := decodeStoredOpenShell(rt.VMSpec)
		if err != nil {
			return ownerOpenShellGateway{}, err
		}
		requested := cfg != nil && (cfg.Enabled == nil || *cfg.Enabled)
		st := ownerOpenShellGateway{root: *root, registry: rt, cfg: cfg, requested: requested, approvalMd: effectiveOpenShellApprovalMode(cfg)}
		if root.DesiredStatus != "running" || rt.Lifecycle != "serving" || rt.VM["status"] != "RUNNING" ||
			deps.ResolveOwnerOpenShell == nil {
			return st, nil
		}
		// Include operator defaults and overrides in the comparison. A saved
		// owner setting alone cannot attest to the policy applied by the guest.
		desired, allowed := deps.ResolveOwnerOpenShell(root.GatewayID, rt.VMSpec, nowMs)
		if !allowed || !openShellDigestImageRe.MatchString(openShellDefaultImage(deps, desired)) {
			return st, nil
		}
		if desired != nil {
			st.requested = true
			st.cfg = desired
			st.approvalMd = effectiveOpenShellApprovalMode(desired)
		}
		bundle, _, err := tx.Gateways.GetVMRuntime(ctx, root.GatewayID)
		if err != nil {
			return ownerOpenShellGateway{}, err
		}
		available, ready := vmhealth.OpenShellObserved(rt, bundle, nowMs)
		st.supported = available
		st.ready = available && ready && (bundle["openshell"] != nil) == st.requested
		if st.ready && st.requested {
			st.ready = desired != nil && helm.CanonicalFingerprint(desired) == helm.CanonicalFingerprint(bundle["openshell"])
		}
		st.enabled = st.requested && st.ready
		return st, nil
	}
	return ownerOpenShellGateway{
		supported:  false,
		approvalMd: helm.OpenShellApprovalModeRestricted,
	}, nil
}

func openShellDefaultImage(deps *ServerDeps, existing *helm.OpenShellConfig) string {
	for _, candidate := range []string{
		existingOpenShellImage(existing),
		strings.TrimSpace(deps.OpenShellDefaultImage),
	} {
		if candidate != "" {
			return candidate
		}
	}
	return ""
}

type openShellConfigPutRequest struct {
	Enabled      *bool  `json:"enabled"`
	ApprovalMode string `json:"approvalMode"`
	RemoveRuleID string `json:"removeRuleId"`
}

func decodeOpenShellConfigPutRequest(rawBody map[string]any) (openShellConfigPutRequest, error) {
	bodyBytes, err := json.Marshal(rawBody)
	if err != nil {
		return openShellConfigPutRequest{}, err
	}
	var req openShellConfigPutRequest
	dec := json.NewDecoder(strings.NewReader(string(bodyBytes)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return openShellConfigPutRequest{}, err
	}
	return req, nil
}

func disableOpenShellConfig(existing *helm.OpenShellConfig, nowMs int64) helm.OpenShellConfig {
	if existing == nil {
		return helm.OpenShellConfig{Enabled: ptrBool(false)}
	}
	candidate := *existing
	candidate.Enabled = ptrBool(false)
	candidate.ApprovalMode = helm.OpenShellApprovalModeRestricted
	candidate.Policy = stripApprovedPolicies(candidate.Policy)
	candidate.ApprovedRules = activeApprovedRules(existing, nowMs)
	return candidate
}

func existingOpenShellImage(cfg *helm.OpenShellConfig) string {
	if cfg == nil {
		return ""
	}
	return strings.TrimSpace(cfg.Image)
}

func writeOpenShellStatus(w http.ResponseWriter, st ownerOpenShellGateway, nowMs int64) {
	writeJSON(w, http.StatusOK, map[string]any{
		"supported":        st.supported,
		"requestedEnabled": st.requested,
		"ready":            st.ready,
		"gatewayId":        st.root.GatewayID,
		"enabled":          st.enabled,
		"approvalMode":     st.approvalMd,
		"rules":            activeApprovedRules(st.cfg, nowMs),
	})
}

func writeOpenShellTxError(w http.ResponseWriter, deps *ServerDeps, label string, err error) {
	var fence *platformstate.FenceMismatchError
	if errors.As(err, &fence) {
		writeClientError(w, http.StatusConflict, "conflict", "concurrent configuration update; please retry")
		return
	}
	if deps.Log != nil {
		deps.Log(label + ": " + err.Error())
	}
	writeClientError(w, http.StatusInternalServerError, errInternalError, "internal server error")
}

func handleOwnerOpenShellStatus(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if deps.Store == nil {
			writeClientError(w, http.StatusServiceUnavailable, "unavailable", "store is not configured")
			return
		}
		actor, ok := ActorFromRequest(r)
		if !ok || actor.UID == "" {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthenticated"})
			return
		}
		nowMs := deps.Now().UnixMilli()
		var st ownerOpenShellGateway
		err := deps.Store.Transaction(r.Context(), platformstate.TransactionOptions{ReadOnly: true, Label: "owner.openshell.status"}, func(tx *platformstate.Store) error {
			var txErr error
			st, txErr = resolveOwnerIsolatedGateway(r.Context(), deps, tx, actor.UID, "", nowMs)
			return txErr
		})
		if err != nil {
			writeOpenShellTxError(w, deps, "owner.openshell.status", err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeOpenShellStatus(w, st, nowMs)
	}
}

func handleOwnerOpenShellConfigPut(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if deps.Store == nil {
			writeClientError(w, http.StatusServiceUnavailable, "unavailable", "store is not configured")
			return
		}
		actor, ok := ActorFromRequest(r)
		if !ok || actor.UID == "" {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthenticated"})
			return
		}
		rawBody, err := decodeJSONObjectBody(r)
		if err != nil {
			writeClientError(w, http.StatusBadRequest, errInvalidRequest, err.Error())
			return
		}
		req, err := decodeOpenShellConfigPutRequest(rawBody)
		if err != nil {
			writeClientError(w, http.StatusBadRequest, errInvalidRequest, err.Error())
			return
		}
		approvalMode := strings.TrimSpace(req.ApprovalMode)
		if approvalMode != "" &&
			approvalMode != helm.OpenShellApprovalModeRestricted &&
			approvalMode != helm.OpenShellApprovalModeAlwaysAllow {
			writeClientError(w, http.StatusBadRequest, errInvalidRequest, "approvalMode must be \"restricted\" or \"always-allow\"")
			return
		}
		nowMs := deps.Now().UnixMilli()
		var outState ownerOpenShellGateway
		var statusErrCode string
		var statusErrMsg string
		var statusHTTP int
		err = deps.Store.Transaction(r.Context(), platformstate.TransactionOptions{Label: "owner.openshell.config"}, func(tx *platformstate.Store) error {
			st, txErr := resolveOwnerIsolatedGateway(r.Context(), deps, tx, actor.UID, "", nowMs)
			if txErr != nil {
				return txErr
			}
			if st.registry == nil {
				statusHTTP = http.StatusConflict
				statusErrCode = "isolated-gateway-required"
				statusErrMsg = "OpenShell is only available on an active isolated Builder gateway"
				return nil
			}
			nextVMSpec := cloneVMSpec(st.registry.VMSpec)
			fence := &platformstate.FleetRegistryFence{Revision: st.registry.Revision}
			if req.Enabled != nil && !*req.Enabled {
				if st.cfg == nil {
					nextVMSpec["openshell"] = map[string]any{"enabled": false}
					if patchErr := tx.FleetRegistry.Patch(r.Context(), st.root.GatewayID, map[string]any{"vmSpec": nextVMSpec}, fence); patchErr != nil {
						return patchErr
					}
					outState = ownerOpenShellGateway{
						root:       st.root,
						registry:   st.registry,
						cfg:        &helm.OpenShellConfig{Enabled: ptrBool(false)},
						enabled:    false,
						supported:  st.supported,
						approvalMd: helm.OpenShellApprovalModeRestricted,
					}
					return nil
				}
				candidate := disableOpenShellConfig(st.cfg, nowMs)
				encoded, encErr := encodeOpenShellToMap(&candidate)
				if encErr != nil {
					return encErr
				}
				nextVMSpec["openshell"] = encoded
				if patchErr := tx.FleetRegistry.Patch(r.Context(), st.root.GatewayID, map[string]any{"vmSpec": nextVMSpec}, fence); patchErr != nil {
					return patchErr
				}
				outState = ownerOpenShellGateway{
					root:       st.root,
					registry:   st.registry,
					cfg:        &candidate,
					enabled:    false,
					supported:  st.supported,
					approvalMd: effectiveOpenShellApprovalMode(&candidate),
				}
				return nil
			}

			wantEnabled := st.requested || (req.Enabled != nil && *req.Enabled)
			if !wantEnabled {
				if approvalMode != "" || strings.TrimSpace(req.RemoveRuleID) != "" {
					statusHTTP = http.StatusConflict
					statusErrCode = "openshell-disabled"
					statusErrMsg = "OpenShell must be enabled before updating approvalMode or rules"
					return nil
				}
				outState = st
				return nil
			}

			if !st.supported && (req.Enabled != nil || approvalMode == helm.OpenShellApprovalModeAlwaysAllow) {
				statusHTTP = http.StatusConflict
				statusErrCode = "openshell-unavailable"
				statusErrMsg = "OpenShell requires an eligible Builder with a fresh host readiness report"
				return nil
			}
			var candidate helm.OpenShellConfig
			if st.cfg != nil {
				candidate = *st.cfg
			}
			candidate.Policy = stripApprovedPolicies(candidate.Policy)
			candidate.ApprovedRules = activeApprovedRules(st.cfg, nowMs)
			if req.RemoveRuleID != "" {
				removeID := strings.TrimSpace(req.RemoveRuleID)
				filtered := make([]helm.OpenShellApprovedRule, 0, len(candidate.ApprovedRules))
				for _, rule := range candidate.ApprovedRules {
					if rule.ID != removeID {
						filtered = append(filtered, rule)
					}
				}
				candidate.ApprovedRules = filtered
			}
			if approvalMode != "" {
				candidate.ApprovalMode = approvalMode
			}
			candidate.Enabled = ptrBool(true)
			if candidate.Backend == "" {
				candidate.Backend = helm.OpenShellBackend
			}
			img := openShellDefaultImage(deps, st.cfg)
			if img == "" || !openShellDigestImageRe.MatchString(img) {
				statusHTTP = http.StatusConflict
				statusErrCode = "openshell-image-unconfigured"
				statusErrMsg = "a digest-pinned OpenShell sandbox image is not configured"
				return nil
			}
			candidate.Image = img
			if candidate.Gateway == "" && candidate.GatewayEndpoint == "" {
				candidate.Gateway = helm.OpenShellLocalGateway
				candidate.GatewayEndpoint = helm.OpenShellLocalEndpoint
			}
			if _, normErr := helm.NormalizeOpenShellConfigAt(&candidate, nowMs); normErr != nil {
				statusHTTP = http.StatusBadRequest
				statusErrCode = errInvalidRequest
				statusErrMsg = normErr.Error()
				return nil
			}
			encoded, encErr := encodeOpenShellToMap(&candidate)
			if encErr != nil {
				return encErr
			}
			nextVMSpec["openshell"] = encoded
			if patchErr := tx.FleetRegistry.Patch(r.Context(), st.root.GatewayID, map[string]any{"vmSpec": nextVMSpec}, fence); patchErr != nil {
				return patchErr
			}
			outState = ownerOpenShellGateway{
				root:       st.root,
				registry:   st.registry,
				cfg:        &candidate,
				requested:  wantEnabled,
				supported:  st.supported,
				approvalMd: effectiveOpenShellApprovalMode(&candidate),
			}
			return nil
		})
		if err != nil {
			writeOpenShellTxError(w, deps, "owner.openshell.config", err)
			return
		}
		if statusHTTP != 0 {
			writeClientError(w, statusHTTP, statusErrCode, statusErrMsg)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeOpenShellStatus(w, outState, nowMs)
	}
}

func upsertApprovedRule(existing []helm.OpenShellApprovedRule, next helm.OpenShellApprovedRule) (rules []helm.OpenShellApprovedRule, applied helm.OpenShellApprovedRule, conflict bool) {
	for i := range existing {
		if existing[i].ID == next.ID {
			if !helm.SameOpenShellApprovedRuleSpec(existing[i], next) {
				return nil, helm.OpenShellApprovedRule{}, true
			}
			return existing, existing[i], false
		}
	}
	return append(existing, next), next, false
}

func upsertAutoApplyRule(existing []helm.OpenShellApprovedRule, next helm.OpenShellApprovedRule) (rules []helm.OpenShellApprovedRule, duplicate bool, conflict bool) {
	for i := range existing {
		if existing[i].ID == next.ID {
			if !helm.SameOpenShellApprovedRuleSpec(existing[i], next) {
				return nil, false, true
			}
			return existing, true, false
		}
	}
	for i := range existing {
		if helm.SameOpenShellApprovedRuleSpec(existing[i], next) {
			return existing, true, false
		}
	}
	return append(existing, next), false, false
}

func isHardCeilingError(err error) bool {
	return err != nil && strings.Contains(err.Error(), "approvalBypassDenied")
}

func handleOwnerOpenShellRulesPost(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if deps.Store == nil {
			writeClientError(w, http.StatusServiceUnavailable, "unavailable", "store is not configured")
			return
		}
		actor, ok := ActorFromRequest(r)
		if !ok || actor.UID == "" {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthenticated"})
			return
		}
		rawBody, err := decodeJSONObjectBody(r)
		if err != nil {
			writeClientError(w, http.StatusBadRequest, errInvalidRequest, err.Error())
			return
		}
		bodyBytes, _ := json.Marshal(rawBody)
		var req struct {
			ApprovalID string             `json:"approvalId"`
			Scope      string             `json:"scope"`
			Rule       openShellRuleInput `json:"rule"`
			TTLSeconds int64              `json:"ttlSeconds"`
		}
		dec := json.NewDecoder(strings.NewReader(string(bodyBytes)))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			writeClientError(w, http.StatusBadRequest, errInvalidRequest, err.Error())
			return
		}
		idemKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
		approvalID := strings.TrimSpace(req.ApprovalID)
		if approvalID == "" {
			approvalID = idemKey
		} else if idemKey != "" && idemKey != approvalID {
			writeClientError(w, http.StatusBadRequest, errInvalidRequest, "Idempotency-Key must match approvalId")
			return
		}
		if approvalID == "" {
			writeClientError(w, http.StatusBadRequest, errInvalidRequest, "approvalId is required")
			return
		}
		reqScope := strings.TrimSpace(req.Scope)
		if reqScope != "session" && reqScope != "gateway" && reqScope != helm.OpenShellApprovalModeAlwaysAllow {
			writeClientError(w, http.StatusBadRequest, errInvalidRequest, "scope must be \"session\", \"gateway\", or \"always-allow\"")
			return
		}
		if req.TTLSeconds < 0 {
			writeClientError(w, http.StatusBadRequest, errInvalidRequest, "ttlSeconds must be non-negative")
			return
		}
		nowMs := deps.Now().UnixMilli()
		ruleScope := reqScope
		var expiresAtMs int64
		switch reqScope {
		case "session":
			ttl := req.TTLSeconds
			if ttl == 0 {
				ttl = openShellSessionDefaultTTLSeconds
			} else if ttl > openShellSessionMaxTTLSeconds {
				ttl = openShellSessionMaxTTLSeconds
			}
			expiresAtMs = nowMs + ttl*1000
		case helm.OpenShellApprovalModeAlwaysAllow:
			ruleScope = "gateway"
		}
		validatedRule, err := helm.ValidateOpenShellApprovedRule(helm.OpenShellApprovedRule{
			ID:           approvalID,
			Scope:        ruleScope,
			Host:         req.Rule.Host,
			Port:         req.Rule.Port,
			Protocol:     req.Rule.Protocol,
			Methods:      req.Rule.Methods,
			Path:         req.Rule.Path,
			Binaries:     req.Rule.Binaries,
			ExpiresAtMs:  expiresAtMs,
			ApprovedAtMs: nowMs,
		})
		if err != nil {
			code := errInvalidRequest
			if isHardCeilingError(err) {
				code = "approvalBypassDenied"
			}
			writeClientError(w, http.StatusBadRequest, code, err.Error())
			return
		}

		var respBody map[string]any
		var statusHTTP int
		var statusErrCode string
		var statusErrMsg string
		err = deps.Store.Transaction(r.Context(), platformstate.TransactionOptions{Label: "owner.openshell.rules"}, func(tx *platformstate.Store) error {
			st, txErr := resolveOwnerIsolatedGateway(r.Context(), deps, tx, actor.UID, "", nowMs)
			if txErr != nil {
				return txErr
			}
			if st.registry == nil {
				statusHTTP = http.StatusConflict
				statusErrCode = "isolated-gateway-required"
				statusErrMsg = "OpenShell is only available on an active isolated Builder gateway"
				return nil
			}
			if !st.requested || st.cfg == nil {
				statusHTTP = http.StatusConflict
				statusErrCode = "openshell-disabled"
				statusErrMsg = "OpenShell is disabled on this isolated gateway"
				return nil
			}
			if !st.enabled {
				statusHTTP = http.StatusConflict
				statusErrCode = "openshell-unavailable"
				statusErrMsg = "OpenShell has not applied the current configuration"
				return nil
			}
			nextRules, appliedRule, conflict := upsertApprovedRule(activeApprovedRules(st.cfg, nowMs), validatedRule)
			if conflict {
				statusHTTP = http.StatusConflict
				statusErrCode = "idempotency_conflict"
				statusErrMsg = "approvalId already exists with a different rule specification"
				return nil
			}
			candidate := *st.cfg
			candidate.Enabled = ptrBool(true)
			candidate.Policy = stripApprovedPolicies(candidate.Policy)
			candidate.ApprovedRules = nextRules
			if reqScope == helm.OpenShellApprovalModeAlwaysAllow {
				candidate.ApprovalMode = helm.OpenShellApprovalModeAlwaysAllow
			}
			normalized, normErr := helm.NormalizeOpenShellConfigAt(&candidate, nowMs)
			if normErr != nil {
				statusHTTP = http.StatusBadRequest
				statusErrCode = errInvalidRequest
				statusErrMsg = normErr.Error()
				return nil
			}
			encoded, encErr := encodeOpenShellToMap(&candidate)
			if encErr != nil {
				return encErr
			}
			nextVMSpec := cloneVMSpec(st.registry.VMSpec)
			nextVMSpec["openshell"] = encoded
			if patchErr := tx.FleetRegistry.Patch(r.Context(), st.root.GatewayID, map[string]any{"vmSpec": nextVMSpec}, &platformstate.FleetRegistryFence{Revision: st.registry.Revision}); patchErr != nil {
				return patchErr
			}
			var policyFP string
			if normalized.Policy != nil {
				policyFP = helm.CanonicalFingerprint(normalized.Policy)
			}
			respBody = map[string]any{
				"appliedScope":      reqScope,
				"approvalMode":      effectiveOpenShellApprovalMode(&candidate),
				"gatewayId":         st.root.GatewayID,
				"policyFingerprint": policyFP,
				"rule":              appliedRule,
			}
			return nil
		})
		if err != nil {
			writeOpenShellTxError(w, deps, "owner.openshell.rules", err)
			return
		}
		if statusHTTP != 0 {
			writeClientError(w, statusHTTP, statusErrCode, statusErrMsg)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, respBody)
	}
}

func handleAgentOpenShellAutoApply(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if deps.Store == nil {
			writeClientError(w, http.StatusServiceUnavailable, "unavailable", "store is not configured")
			return
		}
		rawBody, err := decodeJSONObjectBody(r)
		if err != nil {
			writeClientError(w, http.StatusBadRequest, errInvalidRequest, err.Error())
			return
		}
		bodyBytes, _ := json.Marshal(rawBody)
		var req struct {
			UID       string             `json:"uid"`
			GatewayID string             `json:"gatewayId"`
			RuleID    string             `json:"ruleId"`
			Rule      openShellRuleInput `json:"rule"`
		}
		dec := json.NewDecoder(strings.NewReader(string(bodyBytes)))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			writeClientError(w, http.StatusBadRequest, errInvalidRequest, err.Error())
			return
		}
		req.UID = strings.TrimSpace(req.UID)
		req.GatewayID = strings.TrimSpace(req.GatewayID)
		req.RuleID = strings.TrimSpace(req.RuleID)
		if req.UID == "" || req.GatewayID == "" || req.RuleID == "" {
			writeClientError(w, http.StatusBadRequest, errInvalidRequest, "uid, gatewayId, and ruleId are required")
			return
		}
		nowMs := deps.Now().UnixMilli()
		var statusHTTP int
		var respBody map[string]any
		err = deps.Store.Transaction(r.Context(), platformstate.TransactionOptions{Label: "owner.openshell.auto-apply"}, func(tx *platformstate.Store) error {
			root, rootErr := tx.Gateways.GetRoot(r.Context(), req.GatewayID)
			if rootErr != nil {
				return rootErr
			}
			if root == nil || root.GatewayClass != "isolated" || root.OwnerUID == nil || *root.OwnerUID != req.UID {
				statusHTTP = http.StatusForbidden
				respBody = map[string]any{"autoApproved": false, "reason": "gateway-ownership-denied"}
				return nil
			}
			st, txErr := resolveOwnerIsolatedGateway(r.Context(), deps, tx, req.UID, req.GatewayID, nowMs)
			if txErr != nil {
				return txErr
			}
			if !st.supported || !st.enabled || st.cfg == nil || st.approvalMd != helm.OpenShellApprovalModeAlwaysAllow {
				statusHTTP = http.StatusConflict
				respBody = map[string]any{"autoApproved": false, "reason": "manual-approval-required"}
				return nil
			}
			validatedRule, valErr := helm.ValidateOpenShellApprovedRule(helm.OpenShellApprovedRule{
				ID:           req.RuleID,
				Scope:        "gateway",
				Host:         req.Rule.Host,
				Port:         req.Rule.Port,
				Protocol:     req.Rule.Protocol,
				Methods:      req.Rule.Methods,
				Path:         req.Rule.Path,
				Binaries:     req.Rule.Binaries,
				ExpiresAtMs:  0,
				ApprovedAtMs: nowMs,
			})
			if valErr != nil {
				statusHTTP = http.StatusBadRequest
				code := errInvalidRequest
				if isHardCeilingError(valErr) {
					code = "approvalBypassDenied"
				}
				respBody = map[string]any{"autoApproved": false, "error": code, "message": valErr.Error()}
				return nil
			}
			nextRules, duplicate, conflict := upsertAutoApplyRule(activeApprovedRules(st.cfg, nowMs), validatedRule)
			if conflict {
				statusHTTP = http.StatusConflict
				respBody = map[string]any{
					"autoApproved": false,
					"error":        "idempotency_conflict",
					"message":      "ruleId already exists with a different rule specification",
				}
				return nil
			}
			if duplicate {
				statusHTTP = http.StatusOK
				respBody = map[string]any{
					"autoApproved": true,
					"appliedScope": "gateway",
					"gatewayId":    st.root.GatewayID,
				}
				return nil
			}
			candidate := *st.cfg
			candidate.Enabled = ptrBool(true)
			candidate.Policy = stripApprovedPolicies(candidate.Policy)
			candidate.ApprovedRules = nextRules
			if _, normErr := helm.NormalizeOpenShellConfigAt(&candidate, nowMs); normErr != nil {
				statusHTTP = http.StatusBadRequest
				respBody = map[string]any{"autoApproved": false, "error": errInvalidRequest, "message": normErr.Error()}
				return nil
			}
			encoded, encErr := encodeOpenShellToMap(&candidate)
			if encErr != nil {
				return encErr
			}
			nextVMSpec := cloneVMSpec(st.registry.VMSpec)
			nextVMSpec["openshell"] = encoded
			if patchErr := tx.FleetRegistry.Patch(r.Context(), st.root.GatewayID, map[string]any{"vmSpec": nextVMSpec}, &platformstate.FleetRegistryFence{Revision: st.registry.Revision}); patchErr != nil {
				return patchErr
			}
			statusHTTP = http.StatusOK
			respBody = map[string]any{
				"autoApproved": true,
				"appliedScope": "gateway",
				"gatewayId":    st.root.GatewayID,
			}
			return nil
		})
		if err != nil {
			writeOpenShellTxError(w, deps, "owner.openshell.auto-apply", err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, statusHTTP, respBody)
	}
}

func ptrBool(v bool) *bool {
	return &v
}
