package provisioner

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

var errConversation = errors.New("fresh restore cannot verify the private workspace conversation")
var mattermostIdentity = regexp.MustCompile("^[a-z0-9]{26}$")

func verifyRestoredConversation(ctx context.Context, snap *BrokerUserSnapshot, endpoint string) error {
	if snap.CustomerMMUserID == nil || snap.CoachMMUserID == nil || snap.CoachToken == "" {
		return errConversation
	}
	owner, coach := *snap.CustomerMMUserID, *snap.CoachMMUserID
	if !mattermostIdentity.MatchString(owner) || !mattermostIdentity.MatchString(coach) || owner == coach {
		return errConversation
	}
	channel := ""
	for _, ch := range snap.Channels {
		if ch.Scope == "workspace" && ch.Kind == "coach-dm" {
			if channel != "" || !mattermostIdentity.MatchString(ch.ChannelID) {
				return errConversation
			}
			channel = ch.ChannelID
		}
	}
	if channel == "" {
		return errConversation
	}
	base, err := url.Parse(endpoint)
	if err != nil || base.Host == "" || base.User != nil || base.RawQuery != "" || base.Fragment != "" || base.Scheme != "http" && base.Scheme != "https" {
		return errConversation
	}
	client := &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	get := func(path string) (map[string]any, error) {
		req, err := http.NewRequestWithContext(ctx, "GET", strings.TrimRight(base.String(), "/")+"/api/v4/"+path, nil)
		if err != nil {
			return nil, errConversation
		}
		req.Header.Set("Authorization", "Bearer "+snap.CoachToken)
		resp, err := client.Do(req)
		if err != nil {
			return nil, errConversation
		}
		defer resp.Body.Close()
		var row map[string]any
		if resp.StatusCode != 200 || json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&row) != nil || row == nil {
			return nil, errConversation
		}
		return row, nil
	}
	me, err := get("users/me")
	if err != nil || me["id"] != coach {
		return errConversation
	}
	ch, err := get("channels/" + channel)
	if err != nil || ch["id"] != channel || ch["type"] != "P" {
		return errConversation
	}
	member, err := get("channels/" + channel + "/members/" + owner)
	if err != nil || member["channel_id"] != channel || member["user_id"] != owner {
		return errConversation
	}
	page, err := get("channels/" + channel + "/posts?per_page=1")
	order, ok := page["order"].([]any)
	posts := preflightObject(page["posts"])
	if err != nil || !ok || posts == nil {
		return errConversation
	}
	if len(order) == 0 {
		return nil
	}
	postID, _ := order[0].(string)
	post := preflightObject(posts[postID])
	if !mattermostIdentity.MatchString(postID) || post == nil || post["channel_id"] != channel {
		return errConversation
	}
	thread, _ := post["root_id"].(string)
	if thread == "" {
		return nil
	}
	if !mattermostIdentity.MatchString(thread) {
		return errConversation
	}
	root, err := get("posts/" + thread)
	if err != nil || root["channel_id"] != channel || root["id"] != thread {
		return errConversation
	}
	return nil
}
