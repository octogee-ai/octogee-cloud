package fleetbroker

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestS3Listing(t *testing.T) {
	const prefix = "customers/alice/projects/demo/.issue-assets/1/"
	var deletes atomic.Int32
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "DELETE" {
			if r.URL.Path != "/projects/"+prefix+"part1" && r.URL.Path != "/projects/"+prefix+"part2" {
				t.Error("unexpected deletion")
			}
			deletes.Add(1)
			return
		}
		q := r.URL.Query()
		if q.Get("prefix") != prefix {
			fmt.Fprint(w, "<ListBucketResult><Contents><Key>unrelated</Key></Contents></ListBucketResult>")
			return
		}
		if r.URL.Path != "/projects" || q.Get("list-type") != "2" || r.Header.Get("Authorization") == "" {
			t.Error("incorrect bucket or missing auth")
		}
		switch q.Get("continuation-token") {
		case "":
			fmt.Fprintf(w, "<ListBucketResult><IsTruncated>true</IsTruncated><NextContinuationToken>next+page</NextContinuationToken><Contents><Key>%spart1</Key></Contents></ListBucketResult>", prefix)
		case "next+page":
			fmt.Fprintf(w, "<ListBucketResult><Contents><Key>%spart2</Key></Contents></ListBucketResult>", prefix)
		default:
			t.Error("unexpected token")
		}
	}))
	defer remote.Close()
	store, err := NewS3BlobStore(S3BlobStoreOptions{Endpoint: remote.URL, Bucket: "projects", WorkspaceBucket: "workspace"})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.DeletePrefix(t.Context(), prefix); err != nil || deletes.Load() != 2 {
		t.Fatal(err, deletes.Load())
	}
	if err := store.DeletePrefix(t.Context(), "customers/alice/"); err == nil || deletes.Load() != 2 {
		t.Fatal("unexpected deletion outside prefix")
	}
}
