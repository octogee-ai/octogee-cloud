package chatproxy

import (
	"maps"
	"reflect"
	"strings"
)

func (w *activityWriter) props() (fields, string, bool) {
	r, e := w.ref, w.envelope
	props := maps.Clone(r)
	delete(props, "requesterSessionKey")
	props["schemaVersion"], props["projectionKind"], props["eventKey"] = float64(3), "run", w.key
	props["attention"], props["status"] = "routine", "running"
	if w.root != "" {
		props["activityRootPostId"] = w.root
	}
	switch e["type"] {
	case started:
		props["kind"] = "activity.run-root"
		return props, "▶️ Agent run started", true
	case committed:
		a := object(e, "answer")
		props["kind"], props["answer"], props["status"] = "agent.answer-commit", a, a["terminalOutcome"]
		return props, "Answer committed", true
	}
	item := object(e, "item")
	message := field(item, "summary")
	silent := true
	props["kind"] = "activity." + field(item, "kind")
	if item["status"] == "failed" {
		props["status"], props["attention"] = "failed", "failure"
		silent = item["kind"] != "error"
	}
	if item["status"] == "waiting" {
		props["status"] = "waiting"
		if item["kind"] == "approval" {
			silent = false
			props["attention"] = "action-required"
			message = w.mention + " " + message
		}
	}
	if r["itemId"] == "activity.run-complete" {
		props["kind"] = "activity.run-complete"
		status := "failed"
		if strings.HasPrefix(message, "🛑") {
			status = "stopped"
		} else if item["status"] == "completed" {
			status = "completed"
		}
		props["status"] = status
	} else if detail := field(object(item, "detail"), "text"); detail != "" {
		message += "\n\n" + detail
	}
	return props, message, silent
}
func (w *activityWriter) getPost(id string) (fields, error) {
	if !nativeID.MatchString(id) {
		return nil, integrity
	}
	var post fields
	if err := w.mm.get(w.ctx, "posts/"+id, &post); err != nil {
		return nil, err
	}
	if post["id"] != id || post["channel_id"] != w.channel || num(post, "delete_at") > 0 {
		return nil, integrity
	}
	return post, nil
}
func (w *activityWriter) requiresAnswer() bool {
	m := mmRoute.FindStringSubmatch(field(w.ref, "sessionKey"))
	return w.ref["origin"] == "human" && has(w.ref, "inputPostId") && m != nil && m[2] != "direct" && m[5] == ""
}
func (w *activityWriter) verifyMain() error {
	post, err := w.getPost(w.main)
	if err != nil {
		w.senderMM = ""
		return err
	}
	if post["root_id"] != "" || !required(post, "user_id") || post["user_id"] == w.coach {
		w.senderMM = ""
		return integrity
	}
	w.senderMM = field(post, "user_id")
	if input := field(w.ref, "inputPostId"); input != "" && input != w.main {
		post, err = w.getPost(input)
		if err != nil {
			w.senderMM = ""
			return err
		}
		if post["root_id"] != w.main || !required(post, "user_id") || post["user_id"] == w.coach {
			w.senderMM = ""
			return integrity
		}
		w.senderMM = field(post, "user_id")
	}
	return nil
}
func (w *activityWriter) verifyAnswer(a fields, at int64) error {
	if !validAnswer(a) {
		return integrity
	}
	for _, v := range a["parts"].([]any) {
		part := v.(fields)
		post, err := w.getPost(field(part, "postId"))
		if err != nil {
			return err
		}
		if post["user_id"] != w.coach || post["root_id"] != w.main || num(post, "create_at") < 0 || num(post, "edit_at") < 0 || num(post, "delete_at") != 0 || at >= 0 && (num(post, "create_at") > at || num(post, "edit_at") > at) {
			return integrity
		}
		if has(part, "rootPostId") && part["rootPostId"] != w.main || has(part, "threadId") && part["threadId"] != w.main {
			return integrity
		}
		props := object(post, "props")
		if has(props, "octogee") {
			o := object(props, "octogee")
			if has(o, "kind") || has(o, "itemId") || has(o, "toolCallId") || num(o, "schemaVersion") != 3 || o["projectionKind"] != "run" {
				return integrity
			}
			for _, k := range strings.Fields("conversationId turnId runId agentId sessionKey origin mainChannelId mainRootPostId inputPostId") {
				if !reflect.DeepEqual(o[k], w.ref[k]) {
					return integrity
				}
			}
		}
	}
	return nil
}
func (w *activityWriter) verifyPost(post fields) error {
	expected, _, _ := w.props()
	props := object(object(post, "props"), "octogee")
	if post["channel_id"] != w.channel || post["root_id"] != w.main || post["user_id"] != w.coach || num(post, "delete_at") > 0 {
		return integrity
	}
	if w.envelope["type"] == started && has(props, "activityRootPostId") && props["activityRootPostId"] != post["id"] {
		return integrity
	}
	for _, key := range []string{"parentRunId", "retryOfRunId", "inputPostId"} {
		if has(expected, key) != has(props, key) {
			return integrity
		}
	}
	for k, v := range expected {
		if !reflect.DeepEqual(v, props[k]) {
			return integrity
		}
	}
	if w.envelope["type"] != committed {
		return nil
	}
	files, _ := post["file_ids"].([]any)
	if num(post, "edit_at") != 0 || num(post, "delete_at") != 0 || num(post, "create_at") < 0 || post["message"] != "Answer committed" || len(files) != 0 {
		return integrity
	}
	return w.verifyAnswer(object(props, "answer"), num(post, "create_at"))
}
func (w *activityWriter) committedPost(item string) (string, error) {
	key := eventKey(w.ref, item, 1)
	receipt, err := w.read(key)
	if err != nil {
		return "", err
	}
	if receipt["state"] != "committed" || receipt["eventKey"] != key || !nativeID.MatchString(field(receipt, "postId")) || receipt["postId"] == w.main {
		return "", unavailable
	}
	return field(receipt, "postId"), nil
}
func (w *activityWriter) verifyTurn() error {
	if w.envelope["type"] == started {
		return w.verifyMain()
	}
	root, err := w.committedPost(rootItem)
	if err != nil {
		return err
	}
	w.root = root
	if w.envelope["type"] == committed {
		return w.verifyAnswer(object(w.envelope, "answer"), -1)
	}
	if w.envelope["type"] != finalized || !w.requiresAnswer() {
		return nil
	}
	id, err := w.committedPost(answerItem)
	if err != nil {
		return err
	}
	post, err := w.getPost(id)
	if err != nil {
		return err
	}
	props := object(object(post, "props"), "octogee")
	answer := object(props, "answer")
	if answer["terminalOutcome"] != w.envelope["outcome"] || num(props, "ordinal") < 0 || num(props, "ordinal") >= num(w.ref, "ordinal") {
		return integrity
	}
	marker := *w
	marker.key = eventKey(w.ref, answerItem, 1)
	marker.envelope = fields{"type": committed, "answer": answer}
	marker.ref = maps.Clone(w.ref)
	marker.ref["itemId"], marker.ref["ordinal"] = answerItem, props["ordinal"]
	return marker.verifyPost(post)
}
