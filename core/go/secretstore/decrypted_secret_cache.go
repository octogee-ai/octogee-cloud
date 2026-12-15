package secretstore

import (
	"sync"
	"time"
)

const (
	decryptedSecretTTL  = 10 * time.Minute
	maxDecryptedSecrets = 4096
)

type decryptedSecretKey struct {
	ciphertext    string
	secretContext string
}

type cachedDecryptedSecret struct {
	secret    DecryptedSecret
	expiresAt time.Time
}

type decryptedSecretCache struct {
	mu      sync.Mutex
	now     func() time.Time
	entries map[decryptedSecretKey]cachedDecryptedSecret
}

func newDecryptedSecretCache() *decryptedSecretCache {
	return &decryptedSecretCache{now: time.Now, entries: map[decryptedSecretKey]cachedDecryptedSecret{}}
}

func (c *decryptedSecretCache) get(ciphertext, secretContext string) (DecryptedSecret, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	key := decryptedSecretKey{ciphertext, secretContext}
	entry, ok := c.entries[key]
	if !ok {
		return DecryptedSecret{}, false
	}
	if !c.now().Before(entry.expiresAt) {
		delete(c.entries, key)
		return DecryptedSecret{}, false
	}
	return entry.secret, true
}

func (c *decryptedSecretCache) put(ciphertext, secretContext string, secret DecryptedSecret) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if len(c.entries) >= maxDecryptedSecrets {
		c.makeRoom(now)
	}
	c.entries[decryptedSecretKey{ciphertext, secretContext}] = cachedDecryptedSecret{secret, now.Add(decryptedSecretTTL)}
}

func (c *decryptedSecretCache) makeRoom(now time.Time) {
	for key, entry := range c.entries {
		if !now.Before(entry.expiresAt) {
			delete(c.entries, key)
		}
	}
	for key := range c.entries {
		if len(c.entries) < maxDecryptedSecrets {
			return
		}
		delete(c.entries, key)
	}
}
