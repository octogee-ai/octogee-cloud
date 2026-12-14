package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
)

type admissionCells struct {
	active []string
	limit  int
}

// A deployment without cell settings retains the implicit first cell. An
// explicit empty active list suspends new admissions.
func operatorCells(env map[string]string) (admissionCells, error) {
	var cells admissionCells
	clients := valueOr(env["AGENT_STORE_CELL_DSNS"], env["AGENT_STORE_CELL_CLIENT_DSNS"])
	admins := env["AGENT_STORE_CELL_ADMIN_DSNS"]
	active, limit := strings.TrimSpace(env["AGENT_STORE_ACTIVE_CELLS"]), strings.TrimSpace(env["AGENT_STORE_MAX_USERS_PER_CELL"])
	if strings.TrimSpace(clients) == "" && strings.TrimSpace(admins) == "" && active == "" && limit == "" {
		return cells, nil
	}
	cells.limit = 1750
	if limit != "" {
		n, err := strconv.Atoi(limit)
		if err != nil || n < 1 || n > 1<<53-1 {
			return cells, errors.New("invalid AGENT_STORE_MAX_USERS_PER_CELL")
		}
		cells.limit = n
	}
	known := map[string]bool{}
	for _, raw := range []string{clients, admins} {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		var entries map[string]string
		if json.Unmarshal([]byte(raw), &entries) != nil || entries == nil {
			return cells, errors.New("invalid agent-store cell configuration")
		}
		for id, dsn := range entries {
			u, err := url.Parse(strings.TrimSpace(dsn))
			if !platformstate.IsValidAgentStoreShardID(id) || err != nil || u.Host == "" || (u.Scheme != "postgres" && u.Scheme != "postgresql") || len(u.Path) < 2 {
				return cells, errors.New("invalid agent-store cell configuration")
			}
			known[id] = true
		}
	}
	if len(known) == 0 || strings.TrimSpace(env["OPENCLAW_AGENT_STORE_ADMIN_DSN"]) != "" || strings.TrimSpace(valueOr(env["OPENCLAW_AGENT_STORE_CLIENT_DSN"], env["OPENCLAW_AGENT_STORE_DSN"])) != "" {
		known[defaultCell] = true
	}
	var selected []string
	switch {
	case active == "":
		for id := range known {
			selected = append(selected, id)
		}
	case strings.HasPrefix(active, "["):
		if json.Unmarshal([]byte(active), &selected) != nil {
			return cells, errors.New("invalid AGENT_STORE_ACTIVE_CELLS")
		}
	default:
		selected = strings.Split(active, ",")
	}
	for _, id := range selected {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if !known[id] {
			return cells, errors.New("unconfigured cell in AGENT_STORE_ACTIVE_CELLS")
		}
		cells.active = append(cells.active, id)
	}
	slices.Sort(cells.active)
	cells.active = slices.Compact(cells.active)
	return cells, nil
}

func (cells admissionCells) selectCell(ctx context.Context, tx *platformstate.Store) (*string, error) {
	if cells.limit == 0 {
		return nil, nil
	}
	rows, err := tx.Users.ListAll(ctx)
	if err != nil {
		return nil, err
	}
	loads := map[string]int{}
	for _, row := range rows {
		if row.AccountLifecycle != nil && row.AccountLifecycle.Status == "erasing" || !row.Admitted && row.AgentStoreShardID == nil {
			continue
		}
		cell := defaultCell
		if row.AgentStoreShardID != nil {
			cell = *row.AgentStoreShardID
		}
		loads[cell]++
	}
	best, minLoad := "", cells.limit
	for _, id := range cells.active {
		if loads[id] < minLoad {
			best, minLoad = id, loads[id]
		}
	}
	if best == "" {
		message := "No active agent-store PostgreSQL cells are available for user assignment"
		if len(cells.active) > 0 {
			message = fmt.Sprintf("All active agent-store PostgreSQL cells (%s) reached capacity (%d users/cell)", strings.Join(cells.active, ", "), cells.limit)
		}
		return nil, &adminapi.HTTPRefusalError{Status: http.StatusServiceUnavailable, Body: map[string]any{"error": "agent_store_capacity_exhausted", "message": message}}
	}
	return &best, nil
}

func accountTaken(field string) error {
	return &adminapi.HTTPRefusalError{Status: http.StatusConflict, Body: map[string]any{"error": "the " + field + " is already taken"}}
}

type operatorAccounts struct {
	store *platformstate.Store
	cells admissionCells
	now   func() time.Time
}

func (a operatorAccounts) create(ctx context.Context, uid, name, email string) error {
	// Reserve the workspace and admit both records in one serializable transaction.
	// A uniqueness conflict or exhausted cell must leave the name available.
	err := a.store.Transaction(ctx, platformstate.TransactionOptions{Label: "users.accounts.create"}, func(tx *platformstate.Store) error {
		if err := adminapi.CheckNewAccountName(ctx, tx, name); err != nil {
			return err
		}
		cell, err := a.cells.selectCell(ctx, tx)
		if err != nil {
			return err
		}
		now := a.now().UnixMilli()
		if err := tx.Workspaces.Put(ctx, map[string]any{
			"slug": name, "id": name, "ownerUid": uid, "ownerActive": true,
			"mattermostTeamId": "", "giteaOrgName": name, "giteaRepoName": "workspace",
			"createdAt": now, "updatedAt": now,
		}); err != nil {
			return err
		}
		if err := tx.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: name, CreatedAt: now, ProvisioningStartedAt: now, AgentStoreShardID: cell}); err != nil {
			return err
		}
		return tx.UserAccounts.Create(ctx, platformstate.UserAccountRecord{UID: uid, Name: name, Email: email, CreatedAt: now})
	})
	var dup *platformstate.DuplicateRecordError
	if errors.As(err, &dup) {
		if dup.Aggregate == "user-account" && (dup.Lookup == "email" || dup.Lookup == "name") {
			return accountTaken(dup.Lookup)
		}
		if dup.Aggregate == "builder" && dup.Lookup == "slug" {
			return accountTaken("name")
		}
	}
	return err
}
