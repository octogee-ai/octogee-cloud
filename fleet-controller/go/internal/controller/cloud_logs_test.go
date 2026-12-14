package controller

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
)

func TestCloudLogsScope(t *testing.T) {
	for _, target := range []deploymentTarget{{}, {Environment: "test"}, {Environment: "test", ClusterProjectID: "other/views/all"}, {Environment: "local", ClusterProjectID: "fixture"}} {
		if newCloudLogs(target) != nil {
			t.Fatal("unexpected log reader")
		}
	}
	file := filepath.Join(t.TempDir(), "targets.json")
	if err := os.WriteFile(file, []byte(`{"targets":{"fixture":{"environment":"test","namespace":"ns-a","clusterProjectId":"cluster-a","artifactRegistry":{"projectId":"images","location":"region","repository":"repo"}}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"DEPLOYMENT_TARGET_ID": "fixture", "OCTOGEE_DEPLOYMENT_TARGETS": file}
	if _, _, err := deploymentAuthority(env, "ns-b"); err == nil {
		t.Fatal("unexpected namespace accepted")
	}
	target, _, err := deploymentAuthority(env, "ns-a")
	if err != nil {
		t.Fatal(err)
	}
	source, ok := newCloudLogs(target).(*cloudLogs)
	if !ok {
		t.Fatal("missing hosted logs")
	}
	source.tokens = compute.StaticTokenProvider{Token: "fixture"}
	calls := 0
	source.client.Transport = registryTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.Method != "POST" || req.URL.String() != logEntriesURL || req.Header.Get("Content-Type") != "application/json" || req.Header.Get("Authorization") != "Bearer fixture" {
			t.Fatal("unexpected request")
		}
		var got struct {
			ResourceNames   []string
			Filter, OrderBy string
			PageSize        int
			PageToken       *string
		}
		if err := json.NewDecoder(req.Body).Decode(&got); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got.ResourceNames, []string{"projects/cluster-a"}) || got.Filter != "fixture" || got.OrderBy != "timestamp desc" || got.PageSize != 1000 {
			t.Fatalf("bad scope %+v", got)
		}
		resp := &http.Response{StatusCode: 200, Header: http.Header{}}
		body := "{}"
		switch calls {
		case 1:
			if got.PageToken != nil {
				t.Fatal("token on first call")
			}
			body = `{"entries":[{"textPayload":"fixture"}],"nextPageToken":"next"}`
		case 2:
			if got.PageToken == nil || *got.PageToken != "next" {
				t.Fatal("missing page token")
			}
		case 3:
			resp.StatusCode = 307
			resp.Header.Set("Location", "https://other.invalid/")
		case 4:
			resp.StatusCode = 403
			body = "internal response"
		default:
			t.Fatal("unexpected request")
		}
		resp.Body = io.NopCloser(strings.NewReader(body))
		return resp, nil
	})
	list := func(page string) ([]any, string, error) {
		return source.List(context.Background(), "fixture", "timestamp desc", 1000, page)
	}
	entries, next, err := list("")
	if err != nil || len(entries) != 1 || next != "next" {
		t.Fatal("first page")
	}
	if entries, next, err = list(next); err != nil || len(entries) != 0 || next != "" {
		t.Fatal("last page")
	}
	for range 2 {
		if _, _, err = list(""); err == nil || strings.Contains(err.Error(), "internal response") {
			t.Fatal("unexpected failure handling")
		}
	}
	if calls != 4 {
		t.Fatal(calls)
	}
}
