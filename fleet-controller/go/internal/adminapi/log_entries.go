package adminapi

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Keep the octogee-fleet protocol in sync with core/src/fleet-logs.ts.
var (
	logName      = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9-]*$`)
	logMigration = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9:_-]*$`)
	logSince     = regexp.MustCompile(`^([1-9][0-9]*)([smhd])$`)
	logLevels    = []string{"DEFAULT", "DEBUG", "INFO", "NOTICE", "WARNING", "ERROR", "CRITICAL", "ALERT", "EMERGENCY"}
	logServices  = map[string]string{"glm-controller": "cowboy", "octogee-api": "api", "octogee-gateway": "gateway", "octogee-gateway-edge": "gateway-edge", "octogee-gitea": "gitea"}
	logEscapes   = regexp.MustCompile(`(?:\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)|(?:\x1b\[|\x{9b})[0-?]*[ -/]*[@-~]|\x1b.)`)
	logPrefix    = regexp.MustCompile(`^\d{4}-\d\d-\d\d[T ]\d\d:\d\d:\d\d(?:\.\d+)?(?:Z|[+-]\d\d:\d\d)\s*`)
)

const logTimeFormat = "2006-01-02T15:04:05.000Z"

type logsQuery struct {
	level           int
	services, users []string
	since           time.Duration
	follow          bool
	scope           string
}

func logService(s string) string { return cmp.Or(logServices[s], s) }

func logSeverity(v any) string {
	if v == nil {
		return "DEFAULT"
	}
	name := strings.ToUpper(fmt.Sprint(v))
	switch name {
	case "WARN":
		return "WARNING"
	case "TRACE":
		return "DEBUG"
	case "FATAL":
		return "CRITICAL"
	}
	if n, err := strconv.ParseUint(name, 10, 32); err == nil {
		if n%100 == 0 && n/100 < uint64(len(logLevels)) {
			return logLevels[n/100]
		}
		return "DEFAULT"
	}
	return name
}

func parseLogsQuery(raw string) (logsQuery, error) {
	q := logsQuery{level: slices.Index(logLevels, "INFO"), since: 10 * time.Minute, follow: true}
	values, err := url.ParseQuery(raw)
	if err != nil {
		return q, errors.New("invalid log query")
	}
	for key, parts := range values {
		if len(parts) != 1 {
			return q, fmt.Errorf("%s must be given once", key)
		}
		v := parts[0]
		switch key {
		case "level":
			q.level = slices.Index(logLevels, logSeverity(v))
			if q.level < 0 {
				return q, errors.New("invalid log level")
			}
		case "gateway":
			if !logName.MatchString(v) {
				return q, errors.New("invalid gateway")
			}
		case "migration":
			if !logMigration.MatchString(v) {
				return q, errors.New("invalid migration id")
			}
		case "service", "user":
			for name := range strings.SplitSeq(v, ",") {
				name = strings.TrimSpace(name)
				if !logName.MatchString(name) {
					return q, fmt.Errorf("invalid %s", key)
				}
				if key == "service" {
					q.services = append(q.services, logService(name))
				} else {
					q.users = append(q.users, name)
				}
			}
		case "follow":
			if v != "true" && v != "false" {
				return q, errors.New("follow must be true or false")
			}
			q.follow = v == "true"
		case "since":
			if values.Get("follow") != "false" {
				return q, errors.New("since applies only when follow is false")
			}
			match := logSince.FindStringSubmatch(v)
			if match == nil {
				return q, errors.New("since must be a positive duration such as 30m or 2h")
			}
			n, err := strconv.ParseInt(match[1], 10, 64)
			unit := map[string]time.Duration{"s": time.Second, "m": time.Minute, "h": time.Hour, "d": 24 * time.Hour}[match[2]]
			if err != nil || n > int64((1<<63-1)/unit) {
				return q, errors.New("since duration too large")
			}
			q.since = time.Duration(n) * unit
		default:
			return q, fmt.Errorf("unknown log parameter: %s", key)
		}
	}
	// Only allow the validated identifiers in this expression. Level, user and
	// service are matched locally against decoded Kubernetes and VM envelopes.
	if id := values.Get("gateway"); id != "" {
		q.scope = fmt.Sprintf(` AND (jsonPayload.gatewayId="%[1]s" OR resource.labels.pod_name=~"^octogee-gateway-%[1]s(-r[0-9]+)?-[a-z0-9]+-[a-z0-9]+$" OR jsonPayload.container.metadata."ai.octogee.gateway-id"="%[1]s")`, id)
	}
	if id := values.Get("migration"); id != "" {
		q.scope += fmt.Sprintf(" AND %q", id)
	}
	return q, nil
}

type fleetLogEntry struct {
	Timestamp string         `json:"timestamp"`
	Severity  string         `json:"severity"`
	Service   string         `json:"service"`
	Instance  string         `json:"instance"`
	Gateway   string         `json:"gatewayId,omitempty"`
	User      string         `json:"user,omitempty"`
	Category  string         `json:"category,omitempty"`
	Status    string         `json:"status,omitempty"`
	Message   string         `json:"message"`
	Details   map[string]any `json:"details"`
}

func (q logsQuery) matches(e fleetLogEntry) bool {
	level := e.Severity
	if level == "DEFAULT" {
		level = "INFO"
	}
	return slices.Index(logLevels, level) >= q.level && (len(q.services) == 0 || slices.Contains(q.services, e.Service)) && (len(q.users) == 0 || slices.Contains(q.users, e.User))
}

func logObject(v any) map[string]any { m, _ := v.(map[string]any); return m }

func applicationSeverity(raw, payload map[string]any) string {
	level := payload["severity"]
	if level == nil {
		level = payload["level"]
		if n, ok := level.(float64); ok {
			level = map[float64]string{10: "DEBUG", 20: "DEBUG", 30: "INFO", 40: "WARNING", 50: "ERROR", 60: "CRITICAL"}[n]
			if level == "" {
				level = nil
			}
		}
	}
	if level == nil {
		level = raw["severity"]
	}
	return logSeverity(level)
}

func normalizeFleetLog(raw map[string]any) (fleetLogEntry, error) {
	at, err := time.Parse(time.RFC3339Nano, asString(raw["timestamp"]))
	if err != nil {
		return fleetLogEntry{}, errors.New("bad log timestamp")
	}
	envelope := logObject(raw["jsonPayload"])
	resource := logObject(raw["resource"])
	labels := logObject(resource["labels"])
	container := logObject(envelope["container"])
	metadata := logObject(container["metadata"])
	payload := envelope
	if msg := strings.TrimSpace(asString(envelope["message"])); resource["type"] == "gce_instance" && strings.HasPrefix(msg, "{") {
		var decoded map[string]any
		if json.Unmarshal([]byte(msg), &decoded) == nil && (asString(decoded["message"]) != "" || asString(decoded["msg"]) != "") {
			payload = decoded
		}
	}
	service := cmp.Or(asString(payload["service"]), asString(labels["container_name"]), asString(metadata["ai.octogee.container"]), strings.TrimPrefix(asString(container["name"]), "/"), "unknown")
	msg := cmp.Or(asString(raw["textPayload"]), asString(payload["message"]), asString(payload["msg"]), "(structured event)")
	details := map[string]any{}
	for k, v := range payload {
		switch k {
		case "timestamp", "time", "severity", "level", "message", "msg", "service", "instance", "container", "gatewayId", "builderSlug", "category", "pid", "hostname":
			continue
		case "status":
			if _, ok := v.(string); ok {
				continue
			}
		}
		details[k] = v
	}
	return fleetLogEntry{
		Timestamp: at.UTC().Format(logTimeFormat), Severity: applicationSeverity(raw, payload), Service: logService(service),
		Instance: cmp.Or(asString(labels["pod_name"]), asString(logObject(envelope["instance"])["name"]), asString(labels["instance_id"]), "unknown"),
		Gateway:  cmp.Or(asString(payload["gatewayId"]), asString(metadata["ai.octogee.gateway-id"])),
		User:     cmp.Or(asString(payload["builderSlug"]), asString(metadata["ai.octogee.builder-slug"])),
		Category: asString(payload["category"]), Status: asString(payload["status"]),
		Message: logPrefix.ReplaceAllString(logEscapes.ReplaceAllString(msg, ""), ""), Details: details,
	}, nil
}
