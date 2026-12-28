package helm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

func TestUpsertInstanceCleansUpOrphanedTurnCapabilitySecretWhenRetirementRaces(t *testing.T) {
	const (
		ns        = "octogee"
		gatewayID = "gw-race"
	)
	authSecretPath := "/api/v1/namespaces/" + ns + "/secrets/" + kube.DefaultGatewayAuthSecretName(gatewayID)
	turnSecretName := kube.DefaultGatewayTurnCapabilitySecretName(gatewayID)
	turnSecretPath := "/api/v1/namespaces/" + ns + "/secrets/" + turnSecretName

	var (
		mu             sync.Mutex
		secrets        = map[string]map[string]any{}
		nextUID        int
		authEnsured    = make(chan struct{})
		releaseUpsert  = make(chan struct{})
		retired        bool
		deletePreconds []string
		helmCalls      int
	)

	// Pre-populate both gateway secrets as they exist before retirement runs.
	secrets[authSecretPath] = map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata":   map[string]any{"name": kube.DefaultGatewayAuthSecretName(gatewayID), "namespace": ns, "uid": "auth-uid-1"},
		"type":       "Opaque",
		"data":       map[string]any{"token": "dG9rZW4tMQ=="},
	}
	origTurnDoc, _, _ := makeTestTurnSecret(t, turnSecretName, ns, gatewayID)
	origTurnDoc["metadata"].(map[string]any)["uid"] = "turn-uid-orig"
	secrets[turnSecretPath] = origTurnDoc

	pausedOnce := false
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		// Pause the stale upsert right after it finishes reading/ensuring the auth
		// secret, before it reads/creates the turn capability secret.
		if req.Method == http.MethodGet && req.URL.Path == turnSecretPath {
			mu.Lock()
			shouldPause := !pausedOnce
			pausedOnce = true
			mu.Unlock()
			if shouldPause {
				close(authEnsured)
				<-releaseUpsert
			}
		}

		mu.Lock()
		defer mu.Unlock()
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")

		switch req.Method {
		case http.MethodGet:
			if doc, ok := secrets[req.URL.Path]; ok {
				rec.WriteHeader(http.StatusOK)
				_ = json.NewEncoder(rec).Encode(doc)
				return rec.Result(), nil
			}
			rec.WriteHeader(http.StatusNotFound)
			return rec.Result(), nil

		case http.MethodPost:
			var body map[string]any
			raw, _ := io.ReadAll(req.Body)
			_ = json.Unmarshal(raw, &body)
			meta, _ := body["metadata"].(map[string]any)
			name, _ := meta["name"].(string)
			path := req.URL.Path + "/" + name
			if _, exists := secrets[path]; exists {
				rec.WriteHeader(http.StatusConflict)
				_ = json.NewEncoder(rec).Encode(map[string]any{"kind": "Status", "status": "Failure", "reason": "AlreadyExists"})
				return rec.Result(), nil
			}
			nextUID++
			meta["uid"] = fmt.Sprintf("recreated-uid-%d", nextUID)
			meta["resourceVersion"] = fmt.Sprintf("%d", nextUID*10)
			secrets[path] = body
			rec.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(rec).Encode(body)
			return rec.Result(), nil

		case http.MethodDelete:
			var opts map[string]any
			raw, _ := io.ReadAll(req.Body)
			if len(raw) > 0 {
				_ = json.Unmarshal(raw, &opts)
			}
			existing, ok := secrets[req.URL.Path]
			if !ok {
				rec.WriteHeader(http.StatusNotFound)
				return rec.Result(), nil
			}
			if pre, _ := opts["preconditions"].(map[string]any); pre != nil {
				wantUID, _ := pre["uid"].(string)
				wantRV, _ := pre["resourceVersion"].(string)
				deletePreconds = append(deletePreconds, wantUID+"@"+wantRV)
				gotUID, _ := existing["metadata"].(map[string]any)["uid"].(string)
				gotRV, _ := existing["metadata"].(map[string]any)["resourceVersion"].(string)
				if (wantUID != "" && gotUID != wantUID) || (wantRV != "" && gotRV != wantRV) {
					rec.WriteHeader(http.StatusConflict)
					_ = json.NewEncoder(rec).Encode(map[string]any{"kind": "Status", "status": "Failure", "reason": "Conflict"})
					return rec.Result(), nil
				}
			}
			delete(secrets, req.URL.Path)
			rec.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(rec).Encode(map[string]any{"kind": "Status", "status": "Success"})
			return rec.Result(), nil

		default:
			rec.WriteHeader(http.StatusMethodNotAllowed)
			return rec.Result(), nil
		}
	})

	tr, err := kube.NewRoundTripperTransport((&url.URL{Scheme: "https", Host: "kubernetes.default.svc"}).String(), "tok", rt, nil)
	if err != nil {
		t.Fatal(err)
	}
	client := kube.NewClient(ns, tr)
	errStaleRevision := fmt.Errorf("gateway changed during turn capability key registration: %w", &platformstate.FenceMismatchError{
		Record:   platformstate.RecordKey{Aggregate: "gateways", Key: gatewayID},
		Fence:    "revision",
		Expected: "rev-1",
		Actual:   "rev-2",
	})

	runner := NewSubprocessRunner(RunnerDeps{
		AuthEnsurer: &kube.AuthSecretEnsurer{Client: client},
		RegisterTurnPublicKey: func(_ context.Context, gwID, expectedRev, pubPEM, kid string) error {
			mu.Lock()
			isRetired := retired
			mu.Unlock()
			if isRetired {
				return errStaleRevision
			}
			return nil
		},
		InspectTurnCapabilityState: func(_ context.Context, _ string) (TurnCapabilityGatewayState, error) {
			return TurnCapabilityGatewayState{GatewayExists: false}, nil
		},
		RunHelm: func(_ context.Context, _ []string, _ int) (SubprocessResult, error) {
			mu.Lock()
			helmCalls++
			mu.Unlock()
			return SubprocessResult{Code: 0}, nil
		},
	})

	errCh := make(chan error, 1)
	go func() {
		errCh <- runner.UpsertInstance(context.Background(), UpsertInstanceOpts{
			Namespace:           ns,
			GatewayID:           gatewayID,
			GatewayRootRevision: "rev-1",
			ImageRepository:     "ghcr.io/octogee-ai/gateway",
			ImageTag:            "sha-abc",
			ChartPath:           "/charts/gw",
			GatewayClass:        "isolated",
		})
	}()

	// Wait until the stale upsert pauses after ensuring the auth secret.
	<-authEnsured

	// Simulate retirement deleting both gateway secrets and advancing/retiring the root.
	mu.Lock()
	delete(secrets, authSecretPath)
	delete(secrets, turnSecretPath)
	retired = true
	mu.Unlock()

	// Resume the stale upsert.
	close(releaseUpsert)

	upsertErr := <-errCh
	if !errors.Is(upsertErr, errStaleRevision) {
		t.Fatalf("expected revision fence error from stale upsert, got: %v", upsertErr)
	}

	mu.Lock()
	defer mu.Unlock()
	if _, stillPresent := secrets[turnSecretPath]; stillPresent {
		t.Fatal("stale upsert left orphaned turn capability Secret behind after retirement")
	}
	if _, authPresent := secrets[authSecretPath]; authPresent {
		t.Fatal("expected auth secret to remain deleted after retirement")
	}
	if len(deletePreconds) != 1 || deletePreconds[0] != "recreated-uid-1@10" {
		t.Fatalf("expected UID+RV preconditioned cleanup delete for recreated-uid-1@10, got %v", deletePreconds)
	}
	if helmCalls != 0 {
		t.Fatalf("must not invoke helm after stale key registration failure, got %d call(s)", helmCalls)
	}
}

func TestUpsertInstanceTurnSecretCleanupProtectsNewerSecretAndExistingSecret(t *testing.T) {
	const (
		ns        = "octogee"
		gatewayID = "gw-protect"
	)
	turnSecretName := kube.DefaultGatewayTurnCapabilitySecretName(gatewayID)
	turnSecretPath := "/api/v1/namespaces/" + ns + "/secrets/" + turnSecretName
	errFence := fmt.Errorf("gateway changed: %w", &platformstate.FenceMismatchError{
		Record:   platformstate.RecordKey{Aggregate: "gateways", Key: gatewayID},
		Fence:    "revision",
		Expected: "rev-1",
		Actual:   "rev-2",
	})

	t.Run("UID precondition never deletes a newer valid Secret", func(t *testing.T) {
		var (
			mu             sync.Mutex
			secrets        = map[string]map[string]any{}
			deletePreconds []string
		)
		rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			mu.Lock()
			defer mu.Unlock()
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/json")
			switch req.Method {
			case http.MethodGet:
				if doc, ok := secrets[req.URL.Path]; ok {
					rec.WriteHeader(http.StatusOK)
					_ = json.NewEncoder(rec).Encode(doc)
					return rec.Result(), nil
				}
				rec.WriteHeader(http.StatusNotFound)
				return rec.Result(), nil
			case http.MethodPost:
				var body map[string]any
				raw, _ := io.ReadAll(req.Body)
				_ = json.Unmarshal(raw, &body)
				meta := body["metadata"].(map[string]any)
				name := meta["name"].(string)
				meta["uid"] = "stale-uid-1"
				meta["resourceVersion"] = "10"
				secrets[req.URL.Path+"/"+name] = body
				rec.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(rec).Encode(body)
				return rec.Result(), nil
			case http.MethodDelete:
				var opts map[string]any
				raw, _ := io.ReadAll(req.Body)
				_ = json.Unmarshal(raw, &opts)
				pre := opts["preconditions"].(map[string]any)
				wantUID, _ := pre["uid"].(string)
				wantRV, _ := pre["resourceVersion"].(string)
				deletePreconds = append(deletePreconds, wantUID+"@"+wantRV)
				meta := secrets[req.URL.Path]["metadata"].(map[string]any)
				gotUID, _ := meta["uid"].(string)
				gotRV, _ := meta["resourceVersion"].(string)
				if gotUID != wantUID || (wantRV != "" && gotRV != wantRV) {
					rec.WriteHeader(http.StatusConflict)
					_ = json.NewEncoder(rec).Encode(map[string]any{"kind": "Status", "status": "Failure", "reason": "Conflict"})
					return rec.Result(), nil
				}
				delete(secrets, req.URL.Path)
				rec.WriteHeader(http.StatusOK)
				return rec.Result(), nil
			default:
				rec.WriteHeader(http.StatusMethodNotAllowed)
				return rec.Result(), nil
			}
		})
		tr, err := kube.NewRoundTripperTransport((&url.URL{Scheme: "https", Host: "kubernetes.default.svc"}).String(), "tok", rt, nil)
		if err != nil {
			t.Fatal(err)
		}
		newerDoc, _, _ := makeTestTurnSecret(t, turnSecretName, ns, gatewayID)
		newerDoc["metadata"].(map[string]any)["uid"] = "newer-valid-uid-2"
		newerDoc["metadata"].(map[string]any)["resourceVersion"] = "20"

		runner := NewSubprocessRunner(RunnerDeps{
			AuthEnsurer: &kube.AuthSecretEnsurer{Client: kube.NewClient(ns, tr)},
			RegisterTurnPublicKey: func(_ context.Context, _, _, _, _ string) error {
				// Before cleanup runs, a newer gateway incarnation replaces the Secret.
				mu.Lock()
				secrets[turnSecretPath] = newerDoc
				mu.Unlock()
				return errFence
			},
			InspectTurnCapabilityState: func(_ context.Context, _ string) (TurnCapabilityGatewayState, error) {
				return TurnCapabilityGatewayState{GatewayExists: false}, nil
			},
		})
		err = runner.UpsertInstance(context.Background(), UpsertInstanceOpts{
			Namespace:           ns,
			GatewayID:           gatewayID,
			GatewayRootRevision: "rev-1",
		})
		if !errors.Is(err, errFence) {
			t.Fatalf("expected registration error, got %v", err)
		}
		if len(deletePreconds) != 2 {
			t.Fatalf("expected UID+RV preconditioned deletes for turn+auth secrets, got %v", deletePreconds)
		}
		got, ok := secrets[turnSecretPath]
		if !ok || got["metadata"].(map[string]any)["uid"] != "newer-valid-uid-2" {
			t.Fatalf("newer valid Secret must remain intact, got %#v", got)
		}
	})

	t.Run("overlapping upsert adopting same UID+RV preserves active turn secret", func(t *testing.T) {
		var (
			mu          sync.Mutex
			secrets     = map[string]map[string]any{}
			deleteCalls int
			adoptedKID  string
		)
		rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			mu.Lock()
			defer mu.Unlock()
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/json")
			switch req.Method {
			case http.MethodGet:
				if doc, ok := secrets[req.URL.Path]; ok {
					rec.WriteHeader(http.StatusOK)
					_ = json.NewEncoder(rec).Encode(doc)
					return rec.Result(), nil
				}
				rec.WriteHeader(http.StatusNotFound)
				return rec.Result(), nil
			case http.MethodPost:
				var body map[string]any
				raw, _ := io.ReadAll(req.Body)
				_ = json.Unmarshal(raw, &body)
				meta := body["metadata"].(map[string]any)
				name := meta["name"].(string)
				meta["uid"] = "shared-uid-1"
				meta["resourceVersion"] = "10"
				secrets[req.URL.Path+"/"+name] = body
				rec.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(rec).Encode(body)
				return rec.Result(), nil
			case http.MethodDelete:
				deleteCalls++
				delete(secrets, req.URL.Path)
				rec.WriteHeader(http.StatusOK)
				return rec.Result(), nil
			default:
				rec.WriteHeader(http.StatusMethodNotAllowed)
				return rec.Result(), nil
			}
		})
		tr, err := kube.NewRoundTripperTransport((&url.URL{Scheme: "https", Host: "kubernetes.default.svc"}).String(), "tok", rt, nil)
		if err != nil {
			t.Fatal(err)
		}
		runner := NewSubprocessRunner(RunnerDeps{
			AuthEnsurer: &kube.AuthSecretEnsurer{Client: kube.NewClient(ns, tr)},
			RegisterTurnPublicKey: func(_ context.Context, _, _, _, kid string) error {
				// Simulate overlapping upsert B reading the exact same Secret
				// (shared-uid-1@10) and registering its kid under rev-2 before A's
				// rev-1 registration fails with FenceMismatchError.
				mu.Lock()
				adoptedKID = kid
				mu.Unlock()
				return errFence
			},
			InspectTurnCapabilityState: func(_ context.Context, _ string) (TurnCapabilityGatewayState, error) {
				mu.Lock()
				kid := adoptedKID
				mu.Unlock()
				return TurnCapabilityGatewayState{
					GatewayExists:   true,
					GatewayRetiring: false,
					RegisteredKeyID: kid,
				}, nil
			},
		})
		err = runner.UpsertInstance(context.Background(), UpsertInstanceOpts{
			Namespace:           ns,
			GatewayID:           gatewayID,
			GatewayRootRevision: "rev-1",
		})
		if !errors.Is(err, errFence) {
			t.Fatalf("expected registration error, got %v", err)
		}
		if deleteCalls != 0 {
			t.Fatalf("must not delete turn or auth Secret adopted by overlapping upsert, got %d delete(s)", deleteCalls)
		}
		if _, ok := secrets[turnSecretPath]; !ok {
			t.Fatal("adopted turn capability Secret was erroneously deleted")
		}
	})

	t.Run("in-place rotation changing resourceVersion on same UID preserves rotated Secret", func(t *testing.T) {
		var (
			mu             sync.Mutex
			secrets        = map[string]map[string]any{}
			deletePreconds []string
		)
		rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			mu.Lock()
			defer mu.Unlock()
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/json")
			switch req.Method {
			case http.MethodGet:
				if doc, ok := secrets[req.URL.Path]; ok {
					rec.WriteHeader(http.StatusOK)
					_ = json.NewEncoder(rec).Encode(doc)
					return rec.Result(), nil
				}
				rec.WriteHeader(http.StatusNotFound)
				return rec.Result(), nil
			case http.MethodPost:
				var body map[string]any
				raw, _ := io.ReadAll(req.Body)
				_ = json.Unmarshal(raw, &body)
				meta := body["metadata"].(map[string]any)
				name := meta["name"].(string)
				meta["uid"] = "same-uid-1"
				meta["resourceVersion"] = "10"
				secrets[req.URL.Path+"/"+name] = body
				rec.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(rec).Encode(body)
				return rec.Result(), nil
			case http.MethodDelete:
				var opts map[string]any
				raw, _ := io.ReadAll(req.Body)
				_ = json.Unmarshal(raw, &opts)
				pre := opts["preconditions"].(map[string]any)
				wantUID, _ := pre["uid"].(string)
				wantRV, _ := pre["resourceVersion"].(string)
				deletePreconds = append(deletePreconds, wantUID+"@"+wantRV)
				meta := secrets[req.URL.Path]["metadata"].(map[string]any)
				if meta["uid"] != wantUID || meta["resourceVersion"] != wantRV {
					rec.WriteHeader(http.StatusConflict)
					_ = json.NewEncoder(rec).Encode(map[string]any{"kind": "Status", "status": "Failure", "reason": "Conflict"})
					return rec.Result(), nil
				}
				delete(secrets, req.URL.Path)
				rec.WriteHeader(http.StatusOK)
				return rec.Result(), nil
			default:
				rec.WriteHeader(http.StatusMethodNotAllowed)
				return rec.Result(), nil
			}
		})
		tr, err := kube.NewRoundTripperTransport((&url.URL{Scheme: "https", Host: "kubernetes.default.svc"}).String(), "tok", rt, nil)
		if err != nil {
			t.Fatal(err)
		}
		runner := NewSubprocessRunner(RunnerDeps{
			AuthEnsurer: &kube.AuthSecretEnsurer{Client: kube.NewClient(ns, tr)},
			RegisterTurnPublicKey: func(_ context.Context, _, _, _, _ string) error {
				// Simulate in-place rotation updating the Secret's data and bumping
				// resourceVersion while keeping the exact same UID.
				mu.Lock()
				secrets[turnSecretPath]["metadata"].(map[string]any)["resourceVersion"] = "11"
				mu.Unlock()
				return errFence
			},
			InspectTurnCapabilityState: func(_ context.Context, _ string) (TurnCapabilityGatewayState, error) {
				return TurnCapabilityGatewayState{GatewayExists: true, GatewayRetiring: true, RegisteredKeyID: "rotated-kid-2"}, nil
			},
		})
		err = runner.UpsertInstance(context.Background(), UpsertInstanceOpts{
			Namespace:           ns,
			GatewayID:           gatewayID,
			GatewayRootRevision: "rev-1",
		})
		if !errors.Is(err, errFence) {
			t.Fatalf("expected registration error, got %v", err)
		}
		if len(deletePreconds) != 2 || deletePreconds[0] != "same-uid-1@10" {
			t.Fatalf("expected preconditioned delete starting with same-uid-1@10, got %v", deletePreconds)
		}
		got, ok := secrets[turnSecretPath]
		if !ok || got["metadata"].(map[string]any)["resourceVersion"] != "11" {
			t.Fatalf("in-place rotated Secret (rv=11) must remain intact, got %#v", got)
		}
	})

	t.Run("transient registration error preserves newly created secrets", func(t *testing.T) {
		var (
			mu          sync.Mutex
			secrets     = map[string]map[string]any{}
			deleteCalls int
		)
		rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			mu.Lock()
			defer mu.Unlock()
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/json")
			switch req.Method {
			case http.MethodGet:
				if doc, ok := secrets[req.URL.Path]; ok {
					rec.WriteHeader(http.StatusOK)
					_ = json.NewEncoder(rec).Encode(doc)
					return rec.Result(), nil
				}
				rec.WriteHeader(http.StatusNotFound)
				return rec.Result(), nil
			case http.MethodPost:
				var body map[string]any
				raw, _ := io.ReadAll(req.Body)
				_ = json.Unmarshal(raw, &body)
				meta := body["metadata"].(map[string]any)
				name := meta["name"].(string)
				meta["uid"] = "transient-uid"
				meta["resourceVersion"] = "10"
				secrets[req.URL.Path+"/"+name] = body
				rec.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(rec).Encode(body)
				return rec.Result(), nil
			case http.MethodDelete:
				deleteCalls++
				delete(secrets, req.URL.Path)
				rec.WriteHeader(http.StatusOK)
				return rec.Result(), nil
			default:
				rec.WriteHeader(http.StatusMethodNotAllowed)
				return rec.Result(), nil
			}
		})
		tr, err := kube.NewRoundTripperTransport((&url.URL{Scheme: "https", Host: "kubernetes.default.svc"}).String(), "tok", rt, nil)
		if err != nil {
			t.Fatal(err)
		}
		errTimeout := fmt.Errorf("postgres store timeout: %w", context.DeadlineExceeded)
		runner := NewSubprocessRunner(RunnerDeps{
			AuthEnsurer: &kube.AuthSecretEnsurer{Client: kube.NewClient(ns, tr)},
			RegisterTurnPublicKey: func(_ context.Context, _, _, _, _ string) error {
				return errTimeout
			},
			InspectTurnCapabilityState: func(_ context.Context, _ string) (TurnCapabilityGatewayState, error) {
				t.Fatal("InspectTurnCapabilityState must not be called on transient error")
				return TurnCapabilityGatewayState{}, nil
			},
		})
		err = runner.UpsertInstance(context.Background(), UpsertInstanceOpts{
			Namespace:           ns,
			GatewayID:           gatewayID,
			GatewayRootRevision: "rev-1",
		})
		if !errors.Is(err, errTimeout) {
			t.Fatalf("expected transient error, got %v", err)
		}
		if deleteCalls != 0 {
			t.Fatalf("transient store error must never delete secrets, got %d delete(s)", deleteCalls)
		}
		if _, ok := secrets[turnSecretPath]; !ok {
			t.Fatal("turn capability Secret must remain intact after transient error")
		}
	})

	t.Run("stale upsert cleans up BOTH newly recreated auth and turn secrets when gateway is retired", func(t *testing.T) {
		authSecretPath := "/api/v1/namespaces/" + ns + "/secrets/" + kube.DefaultGatewayAuthSecretName(gatewayID)
		var (
			mu             sync.Mutex
			secrets        = map[string]map[string]any{}
			nextUID        int
			deletePreconds = map[string]string{}
		)
		rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			mu.Lock()
			defer mu.Unlock()
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/json")
			switch req.Method {
			case http.MethodGet:
				if doc, ok := secrets[req.URL.Path]; ok {
					rec.WriteHeader(http.StatusOK)
					_ = json.NewEncoder(rec).Encode(doc)
					return rec.Result(), nil
				}
				rec.WriteHeader(http.StatusNotFound)
				return rec.Result(), nil
			case http.MethodPost:
				var body map[string]any
				raw, _ := io.ReadAll(req.Body)
				_ = json.Unmarshal(raw, &body)
				meta := body["metadata"].(map[string]any)
				name := meta["name"].(string)
				nextUID++
				meta["uid"] = fmt.Sprintf("uid-%d", nextUID)
				meta["resourceVersion"] = fmt.Sprintf("%d", nextUID*10)
				secrets[req.URL.Path+"/"+name] = body
				rec.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(rec).Encode(body)
				return rec.Result(), nil
			case http.MethodDelete:
				var opts map[string]any
				raw, _ := io.ReadAll(req.Body)
				_ = json.Unmarshal(raw, &opts)
				pre := opts["preconditions"].(map[string]any)
				wantUID, _ := pre["uid"].(string)
				wantRV, _ := pre["resourceVersion"].(string)
				deletePreconds[req.URL.Path] = wantUID + "@" + wantRV
				meta := secrets[req.URL.Path]["metadata"].(map[string]any)
				if meta["uid"] != wantUID || meta["resourceVersion"] != wantRV {
					rec.WriteHeader(http.StatusConflict)
					return rec.Result(), nil
				}
				delete(secrets, req.URL.Path)
				rec.WriteHeader(http.StatusOK)
				return rec.Result(), nil
			default:
				rec.WriteHeader(http.StatusMethodNotAllowed)
				return rec.Result(), nil
			}
		})
		tr, err := kube.NewRoundTripperTransport((&url.URL{Scheme: "https", Host: "kubernetes.default.svc"}).String(), "tok", rt, nil)
		if err != nil {
			t.Fatal(err)
		}
		errMissing := fmt.Errorf("gateway retired: %w", &platformstate.MissingRecordError{
			Record: platformstate.RecordKey{Aggregate: "gateways", Key: gatewayID},
		})
		runner := NewSubprocessRunner(RunnerDeps{
			AuthEnsurer: &kube.AuthSecretEnsurer{Client: kube.NewClient(ns, tr)},
			RegisterTurnPublicKey: func(_ context.Context, _, _, _, _ string) error {
				return errMissing
			},
			InspectTurnCapabilityState: func(_ context.Context, _ string) (TurnCapabilityGatewayState, error) {
				return TurnCapabilityGatewayState{GatewayExists: false}, nil
			},
		})
		err = runner.UpsertInstance(context.Background(), UpsertInstanceOpts{
			Namespace:           ns,
			GatewayID:           gatewayID,
			GatewayRootRevision: "rev-1",
		})
		if !errors.Is(err, errMissing) {
			t.Fatalf("expected missing record error, got %v", err)
		}
		if len(secrets) != 0 {
			t.Fatalf("expected both recreated auth and turn secrets to be cleaned up, remaining=%v", secrets)
		}
		if deletePreconds[authSecretPath] != "uid-1@10" || deletePreconds[turnSecretPath] != "uid-2@20" {
			t.Fatalf("expected UID+RV preconditioned cleanup for both secrets, got %v", deletePreconds)
		}
	})

	t.Run("pre-existing turn secret is not deleted on registration failure", func(t *testing.T) {
		authSecretPath := "/api/v1/namespaces/" + ns + "/secrets/" + kube.DefaultGatewayAuthSecretName(gatewayID)
		existingDoc, _, _ := makeTestTurnSecret(t, turnSecretName, ns, gatewayID)
		existingDoc["metadata"].(map[string]any)["uid"] = "existing-uid-1"
		existingDoc["metadata"].(map[string]any)["resourceVersion"] = "5"
		secrets := map[string]map[string]any{
			authSecretPath: {
				"apiVersion": "v1",
				"kind":       "Secret",
				"metadata":   map[string]any{"name": kube.DefaultGatewayAuthSecretName(gatewayID), "namespace": ns, "uid": "auth-existing-1", "resourceVersion": "5"},
				"type":       "Opaque",
				"data":       map[string]any{"token": "dG9rZW4tMQ=="},
			},
			turnSecretPath: existingDoc,
		}
		deleteCalls := 0
		rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/json")
			switch req.Method {
			case http.MethodGet:
				if doc, ok := secrets[req.URL.Path]; ok {
					rec.WriteHeader(http.StatusOK)
					_ = json.NewEncoder(rec).Encode(doc)
					return rec.Result(), nil
				}
				rec.WriteHeader(http.StatusNotFound)
				return rec.Result(), nil
			case http.MethodPost:
				var body map[string]any
				raw, _ := io.ReadAll(req.Body)
				_ = json.Unmarshal(raw, &body)
				meta := body["metadata"].(map[string]any)
				name := meta["name"].(string)
				secrets[req.URL.Path+"/"+name] = body
				rec.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(rec).Encode(body)
				return rec.Result(), nil
			case http.MethodDelete:
				deleteCalls++
				rec.WriteHeader(http.StatusOK)
				return rec.Result(), nil
			default:
				rec.WriteHeader(http.StatusMethodNotAllowed)
				return rec.Result(), nil
			}
		})
		tr, err := kube.NewRoundTripperTransport((&url.URL{Scheme: "https", Host: "kubernetes.default.svc"}).String(), "tok", rt, nil)
		if err != nil {
			t.Fatal(err)
		}
		runner := NewSubprocessRunner(RunnerDeps{
			AuthEnsurer: &kube.AuthSecretEnsurer{Client: kube.NewClient(ns, tr)},
			RegisterTurnPublicKey: func(_ context.Context, _, _, _, _ string) error {
				return errFence
			},
			InspectTurnCapabilityState: func(_ context.Context, _ string) (TurnCapabilityGatewayState, error) {
				return TurnCapabilityGatewayState{GatewayExists: false}, nil
			},
		})
		err = runner.UpsertInstance(context.Background(), UpsertInstanceOpts{
			Namespace:           ns,
			GatewayID:           gatewayID,
			GatewayRootRevision: "rev-1",
		})
		if !errors.Is(err, errFence) {
			t.Fatalf("expected registration error, got %v", err)
		}
		if deleteCalls != 0 {
			t.Fatalf("must not delete pre-existing turn secret when Created=false, got %d delete(s)", deleteCalls)
		}
		if _, ok := secrets[turnSecretPath]; !ok || strings.TrimSpace(secrets[turnSecretPath]["metadata"].(map[string]any)["uid"].(string)) != "existing-uid-1" {
			t.Fatal("pre-existing turn secret was unexpectedly modified or removed")
		}
	})
}

type fakeRunnerSecretAPI struct {
	mu             sync.Mutex
	secrets        map[string]map[string]any
	nextUID        int
	nextRV         int
	deletePreconds map[string][]string
	onBeforeDelete func(path string)
	onBeforePatch  func(path string)
}

func newFakeRunnerSecretAPI() *fakeRunnerSecretAPI {
	return &fakeRunnerSecretAPI{
		secrets:        map[string]map[string]any{},
		deletePreconds: map[string][]string{},
	}
}

func (f *fakeRunnerSecretAPI) client(t *testing.T, ns string) *kube.Client {
	t.Helper()
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodDelete && f.onBeforeDelete != nil {
			f.onBeforeDelete(req.URL.Path)
		}
		if req.Method == http.MethodPatch && f.onBeforePatch != nil {
			f.onBeforePatch(req.URL.Path)
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case http.MethodGet:
			if strings.HasSuffix(req.URL.Path, "/deployments") || strings.HasSuffix(req.URL.Path, "/replicasets") || strings.HasSuffix(req.URL.Path, "/pods") {
				rec.WriteHeader(http.StatusOK)
				_ = json.NewEncoder(rec).Encode(map[string]any{"items": []any{}})
				return rec.Result(), nil
			}
			if doc, ok := f.secrets[req.URL.Path]; ok {
				rec.WriteHeader(http.StatusOK)
				_ = json.NewEncoder(rec).Encode(doc)
				return rec.Result(), nil
			}
			rec.WriteHeader(http.StatusNotFound)
			return rec.Result(), nil
		case http.MethodPost:
			var body map[string]any
			raw, _ := io.ReadAll(req.Body)
			_ = json.Unmarshal(raw, &body)
			meta := body["metadata"].(map[string]any)
			name := meta["name"].(string)
			path := req.URL.Path + "/" + name
			if _, exists := f.secrets[path]; exists {
				rec.WriteHeader(http.StatusConflict)
				_ = json.NewEncoder(rec).Encode(map[string]any{"kind": "Status", "status": "Failure", "reason": "AlreadyExists"})
				return rec.Result(), nil
			}
			f.nextUID++
			f.nextRV++
			meta["uid"] = fmt.Sprintf("uid-%d", f.nextUID)
			meta["resourceVersion"] = fmt.Sprintf("rv-%d", f.nextRV)
			f.secrets[path] = body
			rec.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(rec).Encode(body)
			return rec.Result(), nil
		case http.MethodPatch:
			doc, ok := f.secrets[req.URL.Path]
			if !ok {
				rec.WriteHeader(http.StatusNotFound)
				return rec.Result(), nil
			}
			var patch map[string]any
			raw, _ := io.ReadAll(req.Body)
			_ = json.Unmarshal(raw, &patch)
			exMeta := doc["metadata"].(map[string]any)
			pMeta, _ := patch["metadata"].(map[string]any)
			if wantUID, _ := pMeta["uid"].(string); wantUID != "" && exMeta["uid"] != wantUID {
				rec.WriteHeader(http.StatusConflict)
				_ = json.NewEncoder(rec).Encode(map[string]any{"kind": "Status", "status": "Failure", "reason": "Conflict"})
				return rec.Result(), nil
			}
			if wantRV, _ := pMeta["resourceVersion"].(string); wantRV != "" && exMeta["resourceVersion"] != wantRV {
				rec.WriteHeader(http.StatusConflict)
				_ = json.NewEncoder(rec).Encode(map[string]any{"kind": "Status", "status": "Failure", "reason": "Conflict"})
				return rec.Result(), nil
			}
			changed := false
			if pAnn, _ := pMeta["annotations"].(map[string]any); pAnn != nil {
				exAnn, _ := exMeta["annotations"].(map[string]any)
				if exAnn == nil {
					exAnn = map[string]any{}
				}
				for k, v := range pAnn {
					if v == nil {
						if _, existed := exAnn[k]; existed {
							delete(exAnn, k)
							changed = true
						}
					} else if exAnn[k] != v {
						exAnn[k] = v
						changed = true
					}
				}
				exMeta["annotations"] = exAnn
			}
			if changed {
				f.nextRV++
				exMeta["resourceVersion"] = fmt.Sprintf("rv-%d", f.nextRV)
			}
			rec.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(rec).Encode(doc)
			return rec.Result(), nil
		case http.MethodDelete:
			var opts map[string]any
			raw, _ := io.ReadAll(req.Body)
			if len(raw) > 0 {
				_ = json.Unmarshal(raw, &opts)
			}
			existing, ok := f.secrets[req.URL.Path]
			if !ok {
				rec.WriteHeader(http.StatusNotFound)
				return rec.Result(), nil
			}
			if pre, _ := opts["preconditions"].(map[string]any); pre != nil {
				wantUID, _ := pre["uid"].(string)
				wantRV, _ := pre["resourceVersion"].(string)
				f.deletePreconds[req.URL.Path] = append(f.deletePreconds[req.URL.Path], wantUID+"@"+wantRV)
				meta := existing["metadata"].(map[string]any)
				if (wantUID != "" && meta["uid"] != wantUID) || (wantRV != "" && meta["resourceVersion"] != wantRV) {
					rec.WriteHeader(http.StatusConflict)
					_ = json.NewEncoder(rec).Encode(map[string]any{"kind": "Status", "status": "Failure", "reason": "Conflict"})
					return rec.Result(), nil
				}
			}
			delete(f.secrets, req.URL.Path)
			rec.WriteHeader(http.StatusOK)
			return rec.Result(), nil
		default:
			rec.WriteHeader(http.StatusMethodNotAllowed)
			return rec.Result(), nil
		}
	})
	tr, err := kube.NewRoundTripperTransport((&url.URL{Scheme: "https", Host: "kubernetes.default.svc"}).String(), "tok", rt, nil)
	if err != nil {
		t.Fatal(err)
	}
	return kube.NewClient(ns, tr)
}

func TestTurnCapabilitySecretPostRegistrationRevalidationAndAdoptionRaces(t *testing.T) {
	const (
		ns        = "octogee"
		gatewayID = "gw-conv"
	)
	authPath := "/api/v1/namespaces/" + ns + "/secrets/" + kube.DefaultGatewayAuthSecretName(gatewayID)
	turnName := kube.DefaultGatewayTurnCapabilitySecretName(gatewayID)
	turnPath := "/api/v1/namespaces/" + ns + "/secrets/" + turnName

	t.Run("revalidates and re-registers when signing Secret rotates in place during registration", func(t *testing.T) {
		api := newFakeRunnerSecretAPI()
		rotatedDoc, rotatedPub, rotatedKID := makeTestTurnSecret(t, turnName, ns, gatewayID)
		var registeredKIDs []string
		rotatedOnce := false
		helmRuns := 0

		runner := NewSubprocessRunner(RunnerDeps{
			AuthEnsurer: &kube.AuthSecretEnsurer{Client: api.client(t, ns)},
			RegisterTurnPublicKey: func(_ context.Context, _, _, pubPEM, kid string) error {
				registeredKIDs = append(registeredKIDs, kid)
				if !rotatedOnce {
					rotatedOnce = true
					// Rotate key in place on the SAME UID with a bumped resourceVersion
					// while RegisterTurnPublicKey is in flight under unchanged gateway revision.
					api.mu.Lock()
					doc := api.secrets[turnPath]
					doc["data"] = rotatedDoc["data"]
					api.nextRV++
					doc["metadata"].(map[string]any)["resourceVersion"] = fmt.Sprintf("rv-%d", api.nextRV)
					api.mu.Unlock()
				}
				_ = pubPEM
				return nil
			},
			RunHelm: func(_ context.Context, args []string, _ int) (SubprocessResult, error) {
				if len(args) > 0 && args[0] == "status" {
					return SubprocessResult{Code: 1, Stderr: "release: not found"}, nil
				}
				helmRuns++
				return SubprocessResult{Code: 0}, nil
			},
		})

		err := runner.UpsertInstance(context.Background(), UpsertInstanceOpts{
			Namespace:           ns,
			GatewayID:           gatewayID,
			GatewayRootRevision: "rev-10",
			ImageRepository:     "ghcr.io/octogee-ai/gateway",
			ImageTag:            "sha-abc",
			ChartPath:           "/charts/gw",
			GatewayClass:        "isolated",
		})
		if err != nil {
			t.Fatalf("UpsertInstance err = %v", err)
		}
		if len(registeredKIDs) != 2 || registeredKIDs[1] != rotatedKID || registeredKIDs[0] == rotatedKID {
			t.Fatalf("expected 2 registrations converging to rotated KID %q, got %v", rotatedKID, registeredKIDs)
		}
		_ = rotatedPub
		if helmRuns != 1 {
			t.Fatalf("expected helm to run once after convergence, got %d", helmRuns)
		}
		// Uncommitted provisioning annotations must be cleared on both Secrets.
		api.mu.Lock()
		for _, p := range []string{authPath, turnPath} {
			ann, _ := api.secrets[p]["metadata"].(map[string]any)["annotations"].(map[string]any)
			if ann[kube.ProvisioningUnregisteredAnnotKey] != nil {
				api.mu.Unlock()
				t.Fatalf("expected %s to clear %s after registration, got %v", p, kube.ProvisioningUnregisteredAnnotKey, ann)
			}
		}
		api.mu.Unlock()
	})

	t.Run("fails closed without running Helm when signing Secret keeps rotating beyond bounded retries", func(t *testing.T) {
		api := newFakeRunnerSecretAPI()
		helmRuns := 0
		regCalls := 0
		runner := NewSubprocessRunner(RunnerDeps{
			AuthEnsurer: &kube.AuthSecretEnsurer{Client: api.client(t, ns)},
			RegisterTurnPublicKey: func(_ context.Context, _, _, _, _ string) error {
				regCalls++
				nextDoc, _, _ := makeTestTurnSecret(t, turnName, ns, gatewayID)
				api.mu.Lock()
				doc := api.secrets[turnPath]
				doc["data"] = nextDoc["data"]
				api.nextRV++
				doc["metadata"].(map[string]any)["resourceVersion"] = fmt.Sprintf("rv-%d", api.nextRV)
				api.mu.Unlock()
				return nil
			},
			RunHelm: func(_ context.Context, _ []string, _ int) (SubprocessResult, error) {
				helmRuns++
				return SubprocessResult{Code: 0}, nil
			},
		})
		err := runner.UpsertInstance(context.Background(), UpsertInstanceOpts{
			Namespace:           ns,
			GatewayID:           gatewayID,
			GatewayRootRevision: "rev-10",
		})
		if err == nil || !strings.Contains(err.Error(), "failed to converge") {
			t.Fatalf("expected convergence failure, got %v", err)
		}
		if regCalls != maxTurnCapRegisterAttempts {
			t.Fatalf("expected %d registration attempts, got %d", maxTurnCapRegisterAttempts, regCalls)
		}
		if helmRuns != 0 {
			t.Fatalf("must not run Helm when signing Secret failed to converge, got %d", helmRuns)
		}
	})

	t.Run("interrupted retry cleans up surviving uncommitted auth and turn Secrets when gateway is missing", func(t *testing.T) {
		api := newFakeRunnerSecretAPI()
		ens := &kube.AuthSecretEnsurer{Client: api.client(t, ns)}

		// Attempt 1 recreates both Secrets after retirement, then crashes before registration.
		auth1, err := ens.EnsureGatewayAuthSecretWithResult(context.Background(), ns, gatewayID, "", "")
		if err != nil || !auth1.Created || !auth1.ProvisioningUnregistered {
			t.Fatalf("attempt 1 auth ensure = (%+v, %v)", auth1, err)
		}
		turn1, err := ens.EnsureGatewayTurnCapabilitySecretWithResult(context.Background(), ns, gatewayID, turnName)
		if err != nil || !turn1.Created || !turn1.ProvisioningUnregistered {
			t.Fatalf("attempt 1 turn ensure = (%+v, %v)", turn1, err)
		}

		// Attempt 2 retries against the missing gateway: both Secrets now have Created=false,
		// ProvisioningUnregistered=true, and MUST be cleaned up after definitive rejection.
		errMissing := fmt.Errorf("gateway missing: %w", &platformstate.MissingRecordError{
			Record: platformstate.RecordKey{Aggregate: "gateways", Key: gatewayID},
		})
		runner := NewSubprocessRunner(RunnerDeps{
			AuthEnsurer: ens,
			RegisterTurnPublicKey: func(_ context.Context, _, _, _, _ string) error {
				return errMissing
			},
			InspectTurnCapabilityState: func(_ context.Context, _ string) (TurnCapabilityGatewayState, error) {
				return TurnCapabilityGatewayState{GatewayExists: false}, nil
			},
		})
		err = runner.UpsertInstance(context.Background(), UpsertInstanceOpts{
			Namespace:           ns,
			GatewayID:           gatewayID,
			GatewayRootRevision: "rev-1",
		})
		if !errors.Is(err, errMissing) {
			t.Fatalf("expected MissingRecordError, got %v", err)
		}
		api.mu.Lock()
		defer api.mu.Unlock()
		if len(api.secrets) != 0 {
			t.Fatalf("interrupted retry left uncommitted Secrets behind: %v", api.secrets)
		}
	})

	t.Run("replacement gateway created between 404 rejection and cleanup preserves adopted Secrets", func(t *testing.T) {
		// Subcase A: replacement gateway exists when InspectTurnCapabilityState runs.
		t.Run("fresh control-plane inspect sees recreated active gateway", func(t *testing.T) {
			api := newFakeRunnerSecretAPI()
			errMissing := fmt.Errorf("gateway missing: %w", &platformstate.MissingRecordError{
				Record: platformstate.RecordKey{Aggregate: "gateways", Key: gatewayID},
			})
			runner := NewSubprocessRunner(RunnerDeps{
				AuthEnsurer: &kube.AuthSecretEnsurer{Client: api.client(t, ns)},
				RegisterTurnPublicKey: func(_ context.Context, _, _, _, _ string) error {
					return errMissing
				},
				InspectTurnCapabilityState: func(_ context.Context, _ string) (TurnCapabilityGatewayState, error) {
					return TurnCapabilityGatewayState{
						GatewayExists:   true,
						GatewayRetiring: false,
						RegisteredKeyID: "",
					}, nil
				},
			})
			err := runner.UpsertInstance(context.Background(), UpsertInstanceOpts{
				Namespace:           ns,
				GatewayID:           gatewayID,
				GatewayRootRevision: "rev-old",
			})
			if !errors.Is(err, errMissing) {
				t.Fatalf("expected MissingRecordError, got %v", err)
			}
			api.mu.Lock()
			defer api.mu.Unlock()
			if _, ok := api.secrets[turnPath]; !ok {
				t.Fatal("turn Secret must be preserved when replacement gateway exists")
			}
			if _, ok := api.secrets[authPath]; !ok {
				t.Fatal("auth Secret must be preserved when replacement gateway exists")
			}
			if len(api.deletePreconds) != 0 {
				t.Fatalf("expected zero DELETE calls when gateway is active, got %v", api.deletePreconds)
			}
		})

		// Subcase B: replacement gateway adopts uncommitted Secrets via StampSecretProvisioningAdoption
		// AFTER stale A's InspectTurnCapabilityState saw GatewayExists=false, right before A's DELETE lands.
		t.Run("replacement adoption RV bump blocks delayed preconditioned DELETE", func(t *testing.T) {
			api := newFakeRunnerSecretAPI()
			ens := &kube.AuthSecretEnsurer{Client: api.client(t, ns)}
			errMissing := fmt.Errorf("gateway missing: %w", &platformstate.MissingRecordError{
				Record: platformstate.RecordKey{Aggregate: "gateways", Key: gatewayID},
			})
			adopted := false
			api.onBeforeDelete = func(_ string) {
				if adopted {
					return
				}
				adopted = true
				// Simulate replacement gateway B running and adopting both uncommitted Secrets
				// right before stale A's preconditioned DELETE hits the API server.
				bRunner := NewSubprocessRunner(RunnerDeps{
					AuthEnsurer: ens,
					RegisterTurnPublicKey: func(_ context.Context, _, _, _, _ string) error {
						return nil
					},
					RunHelm: func(_ context.Context, args []string, _ int) (SubprocessResult, error) {
						if len(args) > 0 && args[0] == "status" {
							return SubprocessResult{Code: 1, Stderr: "release: not found"}, nil
						}
						return SubprocessResult{Code: 0}, nil
					},
				})
				if bErr := bRunner.UpsertInstance(context.Background(), UpsertInstanceOpts{
					Namespace:           ns,
					GatewayID:           gatewayID,
					GatewayRootRevision: "rev-replacement",
					ImageRepository:     "ghcr.io/octogee-ai/gateway",
					ImageTag:            "sha-new",
					ChartPath:           "/charts/gw",
					GatewayClass:        "isolated",
				}); bErr != nil {
					t.Errorf("replacement gateway B upsert failed: %v", bErr)
				}
			}

			aRunner := NewSubprocessRunner(RunnerDeps{
				AuthEnsurer: ens,
				RegisterTurnPublicKey: func(_ context.Context, _, _, _, _ string) error {
					return errMissing
				},
				InspectTurnCapabilityState: func(_ context.Context, _ string) (TurnCapabilityGatewayState, error) {
					return TurnCapabilityGatewayState{GatewayExists: false}, nil
				},
			})
			err := aRunner.UpsertInstance(context.Background(), UpsertInstanceOpts{
				Namespace:           ns,
				GatewayID:           gatewayID,
				GatewayRootRevision: "rev-old",
			})
			if !errors.Is(err, errMissing) {
				t.Fatalf("expected MissingRecordError from stale A, got %v", err)
			}
			api.mu.Lock()
			defer api.mu.Unlock()
			if _, ok := api.secrets[turnPath]; !ok {
				t.Fatal("stale A deleted turn Secret adopted by replacement gateway B")
			}
			if _, ok := api.secrets[authPath]; !ok {
				t.Fatal("stale A deleted auth Secret adopted by replacement gateway B")
			}
		})
	})

	t.Run("concurrent active upsert B reading Secret before A inspects and registering after A inspects is preserved", func(t *testing.T) {
		api := newFakeRunnerSecretAPI()
		ens := &kube.AuthSecretEnsurer{Client: api.client(t, ns)}
		errFence := fmt.Errorf("stale revision: %w", &platformstate.FenceMismatchError{
			Record:   platformstate.RecordKey{Aggregate: "gateways", Key: gatewayID},
			Fence:    "revision",
			Expected: "rev-1",
			Actual:   "rev-2",
		})
		bRegistered := make(chan struct{})
		aInspected := make(chan struct{})
		bReadDone := make(chan struct{})
		var bErr error

		// Start stale upsert A at rev-1.
		aRunner := NewSubprocessRunner(RunnerDeps{
			AuthEnsurer: ens,
			RegisterTurnPublicKey: func(_ context.Context, _, _, _, _ string) error {
				// Let concurrent active upsert B start reading the Secret created by A.
				go func() {
					bRunner := NewSubprocessRunner(RunnerDeps{
						AuthEnsurer: ens,
						RegisterTurnPublicKey: func(_ context.Context, _, _, _, _ string) error {
							close(bReadDone)
							// Delay B's registration until AFTER A inspects gateway state!
							<-aInspected
							return nil
						},
						RunHelm: func(_ context.Context, args []string, _ int) (SubprocessResult, error) {
							if len(args) > 0 && args[0] == "status" {
								return SubprocessResult{Code: 1, Stderr: "release: not found"}, nil
							}
							return SubprocessResult{Code: 0}, nil
						},
					})
					bErr = bRunner.UpsertInstance(context.Background(), UpsertInstanceOpts{
						Namespace:           ns,
						GatewayID:           gatewayID,
						GatewayRootRevision: "rev-2",
						ImageRepository:     "ghcr.io/octogee-ai/gateway",
						ImageTag:            "sha-new",
						ChartPath:           "/charts/gw",
						GatewayClass:        "isolated",
					})
					close(bRegistered)
				}()
				<-bReadDone
				return errFence
			},
			InspectTurnCapabilityState: func(_ context.Context, _ string) (TurnCapabilityGatewayState, error) {
				// B has NOT registered yet, so RegisteredKeyID is still empty/old,
				// while the gateway exists and is active (non-retiring).
				defer close(aInspected)
				return TurnCapabilityGatewayState{
					GatewayExists:   true,
					GatewayRetiring: false,
					RegisteredKeyID: "older-kid-0",
				}, nil
			},
		})

		aErr := aRunner.UpsertInstance(context.Background(), UpsertInstanceOpts{
			Namespace:           ns,
			GatewayID:           gatewayID,
			GatewayRootRevision: "rev-1",
		})
		<-bRegistered
		if !errors.Is(aErr, errFence) {
			t.Fatalf("expected FenceMismatchError for A, got %v", aErr)
		}
		if bErr != nil {
			t.Fatalf("expected concurrent active upsert B to succeed, got %v", bErr)
		}
		api.mu.Lock()
		defer api.mu.Unlock()
		if _, ok := api.secrets[turnPath]; !ok {
			t.Fatal("stale upsert A deleted turn Secret out from under concurrent active upsert B")
		}
		if _, ok := api.secrets[authPath]; !ok {
			t.Fatal("stale upsert A deleted auth Secret out from under concurrent active upsert B")
		}
		if len(api.deletePreconds) != 0 {
			t.Fatalf("stale upsert A must not issue DELETE against active gateway, got %v", api.deletePreconds)
		}
	})

	t.Run("auth Secret UID swap on 409 during annotation clear fails closed without stripping replacement marker", func(t *testing.T) {
		api := newFakeRunnerSecretAPI()
		swapped := false
		api.onBeforePatch = func(path string) {
			if path == authPath && !swapped {
				swapped = true
				api.mu.Lock()
				meta := api.secrets[authPath]["metadata"].(map[string]any)
				meta["uid"] = "replacement-auth-uid-99"
				meta["resourceVersion"] = "rv-replacement-99"
				api.mu.Unlock()
			}
		}
		helmRuns := 0
		runner := NewSubprocessRunner(RunnerDeps{
			AuthEnsurer: &kube.AuthSecretEnsurer{Client: api.client(t, ns)},
			RegisterTurnPublicKey: func(_ context.Context, _, _, _, _ string) error {
				return nil
			},
			RunHelm: func(_ context.Context, _ []string, _ int) (SubprocessResult, error) {
				helmRuns++
				return SubprocessResult{Code: 0}, nil
			},
		})
		err := runner.UpsertInstance(context.Background(), UpsertInstanceOpts{
			Namespace:           ns,
			GatewayID:           gatewayID,
			GatewayRootRevision: "rev-10",
		})
		if err == nil || !strings.Contains(err.Error(), "UID changed") {
			t.Fatalf("expected auth Secret UID mismatch error, got %v", err)
		}
		if helmRuns != 0 {
			t.Fatalf("must not proceed to Helm after auth Secret UID swap, got %d run(s)", helmRuns)
		}
		api.mu.Lock()
		defer api.mu.Unlock()
		ann, _ := api.secrets[authPath]["metadata"].(map[string]any)["annotations"].(map[string]any)
		if ann[kube.ProvisioningUnregisteredAnnotKey] != "true" {
			t.Fatalf("replacement auth Secret lost %s marker: %v", kube.ProvisioningUnregisteredAnnotKey, ann)
		}
	})

	t.Run("legacy global turncap Secret is preserved on failed Helm rollout and removed only after successful rollout", func(t *testing.T) {
		const ctrlNS = "control-plane"
		api := newFakeRunnerSecretAPI()
		// Seed required control-plane shared secrets so EnsureSharedGatewaySecrets succeeds.
		for _, name := range []string{"octogee-fleet-controller", "agent-control-router", "byot-sync-internal"} {
			api.secrets["/api/v1/namespaces/"+ctrlNS+"/secrets/"+name] = map[string]any{
				"apiVersion": "v1",
				"kind":       "Secret",
				"metadata":   map[string]any{"name": name, "namespace": ctrlNS, "uid": "cp-" + name, "resourceVersion": "1"},
				"data":       map[string]any{"public-key": "cHVi"},
			}
			api.secrets["/api/v1/namespaces/"+ns+"/secrets/"+name] = map[string]any{
				"apiVersion": "v1",
				"kind":       "Secret",
				"metadata": map[string]any{
					"name": name, "namespace": ns, "uid": "gw-" + name, "resourceVersion": "1",
					"labels": map[string]any{"app.kubernetes.io/managed-by": "glm-controller", "app.kubernetes.io/part-of": "octogee-gateway"},
				},
				"data": map[string]any{"public-key": "cHVi"},
			}
		}
		legacyPath := "/api/v1/namespaces/" + ns + "/secrets/" + kube.LegacyGlobalTurnCapSecretName
		api.secrets[legacyPath] = map[string]any{
			"apiVersion": "v1",
			"kind":       "Secret",
			"metadata": map[string]any{
				"name":            kube.LegacyGlobalTurnCapSecretName,
				"namespace":       ns,
				"uid":             "legacy-global-uid",
				"resourceVersion": "5",
				"labels":          map[string]any{"app.kubernetes.io/managed-by": "glm-controller"},
			},
			"data": map[string]any{"private-key": "bGVnYWN5"},
		}

		client := api.client(t, ns)
		failUpgrade := true
		runner := NewSubprocessRunner(RunnerDeps{
			AuthEnsurer:          &kube.AuthSecretEnsurer{Client: client},
			SharedSecretsEnsurer: &kube.SharedGatewaySecretsEnsurer{Client: client},
			RegisterTurnPublicKey: func(_ context.Context, _, _, _, _ string) error {
				return nil
			},
			RunHelm: func(_ context.Context, args []string, _ int) (SubprocessResult, error) {
				if len(args) > 0 && args[0] == "status" {
					return SubprocessResult{Code: 1, Stderr: "release: not found"}, nil
				}
				if failUpgrade {
					return SubprocessResult{Code: 1, Stderr: "upgrade failed"}, nil
				}
				return SubprocessResult{Code: 0}, nil
			},
		})
		opts := UpsertInstanceOpts{
			Namespace:             ns,
			ControlPlaneNamespace: ctrlNS,
			GatewayID:             gatewayID,
			GatewayRootRevision:   "rev-10",
			ImageRepository:       "ghcr.io/octogee-ai/gateway",
			ImageTag:              "sha-abc",
			ChartPath:             "/charts/gw",
			GatewayClass:          "isolated",
		}

		// Failed Helm upgrade must leave legacy global Secret intact.
		if err := runner.UpsertInstance(context.Background(), opts); err == nil {
			t.Fatal("expected failed Helm upgrade error")
		}
		api.mu.Lock()
		if _, exists := api.secrets[legacyPath]; !exists {
			api.mu.Unlock()
			t.Fatal("failed rollout must not delete legacy global gateway-turn-capability Secret")
		}
		api.mu.Unlock()

		// Successful Helm upgrade with no workloads referencing legacy Secret cleans it up with UID+RV preconditions.
		failUpgrade = false
		if err := runner.UpsertInstance(context.Background(), opts); err != nil {
			t.Fatalf("successful rollout err = %v", err)
		}
		api.mu.Lock()
		defer api.mu.Unlock()
		if _, exists := api.secrets[legacyPath]; exists {
			t.Fatal("expected unused legacy global gateway-turn-capability Secret to be deleted after successful rollout")
		}
		if got := api.deletePreconds[legacyPath]; len(got) != 1 || got[0] != "legacy-global-uid@5" {
			t.Fatalf("expected UID+RV preconditioned delete for legacy Secret, got %v", got)
		}
	})
}
