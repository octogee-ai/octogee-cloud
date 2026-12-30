package gateway

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const (
	quarantineFile = "cron/octogee-customer-cron-quarantine.json"
	coachSession   = "agent:" + coach + ":mattermost:channel:own"
	directSession  = "agent:" + coach + ":mattermost:direct:owner"
	bobSession     = "agent:" + neighbor + ":mattermost:channel:theirs"
	agentTurn      = `"payload": {"kind": "agentTurn", "message": "hi"`
	coachPolicy    = `"scheduledToolPolicy": {"version": 1, "mode": "account", "ownerSessionKey": "` + coachSession + `", "ownerAccountId": "alice-coach"}`
	inDirect       = `"owner": {"agentId": "` + coach + `", "sessionKey": "` + directSession + `", "accountId": "alice-coach"}, "sessionKey": "` + directSession + `"`
)

func delivery(rest string) string {
	return `"delivery": {"mode": "announce", "channel": "mattermost", "accountId": "alice-coach", "to": "own"` + rest + `}`
}

func directDelivery(to string) string {
	return inDirect + `, "delivery": {"mode": "announce", "channel": "mattermost", "accountId": "alice-coach", "to": "` + to + `"}`
}

func toTools(names string) string {
	return agentTurn + `, "toolsAllow": ` + names + `}, ` + coachPolicy
}

// keptJobs and removedJobs change one safe job. Removed jobs are listed under the reason that is recorded.
var keptJobs = []string{
	``, `"sessionTarget": "isolated", "sessionKey": null`, delivery(`, "failureDestination": {"mode": "announce", "channel": "mattermost", "to": "mattermost:channel:own"}`),
	agentTurn + `, "model": "platform-openai/gpt-6-luna"}`, agentTurn + `, "model": "platform-openai/gpt-6.1-sol", "fallbacks": ["platform-openai/gpt-6.1-terra"]}`,
	agentTurn + `, "allowUnsafeExternalContent": false}`,
	toTools(`["octogee_google_calendar_events", "octogee_google_gmail_search", "octogee_google_tasks_list", "read", "write", "web_search", "sessions_send"]`),
	`"agentId": "` + neighbor + `", "owner": {"agentId": "` + neighbor + `", "sessionKey": "` + bobSession + `", "accountId": "bob-coach"}, "sessionKey": "` + bobSession + `",
		"delivery": {"mode": "announce", "channel": "mattermost", "accountId": "bob-coach", "to": "theirs"}`,
	directDelivery("user:owner"), strings.Replace(delivery(""), `"own"`, `"channel:own"`, 1),
}

var removedJobs = map[string][]string{
	"host-exec-schedule":              {`"schedule": {"kind": "stream", "command": ["true"]}`, `"schedule": {"kind": "on-exit", "command": "true"}`},
	"host-exec-payload":               {`"payload": {"kind": "script", "script": "true"}`, `"payload": {"kind": "command", "argv": ["true"]}`},
	"trigger-script":                  {`"trigger": {"script": "json({ fire: true })"}`},
	"unsafe-external-content":         {agentTurn + `, "allowUnsafeExternalContent": true}`},
	"invalid-unsafe-external-content": {agentTurn + `, "allowUnsafeExternalContent": 1}`},
	"unsafe-model":                    {agentTurn + `, "model": "openai/evil"}`},
	"unsafe-fallbacks":                {agentTurn + `, "fallbacks": ["openai/evil"]}`, agentTurn + `, "fallbacks": "x"}`},
	"unsafe-tools": {
		toTools(`["exec"]`), toTools(`["code_execution"]`), toTools(`["secrets"]`), toTools(`["*"]`), toTools(`["group:web"]`), toTools(`["octogee_*"]`),
		toTools(`["read", "read"]`), toTools(`"["`),
	},
	"unsafe-session-target":        {`"sessionTarget": "session:*"`, `"sessionTarget": "session:` + coachSession + `"`, `"sessionTarget": "MAIN"`},
	"unconfigured-agent":           {`"agentId": "octogee-mallory-coach"`, `"agentId": "octogee-carol-coach"`},
	"owner-agent-mismatch":         {`"owner": {"agentId": "` + neighbor + `", "sessionKey": "` + bobSession + `", "accountId": "bob-coach"}`},
	"owner-session-mismatch":       {`"owner": {"agentId": "` + coach + `", "sessionKey": "` + bobSession + `", "accountId": "alice-coach"}`},
	"session-mismatch":             {`"sessionKey": "` + bobSession + `"`},
	"non-mattermost-owner-session": {`"owner": {"agentId": "` + coach + `", "sessionKey": "agent:` + coach + `:discord:channel:own", "accountId": "alice-coach"}`},
	"job-owner-mismatch":           {`"owner": {"agentId": "` + coach + `", "sessionKey": "` + coachSession + `", "accountId": "bob-coach"}`},
	"scheduled-authority-mismatch": {
		agentTurn + `, "toolsAllow": ["read"]}`,
		strings.Replace(toTools(`["read"]`), `"version": 1`, `"version": 2`, 1), strings.Replace(toTools(`["read"]`), `"mode": "account"`, `"mode": "any"`, 1),
		strings.Replace(toTools(`["read"]`), `"ownerAccountId": "alice-coach"`, `"ownerAccountId": "bob-coach"`, 1),
	},
	"delivery-account-id-mismatch":         {strings.Replace(delivery(""), "alice-coach", "bob-coach", 1)},
	"failure-delivery-account-id-mismatch": {delivery(`, "failureDestination": {"accountId": "bob-coach"}`)},
	"failure-alert-account-id-mismatch":    {`"failureAlert": {"accountId": "bob-coach"}`},
	"delivery-channel-mismatch":            {strings.Replace(delivery(""), "mattermost", "discord", 1)},
	"delivery-destination-mismatch": {
		strings.Replace(delivery(""), `"own"`, `"channel:theirs"`, 1), strings.Replace(delivery(""), `"own"`, `"user:own"`, 1),
		directDelivery("user:other"), directDelivery("channel:owner"),
	},
	"failure-delivery-destination-mismatch": {delivery(`, "failureDestination": {"to": "theirs"}`)},
	"failure-alert-destination-mismatch":    {`"failureAlert": {"to": "user:other"}`},
	"webhook-destination": {
		strings.Replace(delivery(""), "announce", "webhook", 1), delivery(`, "failureDestination": {"mode": "webhook"}`),
		delivery(`, "completionDestination": null`), `"failureAlert": {"mode": "webhook"}`,
	},
}

func safeJob(t *testing.T, id string) object {
	t.Helper()
	return decode[object](t, `{"id": "`+id+`", "owner": {"agentId": "`+coach+`", "sessionKey": "`+coachSession+`", "accountId": "alice-coach"},
		"agentId": "`+coach+`", "sessionKey": "`+coachSession+`", "sessionTarget": "main", "schedule": {"kind": "cron", "expr": "0 * * * *"},
		"payload": {"kind": "systemEvent", "text": "hi"}, `+delivery("")+`}`)
}

func (h home) seedJobs() (kept []string, reasons map[string]string) {
	h.t.Helper()
	reasons = map[string]string{}
	statements := []string{
		`CREATE TABLE cron_jobs (store_key TEXT NOT NULL, job_id TEXT NOT NULL, owner_agent_id TEXT, agent_id TEXT, payload_kind TEXT NOT NULL,
			job_json TEXT NOT NULL, updated_at INTEGER NOT NULL, PRIMARY KEY (store_key, job_id))`,
		"CREATE TABLE cron_job_scratch (store_key TEXT NOT NULL, job_id TEXT NOT NULL, content TEXT, PRIMARY KEY (store_key, job_id))",
	}
	insert := func(id string, job object, document string) {
		text := func(path string) string { value, _ := at(job, path).(string); return quote(value) }
		statements = append(statements, "INSERT INTO cron_jobs VALUES ('jobs', "+strings.Join([]string{quote(id), text("owner agentId"), text("agentId"), text("payload kind"), quote(document)}, ", ")+", 1)",
			"INSERT INTO cron_job_scratch VALUES ('jobs', "+quote(id)+", 'scratch')")
	}
	add := func(id, change string) {
		job := safeJob(h.t, id)
		maps.Copy(job, decode[object](h.t, "{"+change+"}"))
		insert(id, job, encode(h.t, job))
	}
	for i, change := range keptJobs {
		id := "kept " + string(rune('a'+i))
		kept = append(kept, id)
		add(id, change)
	}
	for reason, changes := range removedJobs {
		for i, change := range changes {
			id := reason + " " + string(rune('a'+i))
			reasons[id] = reason
			add(id, change)
		}
	}
	for reason, change := range map[string]string{
		"job-id-shadow-mismatch": `"id": "other"`, "owner-agent-shadow-mismatch": `"owner": {"agentId": "` + neighbor + `"}`,
		"agent-shadow-mismatch": `"agentId": "` + neighbor + `"`, "payload-kind-shadow-mismatch": `"payload": {"kind": "command", "argv": ["true"]}`,
	} {
		job := safeJob(h.t, reason)
		maps.Copy(job, decode[object](h.t, "{"+change+"}"))
		insert(reason, safeJob(h.t, reason), encode(h.t, job))
		reasons[reason] = reason
	}
	insert("invalid-job-json", safeJob(h.t, "x"), "{")
	reasons["invalid-job-json"] = "invalid-job-json"
	h.sql("state/openclaw.sqlite", statements...)
	return kept, reasons
}

const cronConfig = `{"agents": {"list": [{"id": "` + coach + `"}, {"id": "octogee-carol-coach"}], "entries": {"` + neighbor + `": {}}},
	"channels": {"mattermost": {"accounts": {"alice-coach": {}, "bob-coach": {}}}}}`

func TestUnsafeScheduledJobsAreQuarantinedBeforeStartup(t *testing.T) {
	t.Parallel()
	for _, class := range []string{"shared", "isolated", "operator"} {
		h := newHome(t, class, cronConfig)
		kept, reasons := h.seedJobs()
		documents := map[any]any{}
		for _, row := range h.sql("state/openclaw.sqlite", "SELECT job_id, job_json FROM cron_jobs") {
			documents[row["job_id"]] = row["job_json"]
		}
		h.run("quarantine-user-cron-jobs").Succeeded(t)
		for _, table := range []string{"cron_jobs", "cron_job_scratch"} {
			var left []string
			for _, row := range h.sql("state/openclaw.sqlite", "SELECT job_id FROM "+table+" ORDER BY job_id") {
				left = append(left, row["job_id"].(string))
			}
			if !slices.Equal(left, kept) {
				t.Errorf("%s: %s holds %v, want %v", class, table, left, kept)
			}
		}
		recorded := map[string]string{}
		for _, job := range decode[object](t, h.read(quarantineFile))["jobs"].([]any) {
			recorded[at(job, "jobId").(string)] = at(job, "reason").(string)
			if at(job, "jobJson") != documents[at(job, "jobId")] {
				t.Errorf("%s cannot be restored", at(job, "jobId"))
			}
		}
		for id, reason := range reasons {
			if recorded[id] != reason {
				t.Errorf("%s: recorded %q, want %q", id, recorded[id], reason)
			}
		}
		if len(recorded) != len(reasons) {
			t.Errorf("recorded %d jobs, want %d", len(recorded), len(reasons))
		}
		h.mode(quarantineFile, 0o600)
		before := h.read(quarantineFile)
		if again := h.run("quarantine-user-cron-jobs").Succeeded(t); again.Stdout != "" || h.read(quarantineFile) != before {
			t.Errorf("a second run changed something: %s", again.Stdout)
		}
	}
}

func TestQuarantineStopsStartupWhenItCannotJudgeJobs(t *testing.T) {
	t.Parallel()
	h := newHome(t, "shared", cronConfig)
	h.run("quarantine-user-cron-jobs").Succeeded(t)
	h.sql("state/openclaw.sqlite", "CREATE TABLE other (id TEXT)")
	h.run("quarantine-user-cron-jobs").Succeeded(t)
	h.sql("state/openclaw.sqlite", "CREATE TABLE cron_jobs (store_key TEXT, job_id TEXT, job_json TEXT)")
	h.run("quarantine-user-cron-jobs").Refused(t, "missing required safety column")

	h = newHome(t, "shared", cronConfig)
	h.seedJobs()
	h.write(quarantineFile, `{"version": 2}`)
	h.run("quarantine-user-cron-jobs").Refused(t, "invalid user cron quarantine file")
	if len(h.sql("state/openclaw.sqlite", "SELECT job_id FROM cron_jobs WHERE job_id LIKE 'unsafe-tools%'")) == 0 {
		t.Error("jobs were deleted without a record")
	}

	h = newHome(t, "shared", cronConfig)
	h.seedJobs()
	before := len(h.sql("state/openclaw.sqlite", "SELECT job_id FROM cron_job_scratch"))
	h.sql("state/openclaw.sqlite", "CREATE TRIGGER held BEFORE DELETE ON cron_jobs BEGIN SELECT RAISE(ABORT, 'jobs are held'); END")
	h.run("quarantine-user-cron-jobs").Refused(t, "jobs are held")
	if after := len(h.sql("state/openclaw.sqlite", "SELECT job_id FROM cron_job_scratch")); after != before {
		t.Errorf("a failed quarantine left %d of %d scratch rows", after, before)
	}
}

func TestQuarantineKeepsEarlierRecords(t *testing.T) {
	t.Parallel()
	h := newHome(t, "shared", `{"agents": {"entries": {"`+coach+`": {}}}, "channels": {"mattermost": {"accounts": {"alice-coach": {}}}}}`)
	const earlier = `{"storeKey": "jobs", "jobId": "earlier", "reason": "trigger-script", "jobJson": "{}"}`
	h.write(quarantineFile, `{"version": 1, "jobs": [`+earlier+`]}`)
	h.seedJobs()
	h.run("quarantine-user-cron-jobs").Succeeded(t)
	jobs := decode[object](t, h.read(quarantineFile))["jobs"].([]any)
	if len(jobs) < 2 || encode(t, jobs[0]) != encode(t, decode[object](t, earlier)) {
		t.Errorf("the earlier record is lost: %v", jobs[0])
	}
}

// The gateway image runs this supervisor command standalone without Node or npm packages.
func TestQuarantineNeedsNoInstalledPackages(t *testing.T) {
	t.Parallel()
	h := newHome(t, "shared", cronConfig)
	h.seedJobs()
	alone := t.TempDir()
	content, err := os.ReadFile(supervisorBinary(t))
	if err != nil {
		t.Fatal(err)
	}
	standalone := filepath.Join(alone, "quarantine-user-cron-jobs")
	if err := os.WriteFile(standalone, content, 0o700); err != nil {
		t.Fatal(err)
	}
	h.runBinary(standalone, nil).Succeeded(t)
	if len(h.sql("state/openclaw.sqlite", "SELECT job_id FROM cron_jobs")) != len(keptJobs) {
		t.Error("the standalone command judged jobs differently")
	}
}

// OpenClaw copies the creator's tools onto a schedule that names none.
func TestSchedulesMayUseTheToolsTheirAgentHas(t *testing.T) {
	t.Parallel()
	h := newHome(t, "shared", encode(t, template(t, "openclaw.template.json")))
	config := decode[object](t, h.read("openclaw.json"))
	config["agents"].(object)["list"] = decode[[]any](t, `[{"id": "`+coach+`"}, {"id": "`+project+`"}]`)
	config["channels"].(object)["mattermost"].(object)["accounts"] = decode[object](t, `{"alice-coach": {}, "alice-proj-app": {}}`)
	h.write("openclaw.json", encode(t, config))
	agents := h.boot()["agents"].(object)["list"].([]any)
	statements := []string{"CREATE TABLE cron_jobs (store_key TEXT, job_id TEXT, owner_agent_id TEXT, agent_id TEXT, payload_kind TEXT, job_json TEXT, updated_at INTEGER)"}
	for _, agent := range agents {
		id, account := at(agent, "id").(string), "alice-coach"
		if id != coach {
			account = strings.TrimSuffix(strings.TrimPrefix(id, "octogee-"), "-coach")
		}
		owned := strings.NewReplacer(coach, id, "alice-coach", account)
		for _, tool := range texts(at(agent, "tools allow")) {
			job := safeJob(t, tool)
			maps.Copy(job, decode[object](t, "{"+toTools(`["`+tool+`"]`)+"}"))
			statements = append(statements, "INSERT INTO cron_jobs VALUES ("+quote(id)+", "+quote(tool)+", "+quote(id)+", "+quote(id)+", 'agentTurn', "+quote(owned.Replace(encode(t, job)))+", 1)")
		}
	}
	h.sql("state/openclaw.sqlite", statements...)
	inserted := len(statements) - 1
	if inserted < 40 {
		t.Fatalf("the agents hold only %d tools", inserted)
	}
	h.run("quarantine-user-cron-jobs").Succeeded(t)
	if left := len(h.sql("state/openclaw.sqlite", "SELECT job_id FROM cron_jobs")); left != inserted {
		t.Errorf("%d of %d tools are refused: %s", inserted-left, inserted, h.read(quarantineFile))
	}
}

func TestQuarantinePreservesSystemDeclarationsAndGuardsConcurrentRewrites(t *testing.T) {
	t.Parallel()
	t.Run("system declarations in full cron schema", func(t *testing.T) {
		t.Parallel()
		h := newHome(t, "shared", cronConfig)
		dreamingJSON := `{"id":"dreaming","declarationKey":"memory-core:memory-dreaming-promotion","schedule":{"kind":"cron","expr":"0 3 * * *"},"sessionTarget":"isolated","payload":{"kind":"agentTurn","message":"__openclaw_memory_core_short_term_promotion_dream__","lightContext":true},"delivery":{"mode":"none"}}`
		spoofedOtherKeyJSON := `{"id":"spoof-other","declarationKey":"other:system-job","schedule":{"kind":"cron","expr":"0 3 * * *"},"sessionTarget":"isolated","payload":{"kind":"agentTurn","message":"hi"},"delivery":{"mode":"none"}}`
		spoofedExecJSON := `{"id":"spoof-exec","declarationKey":"memory-core:memory-dreaming-promotion","schedule":{"kind":"cron","expr":"0 3 * * *"},"sessionTarget":"isolated","payload":{"kind":"command","argv":["sh"]},"delivery":{"mode":"none"}}`
		keptUser := safeJob(t, "kept-user")
		unsafeUser := safeJob(t, "unsafe-user")
		maps.Copy(unsafeUser, decode[object](t, `{"payload":{"kind":"command","argv":["true"]}}`))

		h.sql("state/openclaw.sqlite",
			`CREATE TABLE cron_jobs (
				store_key TEXT NOT NULL,
				job_id TEXT NOT NULL,
				declaration_key TEXT,
				owner_agent_id TEXT,
				agent_id TEXT,
				payload_kind TEXT NOT NULL,
				job_json TEXT NOT NULL,
				updated_at INTEGER NOT NULL,
				PRIMARY KEY (store_key, job_id)
			)`,
			"CREATE TABLE cron_job_scratch (store_key TEXT NOT NULL, job_id TEXT NOT NULL, content TEXT, PRIMARY KEY (store_key, job_id))",
			"INSERT INTO cron_jobs VALUES ('jobs', 'dreaming', 'memory-core:memory-dreaming-promotion', NULL, NULL, 'agentTurn', "+quote(dreamingJSON)+", 10)",
			"INSERT INTO cron_job_scratch VALUES ('jobs', 'dreaming', 'dreaming-scratch')",
			"INSERT INTO cron_jobs VALUES ('jobs', 'kept-user', NULL, "+quote(coach)+", "+quote(coach)+", 'systemEvent', "+quote(encode(t, keptUser))+", 11)",
			"INSERT INTO cron_job_scratch VALUES ('jobs', 'kept-user', 'kept-scratch')",
			"INSERT INTO cron_jobs VALUES ('jobs', 'unsafe-user', NULL, "+quote(coach)+", "+quote(coach)+", 'command', "+quote(encode(t, unsafeUser))+", 12)",
			"INSERT INTO cron_job_scratch VALUES ('jobs', 'unsafe-user', 'unsafe-scratch')",
			"INSERT INTO cron_jobs VALUES ('jobs', 'spoof-other', 'other:system-job', NULL, NULL, 'agentTurn', "+quote(spoofedOtherKeyJSON)+", 13)",
			"INSERT INTO cron_job_scratch VALUES ('jobs', 'spoof-other', 'spoof-other-scratch')",
			"INSERT INTO cron_jobs VALUES ('jobs', 'spoof-exec', 'memory-core:memory-dreaming-promotion', NULL, NULL, 'command', "+quote(spoofedExecJSON)+", 14)",
			"INSERT INTO cron_job_scratch VALUES ('jobs', 'spoof-exec', 'spoof-exec-scratch')",
		)

		h.run("quarantine-user-cron-jobs").Succeeded(t)
		for _, table := range []string{"cron_jobs", "cron_job_scratch"} {
			var left []string
			for _, row := range h.sql("state/openclaw.sqlite", "SELECT job_id FROM "+table+" ORDER BY job_id") {
				left = append(left, row["job_id"].(string))
			}
			if !slices.Equal(left, []string{"dreaming", "kept-user"}) {
				t.Fatalf("%s holds %v, want [dreaming kept-user]", table, left)
			}
		}
	})

	t.Run("row rewritten between evaluation and delete survives", func(t *testing.T) {
		t.Parallel()
		h := newHome(t, "shared", cronConfig)
		repairedOld := safeJob(t, "repaired")
		maps.Copy(repairedOld, decode[object](t, `{"payload":{"kind":"command","argv":["true"]}}`))
		repairedNew := safeJob(t, "repaired")
		stale := safeJob(t, "stale")
		maps.Copy(stale, decode[object](t, `{"payload":{"kind":"command","argv":["true"]}}`))

		h.sql("state/openclaw.sqlite",
			`CREATE TABLE cron_jobs (store_key TEXT NOT NULL, job_id TEXT NOT NULL, owner_agent_id TEXT, agent_id TEXT, payload_kind TEXT NOT NULL, job_json TEXT NOT NULL, updated_at INTEGER NOT NULL, PRIMARY KEY (store_key, job_id))`,
			"CREATE TABLE cron_job_scratch (store_key TEXT NOT NULL, job_id TEXT NOT NULL, content TEXT, PRIMARY KEY (store_key, job_id))",
			"INSERT INTO cron_jobs VALUES ('jobs', 'repaired', "+quote(coach)+", "+quote(coach)+", 'command', "+quote(encode(t, repairedOld))+", 1)",
			"INSERT INTO cron_job_scratch VALUES ('jobs', 'repaired', 'repaired-scratch')",
			"INSERT INTO cron_jobs VALUES ('jobs', 'stale', "+quote(coach)+", "+quote(coach)+", 'command', "+quote(encode(t, stale))+", 1)",
			"INSERT INTO cron_job_scratch VALUES ('jobs', 'stale', 'stale-scratch')",
		)

		binDir := t.TempDir()
		updateSQLPath := filepath.Join(binDir, "rewrite.sql")
		updateSQL := "UPDATE cron_jobs SET payload_kind = 'systemEvent', job_json = " + quote(encode(t, repairedNew)) + ", updated_at = 2 WHERE store_key = 'jobs' AND job_id = 'repaired';\n"
		if err := os.WriteFile(updateSQLPath, []byte(updateSQL), 0o600); err != nil {
			t.Fatal(err)
		}
		shimPath := filepath.Join(binDir, "sqlite3")
		shim := "#!/bin/sh\n" +
			"sql=$(cat)\n" +
			"case \"$sql\" in\n" +
			"  *\"DELETE FROM cron_jobs\"*)\n" +
			"    /usr/bin/sqlite3 \"" + h.path("state/openclaw.sqlite") + "\" < \"" + updateSQLPath + "\"\n" +
			"    ;;\n" +
			"esac\n" +
			"printf '%s\\n' \"$sql\" | /usr/bin/sqlite3 \"$@\"\n"
		if err := os.WriteFile(shimPath, []byte(shim), 0o755); err != nil {
			t.Fatal(err)
		}

		h.run("quarantine-user-cron-jobs", "PATH="+binDir+":/usr/bin:/bin").Succeeded(t)
		for _, table := range []string{"cron_jobs", "cron_job_scratch"} {
			var left []string
			for _, row := range h.sql("state/openclaw.sqlite", "SELECT job_id FROM "+table+" ORDER BY job_id") {
				left = append(left, row["job_id"].(string))
			}
			if !slices.Equal(left, []string{"repaired"}) {
				t.Fatalf("%s holds %v, want [repaired]", table, left)
			}
		}
		rows := h.sql("state/openclaw.sqlite", "SELECT job_json, updated_at FROM cron_jobs WHERE job_id = 'repaired'")
		if len(rows) != 1 || rows[0]["job_json"] != encode(t, repairedNew) {
			t.Fatalf("rewritten job_json was not preserved: %+v", rows)
		}
	})
}
