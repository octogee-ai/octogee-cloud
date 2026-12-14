package octoproject

import (
	"context"
	"crypto/md5"
	"encoding/base64"
	"errors"
	"fmt"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"net/http"
	"net/http/httptest"
	"testing"
)

type pinnedClient struct {
	HydrationClient
	url     string
	project string
}

func (c pinnedClient) BlobMaterializationReadURL(_ context.Context, in fleetbroker.BlobMaterializationReadInput) (fleetbroker.BlobMaterialization, error) {
	if in.Workspace != (c.project == "") || in.Slug != "alice" || in.Path != c.project+"hello" || in.Size != 4 {
		return fleetbroker.BlobMaterialization{}, errors.New("unexpected identity")
	}
	digest := md5.Sum([]byte("data"))
	return fleetbroker.BlobMaterialization{Download: fleetbroker.BlobSignedURL{GCSPath: "customers/alice/" + in.Path, URL: c.url, Method: "GET"}, Generation: "1", Size: 4, MD5Hash: base64.StdEncoding.EncodeToString(digest[:])}, nil
}
func TestVerifyPinnedBlobs(t *testing.T) {
	for _, tc := range []struct {
		project, generation, contents string
		valid                         bool
	}{{"", "1", "data", true}, {"web", "1", "data", true}, {"web", "2", "data", false}, {"", "1", "fail", false}} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("x-goog-generation", tc.generation)
			_, _ = w.Write([]byte(tc.contents))
		}))
		client := pinnedClient{url: server.URL}
		if tc.project != "" {
			client.project = "projects/" + tc.project + "/"
		}
		manifest := fmt.Sprintf(`{"hello":{"size":4,"type":"blob","gcsPath":"customers/alice/%shello","mimeType":"text/plain","uploadedAt":"timestamp"}}`, client.project)
		err := VerifyPinnedBlobs(t.Context(), client, server.Client(), "alice", tc.project, manifest)
		server.Close()
		if (err == nil) != tc.valid {
			t.Fatalf("%v err %v", tc, err)
		}
	}
}
