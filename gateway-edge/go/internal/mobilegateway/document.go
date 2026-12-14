package mobilegateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/url"
	"regexp"
	"strings"
)

var (
	attributeRe       = regexp.MustCompile(`\b(src|href)="([^"]*)"`)
	controlBasePathRe = regexp.MustCompile(`\sdata-openclaw-control-ui-base-path="[^"]*"`)
	bootstrapConfigRe = regexp.MustCompile(`data-openclaw-bootstrap-config="([^"]*)"`)
	baseElementRe     = regexp.MustCompile(`(?i)<base\s[^>]*>`)
	headElementRe     = regexp.MustCompile(`(?i)<head([^>]*)>`)
	rootResourceRe    = regexp.MustCompile(`\b(src|href)="/(assets|fonts|themes|provider-icons|favicon)([^"]*)"`)
	entityDecoder     = strings.NewReplacer("&quot;", `"`, "&#39;", "'", "&lt;", "<", "&gt;", ">", "&amp;", "&")
	attributeEscaper  = strings.NewReplacer("&", "&amp;", `"`, "&quot;", "<", "&lt;", ">", "&gt;")
	mediaQueryKeys    = map[string]bool{"source": true, "meta": true, "allow": true, "sessionKey": true, "messageId": true, "agentId": true, "mediaTicket": true, "filename": true, "variant": true, "width": true, "playback": true}
)

func isMediaResource(u *url.URL) bool {
	q := u.Query()
	if u.Path != "/__openclaw__/assistant-media" || q.Get("source") == "" || len(q.Get("source")) > 8192 {
		return false
	}
	for k, v := range q {
		if !mediaQueryKeys[k] || len(v) != 1 {
			return false
		}
	}
	return true
}

func projectDocument(html, basePath, upstreamBasePath string) (string, error) {
	html = attributeRe.ReplaceAllStringFunc(html, func(attr string) string {
		m := attributeRe.FindStringSubmatch(attr)
		if m[2] == upstreamBasePath || strings.HasPrefix(m[2], upstreamBasePath+"/") {
			return m[1] + `="` + basePath + m[2][len(upstreamBasePath):] + `"`
		}
		return attr
	})
	html = controlBasePathRe.ReplaceAllLiteralString(html, ` data-openclaw-control-ui-base-path="`+basePath+`"`)
	var configErr error
	html = bootstrapConfigRe.ReplaceAllStringFunc(html, func(attr string) string {
		var config map[string]any
		if err := json.Unmarshal([]byte(entityDecoder.Replace(bootstrapConfigRe.FindStringSubmatch(attr)[1])), &config); err != nil || config == nil {
			configErr = errors.New("Invalid native document bootstrap")
			return attr
		}
		config["basePath"] = basePath
		var out bytes.Buffer
		enc := json.NewEncoder(&out)
		enc.SetEscapeHTML(false)
		_ = enc.Encode(config)
		return `data-openclaw-bootstrap-config="` + attributeEscaper.Replace(strings.TrimSpace(out.String())) + `"`
	})
	if configErr != nil {
		return "", configErr
	}
	html = baseElementRe.ReplaceAllLiteralString(html, "")
	if loc := headElementRe.FindStringSubmatchIndex(html); loc != nil {
		html = html[:loc[1]] + `<base href="` + basePath + `/">` + html[loc[1]:]
	}
	return rootResourceRe.ReplaceAllString(html, `${1}="`+strings.ReplaceAll(basePath, "$", "$$")+`/${2}${3}"`), nil
}
