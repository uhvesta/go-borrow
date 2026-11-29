package borrowck

import (
	"fmt"
	"go/token"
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
