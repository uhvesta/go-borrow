package ir

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"strconv"
	"strings"

	"github.com/uhvesta/go-borrow/schema"
)

const ownPkgPath = "github.com/uhvesta/go-borrow/own"

// BuildPackage lowers every function, method, and nested closure with a body
// across files into CFG IR Functions. For standalone callers that have not
// already assembled a layered schema registry via analyzer.BuildRegistry, any
// inline `//borrow:` directives not already present in reg are merged into a
// local clone of reg without mutating reg or overwriting higher-precedence
// entries.
func BuildPackage(fset *token.FileSet, files []*ast.File, info *types.Info, reg *schema.Registry) []*Function {
	if reg == nil {
		reg = schema.NewRegistry()
	}
	if pkgPath := inferPkgPath(files, info); pkgPath != "" && hasBorrowDirectives(files) {
		if parsed, err := ParseDirectives(pkgPath, files); err == nil && len(parsed.Packages) > 0 {
			reg = reg.Clone()
			reg.MergeFileIfAbsent(parsed)
		}
	}
	return BuildPackageResolved(fset, files, info, reg)
}

// BuildPackageResolved lowers every function, method, and nested closure with
// a body across files using an already-resolved schema Registry without
// re-extracting inline `//borrow:` directives.
func BuildPackageResolved(fset *token.FileSet, files []*ast.File, info *types.Info, reg *schema.Registry) []*Function {
	if reg == nil {
		reg = schema.NewRegistry()
	}

	var funcs []*Function
	for _, file := range files {
		if file == nil {
			continue
		}
		for _, decl := range file.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			funcs = append(funcs, buildFuncWithClosures(fset, fd, info, reg)...)
		}
	}
	return funcs
}

func inferPkgPath(files []*ast.File, info *types.Info) string {
	if info != nil {
		for _, obj := range info.Defs {
			if obj != nil && obj.Pkg() != nil && obj.Pkg().Path() != "" {
				return obj.Pkg().Path()
			}
		}
	}
	for _, f := range files {
		if f != nil && f.Name != nil && f.Name.Name != "" {
			return f.Name.Name
		}
	}
	return ""
}

func hasBorrowDirectives(files []*ast.File) bool {
	for _, f := range files {
		if f == nil {
			continue
		}
		for _, cg := range f.Comments {
			if len(directiveTokens(cg)) > 0 {
				return true
			}
		}
	}
	return false
}

// BuildFunc lowers a single Go function or method declaration into a CFG IR Function.
func BuildFunc(fset *token.FileSet, decl *ast.FuncDecl, info *types.Info, reg *schema.Registry) *Function {
	fns := buildFuncWithClosures(fset, decl, info, reg)
	if len(fns) == 0 {
		return nil
	}
	return fns[0]
}

func buildFuncWithClosures(fset *token.FileSet, decl *ast.FuncDecl, info *types.Info, reg *schema.Registry) []*Function {
	if decl == nil || decl.Body == nil {
		return nil
	}
	if reg == nil {
		reg = schema.NewRegistry()
	}

	name := funcName(decl)
	fn := NewFunction(name, decl.Pos(), fset)
	b := &builder{
		fn:         fn,
		fset:       fset,
		info:       info,
		reg:        reg,
		cur:        fn.Entry,
		vars:       make(map[*types.Var]LocalID),
		errGuards:  make(map[LocalID][]LocalID),
		methodVals: make(map[LocalID]boundMethodVal),
	}

	// Register receiver, parameters, and named result variables.
	var recvSlots []LocalID
	var paramSlots []LocalID
	if decl.Recv != nil {
		recvSlots = b.registerParamSlots(decl.Recv)
	}
	if decl.Type.Params != nil {
		paramSlots = b.registerParamSlots(decl.Type.Params)
	}
	if decl.Type.Results != nil {
		b.namedResults = b.registerFieldList(decl.Type.Results, false)
	}
	b.populateDeclaredReturnOrigins(decl, recvSlots, paramSlots)

	// Lower function body.
	b.lowerBlockStmt(decl.Body)

	// Ensure the final block is terminated.
	if !b.isTerminated() {
		if len(b.namedResults) > 0 {
			vals := make([]Place, len(b.namedResults))
			for i, id := range b.namedResults {
				vals[i] = LocalPlace(id)
			}
			b.emit(&StmtReturn{Values: vals, Pos: decl.Body.Rbrace})
		}
		b.terminate(&TermReturn{})
	}

	// Terminate any unreachable trailing blocks that were created after
	// all predecessors returned/branched away.
	for _, bb := range fn.Blocks {
		if bb.Term == nil {
			bb.Term = &TermUnreachable{}
		}
	}

	fn.BuildPredecessors()
	out := make([]*Function, 0, 1+len(b.closures))
	out = append(out, fn)
	out = append(out, b.closures...)
	return out
}

func funcName(decl *ast.FuncDecl) string {
	if decl.Recv == nil || len(decl.Recv.List) == 0 {
		return decl.Name.Name
	}
	recvExpr := decl.Recv.List[0].Type
	prefix := ""
	if star, ok := recvExpr.(*ast.StarExpr); ok {
		prefix = "*"
		recvExpr = star.X
	}
	// Strip generic type arguments on receiver (e.g. Box[T]).
	switch x := recvExpr.(type) {
	case *ast.IndexExpr:
		recvExpr = x.X
	case *ast.IndexListExpr:
		recvExpr = x.X
	}
	if ident, ok := recvExpr.(*ast.Ident); ok {
		return fmt.Sprintf("(%s%s).%s", prefix, ident.Name, decl.Name.Name)
	}
	return decl.Name.Name
}

// classifyType determines the OwnershipKind, MustDrop flag, and DropMethods
// for a Go type using `own` package generics and the schema registry.
func classifyType(t types.Type, reg *schema.Registry) (OwnershipKind, bool, []string) {
	return classifyTypeVisited(t, reg, make(map[types.Type]bool))
}

func classifyTypeVisited(t types.Type, reg *schema.Registry, visited map[types.Type]bool) (OwnershipKind, bool, []string) {
	if t == nil {
		return KindCopy, false, nil
	}
	t = types.Unalias(t)

	if named, ok := t.(*types.Named); ok {
		if kind, mustDrop, dropMethods, matched := classifyNamed(named, reg); matched {
			return kind, mustDrop, dropMethods
		}
	}

	if ptr, ok := t.(*types.Pointer); ok {
		elem := types.Unalias(ptr.Elem())
		if named, ok := elem.(*types.Named); ok {
			if kind, mustDrop, dropMethods, matched := classifyNamed(named, reg); matched {
				return kind, mustDrop, dropMethods
			}
		}
		return KindCopy, false, nil
	}

	// Recursively classify structs containing borrow or owned fields.
	// Priority: KindMut > KindRef > KindOwned.
	if st, ok := t.Underlying().(*types.Struct); ok {
		if visited[t] {
			return KindCopy, false, nil
		}
		visited[t] = true
		var foundRef, foundOwned bool
		for i := 0; i < st.NumFields(); i++ {
			fk, _, _ := classifyTypeVisited(st.Field(i).Type(), reg, visited)
			switch fk {
			case KindMut:
				return KindMut, false, nil
			case KindRef:
				foundRef = true
			case KindOwned:
				foundOwned = true
			}
		}
		if foundRef {
			return KindRef, false, nil
		}
		if foundOwned {
			return KindOwned, false, nil
		}
	}

	return KindCopy, false, nil
}

func classifyNamed(named *types.Named, reg *schema.Registry) (OwnershipKind, bool, []string, bool) {
	obj := named.Obj()
	if obj == nil {
		if orig := named.Origin(); orig != nil {
			obj = orig.Obj()
		}
	}
	if obj == nil || obj.Pkg() == nil {
		return KindCopy, false, nil, false
	}

	pkgPath := obj.Pkg().Path()
	typeName := obj.Name()

	if isOwnPkgPath(pkgPath) {
		switch typeName {
		case "Own":
			return KindOwned, false, nil, true
		case "Ref":
			return KindRef, false, nil, true
		case "Mut":
			return KindMut, false, nil, true
		case "Shared":
			return KindShared, false, nil, true
		}
	}

	if reg != nil {
		if ts, ok := reg.LookupType(pkgPath, typeName); ok {
			return modeToKind(ts.Mode), ts.MustDrop, ts.DropMethods, true
		}
	}

	return KindCopy, false, nil, false
}

func isOwnPkgPath(pkgPath string) bool {
	return pkgPath == ownPkgPath || strings.HasSuffix(pkgPath, "/own")
}

func modeToKind(m schema.Mode) OwnershipKind {
	switch m {
	case schema.ModeOwned:
		return KindOwned
	case schema.ModeRef:
		return KindRef
	case schema.ModeMut:
		return KindMut
	case schema.ModeShared:
		return KindShared
	default:
		return KindCopy
	}
}

type branchTarget struct {
	label      string
	breakBB    BlockID
	continueBB BlockID // -1 when continue is not valid (switch/select)
}

type boundMethodVal struct {
	recvPlace  Place
	recvType   types.Type
	sel        *types.Selection
	methodName string
	ownType    string // non-empty when receiver is own.Own/Ref/Mut/Shared
}

type builder struct {
	fn           *Function
	fset         *token.FileSet
	info         *types.Info
	reg          *schema.Registry
	cur          BlockID
	vars         map[*types.Var]LocalID
	namedResults []LocalID
	targets      []branchTarget
	fallthroughB BlockID // target block for `fallthrough` inside a switch case (-1 if none)
	tempIdx      int
	errGuards    map[LocalID][]LocalID // error local -> must-drop resources guarded by err != nil
	methodVals   map[LocalID]boundMethodVal
	closures     []*Function
	closureIdx   int
	inReturn     bool
}

func (b *builder) curBlock() *BasicBlock {
	return b.fn.Blocks[b.cur]
}

func (b *builder) isTerminated() bool {
	return b.curBlock().Term != nil
}

func (b *builder) emit(s Stmt) Point {
	if b.isTerminated() {
		return Point{Block: b.cur, StmtIdx: len(b.curBlock().Stmts)}
	}
	idx := len(b.curBlock().Stmts)
	b.curBlock().Stmts = append(b.curBlock().Stmts, s)
	return Point{Block: b.cur, StmtIdx: idx}
}

func (b *builder) terminate(t Terminator) {
	if !b.isTerminated() {
		b.curBlock().Term = t
	}
}

func (b *builder) registerFieldList(fl *ast.FieldList, isParam bool) []LocalID {
	var ids []LocalID
	for _, field := range fl.List {
		for _, ident := range field.Names {
			if ident.Name == "_" {
				continue
			}
			if obj, ok := b.info.Defs[ident].(*types.Var); ok {
				id := b.ensureVar(obj, ident.Pos(), isParam)
				ids = append(ids, id)
			}
		}
	}
	return ids
}

func (b *builder) registerParamSlots(fl *ast.FieldList) []LocalID {
	var slots []LocalID
	for _, field := range fl.List {
		if len(field.Names) == 0 {
			slots = append(slots, LocalID(-1))
			continue
		}
		for _, ident := range field.Names {
			if ident.Name == "_" {
				slots = append(slots, LocalID(-1))
				continue
			}
			if obj, ok := b.info.Defs[ident].(*types.Var); ok {
				id := b.ensureVar(obj, ident.Pos(), true)
				slots = append(slots, id)
			} else {
				slots = append(slots, LocalID(-1))
			}
		}
	}
	return slots
}

func (b *builder) populateDeclaredReturnOrigins(decl *ast.FuncDecl, recvSlots, paramSlots []LocalID) {
	if b.reg == nil || b.info == nil || decl == nil || decl.Name == nil {
		return
	}
	fnObj, ok := b.info.Defs[decl.Name].(*types.Func)
	if !ok || fnObj == nil || fnObj.Pkg() == nil {
		return
	}
	var spec schema.FuncSpec
	var found bool
	if decl.Recv == nil {
		spec, found = b.reg.LookupFunc(fnObj.Pkg().Path(), fnObj.Name())
	} else if sig, ok := fnObj.Type().(*types.Signature); ok && sig.Recv() != nil {
		if pkgPath, typeName, isPtr := namedTypeInfo(sig.Recv().Type()); pkgPath != "" {
			spec, found = b.reg.LookupMethod(pkgPath, typeName, isPtr, fnObj.Name())
		}
	}
	if !found {
		return
	}
	if spec.Receiver == schema.ModeMove && len(recvSlots) > 0 && recvSlots[0] >= 0 {
		b.fn.Locals[recvSlots[0]].ConsumedParam = true
	}
	for pIdx, pSpec := range spec.Params {
		if pSpec.Mode == schema.ModeMove && pIdx < len(paramSlots) && paramSlots[pIdx] >= 0 {
			b.fn.Locals[paramSlots[pIdx]].ConsumedParam = true
		}
	}
	for retIdx, retSpec := range spec.Returns {
		if retSpec.BorrowsFrom == "" {
			continue
		}
		var expected LocalID = -1
		if retSpec.BorrowsFrom == "receiver" {
			if len(recvSlots) > 0 {
				expected = recvSlots[0]
			}
		} else if strings.HasPrefix(retSpec.BorrowsFrom, "param:") {
			if pIdx, err := strconv.Atoi(strings.TrimPrefix(retSpec.BorrowsFrom, "param:")); err == nil && pIdx >= 0 && pIdx < len(paramSlots) {
				expected = paramSlots[pIdx]
			}
		}
		if expected >= 0 {
			if b.fn.DeclaredReturnOrigins == nil {
				b.fn.DeclaredReturnOrigins = make(map[int]LocalID)
			}
			b.fn.DeclaredReturnOrigins[retIdx] = expected
		}
	}
}

func (b *builder) ensureVar(v *types.Var, pos token.Pos, isParam bool) LocalID {
	if id, ok := b.vars[v]; ok {
		return id
	}
	kind, mustDrop, dropMethods := classifyType(v.Type(), b.reg)
	id := b.fn.NewLocal(Local{
		Name:        v.Name(),
		Type:        v.Type(),
		Kind:        kind,
		IsParam:     isParam,
		MustDrop:    mustDrop,
		DropMethods: dropMethods,
		Pos:         pos,
	})
	b.vars[v] = id
	return id
}

func (b *builder) newTemp(t types.Type, kind OwnershipKind, pos token.Pos) LocalID {
	b.tempIdx++
	var mustDrop bool
	var dropMethods []string
	if t != nil && kind == KindCopy {
		kind, mustDrop, dropMethods = classifyType(t, b.reg)
	}
	return b.fn.NewLocal(Local{
		Name:        fmt.Sprintf("$t%d", b.tempIdx),
		Type:        t,
		Kind:        kind,
		IsTemp:      true,
		MustDrop:    mustDrop,
		DropMethods: dropMethods,
		Pos:         pos,
	})
}

func (b *builder) addBorrow(target LocalID, borrowed Place, kind BorrowKind, pos token.Pos) LoanID {
	pt := Point{Block: b.cur, StmtIdx: len(b.curBlock().Stmts)}
	loanID := b.fn.AddLoan(Loan{
		Kind:     kind,
		Borrowed: borrowed,
		Target:   target,
		Point:    pt,
		Pos:      pos,
	})
	if b.fn.Locals[target].Kind == KindCopy {
		if kind == BorrowMut {
			b.fn.Locals[target].Kind = KindMut
		} else {
			b.fn.Locals[target].Kind = KindRef
		}
	}
	b.emit(&StmtBorrow{
		LoanID:   loanID,
		Target:   target,
		Borrowed: borrowed,
		Kind:     kind,
		Pos:      pos,
	})
	return loanID
}

func (b *builder) addReborrow(target LocalID, source LocalID, kind BorrowKind, pos token.Pos) LoanID {
	return b.addReborrowMerge(target, source, kind, pos, false)
}

func (b *builder) addReborrowMerge(target LocalID, source LocalID, kind BorrowKind, pos token.Pos, merge bool) LoanID {
	pt := Point{Block: b.cur, StmtIdx: len(b.curBlock().Stmts)}
	loanID := b.fn.AddLoan(Loan{
		Kind:     kind,
		Borrowed: LocalPlace(source),
		Target:   target,
		Point:    pt,
		Pos:      pos,
	})
	if b.fn.Locals[target].Kind == KindCopy || (kind == BorrowMut && b.fn.Locals[target].Kind == KindRef) {
		if kind == BorrowMut {
			b.fn.Locals[target].Kind = KindMut
		} else {
			b.fn.Locals[target].Kind = KindRef
		}
	}
	b.emit(&StmtReborrow{
		LoanID: loanID,
		Target: target,
		Source: source,
		Kind:   kind,
		Merge:  merge,
		Pos:    pos,
	})
	return loanID
}

// buildClosureFunc lowers an inline *ast.FuncLit as a standalone *Function
// (named "<Outer>$closureN") so borrowck validates its body independently.
func (b *builder) buildClosureFunc(fl *ast.FuncLit) {
	b.buildClosureFuncWithOpts(fl, false)
}

func (b *builder) buildClosureFuncWithOpts(fl *ast.FuncLit, readOnlyFirstParam bool) {
	if fl == nil || fl.Body == nil {
		return
	}
	b.closureIdx++
	cname := fmt.Sprintf("%s$closure%d", b.fn.Name, b.closureIdx)
	cfn := NewFunction(cname, fl.Pos(), b.fset)
	cb := &builder{
		fn:         cfn,
		fset:       b.fset,
		info:       b.info,
		reg:        b.reg,
		cur:        cfn.Entry,
		vars:       make(map[*types.Var]LocalID),
		errGuards:  make(map[LocalID][]LocalID),
		methodVals: make(map[LocalID]boundMethodVal),
	}

	var paramIDs []LocalID
	if fl.Type != nil {
		if fl.Type.Params != nil {
			paramIDs = cb.registerFieldList(fl.Type.Params, true)
		}
		if fl.Type.Results != nil {
			cb.namedResults = cb.registerFieldList(fl.Type.Results, false)
		}
	}
	if readOnlyFirstParam && len(paramIDs) > 0 {
		// Mark own.With's callback parameter `p *T` as a read-only shared
		// reference so mutating through `*p = ...`, `p.Field = ...`, or
		// unannotated pointer-receiver methods triggers E004.
		cb.fn.Locals[paramIDs[0]].Kind = KindRef
	}

	// Register captured outer variables as parameters so they start initialized
	// and are not treated as closure-owned MustDrop leaks.
	ast.Inspect(fl.Body, func(n ast.Node) bool {
		ident, ok := n.(*ast.Ident)
		if !ok || ident.Name == "_" {
			return true
		}
		if v, ok := b.info.ObjectOf(ident).(*types.Var); ok {
			if _, existsInOuter := b.vars[v]; existsInOuter {
				cb.ensureVar(v, ident.Pos(), true)
			}
		}
		return true
	})

	cb.lowerBlockStmt(fl.Body)

	if !cb.isTerminated() {
		if len(cb.namedResults) > 0 {
			vals := make([]Place, len(cb.namedResults))
			for i, id := range cb.namedResults {
				vals[i] = LocalPlace(id)
			}
			cb.emit(&StmtReturn{Values: vals, Pos: fl.Body.Rbrace})
		}
		cb.terminate(&TermReturn{})
	}
	for _, bb := range cfn.Blocks {
		if bb.Term == nil {
			bb.Term = &TermUnreachable{}
		}
	}
	cfn.BuildPredecessors()
	b.closures = append(b.closures, cfn)
	b.closures = append(b.closures, cb.closures...)
}

// writeTargetPlaceOf resolves an assignment/mutation LHS expression to a Place,
// additionally recognizing writes through own.Shared.Deref() / own.Ref.Deref()
// (e.g. `s.Deref()["count"] = 1` or `delete(s.Deref(), "k")`).
func (b *builder) writeTargetPlaceOf(expr ast.Expr) (Place, bool) {
	if p, ok := b.placeOf(expr); ok {
		return p, true
	}
	expr = unwrapParens(expr)
	switch e := expr.(type) {
	case *ast.IndexExpr:
		if base, ok := b.writeTargetPlaceOf(e.X); ok {
			return base.WithIndex(), true
		}
	case *ast.SelectorExpr:
		if sel, ok := b.info.Selections[e]; ok && sel.Kind() == types.FieldVal {
			if base, ok := b.writeTargetPlaceOf(e.X); ok {
				return base.WithField(e.Sel.Name), true
			}
		}
	case *ast.StarExpr:
		if base, ok := b.writeTargetPlaceOf(e.X); ok {
			return base.WithDeref(), true
		}
	case *ast.CallExpr:
		if selExpr, ok := unwrapParens(e.Fun).(*ast.SelectorExpr); ok {
			if sel, ok := b.info.Selections[selExpr]; ok && sel.Kind() == types.MethodVal {
				pkgPath, typeName, _ := namedTypeInfo(sel.Recv())
				if isOwnPkgPath(pkgPath) && (typeName == "Shared" || typeName == "Ref") && selExpr.Sel.Name == "Deref" {
					if recvPlace, ok := b.placeOf(selExpr.X); ok {
						return recvPlace.WithDeref(), true
					}
				}
			}
		}
		if fnObj, _ := b.calleeFunc(e.Fun); fnObj != nil && fnObj.Pkg() != nil && isOwnPkgPath(fnObj.Pkg().Path()) && fnObj.Name() == "With" {
			if len(e.Args) >= 1 {
				if srcPlace, ok := b.placeOf(e.Args[0]); ok {
					return srcPlace.WithDeref(), true
				}
			}
		}
	}
	return Place{}, false
}

// placeOf attempts to resolve expr to a concrete Place rooted at a tracked local.
func (b *builder) placeOf(expr ast.Expr) (Place, bool) {
	expr = unwrapParens(expr)
	switch e := expr.(type) {
	case *ast.Ident:
		if e.Name == "_" {
			return Place{}, false
		}
		obj := b.info.ObjectOf(e)
		v, ok := obj.(*types.Var)
		if !ok {
			return Place{}, false
		}
		if id, exists := b.vars[v]; exists {
			return LocalPlace(id), true
		}
		return Place{}, false

	case *ast.SelectorExpr:
		if sel, ok := b.info.Selections[e]; ok && sel.Kind() == types.FieldVal {
			if base, ok := b.placeOf(e.X); ok {
				return base.WithField(e.Sel.Name), true
			}
		}
		return Place{}, false

	case *ast.StarExpr:
		if base, ok := b.placeOf(e.X); ok {
			return base.WithDeref(), true
		}
		return Place{}, false

	case *ast.IndexExpr:
		if base, ok := b.placeOf(e.X); ok {
			return base.WithIndex(), true
		}
		return Place{}, false
	}
	return Place{}, false
}

func unwrapParens(expr ast.Expr) ast.Expr {
	for {
		p, ok := expr.(*ast.ParenExpr)
		if !ok {
			return expr
		}
		expr = p.X
	}
}

func (b *builder) lowerBlockStmt(blk *ast.BlockStmt) {
	if blk == nil {
		return
	}
	for _, stmt := range blk.List {
		if b.isTerminated() {
			break
		}
		b.lowerStmt(stmt, "")
	}
}

func (b *builder) lowerStmt(stmt ast.Stmt, label string) {
	if stmt == nil || b.isTerminated() {
		return
	}
	switch s := stmt.(type) {
	case *ast.BlockStmt:
		b.lowerBlockStmt(s)
	case *ast.DeclStmt:
		b.lowerDeclStmt(s)
	case *ast.AssignStmt:
		b.lowerAssignStmt(s)
	case *ast.ExprStmt:
		b.lowerExprStmt(s)
	case *ast.DeferStmt:
		b.lowerDeferStmt(s)
	case *ast.GoStmt:
		b.lowerGoStmt(s)
	case *ast.IfStmt:
		b.lowerIfStmt(s)
	case *ast.ForStmt:
		b.lowerForStmt(s, label)
	case *ast.RangeStmt:
		b.lowerRangeStmt(s, label)
	case *ast.SwitchStmt:
		b.lowerSwitchStmt(s, label)
	case *ast.TypeSwitchStmt:
		b.lowerTypeSwitchStmt(s, label)
	case *ast.SelectStmt:
		b.lowerSelectStmt(s, label)
	case *ast.ReturnStmt:
		b.lowerReturnStmt(s)
	case *ast.IncDecStmt:
		b.lowerIncDecStmt(s)
	case *ast.BranchStmt:
		b.lowerBranchStmt(s)
	case *ast.LabeledStmt:
		b.lowerStmt(s.Stmt, s.Label.Name)
	case *ast.SendStmt:
		b.lowerSendStmt(s)
	case *ast.EmptyStmt:
		// no-op
	}
}

func (b *builder) lowerSendStmt(s *ast.SendStmt) {
	b.lowerExpr(s.Chan)
	valType := b.info.TypeOf(s.Value)
	valKind, _, _ := classifyType(valType, b.reg)
	if p, ok := b.placeOf(s.Value); ok {
		locKind := b.fn.Locals[p.Base].Kind
		if locKind == KindRef || locKind == KindMut || valKind == KindRef || valKind == KindMut {
			if locKind != KindRef && locKind != KindMut {
				b.fn.Locals[p.Base].Kind = valKind
			}
			b.emit(&StmtSpawn{Captured: []Place{p}, ViaChannel: true, Pos: s.Pos()})
			b.emit(&StmtRead{Place: p, Pos: s.Value.Pos()})
			return
		}
		if locKind == KindOwned {
			b.emit(&StmtMove{Place: p, Reason: "chan<-", Pos: s.Value.Pos()})
			return
		}
		b.emit(&StmtRead{Place: p, Pos: s.Value.Pos()})
		return
	}
	if valKind == KindRef || valKind == KindMut {
		if p, ok := b.resolveOrMaterializePlace(s.Value); ok {
			b.emit(&StmtSpawn{Captured: []Place{p}, ViaChannel: true, Pos: s.Pos()})
			b.emit(&StmtRead{Place: p, Pos: s.Value.Pos()})
			return
		}
	}
	b.lowerValueArg(s.Value, "chan<-")
}

func isNilableMustDrop(l Local) bool {
	if !l.MustDrop || l.Type == nil {
		return false
	}
	u := types.Unalias(l.Type)
	if _, ok := u.(*types.Pointer); ok {
		return true
	}
	if _, ok := u.Underlying().(*types.Interface); ok {
		return true
	}
	return false
}

func (b *builder) lowerDeclStmt(s *ast.DeclStmt) {
	gd, ok := s.Decl.(*ast.GenDecl)
	if !ok || gd.Tok != token.VAR {
		return
	}
	for _, spec := range gd.Specs {
		vs, ok := spec.(*ast.ValueSpec)
		if !ok {
			continue
		}
		if len(vs.Values) == 0 {
			for _, ident := range vs.Names {
				if ident.Name == "_" {
					continue
				}
				if v, ok := b.info.Defs[ident].(*types.Var); ok {
					id := b.ensureVar(v, ident.Pos(), false)
					if b.fn.Locals[id].Kind == KindOwned && !isNilableMustDrop(b.fn.Locals[id]) {
						b.emit(&StmtInit{Target: LocalPlace(id), Pos: ident.Pos()})
					}
				}
			}
			continue
		}

		// Register all declared variables first.
		targets := make([]*Place, len(vs.Names))
		for i, ident := range vs.Names {
			if ident.Name == "_" {
				continue
			}
			if v, ok := b.info.Defs[ident].(*types.Var); ok {
				id := b.ensureVar(v, ident.Pos(), false)
				p := LocalPlace(id)
				targets[i] = &p
			}
		}

		if len(vs.Values) == 1 && len(vs.Names) > 1 {
			b.lowerMultiRHS(vs.Values[0], targets, s.Pos())
			continue
		}

		for i := 0; i < len(vs.Names) && i < len(vs.Values); i++ {
			if targets[i] == nil {
				b.lowerDiscardedExpr(vs.Values[i])
			} else {
				b.lowerExprInto(vs.Values[i], targets[i])
			}
		}
	}
}

func (b *builder) lowerAssignStmt(s *ast.AssignStmt) {
	// Compound assignment (+=, -=, etc.)
	if s.Tok != token.ASSIGN && s.Tok != token.DEFINE {
		b.lowerExpr(s.Rhs[0])
		b.lowerIndexSubexprs(s.Lhs[0])
		if p, ok := b.writeTargetPlaceOf(s.Lhs[0]); ok {
			b.emit(&StmtWrite{Place: p, Pos: s.Pos()})
		} else {
			b.lowerExpr(s.Lhs[0])
		}
		return
	}

	// Register newly defined variables on LHS for :=.
	if s.Tok == token.DEFINE {
		for _, lhs := range s.Lhs {
			if ident, ok := lhs.(*ast.Ident); ok && ident.Name != "_" {
				if v, ok := b.info.Defs[ident].(*types.Var); ok {
					b.ensureVar(v, ident.Pos(), false)
				}
			}
		}
	}

	// Multi-value RHS (e.g., f, err := os.Open("x")).
	if len(s.Rhs) == 1 && len(s.Lhs) > 1 {
		targets := make([]*Place, len(s.Lhs))
		for i, lhs := range s.Lhs {
			if ident, ok := lhs.(*ast.Ident); ok && ident.Name == "_" {
				continue
			}
			b.lowerIndexSubexprs(lhs)
			if p, ok := b.placeOf(lhs); ok {
				pCopy := p
				targets[i] = &pCopy
			}
		}
		b.lowerMultiRHS(s.Rhs[0], targets, s.Pos())
		return
	}

	// Pairwise assignment.
	for i := 0; i < len(s.Lhs) && i < len(s.Rhs); i++ {
		lhs := s.Lhs[i]
		rhs := s.Rhs[i]
		if ident, ok := lhs.(*ast.Ident); ok && ident.Name == "_" {
			b.lowerDiscardedExpr(rhs)
			continue
		}
		b.lowerIndexSubexprs(lhs)
		lhsPlace, ok := b.writeTargetPlaceOf(lhs)
		if !ok {
			b.lowerExpr(lhs)
			b.lowerExpr(rhs)
			continue
		}
		if len(lhsPlace.Projections) > 0 {
			// Struct field, deref, or slice/map index write: s.A = v or sl[i] = v.
			b.lowerValueArg(rhs, "assign")
			if lhsPlace.Projections[len(lhsPlace.Projections)-1].Kind == ProjField {
				b.emit(&StmtInit{Target: lhsPlace, Pos: s.Pos()})
			}
			b.emit(&StmtWrite{Place: lhsPlace, Pos: s.Pos()})
			continue
		}
		b.lowerExprInto(rhs, &lhsPlace)
	}
}

func (b *builder) lowerMultiRHS(rhs ast.Expr, targets []*Place, pos token.Pos) {
	rhs = unwrapParens(rhs)
	if call, ok := rhs.(*ast.CallExpr); ok {
		targets = b.materializeDiscardedMustDropTargets(call, targets)
		b.lowerCall(call, targets)
		b.recordErrGuards(targets)
		return
	}
	// Comma-ok expressions (map index, type assertion, channel recv).
	b.lowerExpr(rhs)
	for _, t := range targets {
		if t != nil {
			b.emit(&StmtInit{Target: *t, Pos: pos})
		}
	}
}

func (b *builder) lowerDiscardedExpr(expr ast.Expr) {
	if call, ok := unwrapParens(expr).(*ast.CallExpr); ok {
		targets := b.materializeDiscardedMustDropTargets(call, nil)
		b.lowerCall(call, targets)
		return
	}
	b.lowerExpr(expr)
}

func (b *builder) materializeDiscardedMustDropTargets(call *ast.CallExpr, targets []*Place) []*Place {
	if call == nil || b.info == nil {
		return targets
	}
	callType := b.info.TypeOf(call)
	if callType == nil {
		return targets
	}
	var resTypes []types.Type
	if tup, ok := callType.(*types.Tuple); ok {
		resTypes = make([]types.Type, tup.Len())
		for i := 0; i < tup.Len(); i++ {
			resTypes[i] = tup.At(i).Type()
		}
	} else {
		resTypes = []types.Type{callType}
	}

	out := targets
	for i, rt := range resTypes {
		if i < len(out) && out[i] != nil {
			continue
		}
		_, mustDrop, _ := classifyType(rt, b.reg)
		if !mustDrop {
			continue
		}
		if len(out) <= i {
			grown := make([]*Place, i+1)
			copy(grown, out)
			out = grown
		}
		tmp := b.newTemp(rt, KindCopy, call.Pos())
		b.fn.Locals[tmp].Name = fmt.Sprintf("<discarded %s>", rt.String())
		tp := LocalPlace(tmp)
		out[i] = &tp
	}
	return out
}

func (b *builder) recordErrGuards(targets []*Place) {
	var errIDs []LocalID
	var mustDropIDs []LocalID
	for _, t := range targets {
		if t == nil || len(t.Projections) > 0 {
			continue
		}
		loc := b.fn.Locals[t.Base]
		if loc.MustDrop {
			mustDropIDs = append(mustDropIDs, t.Base)
		}
		if isErrorType(loc.Type) {
			errIDs = append(errIDs, t.Base)
		}
	}
	if len(errIDs) == 0 || len(mustDropIDs) == 0 {
		return
	}
	for _, errID := range errIDs {
		b.errGuards[errID] = append([]LocalID(nil), mustDropIDs...)
	}
}

func isErrorType(t types.Type) bool {
	if t == nil {
		return false
	}
	errObj := types.Universe.Lookup("error")
	if errObj == nil {
		return false
	}
	return types.Identical(t, errObj.Type())
}

func (b *builder) lowerIndexSubexprs(expr ast.Expr) {
	switch e := unwrapParens(expr).(type) {
	case *ast.IndexExpr:
		b.lowerIndexSubexprs(e.X)
		b.lowerExpr(e.Index)
	case *ast.SelectorExpr:
		b.lowerIndexSubexprs(e.X)
	case *ast.StarExpr:
		b.lowerIndexSubexprs(e.X)
	}
}

func (b *builder) lowerExprStmt(s *ast.ExprStmt) {
	if call, ok := unwrapParens(s.X).(*ast.CallExpr); ok {
		targets := b.materializeDiscardedMustDropTargets(call, nil)
		b.lowerCall(call, targets)
		return
	}
	b.lowerExpr(s.X)
}

func (b *builder) lowerDeferStmt(s *ast.DeferStmt) {
	if s.Call == nil {
		return
	}
	if p, ok := b.placeOf(s.Call.Fun); ok && len(p.Projections) == 0 {
		if mv, hasMV := b.methodVals[p.Base]; hasMV {
			if b.isDropMethod(mv.recvPlace.Base, mv.recvType, mv.sel, mv.methodName) {
				b.emit(&StmtDrop{
					Place:    mv.recvPlace,
					Explicit: true,
					Deferred: true,
					Reason:   "defer " + mv.methodName + "()",
					Pos:      s.Pos(),
				})
				return
			}
		}
	}
	if selExpr, ok := unwrapParens(s.Call.Fun).(*ast.SelectorExpr); ok {
		if sel, ok := b.info.Selections[selExpr]; ok && sel.Kind() == types.MethodVal {
			if recvPlace, hasRecv := b.placeOf(selExpr.X); hasRecv {
				methodName := selExpr.Sel.Name
				if b.isDropMethod(recvPlace.Base, sel.Recv(), sel, methodName) {
					b.emit(&StmtDrop{
						Place:    recvPlace,
						Explicit: true,
						Deferred: true,
						Reason:   "defer " + methodName + "()",
						Pos:      s.Pos(),
					})
					return
				}
			}
		}
	}
	// Handle `defer func(...) { ... }(...)`: only mark an outer MustDrop local
	// as deferred-dropped if every exit path through the closure body drops it.
	if fl, ok := unwrapParens(s.Call.Fun).(*ast.FuncLit); ok && fl.Body != nil {
		for _, arg := range s.Call.Args {
			b.lowerExpr(arg)
		}
		candidates := make(map[LocalID]bool)
		ast.Inspect(fl.Body, func(n ast.Node) bool {
			if id, ok := b.dropCallLocal(n); ok {
				candidates[id] = true
			}
			return true
		})
		for id := range candidates {
			if drops, _ := b.stmtsAlwaysDrop(fl.Body.List, id); drops {
				b.emit(&StmtDrop{
					Place:    LocalPlace(id),
					Explicit: true,
					Deferred: true,
					Reason:   "defer func()",
					Pos:      s.Pos(),
				})
			}
		}
		b.buildClosureFunc(fl)
		return
	}
	b.lowerCall(s.Call, nil)
}

func (b *builder) dropCallLocal(n ast.Node) (LocalID, bool) {
	call, ok := n.(*ast.CallExpr)
	if !ok {
		return 0, false
	}
	selExpr, ok := unwrapParens(call.Fun).(*ast.SelectorExpr)
	if !ok {
		return 0, false
	}
	sel, ok := b.info.Selections[selExpr]
	if !ok || sel.Kind() != types.MethodVal {
		return 0, false
	}
	recvPlace, hasRecv := b.placeOf(selExpr.X)
	if !hasRecv || len(recvPlace.Projections) > 0 {
		return 0, false
	}
	loc := b.fn.Locals[recvPlace.Base]
	if loc.MustDrop && b.isDropMethod(recvPlace.Base, sel.Recv(), sel, selExpr.Sel.Name) {
		return recvPlace.Base, true
	}
	return 0, false
}

func (b *builder) exprDirectlyDrops(expr ast.Expr, id LocalID) bool {
	if expr == nil {
		return false
	}
	if got, ok := b.dropCallLocal(unwrapParens(expr)); ok && got == id {
		return true
	}
	switch e := unwrapParens(expr).(type) {
	case *ast.BinaryExpr:
		// Only LHS is guaranteed to run under short-circuiting && / ||;
		// for non-short-circuiting ops both operands run.
		if b.exprDirectlyDrops(e.X, id) {
			return true
		}
		if e.Op != token.LAND && e.Op != token.LOR {
			return b.exprDirectlyDrops(e.Y, id)
		}
	case *ast.UnaryExpr:
		return b.exprDirectlyDrops(e.X, id)
	}
	return false
}

func (b *builder) simpleStmtDirectlyDrops(stmt ast.Stmt, id LocalID) bool {
	switch st := stmt.(type) {
	case *ast.ExprStmt:
		return b.exprDirectlyDrops(st.X, id)
	case *ast.AssignStmt:
		for _, rhs := range st.Rhs {
			if b.exprDirectlyDrops(rhs, id) {
				return true
			}
		}
	case *ast.DeferStmt:
		if st.Call != nil {
			if got, ok := b.dropCallLocal(st.Call); ok && got == id {
				return true
			}
		}
	case *ast.ReturnStmt:
		for _, res := range st.Results {
			if b.exprDirectlyDrops(res, id) {
				return true
			}
		}
	}
	return false
}

// stmtsAlwaysDrop reports whether every path through stmts drops id before
// exiting (and whether stmts unconditionally returns/terminates).
func (b *builder) stmtsAlwaysDrop(stmts []ast.Stmt, id LocalID) (drops bool, terminates bool) {
	for _, stmt := range stmts {
		switch st := stmt.(type) {
		case *ast.ReturnStmt:
			return b.simpleStmtDirectlyDrops(st, id), true
		case *ast.ExprStmt, *ast.AssignStmt, *ast.DeferStmt:
			if b.simpleStmtDirectlyDrops(st, id) {
				return true, false
			}
		case *ast.BlockStmt:
			d, term := b.stmtsAlwaysDrop(st.List, id)
			if d {
				return true, term
			}
			if term {
				return false, true
			}
		case *ast.IfStmt:
			if st.Init != nil && b.simpleStmtDirectlyDrops(st.Init, id) {
				return true, false
			}
			if b.exprDirectlyDrops(st.Cond, id) {
				return true, false
			}
			td, tterm := b.stmtsAlwaysDrop(st.Body.List, id)
			ed, eterm := false, false
			if st.Else != nil {
				switch eb := st.Else.(type) {
				case *ast.BlockStmt:
					ed, eterm = b.stmtsAlwaysDrop(eb.List, id)
				default:
					ed, eterm = b.stmtsAlwaysDrop([]ast.Stmt{eb}, id)
				}
			}
			if td && ed {
				return true, tterm && eterm
			}
			if (tterm && !td) || (eterm && !ed) {
				return false, true
			}
		case *ast.SwitchStmt:
			if st.Init != nil && b.simpleStmtDirectlyDrops(st.Init, id) {
				return true, false
			}
			if b.exprDirectlyDrops(st.Tag, id) {
				return true, false
			}
			if st.Body != nil {
				hasDefault := false
				allDrop := len(st.Body.List) > 0
				allTerm := len(st.Body.List) > 0
				for _, clause := range st.Body.List {
					cc, ok := clause.(*ast.CaseClause)
					if !ok {
						continue
					}
					if cc.List == nil {
						hasDefault = true
					}
					cd, cterm := b.stmtsAlwaysDrop(cc.Body, id)
					if cterm && !cd {
						return false, true
					}
					if !cd {
						allDrop = false
					}
					if !cterm {
						allTerm = false
					}
				}
				if hasDefault && allDrop {
					return true, allTerm
				}
			}
		}
	}
	return false, false
}

func (b *builder) isDropMethod(localID LocalID, recvType types.Type, sel *types.Selection, methodName string) bool {
	loc := b.fn.Locals[localID]
	for _, dm := range loc.DropMethods {
		if dm == methodName {
			return true
		}
	}
	if methodName == "Drop" {
		if pkgPath, typeName, _ := namedTypeInfo(recvType); isOwnPkgPath(pkgPath) && typeName == "Own" {
			return true
		}
	}
	if spec, ok := b.lookupMethodSpec(recvType, sel, methodName); ok {
		if spec.Receiver == schema.ModeMove && (methodName == "Close" || methodName == "Stop") {
			return true
		}
	}
	return false
}

func (b *builder) lowerGoStmt(s *ast.GoStmt) {
	if s.Call == nil {
		return
	}
	seen := make(map[LocalID]bool)
	var captured []Place

	ast.Inspect(s.Call, func(n ast.Node) bool {
		ident, ok := n.(*ast.Ident)
		if !ok || ident.Name == "_" {
			return true
		}
		obj := b.info.ObjectOf(ident)
		v, ok := obj.(*types.Var)
		if !ok {
			return true
		}
		if id, exists := b.vars[v]; exists && !seen[id] {
			seen[id] = true
			captured = append(captured, LocalPlace(id))
		}
		return true
	})

	b.emit(&StmtSpawn{
		Captured: captured,
		Pos:      s.Pos(),
	})

	if fl, ok := unwrapParens(s.Call.Fun).(*ast.FuncLit); ok {
		b.buildClosureFunc(fl)
	}
}

func (b *builder) lowerIfStmt(s *ast.IfStmt) {
	if s.Init != nil {
		b.lowerStmt(s.Init, "")
		if b.isTerminated() {
			return
		}
	}
	b.lowerExpr(s.Cond)

	thenBB := b.fn.NewBlock("if.then")
	afterBB := b.fn.NewBlock("if.after")

	guarded, errOnThen := b.matchErrGuard(s.Cond)

	if s.Else != nil {
		elseBB := b.fn.NewBlock("if.else")
		b.terminate(&TermBranch{True: thenBB, False: elseBB})

		b.cur = thenBB
		if errOnThen {
			for _, resID := range guarded {
				b.emit(&StmtDrop{Place: LocalPlace(resID), Explicit: false, Reason: "unacquired on error path", Pos: s.Pos()})
			}
		}
		b.lowerBlockStmt(s.Body)
		if !b.isTerminated() {
			b.terminate(&TermGoto{Target: afterBB})
		}

		b.cur = elseBB
		if len(guarded) > 0 && !errOnThen {
			for _, resID := range guarded {
				b.emit(&StmtDrop{Place: LocalPlace(resID), Explicit: false, Reason: "unacquired on error path", Pos: s.Pos()})
			}
		}
		b.lowerStmt(s.Else, "")
		if !b.isTerminated() {
			b.terminate(&TermGoto{Target: afterBB})
		}
	} else {
		b.terminate(&TermBranch{True: thenBB, False: afterBB})

		b.cur = thenBB
		if errOnThen {
			for _, resID := range guarded {
				b.emit(&StmtDrop{Place: LocalPlace(resID), Explicit: false, Reason: "unacquired on error path", Pos: s.Pos()})
			}
		}
		b.lowerBlockStmt(s.Body)
		if !b.isTerminated() {
			b.terminate(&TermGoto{Target: afterBB})
		}
	}

	b.cur = afterBB
}

// matchErrGuard checks whether cond is `err != nil` (returns guarded, true) or
// `err == nil` (returns guarded, false) for an error local guarding MustDrop resources.
func (b *builder) matchErrGuard(cond ast.Expr) ([]LocalID, bool) {
	bin, ok := unwrapParens(cond).(*ast.BinaryExpr)
	if !ok || (bin.Op != token.NEQ && bin.Op != token.EQL) {
		return nil, false
	}
	var errIdent *ast.Ident
	if isNilIdent(bin.Y) {
		errIdent, _ = unwrapParens(bin.X).(*ast.Ident)
	} else if isNilIdent(bin.X) {
		errIdent, _ = unwrapParens(bin.Y).(*ast.Ident)
	}
	if errIdent == nil {
		return nil, false
	}
	p, ok := b.placeOf(errIdent)
	if !ok || len(p.Projections) > 0 {
		return nil, false
	}
	guarded := b.errGuards[p.Base]
	if len(guarded) == 0 {
		return nil, false
	}
	return guarded, bin.Op == token.NEQ
}

func isNilIdent(e ast.Expr) bool {
	id, ok := unwrapParens(e).(*ast.Ident)
	return ok && id.Name == "nil"
}

func (b *builder) lowerForStmt(s *ast.ForStmt, label string) {
	if s.Init != nil {
		b.lowerStmt(s.Init, "")
		if b.isTerminated() {
			return
		}
	}

	condBB := b.fn.NewBlock("for.cond")
	bodyBB := b.fn.NewBlock("for.body")
	var postBB BlockID = -1
	continueBB := condBB
	if s.Post != nil {
		postBB = b.fn.NewBlock("for.post")
		continueBB = postBB
	}
	exitBB := b.fn.NewBlock("for.exit")

	b.terminate(&TermGoto{Target: condBB})

	b.cur = condBB
	if s.Cond != nil {
		b.lowerExpr(s.Cond)
		b.terminate(&TermBranch{True: bodyBB, False: exitBB})
	} else {
		b.terminate(&TermGoto{Target: bodyBB})
	}

	b.targets = append(b.targets, branchTarget{
		label:      label,
		breakBB:    exitBB,
		continueBB: continueBB,
	})

	b.cur = bodyBB
	b.lowerBlockStmt(s.Body)
	if !b.isTerminated() {
		b.terminate(&TermGoto{Target: continueBB})
	}

	b.targets = b.targets[:len(b.targets)-1]

	if postBB >= 0 {
		b.cur = postBB
		b.lowerStmt(s.Post, "")
		if !b.isTerminated() {
			b.terminate(&TermGoto{Target: condBB})
		}
	}

	b.cur = exitBB
}

func (b *builder) lowerRangeStmt(s *ast.RangeStmt, label string) {
	b.lowerExpr(s.X)

	headerBB := b.fn.NewBlock("range.header")
	bodyBB := b.fn.NewBlock("range.body")
	exitBB := b.fn.NewBlock("range.exit")

	b.terminate(&TermGoto{Target: headerBB})

	b.cur = headerBB
	b.terminate(&TermBranch{True: bodyBB, False: exitBB})

	b.targets = append(b.targets, branchTarget{
		label:      label,
		breakBB:    exitBB,
		continueBB: headerBB,
	})

	b.cur = bodyBB
	b.initRangeVar(s.Key, s.Tok == token.DEFINE)
	b.initRangeVar(s.Value, s.Tok == token.DEFINE)
	b.lowerBlockStmt(s.Body)
	if !b.isTerminated() {
		b.terminate(&TermGoto{Target: headerBB})
	}

	b.targets = b.targets[:len(b.targets)-1]
	b.cur = exitBB
}

func (b *builder) initRangeVar(expr ast.Expr, isDef bool) {
	if expr == nil {
		return
	}
	if ident, ok := expr.(*ast.Ident); ok {
		if ident.Name == "_" {
			return
		}
		if isDef {
			if v, ok := b.info.Defs[ident].(*types.Var); ok {
				id := b.ensureVar(v, ident.Pos(), false)
				b.emit(&StmtInit{Target: LocalPlace(id), Pos: ident.Pos()})
				return
			}
		}
	}
	if p, ok := b.placeOf(expr); ok {
		b.emit(&StmtInit{Target: p, Pos: expr.Pos()})
	}
}

func (b *builder) lowerSwitchStmt(s *ast.SwitchStmt, label string) {
	if s.Init != nil {
		b.lowerStmt(s.Init, "")
		if b.isTerminated() {
			return
		}
	}
	if s.Tag != nil {
		b.lowerExpr(s.Tag)
	}
	b.lowerSwitchBody(s.Body, label)
}

func (b *builder) lowerTypeSwitchStmt(s *ast.TypeSwitchStmt, label string) {
	if s.Init != nil {
		b.lowerStmt(s.Init, "")
		if b.isTerminated() {
			return
		}
	}
	if s.Assign != nil {
		switch a := s.Assign.(type) {
		case *ast.AssignStmt:
			if len(a.Rhs) > 0 {
				if ta, ok := unwrapParens(a.Rhs[0]).(*ast.TypeAssertExpr); ok {
					b.lowerExpr(ta.X)
				}
			}
		case *ast.ExprStmt:
			if ta, ok := unwrapParens(a.X).(*ast.TypeAssertExpr); ok {
				b.lowerExpr(ta.X)
			}
		}
	}
	b.lowerSwitchBody(s.Body, label)
}

func (b *builder) lowerSwitchBody(body *ast.BlockStmt, label string) {
	exitBB := b.fn.NewBlock("switch.exit")
	if body == nil || len(body.List) == 0 {
		b.terminate(&TermGoto{Target: exitBB})
		b.cur = exitBB
		return
	}

	clauses := make([]*ast.CaseClause, 0, len(body.List))
	caseBBs := make([]BlockID, 0, len(body.List))
	hasDefault := false
	for i, st := range body.List {
		cc, ok := st.(*ast.CaseClause)
		if !ok {
			continue
		}
		clauses = append(clauses, cc)
		if cc.List == nil {
			hasDefault = true
			caseBBs = append(caseBBs, b.fn.NewBlock("switch.default"))
		} else {
			caseBBs = append(caseBBs, b.fn.NewBlock(fmt.Sprintf("switch.case%d", i)))
		}
	}

	switchTargets := make([]BlockID, len(caseBBs))
	copy(switchTargets, caseBBs)
	if !hasDefault {
		switchTargets = append(switchTargets, exitBB)
	}
	b.terminate(&TermSwitch{Targets: switchTargets})

	b.targets = append(b.targets, branchTarget{
		label:      label,
		breakBB:    exitBB,
		continueBB: -1,
	})

	prevFallthrough := b.fallthroughB
	for i, cc := range clauses {
		b.cur = caseBBs[i]
		if i+1 < len(caseBBs) {
			b.fallthroughB = caseBBs[i+1]
		} else {
			b.fallthroughB = exitBB
		}
		// Register implicit type-switch variable if any.
		if obj, ok := b.info.Implicits[cc].(*types.Var); ok {
			id := b.ensureVar(obj, cc.Pos(), false)
			b.emit(&StmtInit{Target: LocalPlace(id), Pos: cc.Pos()})
		}
		for _, e := range cc.List {
			b.lowerExpr(e)
		}
		for _, st := range cc.Body {
			if b.isTerminated() {
				break
			}
			b.lowerStmt(st, "")
		}
		if !b.isTerminated() {
			b.terminate(&TermGoto{Target: exitBB})
		}
	}
	b.fallthroughB = prevFallthrough

	b.targets = b.targets[:len(b.targets)-1]
	b.cur = exitBB
}

func (b *builder) lowerSelectStmt(s *ast.SelectStmt, label string) {
	exitBB := b.fn.NewBlock("select.exit")
	if s.Body == nil || len(s.Body.List) == 0 {
		b.terminate(&TermGoto{Target: exitBB})
		b.cur = exitBB
		return
	}

	clauses := make([]*ast.CommClause, 0, len(s.Body.List))
	caseBBs := make([]BlockID, 0, len(s.Body.List))
	for i, st := range s.Body.List {
		cc, ok := st.(*ast.CommClause)
		if !ok {
			continue
		}
		clauses = append(clauses, cc)
		if cc.Comm == nil {
			caseBBs = append(caseBBs, b.fn.NewBlock("select.default"))
		} else {
			caseBBs = append(caseBBs, b.fn.NewBlock(fmt.Sprintf("select.case%d", i)))
		}
	}

	b.terminate(&TermSwitch{Targets: caseBBs})

	b.targets = append(b.targets, branchTarget{
		label:      label,
		breakBB:    exitBB,
		continueBB: -1,
	})

	for i, cc := range clauses {
		b.cur = caseBBs[i]
		if cc.Comm != nil {
			b.lowerStmt(cc.Comm, "")
		}
		for _, st := range cc.Body {
			if b.isTerminated() {
				break
			}
			b.lowerStmt(st, "")
		}
		if !b.isTerminated() {
			b.terminate(&TermGoto{Target: exitBB})
		}
	}

	b.targets = b.targets[:len(b.targets)-1]
	b.cur = exitBB
}

func (b *builder) lowerReturnStmt(s *ast.ReturnStmt) {
	var vals []Place
	if len(s.Results) == 0 {
		for _, id := range b.namedResults {
			vals = append(vals, LocalPlace(id))
		}
	} else {
		prevInReturn := b.inReturn
		b.inReturn = true
		for _, res := range s.Results {
			if p, ok := b.placeOf(res); ok {
				vals = append(vals, p)
				continue
			}
			// Materialize non-place return expressions (e.g. `return x.Borrow()` or `return &x`)
			// into a temporary so dangling borrow analysis sees the returned loan.
			t := b.info.TypeOf(res)
			tmp := b.newTemp(t, KindCopy, res.Pos())
			tp := LocalPlace(tmp)
			b.lowerExprInto(res, &tp)
			vals = append(vals, tp)
		}
		b.inReturn = prevInReturn
	}
	b.emit(&StmtReturn{Values: vals, Pos: s.Pos()})
	b.terminate(&TermReturn{})
}

func (b *builder) lowerIncDecStmt(s *ast.IncDecStmt) {
	b.lowerIndexSubexprs(s.X)
	if p, ok := b.writeTargetPlaceOf(s.X); ok {
		b.emit(&StmtWrite{Place: p, Pos: s.Pos()})
		return
	}
	b.lowerExpr(s.X)
}

func (b *builder) lowerBranchStmt(s *ast.BranchStmt) {
	switch s.Tok {
	case token.BREAK:
		lbl := ""
		if s.Label != nil {
			lbl = s.Label.Name
		}
		for i := len(b.targets) - 1; i >= 0; i-- {
			if lbl == "" || b.targets[i].label == lbl {
				b.terminate(&TermGoto{Target: b.targets[i].breakBB})
				return
			}
		}
	case token.CONTINUE:
		lbl := ""
		if s.Label != nil {
			lbl = s.Label.Name
		}
		for i := len(b.targets) - 1; i >= 0; i-- {
			if b.targets[i].continueBB < 0 {
				continue
			}
			if lbl == "" || b.targets[i].label == lbl {
				b.terminate(&TermGoto{Target: b.targets[i].continueBB})
				return
			}
		}
	case token.FALLTHROUGH:
		if b.fallthroughB >= 0 {
			b.terminate(&TermGoto{Target: b.fallthroughB})
		}
	}
}

// lowerValueArg lowers an expression being stored into a field, slice, channel,
// or passed by value: moves owned places, flags escaping Mut.Ptr(), otherwise lowers as a normal expression.
func (b *builder) lowerValueArg(expr ast.Expr, reason string) {
	if p, ok := b.placeOf(expr); ok {
		if b.fn.Locals[p.Base].Kind == KindOwned {
			b.emit(&StmtMove{Place: p, Reason: reason, Pos: expr.Pos()})
			return
		}
		b.emit(&StmtRead{Place: p, Pos: expr.Pos()})
		return
	}
	if b.tryLowerMutPtrEscape(expr) {
		return
	}
	b.lowerExpr(expr)
}

// tryLowerMutPtrEscape detects a direct `m.Ptr()` call on own.Mut[T] in an
// escaping context (e.g., passed as a function argument or stored into a field)
// and emits StmtWrite + StmtRawPtrEscape.
func (b *builder) tryLowerMutPtrEscape(expr ast.Expr) bool {
	call, ok := unwrapParens(expr).(*ast.CallExpr)
	if !ok {
		return false
	}
	selExpr, ok := unwrapParens(call.Fun).(*ast.SelectorExpr)
	if !ok || selExpr.Sel.Name != "Ptr" {
		return false
	}
	sel, ok := b.info.Selections[selExpr]
	if !ok || sel.Kind() != types.MethodVal {
		return false
	}
	pkgPath, typeName, _ := namedTypeInfo(sel.Recv())
	if !isOwnPkgPath(pkgPath) || typeName != "Mut" {
		return false
	}
	recvPlace, hasRecv := b.resolveOrMaterializePlace(selExpr.X)
	if !hasRecv {
		return false
	}
	b.emit(&StmtWrite{Place: recvPlace, Pos: call.Pos()})
	b.emit(&StmtRawPtrEscape{Place: recvPlace, Pos: call.Pos()})
	return true
}

// lowerExprInto lowers rhs and binds its result into target.
func (b *builder) lowerExprInto(rhs ast.Expr, target *Place) {
	rhs = unwrapParens(rhs)

	if target != nil && len(target.Projections) == 0 {
		delete(b.methodVals, target.Base)
	}

	// Method value binding: `closeFile := f.Close` — record the bound receiver
	// and method selection so invoking `closeFile()` enforces the method's contract.
	if selExpr, ok := rhs.(*ast.SelectorExpr); ok && target != nil && len(target.Projections) == 0 {
		if sel, ok := b.info.Selections[selExpr]; ok && sel.Kind() == types.MethodVal {
			if recvPlace, hasRecv := b.resolveOrMaterializePlace(selExpr.X); hasRecv {
				ownType := ""
				if pkgPath, typeName, _ := namedTypeInfo(sel.Recv()); isOwnPkgPath(pkgPath) {
					ownType = typeName
				}
				b.methodVals[target.Base] = boundMethodVal{
					recvPlace:  recvPlace,
					recvType:   sel.Recv(),
					sel:        sel,
					methodName: selExpr.Sel.Name,
					ownType:    ownType,
				}
				b.emit(&StmtInit{Target: *target, Pos: rhs.Pos()})
				return
			}
		}
	}

	if call, ok := rhs.(*ast.CallExpr); ok {
		b.lowerCall(call, []*Place{target})
		return
	}

	// Address-of `&x` or `&s.Field`: native Go pointer borrow, or `&View{...}`.
	if unary, ok := rhs.(*ast.UnaryExpr); ok && unary.Op == token.AND {
		if p, ok := b.placeOf(unary.X); ok {
			b.addBorrow(target.Base, p, BorrowMut, rhs.Pos())
			return
		}
		if lit, ok := unwrapParens(unary.X).(*ast.CompositeLit); ok {
			b.lowerCompositeLitInto(lit, target)
			return
		}
		b.lowerExpr(unary.X)
		b.emit(&StmtInit{Target: *target, Pos: rhs.Pos()})
		return
	}

	// Struct/composite literal: track borrows stored inside fields.
	if lit, ok := rhs.(*ast.CompositeLit); ok {
		b.lowerCompositeLitInto(lit, target)
		return
	}

	// Non-`go` closure literal assigned to a variable or returned: track captured borrows.
	if fl, ok := rhs.(*ast.FuncLit); ok {
		b.lowerFuncLitInto(fl, target)
		return
	}

	// Plain place assignment: `b := a` or `b = a`.
	// Both Owned values and exclusive Mut handles are move-only (like Rust `&mut T`).
	if srcPlace, ok := b.placeOf(rhs); ok {
		if len(srcPlace.Projections) == 0 && len(target.Projections) == 0 {
			if mv, hasMV := b.methodVals[srcPlace.Base]; hasMV {
				b.methodVals[target.Base] = mv
			}
		}
		srcKind := b.fn.Locals[srcPlace.Base].Kind
		isMove := srcKind == KindOwned || srcKind == KindMut
		if (srcKind == KindRef || srcKind == KindMut) && b.fn.Locals[target.Base].Kind == KindCopy {
			b.fn.Locals[target.Base].Kind = srcKind
		}
		b.emit(&StmtAssign{
			Target: *target,
			Source: srcPlace,
			IsMove: isMove,
			Pos:    rhs.Pos(),
		})
		return
	}

	// Binary/unary expressions, slices, type assertions, etc.
	b.lowerExpr(rhs)
	b.emit(&StmtInit{Target: *target, Pos: rhs.Pos()})
}

func (b *builder) lowerCompositeLitInto(lit *ast.CompositeLit, target *Place) {
	type borrowElem struct {
		local LocalID
		kind  BorrowKind
		pos   token.Pos
	}
	var borrows []borrowElem

	lowerElem := func(expr ast.Expr) {
		elemType := b.info.TypeOf(expr)
		elemKind, _, _ := classifyType(elemType, b.reg)
		if p, ok := b.placeOf(expr); ok {
			locKind := b.fn.Locals[p.Base].Kind
			if locKind == KindRef || locKind == KindMut || elemKind == KindRef || elemKind == KindMut {
				bkind := BorrowShared
				if locKind == KindMut || elemKind == KindMut {
					bkind = BorrowMut
				}
				borrows = append(borrows, borrowElem{local: p.Base, kind: bkind, pos: expr.Pos()})
				b.emit(&StmtRead{Place: p, Pos: expr.Pos()})
				return
			}
			b.lowerValueArg(expr, "composite literal")
			return
		}
		if elemKind == KindRef || elemKind == KindMut {
			tmp := b.newTemp(elemType, elemKind, expr.Pos())
			tp := LocalPlace(tmp)
			b.lowerExprInto(expr, &tp)
			bkind := BorrowShared
			if elemKind == KindMut {
				bkind = BorrowMut
			}
			borrows = append(borrows, borrowElem{local: tmp, kind: bkind, pos: expr.Pos()})
			return
		}
		b.lowerValueArg(expr, "composite literal")
	}

	for _, elt := range lit.Elts {
		if kv, ok := elt.(*ast.KeyValueExpr); ok {
			if _, isIdent := kv.Key.(*ast.Ident); !isIdent {
				b.lowerExpr(kv.Key)
			}
			lowerElem(kv.Value)
		} else {
			lowerElem(elt)
		}
	}

	if len(borrows) == 0 {
		b.emit(&StmtInit{Target: *target, Pos: lit.Pos()})
		return
	}
	for i, be := range borrows {
		b.addReborrowMerge(target.Base, be.local, be.kind, be.pos, i > 0)
	}
}

func (b *builder) lowerFuncLitInto(fl *ast.FuncLit, target *Place) {
	b.buildClosureFunc(fl)
	if fl.Body == nil {
		b.emit(&StmtInit{Target: *target, Pos: fl.Pos()})
		return
	}
	seen := make(map[LocalID]bool)
	var capturedBorrows []LocalID
	ast.Inspect(fl.Body, func(n ast.Node) bool {
		ident, ok := n.(*ast.Ident)
		if !ok || ident.Name == "_" {
			return true
		}
		if v, ok := b.info.ObjectOf(ident).(*types.Var); ok {
			if id, exists := b.vars[v]; exists && !seen[id] {
				seen[id] = true
				loc := b.fn.Locals[id]
				if loc.Kind == KindRef || loc.Kind == KindMut {
					capturedBorrows = append(capturedBorrows, id)
				}
				b.emit(&StmtRead{Place: LocalPlace(id), Pos: ident.Pos()})
			}
		}
		return true
	})

	if len(capturedBorrows) == 0 {
		b.emit(&StmtInit{Target: *target, Pos: fl.Pos()})
		return
	}
	for i, srcID := range capturedBorrows {
		bkind := BorrowShared
		if b.fn.Locals[srcID].Kind == KindMut {
			bkind = BorrowMut
		}
		b.addReborrowMerge(target.Base, srcID, bkind, fl.Pos(), i > 0)
	}
}

// lowerExpr lowers an expression for its reads, writes, moves, and nested calls.
func (b *builder) lowerExpr(expr ast.Expr) {
	if expr == nil {
		return
	}
	expr = unwrapParens(expr)
	switch e := expr.(type) {
	case *ast.Ident:
		if p, ok := b.placeOf(e); ok {
			b.emit(&StmtRead{Place: p, Pos: e.Pos()})
		}
	case *ast.SelectorExpr:
		if p, ok := b.placeOf(e); ok {
			b.emit(&StmtRead{Place: p, Pos: e.Pos()})
			return
		}
		b.lowerExpr(e.X)
	case *ast.CallExpr:
		b.lowerCall(e, nil)
	case *ast.UnaryExpr:
		if e.Op == token.AND {
			if p, ok := b.placeOf(e.X); ok {
				b.emit(&StmtRead{Place: p, Pos: e.Pos()})
				return
			}
		}
		b.lowerExpr(e.X)
	case *ast.BinaryExpr:
		b.lowerExpr(e.X)
		b.lowerExpr(e.Y)
	case *ast.StarExpr:
		if p, ok := b.placeOf(e); ok {
			b.emit(&StmtRead{Place: p, Pos: e.Pos()})
			return
		}
		b.lowerExpr(e.X)
	case *ast.IndexExpr:
		b.lowerExpr(e.Index)
		if p, ok := b.placeOf(e); ok {
			b.emit(&StmtRead{Place: p, Pos: e.Pos()})
			return
		}
		b.lowerExpr(e.X)
	case *ast.SliceExpr:
		b.lowerExpr(e.X)
		b.lowerExpr(e.Low)
		b.lowerExpr(e.High)
		b.lowerExpr(e.Max)
	case *ast.TypeAssertExpr:
		b.lowerExpr(e.X)
	case *ast.CompositeLit:
		for _, elt := range e.Elts {
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				if _, isIdent := kv.Key.(*ast.Ident); !isIdent {
					b.lowerExpr(kv.Key)
				}
				b.lowerValueArg(kv.Value, "composite literal")
			} else {
				b.lowerValueArg(elt, "composite literal")
			}
		}
	case *ast.FuncLit:
		b.buildClosureFunc(e)
		// Record reads of any outer locals captured by an inline closure.
		seen := make(map[LocalID]bool)
		ast.Inspect(e.Body, func(n ast.Node) bool {
			ident, ok := n.(*ast.Ident)
			if !ok || ident.Name == "_" {
				return true
			}
			if v, ok := b.info.ObjectOf(ident).(*types.Var); ok {
				if id, exists := b.vars[v]; exists && !seen[id] {
					seen[id] = true
					b.emit(&StmtRead{Place: LocalPlace(id), Pos: ident.Pos()})
				}
			}
			return true
		})
	}
}

// lowerCall lowers a function or method call into IR, handling:
//  1. `own` package intrinsics
//  2. `schema.Registry` specifications
//  3. User-defined Go functions and methods via `go/types`
func (b *builder) lowerCall(call *ast.CallExpr, targets []*Place) {
	// 1. Check `own` package intrinsics.
	if b.tryLowerOwnCall(call, targets) {
		return
	}

	// 2. Check schema registry for methods and package functions.
	if b.tryLowerSchemaCall(call, targets) {
		return
	}

	// 3. Fallback: user-defined Go function/method or builtin/closure call.
	b.lowerUserCall(call, targets)
}

func (b *builder) tryLowerOwnCall(call *ast.CallExpr, targets []*Place) bool {
	// Check method calls on own.Own[T], own.Ref[T], own.Mut[T], own.Shared[T].
	if selExpr, ok := unwrapParens(call.Fun).(*ast.SelectorExpr); ok {
		if sel, ok := b.info.Selections[selExpr]; ok && sel.Kind() == types.MethodVal {
			pkgPath, typeName, _ := namedTypeInfo(sel.Recv())
			if isOwnPkgPath(pkgPath) {
				return b.lowerOwnMethod(call, selExpr, typeName, selExpr.Sel.Name, targets)
			}
		}
	}

	// Check bound method values on `own` types (e.g. `dropFn := x.Drop; dropFn()`).
	if p, ok := b.placeOf(call.Fun); ok && len(p.Projections) == 0 {
		if mv, hasMV := b.methodVals[p.Base]; hasMV && mv.ownType != "" {
			b.emit(&StmtRead{Place: p, Pos: call.Fun.Pos()})
			return b.lowerOwnMethodWithRecv(call, mv.recvPlace, mv.ownType, mv.methodName, targets)
		}
	}

	// Check package-level functions in `own` (handling generic IndexExpr / IndexListExpr).
	fnObj, _ := b.calleeFunc(call.Fun)
	if fnObj != nil && fnObj.Pkg() != nil && isOwnPkgPath(fnObj.Pkg().Path()) {
		return b.lowerOwnFunc(call, fnObj.Name(), targets)
	}

	return false
}

func (b *builder) isEscapingTarget(target *Place) bool {
	if target == nil {
		return false
	}
	return !b.fn.Locals[target.Base].IsTemp || b.inReturn
}

func (b *builder) maybeEmitShallowCopy(call *ast.CallExpr, recvPlace Place, target *Place) {
	if !b.isEscapingTarget(target) {
		return
	}
	if callType := b.info.TypeOf(call); ContainsRefType(callType) {
		b.emit(&StmtShallowCopy{
			Place:    recvPlace,
			TypeName: callType.String(),
			Pos:      call.Pos(),
		})
	}
}

func (b *builder) lowerOwnMethod(call *ast.CallExpr, selExpr *ast.SelectorExpr, typeName, methodName string, targets []*Place) bool {
	recvPlace, hasRecv := b.resolveOrMaterializePlace(selExpr.X)
	if !hasRecv {
		return false
	}
	return b.lowerOwnMethodWithRecv(call, recvPlace, typeName, methodName, targets)
}

func (b *builder) lowerOwnMethodWithRecv(call *ast.CallExpr, recvPlace Place, typeName, methodName string, targets []*Place) bool {
	var firstTarget *Place
	if len(targets) > 0 {
		firstTarget = targets[0]
	}

	switch typeName {
	case "Own":
		switch methodName {
		case "Borrow":
			tgt := b.targetOrTemp(firstTarget, b.info.TypeOf(call), KindRef, call.Pos())
			b.addBorrow(tgt, recvPlace, BorrowShared, call.Pos())
			return true
		case "BorrowMut":
			tgt := b.targetOrTemp(firstTarget, b.info.TypeOf(call), KindMut, call.Pos())
			b.addBorrow(tgt, recvPlace, BorrowMut, call.Pos())
			return true
		case "Get":
			b.emit(&StmtRead{Place: recvPlace, Pos: call.Pos()})
			b.maybeEmitShallowCopy(call, recvPlace, firstTarget)
			if firstTarget != nil {
				b.emit(&StmtInit{Target: *firstTarget, Pos: call.Pos()})
			}
			return true
		case "Set":
			if len(call.Args) > 0 {
				b.lowerValueArg(call.Args[0], "Set()")
			}
			b.emit(&StmtWrite{Place: recvPlace, Pos: call.Pos()})
			return true
		case "Replace":
			if len(call.Args) > 0 {
				b.lowerValueArg(call.Args[0], "Replace()")
			}
			b.emit(&StmtWrite{Place: recvPlace, Pos: call.Pos()})
			if firstTarget != nil {
				b.emit(&StmtInit{Target: *firstTarget, Pos: call.Pos()})
			}
			return true
		case "IntoInner":
			b.emit(&StmtMove{Place: recvPlace, Reason: "IntoInner()", Pos: call.Pos()})
			if firstTarget != nil {
				b.emit(&StmtInit{Target: *firstTarget, Pos: call.Pos()})
			}
			return true
		case "Drop":
			b.emit(&StmtDrop{Place: recvPlace, Explicit: true, Reason: "Drop()", Pos: call.Pos()})
			return true
		}

	case "Ref":
		switch methodName {
		case "Deref":
			b.emit(&StmtRead{Place: recvPlace, Pos: call.Pos()})
			b.maybeEmitShallowCopy(call, recvPlace, firstTarget)
			if firstTarget != nil {
				b.emit(&StmtInit{Target: *firstTarget, Pos: call.Pos()})
			}
			return true
		case "Reborrow":
			tgt := b.targetOrTemp(firstTarget, b.info.TypeOf(call), KindRef, call.Pos())
			b.addReborrow(tgt, recvPlace.Base, BorrowShared, call.Pos())
			return true
		}

	case "Mut":
		switch methodName {
		case "Deref":
			b.emit(&StmtRead{Place: recvPlace, Pos: call.Pos()})
			b.maybeEmitShallowCopy(call, recvPlace, firstTarget)
			if firstTarget != nil {
				b.emit(&StmtInit{Target: *firstTarget, Pos: call.Pos()})
			}
			return true
		case "Set":
			if len(call.Args) > 0 {
				b.lowerValueArg(call.Args[0], "Set()")
			}
			b.emit(&StmtWrite{Place: recvPlace, Pos: call.Pos()})
			return true
		case "Ptr":
			b.emit(&StmtWrite{Place: recvPlace, Pos: call.Pos()})
			if b.isEscapingTarget(firstTarget) {
				b.emit(&StmtRawPtrEscape{Place: recvPlace, Pos: call.Pos()})
			}
			if firstTarget != nil {
				b.emit(&StmtInit{Target: *firstTarget, Pos: call.Pos()})
			}
			return true
		case "AsRef":
			tgt := b.targetOrTemp(firstTarget, b.info.TypeOf(call), KindRef, call.Pos())
			b.addReborrow(tgt, recvPlace.Base, BorrowShared, call.Pos())
			return true
		case "ReborrowMut":
			tgt := b.targetOrTemp(firstTarget, b.info.TypeOf(call), KindMut, call.Pos())
			b.addReborrow(tgt, recvPlace.Base, BorrowMut, call.Pos())
			return true
		}

	case "Shared":
		switch methodName {
		case "Clone":
			b.emit(&StmtRead{Place: recvPlace, Pos: call.Pos()})
			if firstTarget != nil {
				b.emit(&StmtInit{Target: *firstTarget, Pos: call.Pos()})
			}
			return true
		case "Deref":
			b.emit(&StmtRead{Place: recvPlace, Pos: call.Pos()})
			b.maybeEmitShallowCopy(call, recvPlace, firstTarget)
			if firstTarget != nil {
				b.emit(&StmtInit{Target: *firstTarget, Pos: call.Pos()})
			}
			return true
		}
	}

	return false
}

func (b *builder) lowerOwnFunc(call *ast.CallExpr, funcName string, targets []*Place) bool {
	var firstTarget *Place
	if len(targets) > 0 {
		firstTarget = targets[0]
	}

	switch funcName {
	case "New":
		for _, arg := range call.Args {
			b.lowerValueArg(arg, "own.New()")
		}
		if firstTarget != nil {
			b.emit(&StmtInit{Target: *firstTarget, Pos: call.Pos()})
		}
		return true

	case "NewShared":
		for _, arg := range call.Args {
			if p, ok := b.placeOf(arg); ok {
				argType := b.info.TypeOf(arg)
				if b.fn.Locals[p.Base].Kind == KindOwned || ContainsRefType(argType) {
					b.emit(&StmtMove{Place: p, Reason: "own.NewShared()", Pos: arg.Pos()})
					continue
				}
				b.emit(&StmtRead{Place: p, Pos: arg.Pos()})
				continue
			}
			b.lowerValueArg(arg, "own.NewShared()")
		}
		if firstTarget != nil {
			b.emit(&StmtInit{Target: *firstTarget, Pos: call.Pos()})
		}
		return true

	case "Clone":
		var srcPlace Place
		hasSrc := false
		if len(call.Args) >= 1 {
			srcPlace, hasSrc = b.resolveOrMaterializePlace(call.Args[0])
			if hasSrc {
				b.emit(&StmtRead{Place: srcPlace, Pos: call.Args[0].Pos()})
			}
		}
		for i := 1; i < len(call.Args); i++ {
			b.lowerExpr(call.Args[i])
		}
		if len(call.Args) >= 2 && isNilExpr(call.Args[1], b.info) {
			if innerType := ownInnerType(b.info.TypeOf(call)); ContainsRefType(innerType) {
				place := srcPlace
				if !hasSrc && firstTarget != nil {
					place = *firstTarget
				}
				b.emit(&StmtShallowCopy{
					Place:    place,
					TypeName: innerType.String(),
					Pos:      call.Pos(),
				})
			}
		}
		if firstTarget != nil {
			b.emit(&StmtInit{Target: *firstTarget, Pos: call.Pos()})
		}
		return true

	case "Move":
		if len(call.Args) > 0 {
			if src, ok := b.placeOf(call.Args[0]); ok {
				if firstTarget != nil {
					b.emit(&StmtAssign{
						Target: *firstTarget,
						Source: src,
						IsMove: true,
						Pos:    call.Pos(),
					})
				} else {
					b.emit(&StmtMove{
						Place:  src,
						Reason: "own.Move()",
						Pos:    call.Pos(),
					})
				}
				return true
			}
			b.lowerExpr(call.Args[0])
		}
		if firstTarget != nil {
			b.emit(&StmtInit{Target: *firstTarget, Pos: call.Pos()})
		}
		return true

	case "With":
		var srcPlace Place
		hasSrc := false
		if len(call.Args) >= 1 {
			srcPlace, hasSrc = b.resolveOrMaterializePlace(call.Args[0])
		}
		for i := 1; i < len(call.Args); i++ {
			if i == 1 {
				if fl, ok := unwrapParens(call.Args[i]).(*ast.FuncLit); ok {
					b.buildClosureFuncWithOpts(fl, true)
					// Record reads of any outer locals captured by the callback.
					seen := make(map[LocalID]bool)
					ast.Inspect(fl.Body, func(n ast.Node) bool {
						ident, ok := n.(*ast.Ident)
						if !ok || ident.Name == "_" {
							return true
						}
						if v, ok := b.info.ObjectOf(ident).(*types.Var); ok {
							if id, exists := b.vars[v]; exists && !seen[id] {
								seen[id] = true
								b.emit(&StmtRead{Place: LocalPlace(id), Pos: ident.Pos()})
							}
						}
						return true
					})
					continue
				}
			}
			b.lowerExpr(call.Args[i])
		}
		if hasSrc {
			b.emit(&StmtRead{Place: srcPlace, Pos: call.Pos()})
			if !isErrorType(b.info.TypeOf(call)) {
				b.maybeEmitShallowCopy(call, srcPlace, firstTarget)
			}
		}
		if firstTarget != nil {
			b.emit(&StmtInit{Target: *firstTarget, Pos: call.Pos()})
		}
		return true

	case "WithMut", "WithMutDo":
		var srcPlace Place
		hasSrc := false
		if len(call.Args) >= 1 {
			srcPlace, hasSrc = b.resolveOrMaterializePlace(call.Args[0])
		}
		for i := 1; i < len(call.Args); i++ {
			b.lowerExpr(call.Args[i])
		}
		if hasSrc {
			b.emit(&StmtWrite{Place: srcPlace, Pos: call.Pos()})
			if funcName == "WithMut" && !isErrorType(b.info.TypeOf(call)) {
				b.maybeEmitShallowCopy(call, srcPlace, firstTarget)
			}
		}
		if firstTarget != nil {
			b.emit(&StmtInit{Target: *firstTarget, Pos: call.Pos()})
		}
		return true

	case "BorrowField", "BorrowFieldMut":
		kind := BorrowShared
		tgtKind := KindRef
		if funcName == "BorrowFieldMut" {
			kind = BorrowMut
			tgtKind = KindMut
		}
		tgt := b.targetOrTemp(firstTarget, b.info.TypeOf(call), tgtKind, call.Pos())
		fieldName := ""
		if len(call.Args) >= 2 {
			fieldName = extractProjectedField(call.Args[1])
		}
		if len(call.Args) >= 1 {
			// If arg0 is a direct `x.Borrow()` or `x.BorrowMut()` and we extracted a field,
			// emit a direct field-projected StmtBorrow on `x.Field` so disjoint fields don't conflict.
			if fieldName != "" {
				if ownerPlace, ok := b.directOwnBorrowArg(call.Args[0]); ok {
					b.addBorrow(tgt, ownerPlace.WithField(fieldName), kind, call.Pos())
					return true
				}
			}
			srcPlace, ok := b.resolveOrMaterializePlace(call.Args[0])
			if ok {
				if b.fn.Locals[srcPlace.Base].Kind == KindOwned && fieldName != "" {
					b.addBorrow(tgt, srcPlace.WithField(fieldName), kind, call.Pos())
				} else {
					b.addReborrow(tgt, srcPlace.Base, kind, call.Pos())
				}
				return true
			}
		}
		if firstTarget != nil {
			b.emit(&StmtInit{Target: *firstTarget, Pos: call.Pos()})
		}
		return true

	case "BorrowSlice":
		for i := 1; i < len(call.Args); i++ {
			b.lowerExpr(call.Args[i])
		}
		tgt := b.targetOrTemp(firstTarget, b.info.TypeOf(call), KindRef, call.Pos())
		if len(call.Args) >= 1 {
			if srcPlace, ok := b.resolveOrMaterializePlace(call.Args[0]); ok {
				b.addReborrow(tgt, srcPlace.Base, BorrowShared, call.Pos())
				return true
			}
		}
		if firstTarget != nil {
			b.emit(&StmtInit{Target: *firstTarget, Pos: call.Pos()})
		}
		return true
	}

	return false
}

// directOwnBorrowArg checks if expr is `x.Borrow()` or `x.BorrowMut()` on an
// own.Own[T] place `x`, returning `placeOf(x)` without creating an intermediate loan.
func (b *builder) directOwnBorrowArg(expr ast.Expr) (Place, bool) {
	innerCall, ok := unwrapParens(expr).(*ast.CallExpr)
	if !ok {
		return Place{}, false
	}
	selExpr, ok := unwrapParens(innerCall.Fun).(*ast.SelectorExpr)
	if !ok {
		return Place{}, false
	}
	sel, ok := b.info.Selections[selExpr]
	if !ok || sel.Kind() != types.MethodVal {
		return Place{}, false
	}
	pkgPath, typeName, _ := namedTypeInfo(sel.Recv())
	if !isOwnPkgPath(pkgPath) || typeName != "Own" {
		return Place{}, false
	}
	if selExpr.Sel.Name != "Borrow" && selExpr.Sel.Name != "BorrowMut" {
		return Place{}, false
	}
	return b.placeOf(selExpr.X)
}

// extractProjectedField inspects a projection closure of the form
// `func(s *T) *F { return &s.Field }` and returns "Field", or "" if unrecognized.
func extractProjectedField(expr ast.Expr) string {
	fl, ok := unwrapParens(expr).(*ast.FuncLit)
	if !ok || fl.Type.Params == nil || len(fl.Type.Params.List) == 0 || fl.Body == nil || len(fl.Body.List) != 1 {
		return ""
	}
	paramNames := fl.Type.Params.List[0].Names
	if len(paramNames) == 0 {
		return ""
	}
	paramName := paramNames[0].Name
	ret, ok := fl.Body.List[0].(*ast.ReturnStmt)
	if !ok || len(ret.Results) != 1 {
		return ""
	}
	res := unwrapParens(ret.Results[0])
	if unary, ok := res.(*ast.UnaryExpr); ok && unary.Op == token.AND {
		res = unwrapParens(unary.X)
	}
	sel, ok := res.(*ast.SelectorExpr)
	if !ok {
		return ""
	}
	ident, ok := unwrapParens(sel.X).(*ast.Ident)
	if !ok || ident.Name != paramName {
		return ""
	}
	return sel.Sel.Name
}

// lookupMethodSpec looks up a method's schema FuncSpec by receiver type,
// handling named interfaces (e.g. io.Closer, io.ReadCloser, net.Conn,
// net.Listener, hash.Hash), concrete named types, pointers to named types,
// and methods inherited from embedded interfaces.
func (b *builder) lookupMethodSpec(recvType types.Type, sel *types.Selection, methodName string) (schema.FuncSpec, bool) {
	if b.reg == nil || recvType == nil {
		return schema.FuncSpec{}, false
	}
	unaliased := types.Unalias(recvType)
	if named, ok := unaliased.(*types.Named); ok {
		if _, isIface := named.Underlying().(*types.Interface); isIface {
			if obj := named.Obj(); obj != nil && obj.Pkg() != nil {
				if ms, ok := b.reg.LookupMethod(obj.Pkg().Path(), obj.Name(), false, methodName); ok {
					return ms, true
				}
			}
		}
	}
	if pkgPath, typeName, isPtr := namedTypeInfo(recvType); pkgPath != "" {
		if ms, ok := b.reg.LookupMethod(pkgPath, typeName, isPtr, methodName); ok {
			return ms, true
		}
	}
	// Fallback: check the declaring receiver type of the selected method (e.g. embedded io.Closer).
	if sel != nil {
		if fnObj, ok := sel.Obj().(*types.Func); ok {
			if msig, ok := fnObj.Type().(*types.Signature); ok && msig.Recv() != nil {
				if pkgPath, typeName, isPtr := namedTypeInfo(msig.Recv().Type()); pkgPath != "" {
					if ms, ok := b.reg.LookupMethod(pkgPath, typeName, isPtr, methodName); ok {
						return ms, true
					}
				}
			}
		}
	}
	return schema.FuncSpec{}, false
}

func (b *builder) tryLowerSchemaCall(call *ast.CallExpr, targets []*Place) bool {
	if b.reg == nil {
		return false
	}

	var (
		spec       schema.FuncSpec
		found      bool
		isMethod   bool
		recvPlace  Place
		hasRecv    bool
		recvType   types.Type
		recvSel    *types.Selection
		methodName string
		calleeName string
	)

	// Method call lookup (including named interfaces like io.Closer, net.Conn, etc.).
	if selExpr, ok := unwrapParens(call.Fun).(*ast.SelectorExpr); ok {
		if sel, ok := b.info.Selections[selExpr]; ok && sel.Kind() == types.MethodVal {
			if ms, ok := b.lookupMethodSpec(sel.Recv(), sel, selExpr.Sel.Name); ok {
				spec = ms
				found = true
				isMethod = true
				recvType = sel.Recv()
				recvSel = sel
				methodName = selExpr.Sel.Name
				calleeName = methodName + "()"
				recvPlace, hasRecv = b.resolveOrMaterializePlace(selExpr.X)
			}
		}
	}

	// Bound method value lookup (e.g. `closeFile := f.Close; closeFile()`).
	if !found {
		if p, ok := b.placeOf(call.Fun); ok && len(p.Projections) == 0 {
			if mv, hasMV := b.methodVals[p.Base]; hasMV {
				if ms, ok := b.lookupMethodSpec(mv.recvType, mv.sel, mv.methodName); ok {
					b.emit(&StmtRead{Place: p, Pos: call.Fun.Pos()})
					spec = ms
					found = true
					isMethod = true
					recvType = mv.recvType
					recvSel = mv.sel
					methodName = mv.methodName
					calleeName = methodName + "()"
					recvPlace = mv.recvPlace
					hasRecv = true
				}
			}
		}
	}

	// Package function lookup.
	if !found {
		if fnObj, _ := b.calleeFunc(call.Fun); fnObj != nil && fnObj.Pkg() != nil {
			if fs, ok := b.reg.LookupFunc(fnObj.Pkg().Path(), fnObj.Name()); ok {
				spec = fs
				found = true
				calleeName = fnObj.Pkg().Name() + "." + fnObj.Name() + "()"
			}
		}
	}

	if !found {
		return false
	}

	// Check which inputs are borrowed by return values.
	retBorrowsRecv := false
	retBorrowsParam := make(map[int]bool)
	for i, ret := range spec.Returns {
		if i >= len(targets) || targets[i] == nil {
			continue
		}
		if ret.BorrowsFrom == "receiver" {
			retBorrowsRecv = true
		} else if strings.HasPrefix(ret.BorrowsFrom, "param:") {
			if idx, err := strconv.Atoi(strings.TrimPrefix(ret.BorrowsFrom, "param:")); err == nil {
				retBorrowsParam[idx] = true
			}
		}
	}

	// Track call-scoped borrows across receiver and arguments.
	type deferredArgRead struct {
		place Place
		pos   token.Pos
	}
	type schemaBorrowSlot struct {
		place Place
		typ   types.Type
		kind  BorrowKind
		pos   token.Pos
	}
	var deferredTempReads []deferredArgRead
	var deferredBaseReads []deferredArgRead
	var borrowSlots []schemaBorrowSlot
	hasMutSlot := false

	// Phase 1: Evaluate non-place expressions (e.g. sort.Slice comparator
	// closures) and resolve all argument places first so they do not conflict
	// with call-scoped argument borrows.
	argPlaces := make([]Place, len(call.Args))
	hasArgPlace := make([]bool, len(call.Args))
	for i, arg := range call.Args {
		ps := paramSpecAt(spec.Params, i)
		p, ok := b.argPlaceUnwrappingAddr(arg)
		if !ok && ps.Mode == schema.ModeMut {
			p, ok = b.writeTargetPlaceOf(arg)
		}
		argKind, _, _ := classifyType(b.info.TypeOf(arg), b.reg)
		if !ok && (retBorrowsParam[i] || argKind == KindRef || argKind == KindMut) {
			p, ok = b.resolveOrMaterializePlace(arg)
		}
		argPlaces[i] = p
		hasArgPlace[i] = ok
		if !ok {
			if !b.tryLowerMutPtrEscape(arg) {
				b.lowerExpr(arg)
			}
		}
	}

	// Phase 2: Apply receiver mode (preserving StmtWrite/E004 diagnostics and IR).
	if isMethod && hasRecv {
		switch spec.Receiver {
		case schema.ModeMove:
			if b.isDropMethod(recvPlace.Base, recvType, recvSel, methodName) {
				b.emit(&StmtDrop{
					Place:    recvPlace,
					Explicit: true,
					Reason:   methodName + "()",
					Pos:      call.Pos(),
				})
			} else {
				b.emit(&StmtMove{
					Place:  recvPlace,
					Reason: methodName + "()",
					Pos:    call.Pos(),
				})
			}
		case schema.ModeMut:
			if !retBorrowsRecv {
				b.emit(&StmtWrite{Place: recvPlace, Pos: call.Pos()})
				borrowSlots = append(borrowSlots, schemaBorrowSlot{place: recvPlace, typ: recvType, kind: BorrowMut, pos: call.Pos()})
				hasMutSlot = true
			}
		case schema.ModeRef:
			if !retBorrowsRecv {
				b.emit(&StmtRead{Place: recvPlace, Pos: call.Pos()})
				borrowSlots = append(borrowSlots, schemaBorrowSlot{place: recvPlace, typ: recvType, kind: BorrowShared, pos: call.Pos()})
			}
		}
	}

	// Phase 3: Apply argument modes and collect borrow-mode slots.
	for i, arg := range call.Args {
		if !hasArgPlace[i] {
			continue
		}
		p := argPlaces[i]
		ps := paramSpecAt(spec.Params, i)

		switch ps.Mode {
		case schema.ModeMove:
			b.emit(&StmtMove{Place: p, Reason: calleeName, Pos: arg.Pos()})
		case schema.ModeMut:
			if !retBorrowsParam[i] {
				b.emit(&StmtWrite{Place: p, Pos: arg.Pos()})
				borrowSlots = append(borrowSlots, schemaBorrowSlot{place: p, typ: b.info.TypeOf(arg), kind: BorrowMut, pos: arg.Pos()})
				hasMutSlot = true
				if b.fn.Locals[p.Base].Kind == KindRef || b.fn.Locals[p.Base].Kind == KindMut {
					deferredBaseReads = append(deferredBaseReads, deferredArgRead{place: p, pos: arg.Pos()})
				}
			}
		case schema.ModeRef:
			if !retBorrowsParam[i] {
				b.emit(&StmtRead{Place: p, Pos: arg.Pos()})
				borrowSlots = append(borrowSlots, schemaBorrowSlot{place: p, typ: b.info.TypeOf(arg), kind: BorrowShared, pos: arg.Pos()})
				if b.fn.Locals[p.Base].Kind == KindRef || b.fn.Locals[p.Base].Kind == KindMut {
					deferredBaseReads = append(deferredBaseReads, deferredArgRead{place: p, pos: arg.Pos()})
				}
			}
		default:
			if b.fn.Locals[p.Base].Kind == KindMut {
				tmp := b.newTemp(b.info.TypeOf(arg), KindMut, arg.Pos())
				b.addBorrow(tmp, p, BorrowMut, arg.Pos())
				deferredTempReads = append(deferredTempReads, deferredArgRead{place: LocalPlace(tmp), pos: arg.Pos()})
				deferredBaseReads = append(deferredBaseReads, deferredArgRead{place: p, pos: arg.Pos()})
			} else if b.fn.Locals[p.Base].Kind == KindRef {
				deferredBaseReads = append(deferredBaseReads, deferredArgRead{place: p, pos: arg.Pos()})
			} else {
				b.emit(&StmtRead{Place: p, Pos: arg.Pos()})
			}
		}
	}

	// Phase 4: When a schema call borrows multiple slots (with at least one
	// mutable borrow), keep all slot loans simultaneously live through the call
	// so aliasing arguments (e.g. Dual(buf, buf) with params=["mut","mut"] or
	// ReadWrite(buf, buf) with ["ref","mut"]) fail with E003.
	if hasMutSlot && len(borrowSlots) >= 2 {
		for _, slot := range borrowSlots {
			tmpKind := KindRef
			if slot.kind == BorrowMut {
				tmpKind = KindMut
			}
			tmp := b.newTemp(slot.typ, tmpKind, slot.pos)
			b.addBorrow(tmp, slot.place, slot.kind, slot.pos)
			deferredTempReads = append(deferredTempReads, deferredArgRead{place: LocalPlace(tmp), pos: slot.pos})
		}
	}

	for _, dr := range deferredTempReads {
		b.emit(&StmtRead{Place: dr.place, Pos: dr.pos})
	}
	for _, dr := range deferredBaseReads {
		b.emit(&StmtRead{Place: dr.place, Pos: dr.pos})
	}

	// Apply return specs to LHS targets.
	for i, target := range targets {
		if target == nil {
			continue
		}
		var retSpec schema.ReturnSpec
		if i < len(spec.Returns) {
			retSpec = spec.Returns[i]
		}
		if retSpec.BorrowsFrom != "" {
			bkind := BorrowShared
			if retSpec.Mode == schema.ModeMut {
				bkind = BorrowMut
			}
			if retSpec.BorrowsFrom == "receiver" && isMethod && hasRecv {
				b.emitBorrowOrReborrow(target.Base, recvPlace, bkind, call.Pos())
				continue
			}
			if strings.HasPrefix(retSpec.BorrowsFrom, "param:") {
				if idx, err := strconv.Atoi(strings.TrimPrefix(retSpec.BorrowsFrom, "param:")); err == nil && idx < len(call.Args) && hasArgPlace[idx] {
					b.emitBorrowOrReborrow(target.Base, argPlaces[idx], bkind, call.Pos())
					continue
				}
			}
		}
		if retSpec.Mode == schema.ModeOwned && b.fn.Locals[target.Base].Kind == KindCopy {
			b.fn.Locals[target.Base].Kind = KindOwned
		}
		b.emit(&StmtInit{Target: *target, Pos: call.Pos()})
	}

	return true
}

func (b *builder) emitBorrowOrReborrow(target LocalID, src Place, kind BorrowKind, pos token.Pos) {
	srcKind := b.fn.Locals[src.Base].Kind
	if (srcKind == KindRef || srcKind == KindMut) && len(src.Projections) == 0 {
		b.addReborrow(target, src.Base, kind, pos)
		return
	}
	b.addBorrow(target, src, kind, pos)
}

func paramSpecAt(params []schema.ParamSpec, idx int) schema.ParamSpec {
	if idx < len(params) {
		return params[idx]
	}
	if len(params) > 0 && params[len(params)-1].Variadic {
		return params[len(params)-1]
	}
	return schema.ParamSpec{Mode: schema.ModeCopy}
}

func (b *builder) lowerUserCall(call *ast.CallExpr, targets []*Place) {
	calleeName := b.calleeDisplayName(call)

	// Check for panic(...), delete(...), and clear(...) builtins.
	isPanic := false
	builtinName := ""
	if ident, ok := unwrapParens(call.Fun).(*ast.Ident); ok {
		if bi, ok := b.info.ObjectOf(ident).(*types.Builtin); ok {
			builtinName = bi.Name()
			if builtinName == "panic" {
				isPanic = true
			}
		}
	}
	if (builtinName == "delete" || builtinName == "clear" || builtinName == "copy") && len(call.Args) >= 1 {
		for i := 1; i < len(call.Args); i++ {
			b.lowerExpr(call.Args[i])
		}
		if p, ok := b.writeTargetPlaceOf(call.Args[0]); ok {
			b.emit(&StmtWrite{Place: p, Pos: call.Pos()})
		} else {
			b.lowerExpr(call.Args[0])
		}
		if len(targets) > 0 && targets[0] != nil {
			b.emit(&StmtInit{Target: *targets[0], Pos: call.Pos()})
		}
		return
	}

	// Method receiver handling for user-defined methods.
	var sig *types.Signature
	if funType := b.info.TypeOf(call.Fun); funType != nil {
		sig, _ = funType.Underlying().(*types.Signature)
	}

	if selExpr, ok := unwrapParens(call.Fun).(*ast.SelectorExpr); ok {
		if sel, ok := b.info.Selections[selExpr]; ok && sel.Kind() == types.MethodVal {
			if recvPlace, hasRecv := b.resolveOrMaterializePlace(selExpr.X); hasRecv {
				recvKind := b.fn.Locals[recvPlace.Base].Kind
				isPtrRecv := false
				if fnObj, ok := sel.Obj().(*types.Func); ok {
					if msig, ok := fnObj.Type().(*types.Signature); ok && msig.Recv() != nil {
						_, isPtrRecv = types.Unalias(msig.Recv().Type()).(*types.Pointer)
					}
				}
				if isPtrRecv {
					if recvKind != KindCopy && recvKind != KindShared {
						b.emit(&StmtWrite{Place: recvPlace, Pos: call.Pos()})
					} else {
						b.emit(&StmtRead{Place: recvPlace, Pos: call.Pos()})
					}
				} else {
					if pkgPath, typeName, _ := namedTypeInfo(sel.Recv()); isOwnPkgPath(pkgPath) && typeName == "Own" {
						b.emit(&StmtMove{Place: recvPlace, Reason: calleeName, Pos: call.Pos()})
					} else {
						b.emit(&StmtRead{Place: recvPlace, Pos: call.Pos()})
					}
				}
			}
		} else if _, isPkg := b.info.ObjectOf(selExpr.Sel).(*types.Func); !isPkg {
			// Function value stored in a struct field, e.g., s.cb(x).
			b.lowerExpr(call.Fun)
		}
	} else {
		// Indirect call through a local function variable, e.g. fn(x), or immediately invoked closure.
		if p, ok := b.placeOf(call.Fun); ok {
			b.emit(&StmtRead{Place: p, Pos: call.Fun.Pos()})
			if len(p.Projections) == 0 {
				if mv, hasMV := b.methodVals[p.Base]; hasMV {
					recvKind := b.fn.Locals[mv.recvPlace.Base].Kind
					isPtrRecv := false
					if mv.sel != nil {
						if fnObj, ok := mv.sel.Obj().(*types.Func); ok {
							if msig, ok := fnObj.Type().(*types.Signature); ok && msig.Recv() != nil {
								_, isPtrRecv = types.Unalias(msig.Recv().Type()).(*types.Pointer)
							}
						}
					}
					if isPtrRecv && recvKind != KindCopy && recvKind != KindShared {
						b.emit(&StmtWrite{Place: mv.recvPlace, Pos: call.Pos()})
					} else {
						b.emit(&StmtRead{Place: mv.recvPlace, Pos: call.Pos()})
					}
				}
			}
		} else if fl, ok := unwrapParens(call.Fun).(*ast.FuncLit); ok {
			b.lowerExpr(fl)
		}
	}

	// Lower arguments using signature parameter types. Defer borrow-argument
	// reads until after all arguments are evaluated so overlapping exclusive
	// borrows within a single call (e.g. use(x.BorrowMut(), x.BorrowMut()) or
	// use(m, m)) remain live simultaneously and conflict with E003.
	type deferredArgRead struct {
		place Place
		pos   token.Pos
	}
	var deferredTempReads []deferredArgRead
	var deferredBaseReads []deferredArgRead
	var borrowCandidates []LocalID
	for i, arg := range call.Args {
		var paramType types.Type
		if sig != nil && sig.Params().Len() > 0 {
			if i < sig.Params().Len() {
				paramType = sig.Params().At(i).Type()
			} else if sig.Variadic() {
				if sl, ok := sig.Params().At(sig.Params().Len() - 1).Type().(*types.Slice); ok {
					paramType = sl.Elem()
				}
			}
		}

		// Handle native Go address-of argument `&x` or `&s.Field`.
		if unary, ok := unwrapParens(arg).(*ast.UnaryExpr); ok && unary.Op == token.AND {
			if p, ok := b.placeOf(unary.X); ok {
				if b.fn.Locals[p.Base].Kind != KindCopy && b.fn.Locals[p.Base].Kind != KindShared {
					b.emit(&StmtWrite{Place: p, Pos: arg.Pos()})
				} else {
					b.emit(&StmtRead{Place: p, Pos: arg.Pos()})
				}
				continue
			}
		}

		paramKind, _, _ := classifyType(paramType, b.reg)
		argKind, _, _ := classifyType(b.info.TypeOf(arg), b.reg)
		if argPlace, ok := b.placeOf(arg); ok {
			locKind := b.fn.Locals[argPlace.Base].Kind
			switch paramKind {
			case KindOwned:
				b.emit(&StmtMove{Place: argPlace, Reason: calleeName, Pos: arg.Pos()})
			case KindMut:
				tmp := b.newTemp(paramType, KindMut, arg.Pos())
				b.addBorrow(tmp, argPlace, BorrowMut, arg.Pos())
				deferredTempReads = append(deferredTempReads, deferredArgRead{place: LocalPlace(tmp), pos: arg.Pos()})
				deferredBaseReads = append(deferredBaseReads, deferredArgRead{place: argPlace, pos: arg.Pos()})
				borrowCandidates = append(borrowCandidates, argPlace.Base)
			case KindRef:
				deferredBaseReads = append(deferredBaseReads, deferredArgRead{place: argPlace, pos: arg.Pos()})
				borrowCandidates = append(borrowCandidates, argPlace.Base)
			default:
				if locKind == KindMut {
					tmp := b.newTemp(b.info.TypeOf(arg), KindMut, arg.Pos())
					b.addBorrow(tmp, argPlace, BorrowMut, arg.Pos())
					deferredTempReads = append(deferredTempReads, deferredArgRead{place: LocalPlace(tmp), pos: arg.Pos()})
					deferredBaseReads = append(deferredBaseReads, deferredArgRead{place: argPlace, pos: arg.Pos()})
				} else if locKind == KindRef {
					deferredBaseReads = append(deferredBaseReads, deferredArgRead{place: argPlace, pos: arg.Pos()})
				} else if locKind == KindOwned && paramType == nil {
					b.emit(&StmtMove{Place: argPlace, Reason: calleeName, Pos: arg.Pos()})
				} else {
					b.emit(&StmtRead{Place: argPlace, Pos: arg.Pos()})
				}
			}
		} else if paramKind == KindRef || paramKind == KindMut || argKind == KindRef || argKind == KindMut {
			if p, ok := b.resolveOrMaterializePlace(arg); ok {
				deferredTempReads = append(deferredTempReads, deferredArgRead{place: p, pos: arg.Pos()})
				if paramKind == KindRef || paramKind == KindMut {
					borrowCandidates = append(borrowCandidates, p.Base)
				}
			}
		} else if !b.tryLowerMutPtrEscape(arg) {
			b.lowerExpr(arg)
		}
	}
	for _, dr := range deferredTempReads {
		b.emit(&StmtRead{Place: dr.place, Pos: dr.pos})
	}
	for _, dr := range deferredBaseReads {
		b.emit(&StmtRead{Place: dr.place, Pos: dr.pos})
	}

	// Bind return targets.
	for i, target := range targets {
		if target == nil {
			continue
		}
		var retKind OwnershipKind = KindCopy
		if sig != nil && i < sig.Results().Len() {
			retKind, _, _ = classifyType(sig.Results().At(i).Type(), b.reg)
		}
		if (retKind == KindRef || retKind == KindMut) && len(borrowCandidates) > 0 {
			bkind := BorrowShared
			if retKind == KindMut {
				bkind = BorrowMut
			}
			// Without an explicit borrows_from annotation, conservatively tie
			// the returned borrow to every borrow parameter so none of their
			// owners can be mutated while the returned borrow is live.
			for j, cand := range borrowCandidates {
				b.addReborrowMerge(target.Base, cand, bkind, call.Pos(), j > 0)
			}
			continue
		}
		b.emit(&StmtInit{Target: *target, Pos: call.Pos()})
	}

	if isPanic {
		b.terminate(&TermUnreachable{})
	}
}

func (b *builder) argPlaceUnwrappingAddr(arg ast.Expr) (Place, bool) {
	arg = unwrapParens(arg)
	if unary, ok := arg.(*ast.UnaryExpr); ok && unary.Op == token.AND {
		return b.placeOf(unary.X)
	}
	return b.placeOf(arg)
}

func (b *builder) resolveOrMaterializePlace(expr ast.Expr) (Place, bool) {
	if p, ok := b.placeOf(expr); ok {
		return p, true
	}
	t := b.info.TypeOf(expr)
	tmp := b.newTemp(t, KindCopy, expr.Pos())
	tp := LocalPlace(tmp)
	b.lowerExprInto(expr, &tp)
	return tp, true
}

func (b *builder) targetOrTemp(target *Place, t types.Type, kind OwnershipKind, pos token.Pos) LocalID {
	if target != nil {
		return target.Base
	}
	return b.newTemp(t, kind, pos)
}

func (b *builder) calleeFunc(fun ast.Expr) (*types.Func, *ast.SelectorExpr) {
	fun = unwrapParens(fun)
	switch f := fun.(type) {
	case *ast.IndexExpr:
		fun = unwrapParens(f.X)
	case *ast.IndexListExpr:
		fun = unwrapParens(f.X)
	}
	switch f := fun.(type) {
	case *ast.SelectorExpr:
		if fnObj, ok := b.info.ObjectOf(f.Sel).(*types.Func); ok {
			return fnObj, f
		}
	case *ast.Ident:
		if fnObj, ok := b.info.ObjectOf(f).(*types.Func); ok {
			return fnObj, nil
		}
	}
	return nil, nil
}

func (b *builder) calleeDisplayName(call *ast.CallExpr) string {
	if fnObj, _ := b.calleeFunc(call.Fun); fnObj != nil {
		return fnObj.Name() + "()"
	}
	if sel, ok := unwrapParens(call.Fun).(*ast.SelectorExpr); ok {
		return sel.Sel.Name + "()"
	}
	if ident, ok := unwrapParens(call.Fun).(*ast.Ident); ok {
		return ident.Name + "()"
	}
	return "call()"
}

func namedTypeInfo(t types.Type) (pkgPath, typeName string, isPtr bool) {
	if t == nil {
		return "", "", false
	}
	t = types.Unalias(t)
	if ptr, ok := t.(*types.Pointer); ok {
		isPtr = true
		t = types.Unalias(ptr.Elem())
	}
	named, ok := t.(*types.Named)
	if !ok {
		return "", "", isPtr
	}
	obj := named.Obj()
	if obj == nil {
		if orig := named.Origin(); orig != nil {
			obj = orig.Obj()
		}
	}
	if obj == nil || obj.Pkg() == nil {
		return "", "", isPtr
	}
	return obj.Pkg().Path(), obj.Name(), isPtr
}

func isNilExpr(expr ast.Expr, info *types.Info) bool {
	ident, ok := unwrapParens(expr).(*ast.Ident)
	if !ok {
		return false
	}
	if info != nil {
		if _, isNil := info.ObjectOf(ident).(*types.Nil); isNil {
			return true
		}
	}
	return ident.Name == "nil"
}

func ownInnerType(t types.Type) types.Type {
	if t == nil {
		return nil
	}
	t = types.Unalias(t)
	if ptr, ok := t.(*types.Pointer); ok {
		t = types.Unalias(ptr.Elem())
	}
	named, ok := t.(*types.Named)
	if !ok {
		return nil
	}
	targs := named.TypeArgs()
	if targs == nil || targs.Len() < 1 {
		return nil
	}
	return targs.At(0)
}
