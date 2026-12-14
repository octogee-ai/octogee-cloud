package fleetbroker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"unicode/utf16"
)

const maxWebResponse = 2 << 20

func webText(v any, limit int) string {
	s, _ := v.(string)
	n := 0
	for i, r := range s {
		n += utf16.RuneLen(r)
		if n > limit {
			return s[:i]
		}
	}
	return s
}

func (in webInput) providerCall(ctx context.Context, client *http.Client, key string) (map[string]any, *webError) {
	name := "Tavily"
	var req *http.Request
	var err error
	if in.provider == "brave" {
		name = "Brave search"
		req, err = http.NewRequestWithContext(ctx, "GET", "https://api.search.brave.com/res/v1/web/search", nil)
		if err == nil {
			q := url.Values{}
			for k, v := range in.params {
				if k == "query" {
					k = "q"
				}
				q.Set(k, fmt.Sprint(v))
			}
			req.URL.RawQuery = q.Encode()
			req.Header.Set("X-Subscription-Token", key)
		}
	} else {
		in.params["include_usage"] = true
		data, _ := json.Marshal(in.params)
		if in.operation == "extract" {
			req, err = http.NewRequestWithContext(ctx, "POST", "https://api.tavily.com/extract", bytes.NewReader(data))
		} else {
			req, err = http.NewRequestWithContext(ctx, "POST", "https://api.tavily.com/search", bytes.NewReader(data))
		}
		if err == nil {
			req.Header.Set("Authorization", "Bearer "+key)
			req.Header.Set("Content-Type", "application/json")
		}
	}
	failure := func(message string) *webError { return &webError{502, "provider_error", name + " " + message} }
	if err != nil {
		return nil, failure("request failed")
	}
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, failure("request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode == 429 {
		return nil, &webError{429, "provider_rate_limited", name + " rate limited"}
	}
	if resp.StatusCode/100 != 2 {
		return nil, failure("request failed")
	}
	if resp.ContentLength > maxWebResponse {
		return nil, failure("response exceeded the size limit")
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxWebResponse+1))
	if len(raw) > maxWebResponse {
		return nil, failure("response exceeded the size limit")
	}
	var body map[string]any
	if err != nil || json.Unmarshal(raw, &body) != nil || body == nil {
		return nil, failure("returned invalid JSON")
	}
	out := map[string]any{"provider": in.provider, "requestId": nil}
	if in.provider == "brave" {
		if id := resp.Header.Get("X-Request-Id"); id != "" {
			out["requestId"] = id
		}
		body = asObject(body["web"])
	} else {
		if id := webText(body["request_id"], 500); id != "" {
			out["requestId"] = id
		}
		credits, _ := asObject(body["usage"])["credits"].(float64)
		out["credits"] = max(0, credits)
	}
	rows, ok := body["results"].([]any)
	if !ok {
		return nil, failure("returned an invalid response")
	}
	if in.operation == "extract" {
		failed, ok := body["failed_results"].([]any)
		if _, has := body["failed_results"]; has && !ok {
			return nil, failure("returned an invalid extract response")
		}
		results := extractWebRows(rows, false)
		out["results"] = results
		out["successfulUrlCount"] = len(results)
		out["failures"] = extractWebRows(failed, true)
	} else {
		results := []map[string]any{}
		for _, row := range rows[:min(len(rows), 20)] {
			v := asObject(row)
			title := webText(v["title"], 1000)
			u, err := url.Parse(webText(v["url"], 4096))
			if title == "" || err != nil || u.Hostname() == "" || u.Scheme != "http" && u.Scheme != "https" {
				continue
			}
			if u.Path == "" {
				u.Path = "/"
			}
			snippet := v["description"]
			if snippet == nil {
				snippet = v["content"]
			}
			item := map[string]any{"title": title, "url": u.String(), "snippet": webText(snippet, 8000)}
			if age := webText(v["age"], 200); age != "" {
				item["age"] = age
			}
			if source := webText(asObject(v["profile"])["long_name"], 500); source != "" {
				item["source"] = source
			}
			results = append(results, item)
		}
		out["results"] = results
	}
	return out, nil
}

func extractWebRows(rows []any, failed bool) []map[string]string {
	out := []map[string]string{}
	for _, row := range rows[:min(len(rows), 20)] {
		v := asObject(row)
		address := webText(v["url"], 4096)
		if address == "" {
			continue
		}
		item := map[string]string{"url": address}
		if failed {
			item["error"] = webText(v["error"], 1000)
			if item["error"] == "" {
				item["error"] = "extraction failed"
			}
		} else {
			content := v["raw_content"]
			if content == nil {
				content = v["content"]
			}
			item["content"] = webText(content, 100000)
		}
		out = append(out, item)
	}
	return out
}
