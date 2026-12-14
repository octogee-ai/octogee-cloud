package adminapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/leader"
)

type ResolvedAccountMetadata struct {
	DisplayName  *string        `json:"displayName"`
	AgentName    *string        `json:"agentName"`
	SizingKey    *string        `json:"sizingKey"`
	Entitlements map[string]any `json:"entitlements"`
	PlanInputs   map[string]any `json:"planInputs"`
	Email        *string        `json:"email"`
	UpdatedAt    int64          `json:"updatedAt"`
	UpdatedBy    string         `json:"updatedBy"`
}

type ResolvedUserAccountStore struct {
	mu      sync.RWMutex
	entries map[string]ResolvedAccountMetadata
}

func NewResolvedUserAccountStore() *ResolvedUserAccountStore {
	return &ResolvedUserAccountStore{
		entries: map[string]ResolvedAccountMetadata{},
	}
}

func (s *ResolvedUserAccountStore) Get(uid string) (ResolvedAccountMetadata, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	m, ok := s.entries[uid]
	return m, ok
}

func (s *ResolvedUserAccountStore) Set(uid string, meta ResolvedAccountMetadata) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries[uid] = meta
}

func handleHealthz(leaderStatus func() leader.Status) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		if leaderStatus == nil {
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "service": "glm-controller"})
			return
		}
		st := leaderStatus()
		role := "standby"
		if st.IsLeader {
			role = "leader"
		}
		var holder any
		if st.HolderIdentity != "" {
			holder = st.HolderIdentity
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":      true,
			"service": "glm-controller",
			"role":    role,
			"leader":  holder,
		})
	}
}

func handleMetrics(metrics *MetricsRegistry) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		w.WriteHeader(http.StatusOK)
		if metrics != nil {
			_, _ = w.Write([]byte(metrics.Render()))
		}
	}
}

func withLeaderHeaders(leaderStatus func() leader.Status, next http.Handler) http.Handler {
	if leaderStatus == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		st := leaderStatus()
		role := "standby"
		if st.IsLeader {
			role = "leader"
		}
		w.Header().Set("X-Fleet-Controller-Role", role)
		if st.HolderIdentity != "" {
			w.Header().Set("X-Fleet-Controller-Leader", st.HolderIdentity)
		}
		next.ServeHTTP(w, r)
	})
}

func handleGetUserDeletion(store *platformstate.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		uid := r.PathValue("uid")
		deletionID := r.PathValue("deletionId")
		w.Header().Set("Cache-Control", "no-store")
		if store == nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "deletion_not_found"})
			return
		}
		job, err := store.Jobs.GetDeletion(r.Context(), deletionID)
		if err != nil {
			writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			return
		}
		if job == nil || job.ReceiptFor(uid) == "" {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "deletion_not_found"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"deletionId": deletionID, "status": job.ReceiptFor(uid)})
	}
}

func handleGetUserAccount(store *platformstate.Store, metaStore *ResolvedUserAccountStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		uid := strings.TrimSpace(r.PathValue("uid"))
		if uid == "" {
			writeClientError(w, http.StatusBadRequest, errInvalidRequest, "uid is required")
			return
		}
		rec, err := store.Users.Get(r.Context(), uid)
		if err != nil {
			writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			return
		}
		acc, err := store.UserAccounts.Get(r.Context(), uid)
		if err != nil {
			writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			return
		}
		if rec == nil && acc == nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "user_not_found", "uid": uid})
			return
		}
		var meta *ResolvedAccountMetadata
		if metaStore != nil {
			if m, ok := metaStore.Get(uid); ok {
				meta = &m
			}
		}
		var slug any
		if rec != nil && rec.Slug != nil {
			slug = *rec.Slug
		} else if acc != nil && acc.Name != "" {
			slug = acc.Name
		}
		var email any
		if acc != nil && acc.Email != "" {
			email = acc.Email
		} else if meta != nil && meta.Email != nil {
			email = *meta.Email
		}
		var role any
		if rec != nil && rec.Role != nil {
			role = *rec.Role
		}
		var displayName, agentName, sizingKey, entitlements, planInputs any
		if meta != nil {
			if meta.DisplayName != nil {
				displayName = *meta.DisplayName
			}
			if meta.AgentName != nil {
				agentName = *meta.AgentName
			}
			if meta.SizingKey != nil {
				sizingKey = *meta.SizingKey
			}
			if meta.Entitlements != nil {
				entitlements = meta.Entitlements
			}
			if meta.PlanInputs != nil {
				planInputs = meta.PlanInputs
			}
		} else if rec != nil && rec.DisplayName != nil {
			displayName = *rec.DisplayName
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"uid":          uid,
			"slug":         slug,
			"email":        email,
			"displayName":  displayName,
			"agentName":    agentName,
			"role":         role,
			"sizingKey":    sizingKey,
			"entitlements": entitlements,
			"planInputs":   planInputs,
			"admitted":     rec != nil && rec.Admitted,
		})
	}
}

func handlePutUserAccount(deps *ServerDeps) http.HandlerFunc {
	store, metaStore, now := deps.Store, deps.AccountMeta, deps.Now
	if now == nil {
		now = time.Now
	}
	return func(w http.ResponseWriter, r *http.Request) {
		uid := strings.TrimSpace(r.PathValue("uid"))
		if uid == "" {
			writeClientError(w, http.StatusBadRequest, errInvalidRequest, "uid is required")
			return
		}
		body, err := decodeJSONObjectBody(r)
		if err != nil {
			writeClientError(w, http.StatusBadRequest, errInvalidRequest, err.Error())
			return
		}
		if len(body) == 0 {
			writeClientError(w, http.StatusBadRequest, errInvalidRequest, "at least one account field must be provided")
			return
		}

		var slugVal string
		hasSlug := false
		if raw, exists := body["slug"]; exists {
			s, ok := raw.(string)
			if !ok || !isValidSlug(s) {
				writeClientError(w, http.StatusBadRequest, errInvalidRequest, "invalid slug")
				return
			}
			slugVal = s
			hasSlug = true
		}

		var emailVal string
		hasEmail := false
		if raw, exists := body["email"]; exists {
			s, ok := raw.(string)
			trimmed := strings.TrimSpace(s)
			if !ok || !isValidEmailAddress(trimmed) {
				writeClientError(w, http.StatusBadRequest, errInvalidRequest, "invalid email address")
				return
			}
			emailVal = strings.ToLower(trimmed)
			hasEmail = true
		}

		var roleVal string
		hasRole := false
		if raw, exists := body["role"]; exists {
			s, ok := raw.(string)
			if !ok || (s != "user" && s != "admin") {
				writeClientError(w, http.StatusBadRequest, errInvalidRequest, `role must be "user" or "admin"`)
				return
			}
			roleVal = s
			hasRole = true
		}

		admit := false
		var persona map[string]any
		if rawAdmit, exists := body["admit"]; exists {
			b, ok := rawAdmit.(bool)
			if !ok || !b || !hasSlug {
				writeClientError(w, http.StatusBadRequest, errInvalidRequest, "explicit admission requires admit=true and a slug")
				return
			}
			admit = true
			if p, hasP := body["persona"]; hasP && p != nil {
				pm, ok := p.(map[string]any)
				if !ok {
					writeClientError(w, http.StatusBadRequest, errInvalidRequest, "persona must be a JSON object or null")
					return
				}
				persona = pm
			}
		}

		actorUID := "admin"
		if actor, ok := ActorFromRequest(r); ok && actor.UID != "" {
			actorUID = actor.UID
		}
		atMs := now().UnixMilli()

		var created bool
		var deferredRole string
		err = store.Transaction(r.Context(), platformstate.TransactionOptions{Label: "admin.users.account.upsert"}, func(tx *platformstate.Store) error {
			existingRec, getErr := tx.Users.Get(r.Context(), uid)
			if getErr != nil {
				return getErr
			}
			existingAcc, accErr := tx.UserAccounts.Get(r.Context(), uid)
			if accErr != nil {
				return accErr
			}

			created = existingRec == nil && existingAcc == nil
			if admit {
				// Product reserves the workspace before asking Fleet to admit
				// the account. Verify that binding even on an idempotent retry.
				ws, err := tx.Workspaces.Get(r.Context(), slugVal)
				if err != nil {
					return err
				}
				if ws == nil || ws.OwnerUID != uid || existingRec != nil && existingRec.Slug != nil && *existingRec.Slug != slugVal {
					return &HTTPRefusalError{Status: 409, Body: map[string]any{"error": "conflict", "field": "slug", "message": "workspace reservation does not match this user and slug"}}
				}
				if existingRec != nil && !existingRec.Admitted && existingRec.Provisioning.Status != "" {
					return &HTTPRefusalError{Status: 409, Body: map[string]any{"error": "conflict", "field": "slug", "message": "existing user provisioning state conflicts with admission"}}
				}
				// Provisioning reads user_accounts. A retry can omit the email
				// only if a durable account already exists.
				if existingAcc == nil && !hasEmail {
					return &HTTPRefusalError{Status: http.StatusBadRequest, Body: map[string]any{"error": errInvalidRequest, "message": "email is required to create the account for admission"}}
				}
			}
			if admit && (existingRec == nil || !existingRec.Admitted) {
				var cell *string
				if existingRec != nil {
					cell = existingRec.AgentStoreShardID
				}
				if cell == nil && deps.SelectAdmissionCell != nil {
					var err error
					cell, err = deps.SelectAdmissionCell(r.Context(), tx)
					if err != nil {
						return err
					}
				}
				if err := tx.Users.Admit(r.Context(), uid, platformstate.AdmitUserInput{
					Slug: slugVal, Persona: persona, CreatedAt: atMs, ProvisioningStartedAt: atMs, AgentStoreShardID: cell,
				}); err != nil {
					return err
				}
			} else if existingRec == nil {
				if err := tx.Users.Create(r.Context(), platformstate.NewUserRecord{
					UID:       uid,
					CreatedAt: atMs,
				}); err != nil {
					return err
				}
				if hasSlug {
					if err := tx.Users.Patch(r.Context(), uid, map[string]any{"slug": slugVal}, nil); err != nil {
						return err
					}
				}
			} else if hasSlug && (existingRec.Slug == nil || *existingRec.Slug != slugVal) {
				if err := tx.Users.Patch(r.Context(), uid, map[string]any{"slug": slugVal}, nil); err != nil {
					return err
				}
			}

			if existingAcc == nil && hasEmail {
				accSlug := slugVal
				if accSlug == "" && existingRec != nil && existingRec.Slug != nil {
					accSlug = *existingRec.Slug
				}
				if err := tx.UserAccounts.Create(r.Context(), platformstate.UserAccountRecord{
					UID:       uid,
					Name:      accSlug,
					Email:     emailVal,
					CreatedAt: atMs,
				}); err != nil {
					return err
				}
			}
			if hasRole {
				deferredRole = roleVal
			}
			return nil
		})
		if err != nil {
			var refusal *HTTPRefusalError
			if errors.As(err, &refusal) {
				writeJSON(w, refusal.Status, refusal.Body)
				return
			}
			var dupErr *platformstate.DuplicateRecordError
			if errors.As(err, &dupErr) {
				writeJSON(w, http.StatusConflict, map[string]any{
					"error":   "conflict",
					"field":   dupErr.Lookup,
					"message": fmt.Sprintf("account %s is already taken", dupErr.Lookup),
				})
				return
			}
			var existErr *platformstate.AlreadyExistsError
			if errors.As(err, &existErr) {
				writeJSON(w, http.StatusConflict, map[string]any{
					"error":   "conflict",
					"field":   "slug",
					"message": existErr.Error(),
				})
				return
			}
			writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			return
		}

		if deferredRole != "" {
			if err := store.Users.Patch(r.Context(), uid, map[string]any{"role": deferredRole}, nil); err != nil {
				writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
				return
			}
		}

		var prevMeta ResolvedAccountMetadata
		if metaStore != nil {
			prevMeta, _ = metaStore.Get(uid)
		}
		meta := prevMeta
		meta.UpdatedAt = atMs
		meta.UpdatedBy = actorUID
		if hasEmail {
			e := emailVal
			meta.Email = &e
		}
		if raw, exists := body["displayName"]; exists {
			if raw == nil {
				meta.DisplayName = nil
			} else if s, ok := raw.(string); ok {
				tr := strings.TrimSpace(s)
				meta.DisplayName = &tr
			}
		}
		if raw, exists := body["agentName"]; exists {
			if raw == nil {
				meta.AgentName = nil
			} else if s, ok := raw.(string); ok {
				tr := strings.TrimSpace(s)
				meta.AgentName = &tr
			}
		}
		if raw, exists := body["sizingKey"]; exists {
			if raw == nil {
				meta.SizingKey = nil
			} else if s, ok := raw.(string); ok {
				tr := strings.TrimSpace(s)
				meta.SizingKey = &tr
			}
		}
		if raw, exists := body["entitlements"]; exists {
			if raw == nil {
				meta.Entitlements = nil
			} else if m, ok := raw.(map[string]any); ok {
				meta.Entitlements = m
			}
		}
		if raw, exists := body["planInputs"]; exists {
			if raw == nil {
				meta.PlanInputs = nil
			} else if m, ok := raw.(map[string]any); ok {
				meta.PlanInputs = m
			}
		}
		if metaStore != nil {
			metaStore.Set(uid, meta)
		}

		resp := map[string]any{
			"uid":          uid,
			"slug":         nil,
			"email":        nil,
			"displayName":  nil,
			"agentName":    nil,
			"role":         nil,
			"sizingKey":    nil,
			"entitlements": nil,
			"planInputs":   nil,
			"created":      created,
			"updatedAt":    atMs,
		}
		if admit {
			resp["admitted"] = true
		}
		if hasSlug {
			resp["slug"] = slugVal
		}
		if meta.Email != nil {
			resp["email"] = *meta.Email
		}
		if meta.DisplayName != nil {
			resp["displayName"] = *meta.DisplayName
		}
		if meta.AgentName != nil {
			resp["agentName"] = *meta.AgentName
		}
		if hasRole {
			resp["role"] = roleVal
		}
		if meta.SizingKey != nil {
			resp["sizingKey"] = *meta.SizingKey
		}
		if meta.Entitlements != nil {
			resp["entitlements"] = meta.Entitlements
		}
		if meta.PlanInputs != nil {
			resp["planInputs"] = meta.PlanInputs
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func readDesiredPlacementFromUser(user *platformstate.PlatformUserRecord) map[string]any {
	if user == nil || user.ActivationLease == nil {
		return nil
	}
	raw, ok := user.ActivationLease["desiredPlacement"].(map[string]any)
	if !ok {
		return nil
	}
	mode, _ := raw["desiredMode"].(string)
	if mode != "shared" && mode != "isolated" {
		return nil
	}
	gen, okGen := parseJSONNumberInt64(raw["generation"])
	if !okGen || gen < 1 {
		return nil
	}
	var sp any
	if s, ok := raw["sizingProfile"].(string); ok {
		sp = s
	}
	updatedAt, _ := parseJSONNumberInt64(raw["updatedAt"])
	updatedBy, _ := raw["updatedBy"].(string)
	if updatedBy == "" {
		updatedBy = "unknown"
	}
	return map[string]any{
		"desiredMode":   mode,
		"sizingProfile": sp,
		"generation":    gen,
		"updatedAt":     updatedAt,
		"updatedBy":     updatedBy,
	}
}

func readLastFailureFromUser(user *platformstate.PlatformUserRecord) map[string]any {
	if user == nil || user.ActivationLease == nil {
		return nil
	}
	raw, ok := user.ActivationLease["lastFailure"].(map[string]any)
	if !ok {
		return nil
	}
	code, _ := raw["code"].(string)
	msg, _ := raw["message"].(string)
	at, okAt := parseJSONNumberInt64(raw["at"])
	if code == "" || msg == "" || !okAt {
		return nil
	}
	var gwID any
	if s, ok := raw["gatewayId"].(string); ok {
		gwID = s
	}
	var revID any
	if s, ok := raw["revertedToGatewayId"].(string); ok {
		revID = s
	}
	var gen any
	if g, ok := parseJSONNumberInt64(raw["generation"]); ok {
		gen = g
	}
	return map[string]any{
		"code":                code,
		"message":             msg,
		"gatewayId":           gwID,
		"at":                  at,
		"revertedToGatewayId": revID,
		"generation":          gen,
	}
}

func computeObservedPlacement(ctx context.Context, store *platformstate.Store, user *platformstate.PlatformUserRecord, nowMs int64) map[string]any {
	lastFailure := readLastFailureFromUser(user)
	var gwIDPtr *string
	if user.Gateway != nil && user.Gateway.GatewayID != "" {
		gwIDPtr = &user.Gateway.GatewayID
	}
	mode := "unassigned"
	status := "unassigned"

	if gwIDPtr != nil {
		root, _ := store.Gateways.GetRoot(ctx, *gwIDPtr)
		if root != nil && root.GatewayClass == "isolated" {
			mode = "isolated"
		} else {
			mode = "shared"
		}
		rt, _ := store.FleetRegistry.Get(ctx, *gwIDPtr)
		ready := rt != nil && rt.Lifecycle == "serving"
		status = "reconciling"
		if ready {
			status = "serving"
		} else if rt != nil && rt.Lifecycle == "failed" {
			status = "failed"
		}
	} else if lease := user.ActivationLease; lease != nil {
		leaseStatus, _ := lease["status"].(string)
		switch leaseStatus {
		case "requested", "provisioning":
			mode = "isolated"
			status = "provisioning"
		case "activating":
			mode = "isolated"
			status = "activating"
		case "failed":
			status = "failed"
		}
	}
	if lastFailure != nil && mode == "shared" && status == "serving" {
		desired := readDesiredPlacementFromUser(user)
		if desired == nil || desired["desiredMode"] == "shared" {
			status = "reverted"
		}
	}

	var gwOut any
	if gwIDPtr != nil {
		gwOut = *gwIDPtr
	}
	var failureOut any
	if lastFailure != nil {
		failureOut = lastFailure
	}
	_ = nowMs
	return map[string]any{
		"mode":        mode,
		"gatewayId":   gwOut,
		"status":      status,
		"lastFailure": failureOut,
	}
}

func handleGetDesiredPlacement(store *platformstate.Store, now func() time.Time) http.HandlerFunc {
	if now == nil {
		now = time.Now
	}
	return func(w http.ResponseWriter, r *http.Request) {
		uid := strings.TrimSpace(r.PathValue("uid"))
		if uid == "" {
			writeClientError(w, http.StatusBadRequest, errInvalidRequest, "uid is required")
			return
		}
		user, err := store.Users.Get(r.Context(), uid)
		if err != nil {
			writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			return
		}
		if user == nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "user_not_found", "uid": uid})
			return
		}
		desired := readDesiredPlacementFromUser(user)
		var desiredOut any
		if desired != nil {
			desiredOut = desired
		}
		observed := computeObservedPlacement(r.Context(), store, user, now().UnixMilli())
		writeJSON(w, http.StatusOK, map[string]any{
			"uid":      uid,
			"desired":  desiredOut,
			"observed": observed,
		})
	}
}

func handlePutDesiredPlacement(store *platformstate.Store, now func() time.Time) http.HandlerFunc {
	if now == nil {
		now = time.Now
	}
	return func(w http.ResponseWriter, r *http.Request) {
		uid := strings.TrimSpace(r.PathValue("uid"))
		if uid == "" {
			writeClientError(w, http.StatusBadRequest, errInvalidRequest, "uid is required")
			return
		}
		body, err := decodeJSONObjectBody(r)
		if err != nil {
			writeClientError(w, http.StatusBadRequest, errInvalidRequest, err.Error())
			return
		}
		desiredMode, _ := body["desiredMode"].(string)
		if desiredMode != "shared" && desiredMode != "isolated" {
			writeClientError(w, http.StatusBadRequest, errInvalidRequest, `desiredMode must be "shared" or "isolated"`)
			return
		}
		gen, okGen := parseJSONNumberInt64(body["generation"])
		if !okGen || gen < 1 {
			writeClientError(w, http.StatusBadRequest, errInvalidRequest, "generation must be a positive integer")
			return
		}
		var sizingProfile *string
		if rawSP, exists := body["sizingProfile"]; exists && rawSP != nil {
			s, ok := rawSP.(string)
			if !ok || strings.TrimSpace(s) == "" {
				writeClientError(w, http.StatusBadRequest, errInvalidRequest, "sizingProfile must be a non-empty string or null")
				return
			}
			tr := strings.TrimSpace(s)
			sizingProfile = &tr
		}
		if desiredMode == "shared" {
			sizingProfile = nil
		}

		actorUID := "admin"
		if actor, ok := ActorFromRequest(r); ok && actor.UID != "" {
			actorUID = actor.UID
		}
		atMs := now().UnixMilli()

		var outcomeKind string
		var outcomeDesired map[string]any
		var currentGen int64
		err = store.Transaction(r.Context(), platformstate.TransactionOptions{Label: "admin.users.desired-placement.put"}, func(tx *platformstate.Store) error {
			user, getErr := tx.Users.Get(r.Context(), uid)
			if getErr != nil {
				return getErr
			}
			if user == nil {
				outcomeKind = "not-found"
				return nil
			}
			existing := readDesiredPlacementFromUser(user)
			if existing != nil {
				curGen, _ := parseJSONNumberInt64(existing["generation"])
				currentGen = curGen
				if gen < curGen {
					outcomeKind = "stale"
					return nil
				}
				if gen == curGen {
					existingSP, _ := existing["sizingProfile"].(string)
					reqSP := ptrStringValue(sizingProfile)
					if existing["desiredMode"] == desiredMode && existingSP == reqSP {
						outcomeKind = "idempotent"
						outcomeDesired = existing
						return nil
					}
					outcomeKind = "conflict-same-generation"
					return nil
				}
			}

			var spOut any
			if sizingProfile != nil {
				spOut = *sizingProfile
			}
			nextDesired := map[string]any{
				"desiredMode":   desiredMode,
				"sizingProfile": spOut,
				"generation":    gen,
				"updatedAt":     atMs,
				"updatedBy":     actorUID,
			}
			leaseID := "desired-placement"
			var fence platformstate.ActivationLeaseFence
			if user.ActivationLease != nil {
				if existingLID, _ := user.ActivationLease["leaseId"].(string); existingLID != "" {
					leaseID = existingLID
					fence.HasLeaseID = true
					fence.LeaseID = &existingLID
				}
				if g, ok := parseJSONNumberInt64(user.ActivationLease["generation"]); ok {
					gi := int(g)
					fence.HasGeneration = true
					fence.Generation = &gi
				}
			} else {
				fence.HasLeaseID = true
				fence.LeaseID = nil
			}
			leaseStatus := "parked"
			if desiredMode == "isolated" {
				leaseStatus = "requested"
			}
			nextLease := map[string]any{
				"leaseId":          leaseID,
				"generation":       gen,
				"status":           leaseStatus,
				"desiredPlacement": nextDesired,
				"lastFailure":      nil,
			}
			if user.ActivationLease != nil {
				if tg, ok := user.ActivationLease["targetGatewayId"].(string); ok && tg != "" {
					nextLease["targetGatewayId"] = tg
				}
				if sg, ok := user.ActivationLease["sourceGatewayId"].(string); ok && sg != "" {
					nextLease["sourceGatewayId"] = sg
				}
			}
			if err := tx.Users.SetActivationLease(r.Context(), uid, nextLease, fence); err != nil {
				return err
			}
			outcomeKind = "accepted"
			outcomeDesired = nextDesired
			return nil
		})
		if err != nil {
			var fenceErr *platformstate.FenceMismatchError
			if errors.As(err, &fenceErr) {
				writeClientError(w, http.StatusConflict, "precondition-failed", "concurrent desired-placement update conflicted")
				return
			}
			writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			return
		}

		switch outcomeKind {
		case "not-found":
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "user_not_found", "uid": uid})
		case "stale":
			writeJSON(w, http.StatusConflict, map[string]any{
				"error":               "precondition-failed",
				"message":             fmt.Sprintf("stale generation %d; current generation is %d", gen, currentGen),
				"currentGeneration":   currentGen,
				"requestedGeneration": gen,
			})
		case "conflict-same-generation":
			writeJSON(w, http.StatusConflict, map[string]any{
				"error":               "precondition-failed",
				"message":             fmt.Sprintf("generation %d already committed with a different placement spec", gen),
				"currentGeneration":   currentGen,
				"requestedGeneration": gen,
			})
		default:
			status := http.StatusAccepted
			if outcomeKind == "idempotent" {
				status = http.StatusOK
			}
			user, _ := store.Users.Get(r.Context(), uid)
			var observed any
			if user != nil {
				observed = computeObservedPlacement(r.Context(), store, user, atMs)
			} else {
				observed = map[string]any{"mode": "unassigned", "gatewayId": nil, "status": "unassigned", "lastFailure": nil}
			}
			writeJSON(w, status, map[string]any{
				"uid":      uid,
				"desired":  outcomeDesired,
				"observed": observed,
			})
		}
	}
}

func handleRevertToShared(store *platformstate.Store, now func() time.Time) http.HandlerFunc {
	if now == nil {
		now = time.Now
	}
	return func(w http.ResponseWriter, r *http.Request) {
		uid := strings.TrimSpace(r.PathValue("uid"))
		if uid == "" {
			writeClientError(w, http.StatusBadRequest, errInvalidRequest, "uid is required")
			return
		}
		body, err := decodeJSONObjectBody(r)
		if err != nil {
			writeClientError(w, http.StatusBadRequest, errInvalidRequest, err.Error())
			return
		}
		code := "operator_revert_to_shared"
		if s, ok := body["code"].(string); ok && strings.TrimSpace(s) != "" {
			code = strings.TrimSpace(s)
		}
		msg := "operator triggered revert-to-shared"
		if s, ok := body["reason"].(string); ok && strings.TrimSpace(s) != "" {
			msg = strings.TrimSpace(s)
		}
		actorUID := "admin"
		if actor, ok := ActorFromRequest(r); ok && actor.UID != "" {
			actorUID = actor.UID
		}
		atMs := now().UnixMilli()

		var errCode, errMsg, chosenGatewayID string
		var epochOut int
		retiredIDs := []string{}
		clearedFences := []string{}
		var failureOut map[string]any

		txErr := store.Transaction(r.Context(), platformstate.TransactionOptions{Label: "admin.users.revert-to-shared"}, func(tx *platformstate.Store) error {
			// Each serializable retry must report only its own committed changes.
			retiredIDs, clearedFences = retiredIDs[:0], clearedFences[:0]
			errCode, errMsg = "", ""
			user, err := tx.Users.Get(r.Context(), uid)
			if err != nil {
				return err
			}
			if user == nil {
				errCode = "user_not_found"
				errMsg = fmt.Sprintf("user %s not found", uid)
				return nil
			}
			roots, err := tx.Gateways.ListRoots(r.Context(), platformstate.GatewayRootFilter{GatewayClass: "shared"})
			if err != nil {
				return err
			}
			runtimes, err := tx.FleetRegistry.List(r.Context(), "")
			if err != nil {
				return err
			}
			rtByID := map[string]platformstate.FleetRegistryRecord{}
			for _, rt := range runtimes {
				rtByID[rt.GatewayID] = rt
			}
			assignments, err := tx.Gateways.ListAllAssignments(r.Context())
			if err != nil {
				return err
			}
			load := map[string]int{}
			for _, a := range assignments {
				load[a.GatewayID]++
			}
			var candidates []platformstate.GatewayRoot
			for _, root := range roots {
				if root.DesiredStatus != "running" {
					continue
				}
				rt, hasRT := rtByID[root.GatewayID]
				last, valid := parseJSONNumberInt64(rt.Heartbeat["lastHeartbeatAt"])
				if !hasRT || rt.Lifecycle != "serving" || rt.Heartbeat["status"] != "ready" ||
					root.RuntimeRestartFence != nil || root.RetirementClaim != nil || effectiveShard(root.AgentStoreShardID) != effectiveShard(user.AgentStoreShardID) ||
					rt.Heartbeat["lastHeartbeatAt"] != nil && (!valid || last > atMs || atMs-last > 3*time.Minute.Milliseconds()) {
					continue
				}
				candidates = append(candidates, root)
			}
			if len(candidates) == 0 {
				errCode = "no_healthy_shared_gateway"
				errMsg = "no healthy shared gateway is available"
				return nil
			}
			sort.Slice(candidates, func(i, j int) bool {
				li, lj := load[candidates[i].GatewayID], load[candidates[j].GatewayID]
				if li != lj {
					return li < lj
				}
				return candidates[i].GatewayID < candidates[j].GatewayID
			})
			chosen := candidates[0]
			chosenGatewayID = chosen.GatewayID

			owned, err := tx.Gateways.ListRoots(r.Context(), platformstate.GatewayRootFilter{GatewayClass: "isolated", OwnerUID: uid})
			if err != nil {
				return err
			}
			// Complete the snapshot before the first mutation. ListAllAssignments
			// also contains the old assignment of this user.
			leaseID := "desired-placement"
			var generation any
			leaseFence := platformstate.ActivationLeaseFence{HasLeaseID: true, HasGeneration: true}
			if lease := user.ActivationLease; lease != nil {
				id, _ := lease["leaseId"].(string)
				g, valid := parseJSONNumberInt64(lease["generation"])
				status, _ := lease["status"].(string)
				if id == "" || !valid || g < 1 || status == "" {
					return errors.New("invalid activation lease")
				}
				n := int(g)
				leaseID, generation = id, g
				leaseFence.LeaseID, leaseFence.Generation, leaseFence.Statuses = &id, &n, []string{status}
			}
			desired := readDesiredPlacementFromUser(user)
			if desired != nil {
				generation = desired["generation"]
			}
			for _, iso := range owned {
				if iso.DesiredStatus != "retired" {
					if err := tx.Gateways.PatchRoot(r.Context(), iso.GatewayID, map[string]any{
						"desiredStatus": "retired",
						"updatedAt":     atMs,
						"updatedBy":     actorUID,
					}, &platformstate.GatewayRootFence{Revision: iso.Revision}); err != nil {
						return err
					}
					retiredIDs = append(retiredIDs, iso.GatewayID)
				}
			}

			createdAt := atMs
			slug := ptrStringValue(user.Slug)
			maxEpoch := 0
			for _, a := range assignments {
				if a.UID != uid {
					continue
				}
				if slug == "" {
					slug = a.Slug
				}
				if a.Epoch > maxEpoch {
					maxEpoch = a.Epoch
				}
				if a.GatewayID == chosenGatewayID {
					createdAt = a.CreatedAt
				} else if err := tx.Gateways.DeleteAssignment(r.Context(), a.GatewayID, uid, &platformstate.GatewayAssignmentFence{Revision: a.Revision}); err != nil {
					return err
				}
			}
			if slug == "" {
				slug = uid
			}
			epochOut = maxEpoch + 1
			if err := tx.Gateways.PutAssignment(r.Context(), platformstate.GatewayAssignment{
				GatewayID: chosenGatewayID,
				UID:       uid,
				Slug:      slug,
				Source:    "repair",
				State:     "serving",
				Epoch:     epochOut,
				CreatedAt: createdAt,
				UpdatedAt: atMs,
			}); err != nil {
				return err
			}
			if err := tx.Users.SetGatewayMirror(r.Context(), uid, map[string]any{
				"gatewayId":         chosenGatewayID,
				"gatewayAssignedAt": atMs,
				"gatewayProfile":    "standard",
				"controlUiEnabled":  false,
			}, &platformstate.UserFence{Revision: user.Revision}); err != nil {
				return err
			}
			f := user.Fences
			for _, fence := range []struct {
				name  string
				value map[string]any
			}{
				{"restoreFence", f.RestoreFence}, {"sourceTransferFence", f.SourceTransferFence}, {"computerRecovery", f.ComputerRecovery},
				{"migration", f.Migration}, {"pendingNativeSchedulerRetirement", f.PendingNativeSchedulerRetirement}, {"runtimeReset", f.RuntimeReset},
			} {
				if fence.value == nil {
					continue
				}
				if err := tx.Users.SetFence(r.Context(), uid, fence.name, nil, fence.value); err != nil {
					return err
				}
				clearedFences = append(clearedFences, fence.name)
			}
			var brokenGw any
			if len(retiredIDs) > 0 {
				brokenGw = retiredIDs[0]
			}
			failureOut = map[string]any{"code": code, "message": msg, "gatewayId": brokenGw, "at": atMs, "revertedToGatewayId": chosenGatewayID, "generation": generation}
			if generation == nil {
				generation = 1
			}
			nextLease := map[string]any{
				"leaseId": leaseID, "generation": generation, "status": "failed", "lastFailure": failureOut,
				"sourceGatewayId": chosenGatewayID, "targetGatewayId": nil, "sourceAssignmentEpoch": epochOut,
			}
			if desired != nil {
				nextLease["desiredPlacement"] = desired
			}
			return tx.Users.SetActivationLease(r.Context(), uid, nextLease, leaseFence)
		})
		if txErr != nil {
			writeClientError(w, http.StatusInternalServerError, errInternalError, txErr.Error())
			return
		}
		if errCode != "" {
			status := http.StatusServiceUnavailable
			if errCode == "user_not_found" {
				status = http.StatusNotFound
			}
			writeJSON(w, status, map[string]any{"error": errCode, "message": errMsg})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"uid":               uid,
			"gatewayId":         chosenGatewayID,
			"epoch":             epochOut,
			"retiredGatewayIds": retiredIDs,
			"clearedFences":     clearedFences,
			"failure":           failureOut,
			"observed": map[string]any{
				"mode":        "shared",
				"gatewayId":   chosenGatewayID,
				"status":      "reverted",
				"lastFailure": failureOut,
			},
		})
	}
}

func validateSizingProfile(body map[string]any) (map[string]any, string, string) {
	isolation, _ := body["isolation"].(string)
	if isolation == "shared" {
		if len(body) != 1 {
			return nil, "sizing-profile-invalid", "shared profile must only contain isolation"
		}
		return map[string]any{"isolation": "shared"}, "", ""
	}
	if isolation != "isolated" {
		return nil, "sizing-profile-invalid", `isolation must be "shared" or "isolated"`
	}
	tier, _ := body["sizingTier"].(string)
	comp, okComp := body["computer"].(map[string]any)
	fb, hasFB := body["fallbackStorageGb"]
	if tier == "" || !okComp || !hasFB || len(body) != 4 {
		return nil, "sizing-profile-invalid", "an isolated profile requires sizingTier, computer, fallbackStorageGb and no other fields"
	}
	if fb != nil {
		if n, ok := parseJSONNumberInt64(fb); !ok || n <= 0 {
			return nil, "sizing-profile-invalid", "fallbackStorageGb must be a positive whole number or null"
		}
	}
	runtime, _ := comp["runtime"].(string)
	homeGiB, okHome := parseJSONNumberInt64(comp["homeSizeGiB"])
	if !okHome || homeGiB <= 0 {
		return nil, "sizing-profile-invalid", "computer.homeSizeGiB must be a positive whole number"
	}
	if runtime != "cluster" && runtime != "gce-vm" {
		return nil, "sizing-profile-invalid", `computer.runtime must be "cluster" or "gce-vm"`
	}
	if runtime == "gce-vm" {
		mt, _ := comp["machineType"].(string)
		pm, _ := comp["provisioningModel"].(string)
		bd, okBD := comp["bootDisk"].(map[string]any)
		if mt == "" || pm == "" || !okBD {
			return nil, "sizing-profile-no-vm", "an isolated sizing profile needs a VM machine type, provisioning model and boot disk"
		}
		sz, okSz := parseJSONNumberInt64(bd["sizeGb"])
		typ, _ := bd["type"].(string)
		if !okSz || sz <= 0 || typ == "" {
			return nil, "sizing-profile-invalid", "bootDisk requires positive whole sizeGb and type"
		}
	}
	return body, "", ""
}

func checkSizingTierConflict(profiles map[string]any, name string, profile map[string]any) (int, map[string]any) {
	if asString(profile["isolation"]) != "isolated" {
		return 0, nil
	}
	tier := asString(profile["sizingTier"])
	comp, _ := profile["computer"].(map[string]any)
	runtime := asString(comp["runtime"])
	var rivals []string
	for k, rawOther := range profiles {
		if k == name {
			continue
		}
		other, ok := rawOther.(map[string]any)
		if !ok || asString(other["isolation"]) != "isolated" || asString(other["sizingTier"]) != tier {
			continue
		}
		otherComp, _ := other["computer"].(map[string]any)
		if asString(otherComp["runtime"]) != runtime {
			continue
		}
		if !reflect.DeepEqual(otherComp, comp) {
			rivals = append(rivals, k)
		}
	}
	if len(rivals) == 0 {
		return 0, nil
	}
	sort.Strings(rivals)
	return http.StatusConflict, map[string]any{
		"code":           "sizing-tier-conflict",
		"error":          fmt.Sprintf("isolated sizing profiles at tier %s on the %s runtime must have the same computer settings, and %s has different ones", tier, runtime, strings.Join(rivals, ", ")),
		"sizingTier":     tier,
		"sizingProfiles": rivals,
	}
}

func handleListSizingProfiles(store *platformstate.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		cfg, err := store.Config.GetOrchestrator(r.Context())
		if err != nil {
			writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			return
		}
		profiles := map[string]any{}
		if cfg != nil && cfg.SizingProfiles != nil {
			profiles = cfg.SizingProfiles
		}
		names := make([]string, 0, len(profiles))
		for k := range profiles {
			names = append(names, k)
		}
		sort.Strings(names)
		out := make([]map[string]any, 0, len(names))
		for _, n := range names {
			out = append(out, map[string]any{"name": n, "profile": profiles[n]})
		}
		writeJSON(w, http.StatusOK, map[string]any{"sizingProfiles": out})
	}
}

func handleGetSizingProfile(store *platformstate.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		cfg, err := store.Config.GetOrchestrator(r.Context())
		if err != nil {
			writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			return
		}
		if cfg == nil || cfg.SizingProfiles == nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"code": "sizing-profile-unknown", "error": "unknown sizing profile " + name})
			return
		}
		p, ok := cfg.SizingProfiles[name]
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]any{"code": "sizing-profile-unknown", "error": "unknown sizing profile " + name})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"name": name, "profile": p})
	}
}

func handlePutSizingProfile(store *platformstate.Store, auditor *MutationAuditor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		if !sizingNamePattern.MatchString(name) {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"code":  "sizing-profile-name-invalid",
				"error": "a sizing profile name is 1 to 63 lower-case letters, digits or hyphens, and starts and ends with a letter or digit",
			})
			return
		}
		body, err := decodeJSONObjectBody(r)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"code": "sizing-profile-invalid", "error": err.Error()})
			return
		}
		profile, errCode, errMsg := validateSizingProfile(body)
		if errCode != "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"code": errCode, "error": errMsg})
			return
		}
		cfg, err := store.Config.GetOrchestrator(r.Context())
		if err != nil {
			writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			return
		}
		existing := map[string]any{}
		if cfg != nil && cfg.SizingProfiles != nil {
			existing = cfg.SizingProfiles
		}
		if st, conflictBody := checkSizingTierConflict(existing, name, profile); st != 0 {
			writeJSON(w, st, conflictBody)
			return
		}

		input := MutationInput{
			Req:             r,
			What:            "set sizing profile",
			Why:             adminFleetRequestReason,
			Target:          map[string]any{"sizingProfile": name},
			PreActionStatus: map[string]any{"profile": existing[name]},
			Mutation:        map[string]any{"kind": "set-sizing-profile", "sizingProfile": name, "profile": profile},
		}
		dryRunHandled, res, mutErr := RunAuditedMutation(r.Context(), auditor, input, nil, func(ctx context.Context, claim AuditClaim) (map[string]any, MutationClassification, error) {
			var racedBody map[string]any
			err := store.Transaction(ctx, platformstate.TransactionOptions{Label: "admin.sizing-profiles.set"}, func(tx *platformstate.Store) error {
				txCfg, getErr := tx.Config.GetOrchestrator(ctx)
				if getErr != nil {
					return getErr
				}
				txProfiles := map[string]any{}
				if txCfg != nil && txCfg.SizingProfiles != nil {
					for k, v := range txCfg.SizingProfiles {
						txProfiles[k] = v
					}
				}
				if _, cb := checkSizingTierConflict(txProfiles, name, profile); cb != nil {
					racedBody = cb
					return nil
				}
				txProfiles[name] = profile
				return tx.Config.PatchOrchestrator(ctx, map[string]any{"sizingProfiles": txProfiles}, "")
			})
			if err != nil {
				return nil, MutationClassification{Outcome: "failed", Error: err.Error()}, err
			}
			if racedBody != nil {
				msg, _ := racedBody["error"].(string)
				return nil, MutationClassification{Outcome: "failed", Error: msg}, &HTTPRefusalError{Status: http.StatusConflict, Body: racedBody}
			}
			return map[string]any{"name": name, "profile": profile, "operationId": claim.AuditID}, MutationClassification{Outcome: "completed"}, nil
		})
		if mutErr != nil {
			if RespondAuditOrRefusalError(w, mutErr) {
				return
			}
			writeClientError(w, http.StatusInternalServerError, errInternalError, mutErr.Error())
			return
		}
		if dryRunHandled {
			WriteDryRunResponse(w, BuildDryRunPlan(input))
			return
		}
		writeJSON(w, http.StatusOK, res)
	}
}

func randomBytesHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
