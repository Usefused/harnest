// Blanks out comments and text in Python and TypeScript, so that searches only find code.
package workflow

import "strings"

// masker copies the source and replaces what is not code. All offsets stay the same.
type masker struct {
	text   string
	python bool
	out    []byte
	at     int
}

// mask keeps quotes and line breaks, turns comments into spaces and the inside of strings into dots.
func mask(text string, python bool) string {
	m := &masker{text: text, python: python, out: []byte(text)}
	for m.at < len(text) {
		switch {
		case m.comment():
		case m.quoted():
		default:
			m.at++
		}
	}
	return string(m.out)
}

// comment skips a line or block comment.
func (m *masker) comment() bool {
	rest, end := m.text[m.at:], -1
	switch {
	case m.python && strings.HasPrefix(rest, "#"), !m.python && strings.HasPrefix(rest, "//"):
		end = strings.IndexByte(rest, '\n')
	case !m.python && strings.HasPrefix(rest, "/*"):
		if end = strings.Index(rest, "*/"); end >= 0 {
			end += 2
		}
	default:
		return false
	}
	if end < 0 {
		end = len(rest)
	}
	m.blank(m.at, m.at+end, ' ')
	m.at += end
	return true
}

// quoted skips a string.
func (m *masker) quoted() bool {
	quote := m.quote()
	if quote == "" {
		return false
	}
	start := m.at + len(quote)
	end := min(m.stringEnd(start, quote), len(m.text))
	m.blank(start, end, '.')
	m.at = min(end+len(quote), len(m.text))
	return true
}

// quote returns the characters that open a string here. Three quotes and backticks can span lines.
func (m *masker) quote() string {
	quote := m.text[m.at : m.at+1]
	switch triple := strings.Repeat(quote, 3); {
	case quote == "`" && !m.python:
		return quote
	case quote != `"` && quote != "'":
		return ""
	case m.python && strings.HasPrefix(m.text[m.at:], triple):
		return triple
	default:
		return quote
	}
}

// stringEnd finds the closing quote. An unfinished string ends with its line, so one mistake does not hide the rest.
func (m *masker) stringEnd(at int, quote string) int {
	spans := quote == "`" || len(quote) == 3
	for at < len(m.text) && !strings.HasPrefix(m.text[at:], quote) {
		if m.text[at] == '\n' && !spans {
			break
		}
		if m.text[at] == '\\' {
			at++
		}
		at++
	}
	return at
}

// blank overwrites a range and keeps its line breaks.
func (m *masker) blank(start, end int, with byte) {
	for i := start; i < end; i++ {
		if m.out[i] != '\n' {
			m.out[i] = with
		}
	}
}

// closing returns the place after the bracket that matches the one at open, or -1.
func closing(code string, open int) int {
	depth := 0
	for i := open; i < len(code); i++ {
		switch code[i] {
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			if depth--; depth == 0 {
				return i + 1
			}
		}
	}
	return -1
}

// depthAt counts the brackets that are open at a place.
func depthAt(code string, at int) int {
	return strings.Count(code[:at], "(") + strings.Count(code[:at], "[") + strings.Count(code[:at], "{") -
		strings.Count(code[:at], ")") - strings.Count(code[:at], "]") - strings.Count(code[:at], "}")
}

// span is a range of the source.
type span struct{ start, end int }

// arguments splits the inside of a call at its own commas and trims the parts.
func arguments(code string, start, end int) []span {
	parts, from := []span{}, start
	for i := start; i <= end; i++ {
		if i < end && strings.IndexByte("([{", code[i]) >= 0 {
			if after := closing(code, i); after > 0 {
				i = after - 1
			}
			continue
		}
		if i == end || code[i] == ',' {
			if part := trimSpan(code, span{from, i}); part.end > part.start {
				parts = append(parts, part)
			}
			from = i + 1
		}
	}
	return parts
}

// trimSpan removes blanks and comments around a part.
func trimSpan(code string, part span) span {
	for part.start < part.end && strings.IndexByte(" \t\r\n", code[part.start]) >= 0 {
		part.start++
	}
	for part.end > part.start && strings.IndexByte(" \t\r\n", code[part.end-1]) >= 0 {
		part.end--
	}
	return part
}
