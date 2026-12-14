package chatproxy

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/logging"
)

const (
	maxEnvelope   = 256 << 10
	maxAttachment = 100 << 20

	attachmentChunk = 256 << 10
	attachmentCarry = 8192
)

type activityDetail struct {
	*os.File
	name, media, digest string
	length              int64
	sensitive           bool
}

func (d *activityDetail) close() {
	if d.File != nil {
		_ = d.Close()
		_ = os.Remove(d.Name())
	}
}
func (d *activityDetail) read(part io.Reader) error {
	f, err := os.CreateTemp("", "gateway-activity-*")
	if err != nil {
		return err
	}
	d.File = f
	hash := sha256.New()
	buf := make([]byte, attachmentCarry+utf8.UTFMax+attachmentChunk)
	held := 0
	for {
		n, err := part.Read(buf[held : held+attachmentChunk])
		if n > 0 {
			d.length += int64(n)
			if d.length > maxAttachment {
				return activityProblem{413, "attachment_too_large"}
			}
			chunk := buf[held : held+n]
			hash.Write(chunk)
			if _, writeErr := f.Write(chunk); writeErr != nil {
				return writeErr
			}
			tail := buf[:held+n]
			end := len(tail)
			for end > len(tail)-4 && end > 0 && !utf8.Valid(tail[:end]) {
				end--
			}
			if !utf8.Valid(tail[:end]) {
				return invalid("invalid_attachment_encoding")
			}
			if !d.sensitive {
				window := string(tail[:end])
				d.sensitive = strings.Contains(window, "PRIVATE KEY-----") || redactActivity(window) != window
			}
			held = len(tail)
			if end > attachmentCarry {
				offset := end - attachmentCarry
				for !utf8.RuneStart(tail[offset]) {
					offset++
				}
				held = copy(buf, tail[offset:])
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
	}
	if !utf8.Valid(buf[:held]) {
		return invalid("invalid_attachment_encoding")
	}
	d.digest = fmt.Sprintf("%x", hash.Sum(nil))
	return nil
}
func (d *activityDetail) verify(a fields) error {
	switch {
	case a == nil && d.File == nil:
		return nil
	case a == nil:
		return invalid("unexpected_attachment")
	case d.File == nil:
		return invalid("attachment_missing")
	case d.name != a["filename"]:
		return invalid("attachment_filename_mismatch")
	case d.media != a["mediaType"]:
		return invalid("attachment_media_type_mismatch")
	case d.length != num(a, "byteLength"):
		return invalid("attachment_length_mismatch")
	case d.digest != a["sha256"]:
		return invalid("attachment_hash_mismatch")
	}
	if d.sensitive {
		const replacement = "[redacted: attachment contained secret material]"
		if err := d.Truncate(0); err != nil {
			return err
		}
		if _, err := d.WriteAt([]byte(replacement), 0); err != nil {
			return err
		}
		d.length = int64(len(replacement))
		d.digest = digest([]byte(replacement))
		a["byteLength"], a["sha256"] = d.length, d.digest
	}
	return nil
}
func redactActivity(s string) string { return logging.RedactSecrets(s, logging.RedactOptions{}) }
func readEnvelope(r *http.Request, d *activityDetail) (fields, error) {
	read := func(src io.Reader) (fields, error) {
		raw, err := io.ReadAll(io.LimitReader(src, maxEnvelope+1))
		if len(raw) > maxEnvelope {
			return nil, activityProblem{413, "json_too_large"}
		}
		var e fields
		if err != nil || json.Unmarshal(raw, &e) != nil {
			return nil, invalid("invalid_json")
		}
		return e, validateActivity(e)
	}
	media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if media == "application/json" {
		return read(r.Body)
	}
	if media != "multipart/form-data" {
		return nil, invalid("unsupported_content_type")
	}
	mr, err := r.MultipartReader()
	if err != nil {
		return nil, invalid("invalid_multipart")
	}
	var e fields
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, invalid("invalid_multipart")
		}
		switch {
		case part.FormName() == "envelope" && e == nil:
			e, err = read(part)
		case part.FormName() == "detail" && d.File == nil:
			_, params, _ := mime.ParseMediaType(part.Header.Get("Content-Disposition"))
			d.name = params["filename"]
			d.media, _, _ = mime.ParseMediaType(part.Header.Get("Content-Type"))
			err = d.read(part)
		default:
			return nil, invalid("invalid_multipart")
		}
		if err != nil {
			return nil, err
		}
	}
	if e == nil {
		return nil, invalid("multipart_envelope_missing")
	}
	return e, nil
}
func (p *ChatProxy) activity(w http.ResponseWriter, r *http.Request, b *HTTPRuntimeBroker) {
	c := http.NewResponseController(w)
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	r.Body = http.MaxBytesReader(w, r.Body, maxAttachment+maxEnvelope+1<<20)
	var d activityDetail
	defer d.close()
	e, err := readEnvelope(r, &d)
	_ = c.SetReadDeadline(time.Time{})
	if err == nil {
		err = d.verify(object(object(e, "item"), "attachment"))
	}
	if err == nil {
		item := object(e, "item")
		if item != nil {
			item["summary"] = redactActivity(field(item, "summary"))
			if detail := object(item, "detail"); detail != nil {
				detail["text"] = redactActivity(field(detail, "text"))
			}
		}
		hash := sha256.New()
		hash.Write(canonical(e))
		if d.File != nil {
			_, err = io.Copy(hash, io.NewSectionReader(d, 0, d.length))
		}
		if err == nil {
			ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
			defer cancel()
			writer := activityWriter{ctx: ctx, broker: b, envelope: e, ref: object(e, "ref"), detail: &d, base: p.cfg.MMInternalURL}
			var result fields
			result, err = writer.append(p, fmt.Sprintf("%x", hash.Sum(nil)))
			if err == nil {
				status := 201
				if result["outcome"] == "duplicate" {
					status = 200
				}
				nativeJSON(w, status, result)
				return
			}
		}
	}
	var problem activityProblem
	if !errors.As(err, &problem) {
		problem = unavailable
	}
	nativeJSON(w, problem.status, fields{"error": problem.code, "retryable": problem.status >= 500})
}
