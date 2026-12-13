package chatproxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
)

var missingActivityObject = errors.New("mattermost object not found")

func (m activityMM) write(ctx context.Context, path string, body []byte, media string, to any) error {
	req, err := http.NewRequestWithContext(ctx, "POST", strings.TrimRight(m.base, "/")+"/api/v4/"+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+m.token)
	req.Header.Set("Content-Type", media)
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == 204 {
		return nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return unavailable
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(to)
}
func (w *activityWriter) upload(receipt fields) (string, error) {
	a := object(receipt, "attachment")
	d := w.detail
	update := func(state string) error {
		a["state"] = state
		receipt["attachment"] = a
		return w.update("attachment", fields{"attachment": a})
	}
	var session fields
	if a["state"] == "none" {
		name := field(object(object(w.envelope, "item"), "attachment"), "filename")
		if err := w.mm.write(w.ctx, "uploads", canonical(fields{"channel_id": w.channel, "filename": name, "file_size": d.length}), "application/json", &session); err != nil {
			return "", err
		}
		if !nativeID.MatchString(field(session, "id")) || num(session, "file_offset") < 0 {
			return "", integrity
		}
		a = fields{"uploadId": session["id"], "fileOffset": session["file_offset"], "filename": name, "byteLength": d.length, "sha256": d.digest}
		if err := update("session-created"); err != nil {
			return "", err
		}
	}
	if a["sha256"] != d.digest {
		return "", integrity
	}
	if a["state"] == "upload-result-unknown" {
		return "", nil
	}
	if !oneOf(a["state"], "session-created uploading uploaded attached") {
		return "", integrity
	}
	id := field(a, "uploadId")
	offset := int64(-1)
	for oneOf(a["state"], "session-created uploading") {
		if !nativeID.MatchString(id) {
			return "", integrity
		}
		if session == nil {
			err := w.mm.get(w.ctx, "uploads/"+id, &session)
			if errors.Is(err, missingActivityObject) {
				delete(a, "fileOffset")
				a["reason"] = "session no longer available"
				return "", update("upload-result-unknown")
			}
			if err != nil {
				return "", err
			}
		}
		next := num(session, "file_offset")
		if session["id"] != id || next < 0 || next >= d.length {
			return "", integrity
		}
		if next <= offset {
			return "", unavailable
		}
		offset = next
		session = nil
		a["fileOffset"] = offset
		if err := update("uploading"); err != nil {
			return "", err
		}
		buf := make([]byte, min(5<<20, d.length-offset))
		if _, err := d.ReadAt(buf, offset); err != nil {
			return "", err
		}
		var result fields
		err := w.mm.write(w.ctx, "uploads/"+id, buf, "application/octet-stream", &result)
		if err != nil || result == nil {
			continue
		}
		if !nativeID.MatchString(field(result, "id")) || num(result, "size") != d.length {
			return "", integrity
		}
		delete(a, "fileOffset")
		a["fileId"] = result["id"]
		if err := update("uploaded"); err != nil {
			return "", err
		}
	}
	file := field(a, "fileId")
	if !nativeID.MatchString(file) {
		return "", integrity
	}
	var info fields
	if err := w.mm.get(w.ctx, "files/"+file+"/info", &info); err != nil {
		return "", err
	}
	if info["id"] != file || num(info, "size") != d.length {
		return "", integrity
	}
	return file, nil
}
