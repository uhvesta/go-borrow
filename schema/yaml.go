package schema

import (
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"
)

// parseYAML parses a subset of YAML 1.2 sufficient for .borrow.yaml/.borrow.yml
// files into a nested map[string]any structure.
// Supported value types are map[string]any, []any, string, bool, and int64.
func parseYAML(data []byte) (map[string]any, error) {
	src := strings.TrimPrefix(string(data), "\uFEFF")
	src = strings.ReplaceAll(src, "\r\n", "\n")
	rawLines := strings.Split(src, "\n")

	lines := make([]yamlLine, 0, len(rawLines))
	for i, raw := range rawLines {
		cleaned, err := stripYAMLComment(raw, i+1)
		if err != nil {
			return nil, err
		}
		trimmed := strings.TrimRight(cleaned, " \t")
		if strings.TrimSpace(trimmed) == "" {
			continue
		}
		if trimmed == "---" || trimmed == "..." {
			continue
		}
		indent := 0
		for indent < len(trimmed) && trimmed[indent] == ' ' {
			indent++
		}
		if indent < len(trimmed) && trimmed[indent] == '\t' {
			return nil, fmt.Errorf("yaml line %d: tabs are not allowed for indentation", i+1)
		}
		lines = append(lines, yamlLine{
			num:    i + 1,
			indent: indent,
			text:   trimmed[indent:],
		})
	}

	if len(lines) == 0 {
		return map[string]any{}, nil
	}

	p := &yamlParser{lines: lines}
	val, err := p.parseBlock(lines[0].indent)
	if err != nil {
		return nil, err
	}
	root, ok := val.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("yaml line %d: top-level document must be a mapping", lines[0].num)
	}
	if p.idx < len(p.lines) {
		return nil, fmt.Errorf("yaml line %d: unexpected trailing content %q", p.lines[p.idx].num, p.lines[p.idx].text)
	}
	return root, nil
}

type yamlLine struct {
	num    int
	indent int
	text   string
}

type yamlParser struct {
	lines []yamlLine
	idx   int
}

func (p *yamlParser) eof() bool {
	return p.idx >= len(p.lines)
}

func (p *yamlParser) peek() yamlLine {
	return p.lines[p.idx]
}

func isYAMLSeqLine(text string) bool {
	return text == "-" || strings.HasPrefix(text, "- ")
}

func (p *yamlParser) parseBlock(indent int) (any, error) {
	if p.eof() {
		return map[string]any{}, nil
	}
	if isYAMLSeqLine(p.peek().text) {
		return p.parseBlockSequence(indent)
	}
	return p.parseBlockMapping(indent)
}

func (p *yamlParser) parseBlockMapping(indent int) (map[string]any, error) {
	m := make(map[string]any)
	for !p.eof() {
		ln := p.peek()
		if ln.indent < indent {
			break
		}
		if ln.indent > indent {
			return nil, fmt.Errorf("yaml line %d: unexpected indentation %d (expected %d)", ln.num, ln.indent, indent)
		}
		if isYAMLSeqLine(ln.text) {
			break
		}
		p.idx++

		key, rest, ok, err := splitYAMLMappingEntry(ln.text, ln.num)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fmt.Errorf("yaml line %d: expected mapping entry 'key: value', got %q", ln.num, ln.text)
		}
		if _, exists := m[key]; exists {
			return nil, fmt.Errorf("yaml line %d: duplicate key %q", ln.num, key)
		}

		if rest != "" {
			val, err := parseYAMLInlineValue(rest, ln.num)
			if err != nil {
				return nil, err
			}
			m[key] = val
			continue
		}

		// Value is on subsequent indented lines (or a same-indent sequence).
		if p.eof() {
			m[key] = map[string]any{}
			continue
		}
		next := p.peek()
		if next.indent > indent {
			val, err := p.parseBlock(next.indent)
			if err != nil {
				return nil, err
			}
			m[key] = val
		} else if next.indent == indent && isYAMLSeqLine(next.text) {
			val, err := p.parseBlockSequence(indent)
			if err != nil {
				return nil, err
			}
			m[key] = val
		} else {
			m[key] = map[string]any{}
		}
	}
	return m, nil
}

func (p *yamlParser) parseBlockSequence(indent int) ([]any, error) {
	seq := make([]any, 0)
	for !p.eof() {
		ln := p.peek()
		if ln.indent < indent {
			break
		}
		if ln.indent > indent {
			return nil, fmt.Errorf("yaml line %d: unexpected indentation %d in sequence (expected %d)", ln.num, ln.indent, indent)
		}
		if !isYAMLSeqLine(ln.text) {
			break
		}
		p.idx++

		afterDash := ""
		itemIndent := indent + 2
		if len(ln.text) > 1 {
			trimmed := strings.TrimLeft(ln.text[1:], " ")
			spaces := len(ln.text[1:]) - len(trimmed)
			itemIndent = indent + 1 + spaces
			afterDash = trimmed
		}

		if afterDash == "" {
			if p.eof() || p.peek().indent <= indent {
				seq = append(seq, nil)
				continue
			}
			val, err := p.parseBlock(p.peek().indent)
			if err != nil {
				return nil, err
			}
			seq = append(seq, val)
			continue
		}

		// Check if the sequence item starts an inline block mapping:
		//   - mode: ref
		//     borrows_from: receiver
		if !strings.HasPrefix(afterDash, "{") && !strings.HasPrefix(afterDash, "[") {
			key, rest, isMap, err := splitYAMLMappingEntry(afterDash, ln.num)
			if err != nil {
				return nil, err
			}
			if isMap {
				entryMap := make(map[string]any)
				if rest != "" {
					val, err := parseYAMLInlineValue(rest, ln.num)
					if err != nil {
						return nil, err
					}
					entryMap[key] = val
				} else if !p.eof() && p.peek().indent > itemIndent {
					val, err := p.parseBlock(p.peek().indent)
					if err != nil {
						return nil, err
					}
					entryMap[key] = val
				} else {
					entryMap[key] = map[string]any{}
				}

				if !p.eof() && p.peek().indent == itemIndent && !isYAMLSeqLine(p.peek().text) {
					more, err := p.parseBlockMapping(itemIndent)
					if err != nil {
						return nil, err
					}
					for k, v := range more {
						if _, exists := entryMap[k]; exists {
							return nil, fmt.Errorf("yaml line %d: duplicate key %q", ln.num, k)
						}
						entryMap[k] = v
					}
				}
				seq = append(seq, entryMap)
				continue
			}
		}

		val, err := parseYAMLInlineValue(afterDash, ln.num)
		if err != nil {
			return nil, err
		}
		seq = append(seq, val)
	}
	return seq, nil
}

// stripYAMLComment removes comments starting with '#' when not inside quotes
// and either at the start of the line or preceded by whitespace.
func stripYAMLComment(line string, lineNum int) (string, error) {
	inSingle := false
	inDouble := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		if inSingle {
			if c == '\'' {
				if i+1 < len(line) && line[i+1] == '\'' {
					i++
					continue
				}
				inSingle = false
			}
			continue
		}
		if inDouble {
			if c == '\\' {
				i++
				continue
			}
			if c == '"' {
				inDouble = false
			}
			continue
		}
		switch c {
		case '\'':
			inSingle = true
		case '"':
			inDouble = true
		case '#':
			if i == 0 || line[i-1] == ' ' || line[i-1] == '\t' {
				return line[:i], nil
			}
		}
	}
	if inSingle || inDouble {
		return "", fmt.Errorf("yaml line %d: unterminated quoted string", lineNum)
	}
	return line, nil
}

// splitYAMLMappingEntry splits "key: value" into (key, value, true, nil).
// A colon only separates key and value if it is outside quotes and followed by
// space/tab or end-of-string.
func splitYAMLMappingEntry(s string, lineNum int) (string, string, bool, error) {
	if s == "" {
		return "", "", false, nil
	}
	var key string
	var rest string

	switch s[0] {
	case '"':
		k, end, err := parseYAMLDoubleQuoted(s, lineNum)
		if err != nil {
			return "", "", false, err
		}
		after := strings.TrimLeft(s[end:], " \t")
		if !strings.HasPrefix(after, ":") {
			return "", "", false, nil
		}
		afterColon := after[1:]
		if afterColon != "" && afterColon[0] != ' ' && afterColon[0] != '\t' {
			return "", "", false, nil
		}
		key = k
		rest = strings.TrimSpace(afterColon)
		return key, rest, true, nil

	case '\'':
		k, end, err := parseYAMLSingleQuoted(s, lineNum)
		if err != nil {
			return "", "", false, err
		}
		after := strings.TrimLeft(s[end:], " \t")
		if !strings.HasPrefix(after, ":") {
			return "", "", false, nil
		}
		afterColon := after[1:]
		if afterColon != "" && afterColon[0] != ' ' && afterColon[0] != '\t' {
			return "", "", false, nil
		}
		key = k
		rest = strings.TrimSpace(afterColon)
		return key, rest, true, nil

	default:
		for i := 0; i < len(s); i++ {
			if s[i] == ':' && (i+1 == len(s) || s[i+1] == ' ' || s[i+1] == '\t') {
				key = strings.TrimSpace(s[:i])
				rest = strings.TrimSpace(s[i+1:])
				if key == "" {
					return "", "", false, fmt.Errorf("yaml line %d: empty mapping key", lineNum)
				}
				return key, rest, true, nil
			}
		}
		return "", "", false, nil
	}
}

func parseYAMLInlineValue(s string, lineNum int) (any, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", nil
	}
	switch s[0] {
	case '[':
		fp := &yamlFlowParser{src: s, line: lineNum}
		val, err := fp.parseFlowSeq()
		if err != nil {
			return nil, err
		}
		fp.skipWS()
		if !fp.eof() {
			return nil, fmt.Errorf("yaml line %d: unexpected trailing text %q after flow sequence", lineNum, fp.src[fp.pos:])
		}
		return val, nil
	case '{':
		fp := &yamlFlowParser{src: s, line: lineNum}
		val, err := fp.parseFlowMap()
		if err != nil {
			return nil, err
		}
		fp.skipWS()
		if !fp.eof() {
			return nil, fmt.Errorf("yaml line %d: unexpected trailing text %q after flow mapping", lineNum, fp.src[fp.pos:])
		}
		return val, nil
	case '"':
		val, end, err := parseYAMLDoubleQuoted(s, lineNum)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(s[end:]) != "" {
			return nil, fmt.Errorf("yaml line %d: unexpected trailing text after quoted string", lineNum)
		}
		return val, nil
	case '\'':
		val, end, err := parseYAMLSingleQuoted(s, lineNum)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(s[end:]) != "" {
			return nil, fmt.Errorf("yaml line %d: unexpected trailing text after quoted string", lineNum)
		}
		return val, nil
	default:
		return parseYAMLUnquotedScalar(s), nil
	}
}

func parseYAMLUnquotedScalar(s string) any {
	switch s {
	case "true":
		return true
	case "false":
		return false
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return n
	}
	return s
}

func parseYAMLDoubleQuoted(s string, lineNum int) (string, int, error) {
	if len(s) == 0 || s[0] != '"' {
		return "", 0, fmt.Errorf("yaml line %d: expected '\"'", lineNum)
	}
	var b strings.Builder
	for i := 1; i < len(s); i++ {
		c := s[i]
		if c == '"' {
			return b.String(), i + 1, nil
		}
		if c != '\\' {
			b.WriteByte(c)
			continue
		}
		i++
		if i >= len(s) {
			return "", 0, fmt.Errorf("yaml line %d: unterminated escape sequence", lineNum)
		}
		switch s[i] {
		case '"':
			b.WriteByte('"')
		case '\\':
			b.WriteByte('\\')
		case '/':
			b.WriteByte('/')
		case 'n':
			b.WriteByte('\n')
		case 'r':
			b.WriteByte('\r')
		case 't':
			b.WriteByte('\t')
		case 'b':
			b.WriteByte('\b')
		case 'f':
			b.WriteByte('\f')
		case 'u':
			if i+4 >= len(s) {
				return "", 0, fmt.Errorf("yaml line %d: incomplete \\u escape", lineNum)
			}
			v, err := strconv.ParseUint(s[i+1:i+5], 16, 32)
			if err != nil || !utf8.ValidRune(rune(v)) {
				return "", 0, fmt.Errorf("yaml line %d: invalid \\u escape", lineNum)
			}
			b.WriteRune(rune(v))
			i += 4
		default:
			return "", 0, fmt.Errorf("yaml line %d: invalid escape sequence \\%c", lineNum, s[i])
		}
	}
	return "", 0, fmt.Errorf("yaml line %d: unterminated double-quoted string", lineNum)
}

func parseYAMLSingleQuoted(s string, lineNum int) (string, int, error) {
	if len(s) == 0 || s[0] != '\'' {
		return "", 0, fmt.Errorf("yaml line %d: expected '\\''", lineNum)
	}
	var b strings.Builder
	for i := 1; i < len(s); i++ {
		if s[i] == '\'' {
			if i+1 < len(s) && s[i+1] == '\'' {
				b.WriteByte('\'')
				i++
				continue
			}
			return b.String(), i + 1, nil
		}
		b.WriteByte(s[i])
	}
	return "", 0, fmt.Errorf("yaml line %d: unterminated single-quoted string", lineNum)
}

type yamlFlowParser struct {
	src  string
	pos  int
	line int
}

func (fp *yamlFlowParser) eof() bool {
	return fp.pos >= len(fp.src)
}

func (fp *yamlFlowParser) skipWS() {
	for !fp.eof() && (fp.src[fp.pos] == ' ' || fp.src[fp.pos] == '\t') {
		fp.pos++
	}
}

func (fp *yamlFlowParser) parseFlowSeq() ([]any, error) {
	if fp.eof() || fp.src[fp.pos] != '[' {
		return nil, fmt.Errorf("yaml line %d: expected '['", fp.line)
	}
	fp.pos++
	out := make([]any, 0)
	fp.skipWS()
	if !fp.eof() && fp.src[fp.pos] == ']' {
		fp.pos++
		return out, nil
	}
	for {
		fp.skipWS()
		if fp.eof() {
			return nil, fmt.Errorf("yaml line %d: unterminated flow sequence", fp.line)
		}
		if fp.src[fp.pos] == ']' {
			fp.pos++
			return out, nil
		}
		val, err := fp.parseFlowValue(",]")
		if err != nil {
			return nil, err
		}
		out = append(out, val)
		fp.skipWS()
		if fp.eof() {
			return nil, fmt.Errorf("yaml line %d: unterminated flow sequence", fp.line)
		}
		switch fp.src[fp.pos] {
		case ',':
			fp.pos++
		case ']':
			fp.pos++
			return out, nil
		default:
			return nil, fmt.Errorf("yaml line %d: expected ',' or ']' in flow sequence, got %q", fp.line, fp.src[fp.pos])
		}
	}
}

func (fp *yamlFlowParser) parseFlowMap() (map[string]any, error) {
	if fp.eof() || fp.src[fp.pos] != '{' {
		return nil, fmt.Errorf("yaml line %d: expected '{'", fp.line)
	}
	fp.pos++
	out := make(map[string]any)
	fp.skipWS()
	if !fp.eof() && fp.src[fp.pos] == '}' {
		fp.pos++
		return out, nil
	}
	for {
		fp.skipWS()
		if fp.eof() {
			return nil, fmt.Errorf("yaml line %d: unterminated flow mapping", fp.line)
		}
		if fp.src[fp.pos] == '}' {
			fp.pos++
			return out, nil
		}
		key, err := fp.parseFlowKey()
		if err != nil {
			return nil, err
		}
		fp.skipWS()
		if fp.eof() || fp.src[fp.pos] != ':' {
			return nil, fmt.Errorf("yaml line %d: expected ':' after key %q in flow mapping", fp.line, key)
		}
		fp.pos++
		fp.skipWS()
		val, err := fp.parseFlowValue(",}")
		if err != nil {
			return nil, err
		}
		if _, exists := out[key]; exists {
			return nil, fmt.Errorf("yaml line %d: duplicate key %q in flow mapping", fp.line, key)
		}
		out[key] = val
		fp.skipWS()
		if fp.eof() {
			return nil, fmt.Errorf("yaml line %d: unterminated flow mapping", fp.line)
		}
		switch fp.src[fp.pos] {
		case ',':
			fp.pos++
		case '}':
			fp.pos++
			return out, nil
		default:
			return nil, fmt.Errorf("yaml line %d: expected ',' or '}' in flow mapping, got %q", fp.line, fp.src[fp.pos])
		}
	}
}

func (fp *yamlFlowParser) parseFlowKey() (string, error) {
	fp.skipWS()
	if fp.eof() {
		return "", fmt.Errorf("yaml line %d: unexpected EOF while parsing flow key", fp.line)
	}
	switch fp.src[fp.pos] {
	case '"':
		s, n, err := parseYAMLDoubleQuoted(fp.src[fp.pos:], fp.line)
		if err != nil {
			return "", err
		}
		fp.pos += n
		return s, nil
	case '\'':
		s, n, err := parseYAMLSingleQuoted(fp.src[fp.pos:], fp.line)
		if err != nil {
			return "", err
		}
		fp.pos += n
		return s, nil
	default:
		start := fp.pos
		for !fp.eof() {
			c := fp.src[fp.pos]
			if c == ':' && (fp.pos+1 == len(fp.src) || fp.src[fp.pos+1] == ' ' || fp.src[fp.pos+1] == '\t' || fp.src[fp.pos+1] == ',' || fp.src[fp.pos+1] == '}') {
				break
			}
			if c == ',' || c == '}' {
				break
			}
			fp.pos++
		}
		key := strings.TrimSpace(fp.src[start:fp.pos])
		if key == "" {
			return "", fmt.Errorf("yaml line %d: empty key in flow mapping", fp.line)
		}
		return key, nil
	}
}

func (fp *yamlFlowParser) parseFlowValue(stopChars string) (any, error) {
	fp.skipWS()
	if fp.eof() {
		return nil, fmt.Errorf("yaml line %d: unexpected EOF while parsing flow value", fp.line)
	}
	switch fp.src[fp.pos] {
	case '[':
		return fp.parseFlowSeq()
	case '{':
		return fp.parseFlowMap()
	case '"':
		s, n, err := parseYAMLDoubleQuoted(fp.src[fp.pos:], fp.line)
		if err != nil {
			return nil, err
		}
		fp.pos += n
		return s, nil
	case '\'':
		s, n, err := parseYAMLSingleQuoted(fp.src[fp.pos:], fp.line)
		if err != nil {
			return nil, err
		}
		fp.pos += n
		return s, nil
	default:
		start := fp.pos
		for !fp.eof() && !strings.ContainsRune(stopChars, rune(fp.src[fp.pos])) {
			fp.pos++
		}
		raw := strings.TrimSpace(fp.src[start:fp.pos])
		if raw == "" {
			return nil, fmt.Errorf("yaml line %d: empty value in flow collection", fp.line)
		}
		return parseYAMLUnquotedScalar(raw), nil
	}
}
