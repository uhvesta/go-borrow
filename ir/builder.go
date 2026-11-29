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

	genericReqs := analyzePackageGenericReqs(fset, files, info, reg)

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
			funcs = append(funcs, buildFuncWithClosuresOpts(fset, fd, info, reg, genericReqs, false)...)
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
	return buildFuncWithClosuresOpts(fset, decl, info, reg, nil, false)
}

func buildFuncWithClosuresOpts(fset *token.FileSet, decl *ast.FuncDecl, info *types.Info, reg *schema.Registry, genericReqs map[*types.Func]*GenericFuncReqs, treatTypeParamsOwned bool) []*Function {
	if decl == nil || decl.Body == nil {
		return nil
	}
	if reg == nil {
		reg = schema.NewRegistry()
	}

	name := funcName(decl)
	fn := NewFunction(name, decl.Pos(), fset)
	b := &builder{
		fn:                   fn,
		fset:                 fset,
		info:                 info,
		reg:                  reg,
		genericReqs:          genericReqs,
		treatTypeParamsOwned: treatTypeParamsOwned,
		cur:                  fn.Entry,
		vars:                 make(map[*types.Var]LocalID),
		labels:               make(map[string]BlockID),
		errGuards:            make(map[LocalID][]LocalID),
		methodVals:           make(map[LocalID]boundMethodVal),
		closureEffects:       make(map[LocalID]closureEffectSummary),
		scopedParam:          -1,
		mutexAliases:         make(map[lockKey]lockKey),
		lockLocals:           make(map[lockKey]LocalID),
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
		b.emitEscapedBorrowReads(decl.Body.Rbrace)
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
	return classifyTypeVisited(t, reg, make(map[types.Type]bool), false)
}

func (b *builder) classifyTypeForBuilder(t types.Type) (OwnershipKind, bool, []string) {
	return classifyTypeVisited(t, b.reg, make(map[types.Type]bool), b.treatTypeParamsOwned)
}

func classifyTypeVisited(t types.Type, reg *schema.Registry, visited map[types.Type]bool, treatTypeParamsOwned bool) (OwnershipKind, bool, []string) {
	if t == nil {
		return KindCopy, false, nil
	}
	t = types.Unalias(t)

	if treatTypeParamsOwned {
		if _, isTP := t.(*types.TypeParam); isTP {
			return KindOwned, true, nil
		}
	}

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

	// Recursively classify containers and structs containing borrow or owned values.
	// Priority: KindMut > KindRef > KindOwned.
	switch u := t.Underlying().(type) {
	case *types.Slice:
		if visited[t] {
			return KindCopy, false, nil
		}
		visited[t] = true
		ek, _, _ := classifyTypeVisited(u.Elem(), reg, visited, treatTypeParamsOwned)
		if ek == KindMut || ek == KindRef {
			return ek, false, nil
		}
	case *types.Array:
		if visited[t] {
			return KindCopy, false, nil
		}
		visited[t] = true
		ek, _, _ := classifyTypeVisited(u.Elem(), reg, visited, treatTypeParamsOwned)
		if ek == KindMut || ek == KindRef || ek == KindOwned {
			return ek, false, nil
		}
	case *types.Map:
		if visited[t] {
			return KindCopy, false, nil
		}
		visited[t] = true
		kk, _, _ := classifyTypeVisited(u.Key(), reg, visited, treatTypeParamsOwned)
		vk, _, _ := classifyTypeVisited(u.Elem(), reg, visited, treatTypeParamsOwned)
		if kk == KindMut || vk == KindMut {
			return KindMut, false, nil
		}
		if kk == KindRef || vk == KindRef {
			return KindRef, false, nil
		}
	case *types.Struct:
		if visited[t] {
			return KindCopy, false, nil
		}
		visited[t] = true
		var foundRef, foundOwned bool
		for i := 0; i < u.NumFields(); i++ {
			fk, _, _ := classifyTypeVisited(u.Field(i).Type(), reg, visited, treatTypeParamsOwned)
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

// isContainerType reports whether t is a composite container (struct, slice,
// array, or map) rather than a direct `own.*` or schema-annotated handle type.
// Local containers that happen to hold `own.Ref[T]` fields/elements are still
// mutable themselves (e.g. `v.Label = "b"` or `rs[0] = x.Borrow()`).
func isContainerType(t types.Type, reg *schema.Registry) bool {
	if t == nil {
		return false
	}
	t = types.Unalias(t)
	if named, ok := t.(*types.Named); ok {
		if _, _, _, matched := classifyNamed(named, reg); matched {
			return false
		}
	}
	if _, ok := t.(*types.Pointer); ok {
		return false
	}
	switch t.Underlying().(type) {
	case *types.Struct, *types.Slice, *types.Array, *types.Map:
		return true
	}
	return false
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
		case "Shared", "Mutex", "RWMutex":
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

type closureEffectSummary struct {
	mustDrops []LocalID // dropped/moved on every exit path
	mayDrops  []LocalID // dropped/moved on at least one (but not all) paths
	writes    []LocalID
	reads     []LocalID
}

type lockKey struct {
	root   *types.Var
	fields string
}

type builder struct {
	fn                   *Function
	fset                 *token.FileSet
	info                 *types.Info
	reg                  *schema.Registry
	genericReqs          map[*types.Func]*GenericFuncReqs
	treatTypeParamsOwned bool
	cur                  BlockID
	vars                 map[*types.Var]LocalID
	labels               map[string]BlockID
	namedResults         []LocalID
	targets              []branchTarget
	fallthroughB         BlockID // target block for `fallthrough` inside a switch case (-1 if none)
	tempIdx              int
	errGuards            map[LocalID][]LocalID // error local -> must-drop resources guarded by err != nil
	methodVals           map[LocalID]boundMethodVal
	closureEffects       map[LocalID]closureEffectSummary
	scopedParam          LocalID // >= 0 inside own.With/WithMut/WithMutDo/BorrowField*/WithLock* callbacks (and nested closures)
	ownsScopedParam      bool    // true only for the closure that directly introduces scopedParam
	returnedScopedRef    bool    // set if a return stmt in this closure returns a ref derived from scopedParam
	scopedAliases        map[LocalID]bool
	readOnlyAliases      map[LocalID]bool
	inBorrowField        bool
	lockedMutexes        map[lockKey]BorrowKind
	lockNames            map[lockKey]string
	lockLocals           map[lockKey]LocalID
	mutexAliases         map[lockKey]lockKey
	capturedOuter        map[LocalID]bool
	escapedBorrows       []LocalID
	closures             []*Function
	closureIdx           int
	branchDepth          int
	inReturn             bool
	inEscaping           bool
}

func (b *builder) getOrCreateLabelBlock(name string) BlockID {
	if b.labels == nil {
		b.labels = make(map[string]BlockID)
	}
	if bb, ok := b.labels[name]; ok {
		return bb
	}
	bb := b.fn.NewBlock("label." + name)
	b.labels[name] = bb
	return bb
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
	if len(recvSlots) > 0 && recvSlots[0] >= 0 {
		applyDeclaredParamMode(&b.fn.Locals[recvSlots[0]], spec.Receiver)
		if decl.Recv != nil {
			if sig, ok := fnObj.Type().(*types.Signature); ok && sig.Recv() != nil {
				if b.isDropMethod(recvSlots[0], sig.Recv().Type(), nil, fnObj.Name()) {
					// Inside a type's own destructor / drop_method (e.g. (*Conn).Release),
					// the receiver is being dropped by this method itself.
					b.fn.Locals[recvSlots[0]].MustDrop = false
				}
			}
		}
	}
	for pIdx, pSpec := range spec.Params {
		if pIdx < len(paramSlots) && paramSlots[pIdx] >= 0 {
			applyDeclaredParamMode(&b.fn.Locals[paramSlots[pIdx]], pSpec.Mode)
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

func applyDeclaredParamMode(loc *Local, mode schema.Mode) {
	switch mode {
	case schema.ModeMove:
		loc.ConsumedParam = true
		if loc.Kind == KindCopy {
			loc.Kind = KindOwned
		}
	case schema.ModeRef:
		if loc.Kind != KindShared {
			loc.Kind = KindRef
			loc.IsContainer = false
		}
	case schema.ModeMut:
		loc.Kind = KindMut
		loc.IsContainer = false
	case schema.ModeShared:
		loc.Kind = KindShared
		loc.IsContainer = false
	}
}

func (b *builder) ensureVar(v *types.Var, pos token.Pos, isParam bool) LocalID {
	if id, ok := b.vars[v]; ok {
		return id
	}
	kind, mustDrop, dropMethods := b.classifyTypeForBuilder(v.Type())
	id := b.fn.NewLocal(Local{
		Name:        v.Name(),
		Type:        v.Type(),
		Kind:        kind,
		IsParam:     isParam,
		MustDrop:    mustDrop,
		HasRef:      kind == KindCopy && ContainsRefType(v.Type()),
		IsContainer: (kind == KindRef || kind == KindMut) && isContainerType(v.Type(), b.reg),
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
		kind, mustDrop, dropMethods = b.classifyTypeForBuilder(t)
	}
	return b.fn.NewLocal(Local{
		Name:        fmt.Sprintf("$t%d", b.tempIdx),
		Type:        t,
		Kind:        kind,
		IsTemp:      true,
		MustDrop:    mustDrop,
		HasRef:      kind == KindCopy && ContainsRefType(t),
		IsContainer: (kind == KindRef || kind == KindMut) && isContainerType(t, b.reg),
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
	if target == source {
		// Self-reborrow (`m = m.ReborrowMut()`): preserve existing origins and
		// check move/conflict validity without issuing a self-conflicting loan.
		b.emit(&StmtReborrow{
			LoanID: -1,
			Target: target,
			Source: source,
			Kind:   kind,
			Merge:  merge,
			Pos:    pos,
		})
		return -1
	}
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
	b.buildClosureFuncWithOpts(fl, false, false, false)
}

func (b *builder) buildClosureFuncWithOpts(fl *ast.FuncLit, readOnlyFirstParam, scopedFirstParam, inBorrowField bool) bool {
	return b.buildClosureFuncWithLock(fl, readOnlyFirstParam, scopedFirstParam, inBorrowField, lockKey{}, "", false, BorrowShared)
}

func (b *builder) buildClosureFuncWithLock(fl *ast.FuncLit, readOnlyFirstParam, scopedFirstParam, inBorrowField bool, lockK lockKey, lockDisplay string, hasLock bool, lockKind BorrowKind) bool {
	if fl == nil || fl.Body == nil {
		return false
	}
	b.closureIdx++
	cname := fmt.Sprintf("%s$closure%d", b.fn.Name, b.closureIdx)
	cfn := NewFunction(cname, fl.Pos(), b.fset)
	locked := make(map[lockKey]BorrowKind, len(b.lockedMutexes)+1)
	lockNames := make(map[lockKey]string, len(b.lockNames)+1)
	for k, v := range b.lockedMutexes {
		locked[k] = v
	}
	for k, v := range b.lockNames {
		lockNames[k] = v
	}
	if hasLock {
		ck := b.canonicalLockKey(lockK)
		locked[ck] = lockKind
		if _, exists := lockNames[ck]; !exists {
			if lockDisplay != "" {
				lockNames[ck] = lockDisplay
			} else if ck.root != nil {
				lockNames[ck] = ck.root.Name() + ck.fields
			}
		}
	}
	aliases := make(map[lockKey]lockKey, len(b.mutexAliases))
	for k, v := range b.mutexAliases {
		aliases[k] = v
	}
	cb := &builder{
		fn:                   cfn,
		fset:                 b.fset,
		info:                 b.info,
		reg:                  b.reg,
		genericReqs:          b.genericReqs,
		treatTypeParamsOwned: b.treatTypeParamsOwned,
		cur:                  cfn.Entry,
		vars:                 make(map[*types.Var]LocalID),
		labels:               make(map[string]BlockID),
		errGuards:            make(map[LocalID][]LocalID),
		methodVals:           make(map[LocalID]boundMethodVal),
		closureEffects:       make(map[LocalID]closureEffectSummary),
		scopedParam:          -1,
		ownsScopedParam:      scopedFirstParam,
		scopedAliases:        make(map[LocalID]bool),
		readOnlyAliases:      make(map[LocalID]bool),
		inBorrowField:        inBorrowField,
		lockedMutexes:        locked,
		lockNames:            lockNames,
		lockLocals:           make(map[lockKey]LocalID),
		mutexAliases:         aliases,
		capturedOuter:        make(map[LocalID]bool),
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
		// Mark own.With / own.BorrowField callback parameter `p *T` as a
		// read-only shared reference so mutating through `*p = ...`,
		// `p.Field = ...`, or unannotated pointer-receiver methods triggers E004.
		cb.fn.Locals[paramIDs[0]].Kind = KindRef
		cb.readOnlyAliases[paramIDs[0]] = true
	}
	if scopedFirstParam && len(paramIDs) > 0 {
		cb.scopedParam = paramIDs[0]
		cb.scopedAliases[paramIDs[0]] = true
	}

	// Register captured outer variables as parameters so they start initialized
	// and are not treated as closure-owned MustDrop leaks.
	ast.Inspect(fl.Body, func(n ast.Node) bool {
		ident, ok := n.(*ast.Ident)
		if !ok || ident.Name == "_" {
			return true
		}
		if v, ok := b.info.ObjectOf(ident).(*types.Var); ok {
			if outerID, existsInOuter := b.vars[v]; existsInOuter {
				id := cb.ensureVar(v, ident.Pos(), true)
				// Propagate enclosing scoped-callback aliases and outer-scope
				// classification into nested closures (P01) so `func() { escaped = g }()`
				// inside `WithLock` cannot smuggle guards or read-only aliases out.
				if b.scopedParam >= 0 && b.scopedAliases[outerID] {
					cb.scopedAliases[id] = true
					if cb.scopedParam < 0 {
						cb.scopedParam = id
					}
				}
				if b.readOnlyAliases[outerID] {
					cb.readOnlyAliases[id] = true
					cb.fn.Locals[id].Kind = KindRef
					cb.fn.Locals[id].IsContainer = false
				}
				if scopedFirstParam || b.scopedParam < 0 || b.capturedOuter[outerID] {
					cb.capturedOuter[id] = true
				}
			}
		}
		return true
	})

	// Hold an active loan on each enclosing locked mutex's synthetic lock-state
	// local so re-entrant `m.WithLock(...)` (including through a cloned handle
	// `h := m.Clone()`, P18) fails with E003, while non-locking `m.Clone()` (P16)
	// and distinct mutex fields `p.A` / `p.B` (P17) remain allowed.
	for ck, lk := range cb.lockedMutexes {
		lockID := cb.lockStateLocal(ck, cb.lockNames[ck], fl.Pos())
		tmpKind := KindRef
		if lk == BorrowMut {
			tmpKind = KindMut
		}
		tmp := cb.newTemp(cb.fn.Locals[lockID].Type, tmpKind, fl.Pos())
		cb.addBorrow(tmp, LocalPlace(lockID), lk, fl.Pos())
		cb.escapedBorrows = append(cb.escapedBorrows, tmp)
	}

	cb.lowerBlockStmt(fl.Body)

	if !cb.isTerminated() {
		cb.emitEscapedBorrowReads(fl.Body.Rbrace)
		if len(cb.namedResults) > 0 {
			vals := make([]Place, len(cb.namedResults))
			for i, id := range cb.namedResults {
				if cb.ownsScopedParam && !cb.inBorrowField && cb.scopedAliases[id] {
					cb.returnedScopedRef = true
					cb.emit(&StmtRawPtrEscape{Place: LocalPlace(cb.scopedParam), Pos: fl.Body.Rbrace})
				}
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
	return cb.returnedScopedRef
}

func (b *builder) emitEscapedBorrowReads(pos token.Pos) {
	for _, id := range b.escapedBorrows {
		b.emit(&StmtRead{Place: LocalPlace(id), Pos: pos})
	}
}

func (b *builder) exprMentionsScopedAlias(expr ast.Expr) bool {
	if b.scopedParam < 0 || expr == nil {
		return false
	}
	found := false
	ast.Inspect(expr, func(n ast.Node) bool {
		if found {
			return false
		}
		ident, ok := n.(*ast.Ident)
		if !ok || ident.Name == "_" {
			return true
		}
		if v, ok := b.info.ObjectOf(ident).(*types.Var); ok {
			if id, exists := b.vars[v]; exists && b.scopedAliases[id] {
				found = true
				return false
			}
		}
		return true
	})
	return found
}

func (b *builder) exprMentionsReadOnlyAlias(expr ast.Expr) bool {
	if len(b.readOnlyAliases) == 0 || expr == nil {
		return false
	}
	found := false
	ast.Inspect(expr, func(n ast.Node) bool {
		if found {
			return false
		}
		ident, ok := n.(*ast.Ident)
		if !ok || ident.Name == "_" {
			return true
		}
		if v, ok := b.info.ObjectOf(ident).(*types.Var); ok {
			if id, exists := b.vars[v]; exists && b.readOnlyAliases[id] {
				found = true
				return false
			}
		}
		return true
	})
	return found
}

// callReturnsIndependentCopy reports whether call is a schema-annotated function
// or method whose first return value is explicitly declared as an independent
// copy (not borrowing from any argument or receiver), e.g. `json.Unmarshal`.
func (b *builder) callReturnsIndependentCopy(call *ast.CallExpr) bool {
	if call == nil || b.reg == nil {
		return false
	}
	if selExpr, ok := unwrapParens(call.Fun).(*ast.SelectorExpr); ok {
		if sel, ok := b.info.Selections[selExpr]; ok && (sel.Kind() == types.MethodVal || sel.Kind() == types.MethodExpr) {
			if ms, found := b.lookupMethodSpec(sel.Recv(), sel, selExpr.Sel.Name); found && len(ms.Returns) > 0 {
				return ms.Returns[0].Mode == schema.ModeCopy && ms.Returns[0].BorrowsFrom == ""
			}
		}
	}
	if fnObj, _ := b.calleeFunc(call.Fun); fnObj != nil && fnObj.Pkg() != nil {
		if fs, found := b.reg.LookupFunc(fnObj.Pkg().Path(), fnObj.Name()); found && len(fs.Returns) > 0 {
			return fs.Returns[0].Mode == schema.ModeCopy && fs.Returns[0].BorrowsFrom == ""
		}
	}
	return false
}

// exprCarriesScopedRef reports whether expr evaluates to a reference-bearing
// value that may carry or alias a scoped callback parameter/guard (including
// when wrapped in a struct/slice/map literal or boxed into error/any).
func (b *builder) exprCarriesScopedRef(expr ast.Expr) bool {
	if b.scopedParam < 0 || expr == nil {
		return false
	}
	t := b.info.TypeOf(expr)
	if !ContainsRefType(t) {
		return false
	}
	switch e := unwrapParens(expr).(type) {
	case *ast.Ident:
		if e.Name == "_" {
			return false
		}
		if v, ok := b.info.ObjectOf(e).(*types.Var); ok {
			if id, exists := b.vars[v]; exists && b.scopedAliases[id] {
				return true
			}
		}
		return false
	case *ast.UnaryExpr:
		if e.Op == token.AND {
			return b.exprMentionsScopedAlias(e.X)
		}
		return b.exprCarriesScopedRef(e.X)
	case *ast.CompositeLit:
		for _, elt := range e.Elts {
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				if b.exprCarriesScopedRef(kv.Key) || b.exprCarriesScopedRef(kv.Value) {
					return true
				}
			} else if b.exprCarriesScopedRef(elt) {
				return true
			}
		}
		return false
	case *ast.CallExpr:
		// Type conversions like `error(taggedError{p})` or `any(g)`.
		if tv, ok := b.info.Types[e.Fun]; ok && tv.IsType() {
			return len(e.Args) > 0 && b.exprCarriesScopedRef(e.Args[0])
		}
		if b.callReturnsIndependentCopy(e) {
			return false
		}
		// Scoped callback helpers (own.With, own.WithMut, own.WithLock, own.WithRLock,
		// own.WithRWLock) with an inline FuncLit validate their own return statements
		// inside the callback body; do not falsely taint their return value just
		// because the outer guard `g` was passed as the borrowed receiver/arg0.
		if fnObj, _ := b.calleeFunc(e.Fun); fnObj != nil && fnObj.Pkg() != nil && isOwnPkgPath(fnObj.Pkg().Path()) {
			switch fnObj.Name() {
			case "With", "WithMut", "WithLock", "WithRLock", "WithRWLock":
				if len(e.Args) >= 2 {
					if _, isLit := unwrapParens(e.Args[1]).(*ast.FuncLit); isLit {
						return false
					}
				}
			}
		}
		// Check receiver (for method calls) and all arguments.
		if selExpr, ok := unwrapParens(e.Fun).(*ast.SelectorExpr); ok {
			if sel, ok := b.info.Selections[selExpr]; ok && sel.Kind() == types.MethodVal {
				if b.exprCarriesScopedRef(selExpr.X) {
					return true
				}
			}
		}
		for _, arg := range e.Args {
			if b.exprCarriesScopedRef(arg) {
				return true
			}
		}
		return false
	case *ast.FuncLit:
		return b.exprMentionsScopedAlias(e)
	case *ast.SelectorExpr, *ast.IndexExpr, *ast.SliceExpr, *ast.StarExpr, *ast.TypeAssertExpr:
		return b.exprMentionsScopedAlias(e)
	default:
		return b.exprMentionsScopedAlias(e)
	}
}

// exprRootIsScopedAlias reports whether a pointer-producing expression (used in
// BorrowField / BorrowFieldMut projections) is rooted at a scoped alias rather
// than an unrelated outer or global variable (e.g. `&p.A` or `&p.Items[i]` is
// true, while `&y` or `&y[p.Idx]` is false).
func (b *builder) exprRootIsScopedAlias(expr ast.Expr) bool {
	if b.scopedParam < 0 || expr == nil {
		return false
	}
	cur := unwrapParens(expr)
	if u, ok := cur.(*ast.UnaryExpr); ok && u.Op == token.AND {
		cur = unwrapParens(u.X)
	}
	for {
		switch e := cur.(type) {
		case *ast.SelectorExpr:
			cur = unwrapParens(e.X)
		case *ast.IndexExpr:
			cur = unwrapParens(e.X)
		case *ast.SliceExpr:
			cur = unwrapParens(e.X)
		case *ast.StarExpr:
			cur = unwrapParens(e.X)
		case *ast.Ident:
			if e.Name == "_" {
				return false
			}
			if v, ok := b.info.ObjectOf(e).(*types.Var); ok {
				if id, exists := b.vars[v]; exists && b.scopedAliases[id] {
					return true
				}
			}
			return false
		default:
			return false
		}
	}
}

func (b *builder) isOuterWriteTarget(lhs ast.Expr) bool {
	if lhs == nil {
		return false
	}
	cur := unwrapParens(lhs)
	for {
		switch e := cur.(type) {
		case *ast.IndexExpr:
			cur = unwrapParens(e.X)
		case *ast.SliceExpr:
			cur = unwrapParens(e.X)
		case *ast.SelectorExpr:
			if sel, ok := b.info.Selections[e]; ok && sel.Kind() == types.FieldVal {
				cur = unwrapParens(e.X)
				continue
			}
			// Package-qualified global variable, e.g. pkg.Global = p.
			if _, ok := b.info.ObjectOf(e.Sel).(*types.Var); ok {
				return true
			}
			return false
		case *ast.StarExpr:
			cur = unwrapParens(e.X)
		case *ast.Ident:
			if e.Name == "_" {
				return false
			}
			v, ok := b.info.ObjectOf(e).(*types.Var)
			if !ok {
				return false
			}
			id, exists := b.vars[v]
			if !exists {
				// Package-level global or outer variable not declared locally.
				return true
			}
			return b.capturedOuter[id]
		default:
			return false
		}
	}
}

func (b *builder) checkScopedCallbackEscape(lhs, rhs ast.Expr, pos token.Pos) {
	if rhs == nil {
		return
	}
	// Propagate read-only taint when a ref-bearing local alias is created from
	// a read-only own.With / BorrowField parameter (e.g. `a := *p` on `*[]int`, P08).
	if len(b.readOnlyAliases) > 0 {
		rhsType := b.info.TypeOf(rhs)
		if ContainsRefType(rhsType) && b.exprMentionsReadOnlyAlias(rhs) {
			if p, ok := b.placeOf(lhs); ok && len(p.Projections) == 0 {
				b.readOnlyAliases[p.Base] = true
				b.fn.Locals[p.Base].Kind = KindRef
				b.fn.Locals[p.Base].IsContainer = false
			}
		}
	}
	if b.scopedParam < 0 {
		return
	}
	if !b.exprCarriesScopedRef(rhs) {
		return
	}
	if b.isOuterWriteTarget(lhs) {
		b.emit(&StmtRawPtrEscape{Place: LocalPlace(b.scopedParam), Pos: pos})
		return
	}
	if p, ok := b.placeOf(lhs); ok {
		if b.scopedAliases == nil {
			b.scopedAliases = make(map[LocalID]bool)
		}
		b.scopedAliases[p.Base] = true
	}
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

func stmtContainsLabel(stmt ast.Stmt) bool {
	if stmt == nil {
		return false
	}
	found := false
	ast.Inspect(stmt, func(n ast.Node) bool {
		if found {
			return false
		}
		if _, isFunc := n.(*ast.FuncLit); isFunc {
			return false
		}
		if _, isLabel := n.(*ast.LabeledStmt); isLabel {
			found = true
			return false
		}
		return true
	})
	return found
}

func (b *builder) lowerBlockStmt(blk *ast.BlockStmt) {
	if blk == nil {
		return
	}
	for _, stmt := range blk.List {
		if b.isTerminated() && !stmtContainsLabel(stmt) {
			continue
		}
		b.lowerStmt(stmt, "")
	}
}

func (b *builder) lowerStmt(stmt ast.Stmt, label string) {
	if stmt == nil {
		return
	}
	if b.isTerminated() {
		if _, isLabel := stmt.(*ast.LabeledStmt); !isLabel && !stmtContainsLabel(stmt) {
			return
		}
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
		labelBB := b.getOrCreateLabelBlock(s.Label.Name)
		if !b.isTerminated() {
			b.terminate(&TermGoto{Target: labelBB})
		}
		b.cur = labelBB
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
	if b.scopedParam >= 0 && ContainsRefType(valType) && b.exprMentionsScopedAlias(s.Value) {
		b.emit(&StmtRawPtrEscape{Place: LocalPlace(b.scopedParam), Pos: s.Pos()})
	}
	valKind, _, _ := classifyType(valType, b.reg)
	if p, ok := b.placeOf(s.Value); ok {
		if len(p.Projections) > 0 {
			b.lowerIndexSubexprs(s.Value)
		}
		effKind := b.fn.Locals[p.Base].Kind
		if len(p.Projections) > 0 {
			effKind = valKind
		}
		if effKind == KindRef || effKind == KindMut {
			if len(p.Projections) == 0 && b.fn.Locals[p.Base].Kind != KindRef && b.fn.Locals[p.Base].Kind != KindMut {
				b.fn.Locals[p.Base].Kind = effKind
			}
			b.emit(&StmtSpawn{Captured: []Place{p}, ViaChannel: true, Pos: s.Pos()})
			b.emit(&StmtRead{Place: p, Pos: s.Value.Pos()})
			return
		}
		if effKind == KindOwned {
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
	prevEsc := b.inEscaping
	b.inEscaping = true
	b.lowerValueArg(s.Value, "chan<-")
	b.inEscaping = prevEsc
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
			b.checkScopedCallbackEscape(vs.Names[i], vs.Values[i], s.Pos())
			if targets[i] == nil {
				b.lowerDiscardedExpr(vs.Values[i])
			} else {
				delete(b.errGuards, targets[i].Base)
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

	// Parallel multi-assignment (e.g., `a, b = b, a`): per the Go spec, all
	// RHS expressions are evaluated before any LHS destination is updated.
	if len(s.Lhs) > 1 && len(s.Rhs) == len(s.Lhs) {
		tmpPlaces := make([]*Place, len(s.Rhs))
		for i, rhs := range s.Rhs {
			lhs := s.Lhs[i]
			b.checkScopedCallbackEscape(lhs, rhs, s.Pos())
			if ident, ok := lhs.(*ast.Ident); ok && ident.Name == "_" {
				b.lowerDiscardedExpr(rhs)
				continue
			}
			b.lowerIndexSubexprs(lhs)
			rhsType := b.info.TypeOf(rhs)
			tmp := b.newTemp(rhsType, KindCopy, rhs.Pos())
			tp := LocalPlace(tmp)
			b.lowerExprInto(rhs, &tp)
			tmpPlaces[i] = &tp
		}
		for i, lhs := range s.Lhs {
			if tmpPlaces[i] == nil {
				continue
			}
			tmpPlace := *tmpPlaces[i]
			lhsPlace, ok := b.writeTargetPlaceOf(lhs)
			if !ok {
				b.lowerExpr(lhs)
				continue
			}
			if len(lhsPlace.Projections) > 0 {
				b.assignTempToProjectedLHS(lhsPlace, tmpPlace, s.Pos())
				continue
			}
			delete(b.errGuards, lhsPlace.Base)
			delete(b.methodVals, lhsPlace.Base)
			delete(b.closureEffects, lhsPlace.Base)
			if mv, hasMV := b.methodVals[tmpPlace.Base]; hasMV {
				b.methodVals[lhsPlace.Base] = mv
			}
			if ce, hasCE := b.closureEffects[tmpPlace.Base]; hasCE {
				b.closureEffects[lhsPlace.Base] = ce
			}
			srcKind := b.fn.Locals[tmpPlace.Base].Kind
			isMove := srcKind == KindOwned || srcKind == KindMut
			if (srcKind == KindRef || srcKind == KindMut) && b.fn.Locals[lhsPlace.Base].Kind == KindCopy {
				b.fn.Locals[lhsPlace.Base].Kind = srcKind
			}
			b.emit(&StmtAssign{
				Target: lhsPlace,
				Source: tmpPlace,
				IsMove: isMove,
				Pos:    s.Pos(),
			})
		}
		return
	}

	// Single-pair assignment.
	for i := 0; i < len(s.Lhs) && i < len(s.Rhs); i++ {
		lhs := s.Lhs[i]
		rhs := s.Rhs[i]
		b.checkScopedCallbackEscape(lhs, rhs, s.Pos())
		if ident, ok := lhs.(*ast.Ident); ok && ident.Name == "_" {
			b.lowerDiscardedExpr(rhs)
			continue
		}
		b.lowerIndexSubexprs(lhs)
		lhsPlace, ok := b.writeTargetPlaceOf(lhs)
		if !ok {
			b.lowerExpr(lhs)
			b.checkGlobalBorrowEscape(rhs, s.Pos())
			prevEsc := b.inEscaping
			b.inEscaping = true
			b.lowerExpr(rhs)
			b.inEscaping = prevEsc
			continue
		}
		if len(lhsPlace.Projections) == 0 {
			delete(b.errGuards, lhsPlace.Base)
		}
		if len(lhsPlace.Projections) > 0 {
			// Struct field, deref, or slice/map index write: s.A = v or sl[i] = v.
			rhsKind, _, _ := classifyType(b.info.TypeOf(rhs), b.reg)
			if srcPlace, isPlace := b.placeOf(rhs); isPlace {
				effKind := b.fn.Locals[srcPlace.Base].Kind
				if len(srcPlace.Projections) > 0 {
					effKind = rhsKind
				}
				if effKind == KindRef || effKind == KindMut {
					b.assignTempToProjectedLHS(lhsPlace, srcPlace, s.Pos())
					continue
				}
			}
			if rhsKind == KindRef || rhsKind == KindMut {
				if tmpPlace, hasTmp := b.resolveOrMaterializePlace(rhs); hasTmp {
					b.assignTempToProjectedLHS(lhsPlace, tmpPlace, s.Pos())
					continue
				}
			}
			prevEsc := b.inEscaping
			b.inEscaping = true
			b.lowerValueArg(rhs, "assign")
			b.inEscaping = prevEsc
			if lhsPlace.Projections[len(lhsPlace.Projections)-1].Kind == ProjField {
				b.emit(&StmtInit{Target: lhsPlace, Pos: s.Pos()})
			}
			if p, isPlace := b.placeOf(rhs); isPlace && b.fn.Locals[p.Base].HasRef {
				b.emit(&StmtAssign{Target: lhsPlace, Source: p, IsMove: false, Pos: s.Pos()})
			}
			b.emit(&StmtWrite{Place: lhsPlace, Pos: s.Pos()})
			continue
		}
		b.lowerExprInto(rhs, &lhsPlace)
	}
}

// checkGlobalBorrowEscape rejects assigning a local borrow (`own.Ref`/`own.Mut`)
// or a closure capturing a local borrow into a package-level global variable.
func (b *builder) checkGlobalBorrowEscape(rhs ast.Expr, pos token.Pos) {
	u := unwrapParens(rhs)
	if fl, ok := u.(*ast.FuncLit); ok && fl.Body != nil {
		seen := make(map[LocalID]bool)
		var caps []Place
		ast.Inspect(fl.Body, func(n ast.Node) bool {
			ident, ok := n.(*ast.Ident)
			if !ok || ident.Name == "_" {
				return true
			}
			if v, ok := b.info.ObjectOf(ident).(*types.Var); ok {
				if id, exists := b.vars[v]; exists && !seen[id] {
					seen[id] = true
					k := b.fn.Locals[id].Kind
					if k == KindRef || k == KindMut {
						caps = append(caps, LocalPlace(id))
					}
				}
			}
			return true
		})
		if len(caps) > 0 {
			b.emit(&StmtSpawn{Captured: caps, EscapeCallee: "package global", Pos: pos})
		}
		return
	}
	rhsKind, _, _ := classifyType(b.info.TypeOf(rhs), b.reg)
	if p, ok := b.placeOf(rhs); ok {
		effKind := b.fn.Locals[p.Base].Kind
		if len(p.Projections) > 0 {
			effKind = rhsKind
		}
		if effKind == KindRef || effKind == KindMut {
			b.emit(&StmtSpawn{Captured: []Place{p}, EscapeCallee: "package global", Pos: pos})
		}
		return
	}
	if rhsKind == KindRef || rhsKind == KindMut {
		if p, ok := b.resolveOrMaterializePlace(rhs); ok {
			b.emit(&StmtSpawn{Captured: []Place{p}, EscapeCallee: "package global", Pos: pos})
		}
	}
}

func (b *builder) assignTempToProjectedLHS(lhsPlace, srcPlace Place, pos token.Pos) {
	srcKind := b.fn.Locals[srcPlace.Base].Kind
	if srcKind == KindRef || srcKind == KindMut {
		bkind := BorrowShared
		if srcKind == KindMut {
			bkind = BorrowMut
		}
		b.emit(&StmtRead{Place: srcPlace, Pos: pos})
		b.addReborrowMerge(lhsPlace.Base, srcPlace.Base, bkind, pos, true)
	} else if srcKind == KindOwned {
		b.emit(&StmtMove{Place: srcPlace, Reason: "assign", Pos: pos})
	} else {
		b.emit(&StmtRead{Place: srcPlace, Pos: pos})
	}
	if lhsPlace.Projections[len(lhsPlace.Projections)-1].Kind == ProjField {
		b.emit(&StmtInit{Target: lhsPlace, Pos: pos})
	}
	b.emit(&StmtWrite{Place: lhsPlace, Pos: pos})
}

func (b *builder) lowerMultiRHS(rhs ast.Expr, targets []*Place, pos token.Pos) {
	for _, t := range targets {
		if t != nil && len(t.Projections) == 0 {
			delete(b.errGuards, t.Base)
		}
	}
	rhs = unwrapParens(rhs)
	if call, ok := rhs.(*ast.CallExpr); ok {
		targets = b.materializeDiscardedMustDropTargets(call, targets)
		b.lowerCall(call, targets)
		b.recordErrGuards(targets)
		return
	}
	// Comma-ok map lookup: `v, ok := m[k]` — preserve borrow origins stored in m.
	if idxExpr, ok := rhs.(*ast.IndexExpr); ok {
		b.lowerExpr(idxExpr.Index)
		if srcPlace, hasSrc := b.placeOf(idxExpr.X); hasSrc {
			b.emit(&StmtRead{Place: srcPlace, Pos: pos})
			if len(targets) > 0 && targets[0] != nil {
				srcKind := b.fn.Locals[srcPlace.Base].Kind
				tgtKind := b.fn.Locals[targets[0].Base].Kind
				if srcKind == KindRef || srcKind == KindMut || tgtKind == KindRef || tgtKind == KindMut {
					bk := BorrowShared
					if srcKind == KindMut || tgtKind == KindMut {
						bk = BorrowMut
					}
					b.addReborrow(targets[0].Base, srcPlace.Base, bk, pos)
				} else {
					b.emit(&StmtInit{Target: *targets[0], Pos: pos})
				}
			}
			for i := 1; i < len(targets); i++ {
				if targets[i] != nil {
					b.emit(&StmtInit{Target: *targets[i], Pos: pos})
				}
			}
			return
		}
	}
	// Comma-ok type assertion: `v, ok := a.(T)` — preserve borrow/owned origins from a.
	if taExpr, ok := rhs.(*ast.TypeAssertExpr); ok {
		if srcPlace, hasSrc := b.resolveOrMaterializePlace(taExpr.X); hasSrc {
			if len(targets) > 0 && targets[0] != nil {
				b.assignTypeAssertInto(srcPlace, targets[0], pos)
			}
			for i := 1; i < len(targets); i++ {
				if targets[i] != nil {
					b.emit(&StmtInit{Target: *targets[i], Pos: pos})
				}
			}
			return
		}
	}
	// Channel recv or other comma-ok expressions.
	b.lowerExpr(rhs)
	for _, t := range targets {
		if t != nil {
			b.emit(&StmtInit{Target: *t, Pos: pos})
		}
	}
}

func (b *builder) assignTypeAssertInto(srcPlace Place, target *Place, pos token.Pos) {
	srcKind := b.fn.Locals[srcPlace.Base].Kind
	tgtKind := b.fn.Locals[target.Base].Kind
	if srcKind == KindRef || srcKind == KindMut || tgtKind == KindRef || tgtKind == KindMut {
		if tgtKind == KindCopy && (srcKind == KindRef || srcKind == KindMut) {
			b.fn.Locals[target.Base].Kind = srcKind
		}
		b.emit(&StmtAssign{
			Target: *target,
			Source: srcPlace,
			IsMove: srcKind == KindMut,
			Pos:    pos,
		})
		return
	}
	if srcKind == KindOwned {
		b.emit(&StmtAssign{
			Target: *target,
			Source: srcPlace,
			IsMove: true,
			Pos:    pos,
		})
		return
	}
	b.emit(&StmtRead{Place: srcPlace, Pos: pos})
	b.emit(&StmtInit{Target: *target, Pos: pos})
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
		if ce, hasCE := b.closureEffects[p.Base]; hasCE {
			for _, arg := range s.Call.Args {
				b.lowerValueArg(arg, "defer closure()")
			}
			b.applyClosureSummary(ce, s.Pos(), true)
			return
		}
	}
	if selExpr, ok := unwrapParens(s.Call.Fun).(*ast.SelectorExpr); ok {
		if sel, ok := b.info.Selections[selExpr]; ok {
			if sel.Kind() == types.MethodVal {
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
			} else if sel.Kind() == types.MethodExpr && len(s.Call.Args) >= 1 {
				if recvPlace, hasRecv := b.argPlaceUnwrappingAddr(s.Call.Args[0]); hasRecv {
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
	}
	// Handle `defer func(...) { ... }(...)`: only mark an outer MustDrop local
	// as deferred-dropped if every exit path through the closure body drops it.
	if fl, ok := unwrapParens(s.Call.Fun).(*ast.FuncLit); ok && fl.Body != nil {
		// Check if any parameter `c` of the deferred closure is unconditionally
		// dropped in fl.Body and corresponds to an outer MustDrop argument `f`
		// (e.g. `defer func(c *os.File) { c.Close() }(f)`).
		deferredParamArgs := make(map[int]bool)
		if fl.Type != nil && fl.Type.Params != nil {
			paramVars := make([]*types.Var, 0, len(s.Call.Args))
			for _, field := range fl.Type.Params.List {
				if len(field.Names) == 0 {
					paramVars = append(paramVars, nil)
					continue
				}
				for _, name := range field.Names {
					v, _ := b.info.Defs[name].(*types.Var)
					paramVars = append(paramVars, v)
				}
			}
			for i, arg := range s.Call.Args {
				if i >= len(paramVars) || paramVars[i] == nil {
					continue
				}
				if p, ok := b.placeOf(arg); ok && len(p.Projections) == 0 && b.fn.Locals[p.Base].MustDrop {
					if b.stmtsAlwaysDropVar(fl.Body.List, paramVars[i]) {
						deferredParamArgs[i] = true
						b.emit(&StmtDrop{
							Place:    p,
							Explicit: true,
							Deferred: true,
							Reason:   "defer func()",
							Pos:      s.Pos(),
						})
					}
				}
			}
		}
		for i, arg := range s.Call.Args {
			if deferredParamArgs[i] {
				continue
			}
			b.lowerValueArg(arg, "defer func()")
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
					Place:        LocalPlace(id),
					Explicit:     true,
					Deferred:     true,
					ByRefCapture: true,
					Reason:       "defer func()",
					Pos:          s.Pos(),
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

func (b *builder) stmtsAlwaysDropVar(stmts []ast.Stmt, target *types.Var) bool {
	for _, st := range stmts {
		switch s := st.(type) {
		case *ast.ExprStmt:
			if b.exprDirectlyDropsVar(s.X, target) {
				return true
			}
		case *ast.AssignStmt:
			for _, rhs := range s.Rhs {
				if b.exprDirectlyDropsVar(rhs, target) {
					return true
				}
			}
		case *ast.BlockStmt:
			if b.stmtsAlwaysDropVar(s.List, target) {
				return true
			}
		}
	}
	return false
}

func (b *builder) exprDirectlyDropsVar(expr ast.Expr, target *types.Var) bool {
	call, ok := unwrapParens(expr).(*ast.CallExpr)
	if !ok {
		return false
	}
	selExpr, ok := unwrapParens(call.Fun).(*ast.SelectorExpr)
	if !ok {
		return false
	}
	sel, ok := b.info.Selections[selExpr]
	if !ok || sel.Kind() != types.MethodVal {
		return false
	}
	ident, ok := unwrapParens(selExpr.X).(*ast.Ident)
	if !ok || b.info.ObjectOf(ident) != target {
		return false
	}
	if spec, ok := b.lookupMethodSpec(sel.Recv(), sel, selExpr.Sel.Name); ok && spec.Receiver == schema.ModeMove {
		return true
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
			if ce, hasCE := b.closureEffects[id]; hasCE {
				allCE := make([]LocalID, 0, len(ce.mustDrops)+len(ce.mayDrops)+len(ce.writes)+len(ce.reads))
				allCE = append(allCE, ce.mustDrops...)
				allCE = append(allCE, ce.mayDrops...)
				allCE = append(allCE, ce.writes...)
				allCE = append(allCE, ce.reads...)
				for _, cid := range allCE {
					if !seen[cid] {
						seen[cid] = true
						captured = append(captured, LocalPlace(cid))
					}
				}
			}
			if mv, hasMV := b.methodVals[id]; hasMV && !seen[mv.recvPlace.Base] {
				seen[mv.recvPlace.Base] = true
				captured = append(captured, mv.recvPlace)
			}
		}
		return true
	})

	var mutated []Place
	seenMut := make(map[LocalID]bool)
	recordMutated := func(id LocalID) {
		if seenMut[id] || int(id) < 0 || int(id) >= len(b.fn.Locals) {
			return
		}
		loc := b.fn.Locals[id]
		if loc.Kind == KindCopy && isMutableRefType(loc.Type) {
			seenMut[id] = true
			mutated = append(mutated, LocalPlace(id))
		}
	}

	if fl, ok := unwrapParens(s.Call.Fun).(*ast.FuncLit); ok {
		prevClosures := len(b.closures)
		b.buildClosureFunc(fl)
		if len(b.closures) > prevClosures {
			summary := b.summarizeClosure(fl, b.closures[prevClosures])
			for _, id := range summary.writes {
				recordMutated(id)
			}
		}
	} else if selExpr, ok := unwrapParens(s.Call.Fun).(*ast.SelectorExpr); ok {
		// Direct `go c.Inc()` on an unannotated pointer-receiver method of a raw pointer.
		if sel, ok := b.info.Selections[selExpr]; ok && sel.Kind() == types.MethodVal {
			if recvPlace, hasRecv := b.placeOf(selExpr.X); hasRecv {
				if fnObj, ok := sel.Obj().(*types.Func); ok {
					if msig, ok := fnObj.Type().(*types.Signature); ok && msig.Recv() != nil {
						if _, isPtr := types.Unalias(msig.Recv().Type()).(*types.Pointer); isPtr {
							if _, hasSpec := b.lookupMethodSpec(sel.Recv(), sel, selExpr.Sel.Name); !hasSpec {
								recordMutated(recvPlace.Base)
							}
						}
					}
				}
			}
		}
	} else if p, ok := b.placeOf(s.Call.Fun); ok && len(p.Projections) == 0 {
		if ce, hasCE := b.closureEffects[p.Base]; hasCE {
			for _, id := range ce.writes {
				recordMutated(id)
			}
		}
	}

	b.emit(&StmtSpawn{
		Captured: captured,
		Mutated:  mutated,
		Pos:      s.Pos(),
	})
	if b.scopedParam >= 0 && b.exprMentionsScopedAlias(s.Call) {
		b.emit(&StmtRawPtrEscape{Place: LocalPlace(b.scopedParam), Pos: s.Pos()})
	}
}

// isMutableRefType reports whether t is a raw pointer, slice, or map (excluding
// channels, functions, and interfaces like error) whose mutation across
// goroutines without synchronization constitutes a Go data race.
func isMutableRefType(t types.Type) bool {
	if t == nil {
		return false
	}
	t = types.Unalias(t)
	switch t.Underlying().(type) {
	case *types.Pointer, *types.Slice, *types.Map:
		return true
	}
	return false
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

	guarded, guardedErrID, errOnThen := b.matchErrGuard(s.Cond)
	if len(guarded) > 0 && guardedErrID >= 0 {
		delete(b.errGuards, guardedErrID)
	}

	if s.Else != nil {
		elseBB := b.fn.NewBlock("if.else")
		b.terminate(&TermBranch{True: thenBB, False: elseBB})

		b.branchDepth++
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
		b.branchDepth--
	} else if len(guarded) > 0 && !errOnThen {
		// e.g. `if f, err := os.Open(p); err == nil { defer f.Close() }`
		// On the implicit false branch (`err != nil`), `f` was never acquired.
		elseBB := b.fn.NewBlock("if.else.err")
		b.terminate(&TermBranch{True: thenBB, False: elseBB})

		b.branchDepth++
		b.cur = thenBB
		b.lowerBlockStmt(s.Body)
		if !b.isTerminated() {
			b.terminate(&TermGoto{Target: afterBB})
		}

		b.cur = elseBB
		for _, resID := range guarded {
			b.emit(&StmtDrop{Place: LocalPlace(resID), Explicit: false, Reason: "unacquired on error path", Pos: s.Pos()})
		}
		b.terminate(&TermGoto{Target: afterBB})
		b.branchDepth--
	} else {
		b.terminate(&TermBranch{True: thenBB, False: afterBB})

		b.branchDepth++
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
		b.branchDepth--
	}

	b.cur = afterBB
}

// matchErrGuard checks whether cond is `err != nil` (returns guarded, errID, true) or
// `err == nil` (returns guarded, errID, false) for an error local guarding MustDrop resources.
func (b *builder) matchErrGuard(cond ast.Expr) ([]LocalID, LocalID, bool) {
	bin, ok := unwrapParens(cond).(*ast.BinaryExpr)
	if !ok || (bin.Op != token.NEQ && bin.Op != token.EQL) {
		return nil, -1, false
	}
	var errIdent *ast.Ident
	if isNilIdent(bin.Y) {
		errIdent, _ = unwrapParens(bin.X).(*ast.Ident)
	} else if isNilIdent(bin.X) {
		errIdent, _ = unwrapParens(bin.Y).(*ast.Ident)
	}
	if errIdent == nil {
		return nil, -1, false
	}
	p, ok := b.placeOf(errIdent)
	if !ok || len(p.Projections) > 0 {
		return nil, -1, false
	}
	guarded := b.errGuards[p.Base]
	if len(guarded) == 0 {
		return nil, -1, false
	}
	return guarded, p.Base, bin.Op == token.NEQ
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
	rangeSrc, hasRangeSrc := b.placeOf(s.X)
	// P11: Ranging by value (`for _, x := range xs`) over a slice/array/map of
	// move-only owned elements copies every element into x, consuming xs so a
	// second value-range loop cannot drop the same elements twice.
	// Index-only iteration (`for i := range xs`) and channel ranges do not move xs.
	rangeMovesSrc := false
	if hasRangeSrc && s.Value != nil {
		if ident, isBlank := s.Value.(*ast.Ident); !isBlank || ident.Name != "_" {
			isChan := false
			if xt := b.info.TypeOf(s.X); xt != nil {
				_, isChan = types.Unalias(xt).Underlying().(*types.Chan)
			}
			if !isChan {
				if valType := b.info.TypeOf(s.Value); valType != nil {
					if vk, _, _ := classifyType(valType, b.reg); vk == KindOwned {
						rangeMovesSrc = true
					}
				}
			}
		}
	}
	if rangeMovesSrc {
		b.emit(&StmtMove{Place: rangeSrc, Reason: "consumed", Pos: s.Value.Pos()})
		goto rangeBlocks
	}
	// If ranging over an escaping call like `sh.Deref()` / `x.Get()` whose
	// element type contains references (e.g. `[][]int`), flag E010 when the
	// element value is bound (allowing mutation of inner slices/maps).
	if s.Value != nil {
		if ident, isBlank := s.Value.(*ast.Ident); !isBlank || ident.Name != "_" {
			if valType := b.info.TypeOf(s.Value); ContainsRefType(valType) {
				prevEsc := b.inEscaping
				b.inEscaping = true
				b.lowerExpr(s.X)
				b.inEscaping = prevEsc
				goto rangeBlocks
			}
		}
	}
	b.lowerExpr(s.X)

rangeBlocks:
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
	b.initRangeVar(s.Key, s.Tok == token.DEFINE, rangeSrc, hasRangeSrc)
	b.initRangeVar(s.Value, s.Tok == token.DEFINE, rangeSrc, hasRangeSrc)
	b.lowerBlockStmt(s.Body)
	if !b.isTerminated() {
		b.terminate(&TermGoto{Target: headerBB})
	}

	b.targets = b.targets[:len(b.targets)-1]
	b.cur = exitBB
}

func (b *builder) initRangeVar(expr ast.Expr, isDef bool, rangeSrc Place, hasRangeSrc bool) {
	if expr == nil {
		return
	}
	var targetPlace Place
	hasTarget := false
	if ident, ok := expr.(*ast.Ident); ok {
		if ident.Name == "_" {
			return
		}
		if isDef {
			if v, ok := b.info.Defs[ident].(*types.Var); ok {
				id := b.ensureVar(v, ident.Pos(), false)
				targetPlace = LocalPlace(id)
				hasTarget = true
			}
		}
	}
	if !hasTarget {
		if p, ok := b.placeOf(expr); ok {
			targetPlace = p
			hasTarget = true
		}
	}
	if !hasTarget {
		return
	}
	if len(targetPlace.Projections) == 0 {
		delete(b.errGuards, targetPlace.Base)
	}
	if hasRangeSrc && len(targetPlace.Projections) == 0 {
		srcKind := b.fn.Locals[rangeSrc.Base].Kind
		tgtKind := b.fn.Locals[targetPlace.Base].Kind
		if srcKind == KindRef || srcKind == KindMut || tgtKind == KindRef || tgtKind == KindMut {
			bk := BorrowShared
			if srcKind == KindMut || tgtKind == KindMut {
				bk = BorrowMut
			}
			b.addReborrow(targetPlace.Base, rangeSrc.Base, bk, expr.Pos())
			return
		}
	}
	b.emit(&StmtInit{Target: targetPlace, Pos: expr.Pos()})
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
	b.lowerSwitchBody(s.Body, label, Place{}, false)
}

func (b *builder) lowerTypeSwitchStmt(s *ast.TypeSwitchStmt, label string) {
	if s.Init != nil {
		b.lowerStmt(s.Init, "")
		if b.isTerminated() {
			return
		}
	}
	var srcPlace Place
	hasSrc := false
	if s.Assign != nil {
		switch a := s.Assign.(type) {
		case *ast.AssignStmt:
			if len(a.Rhs) > 0 {
				if ta, ok := unwrapParens(a.Rhs[0]).(*ast.TypeAssertExpr); ok {
					srcPlace, hasSrc = b.resolveOrMaterializePlace(ta.X)
				}
			}
		case *ast.ExprStmt:
			if ta, ok := unwrapParens(a.X).(*ast.TypeAssertExpr); ok {
				srcPlace, hasSrc = b.resolveOrMaterializePlace(ta.X)
			}
		}
	}
	b.lowerSwitchBody(s.Body, label, srcPlace, hasSrc)
}

func (b *builder) lowerSwitchBody(body *ast.BlockStmt, label string, typeSwitchSrc Place, hasTypeSwitchSrc bool) {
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
			if hasTypeSwitchSrc {
				tp := LocalPlace(id)
				b.assignTypeAssertInto(typeSwitchSrc, &tp, cc.Pos())
			} else {
				b.emit(&StmtInit{Target: LocalPlace(id), Pos: cc.Pos()})
			}
		}
		for _, e := range cc.List {
			b.lowerExpr(e)
		}
		for _, st := range cc.Body {
			if b.isTerminated() && !stmtContainsLabel(st) {
				continue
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

	// Per the Go spec, all channel expressions and send-value operand
	// expressions are evaluated unconditionally in source order BEFORE
	// selecting a communication case. However, ownership transfer of a direct
	// send place (`case ch <- f:`) only occurs on the selected branch so an
	// unselected `default:` or peer case cannot silently discharge a MustDrop
	// resource.
	type pendingSend struct {
		place Place
		kind  OwnershipKind
		pos   token.Pos
	}
	pendingSends := make(map[int]pendingSend)
	for i, cc := range clauses {
		switch comm := cc.Comm.(type) {
		case *ast.SendStmt:
			b.lowerExpr(comm.Chan)
			valType := b.info.TypeOf(comm.Value)
			if b.scopedParam >= 0 && ContainsRefType(valType) && b.exprMentionsScopedAlias(comm.Value) {
				b.emit(&StmtRawPtrEscape{Place: LocalPlace(b.scopedParam), Pos: comm.Pos()})
			}
			valKind, _, _ := classifyType(valType, b.reg)
			if p, ok := b.placeOf(comm.Value); ok {
				if len(p.Projections) > 0 {
					b.lowerIndexSubexprs(comm.Value)
				}
				effKind := b.fn.Locals[p.Base].Kind
				if len(p.Projections) > 0 {
					effKind = valKind
				}
				// Evaluate operand before selection (checks use-after-move/mut-borrow).
				b.emit(&StmtRead{Place: p, Pos: comm.Value.Pos()})
				pendingSends[i] = pendingSend{place: p, kind: effKind, pos: comm.Value.Pos()}
			} else if valKind == KindRef || valKind == KindMut {
				if p, ok := b.resolveOrMaterializePlace(comm.Value); ok {
					pendingSends[i] = pendingSend{place: p, kind: valKind, pos: comm.Value.Pos()}
				}
			} else {
				prevEsc := b.inEscaping
				b.inEscaping = true
				b.lowerValueArg(comm.Value, "chan<-")
				b.inEscaping = prevEsc
			}
		case *ast.ExprStmt:
			b.lowerExpr(comm.X)
		case *ast.AssignStmt:
			for _, rhs := range comm.Rhs {
				if u, ok := unwrapParens(rhs).(*ast.UnaryExpr); ok && u.Op == token.ARROW {
					b.lowerExpr(u.X)
				} else {
					b.lowerExpr(rhs)
				}
			}
		}
	}

	b.terminate(&TermSwitch{Targets: caseBBs})

	b.targets = append(b.targets, branchTarget{
		label:      label,
		breakBB:    exitBB,
		continueBB: -1,
	})

	b.branchDepth++
	for i, cc := range clauses {
		b.cur = caseBBs[i]
		// Transfer ownership / check borrow escape on the selected send case.
		if ps, hasSend := pendingSends[i]; hasSend {
			if ps.kind == KindRef || ps.kind == KindMut {
				b.emit(&StmtSpawn{Captured: []Place{ps.place}, ViaChannel: true, Pos: ps.pos})
			} else if ps.kind == KindOwned {
				b.emit(&StmtMove{Place: ps.place, Reason: "chan<-", Pos: ps.pos})
			}
		}
		// For receive assignments (`v := <-ch`), initialize LHS inside the selected case.
		if as, ok := cc.Comm.(*ast.AssignStmt); ok {
			if as.Tok == token.DEFINE {
				for _, lhs := range as.Lhs {
					if ident, ok := lhs.(*ast.Ident); ok && ident.Name != "_" {
						if v, ok := b.info.Defs[ident].(*types.Var); ok {
							b.ensureVar(v, ident.Pos(), false)
						}
					}
				}
			}
			for _, lhs := range as.Lhs {
				if ident, ok := lhs.(*ast.Ident); ok && ident.Name == "_" {
					continue
				}
				b.lowerIndexSubexprs(lhs)
				if p, ok := b.writeTargetPlaceOf(lhs); ok {
					if len(p.Projections) == 0 {
						b.emit(&StmtInit{Target: p, Pos: as.Pos()})
					} else {
						b.emit(&StmtWrite{Place: p, Pos: as.Pos()})
					}
				}
			}
		}
		for _, st := range cc.Body {
			if b.isTerminated() && !stmtContainsLabel(st) {
				continue
			}
			b.lowerStmt(st, "")
		}
		if !b.isTerminated() {
			b.terminate(&TermGoto{Target: exitBB})
		}
	}
	b.branchDepth--

	b.targets = b.targets[:len(b.targets)-1]
	b.cur = exitBB
}

func (b *builder) lowerReturnStmt(s *ast.ReturnStmt) {
	var vals []Place
	if len(s.Results) == 0 {
		for _, id := range b.namedResults {
			if b.ownsScopedParam && b.scopedParam >= 0 && !b.inBorrowField && b.scopedAliases[id] {
				b.returnedScopedRef = true
				b.emit(&StmtRawPtrEscape{Place: LocalPlace(b.scopedParam), Pos: s.Pos()})
			}
			vals = append(vals, LocalPlace(id))
		}
	} else {
		prevInReturn := b.inReturn
		b.inReturn = true
		for _, res := range s.Results {
			resType := b.info.TypeOf(res)
			if b.inBorrowField {
				// P14: BorrowField / BorrowFieldMut projections must return a pointer
				// rooted in their own scoped parameter, never an unrelated outer/global variable.
				if b.scopedParam < 0 || !b.exprRootIsScopedAlias(res) {
					escPlace := LocalPlace(0)
					if b.scopedParam >= 0 {
						escPlace = LocalPlace(b.scopedParam)
					} else if len(b.fn.Locals) == 0 {
						escPlace = LocalPlace(b.newTemp(resType, KindMut, res.Pos()))
					}
					b.emit(&StmtRawPtrEscape{Place: escPlace, Pos: res.Pos()})
				}
			} else if b.ownsScopedParam && b.scopedParam >= 0 && b.exprCarriesScopedRef(res) {
				// P04: Reject returning any reference-bearing value carrying the scoped
				// param/guard, including concrete error types boxed into `error`.
				b.returnedScopedRef = true
				b.emit(&StmtRawPtrEscape{Place: LocalPlace(b.scopedParam), Pos: res.Pos()})
			}
			if p, ok := b.placeOf(res); ok {
				if len(p.Projections) > 0 {
					b.lowerIndexSubexprs(res)
					resKind, _, _ := classifyType(resType, b.reg)
					if resKind == KindCopy {
						// Copy-kind field/element (e.g. `return v.Label` from a struct
						// holding an `own.Ref`): read the place for move/mut-borrow checks
						// without attaching the container's borrow origins to the return slot.
						b.emit(&StmtRead{Place: p, Pos: res.Pos()})
						tmp := b.newTemp(resType, KindCopy, res.Pos())
						vals = append(vals, LocalPlace(tmp))
						continue
					}
				}
				vals = append(vals, p)
				continue
			}
			// Materialize non-place return expressions (e.g. `return x.Borrow()` or `return &x`)
			// into a temporary so dangling borrow analysis sees the returned loan.
			tmp := b.newTemp(resType, KindCopy, res.Pos())
			tp := LocalPlace(tmp)
			b.lowerExprInto(res, &tp)
			vals = append(vals, tp)
		}
		b.inReturn = prevInReturn
	}
	b.emitEscapedBorrowReads(s.Pos())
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
	case token.GOTO:
		if s.Label != nil {
			b.terminate(&TermGoto{Target: b.getOrCreateLabelBlock(s.Label.Name)})
		}
	}
}

// lowerValueArg lowers an expression being stored into a field, slice, channel,
// or passed by value: moves owned places, flags escaping Mut.Ptr(), otherwise lowers as a normal expression.
func (b *builder) lowerValueArg(expr ast.Expr, reason string) {
	if p, ok := b.placeOf(expr); ok {
		if len(p.Projections) > 0 {
			b.lowerIndexSubexprs(expr)
		}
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
	if !ok || (sel.Kind() != types.MethodVal && sel.Kind() != types.MethodExpr) {
		return false
	}
	pkgPath, typeName, _ := namedTypeInfo(sel.Recv())
	if !isOwnPkgPath(pkgPath) || typeName != "Mut" {
		return false
	}
	var recvPlace Place
	var hasRecv bool
	if sel.Kind() == types.MethodVal {
		recvPlace, hasRecv = b.resolveOrMaterializePlace(selExpr.X)
	} else if len(call.Args) >= 1 {
		recvPlace, hasRecv = b.argPlaceUnwrappingAddr(call.Args[0])
		if !hasRecv {
			recvPlace, hasRecv = b.resolveOrMaterializePlace(call.Args[0])
		}
	}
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

	if target != nil && len(target.Projections) == 0 && b.branchDepth == 0 {
		delete(b.methodVals, target.Base)
		delete(b.closureEffects, target.Base)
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
				recvKind := b.fn.Locals[recvPlace.Base].Kind
				if recvKind == KindRef || recvKind == KindMut {
					bk := BorrowShared
					if recvKind == KindMut {
						bk = BorrowMut
					}
					b.addReborrow(target.Base, recvPlace.Base, bk, rhs.Pos())
					return
				}
				b.emit(&StmtInit{Target: *target, Pos: rhs.Pos()})
				return
			}
		}
	}

	if call, ok := rhs.(*ast.CallExpr); ok {
		// Go type conversion `T(arg)` (e.g. `own.Ref[int](x.Borrow())` or `any(r)`):
		// preserve borrow origins, kinds, and move semantics directly into target.
		if len(call.Args) == 1 && b.info != nil {
			if tv, ok := b.info.Types[call.Fun]; ok && tv.IsType() {
				b.lowerExprInto(call.Args[0], target)
				return
			}
		}
		b.lowerCall(call, []*Place{target})
		return
	}

	// Type assertion: `r := a.(own.Ref[int])` — preserve borrow/owned origins from a.
	if ta, ok := rhs.(*ast.TypeAssertExpr); ok {
		if srcPlace, hasSrc := b.resolveOrMaterializePlace(ta.X); hasSrc {
			b.assignTypeAssertInto(srcPlace, target, rhs.Pos())
			return
		}
	}

	// Address-of `&x` or `&s.Field`: native Go pointer borrow, or `&View{...}`.
	if unary, ok := rhs.(*ast.UnaryExpr); ok && unary.Op == token.AND {
		if p, ok := b.placeOf(unary.X); ok {
			bkind := BorrowMut
			if b.fn.Locals[p.Base].Kind == KindRef {
				bkind = BorrowShared
			}
			b.addBorrow(target.Base, p, bkind, rhs.Pos())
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

	// Slice expression: `sub := sl[low:high]` aliases `sl`'s backing array
	// and preserves read-only KindRef on `(*p)[:]`.
	if se, ok := rhs.(*ast.SliceExpr); ok && len(target.Projections) == 0 {
		b.lowerExpr(se.Low)
		b.lowerExpr(se.High)
		b.lowerExpr(se.Max)
		if basePlace, ok := b.placeOf(se.X); ok {
			baseKind := b.fn.Locals[basePlace.Base].Kind
			if baseKind == KindRef {
				b.fn.Locals[target.Base].Kind = KindRef
				b.emit(&StmtAssign{
					Target: *target,
					Source: basePlace,
					IsMove: false,
					Pos:    rhs.Pos(),
				})
				return
			}
			if len(basePlace.Projections) == 0 && b.fn.Locals[basePlace.Base].HasRef {
				b.emit(&StmtAssign{
					Target: *target,
					Source: basePlace,
					IsMove: false,
					Pos:    rhs.Pos(),
				})
				return
			}
		}
		b.lowerExpr(se.X)
		b.emit(&StmtInit{Target: *target, Pos: rhs.Pos()})
		return
	}

	// Plain place assignment: `b := a` or `b = a`.
	// Both Owned values and exclusive Mut handles are move-only (like Rust `&mut T`).
	if srcPlace, ok := b.placeOf(rhs); ok {
		if len(srcPlace.Projections) > 0 {
			b.lowerIndexSubexprs(rhs)
		}
		if len(srcPlace.Projections) == 0 && len(target.Projections) == 0 {
			if mv, hasMV := b.methodVals[srcPlace.Base]; hasMV {
				b.methodVals[target.Base] = mv
			}
			if ce, hasCE := b.closureEffects[srcPlace.Base]; hasCE {
				b.recordClosureEffect(target.Base, ce)
			}
		}
		rhsType := b.info.TypeOf(rhs)
		effKind := b.fn.Locals[srcPlace.Base].Kind
		if len(srcPlace.Projections) > 0 {
			effKind, _, _ = classifyType(rhsType, b.reg)
			// Reading a plain copy field/element from a struct/container (e.g. `lbl := v.Label`
			// or `a := t.ID`): emit StmtRead + StmtInit so we neither falsely move the field
			// nor attach the container's borrow origins to `lbl`.
			if effKind == KindCopy && !ContainsRefType(rhsType) {
				b.emit(&StmtRead{Place: srcPlace, Pos: rhs.Pos()})
				b.emit(&StmtInit{Target: *target, Pos: rhs.Pos()})
				return
			}
		}
		isMove := effKind == KindOwned || effKind == KindMut
		if (effKind == KindRef || effKind == KindMut) && b.fn.Locals[target.Base].Kind == KindCopy {
			b.fn.Locals[target.Base].Kind = effKind
		}
		if pkgPath, typeName, _ := namedTypeInfo(rhsType); isOwnPkgPath(pkgPath) && (typeName == "Mutex" || typeName == "RWMutex") {
			b.recordMutexAlias(*target, srcPlace)
		}
		b.emit(&StmtAssign{
			Target: *target,
			Source: srcPlace,
			IsMove: isMove,
			Pos:    rhs.Pos(),
		})
		return
	}

	// Assigning `nil` to a nilable MustDrop variable (e.g. `f.Close(); f = nil` or `var f *os.File = nil`):
	// check for overwriting a live resource, but do not resurrect a live MustDrop handle.
	if isNilExpr(rhs, b.info) && len(target.Projections) == 0 && b.fn.Locals[target.Base].MustDrop {
		b.emit(&StmtInit{Target: *target, IsNil: true, Pos: rhs.Pos()})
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
	consumesLocalMustDrop := false
	var mustDropFields []string
	var refAliases []Place

	isStructLit := false
	var structType *types.Struct
	if litType := b.info.TypeOf(lit); litType != nil {
		if st, ok := types.Unalias(litType).Underlying().(*types.Struct); ok {
			isStructLit = true
			structType = st
		}
	}

	lowerElem := func(expr ast.Expr, fieldName string) {
		elemType := b.info.TypeOf(expr)
		elemKind, _, _ := classifyType(elemType, b.reg)
		if p, ok := b.placeOf(expr); ok {
			loc := b.fn.Locals[p.Base]
			if loc.MustDrop && !loc.IsParam && len(p.Projections) == 0 {
				if isStructLit && fieldName != "" {
					mustDropFields = append(mustDropFields, fieldName)
				} else {
					consumesLocalMustDrop = true
				}
			}
			if loc.HasRef && len(p.Projections) == 0 {
				refAliases = append(refAliases, p)
			}
			effKind := loc.Kind
			if len(p.Projections) > 0 {
				effKind = elemKind
			}
			if effKind == KindRef || effKind == KindMut {
				bkind := BorrowShared
				if effKind == KindMut {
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
		prevEsc := b.inEscaping
		b.inEscaping = true
		b.lowerValueArg(expr, "composite literal")
		b.inEscaping = prevEsc
	}

	for idx, elt := range lit.Elts {
		if kv, ok := elt.(*ast.KeyValueExpr); ok {
			fieldName := ""
			if isStructLit {
				if id, ok := kv.Key.(*ast.Ident); ok {
					fieldName = id.Name
				}
			} else {
				lowerElem(kv.Key, "")
			}
			lowerElem(kv.Value, fieldName)
		} else {
			fieldName := ""
			if isStructLit && structType != nil && idx < structType.NumFields() {
				fieldName = structType.Field(idx).Name()
			}
			lowerElem(elt, fieldName)
		}
	}

	if consumesLocalMustDrop && len(target.Projections) == 0 {
		b.fn.Locals[target.Base].MustDrop = true
	}

	if len(borrows) == 0 {
		b.emit(&StmtInit{Target: *target, Pos: lit.Pos()})
	} else {
		for i, be := range borrows {
			b.addReborrowMerge(target.Base, be.local, be.kind, be.pos, i > 0)
		}
	}

	if len(mustDropFields) > 0 && len(target.Projections) == 0 {
		existing := make(map[string]bool, len(b.fn.Locals[target.Base].MustDropFields))
		for _, f := range b.fn.Locals[target.Base].MustDropFields {
			existing[f] = true
		}
		for _, fn := range mustDropFields {
			if !existing[fn] {
				existing[fn] = true
				b.fn.Locals[target.Base].MustDropFields = append(b.fn.Locals[target.Base].MustDropFields, fn)
			}
			b.emit(&StmtInit{Target: target.WithField(fn), Pos: lit.Pos()})
		}
	}
	for _, rp := range refAliases {
		b.emit(&StmtAssign{Target: target.WithField("$alias"), Source: rp, IsMove: false, Pos: lit.Pos()})
	}
}

func (b *builder) summarizeClosure(fl *ast.FuncLit, cfn *Function) closureEffectSummary {
	var summary closureEffectSummary
	if fl == nil || fl.Body == nil || cfn == nil {
		return summary
	}
	closureToOuter := make(map[LocalID]LocalID)
	var calledOuterClosures []LocalID
	var calledOuterMethods []LocalID
	seenCalled := make(map[LocalID]bool)
	ast.Inspect(fl.Body, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			if id, ok := unwrapParens(call.Fun).(*ast.Ident); ok && id.Name != "_" {
				if v, ok := b.info.ObjectOf(id).(*types.Var); ok {
					if oid, exists := b.vars[v]; exists && !seenCalled[oid] {
						seenCalled[oid] = true
						if _, hasCE := b.closureEffects[oid]; hasCE {
							calledOuterClosures = append(calledOuterClosures, oid)
						}
						if _, hasMV := b.methodVals[oid]; hasMV {
							calledOuterMethods = append(calledOuterMethods, oid)
						}
					}
				}
			}
		}
		ident, ok := n.(*ast.Ident)
		if !ok || ident.Name == "_" {
			return true
		}
		if v, ok := b.info.ObjectOf(ident).(*types.Var); ok {
			if oid, exists := b.vars[v]; exists {
				for _, cl := range cfn.Locals {
					if cl.Name == v.Name() && cl.IsParam {
						closureToOuter[cl.ID] = oid
						break
					}
				}
			}
		}
		return true
	})

	seenMustDrop := make(map[LocalID]bool)
	seenMayDrop := make(map[LocalID]bool)
	seenWrite := make(map[LocalID]bool)
	seenRead := make(map[LocalID]bool)
	recordDrop := func(oid LocalID, must bool) {
		if must {
			if !seenMustDrop[oid] {
				seenMustDrop[oid] = true
				summary.mustDrops = append(summary.mustDrops, oid)
			}
		} else {
			if !seenMustDrop[oid] && !seenMayDrop[oid] {
				seenMayDrop[oid] = true
				summary.mayDrops = append(summary.mayDrops, oid)
			}
		}
	}
	for _, bb := range cfn.Blocks {
		for _, st := range bb.Stmts {
			switch s := st.(type) {
			case *StmtDrop:
				if !s.Deferred {
					if oid, ok := closureToOuter[s.Place.Base]; ok {
						always, _ := b.stmtsAlwaysDrop(fl.Body.List, oid)
						recordDrop(oid, always)
					}
				}
			case *StmtMove:
				if oid, ok := closureToOuter[s.Place.Base]; ok {
					always, _ := b.stmtsAlwaysDrop(fl.Body.List, oid)
					recordDrop(oid, always)
				}
			case *StmtAssign:
				if !s.InitOnly && s.IsMove {
					if oid, ok := closureToOuter[s.Source.Base]; ok {
						always, _ := b.stmtsAlwaysDrop(fl.Body.List, oid)
						recordDrop(oid, always)
					}
				}
			case *StmtWrite:
				if oid, ok := closureToOuter[s.Place.Base]; ok && !seenWrite[oid] {
					seenWrite[oid] = true
					summary.writes = append(summary.writes, oid)
				}
			case *StmtBorrow:
				if oid, ok := closureToOuter[s.Borrowed.Base]; ok {
					if s.Kind == BorrowMut && !seenWrite[oid] {
						seenWrite[oid] = true
						summary.writes = append(summary.writes, oid)
					} else if !seenRead[oid] {
						seenRead[oid] = true
						summary.reads = append(summary.reads, oid)
					}
				}
			case *StmtRead:
				if oid, ok := closureToOuter[s.Place.Base]; ok && !seenRead[oid] {
					seenRead[oid] = true
					summary.reads = append(summary.reads, oid)
				}
			}
		}
	}
	// Transitively fold effects of captured outer closures & bound method values invoked inside fl.Body.
	for _, oid := range calledOuterClosures {
		ce := b.closureEffects[oid]
		for _, id := range ce.mustDrops {
			recordDrop(id, false)
		}
		for _, id := range ce.mayDrops {
			recordDrop(id, false)
		}
		for _, id := range ce.writes {
			if !seenWrite[id] {
				seenWrite[id] = true
				summary.writes = append(summary.writes, id)
			}
		}
		for _, id := range ce.reads {
			if !seenRead[id] {
				seenRead[id] = true
				summary.reads = append(summary.reads, id)
			}
		}
	}
	for _, oid := range calledOuterMethods {
		mv := b.methodVals[oid]
		if b.isDropMethod(mv.recvPlace.Base, mv.recvType, mv.sel, mv.methodName) {
			recordDrop(mv.recvPlace.Base, false)
		} else if !seenWrite[mv.recvPlace.Base] {
			seenWrite[mv.recvPlace.Base] = true
			summary.writes = append(summary.writes, mv.recvPlace.Base)
		}
	}
	return summary
}

func (b *builder) recordClosureEffect(target LocalID, summary closureEffectSummary) {
	if b.branchDepth > 0 {
		if prev, exists := b.closureEffects[target]; exists {
			b.closureEffects[target] = mergeClosureSummaries(prev, summary)
			return
		}
		// Assigning a closure inside a single branch (e.g. `if cond { fn = ... }`):
		// any drop is conditional when merging with an unassigned/empty path.
	}
	if len(summary.mustDrops) > 0 || len(summary.mayDrops) > 0 || len(summary.writes) > 0 || len(summary.reads) > 0 {
		b.closureEffects[target] = summary
	}
}

func mergeClosureSummaries(a, b closureEffectSummary) closureEffectSummary {
	var out closureEffectSummary
	aMust := make(map[LocalID]bool, len(a.mustDrops))
	for _, id := range a.mustDrops {
		aMust[id] = true
	}
	bMust := make(map[LocalID]bool, len(b.mustDrops))
	for _, id := range b.mustDrops {
		bMust[id] = true
	}
	seenMay := make(map[LocalID]bool)
	for _, id := range a.mustDrops {
		if bMust[id] {
			out.mustDrops = append(out.mustDrops, id)
		} else if !seenMay[id] {
			seenMay[id] = true
			out.mayDrops = append(out.mayDrops, id)
		}
	}
	for _, id := range b.mustDrops {
		if !aMust[id] && !seenMay[id] {
			seenMay[id] = true
			out.mayDrops = append(out.mayDrops, id)
		}
	}
	for _, id := range append(append([]LocalID(nil), a.mayDrops...), b.mayDrops...) {
		if !aMust[id] || !bMust[id] {
			if !seenMay[id] {
				seenMay[id] = true
				out.mayDrops = append(out.mayDrops, id)
			}
		}
	}
	seenW := make(map[LocalID]bool)
	for _, id := range append(append([]LocalID(nil), a.writes...), b.writes...) {
		if !seenW[id] {
			seenW[id] = true
			out.writes = append(out.writes, id)
		}
	}
	seenR := make(map[LocalID]bool)
	for _, id := range append(append([]LocalID(nil), a.reads...), b.reads...) {
		if !seenR[id] {
			seenR[id] = true
			out.reads = append(out.reads, id)
		}
	}
	return out
}

func (b *builder) applyClosureSummary(ce closureEffectSummary, pos token.Pos, deferred bool) {
	if deferred {
		for _, id := range ce.mustDrops {
			b.emit(&StmtDrop{
				Place:        LocalPlace(id),
				Explicit:     true,
				Deferred:     true,
				ByRefCapture: true,
				Reason:       "defer closure()",
				Pos:          pos,
			})
		}
		return
	}
	for _, id := range ce.mustDrops {
		b.emit(&StmtDrop{Place: LocalPlace(id), Explicit: true, Reason: "closure call", Pos: pos})
	}
	if len(ce.mayDrops) > 0 {
		// Model conditional drops with a synthetic CFG branch so post-call uses
		// fail with E001 AND callers that rely on the closure to close a MustDrop
		// resource still get E008 along the non-dropping path.
		dropBB := b.fn.NewBlock("closure.maydrop")
		afterBB := b.fn.NewBlock("closure.after")
		b.terminate(&TermBranch{True: dropBB, False: afterBB})
		b.cur = dropBB
		for _, id := range ce.mayDrops {
			b.emit(&StmtDrop{Place: LocalPlace(id), Explicit: true, Reason: "closure call", Pos: pos})
		}
		b.terminate(&TermGoto{Target: afterBB})
		b.cur = afterBB
	}
	for _, id := range ce.writes {
		b.emit(&StmtWrite{Place: LocalPlace(id), Pos: pos})
	}
	for _, id := range ce.reads {
		b.emit(&StmtRead{Place: LocalPlace(id), Pos: pos})
	}
}

func (b *builder) lowerFuncLitInto(fl *ast.FuncLit, target *Place) {
	prevClosures := len(b.closures)
	b.buildClosureFunc(fl)
	if fl.Body == nil {
		b.emit(&StmtInit{Target: *target, Pos: fl.Pos()})
		return
	}

	if len(b.closures) > prevClosures && len(target.Projections) == 0 {
		summary := b.summarizeClosure(fl, b.closures[prevClosures])
		b.recordClosureEffect(target.Base, summary)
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
		if e.Op == token.LAND || e.Op == token.LOR {
			// Short-circuit evaluation: e.Y only runs along one path, so drops/moves
			// inside e.Y (e.g. `cond && f.Close() == nil`) do not happen unconditionally.
			rhsBB := b.fn.NewBlock("shortcircuit.rhs")
			afterBB := b.fn.NewBlock("shortcircuit.after")
			b.terminate(&TermBranch{True: rhsBB, False: afterBB})
			b.branchDepth++
			b.cur = rhsBB
			b.lowerExpr(e.Y)
			if !b.isTerminated() {
				b.terminate(&TermGoto{Target: afterBB})
			}
			b.branchDepth--
			b.cur = afterBB
			return
		}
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
		isStructLit := false
		if litType := b.info.TypeOf(e); litType != nil {
			_, isStructLit = types.Unalias(litType).Underlying().(*types.Struct)
		}
		for _, elt := range e.Elts {
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				if !isStructLit {
					b.lowerValueArg(kv.Key, "composite literal")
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
	// Check method calls and method expressions on own.Own[T], own.Ref[T], own.Mut[T], own.Shared[T].
	if selExpr, ok := unwrapParens(call.Fun).(*ast.SelectorExpr); ok {
		if sel, ok := b.info.Selections[selExpr]; ok {
			pkgPath, typeName, _ := namedTypeInfo(sel.Recv())
			if isOwnPkgPath(pkgPath) {
				if sel.Kind() == types.MethodVal {
					return b.lowerOwnMethod(call, selExpr, typeName, selExpr.Sel.Name, targets)
				}
				if sel.Kind() == types.MethodExpr && len(call.Args) >= 1 {
					recvPlace, hasRecv := b.argPlaceUnwrappingAddr(call.Args[0])
					if !hasRecv {
						recvPlace, hasRecv = b.resolveOrMaterializePlace(call.Args[0])
					}
					if hasRecv {
						return b.lowerOwnMethodWithRecv(call, call.Args[1:], recvPlace, typeName, selExpr.Sel.Name, targets)
					}
				}
			}
		}
	}

	// Check bound method values on `own` types (e.g. `dropFn := x.Drop; dropFn()`).
	if p, ok := b.placeOf(call.Fun); ok && len(p.Projections) == 0 {
		if mv, hasMV := b.methodVals[p.Base]; hasMV && mv.ownType != "" {
			b.emit(&StmtRead{Place: p, Pos: call.Fun.Pos()})
			return b.lowerOwnMethodWithRecv(call, call.Args, mv.recvPlace, mv.ownType, mv.methodName, targets)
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
	if b.inEscaping {
		return true
	}
	if target == nil {
		return false
	}
	return !b.fn.Locals[target.Base].IsTemp || b.inReturn
}

func (b *builder) isNonCopyableValueType(t types.Type) bool {
	if t == nil {
		return false
	}
	if ContainsRefType(t) {
		return true
	}
	kind, _, _ := classifyType(t, b.reg)
	return kind == KindOwned || kind == KindMut
}

func firstTypeParamInType(t types.Type, visited map[types.Type]bool) *types.TypeParam {
	if t == nil {
		return nil
	}
	t = types.Unalias(t)
	if tp, ok := t.(*types.TypeParam); ok {
		return tp
	}
	if visited[t] {
		return nil
	}
	visited[t] = true
	switch u := t.Underlying().(type) {
	case *types.Array:
		return firstTypeParamInType(u.Elem(), visited)
	case *types.Struct:
		for i := 0; i < u.NumFields(); i++ {
			if tp := firstTypeParamInType(u.Field(i).Type(), visited); tp != nil {
				return tp
			}
		}
	}
	return nil
}

func (b *builder) maybeEmitShallowCopy(call *ast.CallExpr, recvPlace Place, target *Place) {
	if !b.isEscapingTarget(target) {
		return
	}
	callType := b.info.TypeOf(call)
	if callType == nil {
		return
	}
	// P09: Generic Deref/Get returning a type parameter T requires T to be
	// value-copyable (neither owned nor ref-bearing like []int) at instantiation.
	if b.treatTypeParamsOwned {
		if tp := firstTypeParamInType(callType, make(map[types.Type]bool)); tp != nil {
			b.emit(&StmtGenericBoundError{
				Kind:      GenericValueCopyRequired,
				FuncName:  b.fn.Name,
				TypeParam: tp.Obj().Name(),
				TypeArg:   tp.Obj().Name(),
				Pos:       call.Pos(),
			})
			return
		}
	}
	// P10: Check both Go reference types AND move-only ownership types (e.g.
	// Own[Own[int]].Get() or Mut[Own[int]].Deref() whose Go layout is just int).
	if b.isNonCopyableValueType(callType) {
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
	return b.lowerOwnMethodWithRecv(call, call.Args, recvPlace, typeName, methodName, targets)
}

func (b *builder) lowerOwnMethodWithRecv(call *ast.CallExpr, args []ast.Expr, recvPlace Place, typeName, methodName string, targets []*Place) bool {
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
			if len(args) > 0 {
				b.lowerOwnershipIntakeArg(args[0], "Set()")
			}
			b.emit(&StmtWrite{Place: recvPlace, Pos: call.Pos()})
			return true
		case "Replace":
			if len(args) > 0 {
				b.lowerOwnershipIntakeArg(args[0], "Replace()")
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
			if len(args) > 0 {
				b.lowerOwnershipIntakeArg(args[0], "Set()")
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

	case "Mutex":
		switch methodName {
		case "Clone":
			b.emit(&StmtRead{Place: recvPlace, Pos: call.Pos()})
			if firstTarget != nil {
				b.recordMutexAlias(*firstTarget, recvPlace)
				b.emit(&StmtInit{Target: *firstTarget, Pos: call.Pos()})
			}
			return true
		case "WithLock":
			if len(args) >= 1 {
				b.lowerOwnLockCallback(call, recvPlace, args[0], false, firstTarget)
				return true
			}
		}

	case "RWMutex":
		switch methodName {
		case "Clone":
			b.emit(&StmtRead{Place: recvPlace, Pos: call.Pos()})
			if firstTarget != nil {
				b.recordMutexAlias(*firstTarget, recvPlace)
				b.emit(&StmtInit{Target: *firstTarget, Pos: call.Pos()})
			}
			return true
		case "WithRLock":
			if len(args) >= 1 {
				b.lowerOwnLockCallback(call, recvPlace, args[0], true, firstTarget)
				return true
			}
		case "WithLock":
			if len(args) >= 1 {
				b.lowerOwnLockCallback(call, recvPlace, args[0], false, firstTarget)
				return true
			}
		}
	}

	return false
}

func (b *builder) varOfLocal(id LocalID) *types.Var {
	for v, lid := range b.vars {
		if lid == id {
			return v
		}
	}
	return nil
}

func (b *builder) lockKeyOf(p Place) (lockKey, string, bool) {
	v := b.varOfLocal(p.Base)
	if v == nil {
		return lockKey{}, "", false
	}
	var sb strings.Builder
	for _, proj := range p.Projections {
		switch proj.Kind {
		case ProjField:
			sb.WriteByte('.')
			sb.WriteString(proj.Field)
		case ProjIndex:
			sb.WriteString("[_]")
		case ProjDeref:
			sb.WriteString(".*")
		}
	}
	fields := sb.String()
	return lockKey{root: v, fields: fields}, v.Name() + fields, true
}

func (b *builder) canonicalLockKey(k lockKey) lockKey {
	cur := k
	for i := 0; i < 32; i++ {
		next, ok := b.mutexAliases[cur]
		if !ok || next == cur {
			break
		}
		cur = next
	}
	return cur
}

func (b *builder) recordMutexAlias(dst, src Place) {
	dstK, _, okDst := b.lockKeyOf(dst)
	srcK, _, okSrc := b.lockKeyOf(src)
	if !okDst || !okSrc {
		return
	}
	if b.mutexAliases == nil {
		b.mutexAliases = make(map[lockKey]lockKey)
	}
	canon := b.canonicalLockKey(srcK)
	if canon != dstK {
		b.mutexAliases[dstK] = canon
	} else {
		delete(b.mutexAliases, dstK)
	}
}

func (b *builder) clearMutexAlias(dst Place) {
	if len(b.mutexAliases) == 0 {
		return
	}
	if dstK, _, ok := b.lockKeyOf(dst); ok {
		delete(b.mutexAliases, dstK)
	}
}

func (b *builder) lockStateLocal(ck lockKey, displayName string, pos token.Pos) LocalID {
	if b.lockLocals == nil {
		b.lockLocals = make(map[lockKey]LocalID)
	}
	if id, ok := b.lockLocals[ck]; ok {
		return id
	}
	if displayName == "" && ck.root != nil {
		displayName = ck.root.Name() + ck.fields
	}
	id := b.fn.NewLocal(Local{
		Name:    displayName,
		Kind:    KindShared,
		IsParam: true,
		Pos:     pos,
	})
	b.lockLocals[ck] = id
	return id
}

func (b *builder) lowerOwnLockCallback(call *ast.CallExpr, recvPlace Place, cbExpr ast.Expr, isReadOnly bool, firstTarget *Place) {
	lockKind := BorrowMut
	if isReadOnly {
		lockKind = BorrowShared
	}
	// Read the mutex handle itself (validating it wasn't moved/conflicting),
	// and borrow a dedicated per-canonical-mutex lock-state local so:
	// - re-entrant locking on m or any clone h := m.Clone() triggers E003 (P18),
	// - non-locking m.Clone() inside WithLock is allowed (P16),
	// - distinct mutex fields p.A and p.B do not conflict (P17).
	b.emit(&StmtRead{Place: recvPlace, Pos: call.Pos()})

	lockK, lockDisplay, hasLock := b.lockKeyOf(recvPlace)
	var lockTmp LocalID = -1
	if hasLock {
		ck := b.canonicalLockKey(lockK)
		name := b.lockNames[ck]
		if name == "" {
			name = lockDisplay
		}
		lockID := b.lockStateLocal(ck, name, call.Pos())
		tmpKind := KindRef
		if lockKind == BorrowMut {
			tmpKind = KindMut
		}
		lockTmp = b.newTemp(b.fn.Locals[lockID].Type, tmpKind, call.Pos())
		b.addBorrow(lockTmp, LocalPlace(lockID), lockKind, call.Pos())
	} else {
		tmpKind := KindRef
		if lockKind == BorrowMut {
			tmpKind = KindMut
		}
		lockTmp = b.newTemp(b.fn.Locals[recvPlace.Base].Type, tmpKind, call.Pos())
		b.addBorrow(lockTmp, recvPlace, lockKind, call.Pos())
	}

	isInlineLit := false
	returnedScoped := false
	if fl, ok := unwrapParens(cbExpr).(*ast.FuncLit); ok {
		isInlineLit = true
		prevClosures := len(b.closures)
		returnedScoped = b.buildClosureFuncWithLock(fl, false, true, false, lockK, lockDisplay, hasLock, lockKind)
		if len(b.closures) > prevClosures {
			summary := b.summarizeClosure(fl, b.closures[prevClosures])
			b.applyClosureSummary(summary, call.Pos(), false)
		}
	} else {
		// Allow top-level named functions `func(own.Mut[T])` / `func(own.Ref[T])`
		// (their bodies are independently checked for E007/E009), but reject local
		// closure variables that could smuggle the guard into an outer local.
		isTopLevelFunc := false
		if fnObj, _ := b.calleeFunc(cbExpr); fnObj != nil {
			isTopLevelFunc = true
		}
		if !isTopLevelFunc {
			b.emit(&StmtRawPtrEscape{Place: recvPlace, Pos: cbExpr.Pos()})
		}
		b.lowerExpr(cbExpr)
	}

	if lockTmp >= 0 {
		b.emit(&StmtRead{Place: LocalPlace(lockTmp), Pos: call.Pos()})
	}
	// P15: For inline FuncLit callbacks, only emit E010 when the callback actually
	// returned a reference derived from the guard; provably fresh allocations pass.
	if !isErrorType(b.info.TypeOf(call)) && (!isInlineLit || returnedScoped) {
		b.maybeEmitShallowCopy(call, recvPlace, firstTarget)
	}
	if firstTarget != nil {
		b.emit(&StmtInit{Target: *firstTarget, Pos: call.Pos()})
	}
}

func (b *builder) localHoldsBorrow(id LocalID) bool {
	if int(id) < 0 || int(id) >= len(b.fn.Locals) {
		return false
	}
	k := b.fn.Locals[id].Kind
	if k == KindRef || k == KindMut {
		return true
	}
	for _, l := range b.fn.Loans {
		if l.Target == id {
			return true
		}
	}
	return false
}

func (b *builder) borrowKindOfLocal(id LocalID) BorrowKind {
	if int(id) >= 0 && int(id) < len(b.fn.Locals) && b.fn.Locals[id].Kind == KindMut {
		return BorrowMut
	}
	for _, l := range b.fn.Loans {
		if l.Target == id && l.Kind == BorrowMut {
			return BorrowMut
		}
	}
	return BorrowShared
}

// resolveBorrowArg resolves an expression that carries a borrow origin—whether
// directly typed as own.Ref/own.Mut or boxed inside an interface (`any`, P06)
// or composite literal.
func (b *builder) resolveBorrowArg(arg ast.Expr) (Place, BorrowKind, bool) {
	u := unwrapParens(arg)
	argKind, _, _ := classifyType(b.info.TypeOf(u), b.reg)
	if p, ok := b.placeOf(u); ok {
		if argKind == KindRef || argKind == KindMut || b.localHoldsBorrow(p.Base) {
			bk := b.borrowKindOfLocal(p.Base)
			if argKind == KindMut {
				bk = BorrowMut
			}
			return p, bk, true
		}
		return Place{}, BorrowShared, false
	}
	if argKind == KindRef || argKind == KindMut {
		if p, ok := b.resolveOrMaterializePlace(u); ok {
			bk := BorrowShared
			if argKind == KindMut {
				bk = BorrowMut
			}
			return p, bk, true
		}
	}
	// Handle explicit interface/type conversions like `any(x.BorrowMut())`.
	if call, ok := u.(*ast.CallExpr); ok && len(call.Args) == 1 {
		if tv, ok := b.info.Types[call.Fun]; ok && tv.IsType() {
			return b.resolveBorrowArg(call.Args[0])
		}
	}
	// Handle composite literals containing a borrow, e.g. `struct{ v any }{x.BorrowMut()}`.
	if cl, ok := u.(*ast.CompositeLit); ok {
		for _, elt := range cl.Elts {
			val := elt
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				val = kv.Value
			}
			if p, bk, found := b.resolveBorrowArg(val); found {
				return p, bk, true
			}
		}
	}
	return Place{}, BorrowShared, false
}

func (b *builder) lowerOwnFunc(call *ast.CallExpr, funcName string, targets []*Place) bool {
	var firstTarget *Place
	if len(targets) > 0 {
		firstTarget = targets[0]
	}

	switch funcName {
	case "New":
		for _, arg := range call.Args {
			b.lowerOwnershipIntakeArg(arg, "own.New()")
		}
		if firstTarget != nil {
			b.emit(&StmtInit{Target: *firstTarget, Pos: call.Pos()})
		}
		return true

	case "NewShared":
		// P05: Preserve borrow origins when wrapping a borrowed value inside
		// own.Shared (e.g. `own.NewShared(x.BorrowMut())`) so returning it
		// triggers E007 and overlapping borrows of x trigger E003.
		attachedBorrow := false
		for _, arg := range call.Args {
			if p, bk, hasBorrow := b.resolveBorrowArg(arg); hasBorrow {
				tgt := b.targetOrTemp(firstTarget, b.info.TypeOf(call), KindShared, call.Pos())
				b.addReborrowMerge(tgt, p.Base, bk, arg.Pos(), attachedBorrow)
				b.emit(&StmtRead{Place: p, Pos: arg.Pos()})
				attachedBorrow = true
				continue
			}
			b.lowerOwnershipIntakeArg(arg, "own.NewShared()")
		}
		if !attachedBorrow && firstTarget != nil {
			b.emit(&StmtInit{Target: *firstTarget, Pos: call.Pos()})
		}
		return true

	case "NewMutex", "NewRWMutex":
		reason := "own." + funcName + "()"
		for _, arg := range call.Args {
			// P06: Catch both directly typed borrows AND borrows boxed in `any`/interfaces.
			if p, _, hasBorrow := b.resolveBorrowArg(arg); hasBorrow {
				b.emit(&StmtSpawn{Captured: []Place{p}, EscapeCallee: reason, Pos: arg.Pos()})
				b.emit(&StmtRead{Place: p, Pos: arg.Pos()})
				continue
			}
			b.lowerOwnershipIntakeArg(arg, reason)
		}
		if firstTarget != nil {
			b.clearMutexAlias(*firstTarget)
			b.emit(&StmtInit{Target: *firstTarget, Pos: call.Pos()})
		}
		return true

	case "WithLock", "WithRLock", "WithRWLock":
		if len(call.Args) >= 2 {
			recvPlace, hasRecv := b.resolveOrMaterializePlace(call.Args[0])
			if hasRecv {
				b.lowerOwnLockCallback(call, recvPlace, call.Args[1], funcName == "WithRLock", firstTarget)
				return true
			}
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
		isInlineLit := false
		returnedScoped := false
		for i := 1; i < len(call.Args); i++ {
			if i == 1 {
				if fl, ok := unwrapParens(call.Args[i]).(*ast.FuncLit); ok {
					isInlineLit = true
					prevClosures := len(b.closures)
					returnedScoped = b.buildClosureFuncWithOpts(fl, true, true, false)
					if len(b.closures) > prevClosures {
						summary := b.summarizeClosure(fl, b.closures[prevClosures])
						b.applyClosureSummary(summary, call.Pos(), false)
					}
					continue
				}
				if hasSrc {
					// Passing a non-literal function/closure variable to own.With
					// cannot be statically verified as non-mutating and non-escaping.
					b.emit(&StmtRawPtrEscape{Place: srcPlace, Pos: call.Args[i].Pos()})
				}
			}
			b.lowerExpr(call.Args[i])
		}
		if hasSrc {
			b.emit(&StmtRead{Place: srcPlace, Pos: call.Pos()})
			if !isErrorType(b.info.TypeOf(call)) && (!isInlineLit || returnedScoped) {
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
		isInlineLit := false
		returnedScoped := false
		for i := 1; i < len(call.Args); i++ {
			if i == 1 {
				if fl, ok := unwrapParens(call.Args[i]).(*ast.FuncLit); ok {
					isInlineLit = true
					prevClosures := len(b.closures)
					returnedScoped = b.buildClosureFuncWithOpts(fl, false, true, false)
					if len(b.closures) > prevClosures {
						summary := b.summarizeClosure(fl, b.closures[prevClosures])
						b.applyClosureSummary(summary, call.Pos(), false)
					}
					continue
				}
				if hasSrc {
					b.emit(&StmtRawPtrEscape{Place: srcPlace, Pos: call.Args[i].Pos()})
				}
			}
			b.lowerExpr(call.Args[i])
		}
		if hasSrc {
			b.emit(&StmtWrite{Place: srcPlace, Pos: call.Pos()})
			if funcName == "WithMut" && !isErrorType(b.info.TypeOf(call)) && (!isInlineLit || returnedScoped) {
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
		readOnlyProj := true
		if funcName == "BorrowFieldMut" {
			kind = BorrowMut
			tgtKind = KindMut
			readOnlyProj = false
		}
		tgt := b.targetOrTemp(firstTarget, b.info.TypeOf(call), tgtKind, call.Pos())
		fieldName := ""
		if len(call.Args) >= 2 {
			fieldName = b.extractProjectedField(call.Args[1])
			if fl, ok := unwrapParens(call.Args[1]).(*ast.FuncLit); ok {
				prevClosures := len(b.closures)
				b.buildClosureFuncWithOpts(fl, readOnlyProj, true, true)
				if len(b.closures) > prevClosures {
					summary := b.summarizeClosure(fl, b.closures[prevClosures])
					b.applyClosureSummary(summary, call.Pos(), false)
				}
			} else {
				// Non-literal projection function cannot be statically verified
				// as non-mutating and non-escaping.
				b.emit(&StmtRawPtrEscape{Place: LocalPlace(tgt), Pos: call.Args[1].Pos()})
				b.lowerExpr(call.Args[1])
			}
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
// P13: Requires an explicit address-of `&s.Field` on a direct non-indirected
// struct field so pointer-valued fields (`return s.A` / `return s.B` where A and B
// may point to the same heap address) are NOT treated as disjoint pointees.
func (b *builder) extractProjectedField(expr ast.Expr) string {
	fl, ok := unwrapParens(expr).(*ast.FuncLit)
	if !ok || fl.Type.Params == nil || len(fl.Type.Params.List) == 0 || fl.Body == nil || len(fl.Body.List) != 1 {
		return ""
	}
	paramNames := fl.Type.Params.List[0].Names
	if len(paramNames) == 0 || paramNames[0].Name == "_" {
		return ""
	}
	paramName := paramNames[0].Name
	ret, ok := fl.Body.List[0].(*ast.ReturnStmt)
	if !ok || len(ret.Results) != 1 {
		return ""
	}
	res := unwrapParens(ret.Results[0])
	unary, ok := res.(*ast.UnaryExpr)
	if !ok || unary.Op != token.AND {
		return ""
	}
	sel, ok := unwrapParens(unary.X).(*ast.SelectorExpr)
	if !ok {
		return ""
	}
	ident, ok := unwrapParens(sel.X).(*ast.Ident)
	if !ok || ident.Name != paramName {
		return ""
	}
	// If the field is promoted through an embedded pointer (len(Index) > 1 with
	// embedded pointer indirection), treat conservatively as overlapping.
	if b.info != nil {
		if selection, ok := b.info.Selections[sel]; ok && selection.Kind() == types.FieldVal {
			if len(selection.Index()) > 1 {
				curType := selection.Recv()
				if ptr, ok := types.Unalias(curType).(*types.Pointer); ok {
					curType = ptr.Elem()
				}
				for _, idx := range selection.Index()[:len(selection.Index())-1] {
					st, ok := types.Unalias(curType).Underlying().(*types.Struct)
					if !ok || idx >= st.NumFields() {
						return ""
					}
					ft := types.Unalias(st.Field(idx).Type())
					if _, isPtr := ft.(*types.Pointer); isPtr {
						return ""
					}
					curType = ft
				}
			}
		}
	}
	return sel.Sel.Name
}

func (b *builder) emitConditionalEffect(emitBody func()) {
	condBB := b.fn.NewBlock("maybe.effect")
	afterBB := b.fn.NewBlock("maybe.after")
	b.terminate(&TermBranch{True: condBB, False: afterBB})
	b.cur = condBB
	emitBody()
	if !b.isTerminated() {
		b.terminate(&TermGoto{Target: afterBB})
	}
	b.cur = afterBB
}

func (b *builder) lowerOwnershipIntakeArg(arg ast.Expr, reason string) {
	u := unwrapParens(arg)
	if p, ok := b.placeOf(u); ok {
		if len(p.Projections) > 0 {
			b.lowerIndexSubexprs(u)
		}
		argType := b.info.TypeOf(u)
		if b.fn.Locals[p.Base].Kind == KindOwned || ContainsRefType(argType) {
			b.emit(&StmtMove{Place: p, Reason: reason, Pos: arg.Pos()})
			return
		}
		b.emit(&StmtRead{Place: p, Pos: arg.Pos()})
		return
	}
	switch e := u.(type) {
	case *ast.SliceExpr:
		b.lowerExpr(e.Low)
		b.lowerExpr(e.High)
		b.lowerExpr(e.Max)
		b.lowerOwnershipIntakeArg(e.X, reason)
		return
	case *ast.UnaryExpr:
		if e.Op == token.AND {
			if p, ok := b.placeOf(e.X); ok {
				b.emit(&StmtMove{Place: p, Reason: reason, Pos: arg.Pos()})
				etmp := b.newTemp(b.info.TypeOf(arg), KindRef, arg.Pos())
				b.addBorrow(etmp, p, BorrowShared, arg.Pos())
				b.escapedBorrows = append(b.escapedBorrows, etmp)
				return
			}
			b.lowerOwnershipIntakeArg(e.X, reason)
			return
		}
	case *ast.CompositeLit:
		for _, elt := range e.Elts {
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				b.lowerOwnershipIntakeArg(kv.Value, reason)
			} else {
				b.lowerOwnershipIntakeArg(elt, reason)
			}
		}
		return
	}
	// P07: Mark inEscaping=true so calls like `x.Borrow().Deref()` passed into
	// `own.New` / `Own.Set` / `Own.Replace` / `Mut.Set` trigger E010 instead of
	// silently installing an aliased slice/map backing array.
	prevEsc := b.inEscaping
	b.inEscaping = true
	b.lowerValueArg(arg, reason)
	b.inEscaping = prevEsc
}

// lookupMethodSpec looks up a method's schema FuncSpec by receiver type,
// handling named interfaces (e.g. io.Closer, io.ReadCloser, net.Conn,
// net.Listener, hash.Hash), concrete named types, pointers to named types,
// and methods inherited from embedded interfaces.
func (b *builder) lookupMethodSpec(recvType types.Type, sel *types.Selection, methodName string) (schema.FuncSpec, bool) {
	if b.reg == nil || recvType == nil {
		return schema.FuncSpec{}, false
	}
	// Producer authority for promoted/embedded methods: if the selected method
	// is promoted from an embedded type whose method contract is producer-locked
	// (e.g. `type MyFile struct { *os.File }` calling `mf.Close()`), always
	// enforce the producer-locked declaring contract rather than an outer
	// consumer override.
	outerPkg, outerType, outerPtr := namedTypeInfo(recvType)
	if sel != nil {
		if fnObj, ok := sel.Obj().(*types.Func); ok {
			if msig, ok := fnObj.Type().(*types.Signature); ok && msig.Recv() != nil {
				declPkg, declType, declPtr := namedTypeInfo(msig.Recv().Type())
				if declPkg != "" && (declPkg != outerPkg || declType != outerType) {
					if _, locked := b.reg.IsMethodLocked(declPkg, declType, declPtr, methodName); locked {
						if _, outerLocked := b.reg.IsMethodLocked(outerPkg, outerType, outerPtr, methodName); !outerLocked {
							if ms, ok := b.reg.LookupMethod(declPkg, declType, declPtr, methodName); ok {
								return ms, true
							}
						}
					}
				}
			}
		}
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
	if outerPkg != "" {
		if ms, ok := b.reg.LookupMethod(outerPkg, outerType, outerPtr, methodName); ok {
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

	// Method call or method expression lookup (including named interfaces like io.Closer, net.Conn, etc.).
	callArgs := call.Args
	if selExpr, ok := unwrapParens(call.Fun).(*ast.SelectorExpr); ok {
		if sel, ok := b.info.Selections[selExpr]; ok && (sel.Kind() == types.MethodVal || sel.Kind() == types.MethodExpr) {
			if ms, ok := b.lookupMethodSpec(sel.Recv(), sel, selExpr.Sel.Name); ok {
				if sel.Kind() == types.MethodVal {
					spec = ms
					found = true
					isMethod = true
					recvType = sel.Recv()
					recvSel = sel
					methodName = selExpr.Sel.Name
					calleeName = methodName + "()"
					recvPlace, hasRecv = b.resolveOrMaterializePlace(selExpr.X)
				} else if len(call.Args) >= 1 {
					spec = ms
					found = true
					isMethod = true
					recvType = sel.Recv()
					recvSel = sel
					methodName = selExpr.Sel.Name
					calleeName = methodName + "()"
					recvPlace, hasRecv = b.argPlaceUnwrappingAddr(call.Args[0])
					if !hasRecv {
						recvPlace, hasRecv = b.resolveOrMaterializePlace(call.Args[0])
					}
					callArgs = call.Args[1:]
				}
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
	argPlaces := make([]Place, len(callArgs))
	hasArgPlace := make([]bool, len(callArgs))
	for i, arg := range callArgs {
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
		effRecvMode := spec.Receiver
		if effRecvMode == "" {
			// Omitted receiver mode: preserve type-derived ownership/borrow semantics.
			switch b.fn.Locals[recvPlace.Base].Kind {
			case KindOwned:
				effRecvMode = schema.ModeMove
			case KindMut:
				effRecvMode = schema.ModeMut
			case KindRef:
				effRecvMode = schema.ModeRef
			}
		}
		switch effRecvMode {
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
			projKind, _, _ := classifyType(recvType, b.reg)
			if len(recvPlace.Projections) > 0 && projKind == KindShared {
				// Interior mutability on a shared synchronization primitive (e.g.
				// sync.Mutex.Lock() on a field reached through a read-only receiver).
				if !retBorrowsRecv {
					b.emit(&StmtRead{Place: recvPlace, Pos: call.Pos()})
				}
			} else {
				if !retBorrowsRecv {
					b.emit(&StmtWrite{Place: recvPlace, Pos: call.Pos()})
				}
				borrowSlots = append(borrowSlots, schemaBorrowSlot{place: recvPlace, typ: recvType, kind: BorrowMut, pos: call.Pos()})
				hasMutSlot = true
			}
		case schema.ModeRef:
			if !retBorrowsRecv {
				b.emit(&StmtRead{Place: recvPlace, Pos: call.Pos()})
			}
			borrowSlots = append(borrowSlots, schemaBorrowSlot{place: recvPlace, typ: recvType, kind: BorrowShared, pos: call.Pos()})
		}
	}

	// Phase 3: Apply argument modes and collect borrow-mode slots.
	for i, arg := range callArgs {
		if !hasArgPlace[i] {
			continue
		}
		p := argPlaces[i]
		ps, hasExplicitParam := paramSpecAtChecked(spec.Params, i)
		if !hasExplicitParam {
			// Omitted parameter spec: never downgrade owned/mut/ref arguments to copy.
			argKind := b.fn.Locals[p.Base].Kind
			if len(p.Projections) > 0 {
				argKind, _, _ = classifyType(b.info.TypeOf(arg), b.reg)
			}
			switch argKind {
			case KindOwned:
				ps.Mode = schema.ModeMove
			case KindMut:
				ps.Mode = schema.ModeMut
			case KindRef:
				ps.Mode = schema.ModeRef
			}
		}

		if ps.Escapes {
			if b.fn.Locals[p.Base].Kind == KindRef || b.fn.Locals[p.Base].Kind == KindMut {
				b.emit(&StmtSpawn{Captured: []Place{p}, EscapeCallee: calleeName, Pos: arg.Pos()})
			} else if ps.Mode == schema.ModeRef || ps.Mode == schema.ModeMut {
				ekind := BorrowShared
				tkind := KindRef
				if ps.Mode == schema.ModeMut {
					ekind = BorrowMut
					tkind = KindMut
				}
				etmp := b.newTemp(b.info.TypeOf(arg), tkind, arg.Pos())
				b.addBorrow(etmp, p, ekind, arg.Pos())
				b.escapedBorrows = append(b.escapedBorrows, etmp)
			}
		}

		switch ps.Mode {
		case schema.ModeMove:
			b.emit(&StmtMove{Place: p, Reason: calleeName, Pos: arg.Pos()})
		case schema.ModeMut:
			if !retBorrowsParam[i] {
				b.emit(&StmtWrite{Place: p, Pos: arg.Pos()})
			}
			borrowSlots = append(borrowSlots, schemaBorrowSlot{place: p, typ: b.info.TypeOf(arg), kind: BorrowMut, pos: arg.Pos()})
			hasMutSlot = true
			if !retBorrowsParam[i] && (b.fn.Locals[p.Base].Kind == KindRef || b.fn.Locals[p.Base].Kind == KindMut) {
				deferredBaseReads = append(deferredBaseReads, deferredArgRead{place: p, pos: arg.Pos()})
			}
		case schema.ModeRef:
			if !retBorrowsParam[i] {
				b.emit(&StmtRead{Place: p, Pos: arg.Pos()})
			}
			borrowSlots = append(borrowSlots, schemaBorrowSlot{place: p, typ: b.info.TypeOf(arg), kind: BorrowShared, pos: arg.Pos()})
			if !retBorrowsParam[i] && (b.fn.Locals[p.Base].Kind == KindRef || b.fn.Locals[p.Base].Kind == KindMut) {
				deferredBaseReads = append(deferredBaseReads, deferredArgRead{place: p, pos: arg.Pos()})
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
		if retSpec.Mode == schema.ModeOwned && b.fn.Locals[target.Base].Kind == KindCopy {
			b.fn.Locals[target.Base].Kind = KindOwned
		}
		if retSpec.BorrowsFrom != "" {
			bkind := BorrowShared
			if retSpec.Mode == schema.ModeMut {
				bkind = BorrowMut
			}
			if retSpec.BorrowsFrom == "receiver" && isMethod && hasRecv {
				if retSpec.Mode == schema.ModeOwned && spec.Receiver == schema.ModeMut {
					bkind = BorrowMut
				}
				b.emitBorrowOrReborrow(target.Base, recvPlace, bkind, call.Pos())
				continue
			}
			if strings.HasPrefix(retSpec.BorrowsFrom, "param:") {
				if idx, err := strconv.Atoi(strings.TrimPrefix(retSpec.BorrowsFrom, "param:")); err == nil && idx < len(callArgs) && hasArgPlace[idx] {
					if retSpec.Mode == schema.ModeOwned && paramSpecAt(spec.Params, idx).Mode == schema.ModeMut {
						bkind = BorrowMut
					}
					b.emitBorrowOrReborrow(target.Base, argPlaces[idx], bkind, call.Pos())
					continue
				}
			}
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
	ps, _ := paramSpecAtChecked(params, idx)
	return ps
}

func paramSpecAtChecked(params []schema.ParamSpec, idx int) (schema.ParamSpec, bool) {
	if idx < len(params) {
		return params[idx], true
	}
	if len(params) > 0 && params[len(params)-1].Variadic {
		return params[len(params)-1], true
	}
	return schema.ParamSpec{Mode: schema.ModeCopy}, false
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
	if isPanic && b.scopedParam >= 0 {
		// P03: A panic payload escapes deferred Unlock / borrow scope via recover().
		for _, arg := range call.Args {
			if b.exprCarriesScopedRef(arg) {
				b.emit(&StmtRawPtrEscape{Place: LocalPlace(b.scopedParam), Pos: arg.Pos()})
			}
		}
	}
	if builtinName == "append" && len(call.Args) >= 1 {
		type appendBorrow struct {
			local LocalID
			kind  BorrowKind
			pos   token.Pos
		}
		var borrows []appendBorrow
		var baseSliceLocal LocalID = -1

		if slicePlace, ok := b.placeOf(call.Args[0]); ok {
			baseSliceLocal = slicePlace.Base
			b.emit(&StmtRead{Place: slicePlace, Pos: call.Args[0].Pos()})
			if b.fn.Locals[slicePlace.Base].Kind == KindRef || b.fn.Locals[slicePlace.Base].Kind == KindMut {
				bk := BorrowShared
				if b.fn.Locals[slicePlace.Base].Kind == KindMut {
					bk = BorrowMut
				}
				borrows = append(borrows, appendBorrow{local: slicePlace.Base, kind: bk, pos: call.Args[0].Pos()})
			}
		} else {
			if se, ok := unwrapParens(call.Args[0]).(*ast.SliceExpr); ok {
				if bp, ok := b.placeOf(se.X); ok {
					baseSliceLocal = bp.Base
				}
			}
			b.lowerExpr(call.Args[0])
		}

		dstIsOuter := b.isOuterWriteTarget(call.Args[0])
		for i := 1; i < len(call.Args); i++ {
			arg := call.Args[i]
			// P02: append(dst[:0], g) writes g into dst's backing array even
			// when the returned slice is discarded (`_ = append(...)`).
			if b.scopedParam >= 0 && b.exprCarriesScopedRef(arg) {
				if dstIsOuter {
					b.emit(&StmtRawPtrEscape{Place: LocalPlace(b.scopedParam), Pos: arg.Pos()})
				} else if baseSliceLocal >= 0 {
					if b.scopedAliases == nil {
						b.scopedAliases = make(map[LocalID]bool)
					}
					b.scopedAliases[baseSliceLocal] = true
				}
			}
			argKind, _, _ := classifyType(b.info.TypeOf(arg), b.reg)
			if p, ok := b.placeOf(arg); ok {
				lk := b.fn.Locals[p.Base].Kind
				if lk == KindRef || lk == KindMut || argKind == KindRef || argKind == KindMut {
					bk := BorrowShared
					if lk == KindMut || argKind == KindMut {
						bk = BorrowMut
					}
					borrows = append(borrows, appendBorrow{local: p.Base, kind: bk, pos: arg.Pos()})
					b.emit(&StmtRead{Place: p, Pos: arg.Pos()})
				} else if lk == KindOwned {
					b.emit(&StmtMove{Place: p, Reason: "append()", Pos: arg.Pos()})
				} else {
					b.emit(&StmtRead{Place: p, Pos: arg.Pos()})
				}
			} else if argKind == KindRef || argKind == KindMut {
				if p, ok := b.resolveOrMaterializePlace(arg); ok {
					bk := BorrowShared
					if argKind == KindMut {
						bk = BorrowMut
					}
					borrows = append(borrows, appendBorrow{local: p.Base, kind: bk, pos: arg.Pos()})
					b.emit(&StmtRead{Place: p, Pos: arg.Pos()})
				}
			} else {
				prevEsc := b.inEscaping
				if i >= 1 {
					b.inEscaping = true
				}
				b.lowerValueArg(arg, "append()")
				b.inEscaping = prevEsc
			}
		}

		if len(targets) > 0 && targets[0] != nil {
			tgt := targets[0]
			if len(borrows) > 0 {
				sameSlice := baseSliceLocal >= 0 && tgt.Base == baseSliceLocal
				for i, ab := range borrows {
					if ab.local == tgt.Base {
						continue
					}
					b.addReborrowMerge(tgt.Base, ab.local, ab.kind, ab.pos, sameSlice || i > 0)
				}
			} else if baseSliceLocal >= 0 && tgt.Base != baseSliceLocal && len(tgt.Projections) == 0 && b.fn.Locals[baseSliceLocal].HasRef {
				b.emit(&StmtAssign{Target: *tgt, Source: LocalPlace(baseSliceLocal), IsMove: false, Pos: call.Pos()})
			} else {
				b.emit(&StmtInit{Target: *tgt, Pos: call.Pos()})
			}
		} else if baseSliceLocal >= 0 && len(borrows) > 0 {
			for _, ab := range borrows {
				if ab.local == baseSliceLocal {
					continue
				}
				b.addReborrowMerge(baseSliceLocal, ab.local, ab.kind, ab.pos, true)
			}
		}
		return
	}
	if (builtinName == "delete" || builtinName == "clear" || builtinName == "copy") && len(call.Args) >= 1 {
		if builtinName == "copy" && len(call.Args) >= 2 {
			// P12: Builtin copy(dst, src) duplicates every element; reject
			// move-only owned / exclusive mutable element types (e.g. []own.Own[int]).
			if srcType := b.info.TypeOf(call.Args[1]); srcType != nil {
				if sl, ok := types.Unalias(srcType).Underlying().(*types.Slice); ok {
					elemType := sl.Elem()
					if b.treatTypeParamsOwned {
						if tp, isTP := types.Unalias(elemType).(*types.TypeParam); isTP {
							b.emit(&StmtGenericBoundError{
								Kind:      GenericCopyRequired,
								FuncName:  "copy",
								TypeParam: tp.Obj().Name(),
								TypeArg:   tp.Obj().Name(),
								Pos:       call.Pos(),
							})
						}
					}
					elemKind, _, _ := classifyType(elemType, b.reg)
					if elemKind == KindOwned || elemKind == KindMut {
						if srcPlace, ok := b.resolveOrMaterializePlace(call.Args[1]); ok {
							b.emit(&StmtShallowCopy{
								Place:    srcPlace,
								TypeName: elemType.String(),
								Pos:      call.Pos(),
							})
						}
					}
				}
			}
		}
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

	// Check generic instantiation Copy / MustDrop bounds before lowering arguments.
	if builtinName == "" {
		b.checkGenericCallInstantiation(call)
	}

	// Method receiver handling for user-defined methods (both method values and method expressions).
	var sig *types.Signature
	if funType := b.info.TypeOf(call.Fun); funType != nil {
		sig, _ = funType.Underlying().(*types.Signature)
	}
	userArgs := call.Args
	argParamOffset := 0

	if selExpr, ok := unwrapParens(call.Fun).(*ast.SelectorExpr); ok {
		if sel, ok := b.info.Selections[selExpr]; ok && (sel.Kind() == types.MethodVal || sel.Kind() == types.MethodExpr) {
			var recvPlace Place
			var hasRecv bool
			if sel.Kind() == types.MethodVal {
				recvPlace, hasRecv = b.resolveOrMaterializePlace(selExpr.X)
			} else if len(call.Args) >= 1 {
				recvPlace, hasRecv = b.argPlaceUnwrappingAddr(call.Args[0])
				if !hasRecv {
					recvPlace, hasRecv = b.resolveOrMaterializePlace(call.Args[0])
				}
				userArgs = call.Args[1:]
				argParamOffset = 1
			}
			if hasRecv {
				recvLocal := b.fn.Locals[recvPlace.Base]
				recvKind := recvLocal.Kind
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
					} else if recvKind == KindRef && !recvLocal.IsContainer && ContainsRefType(sel.Recv()) {
						// Calling an unannotated value-receiver method on a struct containing
						// slice/map/pointer fields through a read-only Ref (e.g. inside own.With)
						// can mutate shared backing storage.
						b.emit(&StmtWrite{Place: recvPlace, Pos: call.Pos()})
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
				if ce, hasCE := b.closureEffects[p.Base]; hasCE {
					b.applyClosureSummary(ce, call.Pos(), false)
				}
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
			prevClosures := len(b.closures)
			b.buildClosureFunc(fl)
			if len(b.closures) > prevClosures {
				summary := b.summarizeClosure(fl, b.closures[prevClosures])
				b.applyClosureSummary(summary, call.Pos(), false)
			}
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
	var hasBoxedBorrow bool
	for i, arg := range userArgs {
		var paramType types.Type
		sigIdx := i + argParamOffset
		if sig != nil && sig.Params().Len() > 0 {
			if sigIdx < sig.Params().Len() {
				paramType = sig.Params().At(sigIdx).Type()
			} else if sig.Variadic() {
				if sl, ok := sig.Params().At(sig.Params().Len() - 1).Type().(*types.Slice); ok {
					paramType = sl.Elem()
				}
			}
		}
		if b.scopedParam >= 0 && builtinName == "" && ContainsRefType(b.info.TypeOf(arg)) && b.exprMentionsScopedAlias(arg) {
			// Passing a tracked `own.Ref[T]`/`own.Mut[T]` lock guard to a helper whose
			// parameter is also `own.Ref[T]`/`own.Mut[T]` (not a raw `*T` or `any`) is
			// safe because the callee itself is borrow-checked against escapes (E007/E009).
			argK, _, _ := classifyType(b.info.TypeOf(arg), b.reg)
			paramK, _, _ := classifyType(paramType, b.reg)
			isTrackedGuardPass := (argK == KindRef || argK == KindMut) && (paramK == KindRef || paramK == KindMut)
			if !isTrackedGuardPass {
				b.emit(&StmtRawPtrEscape{Place: LocalPlace(b.scopedParam), Pos: arg.Pos()})
			}
		}

		// Passing a bound method value directly as an argument (e.g. `invoke(w.Drop)`
		// or `ignore(f.Close)`): model drops/moves conditionally on a synthetic CFG
		// branch so aliasing/use-after-call violations are still caught while passing
		// `f.Close` to an unverified callback does NOT discharge a MustDrop obligation.
		if selExpr, ok := unwrapParens(arg).(*ast.SelectorExpr); ok {
			if sel, ok := b.info.Selections[selExpr]; ok && sel.Kind() == types.MethodVal {
				if recvPlace, hasRecv := b.placeOf(selExpr.X); hasRecv {
					mName := selExpr.Sel.Name
					if b.isDropMethod(recvPlace.Base, sel.Recv(), sel, mName) {
						b.emitConditionalEffect(func() {
							b.emit(&StmtDrop{Place: recvPlace, Explicit: true, Reason: mName + "() value", Pos: arg.Pos()})
						})
						continue
					}
					if pkgPath, tn, _ := namedTypeInfo(sel.Recv()); isOwnPkgPath(pkgPath) && tn == "Own" && mName == "IntoInner" {
						b.emitConditionalEffect(func() {
							b.emit(&StmtMove{Place: recvPlace, Reason: "IntoInner() value", Pos: arg.Pos()})
						})
						continue
					}
					if ms, ok := b.lookupMethodSpec(sel.Recv(), sel, mName); ok {
						switch ms.Receiver {
						case schema.ModeMove:
							b.emitConditionalEffect(func() {
								b.emit(&StmtMove{Place: recvPlace, Reason: mName + "() value", Pos: arg.Pos()})
							})
							continue
						case schema.ModeMut:
							b.emit(&StmtWrite{Place: recvPlace, Pos: arg.Pos()})
							continue
						}
					}
					if fnObj, ok := sel.Obj().(*types.Func); ok {
						if msig, ok := fnObj.Type().(*types.Signature); ok && msig.Recv() != nil {
							if _, isPtr := types.Unalias(msig.Recv().Type()).(*types.Pointer); isPtr && b.fn.Locals[recvPlace.Base].Kind != KindCopy && b.fn.Locals[recvPlace.Base].Kind != KindShared {
								b.emit(&StmtWrite{Place: recvPlace, Pos: arg.Pos()})
								continue
							}
						}
					}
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
		argType := b.info.TypeOf(arg)
		argKind, _, _ := classifyType(argType, b.reg)
		isInterfaceParam := paramType != nil && func() bool {
			_, ok := types.Unalias(paramType).Underlying().(*types.Interface)
			return ok
		}()
		if argPlace, ok := b.placeOf(arg); ok {
			if len(argPlace.Projections) > 0 {
				b.lowerIndexSubexprs(arg)
			}
			effKind := b.fn.Locals[argPlace.Base].Kind
			if len(argPlace.Projections) > 0 {
				effKind = argKind
			}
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
				if effKind == KindMut {
					if isInterfaceParam {
						// Boxing an exclusive Mut handle into `any`/interface moves it so
						// the caller cannot retain a second mutable handle, and ties any
						// returned interface value to its borrow origin.
						b.emit(&StmtMove{Place: argPlace, Reason: calleeName, Pos: arg.Pos()})
						borrowCandidates = append(borrowCandidates, argPlace.Base)
						hasBoxedBorrow = true
					} else {
						tmp := b.newTemp(argType, KindMut, arg.Pos())
						b.addBorrow(tmp, argPlace, BorrowMut, arg.Pos())
						deferredTempReads = append(deferredTempReads, deferredArgRead{place: LocalPlace(tmp), pos: arg.Pos()})
						deferredBaseReads = append(deferredBaseReads, deferredArgRead{place: argPlace, pos: arg.Pos()})
					}
				} else if effKind == KindRef {
					deferredBaseReads = append(deferredBaseReads, deferredArgRead{place: argPlace, pos: arg.Pos()})
					if isInterfaceParam {
						borrowCandidates = append(borrowCandidates, argPlace.Base)
						hasBoxedBorrow = true
					}
				} else if effKind == KindOwned && movesOwnedIntoParam(argType, paramType) {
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
				} else if isInterfaceParam {
					borrowCandidates = append(borrowCandidates, p.Base)
					hasBoxedBorrow = true
				}
			}
		} else if !b.tryLowerMutPtrEscape(arg) {
			prevEsc := b.inEscaping
			if builtinName == "" {
				b.inEscaping = true
			}
			b.lowerExpr(arg)
			b.inEscaping = prevEsc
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
		var retIsBoxedInterface bool
		if sig != nil && i < sig.Results().Len() {
			rt := sig.Results().At(i).Type()
			retKind, _, _ = classifyType(rt, b.reg)
			if hasBoxedBorrow && !isErrorType(rt) {
				_, retIsBoxedInterface = types.Unalias(rt).Underlying().(*types.Interface)
			}
		}
		if (retKind == KindRef || retKind == KindMut || retIsBoxedInterface) && len(borrowCandidates) > 0 {
			bkind := BorrowShared
			if retKind == KindMut {
				bkind = BorrowMut
			}
			// Without an explicit borrows_from annotation, conservatively tie
			// the returned borrow (or boxed interface return) to every borrow
			// parameter so none of their owners can be mutated while it is live.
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

func (b *builder) checkGenericCallInstantiation(call *ast.CallExpr) {
	if b.info == nil || call == nil {
		return
	}
	ident := calleeInstanceIdent(call.Fun)
	if ident == nil {
		return
	}
	inst, ok := b.info.Instances[ident]
	if !ok || inst.TypeArgs == nil || inst.TypeArgs.Len() == 0 {
		return
	}
	fnObj, _ := b.calleeFunc(call.Fun)
	if fnObj == nil {
		return
	}
	if fnObj.Pkg() != nil && isOwnPkgPath(fnObj.Pkg().Path()) {
		return
	}
	var reqs *GenericFuncReqs
	if b.genericReqs != nil {
		reqs = b.genericReqs[fnObj]
	}
	if reqs == nil {
		reqs = analyzeSignatureGenericReqs(fnObj)
	}
	if reqs == nil {
		return
	}
	for i := 0; i < inst.TypeArgs.Len() && i < len(reqs.RequiresCopy); i++ {
		typeArg := inst.TypeArgs.At(i)
		tpName := reqs.TypeParamNames[i]
		reqValCopy := i < len(reqs.RequiresValueCopy) && reqs.RequiresValueCopy[i]
		if b.treatTypeParamsOwned {
			if tp, isTP := types.Unalias(typeArg).(*types.TypeParam); isTP {
				if reqs.RequiresCopy[i] {
					b.emit(&StmtGenericBoundError{
						Kind:      GenericCopyRequired,
						FuncName:  fnObj.Name(),
						TypeParam: tpName,
						TypeArg:   tp.Obj().Name(),
						Pos:       call.Pos(),
					})
				}
				if reqValCopy {
					b.emit(&StmtGenericBoundError{
						Kind:      GenericValueCopyRequired,
						FuncName:  fnObj.Name(),
						TypeParam: tpName,
						TypeArg:   tp.Obj().Name(),
						Pos:       call.Pos(),
					})
				}
				if i < len(reqs.DiscardsParam) && reqs.DiscardsParam[i] {
					b.emit(&StmtGenericBoundError{
						Kind:      GenericMustDropLeak,
						FuncName:  fnObj.Name(),
						TypeParam: tpName,
						TypeArg:   tp.Obj().Name(),
						Pos:       call.Pos(),
					})
				}
				continue
			}
		}
		argKind, argMustDrop, _ := classifyType(typeArg, b.reg)
		if reqValCopy && (argKind == KindOwned || argKind == KindMut || ContainsRefType(typeArg)) {
			b.emit(&StmtGenericBoundError{
				Kind:      GenericValueCopyRequired,
				FuncName:  fnObj.Name(),
				TypeParam: tpName,
				TypeArg:   typeArg.String(),
				Pos:       call.Pos(),
			})
		} else if reqs.RequiresCopy[i] && (argKind == KindOwned || argKind == KindMut) {
			b.emit(&StmtGenericBoundError{
				Kind:      GenericCopyRequired,
				FuncName:  fnObj.Name(),
				TypeParam: tpName,
				TypeArg:   typeArg.String(),
				Pos:       call.Pos(),
			})
		}
		if i < len(reqs.DiscardsParam) && reqs.DiscardsParam[i] && argMustDrop {
			b.emit(&StmtGenericBoundError{
				Kind:      GenericMustDropLeak,
				FuncName:  fnObj.Name(),
				TypeParam: tpName,
				TypeArg:   typeArg.String(),
				Pos:       call.Pos(),
			})
		}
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
		if len(p.Projections) > 0 {
			b.lowerIndexSubexprs(expr)
		}
		return p, true
	}
	t := b.info.TypeOf(expr)
	tmp := b.newTemp(t, KindCopy, expr.Pos())
	// Materializing a non-call expression (e.g. package global `os.Stdout` passed
	// to `json.NewEncoder(os.Stdout)`) does not acquire a new MustDrop handle.
	if _, isCall := unwrapParens(expr).(*ast.CallExpr); !isCall {
		b.fn.Locals[tmp].MustDrop = false
	}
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
			if sig, ok := fnObj.Type().(*types.Signature); ok && sig.Recv() != nil {
				return nil, nil
			}
			return fnObj, f
		}
	case *ast.Ident:
		if fnObj, ok := b.info.ObjectOf(f).(*types.Func); ok {
			if sig, ok := fnObj.Type().(*types.Signature); ok && sig.Recv() != nil {
				return nil, nil
			}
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

func movesOwnedIntoParam(argType, paramType types.Type) bool {
	if paramType == nil {
		return true
	}
	pt := types.Unalias(paramType)
	if _, isTP := pt.(*types.TypeParam); isTP {
		return true
	}
	if iface, isIface := pt.Underlying().(*types.Interface); isIface && iface.NumMethods() == 0 {
		// Passing an owned value as `any` / `interface{}` can be type-asserted
		// and consumed by the callee, so treat it as a move.
		return true
	}
	// Passing an own.Own[T] handle by value always moves ownership.
	if argType != nil {
		if pkgPath, typeName, isPtr := namedTypeInfo(argType); !isPtr && isOwnPkgPath(pkgPath) && typeName == "Own" {
			return true
		}
	}
	return false
}
