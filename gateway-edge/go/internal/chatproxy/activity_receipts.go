package chatproxy

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"
)

var leased = activityProblem{503, "receipt_leased"}

func (w *activityWriter) call(path string, body fields) (fields, error) {
	body["channelDocPath"] = w.doc
	status, raw, err := w.broker.post(w.ctx, "/internal/openclaw/activity/write-receipts/"+path, body, map[int]bool{200: true, 204: true, 404: true, 409: true, 403: true})
	if err != nil {
		return nil, err
	}
	var response fields
	switch {
	case status == 404 && path == "read":
		return nil, nil
	case status == 204 && path != "read" && path != "claim":
		return nil, nil
	case status == 403:
		return nil, denied
	}
	if json.Unmarshal(raw, &response) != nil {
		return nil, unavailable
	}
	if status == 409 && response["error"] == "receipt_leased" {
		return nil, leased
	}
	if status == 409 && response["error"] == "receipt_conflict" {
		return nil, conflict
	}
	if status != 200 || object(response, "receipt") == nil {
		return nil, unavailable
	}
	return response, nil
}
func (w *activityWriter) read(key string) (fields, error) {
	body, err := w.call("read", fields{"eventKey": key})
	return object(body, "receipt"), err
}
func (w *activityWriter) update(action string, extra fields) error {
	if extra == nil {
		extra = fields{}
	}
	extra["eventKey"], extra["leaseToken"], extra["now"] = w.key, w.lease, time.Now().UnixMilli()
	_, err := w.call(action, extra)
	return err
}
func (w *activityWriter) history(anchor string) (fields, error) {
	limit := 100
	if anchor == "" {
		limit = 1
	}
	before := ""
	seen := map[string]bool{}
	for {
		path := fmt.Sprintf("channels/%s/posts?per_page=%d", w.channel, limit)
		if before != "" {
			path += "&before=" + before
		}
		var page fields
		if err := w.mm.get(w.ctx, path, &page); err != nil {
			return nil, err
		}
		order, ok := page["order"].([]any)
		if !ok || object(page, "posts") == nil {
			return nil, integrity
		}
		for _, v := range order {
			id, _ := v.(string)
			post := object(object(page, "posts"), id)
			if !nativeID.MatchString(id) || post["id"] != id {
				return nil, integrity
			}
			if anchor == "" || object(object(post, "props"), "octogee")["eventKey"] == w.key {
				return post, nil
			}
			if id == anchor {
				return nil, nil
			}
			before = id
		}
		if len(order) < limit {
			if anchor == "" || strings.HasPrefix(anchor, "empty:") {
				return nil, nil
			}
			return nil, integrity
		}
		if seen[before] {
			return nil, integrity
		}
		seen[before] = true
	}
}
func (w *activityWriter) claim(digest string) (fields, error) {
	existing, err := w.read(w.key)
	if err != nil {
		return nil, err
	}
	anchor := field(existing, "historyAnchorPostId")
	if anchor == "" {
		anchor = w.main
		if w.envelope["type"] != started {
			latest, err := w.history("")
			if err != nil {
				return nil, err
			}
			anchor = field(latest, "id")
			if anchor == "" {
				anchor = fmt.Sprintf("empty:%s:%d", w.channel, w.created)
			}
		}
	}
	return w.claimAt(digest, anchor)
}

func (w *activityWriter) claimAt(digest, anchor string) (fields, error) {
	input := fields{"eventKey": w.key, "payloadDigest": digest, "historyAnchorPostId": anchor, "leaseOwner": fmt.Sprintf("%s:%d", w.broker.gatewayID, os.Getpid()), "now": time.Now().UnixMilli(), "leaseMs": 30000}
	claim, err := w.call("claim", fields{"input": input})
	if err == leased {
		for delay := 2 * time.Millisecond; delay <= 128*time.Millisecond; delay *= 2 {
			select {
			case <-w.ctx.Done():
				return nil, w.ctx.Err()
			case <-time.After(delay):
			}
			current, err := w.read(w.key)
			if err != nil {
				return nil, err
			}
			if current == nil {
				return nil, unavailable
			}
			if current["payloadDigest"] != digest {
				return nil, conflict
			}
			if current["state"] == "committed" && current["eventKey"] == w.key {
				return fields{"outcome": "duplicate", "receipt": current}, nil
			}
		}
		return nil, unavailable
	}
	if err != nil {
		return nil, err
	}
	receipt := object(claim, "receipt")
	if receipt["eventKey"] != w.key || receipt["payloadDigest"] != digest {
		return nil, integrity
	}
	w.lease = field(receipt, "leaseToken")
	if claim["outcome"] == "duplicate" && receipt["state"] == "committed" {
		return claim, nil
	}
	if _, ok := claim["recovered"].(bool); !ok || claim["outcome"] != "claimed" || w.lease == "" || field(receipt, "historyAnchorPostId") == "" {
		return nil, integrity
	}
	return claim, nil
}
func (w *activityWriter) create(receipt fields) (string, error) {
	props, message, silent := w.props()
	path := "posts"
	if silent {
		path += "?silent=true"
	}
	body := fields{"channel_id": w.channel, "root_id": w.main, "pending_post_id": w.key, "props": fields{"octogee": props}}
	if w.detail.File != nil {
		id, err := w.upload(receipt)
		if err != nil {
			return "", err
		}
		if id != "" {
			body["file_ids"] = []string{id}
		} else {
			message += fmt.Sprintf("\n\n_attachment unavailable: expected %s (%d bytes)_", w.detail.digest, w.detail.length)
		}
	}
	body["message"] = message
	var created fields
	if err := w.mm.write(w.ctx, path, canonical(body), "application/json", &created); err != nil {
		return "", err
	}
	id := field(created, "id")
	if !nativeID.MatchString(id) {
		return "", integrity
	}
	return id, nil
}
func (w *activityWriter) deliver(claim fields) (string, bool, error) {
	receipt := object(claim, "receipt")
	id := field(receipt, "postId")
	duplicate := claim["outcome"] == "duplicate"
	if w.envelope["type"] == finalized {
		if duplicate {
			return "", true, nil
		}
		return "", false, w.update("commit", nil)
	}
	var post fields
	var err error
	switch {
	case id != "":
		post, err = w.getPost(id)
	case duplicate:
		return "", false, integrity
	case claim["recovered"] == true:
		post, err = w.history(field(receipt, "historyAnchorPostId"))
	}
	if err != nil {
		return "", false, err
	}
	recovered := post != nil
	if recovered {
		if err := w.verifyPost(post); err != nil {
			return "", false, err
		}
		id = field(post, "id")
		if duplicate {
			return id, true, nil
		}
	} else {
		id, err = w.create(receipt)
		if err != nil {
			return "", false, err
		}
	}
	if field(receipt, "postId") == "" {
		if err := w.update("mark-posted", fields{"postId": id}); err != nil {
			return "", false, err
		}
	}
	if !recovered && w.envelope["type"] == committed {
		post, err = w.getPost(id)
		if err != nil {
			return "", false, err
		}
		if err := w.verifyPost(post); err != nil {
			return "", false, err
		}
	}
	if a := object(receipt, "attachment"); a["state"] == "uploaded" {
		var files []fields
		if err := w.mm.get(w.ctx, "posts/"+id+"/files/info", &files); err != nil {
			return "", false, err
		}
		if len(files) != 1 || files[0]["id"] != a["fileId"] || num(files[0], "size") != w.detail.length {
			return "", false, integrity
		}
		if err := w.update("attachment", fields{"attachment": fields{"state": "attached", "fileId": a["fileId"], "byteLength": w.detail.length, "sha256": w.detail.digest}}); err != nil {
			return "", false, err
		}
	}
	return id, recovered, w.update("commit", nil)
}
func (w *activityWriter) hasFinalizedReceipt(proxy *ChatProxy) bool {
	runID := field(w.ref, "runId")
	if proxy != nil {
		if proxy.activityRuns.isFinalized(field(w.ref, "conversationId"), runID) {
			return true
		}
		if proxy.cfg.TurnRegistry != nil && proxy.cfg.TurnRegistry.IsFinalizedRun(field(w.ref, "agentId"), field(w.ref, "turnId"), runID) {
			return true
		}
	}
	// validateActivity enforces semanticVersion == 1 for finalized events, so
	// eventKey(w.ref, finalizedItem, 1) is the sole canonical finalized receipt key.
	receipt, err := w.read(eventKey(w.ref, finalizedItem, 1))
	if err != nil {
		return true
	}
	return receipt != nil && receipt["state"] == "committed"
}

func (w *activityWriter) append(proxy *ChatProxy, digest string) (fields, error) {
	if err := w.bind(&proxy.activityRuns); err != nil {
		return nil, err
	}
	if err := w.verifyTurn(); err != nil {
		return nil, err
	}
	claim, err := w.claim(digest)
	if err != nil {
		return nil, err
	}
	id, duplicate, err := w.deliver(claim)
	if err != nil {
		return nil, err
	}
	outcome := "persisted"
	if duplicate {
		outcome = "duplicate"
	}
	ids := []string{}
	if id != "" {
		ids = append(ids, id)
	}
	switch w.envelope["type"] {
	case started:
		w.root = id
		if proxy.cfg.TurnRegistry != nil && !duplicate && !w.hasFinalizedReceipt(proxy) {
			w.recordAttestedTurn(proxy.cfg.TurnRegistry)
		}
	case finalized:
		proxy.activityRuns.markFinalized(field(w.ref, "conversationId"), field(w.ref, "runId"))
		proxy.activityRuns.release(field(w.ref, "runId"), w.activityBinding)
		w.removeAttestedTurn(proxy.cfg.TurnRegistry)
	default:
		if proxy.cfg.TurnRegistry != nil && !duplicate && !w.hasFinalizedReceipt(proxy) {
			w.touchAttestedTurn(proxy.cfg.TurnRegistry)
		}
	}
	return fields{"outcome": outcome, "postIds": ids, "activityRootPostId": w.root}, nil
}
