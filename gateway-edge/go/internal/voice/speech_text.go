package voice

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/jstext"
)

const (
	SentenceChunkMinChars = 12
	SentenceChunkMaxChars = 280
)

var (
	codeBlockRe           = regexp.MustCompile("(?s)```.*?```")
	inlineCodeRe          = regexp.MustCompile("`([^`\n]*)`")
	imageRe               = regexp.MustCompile(`!\[[^\]]*\]\([^)]*\)`)
	bareURLRe             = regexp.MustCompile(`(?i)\bhttps?://[^\s)]+`)
	htmlTagRe             = regexp.MustCompile(`(?i)</?[a-z][^>]*>`)
	headingRe             = regexp.MustCompile(`^#{1,6} +`)
	blockquoteRe          = regexp.MustCompile(`^> ?`)
	listMarkerRe          = regexp.MustCompile(`^(?:[-*+•]|\d+[.)]) +`)
	horizontalRuleRe      = regexp.MustCompile(`^(?:-{3,}|\*{3,}|_{3,})$`)
	multiSpaceRe          = regexp.MustCompile(`[ \t]{2,}`)
	terminalPunctuationRe = regexp.MustCompile(`[.!?:;,]$`)
	spaceBeforePunctRe    = regexp.MustCompile(` ([.!?:;,])`)
	endsCompleteRe        = regexp.MustCompile(`[.!?]["')\]]*\s+$`)
	decimalTailRe         = regexp.MustCompile(`\d\.$`)
	digitStartRe          = regexp.MustCompile(`^\d`)
	singleLetterRe        = regexp.MustCompile(`^[a-z]$`)
)

var abbreviations = map[string]bool{
	"mr": true, "mrs": true, "ms": true, "dr": true, "prof": true,
	"sr": true, "jr": true, "st": true, "vs": true, "etc": true,
	"e.g": true, "i.e": true, "no": true, "inc": true, "ltd": true,
	"co": true, "mt": true, "ft": true,
}

func stripLinks(text string) string {
	var out strings.Builder
	cursor := 0
	for cursor < len(text) {
		relOpen := strings.IndexByte(text[cursor:], '[')
		if relOpen < 0 {
			break
		}
		open := cursor + relOpen
		relClose := strings.IndexByte(text[open+1:], ']')
		if relClose < 0 {
			break
		}
		closeIdx := open + 1 + relClose
		parenClose := -1
		if closeIdx+1 < len(text) && text[closeIdx+1] == '(' {
			relP := strings.IndexByte(text[closeIdx+2:], ')')
			if relP >= 0 {
				parenClose = closeIdx + 2 + relP
			}
		}
		if parenClose < 0 {
			out.WriteString(text[cursor : closeIdx+1])
			cursor = closeIdx + 1
			continue
		}
		out.WriteString(text[cursor:open])
		out.WriteString(text[open+1 : closeIdx])
		cursor = parenClose + 1
	}
	out.WriteString(text[cursor:])
	return out.String()
}

func stripDirectives(text string) string {
	var out strings.Builder
	cursor := 0
	for cursor < len(text) {
		relOpen := strings.Index(text[cursor:], "[[")
		if relOpen < 0 {
			break
		}
		open := cursor + relOpen
		relClose := strings.Index(text[open+2:], "]]")
		if relClose < 0 {
			break
		}
		closeIdx := open + 2 + relClose
		out.WriteString(text[cursor:open])
		cursor = closeIdx + 2
	}
	out.WriteString(text[cursor:])
	return out.String()
}

func stripEmphasis(text string) string {
	markers := []string{"**", "__", "~~", "*", "_"}
	s := text
	for _, m := range markers {
		for {
			start := strings.Index(s, m)
			if start < 0 {
				break
			}
			afterStart := start + len(m)
			if afterStart >= len(s) || unicode.IsSpace(rune(s[afterStart])) {
				break
			}
			end := strings.Index(s[afterStart:], m)
			if end <= 0 {
				break
			}
			inner := s[afterStart : afterStart+end]
			rLast, _ := utf8.DecodeLastRuneInString(inner)
			if unicode.IsSpace(rLast) {
				break
			}
			s = s[:start] + inner + s[afterStart+end+len(m):]
		}
	}
	return s
}

func stripEmoji(text string) string {
	var out strings.Builder
	for _, r := range text {
		if r == 0xFE0F || r == 0x200D {
			continue
		}
		if (r >= 0x1F300 && r <= 0x1FAFF) || (r >= 0x2600 && r <= 0x27BF) {
			continue
		}
		out.WriteRune(r)
	}
	return out.String()
}

func isTableRule(line string) bool {
	if !strings.ContainsRune(line, '-') {
		return false
	}
	for i := 0; i < len(line); i++ {
		ch := line[i]
		if ch != '|' && ch != '-' && ch != ':' && ch != ' ' {
			return false
		}
	}
	return true
}

func spokenTableRow(line string) string {
	rawCells := strings.Split(line[1:len(line)-1], "|")
	var cells []string
	for _, c := range rawCells {
		t := strings.TrimSpace(c)
		if t != "" {
			cells = append(cells, t)
		}
	}
	if len(cells) == 0 {
		return ""
	}
	return strings.Join(cells, ", ") + "."
}

func spokenLine(rawLine string) string {
	line := strings.TrimSpace(rawLine)
	if line == "" || horizontalRuleRe.MatchString(line) {
		return ""
	}
	if len(line) > 1 && strings.HasPrefix(line, "|") && strings.HasSuffix(line, "|") {
		if isTableRule(line) {
			return ""
		}
		return spokenTableRow(line)
	}
	line = headingRe.ReplaceAllString(line, "")
	line = blockquoteRe.ReplaceAllString(line, "")
	line = listMarkerRe.ReplaceAllString(line, "")
	line = strings.TrimSpace(line)
	if line == "" {
		return ""
	}
	if terminalPunctuationRe.MatchString(line) {
		return line
	}
	return line + "."
}

func PrepareSpeechText(markdown string) string {
	s := strings.ReplaceAll(markdown, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	s = codeBlockRe.ReplaceAllString(s, " (code omitted) ")
	s = inlineCodeRe.ReplaceAllString(s, "$1")
	s = imageRe.ReplaceAllString(s, "")
	s = stripLinks(s)
	s = bareURLRe.ReplaceAllString(s, "a link")
	s = stripDirectives(s)
	s = htmlTagRe.ReplaceAllString(s, " ")
	s = stripEmphasis(s)
	s = stripEmoji(s)

	rawLines := strings.Split(s, "\n")
	var spoken []string
	for _, l := range rawLines {
		sl := spokenLine(l)
		if sl != "" {
			spoken = append(spoken, sl)
		}
	}
	joined := strings.Join(spoken, " ")
	joined = multiSpaceRe.ReplaceAllString(joined, " ")
	joined = spaceBeforePunctRe.ReplaceAllString(joined, "$1")
	return strings.TrimSpace(joined)
}

func isASCIIWhitespace(ch byte) bool {
	return ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r'
}

func isCloserByte(ch byte) bool {
	return ch == '"' || ch == '\'' || ch == ')' || ch == ']'
}

func endsWithAbbreviation(candidate string) bool {
	lastSpace := strings.LastIndexAny(candidate, " \n\t")
	word := strings.ToLower(candidate[lastSpace+1:])
	word = strings.TrimSuffix(word, ".")
	return abbreviations[word] || singleLetterRe.MatchString(word)
}

func sentenceBoundaryAfter(text string, terminalAt, start int) (int, bool) {
	after := terminalAt + 1
	for after < len(text) && isCloserByte(text[after]) {
		after++
	}
	if after < len(text) && !isASCIIWhitespace(text[after]) {
		return 0, false
	}
	k := after
	for k < len(text) && isASCIIWhitespace(text[k]) {
		k++
	}
	if k < len(text) {
		r, _ := utf8.DecodeRuneInString(text[k:])
		if unicode.IsLower(r) {
			return 0, false
		}
	}
	if text[terminalAt] == '.' {
		candidate := strings.TrimSpace(text[start:after])
		if (decimalTailRe.MatchString(candidate) && digitStartRe.MatchString(text[after:])) || endsWithAbbreviation(candidate) {
			return 0, false
		}
	}
	return after, true
}

func SplitSentences(text string) []string {
	var out []string
	start := 0
	i := 0
	for i < len(text) {
		ch := text[i]
		if ch == '.' || ch == '!' || ch == '?' {
			if boundary, ok := sentenceBoundaryAfter(text, i, start); ok {
				s := strings.TrimSpace(text[start:boundary])
				if s != "" {
					out = append(out, s)
				}
				start = boundary
				i = boundary
				continue
			}
		}
		i++
	}
	if rest := strings.TrimSpace(text[start:]); rest != "" {
		out = append(out, rest)
	}
	return out
}

func mergeShortSentences(sentences []string) []string {
	var out []string
	for _, s := range sentences {
		if len(out) > 0 && jstext.Length(out[len(out)-1]) < SentenceChunkMinChars {
			out[len(out)-1] = out[len(out)-1] + " " + s
		} else {
			out = append(out, s)
		}
	}
	return out
}

type SentenceChunker struct {
	buffer string
}

func (c *SentenceChunker) Push(delta string) []string {
	c.buffer += delta
	sentences := SplitSentences(c.buffer)
	if len(sentences) == 0 {
		return nil
	}
	endsComplete := endsCompleteRe.MatchString(c.buffer)
	var complete []string
	var tail string
	if endsComplete {
		complete = sentences
	} else {
		complete = sentences[:len(sentences)-1]
		tail = sentences[len(sentences)-1]
	}
	if len(complete) == 0 {
		return c.spillIfLong()
	}
	merged := mergeShortSentences(complete)
	var held string
	if len(merged) > 0 && jstext.Length(merged[len(merged)-1]) < SentenceChunkMinChars {
		held = merged[len(merged)-1]
		merged = merged[:len(merged)-1]
	}
	if held != "" {
		c.buffer = strings.TrimSpace(held + " " + tail)
	} else {
		c.buffer = tail
	}
	return merged
}

func (c *SentenceChunker) Flush() []string {
	rest := strings.TrimSpace(c.buffer)
	c.buffer = ""
	if rest == "" {
		return nil
	}
	return []string{rest}
}

func (c *SentenceChunker) spillIfLong() []string {
	if jstext.Length(c.buffer) < SentenceChunkMaxChars {
		return nil
	}
	cut := strings.LastIndex(jstext.Truncate(c.buffer, SentenceChunkMaxChars+len(", ")), ", ")
	if cut < 0 || jstext.Length(c.buffer[:cut]) < SentenceChunkMinChars {
		return nil
	}
	head := strings.TrimSpace(c.buffer[:cut+1])
	c.buffer = c.buffer[cut+1:]
	return []string{head}
}
