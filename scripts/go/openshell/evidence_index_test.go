package openshell

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func with(document object, changes object) object {
	changed := maps.Clone(document)
	maps.Copy(changed, changes)
	return changed
}

var revision = object{
	"environment": "test", "cloudSha": strings.Repeat("c", 40), "productSha": strings.Repeat("d", 40), "gatewayId": "gw-canary-01",
}

type evidence struct {
	directory string
	t         *testing.T
}

func (e evidence) put(name string, document any) string {
	content, ok := document.(string)
	if !ok {
		content = encode(e.t, document)
	}
	save(e.t, filepath.Join(e.directory, name+".json"), content)
	return digest(content)
}

func (e evidence) index(kind string) (object, int) {
	e.t.Helper()
	result := node(e.t, "scripts/ops/index-openshell-evidence.mjs", kind, e.directory).Run(e.t)
	if result.Exit != 0 {
		if result.Stdout != "" || !strings.HasPrefix(result.Stderr, "Evidence missing or inconsistent.") || strings.Contains(result.Stderr, "private") {
			e.t.Errorf("a refusal printed %q", result.Output())
		}
		return nil, result.Exit
	}
	return decode(e.t, result.Stdout), 0
}

func (e evidence) refuses(kind, name string) {
	e.t.Helper()
	if index, exit := e.index(kind); exit != 1 {
		e.t.Errorf("%s: exit %d with %v", name, exit, index)
	}
}

func TestIndexesABuilderReceiptOnlyWithItsLaterWithdrawal(t *testing.T) {
	t.Parallel()
	e := evidence{t.TempDir(), t}
	observed := with(revision, object{"sandboxImage": sandboxImage, "qualifiedDesktopImage": desktopImage})
	qualified := with(receipt(t), object{"observedTargetSha256": e.put("observed", observed)})
	hash := e.put("receipt", qualified)
	withdrawal := object{
		"gatewayId": "gw-canary-01", "qualificationReceiptSha256": hash, "timestamp": "2026-12-20T00:03:00Z", "activeSandboxContainers": 0,
		"openclawConfig": object{"tools": object{"exec": object{"mode": "deny"}, "deny": []string{"exec", "process"}}},
	}
	e.put("withdrawal", withdrawal)
	index, exit := e.index("builder")
	if exit != 0 || index["reviewRequired"] != true || index["hashes"].(object)["receipt"] != hash || index["openclawConfig"] != nil {
		t.Fatalf("exit %d with %v", exit, index)
	}

	for name, changes := range map[string]object{
		"withdrawn before it ran": {"timestamp": "2026-12-19T00:00:00Z"},
		"container left":          {"activeSandboxContainers": 1},
		"another gateway":         {"gatewayId": "gw-other"},
		"another receipt":         {"qualificationReceiptSha256": strings.Repeat("e", 64)},
	} {
		e.put("withdrawal", with(withdrawal, changes))
		e.refuses("builder", name)
	}
	plain := encode(t, withdrawal)
	e.put("withdrawal", strings.Replace(plain, `"mode":`, `"m\u006fde":"allow","mode":`, 1))
	e.refuses("builder", "a repeated key under an escaped spelling")
	e.put("withdrawal", strings.Replace(plain, `"activeSandboxContainers":0`, `"activeSandboxContainers":1e-400`, 1))
	e.refuses("builder", "a count that only rounds to zero")

	e.put("withdrawal", withdrawal)
	e.put("observed", with(observed, object{"productSha": strings.Repeat("e", 40)}))
	e.refuses("builder", "another observation")
	e.put("observed", observed)
	e.put("withdrawal", with(withdrawal, object{"qualificationReceiptSha256": e.put("receipt", with(qualified, object{"mode": "fixture"}))}))
	e.refuses("builder", "a receipt that is not live")

	e.put("withdrawal", with(withdrawal, object{"qualificationReceiptSha256": e.put("receipt", qualified)}))
	path := filepath.Join(e.directory, "receipt.json")
	if err := os.Rename(path, path+".moved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path+".moved", path); err != nil {
		t.Fatal(err)
	}
	e.refuses("builder", "a linked input")
}

func TestIndexRefusesAnInputReplacedWhileItReads(t *testing.T) {
	t.Parallel()
	e := evidence{t.TempDir(), t}
	hash := e.put("receipt", with(receipt(t), object{"observedTargetSha256": e.put("observed", with(revision, object{"sandboxImage": sandboxImage, "qualifiedDesktopImage": desktopImage}))}))
	e.put("withdrawal", object{
		"gatewayId": "gw-canary-01", "qualificationReceiptSha256": hash, "timestamp": "2026-12-20T00:03:00Z", "activeSandboxContainers": 0,
		"openclawConfig": object{"tools": object{"exec": object{"mode": "deny"}, "deny": []string{"exec", "process"}}},
	})
	replace := save(t, filepath.Join(t.TempDir(), "replace.mjs"), `import fs from "node:fs";
import { syncBuiltinESMExports } from "node:module";
const open = fs.openSync;
fs.openSync = (file, ...args) => {
  if (String(file).endsWith("withdrawal.json")) {
    const observed = file.replace("withdrawal", "observed");
    fs.copyFileSync(observed, observed + ".next");
    fs.renameSync(observed + ".next", observed);
    process.stderr.write("replaced");
  }
  return open(file, ...args);
};
syncBuiltinESMExports();
`)
	run := node(t, "scripts/ops/index-openshell-evidence.mjs", "builder", e.directory)
	run.Args = append([]string{"--import", replace}, run.Args...)
	if result := run.Run(t).Refused(t, "replaced", "Evidence missing or inconsistent"); result.Stdout != "" {
		t.Errorf("printed %s", result.Stdout)
	}
}

func TestIndexesAnEmptySharedWorkspaceOnlyForItsExactAllocation(t *testing.T) {
	t.Parallel()
	e := evidence{t.TempDir(), t}
	place := object{"placementId": "p1", "workerId": "node", "realm": "private", "epoch": 1, "workspaceName": "name", "workspaceId": "w1", "removalGeneration": 2}
	owner := object{"tenantId": "private-tenant", "builderId": "private-owner"}
	verified := with(place, object{"id": "audit1", "verifiedAt": "2026-12-20T00:01:15Z", "complete": true, "adminScope": true, "quiesced": true, "absent": true})
	placement := with(with(owner, place), object{
		"receipt": verified, "gatewayId": "gw-canary-01", "phase": "verified", "confirmedAt": "2026-12-20T00:00:01.123456Z", "fencedAt": "2026-12-20T00:00:02Z",
	})
	const removed = "2026-12-20T00:00:02.001111Z"
	const floor = 1797724802001
	report := with(owner, object{
		"environment": "test", "fromMs": 1797724800000, "toMs": 1797724890000, "builderMs": 0, "runningMs": 0, "sessionMs": 0, "allocatedMs": 878,
		"sessions": nil, "pending": 0,
	})
	reset := func() {
		e.put("observed", with(with(with(revision, owner), place), object{"receiptId": "audit1"}))
		e.put("inspection", object{"placement": placement, "removedAt": removed})
		e.put("report", report)
	}
	reset()
	index, exit := e.index("shared-empty")
	if exit != 0 || index["allocatedMs"] != 878. || index["reviewRequired"] != true {
		t.Fatalf("exit %d with %v", exit, index)
	}
	if document, _ := json.Marshal(index); strings.Contains(string(document), "private-") {
		t.Errorf("the index names the owner: %s", document)
	}
	e.put("report", with(report, object{"toMs": floor + 1}))
	if _, exit := e.index("shared-empty"); exit != 0 {
		t.Error("refused a report that ends after the removal")
	}
	for name, change := range map[string]func(){
		"a report that ends before the removal": func() { e.put("report", with(report, object{"toMs": floor})) },
		"unreadable evidence":                   func() { e.put("inspection", "private evidence") },
		"another owner":                         func() { e.put("report", with(report, object{"builderId": "else"})) },
		"pending usage":                         func() { e.put("report", with(report, object{"pending": 1})) },
		"pending usage that rounds to zero":     func() { e.put("report", strings.Replace(encode(t, report), `"pending":0`, `"pending":1e-400`, 1)) },
		"a rounded epoch": func() {
			e.put("inspection", strings.Replace(encode(t, object{"placement": placement, "removedAt": removed}), `"epoch":1`, `"epoch":1.0000000000000001`, 1))
		},
		"a stale audit": func() {
			e.put("inspection", object{"placement": with(placement, object{"receipt": with(verified, object{"id": "stale"})}), "removedAt": removed})
		},
		"another generation": func() {
			e.put("inspection", object{"placement": with(placement, object{"receipt": with(verified, object{"removalGeneration": 1})}), "removedAt": removed})
		},
		"a workspace that was not absent": func() {
			e.put("inspection", object{"placement": with(placement, object{"receipt": with(verified, object{"absent": false})}), "removedAt": removed})
		},
		"removal after its verification": func() {
			e.put("inspection", object{"placement": with(placement, object{"receipt": with(verified, object{"verifiedAt": "2026-12-20T00:00:02Z"})}), "removedAt": removed})
		},
	} {
		reset()
		change()
		e.refuses("shared-empty", name)
	}
}
