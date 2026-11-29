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
// Supports block and flow collections, multi-line block scalars (| and > with
// optional -/+ chomping), anchors (&name), aliases (*name), and merge keys (<<).
func parseYAML(data []byte) (map[string]any, error) {
	src := strings.TrimPrefix(string(data), "\uFEFF")
	src = strings.ReplaceAll(src, "\r\n", "\n")
	src = strings.TrimSuffix(src, "\n")
	if src == "" {
		return map[string]any{}, nil
	}

	p := &yamlParser{
		rawLines: strings.Split(src, "\n"),
		anchors:  make(map[string]any),
	}

	first, ok, err := p.peekLine()
	if err != nil {
		return nil, err
	}
	if !ok {
		return map[string]any{}, nil
	}

	val, err := p.parseBlock(first.indent)
	if err != nil {
		return nil, err
	}
	root, ok := val.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("yaml line %d: top-level document must be a mapping", first.num)
	}
	if rem, hasRem, err := p.peekLine(); err != nil {
		return nil, err
	} else if hasRem {
		return nil, fmt.Errorf("yaml line %d: unexpected trailing content %q", rem.num, rem.text)
	}
	return root, nil
}

type yamlLine struct {
	num    int
	rawIdx int
	indent int
	text   string
}

type yamlParser struct {
	rawLines []string
	idx      int
	anchors  map[string]any
}

// peekLine skips blank lines, comment-only lines, and document markers (--- / ...)
// and returns the next parsed YAML line without consuming it.
func (p *yamlParser) peekLine() (yamlLine, bool, error) {
	for p.idx < len(p.rawLines) {
		raw := p.rawLines[p.idx]
		lineNum := p.idx + 1

		// Check leading indentation for tabs before stripping comments,
		// skipping blank/whitespace-only lines first.
		if strings.TrimSpace(raw) == "" {
			p.idx++
			continue
		}

		indent := 0
		for indent < len(raw) && raw[indent] == ' ' {
			indent++
		}
		if indent < len(raw) && raw[indent] == '\t' {
			return yamlLine{}, false, fmt.Errorf("yaml line %d: tabs are not allowed for indentation", lineNum)
		}

		cleaned, err := stripYAMLComment(raw, lineNum)
		if err != nil {
			return yamlLine{}, false, err
		}
		trimmed := strings.TrimRight(cleaned, " \t")
		if strings.TrimSpace(trimmed) == "" {
			p.idx++
			continue
		}
		if trimmed == "---" || trimmed == "..." {
			p.idx++
			continue
		}

		return yamlLine{
			num:    lineNum,
			rawIdx: p.idx,
			indent: indent,
			text:   trimmed[indent:],
		}, true, nil
	}
	return yamlLine{}, false, nil
}

func isYAMLSeqLine(text string) bool {
	return text == "-" || strings.HasPrefix(text, "- ")
}

func (p *yamlParser) parseBlock(indent int) (any, error) {
	ln, ok, err := p.peekLine()
	if err != nil {
		return nil, err
	}
	if !ok {
		return map[string]any{}, nil
	}
	if isYAMLSeqLine(ln.text) {
		return p.parseBlockSequence(indent)
	}
	return p.parseBlockMapping(indent)
}

func (p *yamlParser) parseBlockMapping(indent int) (map[string]any, error) {
	m := make(map[string]any)
	explicitKeys := make(map[string]bool)

	for {
		ln, ok, err := p.peekLine()
		if err != nil {
			return nil, err
		}
		if !ok {
			break
		}
		if ln.indent < indent {
			break
		}
		if ln.indent > indent {
			return nil, fmt.Errorf("yaml line %d: unexpected indentation %d (expected %d)", ln.num, ln.indent, indent)
		}
		if isYAMLSeqLine(ln.text) {
			break
		}
		p.idx = ln.rawIdx + 1

		key, rest, isMap, err := splitYAMLMappingEntry(ln.text, ln.num)
		if err != nil {
			return nil, err
		}
		if !isMap {
			return nil, fmt.Errorf("yaml line %d: expected mapping entry 'key: value', got %q", ln.num, ln.text)
		}

		val, err := p.parseMappingValue(rest, indent, ln.num)
		if err != nil {
			return nil, err
		}

		if key == "<<" {
			if mergeMap, ok := val.(map[string]any); ok {
				for mk, mv := range mergeMap {
					if !explicitKeys[mk] {
						if _, exists := m[mk]; !exists {
							m[mk] = cloneYAMLValue(mv)
						}
					}
				}
				continue
			}
			return nil, fmt.Errorf("yaml line %d: merge key '<<' requires a mapping value", ln.num)
		}

		if explicitKeys[key] {
			return nil, fmt.Errorf("yaml line %d: duplicate key %q", ln.num, key)
		}
		explicitKeys[key] = true
		m[key] = val
	}
	return m, nil
}

func (p *yamlParser) parseMappingValue(rest string, parentIndent int, lineNum int) (any, error) {
	anchor, rest, err := extractYAMLAnchor(rest, lineNum)
	if err != nil {
		return nil, err
	}

	var val any
	if rest == "" {
		next, ok, err := p.peekLine()
		if err != nil {
			return nil, err
		}
		if !ok {
			val = map[string]any{}
		} else if next.indent > parentIndent {
			val, err = p.parseBlock(next.indent)
			if err != nil {
				return nil, err
			}
		} else if next.indent == parentIndent && isYAMLSeqLine(next.text) {
			val, err = p.parseBlockSequence(parentIndent)
			if err != nil {
				return nil, err
			}
		} else {
			val = map[string]any{}
		}
	} else if style, chomp, isScalar, err := parseBlockScalarHeader(rest, lineNum); err != nil {
		return nil, err
	} else if isScalar {
		val = p.parseBlockScalar(parentIndent, style, chomp)
	} else {
		val, err = p.parseInlineValue(rest, lineNum)
		if err != nil {
			return nil, err
		}
	}

	if anchor != "" {
		p.anchors[anchor] = cloneYAMLValue(val)
	}
	return val, nil
}

func (p *yamlParser) parseBlockSequence(indent int) ([]any, error) {
	seq := make([]any, 0)
	for {
		ln, ok, err := p.peekLine()
		if err != nil {
			return nil, err
		}
		if !ok {
			break
		}
		if ln.indent < indent {
			break
		}
		if ln.indent > indent {
			return nil, fmt.Errorf("yaml line %d: unexpected indentation %d in sequence (expected %d)", ln.num, ln.indent, indent)
		}
		if !isYAMLSeqLine(ln.text) {
			break
		}
		p.idx = ln.rawIdx + 1

		afterDash := ""
		itemIndent := indent + 2
		if len(ln.text) > 1 {
			trimmed := strings.TrimLeft(ln.text[1:], " ")
			spaces := len(ln.text[1:]) - len(trimmed)
			itemIndent = indent + 1 + spaces
			afterDash = trimmed
		}

		anchor, afterAnchor, err := extractYAMLAnchor(afterDash, ln.num)
		if err != nil {
			return nil, err
		}

		if afterAnchor == "" {
			next, hasNext, err := p.peekLine()
			if err != nil {
				return nil, err
			}
			var val any
			if hasNext && next.indent > indent {
				val, err = p.parseBlock(next.indent)
				if err != nil {
					return nil, err
				}
			}
			if anchor != "" {
				p.anchors[anchor] = cloneYAMLValue(val)
			}
			seq = append(seq, val)
			continue
		}

		if style, chomp, isScalar, err := parseBlockScalarHeader(afterAnchor, ln.num); err != nil {
			return nil, err
		} else if isScalar {
			val := p.parseBlockScalar(indent, style, chomp)
			if anchor != "" {
				p.anchors[anchor] = cloneYAMLValue(val)
			}
			seq = append(seq, val)
			continue
		}

		// Check if the sequence item starts an inline block mapping:
		//   - mode: ref
		//     borrows_from: receiver
		if !strings.HasPrefix(afterAnchor, "{") && !strings.HasPrefix(afterAnchor, "[") && !strings.HasPrefix(afterAnchor, "*") {
			key, rest, isMap, err := splitYAMLMappingEntry(afterAnchor, ln.num)
			if err != nil {
				return nil, err
			}
			if isMap {
				entryMap := make(map[string]any)
				firstVal, err := p.parseMappingValue(rest, itemIndent, ln.num)
				if err != nil {
					return nil, err
				}
				entryMap[key] = firstVal

				next, hasNext, err := p.peekLine()
				if err != nil {
					return nil, err
				}
				if hasNext && next.indent == itemIndent && !isYAMLSeqLine(next.text) {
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
				if anchor != "" {
					p.anchors[anchor] = cloneYAMLValue(entryMap)
				}
				seq = append(seq, entryMap)
				continue
			}
		}

		val, err := p.parseInlineValue(afterAnchor, ln.num)
		if err != nil {
			return nil, err
		}
		if anchor != "" {
			p.anchors[anchor] = cloneYAMLValue(val)
		}
		seq = append(seq, val)
	}
	return seq, nil
}

// parseBlockScalarHeader checks whether s is a YAML block scalar indicator
// ('|' or '>') with optional chomping ('-' or '+').
func parseBlockScalarHeader(s string, lineNum int) (style byte, chomp byte, ok bool, err error) {
	if len(s) == 0 || (s[0] != '|' && s[0] != '>') {
		return 0, 0, false, nil
	}
	style = s[0]
	rest := s[1:]
	if rest == "" {
		return style, 0, true, nil
	}
	if len(rest) == 1 && (rest[0] == '-' || rest[0] == '+') {
		return style, rest[0], true, nil
	}
	return 0, 0, false, fmt.Errorf("yaml line %d: invalid block scalar header %q", lineNum, s)
}

func (p *yamlParser) parseBlockScalar(parentIndent int, style byte, chomp byte) string {
	startIdx := p.idx
	blockIndent := -1

	// Find the indentation of the first non-empty content line.
	for j := p.idx; j < len(p.rawLines); j++ {
		raw := p.rawLines[j]
		if strings.TrimLeft(raw, " ") == "" {
			continue
		}
		sp := countLeadingSpaces(raw)
		if sp <= parentIndent {
			// No content lines belong to this block scalar.
			emptyCount := j - startIdx
			p.idx = j
			if chomp == '+' && emptyCount > 0 {
				return strings.Repeat("\n", emptyCount)
			}
			return ""
		}
		blockIndent = sp
		break
	}

	if blockIndent == -1 {
		// Only empty lines until EOF.
		emptyCount := len(p.rawLines) - startIdx
		p.idx = len(p.rawLines)
		if chomp == '+' && emptyCount > 0 {
			return strings.Repeat("\n", emptyCount)
		}
		return ""
	}

	var lines []string
	for p.idx < len(p.rawLines) {
		raw := p.rawLines[p.idx]
		if strings.TrimLeft(raw, " ") == "" {
			if len(raw) > blockIndent {
				lines = append(lines, raw[blockIndent:])
			} else {
				lines = append(lines, "")
			}
			p.idx++
			continue
		}
		sp := countLeadingSpaces(raw)
		if sp < blockIndent {
			break
		}
		lines = append(lines, raw[blockIndent:])
		p.idx++
	}

	lastContent := len(lines) - 1
	for lastContent >= 0 && lines[lastContent] == "" {
		lastContent--
	}
	content := lines[:lastContent+1]
	trailingEmpty := len(lines) - (lastContent + 1)

	if len(content) == 0 {
		if chomp == '+' && trailingEmpty > 0 {
			return strings.Repeat("\n", trailingEmpty)
		}
		return ""
	}

	var body string
	if style == '|' {
		body = strings.Join(content, "\n")
	} else {
		body = foldYAMLBlockLines(content)
	}

	switch chomp {
	case '-':
		return body
	case '+':
		return body + "\n" + strings.Repeat("\n", trailingEmpty)
	default:
		return body + "\n"
	}
}

func countLeadingSpaces(s string) int {
	n := 0
	for n < len(s) && s[n] == ' ' {
		n++
	}
	return n
}

func foldYAMLBlockLines(content []string) string {
	var b strings.Builder
	for i, line := range content {
		if i == 0 {
			b.WriteString(line)
			continue
		}
		prev := content[i-1]
		prevMoreIndented := len(prev) > 0 && (prev[0] == ' ' || prev[0] == '\t')
		curMoreIndented := len(line) > 0 && (line[0] == ' ' || line[0] == '\t')

		if line == "" {
			if prevMoreIndented {
				b.WriteString("\n\n")
			} else {
				b.WriteByte('\n')
			}
			continue
		}
		if prev == "" {
			b.WriteString(line)
			continue
		}
		if prevMoreIndented || curMoreIndented {
			b.WriteByte('\n')
			b.WriteString(line)
			continue
		}
		b.WriteByte(' ')
		b.WriteString(line)
	}
	return b.String()
}

func isYAMLAnchorChar(c byte) bool {
	switch c {
	case ' ', '\t', '\r', '\n', ',', '[', ']', '{', '}':
		return false
	default:
		return true
	}
}

func extractYAMLAnchor(s string, lineNum int) (anchor string, rest string, err error) {
	s = strings.TrimSpace(s)
	if len(s) == 0 || s[0] != '&' {
		return "", s, nil
	}
	end := 1
	for end < len(s) && isYAMLAnchorChar(s[end]) {
		end++
	}
	name := s[1:end]
	if name == "" {
		return "", "", fmt.Errorf("yaml line %d: empty anchor name", lineNum)
	}
	if end < len(s) && s[end] != ' ' && s[end] != '\t' {
		return "", "", fmt.Errorf("yaml line %d: invalid character %q in anchor name", lineNum, s[end])
	}
	return name, strings.TrimSpace(s[end:]), nil
}

func (p *yamlParser) resolveAlias(name string, lineNum int) (any, error) {
	val, ok := p.anchors[name]
	if !ok {
		return nil, fmt.Errorf("yaml line %d: undefined alias *%s", lineNum, name)
	}
	return cloneYAMLValue(val), nil
}

func cloneYAMLValue(v any) any {
	switch tv := v.(type) {
	case map[string]any:
		cp := make(map[string]any, len(tv))
		for k, val := range tv {
			cp[k] = cloneYAMLValue(val)
		}
		return cp
	case []any:
		cp := make([]any, len(tv))
		for i, val := range tv {
			cp[i] = cloneYAMLValue(val)
		}
		return cp
	default:
		return v
	}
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

func (p *yamlParser) parseInlineValue(s string, lineNum int) (any, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", nil
	}
	if s[0] == '&' {
		anchor, rest, err := extractYAMLAnchor(s, lineNum)
		if err != nil {
			return nil, err
		}
		val, err := p.parseInlineValue(rest, lineNum)
		if err != nil {
			return nil, err
		}
		p.anchors[anchor] = cloneYAMLValue(val)
		return val, nil
	}
	if s[0] == '*' {
		end := 1
		for end < len(s) && isYAMLAnchorChar(s[end]) {
			end++
		}
		name := s[1:end]
		if name == "" {
			return nil, fmt.Errorf("yaml line %d: empty alias name", lineNum)
		}
		if strings.TrimSpace(s[end:]) != "" {
			return nil, fmt.Errorf("yaml line %d: unexpected trailing text %q after alias *%s", lineNum, strings.TrimSpace(s[end:]), name)
		}
		return p.resolveAlias(name, lineNum)
	}

	switch s[0] {
	case '[':
		fp := &yamlFlowParser{src: s, line: lineNum, anchors: p.anchors}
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
		fp := &yamlFlowParser{src: s, line: lineNum, anchors: p.anchors}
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
	src     string
	pos     int
	line    int
	anchors map[string]any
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

	var anchor string
	if fp.src[fp.pos] == '&' {
		fp.pos++
		start := fp.pos
		for !fp.eof() && isYAMLAnchorChar(fp.src[fp.pos]) {
			fp.pos++
		}
		anchor = fp.src[start:fp.pos]
		if anchor == "" {
			return nil, fmt.Errorf("yaml line %d: empty anchor name in flow collection", fp.line)
		}
		fp.skipWS()
		if fp.eof() {
			return nil, fmt.Errorf("yaml line %d: expected value after anchor &%s", fp.line, anchor)
		}
	}

	var val any
	var err error
	switch fp.src[fp.pos] {
	case '*':
		fp.pos++
		start := fp.pos
		for !fp.eof() && isYAMLAnchorChar(fp.src[fp.pos]) {
			fp.pos++
		}
		alias := fp.src[start:fp.pos]
		if alias == "" {
			return nil, fmt.Errorf("yaml line %d: empty alias name in flow collection", fp.line)
		}
		v, ok := fp.anchors[alias]
		if !ok {
			return nil, fmt.Errorf("yaml line %d: undefined alias *%s", fp.line, alias)
		}
		val = cloneYAMLValue(v)
	case '[':
		val, err = fp.parseFlowSeq()
	case '{':
		val, err = fp.parseFlowMap()
	case '"':
		var s string
		var n int
		s, n, err = parseYAMLDoubleQuoted(fp.src[fp.pos:], fp.line)
		if err == nil {
			fp.pos += n
			val = s
		}
	case '\'':
		var s string
		var n int
		s, n, err = parseYAMLSingleQuoted(fp.src[fp.pos:], fp.line)
		if err == nil {
			fp.pos += n
			val = s
		}
	default:
		start := fp.pos
		for !fp.eof() && !strings.ContainsRune(stopChars, rune(fp.src[fp.pos])) {
			fp.pos++
		}
		raw := strings.TrimSpace(fp.src[start:fp.pos])
		if raw == "" {
			return nil, fmt.Errorf("yaml line %d: empty value in flow collection", fp.line)
		}
		val = parseYAMLUnquotedScalar(raw)
	}
	if err != nil {
		return nil, err
	}
	if anchor != "" && fp.anchors != nil {
		fp.anchors[anchor] = cloneYAMLValue(val)
	}
	return val, nil
}
