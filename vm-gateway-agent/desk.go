package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"
)

const (
	DesktopControlURL        = "http://127.0.0.1:7777"
	DesktopControlSecretFile = "/run/octogee-desktop-control/secret"
	desktopStyleFile         = ".config/omarchy/octogee-desktop-style"
	currentThemeFile         = ".local/state/omarchy/current/theme.name"
	octogeeThemeColors       = ".config/omarchy/themes/octogee/colors.toml"
	desktopUID               = 1000
	desktopGID               = 1000
	controlTimeout           = 150 * time.Second
)

var accentLineRe = regexp.MustCompile(`(?m)^accent = "(#[0-9a-f]{6})"$`)

type DeskFs interface {
	ReadFile(path string) (*string, error)
	WriteFile(path, content string, mode os.FileMode) error
	Mkdir(path string) error
	Chown(path string, uid, gid int) error
}

type DeskDeps struct {
	BrokerClientDeps
	Fs                DeskFs
	Log               LogFn
	ControlURL        string
	ControlSecretFile string
}

type deskFilePayload struct {
	Note        *string   `json:"note,omitempty"`
	BuilderName string    `json:"builderName"`
	AgentName   string    `json:"agentName"`
	Look        AgentLook `json:"look"`
	TimeZone    *string   `json:"timeZone"`
}

func FetchDesk(ctx context.Context, deps DeskDeps, slug string) (*FleetBrokerConfiguredUserDesk, error) {
	resp, err := BrokerPost(ctx, deps.BrokerClientDeps, "configured-builder-bootstrap", map[string]any{
		"slug":       slug,
		"revisionId": deps.GatewayID,
	})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, BrokerFailure("configured-builder-bootstrap", resp)
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	var body struct {
		Bootstrap *struct {
			Desk map[string]any `json:"desk"`
		} `json:"bootstrap"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, errors.New("configured-builder-bootstrap: payload carries no valid desk identity")
	}
	var rawDesk map[string]any
	if body.Bootstrap != nil {
		rawDesk = body.Bootstrap.Desk
	}
	desk := ParseDeskIdentity(rawDesk)
	if desk == nil {
		return nil, errors.New("configured-builder-bootstrap: payload carries no valid desk identity")
	}
	return desk, nil
}

func readDeskFile(deps DeskDeps, path string) map[string]any {
	raw, err := deps.Fs.ReadFile(path)
	if err != nil || raw == nil {
		return nil
	}
	var parsed any
	if err := json.Unmarshal([]byte(*raw), &parsed); err != nil {
		return nil
	}
	obj, ok := parsed.(map[string]any)
	if !ok {
		return nil
	}
	return obj
}

func sameLook(rawLook any, b AgentLook) bool {
	m, ok := rawLook.(map[string]any)
	if !ok || m == nil {
		return false
	}
	style, okS := m["style"].(string)
	color, okC := m["color"].(string)
	return okS && okC && style == b.Style && color == b.Color
}

func writeOwnedDeskFile(deps DeskDeps, path, content string) error {
	if err := deps.Fs.WriteFile(path, content, 0o644); err != nil {
		return err
	}
	return deps.Fs.Chown(path, desktopUID, desktopGID)
}

func deskControlRequest(ctx context.Context, deps DeskDeps, method, path string, body map[string]any) (*http.Response, error) {
	controlURL := deps.ControlURL
	if controlURL == "" {
		controlURL = DesktopControlURL
	}
	var bodyReader io.Reader
	var secret string
	if body != nil {
		secretFile := deps.ControlSecretFile
		if secretFile == "" {
			secretFile = DesktopControlSecretFile
		}
		rawSecret, err := deps.Fs.ReadFile(secretFile)
		if err != nil {
			return nil, err
		}
		if rawSecret == nil || strings.TrimSpace(*rawSecret) == "" {
			return nil, errors.New("desktop control secret is unavailable")
		}
		secret = strings.TrimSpace(*rawSecret)
		rawBody, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		bodyReader = bytes.NewReader(rawBody)
	}
	reqCtx, cancel := context.WithTimeout(ctx, controlTimeout)
	req, err := http.NewRequestWithContext(reqCtx, method, controlURL+path, bodyReader)
	if err != nil {
		cancel()
		return nil, err
	}
	if body != nil {
		req.Header.Set("content-type", "application/json")
		req.Header.Set("x-octogee-control-secret", secret)
	}
	resp, err := deps.HTTPClient.Do(req)
	if err != nil {
		cancel()
		return nil, err
	}
	resp.Body = &cancelOnCloseReadCloser{ReadCloser: resp.Body, cancel: cancel}
	return resp, nil
}

func deskControlFailure(label string, resp *http.Response) error {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	text := string(raw)
	if len(text) > 200 {
		text = text[:200]
	}
	return fmt.Errorf("%s: HTTP %d %s", label, resp.StatusCode, text)
}

func reconcileAccent(ctx context.Context, deps DeskDeps, scope HomeScope, look AgentLook, lookChanged bool) error {
	styleRaw, err := deps.Fs.ReadFile(scope.DesktopDir + "/" + desktopStyleFile)
	if err != nil {
		return err
	}
	style := "unset"
	if styleRaw != nil {
		style = strings.TrimSpace(*styleRaw)
	}
	themeRaw, err := deps.Fs.ReadFile(scope.DesktopDir + "/" + currentThemeFile)
	if err != nil {
		return err
	}
	theme := "unset"
	if themeRaw != nil {
		theme = strings.TrimSpace(*themeRaw)
	}
	if style != "familiar" || theme != "octogee" {
		if lookChanged {
			deps.Log(fmt.Sprintf("[vm-agent] desk look is now %s %s; desktop accent left alone (style %s, theme %s)", look.Style, look.Color, style, theme))
		}
		return nil
	}
	colorsRaw, err := deps.Fs.ReadFile(scope.DesktopDir + "/" + octogeeThemeColors)
	if err != nil {
		return err
	}
	if colorsRaw != nil {
		if m := accentLineRe.FindStringSubmatch(*colorsRaw); m != nil && m[1] == look.Color {
			return nil
		}
	}
	resp, err := deskControlRequest(ctx, deps, http.MethodPost, "/style", map[string]any{
		"style":  "familiar",
		"accent": look.Color,
	})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return deskControlFailure("desktop accent refresh", resp)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	deps.Log(fmt.Sprintf("[vm-agent] desktop accent refreshed to %s", look.Color))
	return nil
}

func reconcileTimeZone(ctx context.Context, deps DeskDeps, timeZone *string) error {
	if timeZone == nil || *timeZone == "" {
		return nil
	}
	currentResp, err := deskControlRequest(ctx, deps, http.MethodGet, "/timezone", nil)
	if err != nil {
		return err
	}
	defer currentResp.Body.Close()
	if currentResp.StatusCode < 200 || currentResp.StatusCode >= 300 {
		return deskControlFailure("desktop time zone read", currentResp)
	}
	raw, err := io.ReadAll(currentResp.Body)
	if err != nil {
		return err
	}
	var currentBody struct {
		TimeZone any `json:"timeZone"`
	}
	if err := json.Unmarshal(raw, &currentBody); err != nil {
		return err
	}
	if installed, ok := currentBody.TimeZone.(string); ok && installed == *timeZone {
		return nil
	}
	setResp, err := deskControlRequest(ctx, deps, http.MethodPost, "/timezone", map[string]any{
		"timeZone": *timeZone,
	})
	if err != nil {
		return err
	}
	defer setResp.Body.Close()
	if setResp.StatusCode < 200 || setResp.StatusCode >= 300 {
		return deskControlFailure("desktop time zone set", setResp)
	}
	_, _ = io.Copy(io.Discard, setResp.Body)
	deps.Log(fmt.Sprintf("[vm-agent] VM time zone set to %s (was %v)", *timeZone, currentBody.TimeZone))
	return nil
}

func sameTimeZone(existing map[string]any, target *string) bool {
	if existing == nil {
		return false
	}
	rawTZ, exists := existing["timeZone"]
	if !exists || rawTZ == nil {
		return target == nil
	}
	tz, ok := rawTZ.(string)
	if !ok || target == nil {
		return false
	}
	return tz == *target
}

func SyncDesk(ctx context.Context, deps DeskDeps, scope HomeScope, desk FleetBrokerConfiguredUserDesk) (bool, error) {
	dir := scope.DesktopDir + "/" + DeskConfigDir
	jsonPath := dir + "/desk.json"
	svgPath := dir + "/desk.svg"
	existing := readDeskFile(deps, jsonPath)

	var lookVal any
	if existing != nil {
		lookVal = existing["look"]
	}
	lookChanged := !sameLook(lookVal, desk.Look)
	existingBuilder, _ := existing["builderName"].(string)
	existingAgent, _ := existing["agentName"].(string)
	identityUnchanged := existing != nil &&
		existingBuilder == desk.BuilderName &&
		existingAgent == desk.AgentName &&
		!lookChanged &&
		sameTimeZone(existing, desk.TimeZone)

	written := false
	svgExisting, err := deps.Fs.ReadFile(svgPath)
	if err != nil {
		return false, err
	}
	if !identityUnchanged || svgExisting == nil {
		var notePtr *string
		if existing != nil {
			if n, ok := existing["note"].(string); ok {
				notePtr = &n
			}
		}
		next := deskFilePayload{
			Note:        notePtr,
			BuilderName: desk.BuilderName,
			AgentName:   desk.AgentName,
			Look:        desk.Look,
			TimeZone:    desk.TimeZone,
		}
		jsonBytes, err := marshalJSONIndentNoEscape(next)
		if err != nil {
			return false, err
		}
		svg, err := CharacterSVG(desk.Look)
		if err != nil {
			return false, err
		}
		if err := deps.Fs.Mkdir(dir); err != nil {
			return false, err
		}
		if err := deps.Fs.Chown(dir, desktopUID, desktopGID); err != nil {
			return false, err
		}
		if err := writeOwnedDeskFile(deps, jsonPath, string(jsonBytes)); err != nil {
			return false, err
		}
		if err := writeOwnedDeskFile(deps, svgPath, svg); err != nil {
			return false, err
		}
		written = true
	}
	if err := reconcileTimeZone(ctx, deps, desk.TimeZone); err != nil {
		return written, err
	}
	if err := reconcileAccent(ctx, deps, scope, desk.Look, lookChanged); err != nil {
		return written, err
	}
	return written, nil
}
