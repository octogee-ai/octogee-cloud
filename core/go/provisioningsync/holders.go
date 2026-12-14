package provisioningsync

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// GitHolderSnapshot keeps the service's database timestamp with the inventory.
// A new registration after that read must survive a later retirement request.
type GitHolderSnapshot struct {
	Holders []struct{ Holder, GatewayID string }
	AsOf    time.Time
}

func (s *Sync) GitHolders(ctx context.Context) (GitHolderSnapshot, error) {
	var snapshot GitHolderSnapshot
	if err := s.request(ctx, http.MethodGet, "/v1/git-key-holders", nil, nil, "", &snapshot); err != nil {
		return GitHolderSnapshot{}, err
	}
	if snapshot.Holders == nil || snapshot.AsOf.IsZero() {
		return GitHolderSnapshot{}, errResponse
	}
	for _, row := range snapshot.Holders {
		id, name, ok := strings.Cut(row.Holder, "/")
		if !ok || id == "" || id != row.GatewayID || name == "" || strings.Contains(name, "/") {
			return GitHolderSnapshot{}, errResponse
		}
	}
	return snapshot, nil
}

func (s *Sync) ReleaseAbsentHolder(ctx context.Context, holder string, asOf time.Time) error {
	if asOf.IsZero() || strings.Count(holder, "/") != 1 {
		return errResponse
	}
	var result struct{ Remaining *int }
	if err := s.request(ctx, http.MethodDelete, "/v1/git-key-holders/"+url.PathEscape(holder), nil, object{"putBefore": asOf.UTC().Format(time.RFC3339Nano)}, "", &result); err != nil {
		return err
	}
	if result.Remaining == nil || *result.Remaining < 0 {
		return errResponse
	}
	return nil
}
