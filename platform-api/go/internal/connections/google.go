package connections

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

const googleBase = "https://www.googleapis.com/auth/"

var googleScopes = map[string]string{"drive": "drive.file", "drive-full": "drive.readonly", "calendar": "calendar.events", "gmail": "gmail.modify", "tasks": "tasks", "contacts": "contacts.readonly"}

type capability struct {
	Stage     string `json:"stage"`
	Available bool   `json:"available"`
}

func stringList(input any) []string {
	if ss, ok := input.([]string); ok {
		return ss
	}
	raw, _ := input.([]any)
	out := make([]string, 0, len(raw))
	for _, v := range raw {
		if s := str(v); s != "" {
			out = append(out, s)
		}
	}
	return out
}
func (d Deps) config(key string) string {
	s := strings.TrimSpace(d.Getenv(key))
	if s == "placeholder" {
		return ""
	}
	return s
}
func (d Deps) googleAvailability(ctx context.Context, uid string) (map[string]capability, error) {
	raw, err := d.Store.Config.GetPlatformConfig(ctx, "connect")
	if err != nil {
		return nil, err
	}
	caps := map[string]capability{}
	for key := range googleScopes {
		caps[key] = capability{Stage: "off"}
	}
	if raw == nil {
		return caps, nil
	}
	allow, ok := raw.Value["googleAllowlistUids"].([]any)
	stages, _ := raw.Value["googleStages"].(map[string]any)
	if !ok || len(stages) != len(caps) || len(allow) != len(stringList(allow)) {
		return nil, errors.New("invalid connect config")
	}
	permitted := slices.Contains(stringList(allow), uid)
	for key := range caps {
		stage := str(stages[key])
		if stage != "on" && stage != "allowlist" && stage != "off" {
			return nil, errors.New("invalid stage")
		}
		caps[key] = capability{Stage: stage, Available: stage == "on" || stage == "allowlist" && permitted}
	}
	return caps, nil
}
func (d Deps) pickerConfig() map[string]string {
	id, key, app := d.config("GOOGLE_PICKER_CLIENT_ID"), d.config("GOOGLE_PICKER_API_KEY"), d.config("GOOGLE_PICKER_APP_ID")
	if id == "" || id == d.config("GOOGLE_CLIENT_ID") || key == "" || app == "" {
		return nil
	}
	return map[string]string{"clientId": id, "apiKey": key, "appId": app}
}
func (d Deps) availability(w http.ResponseWriter, r *http.Request, u *platformstate.PlatformUserRecord) {
	caps, err := d.googleAvailability(r.Context(), u.UID)
	if err != nil {
		problem(w, 503, "connect_config_invalid")
		return
	}
	providers := map[string]any{}
	for _, id := range []string{"google", "github", "microsoft"} {
		prefix := strings.ToUpper(id)
		configured := d.config(prefix+"_CLIENT_ID") != "" && d.config(prefix+"_CLIENT_SECRET") != ""
		entry := map[string]any{"configured": configured, "available": configured}
		if id == "google" {
			anyEnabled := false
			for _, v := range caps {
				anyEnabled = anyEnabled || v.Available
			}
			entry["available"] = configured && anyEnabled
			entry["pickerConfigured"] = d.pickerConfig() != nil
			entry["capabilities"] = caps
		}
		providers[id] = entry
	}
	jsonReply(w, 200, map[string]any{"providers": providers})
}

type pickedFile struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	MimeType string `json:"mimeType"`
}

func files(v any) []pickedFile {
	arr, _ := v.([]any)
	valid := make([]pickedFile, 0, len(arr))
	for _, raw := range arr {
		obj, _ := raw.(map[string]any)
		id, name, mime := str(obj["id"]), str(obj["name"]), str(obj["mimeType"])
		if id != "" && name != "" && mime != "" {
			valid = append(valid, pickedFile{id, name, mime})
		}
	}
	return valid
}
func integration(ctx context.Context, db *platformstate.Store, uid, id string) (map[string]any, error) {
	rows, err := db.Users.ListConnectors(ctx, uid, id)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return rows[0], nil
}
func reject(w http.ResponseWriter, code int, reason string) {
	jsonReply(w, code, map[string]any{"ok": false, "reason": reason})
}
func (d Deps) picker(w http.ResponseWriter, r *http.Request, u *platformstate.PlatformUserRecord) {
	config := d.pickerConfig()
	if config == nil {
		problem(w, 503, "Google Drive picker is not configured")
		return
	}
	row, err := integration(r.Context(), d.Store, u.UID, "google")
	if err != nil {
		problem(w, 503, "Cannot read integration")
		return
	}
	if !slices.Contains(stringList(row["scopes"]), googleBase+"drive.file") {
		reject(w, 422, "drive_not_connected")
		return
	}
	_, reason, err := d.Reader.ReadFreshToken(r.Context(), u.UID, "google")
	if err != nil {
		problem(w, 503, "Provider unavailable")
		return
	}
	if reason != "" {
		tokenFailure(w, reason)
		return
	}
	label := strings.TrimSpace(str(row["accountLabel"]))
	if label == "" {
		reject(w, 422, "google_account_unknown")
		return
	}
	config["accountHint"] = label
	w.Header().Set("Pragma", "no-cache")
	jsonReply(w, 200, config)
}
func tokenFailure(w http.ResponseWriter, reason string) {
	if reason == "reauth_required" {
		reject(w, 409, reason)
		return
	}
	reject(w, 422, "not_connected")
}
func (d Deps) picked(w http.ResponseWriter, r *http.Request, u *platformstate.PlatformUserRecord) {
	b, ok := bodyObject(w, r)
	if !ok {
		return
	}
	added, removed := files(b["add"]), stringList(b["remove"])
	if len(added)+len(removed) == 0 {
		problem(w, 400, "add or remove required")
		return
	}
	drop := map[string]bool{}
	for _, k := range removed {
		drop[k] = true
	}
	for _, f := range added {
		drop[f.ID] = true
	}
	var result []pickedFile
	var reason string
	ctx := r.Context()
	err := d.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "connect.picked-files"}, func(tx *platformstate.Store) error {
		reason = ""
		row, err := integration(ctx, tx, u.UID, "google")
		if err != nil {
			return err
		}
		if row["status"] != "connected" {
			reason = "not_connected"
			return nil
		}
		if !slices.Contains(stringList(row["scopes"]), googleBase+"drive.file") {
			reason = "drive_not_connected"
			return nil
		}
		detail, _ := row["detail"].(map[string]any)
		if detail == nil {
			detail = map[string]any{}
		}
		result = []pickedFile{}
		for _, f := range files(detail["pickedFiles"]) {
			if !drop[f.ID] {
				result = append(result, f)
			}
		}
		result = append(result, added...)
		if len(result) > 500 {
			reason = "limit"
			return nil
		}
		detail["pickedFiles"] = result
		row["detail"] = detail
		row["updatedAt"] = d.Now().UnixMilli()
		return tx.Users.PutConnector(ctx, row)
	})
	if err != nil {
		problem(w, 503, "Cannot update integration")
		return
	}
	if reason == "limit" {
		problem(w, 400, "picked files capped at 500")
		return
	}
	if reason != "" {
		reject(w, 422, reason)
		return
	}
	jsonReply(w, 200, map[string]any{"ok": true, "pickedFiles": result})
}
