package configureduserbootstrap

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
)

const (
	DeskConfigDir    = ".config/octogee"
	HobbyDesktopHome = "/home/octo"
	octoBodyPath     = "M150.25 19.97c-114.48-.574-139.972 184.95 20.563 212.124c-29.5.534-55.382 8.11-91.75 25.97C-19.2 306.313.665 462.966 100.874 446c34.48-5.838 51.21-50.325.875-65.375c16.515 29.61-27.968 47.1-41.906 1.938c-11.262-36.49 21.145-74.914 52.468-85c30.5-9.82 55.244-10.86 82.47-5.844c-36.585 34.247-56.547 80.465-42.376 123.624c44.522 135.595 192.146 82.52 162.844-6.72c-10.346-31.506-41.408-46.505-68-10.155c35.164-8.854 50.45 38.75 18.188 49.342c-26.355 8.655-60.212-13.527-66.032-41.343c-7.82-37.39 19.77-77.195 54.78-95.25c22.176 35.37 38.812 48.68 83.22 72.186c85.843 45.436 212.957-36.54 143.906-110.53c-22.626-24.244-54.574-30.02-67.5 13.124c30.188-20.09 60.748 26.8 33.875 47.563c-21.95 16.96-61.503 19.135-86.437 5.5c-30.797-16.842-53.79-37.798-70.188-66.532c57.07 13.69 119.584-1.065 143-45.342c45.72-86.45-7.046-152.467-59.125-153.375c-20.378-.356-40.654 9.237-54.875 31.5c-17.85 27.946-9.815 61.533 35.157 59.124c-29.11-21.628-1.9-63.623 26.717-45.343c23.378 14.932 22.494 51.88 9.75 77.28c-15.165 30.23-60.573 50.738-95.062 24.657c-3.008-5.71-5.563-11.683-7.78-17.843c8.99-6.49 14.874-17.028 14.874-28.875c0-17.772-13.252-32.64-30.345-35.218c-9.763-47.134-23.34-92.648-84.844-112.594c-13.64-4.424-26.437-6.472-38.28-6.53z"
	svgInk           = "#333"
	svgBox           = "0 0 100 100"
	starPoints       = "50,10 61.8,35.8 90,38.6 69,58.2 75.4,86.6 50,72 24.6,86.6 31,58.2 10,38.6 38.2,35.8"
)

var (
	lookColorRe     = regexp.MustCompile(`^#[0-9a-f]{6}$`)
	ianaTimeZoneRe  = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_+-]*(/[A-Za-z0-9_+-]+)*$`)
	validLookStyles = map[string]bool{"octo": true, "blob": true, "droplet": true, "ghost": true, "star": true, "kit": true}
	octoEyeCircles  = []string{
		`<circle cx="268" cy="157" r="22" fill="white" stroke="#333" stroke-width="2.5"></circle>`,
		`<circle cx="274" cy="152" r="11" fill="#111"></circle>`,
		`<circle cx="277" cy="149" r="4" fill="white"></circle>`,
		`<circle cx="203" cy="168" r="22" fill="white" stroke="#333" stroke-width="2.5"></circle>`,
		`<circle cx="209" cy="163" r="11" fill="#111"></circle>`,
		`<circle cx="212" cy="160" r="4" fill="white"></circle>`,
	}
)

type MalformedDeskFileError struct {
	File        string
	Quarantined string
}

func (e *MalformedDeskFileError) Error() string {
	return fmt.Sprintf("%s is not a JSON object; moved aside to %s", e.File, e.Quarantined)
}

func parseAgentLook(val any) (fleetbroker.AgentLook, bool) {
	m, ok := val.(map[string]any)
	if !ok || m == nil {
		return fleetbroker.AgentLook{}, false
	}
	style, okS := m["style"].(string)
	color, okC := m["color"].(string)
	if !okS || !okC || !validLookStyles[style] || !lookColorRe.MatchString(color) {
		return fleetbroker.AgentLook{}, false
	}
	return fleetbroker.AgentLook{Style: style, Color: color}, true
}

func ParseTimeZone(val any) (string, bool) {
	s, ok := val.(string)
	if !ok || len(s) == 0 || len(s) > 64 || !ianaTimeZoneRe.MatchString(s) {
		return "", false
	}
	if _, err := time.LoadLocation(s); err != nil {
		return "", false
	}
	return s, true
}

func ParseDeskIdentity(val any) (fleetbroker.ConfiguredUserDesk, bool) {
	m, ok := val.(map[string]any)
	if !ok || m == nil {
		return fleetbroker.ConfiguredUserDesk{}, false
	}
	builderName, okB := m["builderName"].(string)
	agentName, okA := m["agentName"].(string)
	look, okL := parseAgentLook(m["look"])
	if !okB || !okA || !okL {
		return fleetbroker.ConfiguredUserDesk{}, false
	}
	var tzPtr *string
	if rawTZ, exists := m["timeZone"]; exists && rawTZ != nil {
		tz, okTZ := ParseTimeZone(rawTZ)
		if !okTZ {
			return fleetbroker.ConfiguredUserDesk{}, false
		}
		tzPtr = &tz
	}
	return fleetbroker.ConfiguredUserDesk{
		BuilderName: builderName,
		AgentName:   agentName,
		Look:        look,
		TimeZone:    tzPtr,
	}, true
}

func jsNum(v float64) string {
	rounded := math.Round(v*100) / 100
	return strconv.FormatFloat(rounded, 'f', -1, 64)
}

func svgEye(cx, cy, r float64) string {
	return `<g data-part="eye">` +
		fmt.Sprintf(`<circle cx="%s" cy="%s" r="%s" fill="#fff" stroke="%s" stroke-width="%s"/>`, jsNum(cx), jsNum(cy), jsNum(r), svgInk, jsNum(r*0.11)) +
		fmt.Sprintf(`<g data-part="pupil"><circle cx="%s" cy="%s" r="%s" fill="#111"/>`, jsNum(cx+r*0.27), jsNum(cy-r*0.23), jsNum(r*0.5)) +
		fmt.Sprintf(`<circle cx="%s" cy="%s" r="%s" fill="#fff"/></g>`, jsNum(cx+r*0.41), jsNum(cy-r*0.36), jsNum(r*0.18)) +
		`</g>`
}

func svgMouthShape(kind string, x, y, w, stroke float64, catSmile bool) string {
	line := func(d string) string {
		return fmt.Sprintf(`<path d="%s" fill="none" stroke="%s" stroke-width="%s" stroke-linecap="round"/>`, d, svgInk, jsNum(stroke))
	}
	switch kind {
	case "smile":
		if catSmile {
			return line(fmt.Sprintf("M%s %sQ%s %s %s %sM%s %sQ%s %s %s %s",
				jsNum(x), jsNum(y),
				jsNum(x-w*0.9), jsNum(y+w*1.1),
				jsNum(x-w*1.7), jsNum(y+w*0.4),
				jsNum(x), jsNum(y),
				jsNum(x+w*0.9), jsNum(y+w*1.1),
				jsNum(x+w*1.7), jsNum(y+w*0.4),
			))
		}
		return line(fmt.Sprintf("M%s %sQ%s %s %s %s", jsNum(x-w), jsNum(y), jsNum(x), jsNum(y+w*0.9), jsNum(x+w), jsNum(y)))
	case "oh":
		return fmt.Sprintf(`<ellipse cx="%s" cy="%s" rx="%s" ry="%s" fill="%s"/>`, jsNum(x), jsNum(y+w*0.5), jsNum(w*0.6), jsNum(w*0.78), svgInk)
	case "hmm":
		return line(fmt.Sprintf("M%s %sL%s %s", jsNum(x-w*0.7), jsNum(y+w*0.35), jsNum(x+w*0.7), jsNum(y-w*0.15)))
	case "line":
		return line(fmt.Sprintf("M%s %sL%s %s", jsNum(x-w*0.6), jsNum(y+w*0.1), jsNum(x+w*0.6), jsNum(y+w*0.1)))
	case "grin":
		return fmt.Sprintf(`<path d="M%s %sQ%s %s %s %sZ" fill="%s"/>`, jsNum(x-w), jsNum(y), jsNum(x), jsNum(y+w*1.5), jsNum(x+w), jsNum(y), svgInk)
	default:
		return ""
	}
}

func svgMouth(x, y, w float64, rest string, catSmile bool) string {
	stroke := math.Round((2.2*w/6)*100) / 100
	kinds := []string{"smile", "oh", "hmm", "line", "grin"}
	var b strings.Builder
	fmt.Fprintf(&b, `<g data-part="mouth" data-rest="%s">`, rest)
	for _, kind := range kinds {
		disp := ""
		if kind != rest {
			disp = ` display="none"`
		}
		fmt.Fprintf(&b, `<g data-mouth="%s"%s>%s</g>`, kind, disp, svgMouthShape(kind, x, y, w, stroke, catSmile))
	}
	b.WriteString(`</g>`)
	return b.String()
}

func svgArms(color string, cy, inset float64) string {
	arm := func(side string, cx, tilt float64) string {
		return fmt.Sprintf(`<g data-part="arm-%s"><ellipse cx="%s" cy="%s" rx="9" ry="5" transform="rotate(%s %s %s)" fill="%s"/></g>`,
			side, jsNum(cx), jsNum(cy), jsNum(tilt), jsNum(cx), jsNum(cy), color)
	}
	return arm("l", inset, -28) + arm("r", 100-inset, 28)
}

func svgFigure(viewBox, armsStr, bodyStr, faceStr string) string {
	return fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="%s"><g data-part="body">%s</g>%s<g data-part="face">%s</g></svg>`,
		viewBox, bodyStr, armsStr, faceStr)
}

func CharacterSVG(look fleetbroker.AgentLook) (string, error) {
	if !validLookStyles[look.Style] || !lookColorRe.MatchString(look.Color) {
		return "", fmt.Errorf("Not a drawable agent look: %+v", look)
	}
	c := look.Color
	switch look.Style {
	case "octo":
		mascotEye := func(parts []string) string {
			return `<g data-part="eye">` + parts[0] + `<g data-part="pupil">` + parts[1] + parts[2] + `</g></g>`
		}
		return svgFigure("0 0 512 512", "",
			fmt.Sprintf(`<path fill="%s" d="%s"/>`, c, octoBodyPath),
			mascotEye(octoEyeCircles[0:3])+mascotEye(octoEyeCircles[3:6])+`<g transform="rotate(-10 236 203)">`+svgMouth(236, 203, 13, "smile", false)+`</g>`,
		), nil
	case "blob":
		return svgFigure(svgBox, svgArms(c, 60, 13),
			fmt.Sprintf(`<path fill="%s" d="M50 14C74 14 88 32 86 56C84 78 70 90 50 90C30 90 16 78 14 56C12 32 26 14 50 14Z"/><ellipse cx="38" cy="90" rx="9" ry="4.5" fill="%s"/><ellipse cx="62" cy="90" rx="9" ry="4.5" fill="%s"/>`, c, c, c),
			svgEye(39, 47, 9.5)+svgEye(61, 47, 9.5)+svgMouth(50, 63, 6, "smile", false),
		), nil
	case "droplet":
		return svgFigure(svgBox, svgArms(c, 68, 15),
			fmt.Sprintf(`<path fill="%s" d="M50 7C58 24 84 44 84 62C84 80 69 93 50 93C31 93 16 80 16 62C16 44 42 24 50 7Z"/>`, c),
			svgEye(40, 60, 9)+svgEye(60, 60, 9)+svgMouth(50, 75, 5, "smile", false),
		), nil
	case "ghost":
		return svgFigure(svgBox, svgArms(c, 56, 13),
			fmt.Sprintf(`<path fill="%s" d="M50 10C72 10 84 26 84 48L84 86Q77 93 70 86Q63 79 56.5 86Q50 93 43.5 86Q37 79 30 86Q23 93 16 86L16 48C16 26 28 10 50 10Z"/>`, c),
			svgEye(39, 44, 9.5)+svgEye(61, 44, 9.5)+svgMouth(50, 60, 6, "oh", false),
		), nil
	case "star":
		return svgFigure(svgBox, "",
			fmt.Sprintf(`<polygon points="%s" fill="%s" stroke="%s" stroke-width="9" stroke-linejoin="round"/>`, starPoints, c, c),
			svgEye(41, 49, 7.5)+svgEye(59, 49, 7.5)+svgMouth(50, 61, 4.5, "smile", false),
		), nil
	case "kit":
		return svgFigure(svgBox,
			fmt.Sprintf(`<g data-part="arm-l"><ellipse cx="33" cy="88" rx="9" ry="5.5" fill="%s"/></g><g data-part="arm-r"><ellipse cx="67" cy="88" rx="9" ry="5.5" fill="%s"/></g>`, c, c),
			fmt.Sprintf(`<path fill="%s" stroke="%s" stroke-width="5" stroke-linejoin="round" d="M22 36L25 12L44 26Z"/><path fill="%s" stroke="%s" stroke-width="5" stroke-linejoin="round" d="M78 36L75 12L56 26Z"/><ellipse cx="50" cy="56" rx="36" ry="31" fill="%s"/>`, c, c, c, c, c),
			svgEye(37, 53, 9)+svgEye(63, 53, 9)+fmt.Sprintf(`<path d="M47 64L53 64L50 67.5Z" fill="%s"/>`, svgInk)+svgMouth(50, 67.5, 4, "smile", true),
		), nil
	}
	return "", fmt.Errorf("Not a drawable agent look: %+v", look)
}

func readStoredDesk(filePath string, now func() int64) (map[string]any, error) {
	raw, err := os.ReadFile(filePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var parsed any
	if err := json.Unmarshal(raw, &parsed); err == nil {
		if m, ok := parsed.(map[string]any); ok && m != nil {
			return m, nil
		}
	}
	quarantined := fmt.Sprintf("%s.malformed-%d", filePath, now())
	if err := os.Rename(filePath, quarantined); err != nil {
		return nil, err
	}
	return nil, &MalformedDeskFileError{File: filePath, Quarantined: quarantined}
}

func deskIdentityUnchanged(stored map[string]any, desk fleetbroker.ConfiguredUserDesk) bool {
	if stored == nil {
		return false
	}
	look, okLook := parseAgentLook(stored["look"])
	if !okLook {
		return false
	}
	if stored["builderName"] != desk.BuilderName || stored["agentName"] != desk.AgentName {
		return false
	}
	if look.Style != desk.Look.Style || look.Color != desk.Look.Color {
		return false
	}
	rawTZ, hasTZ := stored["timeZone"]
	if !hasTZ || rawTZ == nil {
		return desk.TimeZone == nil
	}
	sTZ, ok := rawTZ.(string)
	if !ok || desk.TimeZone == nil {
		return false
	}
	return sTZ == *desk.TimeZone
}

type orderedDeskDoc struct {
	Note        string                `json:"note,omitempty"`
	BuilderName string                `json:"builderName"`
	AgentName   string                `json:"agentName"`
	Look        fleetbroker.AgentLook `json:"look"`
	TimeZone    *string               `json:"timeZone"`
}

func WriteDeskIdentity(desktopHome string, desk fleetbroker.ConfiguredUserDesk, now func() int64) (bool, error) {
	if now == nil {
		now = func() int64 { return time.Now().UnixMilli() }
	}
	dir := filepath.Join(desktopHome, DeskConfigDir)
	jsonPath := filepath.Join(dir, "desk.json")
	svgPath := filepath.Join(dir, "desk.svg")
	stored, err := readStoredDesk(jsonPath, now)
	if err != nil {
		return false, err
	}
	svg, err := CharacterSVG(desk.Look)
	if err != nil {
		return false, err
	}
	if deskIdentityUnchanged(stored, desk) {
		existingSVG, err := os.ReadFile(svgPath)
		if err == nil && string(existingSVG) == svg {
			return false, nil
		}
	}
	doc := orderedDeskDoc{
		BuilderName: desk.BuilderName,
		AgentName:   desk.AgentName,
		Look:        desk.Look,
		TimeZone:    desk.TimeZone,
	}
	if stored != nil {
		if note, ok := stored["note"].(string); ok {
			doc.Note = note
		}
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(doc); err != nil {
		return false, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return false, err
	}
	if err := replaceDeskFile(jsonPath, buf.String(), now); err != nil {
		return false, err
	}
	if err := replaceDeskFile(svgPath, svg, now); err != nil {
		return false, err
	}
	return true, nil
}

func replaceDeskFile(filePath, content string, now func() int64) error {
	pending := fmt.Sprintf("%s.%d.pending", filePath, now())
	if err := os.WriteFile(pending, []byte(content), 0o644); err != nil {
		return err
	}
	return os.Rename(pending, filePath)
}
