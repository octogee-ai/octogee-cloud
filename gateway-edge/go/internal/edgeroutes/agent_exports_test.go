package edgeroutes

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

type blockingExportRuntime struct {
	stubExportRuntime
	entered chan struct{}
	release chan struct{}
}

func (b *blockingExportRuntime) Preview(ctx context.Context, agentID, owner, repo string) (any, error) {
	if agentID == "octogee-alice-coach" {
		b.entered <- struct{}{}
		<-b.release
	}
	return b.stubExportRuntime.Preview(ctx, agentID, owner, repo)
}

func TestAgentExportsRunOneCaptureAtATime(t *testing.T) {
	rt := &blockingExportRuntime{entered: make(chan struct{}), release: make(chan struct{})}
	h := NewAgentExportsHandler(AgentExportsConfig{
		LocalGatewayID: func() string { return "gw-shared" },
		CreateRuntime:  func(string, string) AgentExportRuntime { return rt },
	})
	send := func(path, body string) *httptest.ResponseRecorder {
		req := WithGatewayID(httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)), "gw-shared")
		req.Header.Set("Authorization", "Bearer tok")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	preview := func(agent string) string {
		return `{"agentId":"` + agent + `","owner":"author","repo":"sample"}`
	}
	var wg sync.WaitGroup
	var first *httptest.ResponseRecorder
	wg.Go(func() { first = send("/preview", preview("octogee-alice-coach")) })
	<-rt.entered
	for path, body := range map[string]string{"/preview": preview("octogee-bruno-coach"), "/export-1/apply": `{"approvalHash":"` + strings.Repeat("a", 64) + `"}`} {
		busy := send(path, body)
		if busy.Code != http.StatusUnprocessableEntity || !strings.Contains(busy.Body.String(), `"export_preview_unavailable"`) || !strings.Contains(busy.Body.String(), "another export is in progress") {
			t.Fatalf("%s ran beside another export: %d %s", path, busy.Code, busy.Body.String())
		}
	}
	close(rt.release)
	wg.Wait()
	if first.Code != http.StatusOK {
		t.Fatal(first.Code, first.Body.String())
	}
	if next := send("/preview", preview("octogee-bruno-coach")); next.Code != http.StatusOK {
		t.Fatal("export slot not released", next.Code, next.Body.String())
	}
}
