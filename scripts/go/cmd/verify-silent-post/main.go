// Command verify-silent-post checks Mattermost delivery and unread counters
// with a bot, a human author and a separate observer in an operator-selected channel.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

type config struct{ base, channel, user, name, bot, human, observer string }

func settings(args []string, env func(string) string) (config, error) {
	var c config
	f := flag.NewFlagSet("verify-silent-post", flag.ContinueOnError)
	f.StringVar(&c.base, "base-url", env("MM_URL"), "Mattermost URL")
	f.StringVar(&c.channel, "channel-id", env("MM_SILENT_PROBE_CHANNEL_ID"), "probe channel")
	f.StringVar(&c.user, "observer-user-id", env("MM_SILENT_PROBE_OBSERVER_USER_ID"), "observer ID")
	f.StringVar(&c.name, "observer-username", env("MM_SILENT_PROBE_OBSERVER_USERNAME"), "observer username")
	if err := f.Parse(args); err != nil {
		return c, err
	}
	if f.NArg() != 0 {
		return c, errors.New("expected named flags")
	}
	c.bot, c.human, c.observer = env("MM_BOT_TOKEN"), env("MM_HUMAN_TOKEN"), env("MM_OBSERVER_TOKEN")
	for _, v := range []*string{&c.base, &c.channel, &c.user, &c.name, &c.bot, &c.human, &c.observer} {
		*v = strings.TrimSpace(*v)
		if *v == "" {
			return c, errors.New("provide the URL, channel, observer ID and username, and MM_BOT_TOKEN, MM_HUMAN_TOKEN and MM_OBSERVER_TOKEN")
		}
	}
	c.base = strings.TrimRight(c.base, "/")
	u, err := url.Parse(c.base)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Scheme != "https" && u.Scheme != "http" {
		return c, errors.New("expected an HTTP(S) base URL")
	}
	return c, nil
}

type report struct {
	Persisted        bool `json:"persisted"`
	Delivered        bool `json:"websocketDelivered"`
	UnreadUnchanged  bool `json:"unreadUnchanged"`
	MentionUnchanged bool `json:"mentionUnchanged"`
	FinalNotifies    bool `json:"ordinaryFinalNotifies"`
	HumanDenied      bool `json:"humanSilentRejected"`
	PersistentDenied bool `json:"persistentSilentRejected"`
}

func (r report) ok() bool {
	return r.Persisted && r.Delivered && r.UnreadUnchanged && r.MentionUnchanged && r.FinalNotifies && r.HumanDenied && r.PersistentDenied
}

type counts struct {
	Messages *int `json:"msg_count"`
	Mentions *int `json:"mention_count"`
}
type post struct {
	ID    string
	Props struct {
		Silent bool `json:"silent_notification"`
	}
}

func (c config) request(ctx context.Context, method, path, token string, body []byte, out any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.base+"/api/v4/"+path, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		err = json.NewDecoder(resp.Body).Decode(out)
	}
	return resp.StatusCode, err
}

func (c config) unread(ctx context.Context) (counts, error) {
	var out counts
	path := "users/" + url.PathEscape(c.user) + "/channels/" + url.PathEscape(c.channel) + "/unread"
	status, err := c.request(ctx, "GET", path, c.observer, nil, &out)
	if err != nil {
		return out, err
	}
	if status != 200 || out.Messages == nil || out.Mentions == nil {
		return out, fmt.Errorf("invalid unread counts (HTTP %d)", status)
	}
	return out, nil
}

func (c config) send(ctx context.Context, actor, msg string, silent, persistent bool) (post, int, error) {
	path := "posts"
	if silent {
		path += "?silent=true"
	}
	data := map[string]any{"message": "@" + c.name + " " + msg, "channel_id": c.channel}
	if persistent {
		data["metadata"] = map[string]any{"priority": map[string]any{"priority": "urgent", "persistent_notifications": true}}
	}
	var out post
	raw, err := json.Marshal(data)
	if err != nil {
		return out, 0, err
	}
	status, err := c.request(ctx, "POST", path, actor, raw, &out)
	return out, status, err
}

// The socket buffers notifications that arrive before the corresponding HTTP response.
func wait(ctx context.Context, conn *websocket.Conn, id string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	for {
		var frame struct {
			Reply         int `json:"seq_reply"`
			Status, Event string
			Data          struct{ Post string }
		}
		if err := wsjson.Read(ctx, conn, &frame); err != nil {
			return err
		}
		if id == "" && frame.Reply == 1 {
			if frame.Status != "OK" {
				return errors.New("observer authentication failed")
			}
			return nil
		}
		if id != "" && frame.Event == "posted" {
			var p struct{ ID string }
			if json.Unmarshal([]byte(frame.Data.Post), &p) == nil && p.ID == id {
				return nil
			}
		}
	}
}

func probe(ctx context.Context, c config) (report, error) {
	var r report
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(c.base, "http")+"/api/v4/websocket", &websocket.DialOptions{
		HTTPClient: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	})
	if err != nil {
		return r, err
	}
	defer conn.CloseNow()
	conn.SetReadLimit(4 << 20)
	challenge := map[string]any{"seq": 1, "action": "authentication_challenge", "data": map[string]string{"token": c.observer}}
	if err = wsjson.Write(ctx, conn, challenge); err != nil {
		return r, err
	}
	if err = wait(ctx, conn, ""); err != nil {
		return r, err
	}
	before, err := c.unread(ctx)
	if err != nil {
		return r, err
	}
	nonce := rand.Text()
	deliver := func(msg string, silent bool) (counts, error) {
		p, status, err := c.send(ctx, c.bot, msg+nonce, silent, false)
		if err != nil {
			return counts{}, err
		}
		if status != 201 || p.ID == "" || silent && !p.Props.Silent {
			return counts{}, fmt.Errorf("bot post failed contract (HTTP %d)", status)
		}
		if err = wait(ctx, conn, p.ID); err != nil {
			return counts{}, err
		}
		return c.unread(ctx)
	}
	quiet, err := deliver("silent capability ", true)
	if err != nil {
		return r, err
	}
	normal, err := deliver("normal final ", false)
	if err != nil {
		return r, err
	}
	_, human, err := c.send(ctx, c.human, "human silent denial "+nonce, true, false)
	if err != nil {
		return r, err
	}
	_, persistent, err := c.send(ctx, c.bot, "persistent silent denial "+nonce, true, true)
	if err != nil {
		return r, err
	}
	return report{
		Persisted: true, Delivered: true,
		UnreadUnchanged: *quiet.Messages == *before.Messages, MentionUnchanged: *quiet.Mentions == *before.Mentions,
		FinalNotifies: *normal.Messages > *quiet.Messages && *normal.Mentions > *quiet.Mentions,
		HumanDenied:   human == 403, PersistentDenied: persistent == http.StatusBadRequest || persistent == http.StatusNotImplemented,
	}, nil
}

func main() {
	c, err := settings(os.Args[1:], os.Getenv)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	result, err := probe(ctx, c)
	cancel()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if err := json.NewEncoder(os.Stdout).Encode(result); err != nil || !result.ok() {
		fmt.Fprintln(os.Stderr, "Mattermost silent-post capability failed")
		os.Exit(1)
	}
	fmt.Println("Mattermost silent-post capability passed")
}
