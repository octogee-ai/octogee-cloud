package kube

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
)

var (
	blockScalarHeaderRe = regexp.MustCompile(`^([|>])(?:([+-])(\d+)?|(\d+)([+-])?)?$`)
	yamlNumberRe        = regexp.MustCompile(`^-?(?:0|[1-9]\d*)(?:\.\d+)?$`)
	docSeparatorRe      = regexp.MustCompile(`(?m)^---\s*$`)
)

type yamlLine struct {
	indent  int
	text    string
	raw     string
	isBlank bool
}

func stripYAMLComment(line string) string {
	inSingle := false
	inDouble := false
	escaped := false
	for i := 0; i < len(line); i++ {
		ch := line[i]
		if escaped {
			escaped = false
			continue
		}
		if inDouble && ch == '\\' {
			escaped = true
			continue
		}
		if !inDouble && ch == '\'' {
			inSingle = !inSingle
			continue
		}
		if !inSingle && ch == '"' {
			inDouble = !inDouble
			continue
		}
		if !inSingle && !inDouble && ch == '#' && (i == 0 || isWhitespace(line[i-1])) {
			return strings.TrimRight(line[:i], " \t")
		}
	}
	return strings.TrimRight(line, " \t")
}

func isWhitespace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}

func isSequenceLine(text string) bool {
	return text == "-" || strings.HasPrefix(text, "- ")
}

func unquoteYAMLKey(key string) string {
	if len(key) >= 2 && key[0] == '"' && key[len(key)-1] == '"' {
		var out string
		if err := json.Unmarshal([]byte(key), &out); err == nil {
			return out
		}
	}
	if len(key) >= 2 && key[0] == '\'' && key[len(key)-1] == '\'' {
		return strings.ReplaceAll(key[1:len(key)-1], "''", "'")
	}
	return key
}

func splitYAMLKeyValue(content string) (string, string, bool) {
	inSingle := false
	inDouble := false
	for i := 0; i < len(content); i++ {
		ch := content[i]
		if ch == '\'' && !inDouble {
			inSingle = !inSingle
		} else if ch == '"' && !inSingle {
			inDouble = !inDouble
		} else if !inSingle && !inDouble && ch == ':' && (i+1 == len(content) || content[i+1] == ' ') {
			key := strings.TrimSpace(content[:i])
			val := strings.TrimSpace(content[i+1:])
			return unquoteYAMLKey(key), val, true
		}
	}
	return "", "", false
}

func parseYAMLScalarPrimitive(trimmed string) any {
	if trimmed == "" || trimmed == "null" || trimmed == "~" {
		return nil
	}
	if trimmed == "true" {
		return true
	}
	if trimmed == "false" {
		return false
	}
	if len(trimmed) >= 2 && trimmed[0] == '"' && trimmed[len(trimmed)-1] == '"' {
		var s string
		if err := json.Unmarshal([]byte(trimmed), &s); err == nil {
			return s
		}
	}
	if len(trimmed) >= 2 && trimmed[0] == '\'' && trimmed[len(trimmed)-1] == '\'' {
		return strings.ReplaceAll(trimmed[1:len(trimmed)-1], "''", "'")
	}
	if yamlNumberRe.MatchString(trimmed) {
		if !strings.Contains(trimmed, ".") {
			if iv, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
				return float64(iv)
			}
		}
		if fv, err := strconv.ParseFloat(trimmed, 64); err == nil {
			return fv
		}
	}
	return trimmed
}

func parseYAMLFlow(text string) any {
	pos := 0
	skipWs := func() {
		for pos < len(text) && isWhitespace(text[pos]) {
			pos++
		}
	}
	parseString := func(quote byte) string {
		start := pos
		pos++
		escaped := false
		for pos < len(text) {
			ch := text[pos]
			if quote == '"' {
				if escaped {
					escaped = false
					pos++
					continue
				}
				if ch == '\\' {
					escaped = true
					pos++
					continue
				}
				if ch == '"' {
					pos++
					var s string
					if err := json.Unmarshal([]byte(text[start:pos]), &s); err == nil {
						return s
					}
					return text[start+1 : pos-1]
				}
			} else if ch == '\'' {
				if pos+1 < len(text) && text[pos+1] == '\'' {
					pos += 2
					continue
				}
				pos++
				return strings.ReplaceAll(text[start+1:pos-1], "''", "'")
			}
			pos++
		}
		return text[start:]
	}
	parsePlain := func(stopChars string) any {
		start := pos
		for pos < len(text) && !strings.ContainsRune(stopChars, rune(text[pos])) {
			if text[pos] == ':' && strings.ContainsRune(stopChars, ':') && (pos+1 == len(text) || isWhitespace(text[pos+1]) || text[pos+1] == ',' || text[pos+1] == '}' || text[pos+1] == ']') {
				break
			}
			pos++
		}
		return parseYAMLScalarPrimitive(strings.TrimSpace(text[start:pos]))
	}
	var parseValue func(stopChars string) any
	parseSeq := func() []any {
		pos++
		result := []any{}
		for {
			skipWs()
			if pos >= len(text) {
				break
			}
			if text[pos] == ']' {
				pos++
				break
			}
			result = append(result, parseValue(",]"))
			skipWs()
			if pos < len(text) && text[pos] == ',' {
				pos++
			} else if pos < len(text) && text[pos] == ']' {
				pos++
				break
			} else {
				break
			}
		}
		return result
	}
	parseMap := func() map[string]any {
		pos++
		result := map[string]any{}
		for {
			skipWs()
			if pos >= len(text) {
				break
			}
			if text[pos] == '}' {
				pos++
				break
			}
			var rawKey string
			if text[pos] == '"' || text[pos] == '\'' {
				rawKey = parseString(text[pos])
			} else {
				v := parsePlain(":,}")
				if v == nil {
					rawKey = ""
				} else if s, ok := v.(string); ok {
					rawKey = s
				} else {
					b, _ := json.Marshal(v)
					rawKey = string(b)
				}
			}
			skipWs()
			if pos < len(text) && text[pos] == ':' {
				pos++
				result[rawKey] = parseValue(",}")
			} else {
				result[rawKey] = nil
			}
			skipWs()
			if pos < len(text) && text[pos] == ',' {
				pos++
			} else if pos < len(text) && text[pos] == '}' {
				pos++
				break
			} else {
				break
			}
		}
		return result
	}
	parseValue = func(stopChars string) any {
		skipWs()
		if pos >= len(text) {
			return nil
		}
		ch := text[pos]
		if ch == '[' {
			return parseSeq()
		}
		if ch == '{' {
			return parseMap()
		}
		if ch == '"' || ch == '\'' {
			return parseString(ch)
		}
		return parsePlain(stopChars)
	}
	return parseValue("")
}

func parseYAMLScalar(raw string) any {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "{}" {
		return map[string]any{}
	}
	if trimmed == "[]" {
		return []any{}
	}
	if (strings.HasPrefix(trimmed, "{") && strings.HasSuffix(trimmed, "}")) ||
		(strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]")) {
		var out any
		if err := json.Unmarshal([]byte(trimmed), &out); err == nil {
			return out
		}
		return parseYAMLFlow(trimmed)
	}
	return parseYAMLScalarPrimitive(trimmed)
}

func nextYAMLContentIndex(lines []yamlLine, start int) int {
	i := start
	for i < len(lines) && lines[i].isBlank {
		i++
	}
	return i
}

func readYAMLBlockScalar(lines []yamlLine, start, parentIndent int, indicator string) (string, int) {
	m := blockScalarHeaderRe.FindStringSubmatch(indicator)
	folded := len(m) > 1 && m[1] == ">"
	chomp := ""
	explicitIndent := ""
	if len(m) >= 6 {
		if m[2] != "" {
			chomp = m[2]
		} else if m[5] != "" {
			chomp = m[5]
		}
		if m[3] != "" {
			explicitIndent = m[3]
		} else if m[4] != "" {
			explicitIndent = m[4]
		}
	}
	type blockEntry struct {
		isNull bool
		text   string
	}
	var collected []blockEntry
	idx := start
	blockIndent := -1
	if explicitIndent != "" {
		if v, err := strconv.Atoi(explicitIndent); err == nil {
			blockIndent = parentIndent + v
		}
	}
	for idx < len(lines) {
		line := lines[idx]
		if strings.TrimSpace(line.raw) == "" {
			collected = append(collected, blockEntry{isNull: true})
			idx++
			continue
		}
		trimmedStart := strings.TrimLeft(line.raw, " ")
		rawIndent := len(line.raw) - len(trimmedStart)
		if rawIndent <= parentIndent {
			break
		}
		if blockIndent < 0 {
			blockIndent = rawIndent
		}
		cut := blockIndent
		if cut > len(line.raw) {
			cut = len(line.raw)
		}
		collected = append(collected, blockEntry{text: line.raw[cut:]})
		idx++
	}
	trailingBlanks := 0
	for len(collected) > 0 && collected[len(collected)-1].isNull {
		collected = collected[:len(collected)-1]
		trailingBlanks++
	}
	var body string
	if folded {
		var parts []string
		for _, entry := range collected {
			if entry.isNull {
				parts = append(parts, "\n")
				continue
			}
			if len(parts) > 0 && parts[len(parts)-1] != "\n" {
				parts = append(parts, " ")
			}
			parts = append(parts, entry.text)
		}
		body = strings.Join(parts, "")
	} else {
		linesOut := make([]string, len(collected))
		for i, entry := range collected {
			if !entry.isNull {
				linesOut[i] = entry.text
			}
		}
		body = strings.Join(linesOut, "\n")
	}
	switch chomp {
	case "-":
		return body, idx
	case "+":
		return body + "\n" + strings.Repeat("\n", trailingBlanks), idx
	default:
		if len(collected) > 0 {
			return body + "\n", idx
		}
		return "", idx
	}
}

func parseYAMLBlock(lines []yamlLine, start, minIndent int) (any, int) {
	firstIndex := nextYAMLContentIndex(lines, start)
	if firstIndex >= len(lines) {
		return nil, firstIndex
	}
	first := lines[firstIndex]
	if first.indent < minIndent {
		return nil, firstIndex
	}
	if isSequenceLine(first.text) {
		return parseYAMLSequence(lines, firstIndex, first.indent)
	}
	return parseYAMLMapping(lines, firstIndex, first.indent)
}

func parseYAMLSequence(lines []yamlLine, firstIndex, seqIndent int) ([]any, int) {
	var arr []any
	idx := firstIndex
	for idx < len(lines) {
		idx = nextYAMLContentIndex(lines, idx)
		if idx >= len(lines) {
			break
		}
		line := lines[idx]
		if line.indent != seqIndent || !isSequenceLine(line.text) {
			break
		}
		remainder := ""
		if line.text != "-" {
			remainder = strings.TrimSpace(line.text[2:])
		}
		var item any
		var nextIdx int
		if remainder == "" {
			item, nextIdx = parseYAMLBlock(lines, idx+1, seqIndent+1)
		} else if blockScalarHeaderRe.MatchString(remainder) {
			item, nextIdx = readYAMLBlockScalar(lines, idx+1, seqIndent, remainder)
		} else if key, val, ok := splitYAMLKeyValue(remainder); ok {
			itemIndent := seqIndent + 2
			var parsedVal any
			var afterVal int
			if blockScalarHeaderRe.MatchString(val) {
				parsedVal, afterVal = readYAMLBlockScalar(lines, idx+1, itemIndent, val)
			} else if val != "" {
				parsedVal = parseYAMLScalar(val)
				afterVal = idx + 1
			} else {
				lookahead := nextYAMLContentIndex(lines, idx+1)
				if lookahead < len(lines) && (lines[lookahead].indent > itemIndent || (lines[lookahead].indent == itemIndent && isSequenceLine(lines[lookahead].text))) {
					parsedVal, afterVal = parseYAMLBlock(lines, lookahead, lines[lookahead].indent)
				} else {
					parsedVal = nil
					afterVal = idx + 1
				}
			}
			obj := map[string]any{key: parsedVal}
			restIdx := nextYAMLContentIndex(lines, afterVal)
			if restIdx < len(lines) && lines[restIdx].indent >= itemIndent {
				restMap, afterRest := parseYAMLMapping(lines, restIdx, itemIndent)
				for k, v := range restMap {
					obj[k] = v
				}
				nextIdx = afterRest
			} else {
				nextIdx = afterVal
			}
			item = obj
		} else {
			item = parseYAMLScalar(remainder)
			nextIdx = idx + 1
		}
		arr = append(arr, item)
		idx = nextIdx
	}
	return arr, idx
}

func parseYAMLMapping(lines []yamlLine, start, mapIndent int) (map[string]any, int) {
	obj := map[string]any{}
	idx := start
	for idx < len(lines) {
		idx = nextYAMLContentIndex(lines, idx)
		if idx >= len(lines) {
			break
		}
		line := lines[idx]
		if line.indent != mapIndent || isSequenceLine(line.text) {
			break
		}
		key, val, ok := splitYAMLKeyValue(line.text)
		if !ok {
			idx++
			continue
		}
		idx++
		if blockScalarHeaderRe.MatchString(val) {
			scalar, nextIdx := readYAMLBlockScalar(lines, idx, mapIndent, val)
			obj[key] = scalar
			idx = nextIdx
		} else if val == "" {
			lookahead := nextYAMLContentIndex(lines, idx)
			if lookahead < len(lines) && (lines[lookahead].indent > mapIndent || (lines[lookahead].indent == mapIndent && isSequenceLine(lines[lookahead].text))) {
				nested, nextIdx := parseYAMLBlock(lines, lookahead, lines[lookahead].indent)
				obj[key] = nested
				idx = nextIdx
			} else {
				obj[key] = nil
			}
		} else {
			obj[key] = parseYAMLScalar(val)
		}
	}
	return obj, idx
}

func parseSingleYAMLDocument(docText string) any {
	trimmed := strings.TrimSpace(docText)
	if trimmed == "" || trimmed == "..." {
		return nil
	}
	if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
		return parseYAMLScalar(trimmed)
	}
	rawLines := strings.Split(strings.ReplaceAll(docText, "\r\n", "\n"), "\n")
	lines := make([]yamlLine, 0, len(rawLines))
	for _, rawLine := range rawLines {
		if strings.TrimSpace(rawLine) == "..." {
			break
		}
		stripped := stripYAMLComment(rawLine)
		trimmedLine := strings.TrimSpace(stripped)
		isBlank := trimmedLine == ""
		indent := -1
		if !isBlank {
			indent = len(stripped) - len(strings.TrimLeft(stripped, " "))
		}
		lines = append(lines, yamlLine{
			indent:  indent,
			text:    trimmedLine,
			raw:     rawLine,
			isBlank: isBlank,
		})
	}
	firstIndex := nextYAMLContentIndex(lines, 0)
	if firstIndex >= len(lines) {
		return nil
	}
	val, _ := parseYAMLBlock(lines, firstIndex, lines[firstIndex].indent)
	return val
}

func ParseRenderedDocuments(text string) []map[string]any {
	docs := docSeparatorRe.Split(text, -1)
	out := make([]map[string]any, 0, len(docs))
	for _, doc := range docs {
		parsed := parseSingleYAMLDocument(doc)
		if m, ok := parsed.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

func ParseRenderedManifests(text string) []map[string]any {
	docs := ParseRenderedDocuments(text)
	manifests := make([]map[string]any, 0, len(docs))
	for _, m := range docs {
		kind, _ := m["kind"].(string)
		meta, _ := m["metadata"].(map[string]any)
		name, _ := meta["name"].(string)
		if kind != "" && name != "" {
			manifests = append(manifests, m)
		}
	}
	return manifests
}
