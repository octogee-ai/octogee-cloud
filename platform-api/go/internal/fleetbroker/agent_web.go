package fleetbroker

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/netaddr"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

type webInput struct {
	owner, gateway, agent, request, provider, operation, depth string
	params                                                     map[string]any
}
type webError struct {
	status        int
	code, message string
}

func (e *webError) reply(w http.ResponseWriter) {
	server.WriteJSON(w, e.status, map[string]any{"error": e.message, "code": e.code})
}
func handleAgentWebSearch(w http.ResponseWriter, r *http.Request, d FleetDeps) {
	agentWeb(w, r, d, "search")
}
func handleAgentWebExtract(w http.ResponseWriter, r *http.Request, d FleetDeps) {
	agentWeb(w, r, d, "extract")
}

func agentWeb(w http.ResponseWriter, r *http.Request, d FleetDeps, operation string) {
	b, bound, ok := readFleetCall(w, r)
	if !ok {
		return
	}
	in := webInput{gateway: bound.GatewayID, agent: stringField(b, "agentId"), request: webString(b["requestId"], 1, 200), operation: operation}
	if !validUsageAgent.MatchString(in.agent) {
		server.WriteError(w, 400, "invalid_agent_id")
		return
	}
	if in.request == "" {
		server.WriteError(w, 400, "invalid_request_id")
		return
	}
	users, err := d.Store.ListUsersByGateway(r.Context(), in.gateway)
	if err != nil {
		server.WriteError(w, 503, "store_unavailable")
		return
	}
	for _, user := range users {
		if user.OpenClaw.AgentID == in.agent || slices.Contains(user.Agents.AgentIDs, in.agent) {
			in.owner = user.UID
			break
		}
	}
	if in.owner == "" {
		server.WriteError(w, 403, "forbidden")
		return
	}
	if reason := in.parse(b); reason != "" {
		server.WriteError(w, 400, reason)
		return
	}
	if d.WebLedger == nil {
		billingError("Platform billing gate unavailable").reply(w)
		return
	}
	now := time.Now
	if d.Now != nil {
		now = d.Now
	}
	out, problem := in.execute(r.Context(), d.WebLedger, d.OnBudgetInterruption, now().UnixMilli(), &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, os.Getenv)
	if problem != nil {
		problem.reply(w)
		return
	}
	server.WriteJSON(w, 200, out)
}

func webString(raw any, lo, hi int) string {
	v, _ := raw.(string)
	v = strings.TrimSpace(v)
	n := 0
	for _, r := range v {
		n += utf16.RuneLen(r)
		if n > hi {
			return ""
		}
	}
	if n < lo {
		return ""
	}
	return v
}
func webNumber(v any, limit int) int {
	var n float64
	switch x := v.(type) {
	case json.Number:
		n, _ = x.Float64()
	case float64:
		n = x
	case int:
		n = float64(x)
	}
	if n < 1 || n > float64(limit) || math.Trunc(n) != n {
		return 0
	}
	return int(n)
}

var webNumericHost = regexp.MustCompile(`^(?:0x[\da-f]+|\d+)(?:\.(?:0x[\da-f]+|\d+))*$`)

func publicWebURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Scheme != "https" && u.Scheme != "http" {
		return ""
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "" || host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".internal") {
		return ""
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		if ip.Unmap().Zone() != "" {
			return ""
		}
		ip = netaddr.Destination(ip)
		if !ip.IsGlobalUnicast() || ip.IsPrivate() {
			return ""
		}
		for _, prefix := range []string{"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "198.18.0.0/15", "240.0.0.0/4"} {
			if netip.MustParsePrefix(prefix).Contains(ip) {
				return ""
			}
		}
	} else if webNumericHost.MatchString(host) {
		return ""
	}
	if port := u.Port(); port != "" {
		if _, err := strconv.ParseUint(port, 10, 16); err != nil {
			return ""
		}
	}
	if u.Path == "" {
		u.Path = "/"
	}
	return u.String()
}
func (in *webInput) parse(b map[string]any) string {
	p := map[string]any{}
	in.params = p
	in.depth = "basic"
	if in.operation == "extract" {
		in.provider = "tavily"
		urls, ok := b["urls"].([]any)
		if !ok || len(urls) < 1 || len(urls) > 20 {
			return "invalid_urls"
		}
		normalized := make([]string, len(urls))
		for i, v := range urls {
			normalized[i] = publicWebURL(webString(v, 1, 4096))
			if normalized[i] == "" {
				return "invalid_urls"
			}
		}
		p["urls"] = normalized
		if q, ok := b["query"]; ok {
			v := webString(q, 1, 500)
			if v == "" {
				return "invalid_query"
			}
			p["query"] = v
		}
		if v, ok := b["extractDepth"]; ok {
			if v != "basic" && v != "advanced" {
				return "invalid_extract_depth"
			}
			in.depth = v.(string)
		}
		p["extract_depth"] = in.depth
		return ""
	}
	q := webString(b["query"], 2, 500)
	if q == "" {
		return "invalid_query"
	}
	p["query"] = q
	in.provider, _ = b["provider"].(string)
	ranges := []string{"day", "week", "month", "year"}
	switch in.provider {
	case "brave":
		if raw, ok := b["count"]; ok {
			n := webNumber(raw, 10)
			if n == 0 {
				return "invalid_search_options"
			}
			p["count"] = n
		}
		for key, dest := range map[string]string{"country": "country", "searchLang": "search_lang", "uiLang": "ui_lang"} {
			if raw, ok := b[key]; ok {
				hi := 10
				if key == "country" {
					hi = 2
				}
				v := webString(raw, 2, hi)
				if v == "" {
					return "invalid_search_options"
				}
				if key == "country" {
					v = strings.ToUpper(v)
				}
				p[dest] = v
			}
		}
		if raw, ok := b["freshness"]; ok {
			s, _ := raw.(string)
			i := slices.Index(ranges, s)
			if i < 0 {
				return "invalid_search_options"
			}
			p["freshness"] = []string{"pd", "pw", "pm", "py"}[i]
		}
	case "tavily":
		if b["searchDepth"] == "advanced" {
			in.depth = "advanced"
		}
		p["search_depth"] = in.depth
		p["include_answer"] = false
		if topic, _ := b["topic"].(string); slices.Contains([]string{"general", "news", "finance"}, topic) {
			p["topic"] = topic
		}
		if v, _ := b["timeRange"].(string); slices.Contains(ranges, v) {
			p["time_range"] = v
		}
		if raw, ok := b["maxResults"]; ok {
			n := webNumber(raw, 20)
			if n == 0 {
				return "invalid_search_options"
			}
			p["max_results"] = n
		}
		for key, dest := range map[string]string{"includeDomains": "include_domains", "excludeDomains": "exclude_domains"} {
			raw, ok := b[key]
			if !ok {
				continue
			}
			list, ok := raw.([]any)
			if !ok || len(list) > 20 {
				return "invalid_search_options"
			}
			values := make([]string, len(list))
			for i, item := range list {
				values[i] = webString(item, 1, 253)
				if values[i] == "" {
					return "invalid_search_options"
				}
			}
			p[dest] = values
		}
	default:
		return "invalid_provider"
	}
	return ""
}

func (in webInput) execute(ctx context.Context, ledger webLedger, notify func(string, string), now int64, client *http.Client, env func(string) string) (map[string]any, *webError) {
	name, priceKey, cost := "Tavily search", "TAVILY_COST_PER_CREDIT_USD", 0.008
	if in.provider == "brave" {
		name, priceKey, cost = "Brave search", "BRAVE_SEARCH_COST_PER_REQUEST_USD", 0.005
	} else if in.operation == "extract" {
		name = "Tavily extraction"
	}
	key := strings.TrimSpace(env(strings.ToUpper(in.provider) + "_API_KEY"))
	if key == "" {
		return nil, &webError{503, "provider_unconfigured", name + " is not configured"}
	}
	if raw := strings.TrimSpace(env(priceKey)); raw != "" {
		amount, err := strconv.ParseFloat(raw, 64)
		if err != nil || amount <= 0 || math.IsNaN(amount) || math.IsInf(amount, 0) {
			return nil, billingError("Platform billing gate unavailable")
		}
		cost = amount
	}
	billing, e := in.admit(ctx, ledger, notify, now)
	if e != nil {
		return nil, e
	}
	out, e := in.providerCall(ctx, client, key)
	if e != nil {
		return nil, e
	}
	entry := in.entry(now, cost, billing, out)
	if _, err := ledger.Record(ctx, entry); err != nil {
		return nil, billingError("Platform usage recording failed")
	}
	return out, nil
}
