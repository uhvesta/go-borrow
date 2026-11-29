package borrowck

import (
	"fmt"
	"go/token"
	"os"
	"sort"
	"strconv"
	"strings"
)

// Stable diagnostic error codes emitted by the borrow checker.
const (
	ErrUseAfterMove          = "E001"
	ErrDoubleMove            = "E002"
	ErrBorrowConflict        = "E003"
	ErrMutateWhileBorrowed   = "E004"
	ErrReadWhileMutBorrowed  = "E005"
	ErrMoveWhileBorrowed     = "E006"
	ErrDanglingBorrow        = "E007"
	ErrMustDropLeak          = "E008"
	ErrGoroutineBorrowEscape = "E009"
	ErrShallowCopyAlias      = "E010"
	ErrRawPointerEscape      = "E011"
	ErrForbiddenUnsafe          = "E012"
	ErrForbiddenRawPointer      = "E013"
	ErrUnannotatedImport        = "E014"
	ErrForbiddenInlineDirective = "E015"
	ErrInvalidSchemaEntry       = "E016"
)

// Options configures borrow checker behavior.
type Options struct {
	// StrictDrops enables E008 diagnostics for MustDrop locals that exit scope
	// without being dropped, moved, returned, or deferred.
	StrictDrops bool
}

// Note provides secondary source-location context for a Diagnostic.
type Note struct {
	Pos     token.Pos
	Message string
}

// Diagnostic represents a single ownership or borrow checking error or warning.
type Diagnostic struct {
	Code     string
	Severity string // "error" or "warning"
	Pos      token.Pos
	FuncName string
	Message  string
	Notes    []Note
}

// Format renders the diagnostic as a crisp multi-line message with file:line:col
// positions and indented notes.
func (d Diagnostic) Format(fset *token.FileSet) string {
	sev := d.Severity
	if sev == "" {
		sev = "error"
	}

	var b strings.Builder
	if posStr := formatPos(fset, d.Pos); posStr != "" {
		b.WriteString(posStr)
		b.WriteString(": ")
	}
	fmt.Fprintf(&b, "%s[%s]: %s", sev, d.Code, d.Message)

	for _, n := range d.Notes {
		b.WriteString("\n  note: ")
		if posStr := formatPos(fset, n.Pos); posStr != "" {
			b.WriteString(posStr)
			b.WriteString(": ")
		}
		b.WriteString(n.Message)
	}
	return b.String()
}

func formatPos(fset *token.FileSet, pos token.Pos) string {
	if fset == nil || !pos.IsValid() {
		return ""
	}
	p := fset.Position(pos)
	if !p.IsValid() {
		return ""
	}
	return fmt.Sprintf("%s:%d:%d", p.Filename, p.Line, p.Column)
}

// FormatRust renders the diagnostic in rustc-style multi-line format with
// inline source snippets, aligned `^` primary carets, `-` secondary note
// underlines, and `...` gap elision. If the source file cannot be read from
// disk, it falls back to the compact Format output.
func (d Diagnostic) FormatRust(fset *token.FileSet) string {
	return d.FormatRustWithSource(fset, os.ReadFile)
}

// FormatRustWithSource renders the diagnostic in rustc-style inline format
// using readFile to load source files.
func (d Diagnostic) FormatRustWithSource(fset *token.FileSet, readFile func(string) ([]byte, error)) string {
	if fset == nil || !d.Pos.IsValid() || readFile == nil {
		return d.Format(fset)
	}
	primaryPos := fset.Position(d.Pos)
	if !primaryPos.IsValid() || primaryPos.Filename == "" {
		return d.Format(fset)
	}
	src, err := readFile(primaryPos.Filename)
	if err != nil {
		return d.Format(fset)
	}
	lines := strings.Split(strings.ReplaceAll(string(src), "\r\n", "\n"), "\n")
	if primaryPos.Line < 1 || primaryPos.Line > len(lines) {
		return d.Format(fset)
	}

	sev := d.Severity
	if sev == "" {
		sev = "error"
	}

	type inlineSpan struct {
		line      int
		col       int
		primary   bool
		message   string
		origOrder int
	}

	spans := []inlineSpan{{
		line:      primaryPos.Line,
		col:       primaryPos.Column,
		primary:   true,
		message:   d.Message,
		origOrder: 0,
	}}
	var trailingNotes []string

	for i, n := range d.Notes {
		if n.Pos.IsValid() {
			np := fset.Position(n.Pos)
			if np.IsValid() && np.Filename == primaryPos.Filename && np.Line >= 1 && np.Line <= len(lines) {
				spans = append(spans, inlineSpan{
					line:      np.Line,
					col:       np.Column,
					primary:   false,
					message:   n.Message,
					origOrder: i + 1,
				})
				continue
			}
			if np.IsValid() {
				trailingNotes = append(trailingNotes, fmt.Sprintf("%s:%d:%d: %s", np.Filename, np.Line, np.Column, n.Message))
				continue
			}
		}
		trailingNotes = append(trailingNotes, n.Message)
	}

	sort.Slice(spans, func(i, j int) bool {
		if spans[i].line != spans[j].line {
			return spans[i].line < spans[j].line
		}
		if spans[i].col != spans[j].col {
			return spans[i].col < spans[j].col
		}
		if spans[i].primary != spans[j].primary {
			return spans[i].primary
		}
		return spans[i].origOrder < spans[j].origOrder
	})

	maxLine := spans[len(spans)-1].line
	gutterWidth := len(strconv.Itoa(maxLine))
	if gutterWidth < 1 {
		gutterWidth = 1
	}
	blankGutter := strings.Repeat(" ", gutterWidth)

	var b strings.Builder
	fmt.Fprintf(&b, "%s[%s]: %s\n", sev, d.Code, d.Message)
	fmt.Fprintf(&b, "%s--> %s:%d:%d\n", blankGutter, primaryPos.Filename, primaryPos.Line, primaryPos.Column)
	fmt.Fprintf(&b, "%s |\n", blankGutter)

	prevLine := 0
	for i := 0; i < len(spans); {
		curLine := spans[i].line
		if prevLine > 0 && curLine > prevLine+1 {
			fmt.Fprintf(&b, "...\n")
		}
		rawLine := lines[curLine-1]
		displayLine := expandTabs(rawLine, 4)
		fmt.Fprintf(&b, "%*d | %s\n", gutterWidth, curLine, displayLine)

		// Emit an annotation underline row for each span on this source line.
		for i < len(spans) && spans[i].line == curLine {
			sp := spans[i]
			visCol := visualColumn(rawLine, sp.col, 4)
			spanLen := inferSpanLen(rawLine, sp.col)
			marker := "-"
			if sp.primary {
				marker = "^"
			}
			fmt.Fprintf(&b, "%s | %s%s %s\n", blankGutter, strings.Repeat(" ", visCol), strings.Repeat(marker, spanLen), sp.message)
			i++
		}
		prevLine = curLine
	}

	fmt.Fprintf(&b, "%s |", blankGutter)
	for _, tn := range trailingNotes {
		fmt.Fprintf(&b, "\n%s = note: %s", blankGutter, tn)
	}
	return b.String()
}

func expandTabs(s string, tabWidth int) string {
	var b strings.Builder
	col := 0
	for _, r := range s {
		if r == '\t' {
			spaces := tabWidth - (col % tabWidth)
			b.WriteString(strings.Repeat(" ", spaces))
			col += spaces
		} else {
			b.WriteRune(r)
			col++
		}
	}
	return b.String()
}

// visualColumn converts a 1-based byte column in rawLine into a 0-based display
// column after expanding tabs to tabWidth-aligned stops.
func visualColumn(rawLine string, byteCol, tabWidth int) int {
	if byteCol <= 1 {
		return 0
	}
	limit := byteCol - 1
	if limit > len(rawLine) {
		limit = len(rawLine)
	}
	col := 0
	for i, r := range rawLine {
		if i >= limit {
			break
		}
		if r == '\t' {
			col += tabWidth - (col % tabWidth)
		} else {
			col++
		}
	}
	return col
}

// inferSpanLen estimates the visual length of the Go expression/token starting
// at 1-based byteCol on rawLine (e.g. `x.Set(2)`, `x.Borrow()`, `*n`, `f`).
func inferSpanLen(rawLine string, byteCol int) int {
	if byteCol < 1 || byteCol > len(rawLine) {
		return 1
	}
	rest := rawLine[byteCol-1:]
	depth := 0
	inQuote := byte(0)
	escaped := false
	end := 0
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		if inQuote != 0 {
			end = i + 1
			if escaped {
				escaped = false
				continue
			}
			if c == '\\' && inQuote != '`' {
				escaped = true
				continue
			}
			if c == inQuote {
				inQuote = 0
			}
			continue
		}
		switch c {
		case '"', '\'', '`':
			inQuote = c
			end = i + 1
		case '(', '[', '{':
			depth++
			end = i + 1
		case ')', ']', '}':
			if depth == 0 {
				goto done
			}
			depth--
			end = i + 1
		case ' ', '\t', ';', ',':
			if depth == 0 {
				goto done
			}
			end = i + 1
		default:
			end = i + 1
		}
	}
done:
	if end <= 0 {
		return 1
	}
	return len([]rune(rest[:end]))
}
