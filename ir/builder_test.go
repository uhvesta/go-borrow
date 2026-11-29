package ir

import (
	"go/token"
	"strings"
	"testing"

	"github.com/uhvesta/go-borrow/loader"
	"github.com/uhvesta/go-borrow/schema"
)

func buildTestPackage(t *testing.T, src string) []*Function {
	t.Helper()
	fset := token.NewFileSet()
	lp, err := loader.LoadSource(fset, "testpkg", "test.go", src, "..")
	if err != nil {
		t.Fatalf("LoadSource failed: %v", err)
	}
	reg, err := schema.DefaultRegistry()
	if err != nil {
		t.Fatalf("DefaultRegistry failed: %v", err)
	}
	return BuildPackage(lp.Fset, lp.Files, lp.Info, reg)
}

func findFunc(t *testing.T, funcs []*Function, name string) *Function {
	t.Helper()
	for _, fn := range funcs {
		if fn.Name == name {
			return fn
		}
	}
	t.Fatalf("function %q not found", name)
	return nil
}

func findLocal(t *testing.T, fn *Function, name string) Local {
	t.Helper()
	for _, loc := range fn.Locals {
		if loc.Name == name {
			return loc
		}
	}
	t.Fatalf("local %q not found in %s\n%s", name, fn.Name, FormatFunction(fn))
	return Local{}
}

func allStmts(fn *Function) []Stmt {
	var out []Stmt
	for _, bb := range fn.Blocks {
		out = append(out, bb.Stmts...)
	}
	return out
}

func TestOwnLifecycleAndBorrows(t *testing.T) {
	src := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func lifecycle() {
	x := own.New(42)
	r := x.Borrow()
	_ = r.Deref()
	r2 := r.Reborrow()
	_ = r2.Deref()

	m := x.BorrowMut()
	m.Set(100)
	r3 := m.AsRef()
	_ = r3.Deref()
	m2 := m.ReborrowMut()
	_ = m2.Ptr()

	y := own.Move(x)
	_ = y.Get()
	_ = y.Replace(7)
	y.Drop()
}
`
	funcs := buildTestPackage(t, src)
	fn := findFunc(t, funcs, "lifecycle")

	if loc := findLocal(t, fn, "x"); loc.Kind != KindOwned {
		t.Errorf("x kind = %v, want owned", loc.Kind)
	}
	if loc := findLocal(t, fn, "r"); loc.Kind != KindRef {
		t.Errorf("r kind = %v, want ref", loc.Kind)
	}
	if loc := findLocal(t, fn, "m"); loc.Kind != KindMut {
		t.Errorf("m kind = %v, want mut", loc.Kind)
	}
	if loc := findLocal(t, fn, "y"); loc.Kind != KindOwned {
		t.Errorf("y kind = %v, want owned", loc.Kind)
	}

	var (
		hasInit       bool
		hasSharedLoan bool
		hasMutLoan    bool
		hasReborrow   bool
		hasMoveAssign bool
		hasWrite      bool
		hasRead       bool
		hasDrop       bool
	)
	for _, st := range allStmts(fn) {
		switch s := st.(type) {
		case *StmtInit:
			if fn.Locals[s.Target.Base].Name == "x" {
				hasInit = true
			}
		case *StmtBorrow:
			if s.Kind == BorrowShared && fn.Locals[s.Target].Name == "r" && fn.Locals[s.Borrowed.Base].Name == "x" {
				hasSharedLoan = true
			}
			if s.Kind == BorrowMut && fn.Locals[s.Target].Name == "m" && fn.Locals[s.Borrowed.Base].Name == "x" {
				hasMutLoan = true
			}
		case *StmtReborrow:
			if fn.Locals[s.Target].Name == "r2" && fn.Locals[s.Source].Name == "r" {
				hasReborrow = true
			}
		case *StmtAssign:
			if s.IsMove && fn.Locals[s.Target.Base].Name == "y" && fn.Locals[s.Source.Base].Name == "x" {
				hasMoveAssign = true
			}
		case *StmtWrite:
			if fn.Locals[s.Place.Base].Name == "m" {
				hasWrite = true
			}
		case *StmtRead:
			if fn.Locals[s.Place.Base].Name == "r" {
				hasRead = true
			}
		case *StmtDrop:
			if s.Explicit && !s.Deferred && fn.Locals[s.Place.Base].Name == "y" {
				hasDrop = true
			}
		}
	}

	if !hasInit || !hasSharedLoan || !hasMutLoan || !hasReborrow || !hasMoveAssign || !hasWrite || !hasRead || !hasDrop {
		t.Fatalf("missing expected IR statements (init=%v shared=%v mut=%v reborrow=%v move=%v write=%v read=%v drop=%v)\n%s",
			hasInit, hasSharedLoan, hasMutLoan, hasReborrow, hasMoveAssign, hasWrite, hasRead, hasDrop, FormatFunction(fn))
	}
	if len(fn.Loans) < 5 {
		t.Errorf("expected at least 5 loans (r, r2, m, r3, m2), got %d\n%s", len(fn.Loans), FormatFunction(fn))
	}
}

func TestOwnFieldAndSliceBorrowsAndStructClassification(t *testing.T) {
	src := `package testpkg

import "github.com/uhvesta/go-borrow/own"

type Pair struct {
	A int
	B int
}

type Wrapper struct {
	Item own.Own[int]
	Next *Wrapper
}

func fieldAndSlice() {
	p := own.New(Pair{A: 1, B: 2})
	a := own.BorrowFieldMut(p.BorrowMut(), func(s *Pair) *int { return &s.A })
	b := own.BorrowFieldMut(p.BorrowMut(), func(s *Pair) *int { return &s.B })
	a.Set(10)
	b.Set(20)

	sl := own.New([]int{1, 2, 3, 4})
	rs := sl.Borrow()
	sub := own.BorrowSlice(rs, 1, 3)
	_ = sub.Deref()

	w := Wrapper{Item: own.New(5)}
	w2 := w
	_ = w2
}
`
	funcs := buildTestPackage(t, src)
	fn := findFunc(t, funcs, "fieldAndSlice")

	if loc := findLocal(t, fn, "w"); loc.Kind != KindOwned {
		t.Errorf("Wrapper with Own field should be KindOwned, got %v", loc.Kind)
	}

	var hasFieldA, hasFieldB, hasSliceReborrow, hasStructMove bool
	for _, st := range allStmts(fn) {
		switch s := st.(type) {
		case *StmtBorrow:
			if fn.Locals[s.Target].Name == "a" && len(s.Borrowed.Projections) == 1 && s.Borrowed.Projections[0].Field == "A" {
				hasFieldA = true
			}
			if fn.Locals[s.Target].Name == "b" && len(s.Borrowed.Projections) == 1 && s.Borrowed.Projections[0].Field == "B" {
				hasFieldB = true
			}
		case *StmtReborrow:
			if fn.Locals[s.Target].Name == "sub" && fn.Locals[s.Source].Name == "rs" {
				hasSliceReborrow = true
			}
		case *StmtAssign:
			if s.IsMove && fn.Locals[s.Target.Base].Name == "w2" && fn.Locals[s.Source.Base].Name == "w" {
				hasStructMove = true
			}
		}
	}

	if !hasFieldA || !hasFieldB || !hasSliceReborrow || !hasStructMove {
		t.Fatalf("missing expected IR (fieldA=%v fieldB=%v sliceReborrow=%v structMove=%v)\n%s",
			hasFieldA, hasFieldB, hasSliceReborrow, hasStructMove, FormatFunction(fn))
	}
}

func TestIfElseCFG(t *testing.T) {
	src := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func branch(cond bool) int {
	x := own.New(1)
	if cond {
		x.Set(2)
	} else {
		x.Set(3)
	}
	return x.Get()
}
`
	funcs := buildTestPackage(t, src)
	fn := findFunc(t, funcs, "branch")

	entry := fn.Blocks[fn.Entry]
	br, ok := entry.Term.(*TermBranch)
	if !ok {
		t.Fatalf("entry terminator = %T, want *TermBranch\n%s", entry.Term, FormatFunction(fn))
	}
	thenBB := fn.Blocks[br.True]
	elseBB := fn.Blocks[br.False]

	thenGoto, ok1 := thenBB.Term.(*TermGoto)
	elseGoto, ok2 := elseBB.Term.(*TermGoto)
	if !ok1 || !ok2 {
		t.Fatalf("then/else terminators = %T/%T, want *TermGoto\n%s", thenBB.Term, elseBB.Term, FormatFunction(fn))
	}
	if thenGoto.Target != elseGoto.Target {
		t.Fatalf("then and else do not merge into same block: %d vs %d", thenGoto.Target, elseGoto.Target)
	}
	afterBB := fn.Blocks[thenGoto.Target]
	if len(afterBB.Preds) != 2 {
		t.Errorf("afterBB preds = %v, want 2 predecessors", afterBB.Preds)
	}
	if _, ok := afterBB.Term.(*TermReturn); !ok {
		t.Errorf("afterBB terminator = %T, want *TermReturn", afterBB.Term)
	}
}

func TestForLoopCFG(t *testing.T) {
	src := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func loop(n int) {
	x := own.New(0)
	for i := 0; i < n; i++ {
		if i == 2 {
			continue
		}
		if i == 5 {
			break
		}
		x.Set(i)
	}
	x.Drop()
}
`
	funcs := buildTestPackage(t, src)
	fn := findFunc(t, funcs, "loop")

	var condBB, postBB, exitBB *BasicBlock
	for _, bb := range fn.Blocks {
		switch bb.Label {
		case "for.cond":
			condBB = bb
		case "for.post":
			postBB = bb
		case "for.exit":
			exitBB = bb
		}
	}
	if condBB == nil || postBB == nil || exitBB == nil {
		t.Fatalf("missing loop blocks (cond=%v post=%v exit=%v)\n%s", condBB != nil, postBB != nil, exitBB != nil, FormatFunction(fn))
	}

	// Verify back-edge from postBB -> condBB.
	postGoto, ok := postBB.Term.(*TermGoto)
	if !ok || postGoto.Target != condBB.ID {
		t.Errorf("postBB should goto condBB (%d), got %v", condBB.ID, FormatTerm(postBB.Term))
	}

	// Verify condBB has at least 2 predecessors (entry and postBB).
	if len(condBB.Preds) < 2 {
		t.Errorf("condBB preds = %v, want >= 2 (entry + back-edge)", condBB.Preds)
	}

	// Verify exitBB has at least 2 predecessors (condBB false branch + break).
	if len(exitBB.Preds) < 2 {
		t.Errorf("exitBB preds = %v, want >= 2 (cond false + break)", exitBB.Preds)
	}
}

func TestStdlibOSOpenDeferCloseRead(t *testing.T) {
	src := `package testpkg

import "os"

func readFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	buf := make([]byte, 64)
	_, err = f.Read(buf)
	return buf, err
}
`
	funcs := buildTestPackage(t, src)
	fn := findFunc(t, funcs, "readFile")

	fLoc := findLocal(t, fn, "f")
	if fLoc.Kind != KindOwned {
		t.Errorf("f kind = %v, want owned", fLoc.Kind)
	}
	if !fLoc.MustDrop {
		t.Errorf("f MustDrop = false, want true")
	}
	if len(fLoc.DropMethods) == 0 || fLoc.DropMethods[0] != "Close" {
		t.Errorf("f DropMethods = %v, want [Close]", fLoc.DropMethods)
	}

	var hasInit, hasDeferDrop, hasWriteF, hasWriteBuf bool
	for _, st := range allStmts(fn) {
		switch s := st.(type) {
		case *StmtInit:
			if fn.Locals[s.Target.Base].Name == "f" {
				hasInit = true
			}
		case *StmtDrop:
			if s.Deferred && s.Explicit && fn.Locals[s.Place.Base].Name == "f" && strings.Contains(s.Reason, "Close") {
				hasDeferDrop = true
			}
		case *StmtWrite:
			if fn.Locals[s.Place.Base].Name == "f" {
				hasWriteF = true
			}
			if fn.Locals[s.Place.Base].Name == "buf" {
				hasWriteBuf = true
			}
		}
	}

	if !hasInit || !hasDeferDrop || !hasWriteF || !hasWriteBuf {
		t.Fatalf("missing expected stdlib IR (init=%v deferDrop=%v writeF=%v writeBuf=%v)\n%s",
			hasInit, hasDeferDrop, hasWriteF, hasWriteBuf, FormatFunction(fn))
	}
}

func TestBytesBufferBorrowFromReceiver(t *testing.T) {
	src := `package testpkg

import "bytes"

func useBuffer() {
	var b bytes.Buffer
	b.WriteString("hello")
	view := b.Bytes()
	_ = view
}
`
	funcs := buildTestPackage(t, src)
	fn := findFunc(t, funcs, "useBuffer")

	bLoc := findLocal(t, fn, "b")
	if bLoc.Kind != KindOwned {
		t.Errorf("b kind = %v, want owned", bLoc.Kind)
	}
	viewLoc := findLocal(t, fn, "view")
	if viewLoc.Kind != KindRef {
		t.Errorf("view kind = %v, want ref (upgraded by borrows_from receiver)", viewLoc.Kind)
	}

	var hasInitB, hasWriteB, hasBorrowView bool
	for _, st := range allStmts(fn) {
		switch s := st.(type) {
		case *StmtInit:
			if fn.Locals[s.Target.Base].Name == "b" {
				hasInitB = true
			}
		case *StmtWrite:
			if fn.Locals[s.Place.Base].Name == "b" {
				hasWriteB = true
			}
		case *StmtBorrow:
			if s.Kind == BorrowShared && fn.Locals[s.Target].Name == "view" && fn.Locals[s.Borrowed.Base].Name == "b" {
				hasBorrowView = true
			}
		}
	}

	if !hasInitB || !hasWriteB || !hasBorrowView {
		t.Fatalf("missing expected bytes.Buffer IR (init=%v write=%v borrow=%v)\n%s",
			hasInitB, hasWriteB, hasBorrowView, FormatFunction(fn))
	}
}

func TestGoStmtSpawn(t *testing.T) {
	src := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func spawnGoroutine() {
	x := own.New(10)
	s := own.NewShared(20)
	go func() {
		localOnly := 99
		_ = localOnly
		_ = x.Get()
		_ = s.Deref()
	}()
}
`
	funcs := buildTestPackage(t, src)
	fn := findFunc(t, funcs, "spawnGoroutine")

	var spawn *StmtSpawn
	for _, st := range allStmts(fn) {
		if s, ok := st.(*StmtSpawn); ok {
			spawn = s
		}
	}
	if spawn == nil {
		t.Fatalf("expected StmtSpawn in IR\n%s", FormatFunction(fn))
	}

	names := make(map[string]bool)
	for _, p := range spawn.Captured {
		names[fn.Locals[p.Base].Name] = true
	}
	if !names["x"] || !names["s"] {
		t.Errorf("spawn captured = %v, want x and s", names)
	}
	if names["localOnly"] {
		t.Errorf("closure-local variable should not be in spawn.Captured")
	}
}

func TestUserFuncMoveAndReborrow(t *testing.T) {
	src := `package testpkg

import "github.com/uhvesta/go-borrow/own"

func consume(v own.Own[int]) int {
	return v.IntoInner()
}

func passthrough(r own.Ref[int]) own.Ref[int] {
	return r.Reborrow()
}

func caller() int {
	a := own.New(1)
	r := a.Borrow()
	r2 := passthrough(r)
	_ = r2.Deref()
	return consume(a)
}
`
	funcs := buildTestPackage(t, src)
	fn := findFunc(t, funcs, "caller")

	var hasMoveA, hasReborrowR2 bool
	for _, st := range allStmts(fn) {
		switch s := st.(type) {
		case *StmtMove:
			if fn.Locals[s.Place.Base].Name == "a" {
				hasMoveA = true
			}
		case *StmtReborrow:
			if fn.Locals[s.Target].Name == "r2" && fn.Locals[s.Source].Name == "r" {
				hasReborrowR2 = true
			}
		}
	}
	if !hasMoveA || !hasReborrowR2 {
		t.Fatalf("missing expected user call IR (moveA=%v reborrowR2=%v)\n%s",
			hasMoveA, hasReborrowR2, FormatFunction(fn))
	}
}
