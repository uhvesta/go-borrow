package borrowck

import (
	"sort"

	"github.com/uhvesta/go-borrow/ir"
)

// CheckFunction runs all borrow-checking passes (liveness, move/drop, and
// origin/loan conflict analysis) on fn and returns diagnostics sorted
// deterministically by source position and error code.
func CheckFunction(fn *ir.Function, opts Options) []Diagnostic {
	if fn == nil || len(fn.Blocks) == 0 {
		return nil
	}

	fn.BuildPredecessors()

	live := computeLiveness(fn)
	moveDiags := checkMoves(fn, opts)
	loanDiags := checkLoans(fn, live)

	diags := make([]Diagnostic, 0, len(moveDiags)+len(loanDiags))
	diags = append(diags, moveDiags...)
	diags = append(diags, loanDiags...)

	sort.SliceStable(diags, func(i, j int) bool {
		if diags[i].Pos != diags[j].Pos {
			return diags[i].Pos < diags[j].Pos
		}
		if diags[i].Code != diags[j].Code {
			return diags[i].Code < diags[j].Code
		}
		return diags[i].Message < diags[j].Message
	})

	return diags
}
