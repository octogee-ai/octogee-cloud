package lockrecovery

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	thisPod        = "octogee-gateway-shared-0a1b2c3d4e5f-6c9f7d5b8-k2x9q"
	earlierPod     = "octogee-gateway-shared-0a1b2c3d4e5f-6c9f7d5b8-p7r4m"
	isoGateway     = "jane-s-1a2b3c4d"
	isoPod         = "octogee-gateway-" + isoGateway + "-7f9c5d8b6-new01"
	evictedIsoPod  = "octogee-gateway-" + isoGateway + "-7f9c5d8b6-old01"
	firstInstance  = "4026532911"
	secondInstance = "4026533187"
	siblingNS      = "4026532874"
	fingerprint    = "4db1f3d389c93f8f8a9b5f536ee948ea73c90ccbff923ff2c914662d937e2b4f"
)

func TestRecoverRestartedGatewayContainerLocks(t *testing.T) {
	setup := func(present bool, holders []string, prevRecord string, env map[string]string) (string, *[][]string, *[]string, func() (string, error)) {
		stateDir := t.TempDir()
		if present {
			if err := os.MkdirAll(filepath.Join(stateDir, "state"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(stateDir, "state/openclaw.sqlite"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if prevRecord != "" {
			if err := os.WriteFile(filepath.Join(stateDir, RecordFile), []byte(prevRecord), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		envCopy := map[string]string{"OPENCLAW_STATE_DIR": stateDir}
		for k, v := range env {
			envCopy[k] = v
		}
		var calls [][]string
		var logs []string
		run := func(args []string, _ map[string]string) (CommandResult, error) {
			calls = append(calls, args)
			if len(args) > 2 && args[2] == "--confirm" {
				out, _ := json.Marshal(map[string]any{"recovered": true, "removed": len(holders)})
				return CommandResult{Code: 0, Stdout: string(out)}, nil
			}
			out, _ := json.Marshal(map[string]any{"present": len(holders) > 0, "holders": holders, "confirmation": fingerprint})
			return CommandResult{Code: 0, Stdout: "log line\n" + string(out)}, nil
		}
		hostname := thisPod
		if envCopy["GATEWAY_CLASS"] == "isolated" {
			hostname = isoPod
		}
		execFn := func() (string, error) {
			return RecoverRestartedGatewayContainerLocks(StartOptions{
				Env:          envCopy,
				Hostname:     hostname,
				PIDNamespace: secondInstance,
				Run:          run,
				Log:          func(m string) { logs = append(logs, m) },
			})
		}
		return stateDir, &calls, &logs, execFn
	}

	// 1. First start records namespace without invoking openclaw
	_, calls1, _, fn1 := setup(true, nil, "", map[string]string{"GATEWAY_CLASS": "shared"})
	res1, err := fn1()
	if err != nil || res1 != "first-start" || len(*calls1) != 0 {
		t.Fatalf("first-start: res=%s err=%v calls=%v", res1, err, *calls1)
	}

	// 2. Recovers earlier container in same pod
	holders := []string{
		"/home/node/.openclaw/gateway.state.lock: holder 47 at " + thisPod + "/pid-ns " + firstInstance + ", last renewed 41 s ago.",
	}
	rec, _ := json.Marshal(GatewayContainerNamespaces{Host: thisPod, PIDNamespaces: []string{firstInstance}})
	_, calls2, logs2, fn2 := setup(true, holders, string(rec), map[string]string{"GATEWAY_CLASS": "shared"})
	res2, err := fn2()
	if err != nil || res2 != "recovered" || len(*calls2) != 2 || !strings.Contains(strings.Join(*logs2, "\n"), "recovered 1 Gateway lock record(s)") {
		t.Fatalf("recovered: res=%s err=%v calls=%v logs=%v", res2, err, *calls2, *logs2)
	}

	// 3. Leaves lock held for unknown sibling namespace
	heldHolders := []string{
		"/home/node/.openclaw/gateway.state.lock: holder 47 at " + thisPod + "/pid-ns " + siblingNS + ", last renewed 41 s ago.",
	}
	_, calls3, logs3, fn3 := setup(true, heldHolders, string(rec), map[string]string{"GATEWAY_CLASS": "shared"})
	res3, err := fn3()
	if err != nil || res3 != "held" || len(*calls3) != 1 || !strings.Contains(strings.Join(*logs3, "\n"), "holder not proven stopped") {
		t.Fatalf("held: res=%s err=%v calls=%v", res3, err, *calls3)
	}

	// 4. Isolated pod recovers earlier evicted pod
	isoHolders := []string{
		"PostgreSQL Gateway owner lease: holder 47 at " + evictedIsoPod + "/pid-ns " + firstInstance + ", last renewed 44 s ago.",
	}
	isoRec, _ := json.Marshal(GatewayContainerNamespaces{Host: isoPod, PIDNamespaces: []string{firstInstance}})
	_, calls4, _, fn4 := setup(true, isoHolders, string(isoRec), map[string]string{
		"GATEWAY_CLASS":        "isolated",
		"GATEWAY_RUNTIME_KIND": "cluster",
		"GATEWAY_ID":           isoGateway,
	})
	res4, err := fn4()
	if err != nil || res4 != "recovered" || len(*calls4) != 2 {
		t.Fatalf("iso recovered: res=%s err=%v calls=%v", res4, err, *calls4)
	}

	// 5. VM gateway returns not-a-pod
	_, calls5, _, fn5 := setup(true, nil, "", map[string]string{
		"GATEWAY_CLASS":        "isolated",
		"GATEWAY_RUNTIME_KIND": "gce-vm",
		"GATEWAY_ID":           isoGateway,
	})
	res5, err := fn5()
	if err != nil || res5 != "not-a-pod" || len(*calls5) != 0 {
		t.Fatalf("not-a-pod: res=%s err=%v", res5, err)
	}

	// 6. Missing state store returns absent
	_, calls6, _, fn6 := setup(false, nil, string(rec), map[string]string{"GATEWAY_CLASS": "shared"})
	res6, err := fn6()
	if err != nil || res6 != "absent" || len(*calls6) != 0 {
		t.Fatalf("absent: res=%s err=%v", res6, err)
	}

	isoRes, err := RecoverIsolatedPodGatewayLocks(StartOptions{
		Env:          map[string]string{"GATEWAY_CLASS": "shared"},
		Hostname:     thisPod,
		PIDNamespace: secondInstance,
		Run:          func([]string, map[string]string) (CommandResult, error) { return CommandResult{}, nil },
		Log:          func(string) {},
	})
	if err != nil || isoRes != "not-an-isolated-pod" {
		t.Fatalf("RecoverIsolatedPodGatewayLocks shared = %s, %v", isoRes, err)
	}
}
