package hosts

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// GatewaySweep tracks one leader's cursor only. Recompute liveness and the
// grace cutoff every minute, including when resuming a partially scanned page.
type GatewaySweep struct {
	page, index int
}

func staleWorkspaceKeys(keys []giteaPublicKey, live map[string]bool, cutoff time.Time) []int64 {
	protected := map[string]bool{}
	for _, key := range keys {
		if live[key.Title] {
			id, err := PublicKeyIdentity(key.Key)
			if err != nil {
				return nil
			}
			protected[id] = true
		}
	}
	var stale []int64
	for _, key := range keys {
		if !IsManagedGatewayKeyTitle(key.Title) || live[key.Title] || key.ID <= 0 {
			continue
		}
		created, err := time.Parse(time.RFC3339Nano, key.CreatedAt)
		if err != nil || created.After(cutoff) {
			continue
		}
		id, err := PublicKeyIdentity(key.Key)
		if err != nil || protected[id] {
			continue
		}
		stale = append(stale, key.ID)
	}
	return stale
}

// SweepGatewayKeys handles orphaned keys left after a holder disappeared.
// Only workspace accounts created by RegisterKey are in scope. An incomplete
// page is never sufficient evidence to remove a legacy alias of a live key.
func (g *GiteaGitHost) SweepGatewayKeys(ctx context.Context, cursor *GatewaySweep, owners map[string]bool, cutoff time.Time, mode string) (int, error) {
	if mode != "enforce" && mode != "dry-run" || cutoff.IsZero() {
		return 0, errors.New("invalid gateway key sweep options")
	}
	live := make(map[string]bool, len(owners))
	for owner := range owners {
		live[BuildGatewayKeyTitle(owner)] = true
	}
	if cursor.page == 0 {
		cursor.page = 1
	}
	const budget = 480
	calls, eligible := 0, 0
	var last time.Time
	call := func(method, path string) (*giteaResponse, error) {
		if !last.IsZero() {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Until(last.Add(100 * time.Millisecond))):
			}
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		calls++
		last = time.Now()
		return g.send(ctx, method, path, nil, nil)
	}
	for calls < budget {
		response, err := call(http.MethodGet, fmt.Sprintf("/admin/users?limit=%d&page=%d", giteaPageSize, cursor.page))
		if err != nil {
			return eligible, err
		}
		var users []struct{ Login string }
		if response.status != http.StatusOK || json.Unmarshal(response.raw, &users) != nil || users == nil {
			return eligible, errors.New("incomplete Gitea workspace inventory")
		}
		for ; cursor.index < len(users); cursor.index++ {
			name := users[cursor.index].Login
			if !strings.HasPrefix(name, GiteaUsername("")) || strings.ContainsAny(name, "/\\") {
				continue
			}
			var keys []giteaPublicKey
			for page := 1; ; page++ {
				if calls >= budget {
					return eligible, nil
				}
				r, err := call(http.MethodGet, fmt.Sprintf("/users/%s/keys?limit=%d&page=%d", url.PathEscape(name), giteaPageSize, page))
				if err != nil {
					return eligible, err
				}
				if r.status == http.StatusNotFound {
					keys = nil
					break
				}
				var entries []giteaPublicKey
				if r.status != http.StatusOK || json.Unmarshal(r.raw, &entries) != nil || entries == nil {
					return eligible, errors.New("incomplete Gitea workspace key list")
				}
				keys = append(keys, entries...)
				if len(entries) < giteaPageSize {
					break
				}
			}
			for _, id := range staleWorkspaceKeys(keys, live, cutoff) {
				eligible++
				if mode == "dry-run" {
					continue
				}
				if calls >= budget {
					return eligible, nil
				}
				r, err := call(http.MethodDelete, fmt.Sprintf("/admin/users/%s/keys/%d", url.PathEscape(name), id))
				if err != nil {
					return eligible, err
				}
				if !isStatusOK(r.status, http.StatusNotFound) {
					return eligible, errors.New("Gitea did not retire managed workspace key")
				}
			}
		}
		cursor.index = 0
		if len(users) < giteaPageSize {
			cursor.page = 1
			break
		}
		cursor.page++
	}
	return eligible, nil
}
