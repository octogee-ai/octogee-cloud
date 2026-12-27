package publicroutes

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

const limitedCommandBody = "command=%2Fui&token=cmd-tok&team_id=team1234567890123456789012&user_id=mmuid123456789012345678901&channel_id=chan1234567890123456789012"

func limitedCommandHandler(t *testing.T) (http.Handler, ed25519.PrivateKey, time.Time) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	now := time.UnixMilli(1_700_000_000_000)
	return NewMattermostCommandsHandler(MattermostCommandsDeps{
		Store:               newFakePublicStore(),
		RouterPublicKey:     string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})),
		CommandTokenMatches: func(context.Context, string, string, string) (bool, error) { return false, nil },
		APIPublicURL:        "https://api.example.com",
		Now:                 func() time.Time { return now },
	}), priv, now
}

func commandFrom(remoteAddr, forwardedFor string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/control-ui", strings.NewReader(limitedCommandBody))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.RemoteAddr = remoteAddr
	req.Header.Set("X-Forwarded-For", forwardedFor)
	return req
}

func serveCommand(h http.Handler, req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestControlUIRateLimitsUnsignedCallersByClientAddress(t *testing.T) {
	h, _, _ := limitedCommandHandler(t)
	for attempt := 0; attempt < 300; attempt++ {
		req := commandFrom(fmt.Sprintf("10.0.0.9:%d", 40000+attempt), "203.0.113.7, 198.51.100.1")
		if got := serveCommand(h, req).Code; got != http.StatusUnauthorized {
			t.Fatalf("attempt %d: status = %d, want %d", attempt+1, got, http.StatusUnauthorized)
		}
	}
	if got := serveCommand(h, commandFrom("10.0.0.9:50000", "203.0.113.7, 198.51.100.1")).Code; got != http.StatusTooManyRequests {
		t.Errorf("attempt 301: status = %d, want %d", got, http.StatusTooManyRequests)
	}
	if got := serveCommand(h, commandFrom("10.0.0.9:50001", "203.0.113.8, 198.51.100.1")).Code; got != http.StatusUnauthorized {
		t.Errorf("another client: status = %d, want %d", got, http.StatusUnauthorized)
	}
}

func TestControlUIRateLimitsSignedCommandsPerUser(t *testing.T) {
	h, priv, now := limitedCommandHandler(t)
	signed := func() *httptest.ResponseRecorder {
		req := commandFrom("10.0.0.9:40000", "203.0.113.7, 198.51.100.1")
		ts := strconv.FormatInt(now.UnixMilli(), 10)
		sum := sha256.Sum256([]byte(limitedCommandBody))
		sig := ed25519.Sign(priv, []byte("v1-mattermost-command\ncontrol-ui\n"+ts+"\n"+hex.EncodeToString(sum[:])))
		req.Header.Set("X-Octogee-Mattermost-Command", "control-ui")
		req.Header.Set("X-Octogee-Mattermost-Command-Timestamp", ts)
		req.Header.Set("X-Octogee-Mattermost-Command-Signature", hex.EncodeToString(sig))
		return serveCommand(h, req)
	}
	for attempt := 0; attempt < 6; attempt++ {
		if got := signed().Code; got != http.StatusForbidden {
			t.Fatalf("attempt %d: status = %d, want %d", attempt+1, got, http.StatusForbidden)
		}
	}
	res := signed()
	if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), "Too many /ui requests") {
		t.Errorf("attempt 7: status = %d body = %s, want the per-user limit reply", res.Code, res.Body.String())
	}
}
