package surge

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestConfirmSharedEvictionRequiresOriginalReceipt(t *testing.T) {
	key, _ := testKeyPair(t)
	pod := SurgePod{UID: "pod", PodIP: "10.0.0.1"}
	proof := SuspensionProof{UID: "owner", DeletionID: "deletion", PodUID: pod.UID, RetiredMigrationID: "mig-out", ReturnedMigrationID: "mig-back"}
	for _, test := range []string{"confirmed", "conflict", "old-supervisor", "wrong-pod", "removed", "wrong-return", "wrong-operation", "missing-status"} {
		t.Run(test, func(t *testing.T) {
			client := SurgeRuntimeClient{PrivateKey: key, Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				var input struct {
					MigrationID, Slug string
					Suspension        SuspensionProof
				}
				if req.URL.Path != "/unmount/shared-test" || req.Method != "POST" || json.NewDecoder(req.Body).Decode(&input) != nil || input.MigrationID != "suspend" || input.Slug != "fixture" || input.Suspension != proof {
					t.Fatal("invalid suspension confirmation request")
				}
				w := httptest.NewRecorder()
				ack := map[string]any{"migrationId": "suspend", "slug": "fixture", "unmounted": false, "suspension": input.Suspension}
				switch test {
				case "conflict":
					w.WriteHeader(409)
				case "old-supervisor":
					delete(ack, "suspension")
				case "wrong-pod":
					input.Suspension.PodUID = "other"
					ack["suspension"] = input.Suspension
				case "wrong-return":
					input.Suspension.ReturnedMigrationID = "mig-other"
					ack["suspension"] = input.Suspension
				case "removed":
					ack["unmounted"] = true
				case "wrong-operation":
					ack["migrationId"] = "mig-out"
				case "missing-status":
					delete(ack, "unmounted")
				}
				if err := json.NewEncoder(w).Encode(ack); err != nil {
					t.Fatal(err)
				}
				return w.Result(), nil
			})}
			err := client.ConfirmSharedEviction(t.Context(), pod, "shared-test", "suspend", "fixture", proof)
			if (err == nil) != (test == "confirmed") {
				t.Fatalf("confirmation error %v", err)
			}
		})
	}
}
