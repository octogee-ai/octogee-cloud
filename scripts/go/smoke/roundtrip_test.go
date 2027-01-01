package smoke

import (
	"slices"
	"strings"
	"testing"
)

func TestTheRoundTripPassesOnAWorkingPlatform(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	first := c.smoke("kind-agent-round-trip", "--model="+model)
	first.Succeeded(t)
	want := []string{"gateway add --id=shared-a", "user add lin --email=lin@example.com", "user assign lin --to=shared-a", "lin asked on shared-a"}
	if !slices.Equal(c.changes, want) {
		t.Errorf("did %q, want %q", c.changes, want)
	}
	if c.pinned != `{"freeTierModelRef":"`+model+`","builderAgentModelRef":"`+model+`","builderAgentFallbackModelRef":null}` {
		t.Errorf("pinned %s", c.pinned)
	}
	if !strings.Contains(first.Stdout, "Ledger: 1 call(s) to openrouter/meta/muse-ember, 120 tokens") || strings.Contains(first.Stdout+first.Stderr, "secret") {
		t.Errorf("printed %s%s", first.Stdout, first.Stderr)
	}

	c.changes = nil
	c.smoke("kind-agent-round-trip", "--model="+model).Succeeded(t)
	if !slices.Equal(c.changes, []string{"lin asked on shared-a"}) {
		t.Errorf("the second run did %q", c.changes)
	}
}

func TestOnlyTheAgentsAnswerToThisPromptCounts(t *testing.T) {
	t.Parallel()
	const noReply = "Timed out after 300s waiting for a reply from lin-coach"
	reply := func(fields object) func(object) []object {
		return func(prompt object) []object {
			answer := object{"root_id": prompt["id"], "message": "I can hear you."}
			for key, value := range fields {
				answer[key] = value
			}
			return []object{answer}
		}
	}
	for name, broken := range map[string]struct {
		faults func(*cluster)
		want   string
	}{
		"no reply":               {func(c *cluster) { c.silent = true }, noReply},
		"another author":         {func(c *cluster) { c.replies = reply(object{"user_id": "chat-lin"}) }, noReply},
		"a system message":       {func(c *cluster) { c.replies = reply(object{"type": "system_join_channel"}) }, noReply},
		"a status card":          {func(c *cluster) { c.replies = reply(object{"props": object{"octogee": object{"kind": "status"}}}) }, noReply},
		"a deleted reply":        {func(c *cluster) { c.replies = reply(object{"delete_at": 1}) }, noReply},
		"an empty reply":         {func(c *cluster) { c.replies = reply(object{"message": " "}) }, noReply},
		"an older reply":         {func(c *cluster) { c.replies = reply(object{"create_at": 1}) }, noReply},
		"another model":          {func(c *cluster) { c.model = func(call object) { call["model"] = "other" } }, "no successful call to openrouter/meta/muse-ember for the user (recorded: openrouter/other HTTP 200)"},
		"a failed model call":    {func(c *cluster) { c.model = func(call object) { call["upstreamStatus"] = 503 } }, "(recorded: openrouter/meta/muse-ember HTTP 503). lin-coach replied: \"I can hear you.\""},
		"another user's call":    {func(c *cluster) { c.model = func(call object) { call["owner"] = "uid-ada" } }, "(recorded: none)"},
		"a call before the post": {func(c *cluster) { c.model = func(call object) { call["createdAt"] = int64(1) } }, "(recorded: none)"},
		"Activity of another one": {func(c *cluster) {
			c.ticket = func(ticket object) { ticket["sessionKey"] = "agent:octogee-ada-coach:mattermost:channel:coach-lin" }
		}, "Unexpected Activity ticket scope"},
		"Activity elsewhere": {func(c *cluster) { c.ticket = func(ticket object) { ticket["gatewayId"] = "shared-b" } }, "Unexpected Activity ticket scope"},
		"Activity hangs up":  {func(c *cluster) { c.hangUp = true }, "Activity socket disconnected"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newCluster(t)
			c.speed = 20
			broken.faults(c)
			result := c.smoke("kind-agent-round-trip", "--model="+model)
			result.Refused(t, broken.want)
			if strings.Contains(result.Stdout+result.Stderr, "secret of") {
				t.Errorf("printed a password: %s", result.Stderr)
			}
		})
	}
}

func TestActivityMustShowTheRunOfThisPrompt(t *testing.T) {
	t.Parallel()
	start, end := object{"phase": "start"}, object{"phase": "end"}
	run := func(session, id string, first int) []object {
		return []object{lifecycle(session, id, first, start), lifecycle(session, id, first+1, end)}
	}
	identified := func(session, message, id string) object {
		frame := said(session, message)
		frame["payload"].(object)["runId"] = id
		return frame
	}
	for name, activity := range map[string]struct {
		before func(session string) []object
		during func(session, prompt, message string) []object
		passes bool
	}{
		"on the channel": {passes: true, during: func(session, _, message string) []object {
			return append([]object{said(session, message)}, run(session, "r", 1)...)
		}},
		"named by the prompt, next to another": {passes: true, during: func(session, _, message string) []object {
			return slices.Concat([]object{identified(session, message, "r")}, run(session, "other", 1), run(session, "r", 3))
		}},
		"unnamed, next to another": {during: func(session, _, message string) []object {
			return slices.Concat([]object{said(session, message)}, run(session, "other", 1), run(session, "r", 3))
		}},
		"only another than the one named": {during: func(session, _, message string) []object {
			return append([]object{identified(session, message, "r")}, run(session, "other", 1)...)
		}},
		"another prompt": {during: func(session, _, _ string) []object {
			return append([]object{said(session, "Reply with one short sentence.")}, run(session, "r", 1)...)
		}},
		"another thread": {during: func(session, _, message string) []object {
			return append([]object{said(session+":thread:other", message)}, run(session+":thread:other", "r", 1)...)
		}},
		"another agent": {during: func(session, _, message string) []object {
			other := strings.Replace(session, "-lin-", "-ada-", 1)
			return append([]object{said(other, message)}, run(other, "r", 1)...)
		}},
		"unfinished": {during: func(session, _, message string) []object {
			return []object{said(session, message), lifecycle(session, "r", 1, start)}
		}},
		"without a start": {during: func(session, _, message string) []object {
			return []object{said(session, message), lifecycle(session, "r", 2, end)}
		}},
		"failed": {during: func(session, _, message string) []object {
			return []object{said(session, message), lifecycle(session, "r", 1, start), lifecycle(session, "r", 2, object{"phase": "error"}), lifecycle(session, "r", 3, end)}
		}},
		"aborted": {during: func(session, _, message string) []object {
			return []object{said(session, message), lifecycle(session, "r", 1, start), lifecycle(session, "r", 2, object{"phase": "end", "aborted": true})}
		}},
		"finished before the prompt": {during: func(session, _, message string) []object {
			return append(run(session, "r", 1), said(session, message))
		}},
		"underway before the prompt": {
			before: func(session string) []object { return []object{lifecycle(session, "r", 1, start)} },
			during: func(session, _, message string) []object {
				return append([]object{said(session, message)}, run(session, "r", 2)...)
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newCluster(t)
			c.speed, c.before, c.during = 10, activity.before, activity.during
			result := c.smoke("kind-agent-round-trip")
			if activity.passes {
				result.Succeeded(t)
				return
			}
			result.Refused(t, "waiting for native Activity start and completion for this Coach prompt")
		})
	}
}

func TestSmokesRefuseUnusableArguments(t *testing.T) {
	t.Parallel()
	a, b := strings.Repeat("a", 40), strings.Repeat("b", 40)
	builds := []string{"--previous=" + a, "--candidate=" + b}
	for _, invalid := range []struct {
		smoke string
		args  []string
		want  string
	}{
		{"kind-agent-round-trip", []string{"--gateway=Shared_A"}, "Invalid gateway id: Shared_A"},
		{"kind-agent-round-trip", []string{"--user=../lin"}, "Invalid user name: ../lin"},
		{"kind-agent-round-trip", []string{"--model=gpt"}, "--model needs a platform model ref"},
		{"kind-agent-round-trip", []string{"--reply-timeout=0"}, "--reply-timeout needs a positive number of seconds"},
		{"kind-agent-round-trip", []string{"--reply-timeout=soon"}, "--reply-timeout needs a positive number of seconds"},
		{"kind-agent-round-trip", []string{"--user="}, "--user needs a value"},
		{"kind-agent-round-trip", []string{"--teammate=ada"}, "Unknown option --teammate"},
		{"kind-isolated-gateway", []string{"--teammate=lin"}, "--teammate needs a valid user name different from --user"},
		{"kind-upgrade", append([]string{"roll"}, builds...), "The first argument is seed or verify"},
		{"kind-upgrade", []string{"seed", "--previous=" + a[:7], "--candidate=" + b}, "--previous needs a full 40-character commit SHA"},
		{"kind-upgrade", []string{"seed", "--previous=" + a}, "--candidate needs a full 40-character commit SHA"},
		{"kind-upgrade", []string{"seed", "--previous=" + a, "--candidate=" + a}, "--previous and --candidate name the same build"},
		{"kind-upgrade", append([]string{"seed", "--park-returned"}, builds...), "--park-returned needs a value"},
	} {
		c := newCluster(t)
		result := c.smoke(invalid.smoke, invalid.args...)
		result.Refused(t, invalid.want)
		if len(result.Calls) > 0 {
			t.Errorf("%q ran %s", invalid.args, result.Calls)
		}
	}
}

func TestFleetOutputThatIsNotJSONIsNotRepeated(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.garbled = "user issue-passwords"
	result := c.smoke("kind-agent-round-trip")
	result.Refused(t, "octogee-fleet user issue-passwords lin printed output that is not JSON")
	if strings.Contains(result.Stdout+result.Stderr, "secret") {
		t.Errorf("printed %s", result.Stderr)
	}
}
