package adminapi

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/usageledger"
)

type directoryRow struct {
	UID                    string         `json:"uid"`
	Slug                   string         `json:"slug"`
	Email                  string         `json:"email"`
	Username               string         `json:"username"`
	DisplayName            string         `json:"displayName"`
	Role                   *string        `json:"role"`
	Admitted               bool           `json:"admitted"`
	GatewayID              *string        `json:"gatewayId"`
	ProvisioningStatus     *string        `json:"provisioningStatus"`
	AccountLifecycleStatus string         `json:"accountLifecycleStatus"`
	MattermostConnected    bool           `json:"mattermostConnected"`
	MattermostUsername     *string        `json:"mattermostUsername"`
	AgentCount             int            `json:"agentCount"`
	ByotActive             bool           `json:"byotActive"`
	CreatedAt              *string        `json:"createdAt"`
	LastActive             *string        `json:"lastActive"`
	BrokerTotalTokens      int64          `json:"brokerTotalTokens"`
	RequestCount           int64          `json:"requestCount"`
	CostUSD                float64        `json:"costUsd"`
	Spend                  directorySpend `json:"spend"`
	// Commercial projections are unavailable in the platform store.
	Tier               *string  `json:"tier"`
	SubscriptionStatus *string  `json:"subscriptionStatus"`
	RevenueUSD         *float64 `json:"revenueUsd"`
	MarginUSD          *float64 `json:"marginUsd"`
}

func directoryString(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func directoryISO(ms *int64) *string {
	if ms == nil {
		return nil
	}
	v := directoryTime(*ms)
	return &v
}

func directoryIdentity(user platformstate.PlatformUserRecord, acc platformstate.UserAccountRecord) directoryRow {
	r := directoryRow{UID: user.UID, Slug: ptrStringValue(user.Slug), Username: acc.Name, Email: acc.Email, Role: user.Role,
		Admitted: user.Admitted, AccountLifecycleStatus: "active", AgentCount: len(user.Agents.AgentIDs), CreatedAt: directoryISO(user.CreatedAt),
		MattermostConnected: ptrStringValue(user.MattermostUserID) != ""}
	if r.Username == "" {
		r.Username = r.Slug
	}
	r.DisplayName = ptrStringValue(user.DisplayName)
	if r.DisplayName == "" {
		r.DisplayName = r.Username
	}
	if r.DisplayName == "" {
		r.DisplayName, _, _ = strings.Cut(r.Email, "@")
	}
	if r.DisplayName == "" {
		r.DisplayName = "(unknown)"
	}
	r.ProvisioningStatus = directoryString(user.OpenClaw.Status)
	if r.ProvisioningStatus == nil {
		r.ProvisioningStatus = directoryString(user.Provisioning.Status)
	}
	if user.Gateway != nil {
		r.GatewayID = directoryString(user.Gateway.GatewayID)
	}
	if user.AccountLifecycle != nil && user.AccountLifecycle.Status != "" {
		r.AccountLifecycleStatus = user.AccountLifecycle.Status
	}
	return r
}

// Read the same owner-keyed totals as ReadOwnerUsageSummary plus last activity,
// batching the page into one statement instead of scanning events per owner.
// Only the active flag is needed from the model credential, never its material.
func directorySummaries(ctx context.Context, d *ServerDeps, users []platformstate.PlatformUserRecord, now int64) ([]directoryRow, error) {
	out := make([]directoryRow, len(users))
	if len(users) == 0 {
		return out, nil
	}
	ids := make([]string, len(users))
	for i, u := range users {
		ids[i] = u.UID
	}
	accounts, err := d.Store.UserAccounts.GetMany(ctx, ids)
	if err != nil {
		return nil, err
	}
	schema := pgx.Identifier{d.Store.Schema()}.Sanitize()
	query := strings.ReplaceAll(`WITH totals AS (
 SELECT owner_key, count(*) AS requests, max(created_at) AS last_active,
        sum((event->>'totalTokens')::bigint)::bigint AS tokens, sum((event->>'costUsd')::double precision) AS cost
 FROM $schema.model_broker_usage_events WHERE owner_key=ANY($1::text[]) GROUP BY owner_key
 )
 SELECT u.uid, coalesce(c.active,false), t.last_active, coalesce(t.requests,0), coalesce(t.tokens,0), coalesce(t.cost,0),
        g.grant_json, coalesce(w.charge_usd,0), coalesce(week.charge_usd,0), coalesce(b.balance_usd,0), f.charge_usd, coalesce(f.reset_floor_usd,0)
 FROM unnest($1::text[]) WITH ORDINALITY AS u(uid,pos)
 LEFT JOIN totals t ON t.owner_key=u.uid
 LEFT JOIN $schema.user_model_credentials c ON c.uid=u.uid
 LEFT JOIN $schema.model_broker_owner_grants g ON g.owner_uid=u.uid
 LEFT JOIN $schema.model_broker_spend_periods w ON w.owner_key=u.uid AND w.period='window' AND w.start_ms=$2
 LEFT JOIN $schema.model_broker_spend_periods week ON week.owner_key=u.uid AND week.period='week' AND week.start_ms=$3
 LEFT JOIN $schema.model_broker_balances b ON b.owner_uid=u.uid
 LEFT JOIN $schema.model_broker_funded_budgets f ON f.owner_uid=u.uid
   AND f.ledger_key=g.grant_json #>> '{fundedBudget,ledgerKey}' AND f.binding = (g.grant_json #> '{fundedBudget,ledgerBinding}')
 ORDER BY u.pos`, "$schema", schema)
	rows, err := d.Store.Pool().Query(ctx, query, ids, usageledger.UsageWindowStartMs(now), usageledger.WeekWindowStartMs(now))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for i, u := range users {
		if !rows.Next() {
			if rows.Err() != nil {
				return nil, rows.Err()
			}
			return nil, errors.New("missing directory observation")
		}
		r := directoryIdentity(u, accounts[u.UID])
		var obs directoryObservation
		var at *int64
		if err = rows.Scan(&obs.uid, &obs.active, &at, &r.RequestCount, &r.BrokerTotalTokens, &r.CostUSD,
			&obs.rawGrant, &obs.window, &obs.week, &obs.balance, &obs.funded, &obs.resetFloor); err != nil {
			return nil, err
		}
		if obs.uid != u.UID {
			return nil, errors.New("directory owner mismatch")
		}
		r.LastActive = directoryISO(at)
		r.ByotActive = obs.active
		r.Spend = obs.standing(now, d.UsageLedger != nil)
		out[i] = r
	}
	return out, rows.Err()
}

type directoryFilter struct {
	search, byot, throttle string
	lastActive             bool
}

func (f directoryFilter) matches(r directoryRow) bool {
	if f.search != "" && !strings.Contains(strings.ToLower(r.DisplayName+"\n"+r.Username+"\n"+r.Email), f.search) {
		return false
	}
	throttled := r.Spend.Throttle.Degraded || r.Spend.Throttle.Blocked
	if f.throttle != "all" && throttled != (f.throttle == "throttled") {
		return false
	}
	return f.byot == "all" || r.ByotActive == (f.byot == "on")
}

var errUnknownDirectoryCursor = errors.New("Unknown user cursor")

func (f directoryFilter) page(rows []directoryRow, cursor string, size int) ([]directoryRow, bool, error) {
	filtered := rows[:0]
	for _, r := range rows {
		if f.matches(r) {
			filtered = append(filtered, r)
		}
	}
	key := func(row directoryRow) string {
		if f.lastActive {
			return ptrStringValue(row.LastActive)
		}
		return ptrStringValue(row.CreatedAt)
	}
	sort.Slice(filtered, func(i, j int) bool {
		a, b := filtered[i], filtered[j]
		if key(a) == key(b) {
			return a.UID > b.UID
		}
		return key(a) > key(b)
	})
	if cursor != "" {
		i := 0
		for i < len(filtered) && filtered[i].UID != cursor {
			i++
		}
		if i == len(filtered) {
			return nil, false, errUnknownDirectoryCursor
		}
		filtered = filtered[i+1:]
	}
	return filtered[:min(size, len(filtered))], len(filtered) > size, nil
}

func directoryFailure(w http.ResponseWriter, err error) {
	var missing *platformstate.MissingRecordError
	if errors.Is(err, errUnknownDirectoryCursor) || errors.As(err, &missing) && missing.Record.Aggregate == "builder" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": errUnknownDirectoryCursor.Error()})
		return
	}
	writeClientError(w, http.StatusInternalServerError, errInternalError, "Failed to load user directory")
}

func handleListUsers(d *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, q := r.Context(), r.URL.Query()
		size := parseIntQuery(r, "pageSize", 25, 1, 100)
		cursor := q.Get("cursor")
		f := directoryFilter{strings.ToLower(strings.TrimSpace(q.Get("search"))), q.Get("byot"), q.Get("throttle"), q.Get("sort") == "lastActive"}
		if f.throttle == "" {
			f.throttle = "all"
		}
		if f.byot == "" {
			f.byot = "all"
		}
		if f.throttle != "all" && f.throttle != "ok" && f.throttle != "throttled" {
			writeJSON(w, 400, map[string]string{"error": "Unknown throttle filter"})
			return
		}
		now := d.Now().UnixMilli()
		var items []directoryRow
		var more bool
		var total int
		var err error
		if f.search == "" && f.byot == "all" && f.throttle == "all" && !f.lastActive {
			page, e := d.Store.Users.List(ctx, platformstate.PageRequest{After: cursor, Limit: size})
			if e != nil {
				directoryFailure(w, e)
				return
			}
			more = page.Next != nil
			items, err = directorySummaries(ctx, d, page.Items, now)
			if err == nil {
				err = d.Store.Pool().QueryRow(ctx, "SELECT count(*) FROM "+pgx.Identifier{d.Store.Schema(), "users"}.Sanitize()).Scan(&total)
			}
		} else {
			users, e := d.Store.Users.ListAll(ctx)
			if e != nil {
				directoryFailure(w, e)
				return
			}
			total = len(users)
			items, err = directorySummaries(ctx, d, users, now)
			if err == nil {
				items, more, err = f.page(items, cursor, size)
			}
		}
		if err != nil {
			directoryFailure(w, err)
			return
		}
		var next any
		if more {
			next = items[len(items)-1].UID
		}
		writeJSON(w, 200, map[string]any{"items": items, "nextCursor": next, "hasMore": more, "total": total, "generatedAt": directoryTime(now)})
	}
}

func handleUsersStats(d *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		now := d.Now().UnixMilli()
		users, err := d.Store.Users.ListAll(r.Context())
		if err != nil {
			directoryFailure(w, err)
			return
		}
		rows, err := directorySummaries(r.Context(), d, users, now)
		if err != nil {
			directoryFailure(w, err)
			return
		}
		attention, incomplete := 0, 0
		cost := 0.0
		for _, row := range rows {
			if ptrStringValue(row.ProvisioningStatus) != "complete" {
				incomplete++
			}
			if row.Spend.NeedsAttention {
				attention++
			}
			cost += row.CostUSD
		}
		writeJSON(w, 200, map[string]any{"totalUsers": len(rows), "incompleteProvisioning": incomplete, "totalCostUsd": spendCents(cost),
			"needsAttention": attention, "mrrUsd": nil, "generatedAt": directoryTime(now)})
	}
}

func directoryCredential(c *platformstate.ModelCredentialRecord) any {
	if c == nil {
		return nil
	}
	return map[string]any{"active": c.Active, "provider": c.Provider, "mode": c.Mode, "status": c.Status, "reasonCode": c.ReasonCode,
		"fingerprint": c.Fingerprint, "model": c.Model, "baseUrl": c.BaseURL, "lastUsedAt": directoryISO(c.LastUsedAt)}
}
