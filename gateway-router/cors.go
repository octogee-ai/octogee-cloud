package main

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

const (
	corsAllowedMethods   = "GET,POST,PUT,PATCH,DELETE,OPTIONS"
	corsAllowedHeaders   = "Content-Type, Authorization, X-Requested-With"
	maxRequestedHeaders  = 32
	maxHeaderTokenLength = 128
)

var (
	corsBaseHeaders   = []string{"Content-Type", "Authorization", "X-Requested-With"}
	localhostOriginRe = regexp.MustCompile(`^http://localhost:\d+$`)
)

func parseSinglePublicAppOrigin(entry string) (string, error) {
	u, err := url.Parse(entry)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("PUBLIC_APP_ORIGINS entry is not a URL: %q", entry)
	}
	origin := u.Scheme + "://" + u.Host
	allowedProto := u.Scheme == "https" || (u.Scheme == "http" && u.Hostname() == "localhost")
	if !allowedProto || origin != entry {
		return "", fmt.Errorf("PUBLIC_APP_ORIGINS entry must be a bare https or http://localhost origin: %q", entry)
	}
	return origin, nil
}

func ParsePublicAppOriginsLenient(raw string) (valid []string, invalid []string) {
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t' || r == '\n' || r == '\r'
	})
	seen := make(map[string]struct{}, len(fields))
	valid = make([]string, 0, len(fields))
	for _, entry := range fields {
		origin, err := parseSinglePublicAppOrigin(entry)
		if err != nil {
			invalid = append(invalid, entry)
			continue
		}
		if _, dup := seen[origin]; !dup {
			seen[origin] = struct{}{}
			valid = append(valid, origin)
		}
	}
	return valid, invalid
}

func ParsePublicAppOrigins(raw string) ([]string, error) {
	valid, invalid := ParsePublicAppOriginsLenient(raw)
	if len(invalid) > 0 {
		_, err := parseSinglePublicAppOrigin(invalid[0])
		return nil, err
	}
	if len(valid) == 0 {
		return nil, errors.New("PUBLIC_APP_ORIGINS must list at least one origin")
	}
	return valid, nil
}

func isHeaderTokenChar(b byte) bool {
	if (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') {
		return true
	}
	switch b {
	case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
		return true
	}
	return false
}

func isValidHeaderToken(s string) bool {
	if len(s) == 0 || len(s) > maxHeaderTokenLength {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !isHeaderTokenChar(s[i]) {
			return false
		}
	}
	return true
}

func corsAllowHeadersForRequest(r *http.Request) string {
	if r.Method != http.MethodOptions {
		return corsAllowedHeaders
	}
	reqValues := r.Header.Values("Access-Control-Request-Headers")
	if len(reqValues) == 0 {
		return corsAllowedHeaders
	}
	seen := make(map[string]struct{}, len(corsBaseHeaders)+8)
	out := make([]string, 0, len(corsBaseHeaders)+8)
	for _, base := range corsBaseHeaders {
		seen[strings.ToLower(base)] = struct{}{}
		out = append(out, base)
	}
	added := 0
	for _, v := range reqValues {
		for part := range strings.SplitSeq(v, ",") {
			token := strings.TrimSpace(part)
			if !isValidHeaderToken(token) {
				continue
			}
			lower := strings.ToLower(token)
			if isStrippedInternalHeader(lower) {
				continue
			}
			if _, ok := seen[lower]; ok {
				continue
			}
			seen[lower] = struct{}{}
			out = append(out, token)
			added++
			if added >= maxRequestedHeaders {
				return strings.Join(out, ", ")
			}
		}
	}
	return strings.Join(out, ", ")
}

func isCORSPreflight(r *http.Request) bool {
	return r.Method == http.MethodOptions &&
		strings.TrimSpace(r.Header.Get("Origin")) != "" &&
		strings.TrimSpace(r.Header.Get("Access-Control-Request-Method")) != ""
}

func (rt *Router) hasCORS() bool {
	return len(rt.allowedOrigins) > 0 || rt.allowLocalOrigins
}

func (rt *Router) isAllowedOrigin(origin string) bool {
	origin = strings.TrimSpace(origin)
	if origin == "" {
		return false
	}
	if _, ok := rt.allowedOrigins[origin]; ok {
		return true
	}
	return rt.allowLocalOrigins && localhostOriginRe.MatchString(origin)
}

func ensureVaryToken(w http.ResponseWriter, token string) {
	if !headerContainsToken(w.Header(), "Vary", token) {
		w.Header().Add("Vary", token)
	}
}

func ensureVaryOrigin(w http.ResponseWriter) {
	ensureVaryToken(w, "Origin")
}

func (rt *Router) writeCORSHeaders(w http.ResponseWriter, r *http.Request) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if !rt.isAllowedOrigin(origin) {
		return false
	}
	h := w.Header()
	h.Set("Access-Control-Allow-Origin", origin)
	ensureVaryOrigin(w)
	if r.Method == http.MethodOptions && len(r.Header.Values("Access-Control-Request-Headers")) > 0 {
		ensureVaryToken(w, "Access-Control-Request-Headers")
	}
	h.Set("Access-Control-Allow-Credentials", "true")
	h.Set("Access-Control-Allow-Methods", corsAllowedMethods)
	h.Set("Access-Control-Allow-Headers", corsAllowHeadersForRequest(r))
	return true
}
