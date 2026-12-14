package artifacts

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestArtifactFilenameLimitCountsCharactersAsTypeScript(t *testing.T) {
	for _, tc := range []struct {
		name, filename string
		valid          bool
	}{
		{"512 CJK characters", strings.Repeat("あ", 508) + ".pdf", true},
		{"513 CJK characters", strings.Repeat("あ", 509) + ".pdf", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := ParseArtifactRequestMap(map[string]any{
				"mattermostFileId": strings.Repeat("b", 26),
				"channelId":        strings.Repeat("c", 26),
				"sourcePostId":     strings.Repeat("d", 26),
				"runRootPostId":    strings.Repeat("e", 26),
				"filename":         tc.filename,
				"mediaType":        "application/pdf",
				"byteLength":       float64(4096),
			})
			if (err == nil) != tc.valid || tc.valid && req.Filename != tc.filename {
				t.Fatalf("ParseArtifactRequestMap err=%v, want valid=%v", err, tc.valid)
			}
		})
	}
}

type artifactRoundTrip func(*http.Request) (*http.Response, error)

func (f artifactRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestMattermostArtifactFileNameLimitCountsCharactersAsTypeScript(t *testing.T) {
	user, file, channel, post := strings.Repeat("a", 26), strings.Repeat("b", 26), strings.Repeat("c", 26), strings.Repeat("d", 26)
	for _, tc := range []struct {
		name, fileName string
		valid          bool
	}{
		{"512 CJK characters", strings.Repeat("あ", 512), true},
		{"513 CJK characters", strings.Repeat("あ", 513), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &http.Client{Transport: artifactRoundTrip(func(r *http.Request) (*http.Response, error) {
				var body any
				switch r.URL.Path {
				case "/api/v4/channels/" + channel + "/members/" + user:
					body = map[string]any{"channel_id": channel, "user_id": user}
				case "/api/v4/files/" + file + "/info":
					body = map[string]any{"id": file, "post_id": post, "name": tc.fileName, "mime_type": "application/pdf", "size": 4096}
				case "/api/v4/posts/" + post:
					body = map[string]any{"id": post, "channel_id": channel, "file_ids": []string{file}}
				default:
					return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
				}
				raw, _ := json.Marshal(body)
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(raw))}, nil
			})}
			access, err := NewMattermostAccess("http://mattermost.chat.svc.cluster.local:8065", "admin", nil, client)
			if err != nil {
				t.Fatal(err)
			}
			_, _, err = access.AuthorizeRequest(context.Background(), user, map[string]any{
				"mattermostFileId": file, "channelId": channel, "sourcePostId": post, "runRootPostId": post,
				"filename": "doc.pdf", "mediaType": "application/pdf", "byteLength": float64(4096),
			})
			metadataRefused := err != nil && strings.Contains(err.Error(), "file metadata is invalid")
			if metadataRefused == tc.valid {
				t.Fatalf("AuthorizeRequest err=%v, want metadata valid=%v", err, tc.valid)
			}
		})
	}
}
