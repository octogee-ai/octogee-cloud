package surge

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

func TestTransferMaintainsForwardCustody(t *testing.T) {
	priv, _ := testKeyPair(t)
	for _, lose := range []bool{true, false} {
		var phases []string
		c := SurgeRuntimeClient{PrivateKey: priv, Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			var m map[string]any
			if err := json.NewDecoder(req.Body).Decode(&m); err != nil {
				t.Fatal(err)
			}
			if m["migrationId"] != "surge-gw-b" || m["slug"] != "alice" {
				t.Fatal("misdirected control call")
			}
			w := httptest.NewRecorder()
			phases = append(phases, req.URL.Path)
			switch req.URL.Path {
			case "/prepare-rsync-import/gw":
				w.WriteString(`{"port":4321,"certificatePem":"fixture"}`)
			case "/push-rsync-state/gw":
				if m["targetHost"] != "10.0.0.2" || m["targetPort"] != float64(4321) {
					t.Fatal("wrong import endpoint")
				}
				if m["mode"] == "keys" {
					w.WriteHeader(404)
					w.WriteString(`{"error":"no export paths"}`)
				} else if m["includeActivationManifest"] != true {
					t.Fatal("activation manifest omitted")
				}
			case "/finish-rsync-import/gw":
				w.WriteString("{}")
			}
			return w.Result(), nil
		})}
		in := SurgeUserTransferReq{GatewayID: "gw", Slug: "alice", SourcePod: SurgePod{UID: "a", PodIP: "10.0.0.1"}, TargetPod: SurgePod{UID: "b", PodIP: "10.0.0.2"}, MigrationID: "surge-gw-b"}
		err := c.TransferShared(context.Background(), in, func(context.Context) error {
			if lose && len(phases) > 0 {
				return errors.New("custody lost")
			}
			return nil
		})
		expected := []string{"/prepare-rsync-import/gw", "/push-rsync-state/gw", "/finish-rsync-import/gw"}
		if lose {
			if err == nil || len(phases) != 1 {
				t.Fatal("continued transfer after claim loss")
			}
		} else if err != nil || !slices.Equal(phases, append(expected, expected...)) {
			t.Fatalf("%v %v", phases, err)
		}
	}
}
