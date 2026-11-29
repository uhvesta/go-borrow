package borrowck

import (
	"go/token"
	"os"
	"strings"
	"testing"

	"github.com/uhvesta/go-borrow/ir"
)

// helper creates a token.FileSet with a synthetic file so every line has a valid token.Pos.
func newTestEnv(name string) (*token.FileSet, *token.File, *ir.Function) {
	fset := token.NewFileSet()
	// Create a 100-line dummy file (each line 20 bytes).
	content := strings.Repeat("1234567890123456789\n", 100)
	file := fset.AddFile("test.go", fset.Base(), len(content))
	lines := make([]int, 100)
	for i := range lines {
		lines[i] = i * 20
	}
	file.SetLines(lines)
	fn := ir.NewFunction(name, file.Pos(0), fset)
	return fset, file, fn
}

func linePos(file *token.File, line int) token.Pos {
	return file.LineStart(line)
}

func assertDiagCodes(t *testing.T, diags []Diagnostic, fset *token.FileSet, want ...string) {
	t.Helper()
	if len(diags) != len(want) {
		var formatted []string
		for _, d := range diags {
			formatted = append(formatted, d.Format(fset))
		}
		t.Fatalf("got %d diagnostics, want %d (%v):\n%s", len(diags), len(want), want, strings.Join(formatted, "\n"))
	}
	for i, w := range want {
		if diags[i].Code != w {
			t.Errorf("diag[%d]: got code %s, want %s\n%s", i, diags[i].Code, w, diags[i].Format(fset))
		}
	}
}

func TestValidNLLBorrowEndsBeforeMutation(t *testing.T) {
	fset, file, fn := newTestEnv("validNLL")

	x := fn.NewLocal(ir.Local{Name: "x", Kind: ir.KindOwned, Pos: linePos(file, 2)})
	r := fn.NewLocal(ir.Local{Name: "r", Kind: ir.KindRef, Pos: linePos(file, 3)})

	loanID := fn.AddLoan(ir.Loan{
		Kind:     ir.BorrowShared,
		Borrowed: ir.LocalPlace(x),
		Target:   r,
		Point:    ir.Point{Block: 0, StmtIdx: 1},
		Pos:      linePos(file, 3),
	})

	b := fn.Blocks[0]
	b.Stmts = []ir.Stmt{
		&ir.StmtInit{Target: ir.LocalPlace(x), Pos: linePos(file, 2)},
		&ir.StmtBorrow{LoanID: loanID, Target: r, Borrowed: ir.LocalPlace(x), Kind: ir.BorrowShared, Pos: linePos(file, 3)},
		&ir.StmtRead{Place: ir.LocalPlace(r), Pos: linePos(file, 4)}, // last use of r
		&ir.StmtWrite{Place: ir.LocalPlace(x), Pos: linePos(file, 5)}, // r is dead here -> valid NLL!
	}
	b.Term = &ir.TermReturn{}

	diags := CheckFunction(fn, Options{})
	assertDiagCodes(t, diags, fset)
}

func TestDisjointStructFieldMutableBorrowsValid(t *testing.T) {
	fset, file, fn := newTestEnv("disjointFields")

	s := fn.NewLocal(ir.Local{Name: "s", Kind: ir.KindOwned, Pos: linePos(file, 2)})
	ra := fn.NewLocal(ir.Local{Name: "ra", Kind: ir.KindMut, Pos: linePos(file, 3)})
	rb := fn.NewLocal(ir.Local{Name: "rb", Kind: ir.KindMut, Pos: linePos(file, 4)})

	sA := ir.LocalPlace(s).WithField("A")
	sB := ir.LocalPlace(s).WithField("B")

	l1 := fn.AddLoan(ir.Loan{Kind: ir.BorrowMut, Borrowed: sA, Target: ra, Pos: linePos(file, 3)})
	l2 := fn.AddLoan(ir.Loan{Kind: ir.BorrowMut, Borrowed: sB, Target: rb, Pos: linePos(file, 4)})

	b := fn.Blocks[0]
	b.Stmts = []ir.Stmt{
		&ir.StmtInit{Target: ir.LocalPlace(s), Pos: linePos(file, 2)},
		&ir.StmtBorrow{LoanID: l1, Target: ra, Borrowed: sA, Kind: ir.BorrowMut, Pos: linePos(file, 3)},
		&ir.StmtBorrow{LoanID: l2, Target: rb, Borrowed: sB, Kind: ir.BorrowMut, Pos: linePos(file, 4)},
		&ir.StmtWrite{Place: ir.LocalPlace(ra), Pos: linePos(file, 5)},
		&ir.StmtWrite{Place: ir.LocalPlace(rb), Pos: linePos(file, 6)},
	}
	b.Term = &ir.TermReturn{}

	diags := CheckFunction(fn, Options{})
	assertDiagCodes(t, diags, fset)
}

func TestConflictingStructFieldBorrowE003(t *testing.T) {
	fset, file, fn := newTestEnv("conflictingFields")

	s := fn.NewLocal(ir.Local{Name: "s", Kind: ir.KindOwned, Pos: linePos(file, 2)})
	rs := fn.NewLocal(ir.Local{Name: "rs", Kind: ir.KindRef, Pos: linePos(file, 3)})
	ra := fn.NewLocal(ir.Local{Name: "ra", Kind: ir.KindMut, Pos: linePos(file, 4)})

	sA := ir.LocalPlace(s).WithField("A")

	l1 := fn.AddLoan(ir.Loan{Kind: ir.BorrowShared, Borrowed: ir.LocalPlace(s), Target: rs, Pos: linePos(file, 3)})
	l2 := fn.AddLoan(ir.Loan{Kind: ir.BorrowMut, Borrowed: sA, Target: ra, Pos: linePos(file, 4)})

	b := fn.Blocks[0]
	b.Stmts = []ir.Stmt{
		&ir.StmtInit{Target: ir.LocalPlace(s), Pos: linePos(file, 2)},
		&ir.StmtBorrow{LoanID: l1, Target: rs, Borrowed: ir.LocalPlace(s), Kind: ir.BorrowShared, Pos: linePos(file, 3)},
		&ir.StmtBorrow{LoanID: l2, Target: ra, Borrowed: sA, Kind: ir.BorrowMut, Pos: linePos(file, 4)},
		&ir.StmtRead{Place: ir.LocalPlace(rs), Pos: linePos(file, 5)},
		&ir.StmtWrite{Place: ir.LocalPlace(ra), Pos: linePos(file, 6)},
	}
	b.Term = &ir.TermReturn{}

	diags := CheckFunction(fn, Options{})
	assertDiagCodes(t, diags, fset, ErrBorrowConflict)
	if len(diags[0].Notes) != 2 {
		t.Fatalf("expected 2 notes (created + later used), got %d: %s", len(diags[0].Notes), diags[0].Format(fset))
	}
}

func TestUseAfterMoveE001AndDoubleMoveE002(t *testing.T) {
	fset, file, fn := newTestEnv("moveErrors")

	x := fn.NewLocal(ir.Local{Name: "x", Kind: ir.KindOwned, Pos: linePos(file, 2)})
	y := fn.NewLocal(ir.Local{Name: "y", Kind: ir.KindOwned, Pos: linePos(file, 3)})
	z := fn.NewLocal(ir.Local{Name: "z", Kind: ir.KindOwned, Pos: linePos(file, 5)})

	b := fn.Blocks[0]
	b.Stmts = []ir.Stmt{
		&ir.StmtInit{Target: ir.LocalPlace(x), Pos: linePos(file, 2)},
		&ir.StmtAssign{Target: ir.LocalPlace(y), Source: ir.LocalPlace(x), IsMove: true, Pos: linePos(file, 3)},
		&ir.StmtRead{Place: ir.LocalPlace(x), Pos: linePos(file, 4)},                                           // E001
		&ir.StmtAssign{Target: ir.LocalPlace(z), Source: ir.LocalPlace(x), IsMove: true, Pos: linePos(file, 5)}, // E002
		&ir.StmtRead{Place: ir.LocalPlace(y), Pos: linePos(file, 6)},
		&ir.StmtRead{Place: ir.LocalPlace(z), Pos: linePos(file, 7)},
	}
	b.Term = &ir.TermReturn{}

	diags := CheckFunction(fn, Options{})
	assertDiagCodes(t, diags, fset, ErrUseAfterMove, ErrDoubleMove)
}

func TestConditionalMoveMaybeMovedE001(t *testing.T) {
	fset, file, fn := newTestEnv("condMove")

	x := fn.NewLocal(ir.Local{Name: "x", Kind: ir.KindOwned, Pos: linePos(file, 2)})

	entry := fn.Blocks[0]
	thenID := fn.NewBlock("then")
	elseID := fn.NewBlock("else")
	mergeID := fn.NewBlock("merge")

	entry.Stmts = []ir.Stmt{
		&ir.StmtInit{Target: ir.LocalPlace(x), Pos: linePos(file, 2)},
	}
	entry.Term = &ir.TermBranch{True: thenID, False: elseID}

	fn.Blocks[thenID].Stmts = []ir.Stmt{
		&ir.StmtMove{Place: ir.LocalPlace(x), Reason: "moved into consumer", Pos: linePos(file, 4)},
	}
	fn.Blocks[thenID].Term = &ir.TermGoto{Target: mergeID}

	fn.Blocks[elseID].Term = &ir.TermGoto{Target: mergeID}

	fn.Blocks[mergeID].Stmts = []ir.Stmt{
		&ir.StmtRead{Place: ir.LocalPlace(x), Pos: linePos(file, 8)}, // E001 (maybe-moved)
	}
	fn.Blocks[mergeID].Term = &ir.TermReturn{}

	diags := CheckFunction(fn, Options{})
	assertDiagCodes(t, diags, fset, ErrUseAfterMove)
	if len(diags[0].Notes) == 0 || !strings.Contains(diags[0].Notes[0].Message, "possibly") {
		t.Errorf("expected 'possibly' note for conditional move, got: %s", diags[0].Format(fset))
	}
}

func TestReInitAfterMoveValid(t *testing.T) {
	fset, file, fn := newTestEnv("reinitAfterMove")

	x := fn.NewLocal(ir.Local{Name: "x", Kind: ir.KindOwned, Pos: linePos(file, 2)})

	b := fn.Blocks[0]
	b.Stmts = []ir.Stmt{
		&ir.StmtInit{Target: ir.LocalPlace(x), Pos: linePos(file, 2)},
		&ir.StmtMove{Place: ir.LocalPlace(x), Pos: linePos(file, 3)},
		&ir.StmtInit{Target: ir.LocalPlace(x), Pos: linePos(file, 4)}, // re-initialized
		&ir.StmtRead{Place: ir.LocalPlace(x), Pos: linePos(file, 5)},  // valid!
	}
	b.Term = &ir.TermReturn{}

	diags := CheckFunction(fn, Options{})
	assertDiagCodes(t, diags, fset)
}

func TestBorrowConflictsE003ToE006(t *testing.T) {
	t.Run("two_mutable_borrows_E003", func(t *testing.T) {
		fset, file, fn := newTestEnv("twoMut")
		x := fn.NewLocal(ir.Local{Name: "x", Kind: ir.KindOwned, Pos: linePos(file, 2)})
		m1 := fn.NewLocal(ir.Local{Name: "m1", Kind: ir.KindMut, Pos: linePos(file, 3)})
		m2 := fn.NewLocal(ir.Local{Name: "m2", Kind: ir.KindMut, Pos: linePos(file, 4)})
		l1 := fn.AddLoan(ir.Loan{Kind: ir.BorrowMut, Borrowed: ir.LocalPlace(x), Target: m1, Pos: linePos(file, 3)})
		l2 := fn.AddLoan(ir.Loan{Kind: ir.BorrowMut, Borrowed: ir.LocalPlace(x), Target: m2, Pos: linePos(file, 4)})

		fn.Blocks[0].Stmts = []ir.Stmt{
			&ir.StmtInit{Target: ir.LocalPlace(x), Pos: linePos(file, 2)},
			&ir.StmtBorrow{LoanID: l1, Target: m1, Borrowed: ir.LocalPlace(x), Kind: ir.BorrowMut, Pos: linePos(file, 3)},
			&ir.StmtBorrow{LoanID: l2, Target: m2, Borrowed: ir.LocalPlace(x), Kind: ir.BorrowMut, Pos: linePos(file, 4)},
			&ir.StmtWrite{Place: ir.LocalPlace(m1), Pos: linePos(file, 5)},
			&ir.StmtWrite{Place: ir.LocalPlace(m2), Pos: linePos(file, 6)},
		}
		fn.Blocks[0].Term = &ir.TermReturn{}

		assertDiagCodes(t, CheckFunction(fn, Options{}), fset, ErrBorrowConflict)
	})

	t.Run("shared_then_mut_and_mut_then_shared_E003", func(t *testing.T) {
		fset, file, fn := newTestEnv("mutThenShared")
		x := fn.NewLocal(ir.Local{Name: "x", Kind: ir.KindOwned, Pos: linePos(file, 2)})
		m := fn.NewLocal(ir.Local{Name: "m", Kind: ir.KindMut, Pos: linePos(file, 3)})
		r := fn.NewLocal(ir.Local{Name: "r", Kind: ir.KindRef, Pos: linePos(file, 4)})
		l1 := fn.AddLoan(ir.Loan{Kind: ir.BorrowMut, Borrowed: ir.LocalPlace(x), Target: m, Pos: linePos(file, 3)})
		l2 := fn.AddLoan(ir.Loan{Kind: ir.BorrowShared, Borrowed: ir.LocalPlace(x), Target: r, Pos: linePos(file, 4)})

		fn.Blocks[0].Stmts = []ir.Stmt{
			&ir.StmtInit{Target: ir.LocalPlace(x), Pos: linePos(file, 2)},
			&ir.StmtBorrow{LoanID: l1, Target: m, Borrowed: ir.LocalPlace(x), Kind: ir.BorrowMut, Pos: linePos(file, 3)},
			&ir.StmtBorrow{LoanID: l2, Target: r, Borrowed: ir.LocalPlace(x), Kind: ir.BorrowShared, Pos: linePos(file, 4)},
			&ir.StmtWrite{Place: ir.LocalPlace(m), Pos: linePos(file, 5)},
			&ir.StmtRead{Place: ir.LocalPlace(r), Pos: linePos(file, 6)},
		}
		fn.Blocks[0].Term = &ir.TermReturn{}

		assertDiagCodes(t, CheckFunction(fn, Options{}), fset, ErrBorrowConflict)
	})

	t.Run("mutate_while_borrowed_E004", func(t *testing.T) {
		fset, file, fn := newTestEnv("mutateWhileBorrowed")
		x := fn.NewLocal(ir.Local{Name: "x", Kind: ir.KindOwned, Pos: linePos(file, 2)})
		r := fn.NewLocal(ir.Local{Name: "r", Kind: ir.KindRef, Pos: linePos(file, 3)})
		l1 := fn.AddLoan(ir.Loan{Kind: ir.BorrowShared, Borrowed: ir.LocalPlace(x), Target: r, Pos: linePos(file, 3)})

		fn.Blocks[0].Stmts = []ir.Stmt{
			&ir.StmtInit{Target: ir.LocalPlace(x), Pos: linePos(file, 2)},
			&ir.StmtBorrow{LoanID: l1, Target: r, Borrowed: ir.LocalPlace(x), Kind: ir.BorrowShared, Pos: linePos(file, 3)},
			&ir.StmtWrite{Place: ir.LocalPlace(x), Pos: linePos(file, 4)}, // E004
			&ir.StmtRead{Place: ir.LocalPlace(r), Pos: linePos(file, 5)},
		}
		fn.Blocks[0].Term = &ir.TermReturn{}

		assertDiagCodes(t, CheckFunction(fn, Options{}), fset, ErrMutateWhileBorrowed)
	})

	t.Run("read_while_mut_borrowed_E005", func(t *testing.T) {
		fset, file, fn := newTestEnv("readWhileMutBorrowed")
		x := fn.NewLocal(ir.Local{Name: "x", Kind: ir.KindOwned, Pos: linePos(file, 2)})
		m := fn.NewLocal(ir.Local{Name: "m", Kind: ir.KindMut, Pos: linePos(file, 3)})
		l1 := fn.AddLoan(ir.Loan{Kind: ir.BorrowMut, Borrowed: ir.LocalPlace(x), Target: m, Pos: linePos(file, 3)})

		fn.Blocks[0].Stmts = []ir.Stmt{
			&ir.StmtInit{Target: ir.LocalPlace(x), Pos: linePos(file, 2)},
			&ir.StmtBorrow{LoanID: l1, Target: m, Borrowed: ir.LocalPlace(x), Kind: ir.BorrowMut, Pos: linePos(file, 3)},
			&ir.StmtRead{Place: ir.LocalPlace(x), Pos: linePos(file, 4)}, // E005
			&ir.StmtWrite{Place: ir.LocalPlace(m), Pos: linePos(file, 5)},
		}
		fn.Blocks[0].Term = &ir.TermReturn{}

		assertDiagCodes(t, CheckFunction(fn, Options{}), fset, ErrReadWhileMutBorrowed)
	})

	t.Run("move_while_borrowed_E006", func(t *testing.T) {
		fset, file, fn := newTestEnv("moveWhileBorrowed")
		x := fn.NewLocal(ir.Local{Name: "x", Kind: ir.KindOwned, Pos: linePos(file, 2)})
		r := fn.NewLocal(ir.Local{Name: "r", Kind: ir.KindRef, Pos: linePos(file, 3)})
		l1 := fn.AddLoan(ir.Loan{Kind: ir.BorrowShared, Borrowed: ir.LocalPlace(x), Target: r, Pos: linePos(file, 3)})

		fn.Blocks[0].Stmts = []ir.Stmt{
			&ir.StmtInit{Target: ir.LocalPlace(x), Pos: linePos(file, 2)},
			&ir.StmtBorrow{LoanID: l1, Target: r, Borrowed: ir.LocalPlace(x), Kind: ir.BorrowShared, Pos: linePos(file, 3)},
			&ir.StmtMove{Place: ir.LocalPlace(x), Pos: linePos(file, 4)}, // E006
			&ir.StmtRead{Place: ir.LocalPlace(r), Pos: linePos(file, 5)},
		}
		fn.Blocks[0].Term = &ir.TermReturn{}

		assertDiagCodes(t, CheckFunction(fn, Options{}), fset, ErrMoveWhileBorrowed)
	})
}

func TestTransitiveReborrowConflict(t *testing.T) {
	fset, file, fn := newTestEnv("transitiveReborrow")

	x := fn.NewLocal(ir.Local{Name: "x", Kind: ir.KindOwned, Pos: linePos(file, 2)})
	r1 := fn.NewLocal(ir.Local{Name: "r1", Kind: ir.KindRef, Pos: linePos(file, 3)})
	r2 := fn.NewLocal(ir.Local{Name: "r2", Kind: ir.KindRef, Pos: linePos(file, 4)})

	l1 := fn.AddLoan(ir.Loan{Kind: ir.BorrowShared, Borrowed: ir.LocalPlace(x), Target: r1, Pos: linePos(file, 3)})
	l2 := fn.AddLoan(ir.Loan{Kind: ir.BorrowShared, Borrowed: ir.LocalPlace(r1), Target: r2, Pos: linePos(file, 4)})

	fn.Blocks[0].Stmts = []ir.Stmt{
		&ir.StmtInit{Target: ir.LocalPlace(x), Pos: linePos(file, 2)},
		&ir.StmtBorrow{LoanID: l1, Target: r1, Borrowed: ir.LocalPlace(x), Kind: ir.BorrowShared, Pos: linePos(file, 3)},
		&ir.StmtReborrow{LoanID: l2, Target: r2, Source: r1, Kind: ir.BorrowShared, Pos: linePos(file, 4)},
		// r1 is never used again, but r2 is still live and transitively holds l1!
		&ir.StmtWrite{Place: ir.LocalPlace(x), Pos: linePos(file, 5)}, // E004
		&ir.StmtRead{Place: ir.LocalPlace(r2), Pos: linePos(file, 6)},
	}
	fn.Blocks[0].Term = &ir.TermReturn{}

	diags := CheckFunction(fn, Options{})
	assertDiagCodes(t, diags, fset, ErrMutateWhileBorrowed)
}

func TestDanglingBorrowOnReturnE007(t *testing.T) {
	t.Run("return_borrow_of_local_E007", func(t *testing.T) {
		fset, file, fn := newTestEnv("danglingLocal")
		x := fn.NewLocal(ir.Local{Name: "x", Kind: ir.KindOwned, IsParam: false, Pos: linePos(file, 2)})
		r := fn.NewLocal(ir.Local{Name: "r", Kind: ir.KindRef, Pos: linePos(file, 3)})
		l1 := fn.AddLoan(ir.Loan{Kind: ir.BorrowShared, Borrowed: ir.LocalPlace(x), Target: r, Pos: linePos(file, 3)})

		fn.Blocks[0].Stmts = []ir.Stmt{
			&ir.StmtInit{Target: ir.LocalPlace(x), Pos: linePos(file, 2)},
			&ir.StmtBorrow{LoanID: l1, Target: r, Borrowed: ir.LocalPlace(x), Kind: ir.BorrowShared, Pos: linePos(file, 3)},
			&ir.StmtReturn{Values: []ir.Place{ir.LocalPlace(r)}, Pos: linePos(file, 4)}, // E007
		}
		fn.Blocks[0].Term = &ir.TermReturn{}

		assertDiagCodes(t, CheckFunction(fn, Options{}), fset, ErrDanglingBorrow)
	})

	t.Run("return_borrow_of_param_valid", func(t *testing.T) {
		fset, file, fn := newTestEnv("validParamBorrow")
		p := fn.NewLocal(ir.Local{Name: "p", Kind: ir.KindOwned, IsParam: true, Pos: linePos(file, 1)})
		r1 := fn.NewLocal(ir.Local{Name: "r1", Kind: ir.KindRef, Pos: linePos(file, 2)})
		r2 := fn.NewLocal(ir.Local{Name: "r2", Kind: ir.KindRef, Pos: linePos(file, 3)})
		l1 := fn.AddLoan(ir.Loan{Kind: ir.BorrowShared, Borrowed: ir.LocalPlace(p), Target: r1, Pos: linePos(file, 2)})
		l2 := fn.AddLoan(ir.Loan{Kind: ir.BorrowShared, Borrowed: ir.LocalPlace(r1), Target: r2, Pos: linePos(file, 3)})

		fn.Blocks[0].Stmts = []ir.Stmt{
			&ir.StmtBorrow{LoanID: l1, Target: r1, Borrowed: ir.LocalPlace(p), Kind: ir.BorrowShared, Pos: linePos(file, 2)},
			&ir.StmtReborrow{LoanID: l2, Target: r2, Source: r1, Kind: ir.BorrowShared, Pos: linePos(file, 3)},
			&ir.StmtReturn{Values: []ir.Place{ir.LocalPlace(r2)}, Pos: linePos(file, 4)}, // valid!
		}
		fn.Blocks[0].Term = &ir.TermReturn{}

		assertDiagCodes(t, CheckFunction(fn, Options{}), fset)
	})

	t.Run("return_borrow_of_consumed_param_E007", func(t *testing.T) {
		fset, file, fn := newTestEnv("danglingOwnedParam")
		p := fn.NewLocal(ir.Local{Name: "p", Kind: ir.KindOwned, IsParam: true, ConsumedParam: true, Pos: linePos(file, 1)})
		r := fn.NewLocal(ir.Local{Name: "r", Kind: ir.KindRef, Pos: linePos(file, 2)})
		l := fn.AddLoan(ir.Loan{Kind: ir.BorrowShared, Borrowed: ir.LocalPlace(p), Target: r, Pos: linePos(file, 2)})

		fn.Blocks[0].Stmts = []ir.Stmt{
			&ir.StmtBorrow{LoanID: l, Target: r, Borrowed: ir.LocalPlace(p), Kind: ir.BorrowShared, Pos: linePos(file, 2)},
			&ir.StmtReturn{Values: []ir.Place{ir.LocalPlace(r)}, Pos: linePos(file, 3)}, // E007
		}
		fn.Blocks[0].Term = &ir.TermReturn{}

		assertDiagCodes(t, CheckFunction(fn, Options{}), fset, ErrDanglingBorrow)
	})
}

func TestMustDropLeakE008AndDeferredDrop(t *testing.T) {
	t.Run("leak_with_strict_drops_E008", func(t *testing.T) {
		fset, file, fn := newTestEnv("leakFile")
		f := fn.NewLocal(ir.Local{Name: "f", Kind: ir.KindOwned, MustDrop: true, Pos: linePos(file, 2)})

		fn.Blocks[0].Stmts = []ir.Stmt{
			&ir.StmtInit{Target: ir.LocalPlace(f), Pos: linePos(file, 2)},
			&ir.StmtRead{Place: ir.LocalPlace(f), Pos: linePos(file, 3)},
		}
		fn.Blocks[0].Term = &ir.TermReturn{}

		// Disabled by default: no error.
		assertDiagCodes(t, CheckFunction(fn, Options{StrictDrops: false}), fset)
		// Enabled: E008.
		assertDiagCodes(t, CheckFunction(fn, Options{StrictDrops: true}), fset, ErrMustDropLeak)
	})

	t.Run("deferred_drop_valid", func(t *testing.T) {
		fset, file, fn := newTestEnv("deferredFile")
		f := fn.NewLocal(ir.Local{Name: "f", Kind: ir.KindOwned, MustDrop: true, Pos: linePos(file, 2)})

		fn.Blocks[0].Stmts = []ir.Stmt{
			&ir.StmtInit{Target: ir.LocalPlace(f), Pos: linePos(file, 2)},
			&ir.StmtDrop{Place: ir.LocalPlace(f), Deferred: true, Reason: "deferred Close", Pos: linePos(file, 3)},
			&ir.StmtRead{Place: ir.LocalPlace(f), Pos: linePos(file, 4)}, // still usable after defer!
		}
		fn.Blocks[0].Term = &ir.TermReturn{}

		assertDiagCodes(t, CheckFunction(fn, Options{StrictDrops: true}), fset)
	})

	t.Run("returned_must_drop_valid", func(t *testing.T) {
		fset, file, fn := newTestEnv("returnedFile")
		f := fn.NewLocal(ir.Local{Name: "f", Kind: ir.KindOwned, MustDrop: true, Pos: linePos(file, 2)})

		fn.Blocks[0].Stmts = []ir.Stmt{
			&ir.StmtInit{Target: ir.LocalPlace(f), Pos: linePos(file, 2)},
			&ir.StmtReturn{Values: []ir.Place{ir.LocalPlace(f)}, Pos: linePos(file, 3)},
		}
		fn.Blocks[0].Term = &ir.TermReturn{}

		assertDiagCodes(t, CheckFunction(fn, Options{StrictDrops: true}), fset)
	})
}

func TestGoroutineBorrowEscapeE009(t *testing.T) {
	t.Run("capture_ref_in_goroutine_E009", func(t *testing.T) {
		fset, file, fn := newTestEnv("spawnRef")
		x := fn.NewLocal(ir.Local{Name: "x", Kind: ir.KindOwned, Pos: linePos(file, 2)})
		r := fn.NewLocal(ir.Local{Name: "r", Kind: ir.KindRef, Pos: linePos(file, 3)})
		l1 := fn.AddLoan(ir.Loan{Kind: ir.BorrowShared, Borrowed: ir.LocalPlace(x), Target: r, Pos: linePos(file, 3)})

		fn.Blocks[0].Stmts = []ir.Stmt{
			&ir.StmtInit{Target: ir.LocalPlace(x), Pos: linePos(file, 2)},
			&ir.StmtBorrow{LoanID: l1, Target: r, Borrowed: ir.LocalPlace(x), Kind: ir.BorrowShared, Pos: linePos(file, 3)},
			&ir.StmtSpawn{Captured: []ir.Place{ir.LocalPlace(r)}, Pos: linePos(file, 4)}, // E009
		}
		fn.Blocks[0].Term = &ir.TermReturn{}

		assertDiagCodes(t, CheckFunction(fn, Options{}), fset, ErrGoroutineBorrowEscape)
	})

	t.Run("capture_owned_and_use_after_spawn_E009", func(t *testing.T) {
		fset, file, fn := newTestEnv("spawnOwnedUsed")
		x := fn.NewLocal(ir.Local{Name: "x", Kind: ir.KindOwned, Pos: linePos(file, 2)})

		fn.Blocks[0].Stmts = []ir.Stmt{
			&ir.StmtInit{Target: ir.LocalPlace(x), Pos: linePos(file, 2)},
			&ir.StmtSpawn{Captured: []ir.Place{ir.LocalPlace(x)}, Pos: linePos(file, 3)}, // E009
			&ir.StmtRead{Place: ir.LocalPlace(x), Pos: linePos(file, 4)},
		}
		fn.Blocks[0].Term = &ir.TermReturn{}

		assertDiagCodes(t, CheckFunction(fn, Options{}), fset, ErrGoroutineBorrowEscape)
	})

	t.Run("capture_owned_moved_into_goroutine_valid", func(t *testing.T) {
		fset, file, fn := newTestEnv("spawnOwnedMove")
		x := fn.NewLocal(ir.Local{Name: "x", Kind: ir.KindOwned, Pos: linePos(file, 2)})

		fn.Blocks[0].Stmts = []ir.Stmt{
			&ir.StmtInit{Target: ir.LocalPlace(x), Pos: linePos(file, 2)},
			&ir.StmtSpawn{Captured: []ir.Place{ir.LocalPlace(x)}, Pos: linePos(file, 3)}, // x not used afterwards -> valid!
		}
		fn.Blocks[0].Term = &ir.TermReturn{}

		assertDiagCodes(t, CheckFunction(fn, Options{}), fset)
	})

	t.Run("capture_shared_handle_valid", func(t *testing.T) {
		fset, file, fn := newTestEnv("spawnShared")
		sh := fn.NewLocal(ir.Local{Name: "sh", Kind: ir.KindShared, Pos: linePos(file, 2)})

		fn.Blocks[0].Stmts = []ir.Stmt{
			&ir.StmtInit{Target: ir.LocalPlace(sh), Pos: linePos(file, 2)},
			&ir.StmtSpawn{Captured: []ir.Place{ir.LocalPlace(sh)}, Pos: linePos(file, 3)},
			&ir.StmtRead{Place: ir.LocalPlace(sh), Pos: linePos(file, 4)},
		}
		fn.Blocks[0].Term = &ir.TermReturn{}

		assertDiagCodes(t, CheckFunction(fn, Options{}), fset)
	})
}

func TestLoopMoveDetectedByFixedPoint(t *testing.T) {
	fset, file, fn := newTestEnv("loopMove")

	x := fn.NewLocal(ir.Local{Name: "x", Kind: ir.KindOwned, Pos: linePos(file, 2)})

	entry := fn.Blocks[0]
	loopID := fn.NewBlock("loop")
	exitID := fn.NewBlock("exit")

	entry.Stmts = []ir.Stmt{
		&ir.StmtInit{Target: ir.LocalPlace(x), Pos: linePos(file, 2)},
	}
	entry.Term = &ir.TermGoto{Target: loopID}

	fn.Blocks[loopID].Stmts = []ir.Stmt{
		&ir.StmtMove{Place: ir.LocalPlace(x), Pos: linePos(file, 4)}, // moved on every iteration -> E002!
	}
	fn.Blocks[loopID].Term = &ir.TermBranch{True: loopID, False: exitID}

	fn.Blocks[exitID].Term = &ir.TermReturn{}

	diags := CheckFunction(fn, Options{})
	assertDiagCodes(t, diags, fset, ErrDoubleMove)
}

func TestDiagnosticFormat(t *testing.T) {
	fset, file, _ := newTestEnv("fmt")
	d := Diagnostic{
		Code:     ErrBorrowConflict,
		Severity: "error",
		Pos:      linePos(file, 10),
		FuncName: "foo",
		Message:  `cannot borrow "x" as mutable`,
		Notes: []Note{
			{Pos: linePos(file, 8), Message: "immutable borrow created here"},
			{Pos: linePos(file, 12), Message: "borrow later used here"},
		},
	}
	got := d.Format(fset)
	wantLines := []string{
		`test.go:10:1: error[E003]: cannot borrow "x" as mutable`,
		`  note: test.go:8:1: immutable borrow created here`,
		`  note: test.go:12:1: borrow later used here`,
	}
	want := strings.Join(wantLines, "\n")
	if got != want {
		t.Errorf("Format mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}
}

func TestDiagnosticFormatRust(t *testing.T) {
	src := strings.Join([]string{
		"package demo",
		"",
		"func bad() {",
		"\tx := own.New(1)",
		"\tr := x.Borrow()",
		"\t// gap line",
		"\tx.Set(2)",
		"\t_ = r.Deref()",
		"}",
	}, "\n")
	fset := token.NewFileSet()
	file := fset.AddFile("demo.go", -1, len(src))
	file.SetLinesForContent([]byte(src))

	// Exact byte offsets of `x.Borrow()`, `x.Set(2)`, and `r.Deref()`.
	posBorrow := file.Pos(strings.Index(src, "x.Borrow()"))
	posSet := file.Pos(strings.Index(src, "x.Set(2)"))
	posDeref := file.Pos(strings.Index(src, "r.Deref()"))

	d := Diagnostic{
		Code:     ErrMutateWhileBorrowed,
		Severity: "error",
		Pos:      posSet,
		FuncName: "bad",
		Message:  `cannot mutate "x" while it is borrowed`,
		Notes: []Note{
			{Pos: posBorrow, Message: "immutable borrow created here"},
			{Pos: posDeref, Message: "borrow later used here"},
		},
	}

	got := d.FormatRustWithSource(fset, func(name string) ([]byte, error) {
		if name == "demo.go" {
			return []byte(src), nil
		}
		return nil, os.ErrNotExist
	})

	want := strings.Join([]string{
		`error[E004]: cannot mutate "x" while it is borrowed`,
		` --> demo.go:7:2`,
		`  |`,
		`5 |     r := x.Borrow()`,
		`  |          ---------- immutable borrow created here`,
		`...`,
		`7 |     x.Set(2)`,
		`  |     ^^^^^^^^ cannot mutate "x" while it is borrowed`,
		`8 |     _ = r.Deref()`,
		`  |         --------- borrow later used here`,
		`  |`,
	}, "\n")
	if got != want {
		t.Errorf("FormatRust mismatch:\ngot:\n%s\n\nwant:\n%s", got, want)
	}
}

func TestShallowCopyAliasE010(t *testing.T) {
	fset, file, fn := newTestEnv("shallowCopy")

	x := fn.NewLocal(ir.Local{Name: "x", Kind: ir.KindOwned, Pos: linePos(file, 2)})
	r := fn.NewLocal(ir.Local{Name: "r", Kind: ir.KindRef, Pos: linePos(file, 3)})
	l1 := fn.AddLoan(ir.Loan{Kind: ir.BorrowShared, Borrowed: ir.LocalPlace(x), Target: r, Pos: linePos(file, 3)})

	b := fn.Blocks[0]
	b.Stmts = []ir.Stmt{
		&ir.StmtInit{Target: ir.LocalPlace(x), Pos: linePos(file, 2)},
		&ir.StmtBorrow{LoanID: l1, Target: r, Borrowed: ir.LocalPlace(x), Kind: ir.BorrowShared, Pos: linePos(file, 3)},
		&ir.StmtShallowCopy{Place: ir.LocalPlace(r), TypeName: "[]byte", Pos: linePos(file, 4)},
	}
	b.Term = &ir.TermReturn{}

	diags := CheckFunction(fn, Options{})
	assertDiagCodes(t, diags, fset, ErrShallowCopyAlias)
	if !strings.Contains(diags[0].Message, "[]byte") {
		t.Errorf("expected type name in E010 message, got: %s", diags[0].Message)
	}
}

func TestRawPointerEscapeE011(t *testing.T) {
	fset, file, fn := newTestEnv("rawPtrEscape")

	x := fn.NewLocal(ir.Local{Name: "x", Kind: ir.KindOwned, Pos: linePos(file, 2)})
	m := fn.NewLocal(ir.Local{Name: "m", Kind: ir.KindMut, Pos: linePos(file, 3)})
	l1 := fn.AddLoan(ir.Loan{Kind: ir.BorrowMut, Borrowed: ir.LocalPlace(x), Target: m, Pos: linePos(file, 3)})

	b := fn.Blocks[0]
	b.Stmts = []ir.Stmt{
		&ir.StmtInit{Target: ir.LocalPlace(x), Pos: linePos(file, 2)},
		&ir.StmtBorrow{LoanID: l1, Target: m, Borrowed: ir.LocalPlace(x), Kind: ir.BorrowMut, Pos: linePos(file, 3)},
		&ir.StmtRawPtrEscape{Place: ir.LocalPlace(m), Pos: linePos(file, 4)},
	}
	b.Term = &ir.TermReturn{}

	diags := CheckFunction(fn, Options{})
	assertDiagCodes(t, diags, fset, ErrRawPointerEscape)
}

func TestMergeReborrowMultiFieldStruct(t *testing.T) {
	fset, file, fn := newTestEnv("multiFieldStruct")

	x := fn.NewLocal(ir.Local{Name: "x", Kind: ir.KindOwned, Pos: linePos(file, 2)})
	y := fn.NewLocal(ir.Local{Name: "y", Kind: ir.KindOwned, Pos: linePos(file, 3)})
	rx := fn.NewLocal(ir.Local{Name: "rx", Kind: ir.KindRef, Pos: linePos(file, 4)})
	ry := fn.NewLocal(ir.Local{Name: "ry", Kind: ir.KindRef, Pos: linePos(file, 5)})
	v := fn.NewLocal(ir.Local{Name: "v", Kind: ir.KindRef, Pos: linePos(file, 6)})

	l1 := fn.AddLoan(ir.Loan{Kind: ir.BorrowShared, Borrowed: ir.LocalPlace(x), Target: rx, Pos: linePos(file, 4)})
	l2 := fn.AddLoan(ir.Loan{Kind: ir.BorrowShared, Borrowed: ir.LocalPlace(y), Target: ry, Pos: linePos(file, 5)})
	l3 := fn.AddLoan(ir.Loan{Kind: ir.BorrowShared, Borrowed: ir.LocalPlace(rx), Target: v, Pos: linePos(file, 6)})
	l4 := fn.AddLoan(ir.Loan{Kind: ir.BorrowShared, Borrowed: ir.LocalPlace(ry), Target: v, Pos: linePos(file, 6)})

	b := fn.Blocks[0]
	b.Stmts = []ir.Stmt{
		&ir.StmtInit{Target: ir.LocalPlace(x), Pos: linePos(file, 2)},
		&ir.StmtInit{Target: ir.LocalPlace(y), Pos: linePos(file, 3)},
		&ir.StmtBorrow{LoanID: l1, Target: rx, Borrowed: ir.LocalPlace(x), Kind: ir.BorrowShared, Pos: linePos(file, 4)},
		&ir.StmtBorrow{LoanID: l2, Target: ry, Borrowed: ir.LocalPlace(y), Kind: ir.BorrowShared, Pos: linePos(file, 5)},
		&ir.StmtReborrow{LoanID: l3, Target: v, Source: rx, Kind: ir.BorrowShared, Merge: false, Pos: linePos(file, 6)},
		&ir.StmtReborrow{LoanID: l4, Target: v, Source: ry, Kind: ir.BorrowShared, Merge: true, Pos: linePos(file, 6)},
		&ir.StmtWrite{Place: ir.LocalPlace(x), Pos: linePos(file, 7)}, // conflicts with merged loan l1 -> E004
		&ir.StmtWrite{Place: ir.LocalPlace(y), Pos: linePos(file, 8)}, // conflicts with merged loan l2 -> E004
		&ir.StmtRead{Place: ir.LocalPlace(v), Pos: linePos(file, 9)},
	}
	b.Term = &ir.TermReturn{}

	diags := CheckFunction(fn, Options{})
	assertDiagCodes(t, diags, fset, ErrMutateWhileBorrowed, ErrMutateWhileBorrowed)
}

func TestPathSensitiveGetOrInsertValid(t *testing.T) {
	// Classic Polonius get_or_insert pattern:
	//   if v, ok := get(m.Borrow()); ok { return v }
	//   insert(m.BorrowMut())
	//   return m.Borrow()
	// Because v is only live in the early-return branch, m.BorrowMut() in the
	// fallthrough branch must NOT conflict with the earlier shared borrow.
	fset, file, fn := newTestEnv("getOrInsert")

	m := fn.NewLocal(ir.Local{Name: "m", Kind: ir.KindOwned, IsParam: true, Pos: linePos(file, 1)})
	t1 := fn.NewLocal(ir.Local{Name: "$t1", Kind: ir.KindRef, IsTemp: true, Pos: linePos(file, 2)})
	v := fn.NewLocal(ir.Local{Name: "v", Kind: ir.KindRef, Pos: linePos(file, 2)})
	t2 := fn.NewLocal(ir.Local{Name: "$t2", Kind: ir.KindMut, IsTemp: true, Pos: linePos(file, 5)})
	t3 := fn.NewLocal(ir.Local{Name: "$t3", Kind: ir.KindRef, IsTemp: true, Pos: linePos(file, 6)})

	l0 := fn.AddLoan(ir.Loan{Kind: ir.BorrowShared, Borrowed: ir.LocalPlace(m), Target: t1, Pos: linePos(file, 2)})
	l1 := fn.AddLoan(ir.Loan{Kind: ir.BorrowShared, Borrowed: ir.LocalPlace(t1), Target: v, Pos: linePos(file, 2)})
	l2 := fn.AddLoan(ir.Loan{Kind: ir.BorrowMut, Borrowed: ir.LocalPlace(m), Target: t2, Pos: linePos(file, 5)})
	l3 := fn.AddLoan(ir.Loan{Kind: ir.BorrowShared, Borrowed: ir.LocalPlace(m), Target: t3, Pos: linePos(file, 6)})

	entry := fn.Blocks[0]
	thenID := fn.NewBlock("if.then")
	afterID := fn.NewBlock("if.after")

	entry.Stmts = []ir.Stmt{
		&ir.StmtBorrow{LoanID: l0, Target: t1, Borrowed: ir.LocalPlace(m), Kind: ir.BorrowShared, Pos: linePos(file, 2)},
		&ir.StmtReborrow{LoanID: l1, Target: v, Source: t1, Kind: ir.BorrowShared, Pos: linePos(file, 2)},
	}
	entry.Term = &ir.TermBranch{True: thenID, False: afterID}

	fn.Blocks[thenID].Stmts = []ir.Stmt{
		&ir.StmtReturn{Values: []ir.Place{ir.LocalPlace(v)}, Pos: linePos(file, 3)},
	}
	fn.Blocks[thenID].Term = &ir.TermReturn{}

	fn.Blocks[afterID].Stmts = []ir.Stmt{
		&ir.StmtBorrow{LoanID: l2, Target: t2, Borrowed: ir.LocalPlace(m), Kind: ir.BorrowMut, Pos: linePos(file, 5)},
		&ir.StmtWrite{Place: ir.LocalPlace(t2), Pos: linePos(file, 5)},
		&ir.StmtBorrow{LoanID: l3, Target: t3, Borrowed: ir.LocalPlace(m), Kind: ir.BorrowShared, Pos: linePos(file, 6)},
		&ir.StmtReturn{Values: []ir.Place{ir.LocalPlace(t3)}, Pos: linePos(file, 6)},
	}
	fn.Blocks[afterID].Term = &ir.TermReturn{}

	diags := CheckFunction(fn, Options{})
	assertDiagCodes(t, diags, fset)
}

func TestPathSensitiveGetOrInsertConflictE003(t *testing.T) {
	// Same as get_or_insert, except v is ALSO used after m.BorrowMut() -> real E003 conflict.
	fset, file, fn := newTestEnv("getOrInsertConflict")

	m := fn.NewLocal(ir.Local{Name: "m", Kind: ir.KindOwned, IsParam: true, Pos: linePos(file, 1)})
	t1 := fn.NewLocal(ir.Local{Name: "$t1", Kind: ir.KindRef, IsTemp: true, Pos: linePos(file, 2)})
	v := fn.NewLocal(ir.Local{Name: "v", Kind: ir.KindRef, Pos: linePos(file, 2)})
	t2 := fn.NewLocal(ir.Local{Name: "$t2", Kind: ir.KindMut, IsTemp: true, Pos: linePos(file, 5)})

	l0 := fn.AddLoan(ir.Loan{Kind: ir.BorrowShared, Borrowed: ir.LocalPlace(m), Target: t1, Pos: linePos(file, 2)})
	l1 := fn.AddLoan(ir.Loan{Kind: ir.BorrowShared, Borrowed: ir.LocalPlace(t1), Target: v, Pos: linePos(file, 2)})
	l2 := fn.AddLoan(ir.Loan{Kind: ir.BorrowMut, Borrowed: ir.LocalPlace(m), Target: t2, Pos: linePos(file, 5)})

	entry := fn.Blocks[0]
	thenID := fn.NewBlock("if.then")
	afterID := fn.NewBlock("if.after")

	entry.Stmts = []ir.Stmt{
		&ir.StmtBorrow{LoanID: l0, Target: t1, Borrowed: ir.LocalPlace(m), Kind: ir.BorrowShared, Pos: linePos(file, 2)},
		&ir.StmtReborrow{LoanID: l1, Target: v, Source: t1, Kind: ir.BorrowShared, Pos: linePos(file, 2)},
	}
	entry.Term = &ir.TermBranch{True: thenID, False: afterID}

	fn.Blocks[thenID].Stmts = []ir.Stmt{
		&ir.StmtReturn{Values: []ir.Place{ir.LocalPlace(v)}, Pos: linePos(file, 3)},
	}
	fn.Blocks[thenID].Term = &ir.TermReturn{}

	fn.Blocks[afterID].Stmts = []ir.Stmt{
		&ir.StmtBorrow{LoanID: l2, Target: t2, Borrowed: ir.LocalPlace(m), Kind: ir.BorrowMut, Pos: linePos(file, 5)}, // E003!
		&ir.StmtWrite{Place: ir.LocalPlace(t2), Pos: linePos(file, 5)},
		&ir.StmtReturn{Values: []ir.Place{ir.LocalPlace(v)}, Pos: linePos(file, 6)}, // keeps v live across l2!
	}
	fn.Blocks[afterID].Term = &ir.TermReturn{}

	diags := CheckFunction(fn, Options{})
	assertDiagCodes(t, diags, fset, ErrBorrowConflict)
}

func TestGoroutineUnownedMutatedRefE009(t *testing.T) {
	fset, file, fn := newTestEnv("goroutineMutatedRawPtr")

	c := fn.NewLocal(ir.Local{Name: "c", Kind: ir.KindCopy, HasRef: true, Pos: linePos(file, 1)})
	entry := fn.Blocks[0]
	entry.Stmts = []ir.Stmt{
		&ir.StmtInit{Target: ir.LocalPlace(c), Pos: linePos(file, 1)},
		&ir.StmtSpawn{Captured: []ir.Place{ir.LocalPlace(c)}, Mutated: []ir.Place{ir.LocalPlace(c)}, Pos: linePos(file, 2)},
		&ir.StmtWrite{Place: ir.LocalPlace(c).WithField("n"), Pos: linePos(file, 3)},
	}
	entry.Term = &ir.TermReturn{}

	diags := CheckFunction(fn, Options{})
	assertDiagCodes(t, diags, fset, ErrGoroutineBorrowEscape)
}
