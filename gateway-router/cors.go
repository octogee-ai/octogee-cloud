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
	corsAllowedMethods = "GET,POST,PUT,PATCH,DELETE,OPTIONS"
	corsAllowedHeaders = "Content-Type, Authorization, X-Internal-Service-Key, X-Requested-With"
)

var localhostOriginRe = regexp.MustCompile(`^http://localhost:\d+$`)

func ParsePublicAppOrigins(raw string) ([]string, error) {
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t' || r == '\n' || r == '\r'
	})
	if len(fields) == 0 {
		return nil, errors.New("PUBLIC_APP_ORIGINS must list at least one origin")
	}
	seen := make(map[string]struct{}, len(fields))
	out := make([]string, 0, len(fields))
	for _, entry := range fields {
		u, err := url.Parse(entry)
		if err != nil || u.Host == "" {
			return nil, fmt.Errorf("PUBLIC_APP_ORIGINS entry is not a URL: %q", entry)
		}
		origin := u.Scheme + "://" + u.Host
		allowedProto := u.Scheme == "https" || (u.Scheme == "http" && u.Hostname() == "localhost")
		if !allowedProto || origin != entry {
			return nil, fmt.Errorf("PUBLIC_APP_ORIGINS entry must be a bare https or http://localhost origin: %q", entry)
		}
		if _, dup := seen[origin]; !dup {
			seen[origin] = struct{}{}
			out = append(out, origin)
		}
	}
	return out, nil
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

func ensureVaryOrigin(w http.ResponseWriter) {
	if !headerContainsToken(w.Header(), "Vary", "Origin") {
		w.Header().Add("Vary", "Origin")
	}
}

func (rt *Router) writeCORSHeaders(w http.ResponseWriter, r *http.Request) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if !rt.isAllowedOrigin(origin) {
		return false
	}
	h := w.Header()
	h.Set("Access-Control-Allow-Origin", origin)
	ensureVaryOrigin(w)
	h.Set("Access-Control-Allow-Credentials", "true")
	h.Set("Access-Control-Allow-Methods", corsAllowedMethods)
	h.Set("Access-Control-Allow-Headers", corsAllowedHeaders)
	return true
}
