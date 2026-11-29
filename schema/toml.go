package schema

import (
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"
)

// parseTOML parses a TOML document into a nested map[string]any structure.
// Supported types are map[string]any (tables), []any (arrays), string, bool,
// and int64.
func parseTOML(data []byte) (map[string]any, error) {
	src := strings.TrimPrefix(string(data), "\uFEFF")
	p := &tomlParser{
		src:  src,
		line: 1,
	}
	return p.parseDocument()
}

type tomlParser struct {
	src  string
	pos  int
	line int
}

func (p *tomlParser) errorf(format string, args ...any) error {
	return fmt.Errorf("toml line %d: %s", p.line, fmt.Sprintf(format, args...))
}

func (p *tomlParser) eof() bool {
	return p.pos >= len(p.src)
}

func (p *tomlParser) peek() byte {
	if p.eof() {
		return 0
	}
	return p.src[p.pos]
}

func (p *tomlParser) next() byte {
	if p.eof() {
		return 0
	}
	b := p.src[p.pos]
	p.pos++
	if b == '\n' {
		p.line++
	}
	return b
}

func (p *tomlParser) skipHorizWS() {
	for !p.eof() {
		switch p.peek() {
		case ' ', '\t':
			p.pos++
		default:
			return
		}
	}
}

func (p *tomlParser) skipComment() {
	if !p.eof() && p.peek() == '#' {
		for !p.eof() && p.peek() != '\n' {
			p.pos++
		}
	}
}

func (p *tomlParser) skipWSAndComments() {
	for !p.eof() {
		switch p.peek() {
		case ' ', '\t', '\r':
			p.pos++
		case '\n':
			p.pos++
			p.line++
		case '#':
			p.skipComment()
		default:
			return
		}
	}
}

func (p *tomlParser) expectEOL() error {
	p.skipHorizWS()
	p.skipComment()
	if p.eof() {
		return nil
	}
	if p.peek() == '\r' {
		p.pos++
		if !p.eof() && p.peek() == '\n' {
			p.pos++
			p.line++
			return nil
		}
		return p.errorf("unexpected carriage return without newline")
	}
	if p.peek() == '\n' {
		p.pos++
		p.line++
		return nil
	}
	return p.errorf("unexpected character %q at end of line", p.peek())
}

func (p *tomlParser) parseDocument() (map[string]any, error) {
	root := make(map[string]any)
	cur := root
	definedHeaders := make(map[string]bool)
	arrayTables := make(map[string]bool)

	for {
		p.skipWSAndComments()
		if p.eof() {
			break
		}
		if p.peek() == '[' {
			path, isArray, err := p.parseTableHeader()
			if err != nil {
				return nil, err
			}
			if isArray {
				tbl, err := ensureArrayTablePath(root, path, arrayTables)
				if err != nil {
					return nil, p.errorf("%v", err)
				}
				cur = tbl
				continue
			}

			tbl, resolvedKey, err := ensureTablePath(root, path, true)
			if err != nil {
				return nil, p.errorf("%v", err)
			}
			if definedHeaders[resolvedKey] {
				return nil, p.errorf("duplicate table header [%s]", strings.Join(path, "."))
			}
			definedHeaders[resolvedKey] = true
			cur = tbl
			continue
		}

		path, val, err := p.parseKeyValue()
		if err != nil {
			return nil, err
		}
		if err := p.expectEOL(); err != nil {
			return nil, err
		}
		if err := assignPath(cur, path, val); err != nil {
			return nil, p.errorf("%v", err)
		}
	}
	return root, nil
}

func ensureTablePath(root map[string]any, path []string, finalMustBeTable bool) (map[string]any, string, error) {
	cur := root
	var keyBuf strings.Builder
	for i, seg := range path {
		if i > 0 {
			keyBuf.WriteByte(0)
		}
		keyBuf.WriteString(seg)

		isLast := i == len(path)-1
		existing, ok := cur[seg]
		if !ok {
			next := make(map[string]any)
			cur[seg] = next
			cur = next
			continue
		}
		switch v := existing.(type) {
		case map[string]any:
			cur = v
		case []any:
			if isLast && finalMustBeTable {
				return nil, "", fmt.Errorf("key %q already defined as an array of tables", seg)
			}
			if len(v) == 0 {
				return nil, "", fmt.Errorf("key %q is an empty array", seg)
			}
			lastTbl, ok := v[len(v)-1].(map[string]any)
			if !ok {
				return nil, "", fmt.Errorf("key %q already defined as a non-table array", seg)
			}
			keyBuf.WriteByte('#')
			keyBuf.WriteString(strconv.Itoa(len(v) - 1))
			cur = lastTbl
		default:
			return nil, "", fmt.Errorf("key %q already defined as a non-table value", seg)
		}
	}
	return cur, keyBuf.String(), nil
}

func ensureArrayTablePath(root map[string]any, path []string, arrayTables map[string]bool) (map[string]any, error) {
	if len(path) == 0 {
		return nil, fmt.Errorf("empty array-of-tables path")
	}
	parent, parentKey, err := ensureTablePath(root, path[:len(path)-1], false)
	if err != nil {
		return nil, err
	}
	leaf := path[len(path)-1]
	fullKey := leaf
	if parentKey != "" {
		fullKey = parentKey + "\x00" + leaf
	}

	newTbl := make(map[string]any)
	existing, ok := parent[leaf]
	if !ok {
		parent[leaf] = []any{newTbl}
		arrayTables[fullKey] = true
		return newTbl, nil
	}
	arr, ok := existing.([]any)
	if !ok || !arrayTables[fullKey] {
		return nil, fmt.Errorf("key %q already defined and is not an array of tables", leaf)
	}
	parent[leaf] = append(arr, newTbl)
	return newTbl, nil
}

func assignPath(tbl map[string]any, path []string, val any) error {
	if len(path) == 0 {
		return fmt.Errorf("empty key path")
	}
	parent, _, err := ensureTablePath(tbl, path[:len(path)-1], true)
	if err != nil {
		return err
	}
	leaf := path[len(path)-1]
	if _, exists := parent[leaf]; exists {
		return fmt.Errorf("duplicate key %q", leaf)
	}
	parent[leaf] = val
	return nil
}

func (p *tomlParser) parseTableHeader() ([]string, bool, error) {
	if p.next() != '[' {
		return nil, false, p.errorf("expected '['")
	}
	isArray := false
	if !p.eof() && p.peek() == '[' {
		p.pos++
		isArray = true
	}
	path, err := p.parseKeyPath()
	if err != nil {
		return nil, false, err
	}
	p.skipHorizWS()
	if p.eof() || p.next() != ']' {
		return nil, false, p.errorf("expected ']' to close table header")
	}
	if isArray {
		if p.eof() || p.next() != ']' {
			return nil, false, p.errorf("expected ']]' to close array-of-tables header")
		}
	}
	if err := p.expectEOL(); err != nil {
		return nil, false, err
	}
	return path, isArray, nil
}

func (p *tomlParser) parseKeyValue() ([]string, any, error) {
	path, err := p.parseKeyPath()
	if err != nil {
		return nil, nil, err
	}
	p.skipHorizWS()
	if p.eof() || p.next() != '=' {
		return nil, nil, p.errorf("expected '=' after key %q", strings.Join(path, "."))
	}
	p.skipHorizWS()
	val, err := p.parseValue()
	if err != nil {
		return nil, nil, err
	}
	return path, val, nil
}

func (p *tomlParser) parseKeyPath() ([]string, error) {
	var path []string
	for {
		p.skipHorizWS()
		seg, err := p.parseKeySegment()
		if err != nil {
			return nil, err
		}
		path = append(path, seg)
		p.skipHorizWS()
		if !p.eof() && p.peek() == '.' {
			p.pos++
			continue
		}
		break
	}
	return path, nil
}

func (p *tomlParser) parseKeySegment() (string, error) {
	if p.eof() {
		return "", p.errorf("unexpected EOF while parsing key")
	}
	switch p.peek() {
	case '"':
		return p.parseBasicString()
	case '\'':
		return p.parseLiteralString()
	default:
		start := p.pos
		for !p.eof() && isBareKeyChar(p.peek()) {
			p.pos++
		}
		if p.pos == start {
			return "", p.errorf("invalid key character %q", p.peek())
		}
		return p.src[start:p.pos], nil
	}
}

func isBareKeyChar(b byte) bool {
	return (b >= 'a' && b <= 'z') ||
		(b >= 'A' && b <= 'Z') ||
		(b >= '0' && b <= '9') ||
		b == '_' || b == '-'
}

func (p *tomlParser) parseValue() (any, error) {
	p.skipHorizWS()
	if p.eof() {
		return nil, p.errorf("unexpected EOF while parsing value")
	}
	switch p.peek() {
	case '"':
		if strings.HasPrefix(p.src[p.pos:], `"""`) {
			return p.parseMultiLineBasicString()
		}
		return p.parseBasicString()
	case '\'':
		if strings.HasPrefix(p.src[p.pos:], "'''") {
			return p.parseMultiLineLiteralString()
		}
		return p.parseLiteralString()
	case '[':
		return p.parseArray()
	case '{':
		return p.parseInlineTable()
	case 't':
		if p.matchKeyword("true") {
			return true, nil
		}
		return nil, p.errorf("invalid value starting with 't'")
	case 'f':
		if p.matchKeyword("false") {
			return false, nil
		}
		return nil, p.errorf("invalid value starting with 'f'")
	case '+', '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		return p.parseInt()
	default:
		return nil, p.errorf("unexpected character %q while parsing value", p.peek())
	}
}

func (p *tomlParser) matchKeyword(kw string) bool {
	if !strings.HasPrefix(p.src[p.pos:], kw) {
		return false
	}
	end := p.pos + len(kw)
	if end < len(p.src) && !isValueDelim(p.src[end]) {
		return false
	}
	p.pos = end
	return true
}

func isValueDelim(b byte) bool {
	switch b {
	case ' ', '\t', '\r', '\n', '#', ',', ']', '}':
		return true
	default:
		return false
	}
}

func (p *tomlParser) parseBasicEscape(b *strings.Builder) error {
	if p.eof() {
		return p.errorf("unterminated escape sequence")
	}
	esc := p.next()
	switch esc {
	case '"':
		b.WriteByte('"')
	case '\\':
		b.WriteByte('\\')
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
		r, err := p.parseUnicodeEscape(4)
		if err != nil {
			return err
		}
		b.WriteRune(r)
	case 'U':
		r, err := p.parseUnicodeEscape(8)
		if err != nil {
			return err
		}
		b.WriteRune(r)
	default:
		return p.errorf("invalid escape sequence \\%c", esc)
	}
	return nil
}

func (p *tomlParser) parseBasicString() (string, error) {
	if p.next() != '"' {
		return "", p.errorf("expected '\"'")
	}
	var b strings.Builder
	for !p.eof() {
		c := p.next()
		if c == '"' {
			return b.String(), nil
		}
		if c == '\n' || c == '\r' {
			return "", p.errorf("unterminated basic string")
		}
		if c != '\\' {
			b.WriteByte(c)
			continue
		}
		if err := p.parseBasicEscape(&b); err != nil {
			return "", err
		}
	}
	return "", p.errorf("unterminated basic string")
}

func (p *tomlParser) parseMultiLineBasicString() (string, error) {
	if !strings.HasPrefix(p.src[p.pos:], `"""`) {
		return "", p.errorf("expected '\"\"\"'")
	}
	p.pos += 3
	// Per TOML 1.0, trim a newline immediately following the opening delimiter.
	if !p.eof() && p.peek() == '\r' {
		p.pos++
		if !p.eof() && p.peek() == '\n' {
			p.pos++
			p.line++
		}
	} else if !p.eof() && p.peek() == '\n' {
		p.pos++
		p.line++
	}

	var b strings.Builder
	for !p.eof() {
		if strings.HasPrefix(p.src[p.pos:], `"""`) {
			quotes := 0
			for p.pos+quotes < len(p.src) && p.src[p.pos+quotes] == '"' {
				quotes++
			}
			if quotes > 5 {
				return "", p.errorf("too many consecutive quotes in multi-line basic string")
			}
			for i := 0; i < quotes-3; i++ {
				b.WriteByte('"')
			}
			p.pos += quotes
			return b.String(), nil
		}
		c := p.next()
		if c == '\r' {
			if !p.eof() && p.peek() == '\n' {
				p.next()
				b.WriteByte('\n')
				continue
			}
			return "", p.errorf("bare carriage return in multi-line basic string")
		}
		if c != '\\' {
			b.WriteByte(c)
			continue
		}
		// Line-ending backslash trims trailing whitespace and subsequent whitespace/newlines.
		if p.trySkipLineEndingBackslash() {
			continue
		}
		if err := p.parseBasicEscape(&b); err != nil {
			return "", err
		}
	}
	return "", p.errorf("unterminated multi-line basic string")
}

func (p *tomlParser) trySkipLineEndingBackslash() bool {
	savePos, saveLine := p.pos, p.line
	for !p.eof() && (p.peek() == ' ' || p.peek() == '\t') {
		p.pos++
	}
	if p.eof() {
		p.pos, p.line = savePos, saveLine
		return false
	}
	if p.peek() == '\r' {
		p.pos++
		if p.eof() || p.peek() != '\n' {
			p.pos, p.line = savePos, saveLine
			return false
		}
		p.pos++
		p.line++
	} else if p.peek() == '\n' {
		p.pos++
		p.line++
	} else {
		p.pos, p.line = savePos, saveLine
		return false
	}
	for !p.eof() {
		switch p.peek() {
		case ' ', '\t', '\r':
			p.pos++
		case '\n':
			p.pos++
			p.line++
		default:
			return true
		}
	}
	return true
}

func (p *tomlParser) parseUnicodeEscape(n int) (rune, error) {
	if p.pos+n > len(p.src) {
		return 0, p.errorf("incomplete unicode escape")
	}
	hexStr := p.src[p.pos : p.pos+n]
	p.pos += n
	v, err := strconv.ParseUint(hexStr, 16, 32)
	if err != nil {
		return 0, p.errorf("invalid unicode escape %q", hexStr)
	}
	r := rune(v)
	if !utf8.ValidRune(r) {
		return 0, p.errorf("invalid unicode scalar value U+%X", v)
	}
	return r, nil
}

func (p *tomlParser) parseLiteralString() (string, error) {
	if p.next() != '\'' {
		return "", p.errorf("expected '\\''")
	}
	start := p.pos
	for !p.eof() {
		c := p.next()
		if c == '\'' {
			return p.src[start : p.pos-1], nil
		}
		if c == '\n' || c == '\r' {
			return "", p.errorf("unterminated literal string")
		}
	}
	return "", p.errorf("unterminated literal string")
}

func (p *tomlParser) parseMultiLineLiteralString() (string, error) {
	if !strings.HasPrefix(p.src[p.pos:], "'''") {
		return "", p.errorf("expected \"'''\"")
	}
	p.pos += 3
	// Per TOML 1.0, trim a newline immediately following the opening delimiter.
	if !p.eof() && p.peek() == '\r' {
		p.pos++
		if !p.eof() && p.peek() == '\n' {
			p.pos++
			p.line++
		}
	} else if !p.eof() && p.peek() == '\n' {
		p.pos++
		p.line++
	}

	var b strings.Builder
	for !p.eof() {
		if strings.HasPrefix(p.src[p.pos:], "'''") {
			quotes := 0
			for p.pos+quotes < len(p.src) && p.src[p.pos+quotes] == '\'' {
				quotes++
			}
			if quotes > 5 {
				return "", p.errorf("too many consecutive quotes in multi-line literal string")
			}
			for i := 0; i < quotes-3; i++ {
				b.WriteByte('\'')
			}
			p.pos += quotes
			return b.String(), nil
		}
		c := p.next()
		if c == '\r' {
			if !p.eof() && p.peek() == '\n' {
				p.next()
				b.WriteByte('\n')
				continue
			}
			return "", p.errorf("bare carriage return in multi-line literal string")
		}
		b.WriteByte(c)
	}
	return "", p.errorf("unterminated multi-line literal string")
}

func (p *tomlParser) parseInt() (int64, error) {
	start := p.pos
	if p.peek() == '+' || p.peek() == '-' {
		p.pos++
	}
	for !p.eof() && !isValueDelim(p.peek()) {
		c := p.peek()
		if (c >= '0' && c <= '9') || c == '_' {
			p.pos++
			continue
		}
		return 0, p.errorf("invalid character %q in integer", c)
	}
	raw := p.src[start:p.pos]
	if raw == "" || raw == "+" || raw == "-" {
		return 0, p.errorf("invalid integer %q", raw)
	}
	if strings.HasPrefix(raw, "_") || strings.HasSuffix(raw, "_") ||
		strings.HasPrefix(raw, "+_") || strings.HasPrefix(raw, "-_") ||
		strings.Contains(raw, "__") {
		return 0, p.errorf("invalid underscore placement in integer %q", raw)
	}
	cleaned := strings.ReplaceAll(raw, "_", "")
	val, err := strconv.ParseInt(cleaned, 10, 64)
	if err != nil {
		return 0, p.errorf("invalid integer %q: %v", raw, err)
	}
	return val, nil
}

func (p *tomlParser) parseArray() ([]any, error) {
	if p.next() != '[' {
		return nil, p.errorf("expected '['")
	}
	elems := make([]any, 0)
	for {
		p.skipWSAndComments()
		if p.eof() {
			return nil, p.errorf("unterminated array")
		}
		if p.peek() == ']' {
			p.pos++
			return elems, nil
		}
		val, err := p.parseValue()
		if err != nil {
			return nil, err
		}
		elems = append(elems, val)
		p.skipWSAndComments()
		if p.eof() {
			return nil, p.errorf("unterminated array")
		}
		switch p.peek() {
		case ',':
			p.pos++
		case ']':
			p.pos++
			return elems, nil
		default:
			return nil, p.errorf("expected ',' or ']' in array, got %q", p.peek())
		}
	}
}

func (p *tomlParser) parseInlineTable() (map[string]any, error) {
	if p.next() != '{' {
		return nil, p.errorf("expected '{'")
	}
	tbl := make(map[string]any)
	p.skipHorizWS()
	if !p.eof() && p.peek() == '}' {
		p.pos++
		return tbl, nil
	}
	for {
		p.skipHorizWS()
		if p.eof() {
			return nil, p.errorf("unterminated inline table")
		}
		path, val, err := p.parseKeyValue()
		if err != nil {
			return nil, err
		}
		if err := assignPath(tbl, path, val); err != nil {
			return nil, p.errorf("%v", err)
		}
		p.skipHorizWS()
		if p.eof() {
			return nil, p.errorf("unterminated inline table")
		}
		switch p.peek() {
		case ',':
			p.pos++
		case '}':
			p.pos++
			return tbl, nil
		default:
			return nil, p.errorf("expected ',' or '}' in inline table, got %q", p.peek())
		}
	}
}
