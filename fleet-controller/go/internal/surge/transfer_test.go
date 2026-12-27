package surge

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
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
				w.WriteString(`{"migrationId":"surge-gw-b","slug":"alice","imported":true,"port":4321,"certificatePem":"fixture"}`)
			case "/push-rsync-state/gw":
				if m["targetHost"] != "10.0.0.2" || m["targetPort"] != float64(4321) {
					t.Fatal("wrong import endpoint")
				}
				if m["mode"] == "keys" {
					w.WriteHeader(404)
					w.WriteString(`{"error":"no export paths"}`)
				} else if m["includeActivationManifest"] != true {
					t.Fatal("activation manifest omitted")
				} else {
					w.WriteString(`{"migrationId":"surge-gw-b","slug":"alice","imported":true}`)
				}
			case "/finish-rsync-import/gw":
				w.WriteString(`{"migrationId":"surge-gw-b","slug":"alice","imported":true}`)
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

func TestCrossGatewayTransfer(t *testing.T) {
	priv, _ := testKeyPair(t)
	for _, fail := range []string{"", "prepare", "stores", "finish", "lost", "rejected", "finished"} {
		var phases []string
		in := SurgeUserTransferReq{GatewayID: "dest", Slug: "alice", MigrationID: "mig-op", SourcePod: SurgePod{UID: "one", PodIP: "10.0.0.1"}, TargetPod: SurgePod{UID: "two", PodIP: "10.0.0.2"}}
		client := SurgeRuntimeClient{PrivateKey: priv, Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			var body map[string]any
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			phase := body["rpcPhase"].(string)
			phases = append(phases, phase)
			gw, host := "dest", "10.0.0.2"
			if phase == "push-rsync-state" {
				gw, host = "source", "10.0.0.1"
				if body["includeActivationManifest"] != true || body["transferAttemptId"] != nil {
					t.Fatal("invalid source export")
				}
			} else if body["transferAttemptId"] != "attempt" {
				t.Fatal("missing attempt fence")
			}
			if req.URL.Path != "/"+phase+"/"+gw || req.URL.Hostname() != host || body["configTransferMode"] != nil {
				t.Fatal("incorrect cross-gateway request")
			}
			w := httptest.NewRecorder()
			if phase == "prepare-rsync-import" && body["transferAttempt"] != float64(1) {
				t.Fatal("missing transfer attempt")
			}
			if phase == "abort-rsync-import" {
				w.WriteString(`{"migrationId":"mig-op","slug":"alice","imported":false}`)
			} else if fail == "finished" {
				w.WriteString(`{"migrationId":"mig-op","slug":"alice","imported":true,"finished":true}`)
			} else if fail == "rejected" && phase == "finish-rsync-import" {
				w.WriteHeader(http.StatusConflict)
				w.WriteString(`{"error":"busy"}`)
			} else if fail == "prepare" && phase == "prepare-rsync-import" || fail == "finish" && phase == "finish-rsync-import" {
				w.WriteString(`{"migrationId":"stale","slug":"alice","imported":true}`)
			} else {
				w.WriteString(`{"migrationId":"mig-op","slug":"alice","imported":true,"certificatePem":"fixture","port":4321}`)
			}
			return w.Result(), nil
		})}
		claim := TransferAttempt{SourceGatewayID: "source", Claim: platformstate.MigrationTransferClaim{Attempt: 1, AttemptID: "attempt", LeaseOwner: "controller"}, PrepareStores: func(context.Context) error {
			phases = append(phases, "stores")
			if fail == "stores" {
				return errors.New("ownership changed")
			}
			return nil
		}}
		err := client.TransferAcross(context.Background(), in, "final", claim, func(context.Context) error {
			if fail == "lost" && len(phases) > 0 {
				return errors.New("claim lost")
			}
			return nil
		})
		expected := []string{"prepare-rsync-import", "push-rsync-state", "stores", "finish-rsync-import"}
		switch fail {
		case "prepare", "lost", "finished":
			expected = expected[:1]
		case "stores":
			expected = append(expected[:3], "abort-rsync-import")
		case "rejected":
			var remote *SchedulerError
			if !errors.As(err, &remote) || remote.Status != http.StatusConflict || !strings.HasPrefix(err.Error(), "transfer final finish-rsync-import:") {
				t.Fatalf("missing final transfer stage or remote error: %v", err)
			}
			fallthrough
		case "finish":
			expected = append(expected, "abort-rsync-import")
		}
		if (err == nil) != (fail == "" || fail == "finished") || !slices.Equal(phases, expected) {
			t.Fatalf("%s: %v %v", fail, phases, err)
		}
	}
}

func TestResumePendingBuilderHandoff(t *testing.T) {
	priv, _ := testKeyPair(t)
	for _, scenario := range []string{"resume", "lost-ack", "held", "lost-claim", "pending", "bad-read", "superseded", "deadline"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var prepares, pushes, stores, finishes, reads, acks int
				client := SurgeRuntimeClient{PrivateKey: priv, Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					body := map[string]any{}
					if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
						t.Fatal(err)
					}
					w := httptest.NewRecorder()
					ok := `{"migrationId":"mig-op","slug":"alice","imported":true,"certificatePem":"fixture","port":4321}`
					switch body["rpcPhase"] {
					case "prepare-rsync-import":
						prepares++
						w.WriteString(ok)
					case "push-rsync-state":
						pushes++
						w.WriteString(ok)
					case "finish-rsync-import":
						if body["transferAttemptId"] != "same" || body["preserveSource"] != true || body["acknowledgeBuilderHandoff"] != true || body["loadStrategy"] != "expedited" {
							t.Fatal("changed builder finish")
						}
						if body["readBuilderHandoffOnly"] == true {
							reads++
							if scenario != "lost-ack" {
								if scenario == "superseded" {
									w.WriteHeader(404)
									w.WriteString(`{"error":"superseded transfer attempt"}`)
									return w.Result(), nil
								}
								if scenario == "bad-read" {
									w.WriteHeader(409)
								} else {
									w.WriteHeader(404)
								}
								w.WriteString(`{"error":"Builder handoff acknowledgment unavailable"}`)
								return w.Result(), nil
							}
						} else {
							finishes++
							if scenario == "deadline" {
								time.Sleep(45*time.Minute - 500*time.Millisecond)
							}
							if finishes == 1 || scenario == "pending" {
								w.WriteHeader(409)
								if scenario == "held" {
									w.WriteString(`{"error":"migration import busy or held"}`)
								} else {
									w.WriteString(`{"error":"builder handoff pending"}`)
								}
								return w.Result(), nil
							}
						}
						w.WriteString(`{"migrationId":"mig-op","slug":"alice","imported":true,"builderHandoff":{"transferAttemptId":"same"}}`)
					default:
						t.Fatal("unexpected abort or new RPC")
					}
					return w.Result(), nil
				})}
				in := SurgeUserTransferReq{GatewayID: "dest", Slug: "alice", MigrationID: "mig-op", SourcePod: SurgePod{UID: "one", PodIP: "10.0.0.1"}, TargetPod: SurgePod{UID: "two", PodIP: "10.0.0.2"}}
				attempt := TransferAttempt{SourceGatewayID: "source", PreserveSource: true, Claim: platformstate.MigrationTransferClaim{Attempt: 1, AttemptID: "same", LeaseOwner: "control"}, PrepareStores: func(context.Context) error { stores++; return nil }, BuilderAck: func(ack map[string]any) error {
					if ack["transferAttemptId"] != "same" {
						t.Fatal("wrong ACK")
					}
					acks++
					return nil
				}}
				err := client.TransferAcross(t.Context(), in, "final", attempt, func(context.Context) error {
					if scenario == "lost-claim" && reads > 0 {
						return errors.New("lost claim")
					}
					return nil
				})
				want, success := 1, scenario == "resume" || scenario == "lost-ack"
				if scenario == "resume" {
					want = 2
				}
				if scenario == "pending" {
					want = 6
				}
				if (err == nil) != success || prepares != 1 || pushes != 1 || stores != 1 || finishes != want || reads < 1 || acks != 0 && !success || acks != 1 && success {
					t.Fatal(err, prepares, pushes, stores, finishes, reads, acks)
				}
			})
		})
	}
}

func TestOperatorRebindSignedOnlyToTarget(t *testing.T) {
	key, _ := testKeyPair(t)
	in := SurgeUserTransferReq{GatewayID: "dest", Slug: "alice", MigrationID: "mig-move", SourcePod: SurgePod{UID: "one", PodIP: "10.0.0.1"}, TargetPod: SurgePod{UID: "two", PodIP: "10.0.0.2"}}
	attempt := TransferAttempt{
		SourceGatewayID: "shared-a", PreserveSource: true,
		OperatorRebind: &OperatorRebind{UID: "u1", LeaseID: "operator-lease", SourceGatewayID: "shared-a", TargetPodUID: "two", SourceEpoch: 9, ClaimStartedAt: 123},
		Claim:          platformstate.MigrationTransferClaim{Attempt: 1, AttemptID: "attempt", LeaseOwner: "control"},
		PrepareStores:  func(context.Context) error { return nil },
		BuilderAck:     func(map[string]any) error { return nil },
	}
	var proofs []string
	c := SurgeRuntimeClient{PrivateKey: key, Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		var body map[string]any
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if raw, present := body["operatorRebind"]; present {
			proof, ok := raw.(map[string]any)
			if !ok || req.URL.Path != "/finish-rsync-import/dest" || body["preserveSource"] != true ||
				len(proof) != 6 || proof["uid"] != "u1" || proof["leaseId"] != "operator-lease" ||
				proof["targetPodUid"] != "two" || proof["sourceGatewayId"] != "shared-a" || proof["sourceEpoch"] != float64(9) || proof["claimStartedAt"] != float64(123) {
				t.Fatal("misdirected or malformed rebind proof")
			}
			proofs = append(proofs, body["mode"].(string))
		}
		w := httptest.NewRecorder()
		w.WriteString(`{"migrationId":"mig-move","slug":"alice","imported":true,"certificatePem":"fixture","port":4321,"builderHandoff":{"transferAttemptId":"attempt"}}`)
		return w.Result(), nil
	})}
	for _, mode := range []string{"keys", "pre", "final"} {
		if err := c.TransferAcross(t.Context(), in, mode, attempt, func(context.Context) error { return nil }); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(proofs, []string{"pre", "final"}) {
		t.Fatalf("unexpected proof delivery: %v", proofs)
	}
}

func TestHeldBuilderFinalTransferOmitsPreserveSourceAndLoadStrategy(t *testing.T) {
	priv, _ := testKeyPair(t)
	in := SurgeUserTransferReq{
		GatewayID: "dest", Slug: "alice", MigrationID: "mig-builder-activate-dest-g26",
		SourcePod: SurgePod{UID: "one", PodIP: "10.0.0.1"},
		TargetPod: SurgePod{UID: "two", PodIP: "10.0.0.2"},
	}
	baseClaim := platformstate.MigrationTransferClaim{Attempt: 1, AttemptID: "attempt-held", LeaseOwner: "control"}

	// Invalid TargetHeld combinations must be rejected at TransferAcross validation.
	noopClient := SurgeRuntimeClient{PrivateKey: priv}
	for _, bad := range []struct {
		name    string
		mode    string
		attempt TransferAttempt
	}{
		{
			name:    "pre mode cannot set TargetHeld",
			mode:    "pre",
			attempt: TransferAttempt{SourceGatewayID: "shared-a", PreserveSource: true, TargetHeld: true, Claim: baseClaim},
		},
		{
			name:    "TargetHeld requires PreserveSource builder authority",
			mode:    "final",
			attempt: TransferAttempt{SourceGatewayID: "shared-a", PreserveSource: false, TargetHeld: true, Claim: baseClaim, PrepareStores: func(context.Context) error { return nil }},
		},
		{
			name: "TargetHeld cannot combine with OperatorRebind",
			mode: "final",
			attempt: TransferAttempt{
				SourceGatewayID: "shared-a", PreserveSource: true, TargetHeld: true,
				OperatorRebind: &OperatorRebind{UID: "u1", LeaseID: "operator-1", SourceGatewayID: "shared-a", TargetPodUID: "two", SourceEpoch: 1, ClaimStartedAt: 10},
				Claim:          baseClaim,
				PrepareStores:  func(context.Context) error { return nil },
			},
		},
	} {
		t.Run(bad.name, func(t *testing.T) {
			if err := noopClient.TransferAcross(t.Context(), in, bad.mode, bad.attempt, func(context.Context) error { return nil }); err == nil {
				t.Fatalf("expected invalid cross-gateway transfer claim error for %s", bad.name)
			}
		})
	}

	// Held final Builder transfer omits preserveSource and loadStrategy, sends acknowledgeBuilderHandoff=true,
	// preserves lost-ACK readBuilderHandoffOnly recovery, and delivers BuilderAck.
	synctest.Test(t, func(t *testing.T) {
		var finishes, reads, acks int
		client := SurgeRuntimeClient{PrivateKey: priv, Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			body := map[string]any{}
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			w := httptest.NewRecorder()
			ok := `{"migrationId":"mig-builder-activate-dest-g26","slug":"alice","imported":true,"certificatePem":"fixture","port":4321}`
			switch body["rpcPhase"] {
			case "prepare-rsync-import", "push-rsync-state":
				w.WriteString(ok)
			case "finish-rsync-import":
				if _, hasPreserve := body["preserveSource"]; hasPreserve {
					t.Fatalf("expected held final finish-rsync-import to omit preserveSource, got %v", body)
				}
				if _, hasLoad := body["loadStrategy"]; hasLoad {
					t.Fatalf("expected held final finish-rsync-import to omit loadStrategy, got %v", body)
				}
				if _, hasRebind := body["operatorRebind"]; hasRebind {
					t.Fatalf("expected held final finish-rsync-import to omit operatorRebind, got %v", body)
				}
				if body["acknowledgeBuilderHandoff"] != true || body["transferAttemptId"] != "attempt-held" {
					t.Fatalf("expected acknowledgeBuilderHandoff=true and transferAttemptId, got %v", body)
				}
				if body["readBuilderHandoffOnly"] == true {
					reads++
					w.WriteString(`{"migrationId":"mig-builder-activate-dest-g26","slug":"alice","imported":true,"builderHandoff":{"transferAttemptId":"attempt-held"}}`)
					return w.Result(), nil
				}
				finishes++
				w.WriteHeader(http.StatusConflict)
				w.WriteString(`{"error":"builder handoff pending"}`)
			default:
				t.Fatalf("unexpected RPC phase %v", body["rpcPhase"])
			}
			return w.Result(), nil
		})}
		attempt := TransferAttempt{
			SourceGatewayID: "shared-a",
			PreserveSource:  true,
			TargetHeld:      true,
			Claim:           baseClaim,
			PrepareStores:   func(context.Context) error { return nil },
			BuilderAck: func(ack map[string]any) error {
				if ack["transferAttemptId"] != "attempt-held" {
					t.Fatalf("unexpected builderHandoff ACK: %v", ack)
				}
				acks++
				return nil
			},
		}
		if err := client.TransferAcross(t.Context(), in, "final", attempt, func(context.Context) error { return nil }); err != nil {
			t.Fatalf("expected held final Builder transfer to succeed, got %v", err)
		}
		if finishes != 1 || reads != 1 || acks != 1 {
			t.Fatalf("expected finishes=1 reads=1 acks=1, got %d %d %d", finishes, reads, acks)
		}
	})
}
