package openclawcontrol

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

type brokerTransport func(*http.Request) (*http.Response, error)

func (f brokerTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Model headers arriving before the session grant has been delivered.
type streamingGrant struct {
	ctx context.Context
	io.Reader
}

func (g streamingGrant) Read(b []byte) (int, error) {
	if err := g.ctx.Err(); err != nil {
		return 0, err
	}
	return g.Reader.Read(b)
}

func TestBrokerConsumesGrantBeforeCancel(t *testing.T) {
	client := &http.Client{Transport: brokerTransport(func(r *http.Request) (*http.Response, error) {
		status, body := 200, `{"kind":"redeemable","uid":"user","gatewayId":"gw1","workspaceSlug":"alice","revisionId":"gw1","expiresAt":1700003600000}`
		switch r.URL.Path {
		case "/internal/openclaw-control/redeem":
		case "/internal/openclaw-control/authorize":
			status, body = 204, ""
		default:
			t.Fatal(r.URL.Path)
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(streamingGrant{r.Context(), strings.NewReader(body)})}, nil
	})}
	broker := NewHTTPBroker("https://api.example.test", client, t.TempDir()+"/no-token", func(string) string { return "" })
	grant, err := broker.Redeem(context.Background(), "synthetic", "session", "gw1", "gw1")
	if err != nil || grant == nil || grant.ExpiresAt != 1700003600000 {
		t.Fatalf("grant=%v err=%v", grant, err)
	}
	ok, err := broker.Authorize(context.Background(), "session", "gw1", "gw1")
	if err != nil || !ok {
		t.Fatalf("authorized=%v err=%v", ok, err)
	}
}
