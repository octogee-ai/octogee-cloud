package githubcliauth

import (
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

type yamlLine struct {
	indent int
	text   string
}

func stripYAMLComment(s string) string {
	inSingle := false
	inDouble := false
	escaped := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inDouble {
			if escaped {
				escaped = false
				continue
			}
			if c == '\\' {
				escaped = true
				continue
			}
			if c == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if c == '\'' {
				if i+1 < len(s) && s[i+1] == '\'' {
					i++
					continue
				}
				inSingle = false
			}
			continue
		}
		if c == '\'' {
			inSingle = true
		} else if c == '"' {
			inDouble = true
		} else if c == '#' && (i == 0 || s[i-1] == ' ' || s[i-1] == '\t') {
			return strings.TrimRight(s[:i], " \t")
		}
	}
	return strings.TrimRight(s, " \t")
}

func tokenizeYAML(raw string) ([]yamlLine, error) {
	normalized := strings.ReplaceAll(raw, "\r\n", "\n")
	rawLines := strings.Split(normalized, "\n")
	out := make([]yamlLine, 0, len(rawLines))
	for _, line := range rawLines {
		indent := 0
		for indent < len(line) && line[indent] == ' ' {
			indent++
		}
		if indent < len(line) && line[indent] == '\t' {
			return nil, errors.New("tabs in indentation")
		}
		trimmed := stripYAMLComment(line[indent:])
		if trimmed == "" || trimmed == "---" || trimmed == "..." {
			continue
		}
		out = append(out, yamlLine{indent: indent, text: trimmed})
	}
	return out, nil
}

func unquoteYAMLString(s string) (string, bool, error) {
	if len(s) == 0 {
		return "", false, nil
	}
	if s[0] == '\'' {
		if len(s) < 2 || s[len(s)-1] != '\'' {
			return "", false, errors.New("unclosed single quote")
		}
		inner := s[1 : len(s)-1]
		return strings.ReplaceAll(inner, "''", "'"), true, nil
	}
	if s[0] == '"' {
		if len(s) < 2 || s[len(s)-1] != '"' {
			return "", false, errors.New("unclosed double quote")
		}
		var b strings.Builder
		for i := 1; i < len(s)-1; i++ {
			c := s[i]
			if c != '\\' {
				b.WriteByte(c)
				continue
			}
			i++
			if i >= len(s)-1 {
				return "", false, errors.New("dangling escape")
			}
			switch s[i] {
			case 'n':
				b.WriteByte('\n')
			case 'r':
				b.WriteByte('\r')
			case 't':
				b.WriteByte('\t')
			case '\\':
				b.WriteByte('\\')
			case '"':
				b.WriteByte('"')
			case '/':
				b.WriteByte('/')
			default:
				b.WriteByte(s[i])
			}
		}
		return b.String(), true, nil
	}
	return s, false, nil
}

func parseYAMLScalar(raw string) (any, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	val, quoted, err := unquoteYAMLString(raw)
	if err != nil {
		return nil, err
	}
	if quoted {
		return val, nil
	}
	if val == "null" || val == "~" {
		return nil, nil
	}
	if val == "true" {
		return true, nil
	}
	if val == "false" {
		return false, nil
	}
	if n, err := strconv.ParseInt(val, 10, 64); err == nil {
		return n, nil
	}
	if f, err := strconv.ParseFloat(val, 64); err == nil && !strings.ContainsAny(val, " \t") {
		return f, nil
	}
	return val, nil
}

func parseFlowYAML(s string) (any, error) {
	s = strings.TrimSpace(s)
	if len(s) == 0 {
		return nil, nil
	}
	if s[0] == '[' {
		if s[len(s)-1] != ']' {
			return nil, errors.New("unclosed flow sequence")
		}
		inner := strings.TrimSpace(s[1 : len(s)-1])
		if inner == "" {
			return []any{}, nil
		}
		items, err := splitFlowItems(inner)
		if err != nil {
			return nil, err
		}
		out := make([]any, 0, len(items))
		for _, item := range items {
			v, err := parseFlowYAML(item)
			if err != nil {
				return nil, err
			}
			out = append(out, v)
		}
		return out, nil
	}
	if s[0] == '{' {
		if s[len(s)-1] != '}' {
			return nil, errors.New("unclosed flow mapping")
		}
		inner := strings.TrimSpace(s[1 : len(s)-1])
		if inner == "" {
			return map[string]any{}, nil
		}
		items, err := splitFlowItems(inner)
		if err != nil {
			return nil, err
		}
		out := make(map[string]any, len(items))
		for _, item := range items {
			k, vRaw, ok := splitYAMLKeyValue(item)
			if !ok {
				return nil, errors.New("invalid flow mapping entry")
			}
			v, err := parseFlowYAML(vRaw)
			if err != nil {
				return nil, err
			}
			out[k] = v
		}
		return out, nil
	}
	if strings.ContainsAny(s[:1], "]}*") {
		return nil, errors.New("unexpected token")
	}
	return parseYAMLScalar(s)
}

func splitFlowItems(s string) ([]string, error) {
	var items []string
	depth := 0
	inSingle := false
	inDouble := false
	escaped := false
	start := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inDouble {
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if c == '\'' {
				if i+1 < len(s) && s[i+1] == '\'' {
					i++
				} else {
					inSingle = false
				}
			}
			continue
		}
		switch c {
		case '\'':
			inSingle = true
		case '"':
			inDouble = true
		case '[', '{':
			depth++
		case ']', '}':
			depth--
			if depth < 0 {
				return nil, errors.New("unbalanced brackets")
			}
		case ',':
			if depth == 0 {
				items = append(items, strings.TrimSpace(s[start:i]))
				start = i + 1
			}
		}
	}
	if depth != 0 || inSingle || inDouble {
		return nil, errors.New("unclosed flow structure")
	}
	tail := strings.TrimSpace(s[start:])
	if tail != "" {
		items = append(items, tail)
	}
	return items, nil
}

func splitYAMLKeyValue(line string) (string, string, bool) {
	inSingle := false
	inDouble := false
	escaped := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		if inDouble {
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if c == '\'' {
				if i+1 < len(line) && line[i+1] == '\'' {
					i++
				} else {
					inSingle = false
				}
			}
			continue
		}
		if c == '\'' {
			inSingle = true
			continue
		}
		if c == '"' {
			inDouble = true
			continue
		}
		if c == ':' && (i+1 == len(line) || line[i+1] == ' ' || line[i+1] == '\t') {
			rawKey := strings.TrimSpace(line[:i])
			key, _, err := unquoteYAMLString(rawKey)
			if err != nil || key == "" {
				return "", "", false
			}
			rest := ""
			if i+1 < len(line) {
				rest = strings.TrimSpace(line[i+1:])
			}
			return key, rest, true
		}
	}
	return "", "", false
}

func parseYAMLBlock(lines []yamlLine, idx int, minIndent int) (any, int, error) {
	if idx >= len(lines) {
		return nil, idx, nil
	}
	line := lines[idx]
	if line.indent < minIndent {
		return nil, idx, nil
	}
	if strings.HasPrefix(line.text, "-") && (len(line.text) == 1 || line.text[1] == ' ') {
		return parseYAMLSequence(lines, idx, line.indent)
	}
	if _, _, ok := splitYAMLKeyValue(line.text); ok {
		return parseYAMLMapping(lines, idx, line.indent)
	}
	v, err := parseFlowYAML(line.text)
	if err != nil {
		return nil, idx, err
	}
	return v, idx + 1, nil
}

func parseYAMLSequence(lines []yamlLine, idx int, seqIndent int) ([]any, int, error) {
	var out []any
	for idx < len(lines) {
		line := lines[idx]
		if line.indent < seqIndent {
			break
		}
		if line.indent > seqIndent || !(strings.HasPrefix(line.text, "-") && (len(line.text) == 1 || line.text[1] == ' ')) {
			break
		}
		rest := strings.TrimSpace(line.text[1:])
		if rest == "" {
			if idx+1 < len(lines) && lines[idx+1].indent > seqIndent {
				v, nextIdx, err := parseYAMLBlock(lines, idx+1, lines[idx+1].indent)
				if err != nil {
					return nil, idx, err
				}
				out = append(out, v)
				idx = nextIdx
			} else {
				out = append(out, nil)
				idx++
			}
			continue
		}
		if _, _, ok := splitYAMLKeyValue(rest); ok {
			subLines := append([]yamlLine{{indent: seqIndent + 2, text: rest}}, lines[idx+1:]...)
			m, nextRel, err := parseYAMLMapping(subLines, 0, seqIndent+2)
			if err != nil {
				return nil, idx, err
			}
			out = append(out, m)
			idx += nextRel
			continue
		}
		v, err := parseFlowYAML(rest)
		if err != nil {
			return nil, idx, err
		}
		out = append(out, v)
		idx++
	}
	return out, idx, nil
}

func parseYAMLMapping(lines []yamlLine, idx int, mapIndent int) (map[string]any, int, error) {
	out := make(map[string]any)
	for idx < len(lines) {
		line := lines[idx]
		if line.indent < mapIndent {
			break
		}
		if line.indent > mapIndent {
			return nil, idx, errors.New("unexpected indentation")
		}
		if strings.HasPrefix(line.text, "-") && (len(line.text) == 1 || line.text[1] == ' ') {
			break
		}
		key, rest, ok := splitYAMLKeyValue(line.text)
		if !ok {
			return nil, idx, errors.New("expected mapping entry")
		}
		if rest != "" {
			v, err := parseFlowYAML(rest)
			if err != nil {
				return nil, idx, err
			}
			out[key] = v
			idx++
			continue
		}
		if idx+1 < len(lines) {
			next := lines[idx+1]
			if next.indent > mapIndent || (next.indent == mapIndent && strings.HasPrefix(next.text, "-") && (len(next.text) == 1 || next.text[1] == ' ')) {
				v, nextIdx, err := parseYAMLBlock(lines, idx+1, next.indent)
				if err != nil {
					return nil, idx, err
				}
				out[key] = v
				idx = nextIdx
				continue
			}
		}
		out[key] = nil
		idx++
	}
	return out, idx, nil
}

func parseYAMLHosts(raw string) (map[string]any, error) {
	lines, err := tokenizeYAML(raw)
	if err != nil {
		return nil, &GithubCliAuthError{Message: "GitHub CLI hosts configuration is invalid YAML"}
	}
	if len(lines) == 0 {
		return map[string]any{}, nil
	}
	val, nextIdx, err := parseYAMLBlock(lines, 0, lines[0].indent)
	if err != nil || nextIdx != len(lines) {
		return nil, &GithubCliAuthError{Message: "GitHub CLI hosts configuration is invalid YAML"}
	}
	if val == nil {
		return map[string]any{}, nil
	}
	m, ok := val.(map[string]any)
	if !ok {
		return nil, &GithubCliAuthError{Message: "GitHub CLI hosts configuration must be a mapping"}
	}
	return m, nil
}

func needsYAMLQuotes(s string) bool {
	if s == "" || s == "null" || s == "~" || s == "true" || s == "false" {
		return true
	}
	if _, err := strconv.ParseFloat(s, 64); err == nil {
		return true
	}
	if strings.TrimSpace(s) != s {
		return true
	}
	for i, r := range s {
		if r < 0x20 || r == 0x7f || r == ':' || r == '#' || r == '"' || r == '\'' || r == '\\' ||
			r == '{' || r == '}' || r == '[' || r == ']' || r == ',' {
			return true
		}
		if i == 0 && (r == '-' || r == '?' || r == '&' || r == '*' || r == '!' || r == '|' || r == '>' || r == '%' || r == '@' || r == '`') {
			return true
		}
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func formatYAMLScalar(v any) string {
	switch val := v.(type) {
	case nil:
		return "null"
	case bool:
		if val {
			return "true"
		}
		return "false"
	case int:
		return strconv.Itoa(val)
	case int64:
		return strconv.FormatInt(val, 10)
	case float64:
		return strconv.FormatFloat(val, 'g', -1, 64)
	case string:
		if needsYAMLQuotes(val) {
			return strconv.Quote(val)
		}
		return val
	default:
		return strconv.Quote(fmt.Sprint(val))
	}
}

func writeYAMLValue(b *strings.Builder, v any, indent int) {
	prefix := strings.Repeat(" ", indent)
	switch val := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(val))
		for k := range val {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			child := val[k]
			b.WriteString(prefix)
			b.WriteString(formatYAMLScalar(k))
			b.WriteByte(':')
			switch c := child.(type) {
			case map[string]any:
				if len(c) == 0 {
					b.WriteString(" {}\n")
				} else {
					b.WriteByte('\n')
					writeYAMLValue(b, c, indent+2)
				}
			case []any:
				if len(c) == 0 {
					b.WriteString(" []\n")
				} else {
					b.WriteByte('\n')
					writeYAMLValue(b, c, indent+2)
				}
			default:
				b.WriteByte(' ')
				b.WriteString(formatYAMLScalar(c))
				b.WriteByte('\n')
			}
		}
	case []any:
		for _, item := range val {
			b.WriteString(prefix)
			b.WriteByte('-')
			switch c := item.(type) {
			case map[string]any:
				if len(c) == 0 {
					b.WriteString(" {}\n")
				} else {
					b.WriteByte('\n')
					writeYAMLValue(b, c, indent+2)
				}
			case []any:
				if len(c) == 0 {
					b.WriteString(" []\n")
				} else {
					b.WriteByte('\n')
					writeYAMLValue(b, c, indent+2)
				}
			default:
				b.WriteByte(' ')
				b.WriteString(formatYAMLScalar(c))
				b.WriteByte('\n')
			}
		}
	default:
		b.WriteString(prefix)
		b.WriteString(formatYAMLScalar(val))
		b.WriteByte('\n')
	}
}

func stringifyYAMLHosts(hosts map[string]any) string {
	if len(hosts) == 0 {
		return "{}\n"
	}
	var b strings.Builder
	writeYAMLValue(&b, hosts, 0)
	return b.String()
}
