package internalroutes

import (
	"context"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
)

const (
	giteaHTTPTokenTTL             = 5 * time.Minute
	giteaHTTPTokenRefreshMargin   = time.Minute
	maxScopedGitTokenCacheEntries = 4096
)

type scopedGitTokenEntry struct {
	token  *hosts.GiteaHTTPToken
	serial uint64
}

type scopedGitTokenCache struct {
	host *hosts.GiteaGitHost
	now  func() time.Time

	inFlight singleflight.Group
	mu       sync.Mutex
	entries  map[string]scopedGitTokenEntry
	serial   uint64
}

func newScopedGitTokenCache(host *hosts.GiteaGitHost, now func() time.Time) *scopedGitTokenCache {
	if now == nil {
		now = time.Now
	}
	return &scopedGitTokenCache{host: host, now: now, entries: map[string]scopedGitTokenEntry{}}
}

func scopedGitTokenIsFresh(token *hosts.GiteaHTTPToken, now time.Time) bool {
	return now.UnixMilli() < token.ExpiresAt-giteaHTTPTokenRefreshMargin.Milliseconds()
}

func (c *scopedGitTokenCache) cached(key string, now time.Time) *hosts.GiteaHTTPToken {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok {
		return nil
	}
	if !scopedGitTokenIsFresh(entry.token, now) {
		delete(c.entries, key)
		return nil
	}
	return entry.token
}

func (c *scopedGitTokenCache) remember(key string, token *hosts.GiteaHTTPToken, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for entryKey, entry := range c.entries {
		if !scopedGitTokenIsFresh(entry.token, now) {
			delete(c.entries, entryKey)
		}
	}
	for len(c.entries) >= maxScopedGitTokenCacheEntries {
		oldestKey, oldestSerial, found := "", uint64(0), false
		for entryKey, entry := range c.entries {
			if !found || entry.serial < oldestSerial {
				oldestKey, oldestSerial, found = entryKey, entry.serial, true
			}
		}
		delete(c.entries, oldestKey)
	}
	c.serial++
	c.entries[key] = scopedGitTokenEntry{token: token, serial: c.serial}
}

func (c *scopedGitTokenCache) issue(ctx context.Context, gatewayID, slug, scope string) (*hosts.GiteaHTTPToken, error) {
	key := gatewayID + "\x00" + slug + "\x00" + scope
	if token := c.cached(key, c.now()); token != nil {
		return token, nil
	}
	issued, err, _ := c.inFlight.Do(key, func() (any, error) {
		now := c.now()
		if token := c.cached(key, now); token != nil {
			return token, nil
		}
		token, err := c.host.IssueHTTPToken(context.WithoutCancel(ctx), slug, hosts.IssueGiteaHTTPTokenOptions{
			GatewayID: gatewayID,
			Scopes:    []string{scope},
			TTL:       giteaHTTPTokenTTL,
			Now:       now,
		})
		if err != nil {
			return nil, err
		}
		c.remember(key, token, now)
		return token, nil
	})
	if err != nil {
		return nil, err
	}
	return issued.(*hosts.GiteaHTTPToken), nil
}
