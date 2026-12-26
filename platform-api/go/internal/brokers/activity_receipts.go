package brokers

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

type record = map[string]any

func strField(m record, k string) string { v, _ := m[k].(string); return v }
func nested(m record, k string) record   { v, _ := m[k].(record); return v }
func nonempty(m record, k string) bool   { return strings.TrimSpace(strField(m, k)) != "" }
func val(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
func positiveTime(n any) int64 {
	var i int64
	switch v := n.(type) {
	case json.Number:
		parsed, err := v.Int64()
		if err != nil {
			return -1
		}
		i = parsed
	case float64:
		if float64(int64(v)) != v {
			return -1
		}
		i = int64(v)
	case int64:
		i = v
	default:
		return -1
	}
	if i < 0 || i > 1<<53-1 {
		return -1
	}
	return i
}
func uuid() string {
	var b [16]byte
	rand.Read(b[:])
	b[6] = b[6]&15 | 64
	b[8] = b[8]&63 | 128
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

var receiptKey = regexp.MustCompile("^[0-9a-f]{64}$")
var receiptDoc = regexp.MustCompile("^workspaces/([a-z0-9-]+)(?:/projects/([a-z0-9]{1,16}))?/channels/([a-z0-9]{1,17}|coach-dm)$")

func validAttachment(a record) bool {
	if a["state"] == "none" {
		return len(a) == 1
	}
	length := positiveTime(a["byteLength"])
	if length <= 0 || !receiptKey.MatchString(strField(a, "sha256")) {
		return false
	}
	if a["state"] == "attached" {
		return len(a) == 4 && nonempty(a, "fileId")
	}
	if !nonempty(a, "uploadId") || !nonempty(a, "filename") || len(a) != 6 {
		return false
	}
	switch a["state"] {
	case "upload-result-unknown":
		return nonempty(a, "reason")
	case "uploaded":
		return nonempty(a, "fileId")
	case "session-created", "uploading":
		n := positiveTime(a["fileOffset"])
		return n >= 0 && n <= length
	}
	return false
}
func validateReceiptInput(action string, m record) bool {
	if !receiptKey.MatchString(strField(m, "eventKey")) {
		return false
	}
	if action == "read" {
		return true
	}
	now := positiveTime(m["now"])
	if now < 0 {
		return false
	}
	if action == "claim" {
		lease := positiveTime(m["leaseMs"])
		return nonempty(m, "historyAnchorPostId") && receiptKey.MatchString(strField(m, "payloadDigest")) && nonempty(m, "leaseOwner") && lease > 0 && lease <= 60000 && now+lease < 1<<53
	}
	if !nonempty(m, "leaseToken") {
		return false
	}
	switch action {
	case "mark-posted":
		return nonempty(m, "postId")
	case "commit":
		return true
	case "attachment":
		return validAttachment(nested(m, "attachment"))
	}
	return false
}

type receiptWrite struct {
	status int
	body   record
	save   record
}

func receiptError(status int, reason string) receiptWrite {
	return receiptWrite{status: status, body: record{"error": reason}}
}

func nextReceipt(action string, in, current record) receiptWrite {
	if action == "read" {
		if current == nil {
			return receiptError(404, "not_found")
		}
		return receiptWrite{status: 200, body: record{"receipt": current}}
	}
	now := positiveTime(in["now"])
	if current != nil && (current["eventKey"] != in["eventKey"] || !validAttachment(nested(current, "attachment")) || !nonempty(current, "leaseToken") || positiveTime(current["leaseExpiresAt"]) < 0) {
		return receiptError(422, "receipt_unavailable")
	}
	if action == "claim" {
		recovered := current != nil
		switch {
		case current == nil:
			current = record{"eventKey": in["eventKey"], "payloadDigest": in["payloadDigest"], "historyAnchorPostId": in["historyAnchorPostId"], "attachment": record{"state": "none"}, "state": "claimed"}
		case current["payloadDigest"] != in["payloadDigest"]:
			return receiptError(409, "receipt_conflict")
		case current["state"] == "committed":
			return receiptWrite{status: 200, body: record{"outcome": "duplicate", "receipt": current}}
		case positiveTime(current["leaseExpiresAt"]) > now:
			return receiptError(409, "receipt_leased")
		}
		current["leaseOwner"], current["leaseToken"], current["leaseExpiresAt"], current["updatedAt"] = in["leaseOwner"], uuid(), now+positiveTime(in["leaseMs"]), now
		return receiptWrite{200, record{"outcome": "claimed", "recovered": recovered, "receipt": current}, current}
	}
	if current == nil {
		return receiptError(422, "receipt_unavailable")
	}
	if current["leaseToken"] != in["leaseToken"] || current["state"] == "committed" {
		return receiptError(409, "receipt_leased")
	}
	current["updatedAt"] = now
	switch action {
	case "attachment":
		current["attachment"] = in["attachment"]
	case "mark-posted":
		current["postId"], current["state"] = in["postId"], "posted"
	case "commit":
		current["state"] = "committed"
	}
	return receiptWrite{status: 204, save: current}
}

func transactReceipt(ctx context.Context, db *platformstate.Store, bound middleware.BoundTenant, action string, doc []string, in record) (receiptWrite, error) {
	gateway := bound.GatewayID
	var result receiptWrite
	tx, err := db.Pool().Begin(ctx)
	if err != nil {
		return result, err
	}
	defer tx.Rollback(ctx)
	schema := pgx.Identifier{db.Schema()}.Sanitize()
	var assigned bool
	err = tx.QueryRow(ctx,
		"SELECT EXISTS(SELECT FROM "+schema+".users u WHERE u.slug=$1 AND u.gateway_id=$2 AND ($3::boolean OR (EXISTS (SELECT 1 FROM "+schema+".gateway_assignments a WHERE a.gateway_id=$2 AND a.uid=u.uid AND a.state='serving') AND NOT EXISTS (SELECT 1 FROM "+schema+".gateway_assignments a WHERE a.gateway_id=$2 AND a.uid=u.uid AND a.state<>'serving'))) FOR SHARE OF u)",
		doc[1], gateway, bound.OwnerUID != "",
	).Scan(&assigned)
	if err != nil {
		return result, err
	}
	if !assigned {
		return receiptError(403, "forbidden"), nil
	}
	var exists bool
	args := []any{doc[1], doc[2], doc[3]}
	const where = " WHERE workspace_slug=$1 AND project_slug=$2 AND channel_id=$3"
	err = tx.QueryRow(ctx, "SELECT EXISTS(SELECT FROM "+schema+".workspace_channels"+where+" FOR KEY SHARE)", args...).Scan(&exists)
	if err != nil {
		return result, err
	}
	if !exists {
		return receiptError(404, "receipt_channel_not_found"), nil
	}
	key := fmt.Sprintf("%x", sha256.Sum256([]byte(strField(in, "eventKey"))))
	args = append(args, key)
	table := schema + ".activity_receipts"
	if action != "read" {
		if _, err = tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1::text, 0))", doc[0]+"/"+key); err != nil {
			return result, err
		}
	}
	var current record
	query := "SELECT receipt FROM " + table + where + " AND receipt_id=$4"
	if action != "read" {
		query += " FOR UPDATE"
	}
	err = tx.QueryRow(ctx, query, args...).Scan(&current)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return result, err
	}
	result = nextReceipt(action, in, current)
	if result.save == nil {
		return result, nil
	}
	if current == nil {
		var cmd pgconn.CommandTag
		cmd, err = tx.Exec(ctx, "INSERT INTO "+table+"(workspace_slug,project_slug,channel_id,receipt_id,receipt) VALUES($1,$2,$3,$4,$5) ON CONFLICT DO NOTHING", append(args, result.save)...)
		if err == nil && cmd.RowsAffected() == 0 {
			return receiptError(409, "receipt_leased"), nil
		}
	} else {
		_, err = tx.Exec(ctx, "UPDATE "+table+" SET receipt=$5"+where+" AND receipt_id=$4", append(args, result.save)...)
	}
	if err != nil {
		return receiptWrite{}, err
	}
	return result, tx.Commit(ctx)
}

func (d OpenClawRuntimeDeps) receiptRoute(w http.ResponseWriter, r *http.Request, action string) {
	body, err := server.ReadJSONMap(r)
	if err != nil {
		server.WriteError(w, 400, "invalid_request")
		return
	}
	bound, ok := boundGatewayForBroker(w, r, body)
	if !ok {
		return
	}
	doc := receiptDoc.FindStringSubmatch(strField(body, "channelDocPath"))
	if doc == nil || !platformstate.ValidUsername(doc[1]) || doc[2] != "" && doc[3] == "coach-dm" {
		server.WriteError(w, 400, "invalid_receipt_channel_path")
		return
	}
	input := body
	if action == "claim" {
		input = nested(body, "input")
	}
	if !validateReceiptInput(action, input) {
		server.WriteError(w, 400, "invalid_receipt_"+strings.ReplaceAll(action, "-", "_"))
		return
	}
	if d.DB == nil {
		server.WriteError(w, 503, "receipt_unavailable")
		return
	}
	result, err := transactReceipt(r.Context(), d.DB, bound, action, doc, input)
	if err != nil {
		server.WriteError(w, 503, "receipt_unavailable")
		return
	}
	if result.body == nil {
		w.WriteHeader(result.status)
		return
	}
	server.WriteJSON(w, result.status, result.body)
}
